package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github/nallanos/fire2/gen/agent/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// newTestClient serves the agent over an in-memory connection and returns a
// client of it: the real gRPC stack, without a network.
func newTestClient(t *testing.T) agentv1.AgentServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, NewAgentGRPCServer(NewAgentService()))
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet", // passthrough: no name lookup, the dialer decides
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

type execResult struct {
	stdout, stderr string
	exit           int32
	gotExit        bool
}

// execOver opens an Exec stream, sends start then the stdin chunks, and reads
// the answer until the server ends the stream. closeSend says whether the
// client tells the server it is done sending.
func execOver(t *testing.T, c agentv1.AgentServiceClient, first *agentv1.ExecInput, closeSend bool, stdin ...string) (execResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, err := c.Exec(ctx)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if err := stream.Send(first); err != nil {
		t.Fatalf("Send start: %v", err)
	}
	for _, s := range stdin {
		in := &agentv1.ExecInput{Input: &agentv1.ExecInput_Stdin{Stdin: []byte(s)}}
		if err := stream.Send(in); err != nil {
			t.Fatalf("Send stdin: %v", err)
		}
	}
	if closeSend {
		if err := stream.CloseSend(); err != nil {
			t.Fatalf("CloseSend: %v", err)
		}
	}

	var res execResult
	var stdout, stderr strings.Builder
	for {
		out, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			res.stdout, res.stderr = stdout.String(), stderr.String()
			return res, nil
		}
		if err != nil {
			return res, err
		}
		switch o := out.GetOutput().(type) {
		case *agentv1.ExecOutput_Stdout:
			stdout.Write(o.Stdout)
		case *agentv1.ExecOutput_Stderr:
			stderr.Write(o.Stderr)
		case *agentv1.ExecOutput_ExitCode:
			res.exit, res.gotExit = o.ExitCode, true
		}
	}
}

func start(args []string, env map[string]string) *agentv1.ExecInput {
	return &agentv1.ExecInput{Input: &agentv1.ExecInput_Start{Start: &agentv1.ExecStart{
		Args: args,
		Env:  env,
		Cwd:  "/",
	}}}
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("code = %v (err %v), want %v", got, err, want)
	}
}

func TestGRPCExecEcho(t *testing.T) {
	c := newTestClient(t)
	res, err := execOver(t, c, start([]string{"echo", "hello"}, nil), true)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.stdout != "hello\n" || res.stderr != "" || !res.gotExit || res.exit != 0 {
		t.Errorf("got %+v, want stdout %q, no stderr, exit 0", res, "hello\n")
	}
}

// The command ended without the client ever closing its side: the server must
// still answer and end the stream.
func TestGRPCExecEndsWhenTheClientKeepsItsSideOpen(t *testing.T) {
	c := newTestClient(t)
	res, err := execOver(t, c, start([]string{"echo", "hello"}, nil), false)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.stdout != "hello\n" || !res.gotExit || res.exit != 0 {
		t.Errorf("got %+v, want stdout %q, exit 0", res, "hello\n")
	}
}

func TestGRPCExecKeepsStdoutStderrAndTheExitCodeApart(t *testing.T) {
	c := newTestClient(t)
	res, err := execOver(t, c, start([]string{"sh", "-c", "echo out; echo err >&2; exit 3"}, nil), true)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.stdout != "out\n" || res.stderr != "err\n" || res.exit != 3 {
		t.Errorf("got %+v, want stdout %q, stderr %q, exit 3", res, "out\n", "err\n")
	}
}

func TestGRPCExecFeedsStdinUntilTheClientIsDone(t *testing.T) {
	c := newTestClient(t)
	res, err := execOver(t, c, start([]string{"cat"}, nil), true, "ping ", "pong")
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.stdout != "ping pong" || res.exit != 0 {
		t.Errorf("got %+v, want stdout %q, exit 0", res, "ping pong")
	}
}

func TestGRPCExecPassesTheEnvironment(t *testing.T) {
	c := newTestClient(t)
	env := map[string]string{"FIRE_TEST_VAR": "bar"}
	res, err := execOver(t, c, start([]string{"sh", "-c", "echo $FIRE_TEST_VAR"}, env), true)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.stdout != "bar\n" {
		t.Errorf("stdout = %q, want %q", res.stdout, "bar\n")
	}
}

// Both streams written at the same time, a lot: nothing is lost or mixed up.
// Run with -race.
func TestGRPCExecSendsBothStreamsConcurrently(t *testing.T) {
	c := newTestClient(t)
	script := `i=0; while [ $i -lt 2000 ]; do echo out$i; echo err$i >&2; i=$((i+1)); done`
	res, err := execOver(t, c, start([]string{"sh", "-c", script}, nil), true)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	var wantOut, wantErr strings.Builder
	for i := 0; i < 2000; i++ {
		wantOut.WriteString("out" + strconv.Itoa(i) + "\n")
		wantErr.WriteString("err" + strconv.Itoa(i) + "\n")
	}
	if res.stdout != wantOut.String() {
		t.Errorf("stdout differs: got %d bytes, want %d", len(res.stdout), wantOut.Len())
	}
	if res.stderr != wantErr.String() {
		t.Errorf("stderr differs: got %d bytes, want %d", len(res.stderr), wantErr.Len())
	}
}

func TestGRPCExecRefusesAFirstMessageThatIsNotAStart(t *testing.T) {
	c := newTestClient(t)
	first := &agentv1.ExecInput{Input: &agentv1.ExecInput_Stdin{Stdin: []byte("oops")}}
	_, err := execOver(t, c, first, true)
	wantCode(t, err, codes.InvalidArgument)
}

func TestGRPCExecRefusesAStartAfterTheStart(t *testing.T) {
	c := newTestClient(t)
	// cat waits for stdin, so it is still running when the second start arrives.
	second := start([]string{"echo", "again"}, nil).GetStart()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := c.Exec(ctx)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if err := stream.Send(start([]string{"cat"}, nil)); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := stream.Send(&agentv1.ExecInput{Input: &agentv1.ExecInput_Start{Start: second}}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for {
		_, err := stream.Recv()
		if err == nil {
			continue
		}
		wantCode(t, err, codes.InvalidArgument)
		return
	}
}

func TestGRPCExecRefusesAnEmptyCommand(t *testing.T) {
	c := newTestClient(t)
	_, err := execOver(t, c, start(nil, nil), true)
	wantCode(t, err, codes.InvalidArgument)
}

func TestGRPCExecRefusesAnInvalidEnvironmentName(t *testing.T) {
	c := newTestClient(t)
	for _, name := range []string{"", "A=B"} {
		_, err := execOver(t, c, start([]string{"true"}, map[string]string{name: "x"}), true)
		wantCode(t, err, codes.InvalidArgument)
	}
}

func TestGRPCExecReportsAProgramThatDoesNotExist(t *testing.T) {
	c := newTestClient(t)
	_, err := execOver(t, c, start([]string{"fire-test-no-such-program"}, nil), true)
	wantCode(t, err, codes.InvalidArgument)
}
