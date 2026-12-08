package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	agentv1 "github/nallanos/fire2/gen/agent/v1"
	"github/nallanos/fire2/internal/packages/agent"
	"github/nallanos/fire2/internal/packages/shim"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// shortTempDir returns a temp directory with a short path. A unix socket path
// is limited to about 108 bytes, which t.TempDir() can exceed: it embeds the
// test's name.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fire2-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// connListener is a net.Listener fed by hand: the connections that the fake
// Firecracker hands to the agent's gRPC server, once their handshake is done.
type connListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newConnListener() *connListener {
	return &connListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *connListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *connListener) Addr() net.Addr { return &net.UnixAddr{Name: "fake-vsock", Net: "unix"} }

// newFakeExecSocket plays Firecracker's vsock proxy on the sandbox's exec.sock:
// it expects "CONNECT <port>\n", answers with reply, and if that is an OK, hands
// the connection to the real agent (the VM side). It returns a Client that
// believes its VM is spawned.
func newFakeExecSocket(t *testing.T, reply string) *Client {
	t.Helper()
	dir := shortTempDir(t)
	ln, err := net.Listen("unix", shim.Path(dir, execSocketName))
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	agents := newConnListener()
	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, agent.NewAgentGRPCServer(agent.NewAgentService()))
	go srv.Serve(agents)
	t.Cleanup(srv.Stop)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				line, err := readHandshake(conn)
				if err != nil || line != fmt.Sprintf("CONNECT %d\n", execSocketPort) {
					conn.Write([]byte("FAILURE\n"))
					conn.Close()
					return
				}
				if _, err := conn.Write([]byte(reply)); err != nil || !strings.HasPrefix(reply, "OK ") {
					conn.Close()
					return
				}
				select {
				case agents.conns <- conn:
				case <-agents.done:
					conn.Close()
				}
			}()
		}
	}()

	// A zero Handle is enough: Exec only checks that the VM was spawned.
	return &Client{sandboxId: "test", Dir: dir, handle: &shim.Handle{}}
}

// execWithin runs Exec but fails the test, instead of waiting for execTimeout
// (4 minutes), if it does not return in time.
func execWithin(t *testing.T, c *Client, req ExecRequest) (ExecResponse, error) {
	t.Helper()
	type result struct {
		res ExecResponse
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := c.Exec(context.Background(), req)
		done <- result{res, err}
	}()
	select {
	case r := <-done:
		return r.res, r.err
	case <-time.After(10 * time.Second):
		t.Fatalf("Exec %v did not return within 10s", req.Argv)
		return ExecResponse{}, nil
	}
}

func TestExecRunsACommand(t *testing.T) {
	c := newFakeExecSocket(t, "OK 1073741824\n")
	res, err := execWithin(t, c, ExecRequest{Argv: []string{"echo", "hello"}, Cwd: "/"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "hello\n" || len(res.Stderr) != 0 || res.ExitCode != 0 {
		t.Errorf("got %+v, want stdout %q, no stderr, exit 0", res, "hello\n")
	}
}

// A command that exits non-zero is a result of Exec, not an error.
func TestExecKeepsStdoutStderrAndTheExitCodeApart(t *testing.T) {
	c := newFakeExecSocket(t, "OK 1073741824\n")
	res, err := execWithin(t, c, ExecRequest{
		Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"},
		Cwd:  "/",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "out\n" || string(res.Stderr) != "err\n" || res.ExitCode != 3 {
		t.Errorf("got %+v, want stdout %q, stderr %q, exit 3", res, "out\n", "err\n")
	}
}

func TestExecPassesTheEnvironmentAndTheCwd(t *testing.T) {
	c := newFakeExecSocket(t, "OK 1073741824\n")
	res, err := execWithin(t, c, ExecRequest{
		Argv: []string{"sh", "-c", "echo $FIRE_TEST_VAR; pwd"},
		Cwd:  "/tmp",
		Env:  map[string]string{"FIRE_TEST_VAR": "bar"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "bar\n/tmp\n" {
		t.Errorf("stdout = %q, want %q", res.Stdout, "bar\n/tmp\n")
	}
}

// The request has no stdin: the command must see its end right away, or one
// that reads it (cat) would wait for the whole timeout.
func TestExecGivesTheCommandAnEmptyStdin(t *testing.T) {
	c := newFakeExecSocket(t, "OK 1073741824\n")
	res, err := execWithin(t, c, ExecRequest{Argv: []string{"cat"}, Cwd: "/"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if len(res.Stdout) != 0 || res.ExitCode != 0 {
		t.Errorf("got %+v, want no output, exit 0", res)
	}
}

func TestExecReportsAProgramThatDoesNotExist(t *testing.T) {
	c := newFakeExecSocket(t, "OK 1073741824\n")
	_, err := execWithin(t, c, ExecRequest{Argv: []string{"fire-test-no-such-program"}, Cwd: "/"})
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("code = %v (err %v), want InvalidArgument", got, err)
	}
}

// Firecracker answers something else than OK when nothing listens on the port
// in the guest (the agent is not up): Exec must fail with that answer.
func TestExecFailsWhenFirecrackerRefusesTheConnection(t *testing.T) {
	c := newFakeExecSocket(t, "NOPE\n")
	_, err := execWithin(t, c, ExecRequest{Argv: []string{"echo", "hello"}, Cwd: "/"})
	if err == nil || !strings.Contains(err.Error(), "NOPE") {
		t.Fatalf("err = %v, want one that mentions NOPE", err)
	}
}

func TestExecRefusesAVMThatWasNeverSpawned(t *testing.T) {
	c := &Client{sandboxId: "test", Dir: shortTempDir(t)}
	if _, err := c.Exec(context.Background(), ExecRequest{Argv: []string{"true"}}); err == nil {
		t.Fatal("Exec on a client without a VM succeeded")
	}
}

// listenOnce serves one connection of a fake exec.sock with handle, and returns
// the socket's path.
func listenOnce(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	path := shim.Path(shortTempDir(t), execSocketName)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		handle(conn)
	}()
	return path
}

// What the agent sends right after the OK, in the same packet, belongs to gRPC:
// the dialer must not swallow it while reading the handshake, nor close the
// connection it hands over.
func TestDialerHandsTheConnectionOverIntact(t *testing.T) {
	path := listenOnce(t, func(conn net.Conn) {
		readHandshake(conn)
		conn.Write([]byte("OK 1073741824\nhello"))
		io.Copy(io.Discard, conn) // stay open until the client is done
	})

	conn, err := dialer(context.Background(), path)
	if err != nil {
		t.Fatalf("dialer: %v", err)
	}
	defer conn.Close()

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, 5)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v; want %q", got, err, "hello")
	}
}

// A handshake that fails must not leave the connection open.
func TestDialerClosesTheConnectionWhenTheAnswerIsNotOK(t *testing.T) {
	closed := make(chan struct{})
	path := listenOnce(t, func(conn net.Conn) {
		readHandshake(conn)
		conn.Write([]byte("NOPE\n"))
		io.Copy(io.Discard, conn) // returns once the client closes its end
		close(closed)
	})

	if _, err := dialer(context.Background(), path); err == nil {
		t.Fatal("dialer accepted an answer that is not OK")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the dialer left the connection open")
	}
}

func TestReadHandshakeStopsAtTheNewline(t *testing.T) {
	r := strings.NewReader("OK 1073741824\nrest")
	line, err := readHandshake(r)
	if err != nil || line != "OK 1073741824\n" {
		t.Fatalf("got %q, %v; want %q", line, err, "OK 1073741824\n")
	}
	if rest, _ := io.ReadAll(r); string(rest) != "rest" {
		t.Errorf("left %q in the reader, want %q", rest, "rest")
	}
}

func TestReadHandshakeFailsWhenTheConnectionEndsFirst(t *testing.T) {
	if line, err := readHandshake(strings.NewReader("OK 10")); err == nil {
		t.Fatalf("got %q, nil; want an error", line)
	}
}

// A caller that leaves ends the command in the VM, not only the wait for it.
func TestExecKillsTheCommandWhenTheContextIsCanceled(t *testing.T) {
	c := newFakeExecSocket(t, "OK 1073741824\n")
	pidFile := filepath.Join(shortTempDir(t), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := c.Exec(ctx, ExecRequest{
			Argv: []string{"sh", "-c", "echo $$ > " + pidFile + "; exec sleep 60"},
			Cwd:  "/",
		})
		done <- err
	}()

	// Cancel once the command runs, so that it is the command that is killed.
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for pid == 0 {
		if raw, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if got := status.Code(err); got != codes.Canceled {
			t.Errorf("Exec = %v (code %v), want Canceled", err, got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Exec did not return after its context was canceled")
	}

	// The agent reaps the process once it is killed: signal 0 finds nothing.
	deadline = time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d still runs after the context was canceled", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Firecracker never answers (a frozen VM): the dialer gives up at the dial's
// deadline instead of waiting for ever.
func TestDialerGivesUpWhenFirecrackerNeverAnswers(t *testing.T) {
	path := listenOnce(t, func(conn net.Conn) {
		readHandshake(conn)
		io.Copy(io.Discard, conn) // no answer; returns once the client closes
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		conn, err := dialer(ctx, path)
		if err == nil {
			conn.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("dialer succeeded without an answer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dialer is still waiting for Firecracker's answer, 5s after its deadline")
	}
}

// The deadline is for the handshake only: once it is done the connection is
// gRPC's, and a command that runs longer than the dial's deadline (20s in
// gRPC) must not die of it.
func TestDialerClearsItsDeadlineOnceTheHandshakeIsDone(t *testing.T) {
	path := listenOnce(t, func(conn net.Conn) {
		readHandshake(conn)
		conn.Write([]byte("OK 1073741824\n"))
		time.Sleep(600 * time.Millisecond) // longer than the dial's deadline
		conn.Write([]byte("late"))
		io.Copy(io.Discard, conn)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	conn, err := dialer(ctx, path)
	if err != nil {
		t.Fatalf("dialer: %v", err)
	}
	defer conn.Close()

	// No SetReadDeadline here: it would replace the one the dialer may have left.
	type read struct {
		got []byte
		err error
	}
	done := make(chan read, 1)
	go func() {
		got := make([]byte, 4)
		_, err := io.ReadFull(conn, got)
		done <- read{got, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || string(r.got) != "late" {
			t.Fatalf("read %q, %v; want %q: the connection kept the dial's deadline", r.got, r.err, "late")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing read within 5s")
	}
}
