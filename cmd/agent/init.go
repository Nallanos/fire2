package main

import (
	"os"
	"strings"
)

// The agent can be the VM's init (PID 1), when the kernel is booted with
// init=/usr/local/bin/fire2-agent (FIRECRACKER_INIT=agent on the worker, the default): no
// systemd, the boot is the kernel, the few mounts below, and the agent.
//
// As init it does not serve: it sets the machine up, then runs itself again as
// a child (agentChildEnv set) and stays behind to reap every zombie. That split is
// what keeps the reaping from stealing the exit codes os/exec waits for: only
// the init process calls wait4(-1), the agent only waits for its own commands.
// What is here is the part that needs no privilege; init_linux.go has the rest.

const (
	// agentChildEnv marks the agent process started by the init process.
	agentChildEnv = "FIRE2_AGENT_CHILD"

	// restartDelay is how long init waits before starting a dead agent again,
	// like the RestartSec of the systemd unit.
	restartDelay = 1 // seconds

	// Limits of a service under systemd (DefaultLimitNOFILE), for the commands
	// the agent runs to behave the same with either init.
	nofileSoft = 1024
	nofileHard = 524288

	defaultHostname = "sandbox"
)

// shouldRunAsInit is whether this process is the VM's init: it is PID 1 and not
// the agent child (which cannot be PID 1, but the marker keeps a PID 1 of a
// container namespace from looping on itself).
func shouldRunAsInit(pid int, env func(string) string) bool {
	return pid == 1 && env(agentChildEnv) == ""
}

// mountSpec is a file system init mounts. A target that is already a mount
// point is left alone.
type mountSpec struct {
	Source string
	Target string
	FSType string
	Data   string
	Mode   os.FileMode // of the target directory when init creates it
	NoSuid bool
	NoDev  bool
	NoExec bool
	// Optional: a failure is not worth a warning (a kernel without cgroup v2).
	Optional bool
}

// sticky is the mode of /tmp: world-writable, sticky (Go's sticky bit is not the unix one).
const sticky = 0o777 | os.ModeSticky

// initMounts is what init mounts, in order: a target comes after the one
// holding it.
func initMounts() []mountSpec {
	return []mountSpec{
		{Source: "proc", Target: "/proc", FSType: "proc", Mode: 0o555, NoSuid: true, NoDev: true, NoExec: true},
		{Source: "sysfs", Target: "/sys", FSType: "sysfs", Mode: 0o555, NoSuid: true, NoDev: true, NoExec: true},
		{Source: "devtmpfs", Target: "/dev", FSType: "devtmpfs", Data: "mode=0755", Mode: 0o755, NoSuid: true},
		{Source: "devpts", Target: "/dev/pts", FSType: "devpts", Data: "mode=0620,ptmxmode=0666,gid=5", Mode: 0o755, NoSuid: true, NoExec: true},
		{Source: "tmpfs", Target: "/dev/shm", FSType: "tmpfs", Data: "mode=1777", Mode: sticky, NoSuid: true, NoDev: true},
		{Source: "tmpfs", Target: "/run", FSType: "tmpfs", Data: "mode=0755", Mode: 0o755, NoSuid: true, NoDev: true},
		{Source: "tmpfs", Target: "/tmp", FSType: "tmpfs", Data: "mode=1777", Mode: sticky, NoSuid: true, NoDev: true},
		{Source: "cgroup2", Target: "/sys/fs/cgroup", FSType: "cgroup2", Mode: 0o755, NoSuid: true, NoDev: true, NoExec: true, Optional: true},
	}
}

// planMounts is initMounts without what is already mounted.
func planMounts(mounted func(target string) bool) []mountSpec {
	var plan []mountSpec
	for _, m := range initMounts() {
		if !mounted(m.Target) {
			plan = append(plan, m)
		}
	}
	return plan
}

// initEnv is the environment of the agent as it has under the systemd unit.
// Commands inherit it (the agent adds the caller's variables to its own).
func initEnv() []string {
	return []string{
		"LANG=C.UTF-8",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin",
		"USER=root",
		"HOME=/root",
	}
}

// childEnv is initEnv plus the marker of the agent child.
func childEnv() []string {
	return append(initEnv(), agentChildEnv+"=1")
}

// hostnameFrom is the hostname for the content of /etc/hostname (empty or
// unreadable: the default).
func hostnameFrom(content string) string {
	if h := strings.TrimSpace(content); h != "" {
		return h
	}
	return defaultHostname
}
