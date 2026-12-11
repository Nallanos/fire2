package shim

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// killGrace is how long the shim waits for Firecracker to exit after
// forwarding SIGTERM, before killing it.
const killGrace = 3 * time.Second

// Main runs a shim with command-line args (without argv[0]) and returns its
// exit code. cmd/fire2-shim is just os.Exit(shim.Main(os.Args[1:])).
func Main(args []string) int {
	fs := flag.NewFlagSet(ProcessName, flag.ContinueOnError)
	dir := fs.String("dir", "", "sandbox directory")
	firecracker := fs.String("firecracker", "", "firecracker binary")
	// Reserved for tests (a fake Firecracker, no root, no namespaces): the
	// worker never passes it, see SpawnUnconfined.
	unconfined := fs.Bool(UnconfinedFlag[1:], false, "run Firecracker without the jailer (tests only)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || *firecracker == "" {
		slog.Error("-dir and -firecracker are required")
		return 2
	}
	// One shim serves one sandbox, and its directory is named after the
	// sandbox ID.
	log := slog.With("sandbox_id", filepath.Base(*dir))
	if err := serve(log, *dir, *firecracker, *unconfined); err != nil {
		log.Error("shim failed", "err", err)
		return 1
	}
	return 0
}

// serve starts Firecracker and reports its exit to every client, then
// returns.
func serve(log *slog.Logger, dir, firecracker string, unconfined bool) error {
	sockPath := Path(dir, SocketFile)
	// Listen before starting the VM, so the worker can always connect.
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer os.Remove(sockPath)
	if err := writePidFile(dir); err != nil {
		ln.Close()
		return err
	}

	s := &server{}
	go s.accept(ln)

	// SIGTERM (from the worker) stops the VM gracefully, SIGKILL after a
	// grace period. Registered before Firecracker starts so none is lost.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)

	// A VM under the jailer: see jail.go. The jailer drops privileges, which
	// makes the kernel clear Pdeathsig, so the cgroup is what kills the VM.
	jail, err := ReadJail(dir)
	if err != nil {
		log.Error("unreadable jail settings, refusing to run the VM unconfined", "err", err)
		_ = writeExit(dir, -1)
		s.finish(exitedLine(-1))
		ln.Close()
		return err
	}
	if jail == nil && !unconfined {
		err := fmt.Errorf("no %s in %s: refusing to run Firecracker outside the jailer", JailFile, dir)
		log.Error("refusing to start", "err", err)
		_ = writeExit(dir, -1)
		s.finish(exitedLine(-1))
		ln.Close()
		return err
	}

	procCh := make(chan *os.Process, 1)
	exitCh := make(chan int, 1)
	startErr := make(chan error, 1)
	go runFirecracker(dir, firecracker, jail, procCh, exitCh, startErr)
	if err := <-startErr; err != nil {
		if werr := writeExit(dir, -1); werr != nil {
			log.Error("write exit file failed", "err", werr)
		}
		s.finish(exitedLine(-1))
		ln.Close()
		return err
	}
	proc := <-procCh

	var code int
	var killTimer <-chan time.Time
wait:
	for {
		select {
		case code = <-exitCh:
			break wait
		case sig := <-signals:
			if jail != nil {
				// The jailer is PID 1 of its own PID namespace (Firecracker
				// after the exec): the kernel drops, for PID 1, the signals
				// from an ancestor namespace it has no handler for, SIGTERM
				// among them, and only SIGKILL gets through. Firecracker has
				// no graceful stop to offer anyway: its default SIGTERM
				// action kills it.
				log.Info("signal received, killing the VM", "signal", sig.String())
				_ = proc.Kill()
				_ = jail.KillCgroup()
				continue
			}
			log.Info("signal received, stopping firecracker", "signal", sig.String())
			_ = proc.Signal(syscall.SIGTERM)
			if killTimer == nil {
				killTimer = time.After(killGrace)
			}
		case <-killTimer:
			log.Warn("firecracker still running after grace period, killing it", "grace", killGrace.String())
			_ = proc.Kill()
		}
	}
	log.Info("firecracker exited", "code", code)
	if jail != nil {
		_ = jail.KillCgroup() // nothing should be left, make sure
	}
	// Before telling the clients: a worker that connects too late reads the
	// exit from this file (see Spawn).
	if err := writeExit(dir, code); err != nil {
		log.Error("write exit file failed", "err", err)
	}
	s.finish(exitedLine(code))
	ln.Close()
	return nil
}

// runFirecracker starts Firecracker (through the jailer when jail is set) and
// waits for it on a locked OS thread.
// Pdeathsig fires when the *thread* that forked the child exits, not the
// process: the goroutine keeps its thread for Firecracker's whole life, and
// the kernel then kills the VM only when the shim itself dies. Under the
// jailer it only covers the instants before the jailer drops privileges
// (the kernel clears it then): afterwards the VM's cgroup is the backstop.
func runFirecracker(dir, firecracker string, jail *Jail, procCh chan<- *os.Process, exitCh chan<- int, startErr chan<- error) {
	runtime.LockOSThread() // never unlocked: the thread dies with this goroutine

	apiSock := Path(dir, APISocket)
	_ = os.Remove(apiSock)
	logFile, err := os.OpenFile(Path(dir, VMLogFile), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		startErr <- fmt.Errorf("open vm log: %w", err)
		return
	}
	defer logFile.Close()
	// Firecracker's stdout and stderr (the guest's console, its own log) go
	// through a pipe the shim copies into the log file, up to a cap: Firecracker
	// holds no descriptor to a file of the host, and a guest flooding its
	// console cannot fill the host's disk. Stdin is a closed pipe, not /dev/null.
	outR, outW, err := os.Pipe()
	if err != nil {
		startErr <- fmt.Errorf("pipe: %w", err)
		return
	}
	defer outR.Close()
	inR, inW, err := os.Pipe()
	if err != nil {
		outW.Close()
		startErr <- fmt.Errorf("pipe: %w", err)
		return
	}
	inW.Close()
	defer inR.Close()

	var cmd *exec.Cmd
	attr := &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if jail != nil {
		// A new PID and a new network namespace for the jailer, which then
		// execs Firecracker with the same PID: it stays this shim's child.
		// (The jailer's own --new-pid-ns forks, and the shim would take the
		// VM for dead.) The network namespace holds nothing but lo.
		cmd = exec.Command(jail.Jailer, jail.jailerArgs()...)
		attr.Cloneflags = syscall.CLONE_NEWPID | syscall.CLONE_NEWNET
	} else {
		cmd = exec.Command(firecracker, "--api-sock", apiSock, "--config-file", Path(dir, ConfigFile))
	}
	cmd.Dir = dir
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.SysProcAttr = attr
	err = cmd.Start()
	outW.Close() // Firecracker holds the only write end: EOF means it is gone
	if err != nil {
		startErr <- fmt.Errorf("start firecracker: %w", err)
		return
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		copyConsole(outR, logFile, consoleLimit())
	}()
	startErr <- nil
	procCh <- cmd.Process

	err = cmd.Wait()
	// The log is complete before the exit is reported: a worker that reads it
	// on seeing the exit finds the last lines. Bounded: nothing but Firecracker
	// holds the pipe, but the shim must never wait for ever.
	select {
	case <-copied:
	case <-time.After(2 * time.Second):
	}
	exitCh <- exitCode(err)
}

// consoleCap is how much of Firecracker's output reaches firecracker.log: the
// first consoleCap bytes after the start. A sandbox's console is a few KB; a
// verbose kernel boot log ~100 KB. The rest is read and thrown away. It stays
// well under the jail's RLIMIT_FSIZE (64 MiB by default), kept as a backstop.
const consoleCap = 8 << 20

// consoleCapEnv overrides consoleCap (bytes). For tests: an emulated UART moves
// a few KB/s, too slow to reach 8 MiB.
const consoleCapEnv = "FIRE2_SHIM_CONSOLE_CAP"

func consoleLimit() int64 {
	if n, err := strconv.ParseInt(os.Getenv(consoleCapEnv), 10, 64); err == nil && n > 0 {
		return n
	}
	return consoleCap
}

// copyConsole copies r into w until EOF, keeping at most limit bytes, then
// keeps reading and drops the rest: Firecracker is never blocked by a full
// pipe, whatever the log does. A write error (disk full...) also turns into
// dropping. It must never panic: the shim must not die for a log line. Should
// it panic anyway, the pipe is still drained to the end: a pipe nobody reads
// fills up, and Firecracker would block on its next console write.
func copyConsole(r io.Reader, w io.Writer, limit int64) {
	defer func() {
		if recover() != nil {
			drainConsole(r)
		}
	}()
	buf := make([]byte, 32<<10)
	var kept, dropped int64
	writing := true
	for {
		n, err := r.Read(buf)
		if n > 0 && writing {
			chunk := buf[:n]
			truncated := false
			if room := limit - kept; int64(len(chunk)) >= room {
				chunk, truncated = chunk[:room], true
			}
			if len(chunk) > 0 {
				m, werr := w.Write(chunk)
				kept += int64(m)
				if werr != nil {
					writing = false
				}
			}
			if truncated {
				writing = false
				_, _ = io.WriteString(w, "\n[fire2-shim: console output truncated here, the rest is dropped]\n")
			}
			if !writing {
				dropped += int64(n - len(chunk))
			}
		} else if n > 0 {
			dropped += int64(n)
		}
		if err != nil {
			break
		}
	}
	if dropped > 0 {
		slog.Warn("console output dropped", "kept_bytes", kept, "dropped_bytes", dropped)
	}
}

// drainConsole reads r to the end and drops it: copyConsole's last resort.
func drainConsole(r io.Reader) {
	defer func() { _ = recover() }()
	_, _ = io.Copy(io.Discard, r)
}

// exitCode follows the shell convention: 128+signal for a killed process.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exitErr.ExitCode()
	}
	return -1
}

func writePidFile(dir string) error {
	tmp := Path(dir, PidFile+".tmp")
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
		return fmt.Errorf("write pid file: %w", err)
	}
	if err := os.Rename(tmp, Path(dir, PidFile)); err != nil {
		return fmt.Errorf("write pid file: %w", err)
	}
	return nil
}

// server tracks connected clients until Firecracker exits.
type server struct {
	mu      sync.Mutex
	clients []net.Conn
	final   string // set once Firecracker exited
}

func (s *server) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // listener closed
		}
		s.mu.Lock()
		if s.final != "" {
			// Connected between the exit and the listener closing.
			s.mu.Unlock()
			_, _ = conn.Write([]byte(s.final))
			conn.Close()
			continue
		}
		s.clients = append(s.clients, conn)
		s.mu.Unlock()
	}
}

// finish sends line to every client and disconnects them.
func (s *server) finish(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.final = line
	for _, c := range s.clients {
		_ = c.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = c.Write([]byte(line))
		c.Close()
	}
	s.clients = nil
}
