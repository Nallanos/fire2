//go:build linux

package main

import (
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// runInit is the agent as PID 1 (see init.go). It never returns: a PID 1 that
// exits panics the kernel.
func runInit() {
	slog.Info("fire2-agent is init")
	setupMachine()

	// Registered before the agent starts: a child exiting early is not missed.
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT, syscall.SIGPWR)

	agentPID := startAgent()
	var restart <-chan time.Time
	for {
		select {
		case <-restart:
			restart = nil
			agentPID = startAgent()
		case sig := <-signals:
			if sig != syscall.SIGCHLD {
				slog.Info("shutting down", "signal", sig)
				shutdown(signals)
			}
		}
		// SIGCHLD are coalesced: reap until nothing is left, whatever woke us.
		for _, pid := range reap() {
			if pid == agentPID {
				slog.Error("the agent died, restarting it", "delay", restartDelay*time.Second)
				agentPID = 0
				restart = time.After(restartDelay * time.Second)
			}
		}
		if agentPID == 0 && restart == nil { // the start failed
			restart = time.After(restartDelay * time.Second)
		}
	}
}

// setupMachine does what systemd would do before the agent can serve: mounts,
// console, loopback, hostname, limits. A step that fails is logged and
// skipped; init must keep going.
func setupMachine() {
	for _, m := range planMounts(isMountPoint) {
		if err := mount(m); err != nil {
			if m.Optional {
				slog.Debug("mount skipped", "target", m.Target, "error", err)
			} else {
				slog.Warn("mount failed", "target", m.Target, "error", err)
			}
		}
	}
	openConsole()

	if err := loopbackUp(); err != nil {
		slog.Warn("lo is not up", "error", err)
	}
	content, _ := os.ReadFile("/etc/hostname")
	if err := unix.Sethostname([]byte(hostnameFrom(string(content)))); err != nil {
		slog.Warn("hostname not set", "error", err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: nofileSoft, Max: nofileHard}); err != nil {
		slog.Warn("RLIMIT_NOFILE not set", "error", err)
	}
	for _, kv := range initEnv() {
		k, v, _ := strings.Cut(kv, "=")
		os.Setenv(k, v)
	}
}

// isMountPoint is whether the directory is on another device than its parent.
func isMountPoint(dir string) bool {
	var st, parent unix.Stat_t
	if unix.Stat(dir, &st) != nil || unix.Stat(dir+"/..", &parent) != nil {
		return false
	}
	return st.Dev != parent.Dev
}

func mount(m mountSpec) error {
	if err := os.MkdirAll(m.Target, m.Mode); err != nil {
		return err
	}
	var flags uintptr
	if m.NoSuid {
		flags |= unix.MS_NOSUID
	}
	if m.NoDev {
		flags |= unix.MS_NODEV
	}
	if m.NoExec {
		flags |= unix.MS_NOEXEC
	}
	err := unix.Mount(m.Source, m.Target, m.FSType, flags, m.Data)
	if errors.Is(err, unix.EBUSY) { // already mounted
		return nil
	}
	return err
}

// openConsole makes /dev/console the standard streams when the kernel could
// not (no devtmpfs yet when it started init): the logs of init and of the agent
// go to the serial console.
func openConsole() {
	var st unix.Stat_t
	if unix.Fstat(1, &st) == nil {
		return
	}
	fd, err := unix.Open("/dev/console", unix.O_RDWR, 0)
	if err != nil {
		return
	}
	for _, target := range []int{0, 1, 2} {
		_ = unix.Dup2(fd, target)
	}
	if fd > 2 {
		_ = unix.Close(fd)
	}
}

func loopbackUp() error {
	sock, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(sock)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(sock, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(sock, unix.SIOCSIFFLAGS, ifr)
}

// startAgent runs this binary again as the agent. It returns its PID, or 0.
func startAgent() int {
	// The resolved path, not /proc/self/exe: the kernel names a process after
	// the file it executes, and the agent would show up as "exe" in ps.
	self, err := os.Executable()
	if err != nil {
		self = "/proc/self/exe"
	}
	proc, err := os.StartProcess(self, os.Args, &os.ProcAttr{
		Env:   childEnv(),
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		slog.Error("cannot start the agent", "error", err)
		return 0
	}
	slog.Info("agent started", "pid", proc.Pid)
	return proc.Pid
}

// reap collects every child that ended and returns their PIDs. Only init does
// it: the agent child waits for its own commands only.
func reap() []int {
	var pids []int
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return pids
		}
		pids = append(pids, pid)
	}
}

// shutdown stops everything and ends the VM. It returns only if the
// kernel refuses, and init then carries on.
func shutdown(signals <-chan os.Signal) {
	_ = unix.Kill(-1, unix.SIGTERM) // every process but init
	deadline := time.After(2 * time.Second)
wait:
	for {
		reap()
		if err := unix.Kill(-1, 0); err != nil { // nobody left
			break wait
		}
		select {
		case <-signals: // a child ended, or a second request
		case <-deadline:
			break wait
		}
	}
	_ = unix.Kill(-1, unix.SIGKILL)
	unix.Sync()
	// A restart, not a power off: Firecracker has no ACPI, a powered-off guest
	// just halts and leaves Firecracker running, while a restart with reboot=k
	// (in the boot args) makes Firecracker exit.
	if err := unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART); err != nil {
		slog.Error("restart refused", "error", err)
	}
}
