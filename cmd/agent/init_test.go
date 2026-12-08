package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestShouldRunAsInit(t *testing.T) {
	none := func(string) string { return "" }
	marked := func(k string) string {
		if k == agentChildEnv {
			return "1"
		}
		return ""
	}
	tests := []struct {
		name string
		pid  int
		env  func(string) string
		want bool
	}{
		{"pid 1 is init", 1, none, true},
		{"another pid is the agent", 4242, none, false},
		{"the child of init is the agent", 1, marked, false},
		{"marked, other pid", 7, marked, false},
	}
	for _, tt := range tests {
		if got := shouldRunAsInit(tt.pid, tt.env); got != tt.want {
			t.Errorf("%s: shouldRunAsInit = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestInitMountsOrderAndOptions(t *testing.T) {
	mounts := initMounts()
	seen := map[string]mountSpec{}
	for i, m := range mounts {
		seen[m.Target] = m
		if m.FSType == "" || m.Source == "" {
			t.Errorf("%s: source or type missing", m.Target)
		}
		// A target is created inside what is mounted before it: some earlier
		// mount holds its path (everything is under /proc, /sys or /dev, but
		// /run and /tmp are on the root).
		for _, parent := range []string{"/dev/pts", "/dev/shm"} {
			if m.Target == parent && !slices.ContainsFunc(mounts[:i], func(p mountSpec) bool { return p.Target == "/dev" }) {
				t.Errorf("%s is mounted before /dev", m.Target)
			}
		}
		if m.Target == "/sys/fs/cgroup" && !slices.ContainsFunc(mounts[:i], func(p mountSpec) bool { return p.Target == "/sys" }) {
			t.Error("/sys/fs/cgroup is mounted before /sys")
		}
	}
	for _, want := range []string{"/proc", "/sys", "/dev", "/dev/pts", "/dev/shm", "/run", "/tmp", "/sys/fs/cgroup"} {
		if _, ok := seen[want]; !ok {
			t.Errorf("%s is not mounted", want)
		}
	}
	if tmp := seen["/tmp"]; tmp.FSType != "tmpfs" || !strings.Contains(tmp.Data, "mode=1777") || tmp.Mode&os.ModeSticky == 0 || tmp.Mode.Perm() != 0o777 {
		t.Errorf("/tmp must be a world-writable sticky tmpfs: %+v", tmp)
	}
	if !seen["/sys/fs/cgroup"].Optional || seen["/sys/fs/cgroup"].FSType != "cgroup2" {
		t.Errorf("cgroup2 must be an optional cgroup2 mount: %+v", seen["/sys/fs/cgroup"])
	}
	if seen["/dev"].FSType != "devtmpfs" || seen["/run"].FSType != "tmpfs" || seen["/dev/shm"].FSType != "tmpfs" {
		t.Error("wrong file system type for /dev, /run or /dev/shm")
	}
	if seen["/dev"].NoDev {
		t.Error("/dev holds device nodes: it cannot be nodev")
	}
}

func TestPlanMountsSkipsWhatIsMounted(t *testing.T) {
	mounted := map[string]bool{"/proc": true, "/dev": true, "/tmp": true}
	plan := planMounts(func(target string) bool { return mounted[target] })
	for _, m := range plan {
		if mounted[m.Target] {
			t.Errorf("%s is already mounted and planned", m.Target)
		}
	}
	if want := len(initMounts()) - len(mounted); len(plan) != want {
		t.Errorf("plan has %d mounts, want %d", len(plan), want)
	}
	if got := planMounts(func(string) bool { return true }); len(got) != 0 {
		t.Errorf("everything mounted: plan = %v", got)
	}
	if got := planMounts(func(string) bool { return false }); len(got) != len(initMounts()) {
		t.Errorf("nothing mounted: plan has %d mounts", len(got))
	}
}

func TestInitEnvMatchesTheSystemdUnit(t *testing.T) {
	for _, want := range []string{
		"LANG=C.UTF-8",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin",
		"USER=root",
		"HOME=/root",
	} {
		if !slices.Contains(initEnv(), want) {
			t.Errorf("initEnv lacks %s", want)
		}
	}
	if slices.ContainsFunc(initEnv(), func(kv string) bool { return strings.HasPrefix(kv, agentChildEnv+"=") }) {
		t.Error("init's own environment must not carry the child marker")
	}
	if !slices.Contains(childEnv(), agentChildEnv+"=1") {
		t.Error("the agent child must carry the marker")
	}
	// The marker makes the child not init, whatever its PID.
	env := map[string]string{}
	for _, kv := range childEnv() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	if shouldRunAsInit(1, func(k string) string { return env[k] }) {
		t.Error("a process started with childEnv must not run as init")
	}
}

func TestInitLimits(t *testing.T) {
	if nofileSoft != 1024 || nofileHard != 524288 {
		t.Errorf("RLIMIT_NOFILE %d/%d is not systemd's 1024/524288", nofileSoft, nofileHard)
	}
}

func TestHostnameFrom(t *testing.T) {
	for in, want := range map[string]string{
		"":              defaultHostname,
		"\n":            defaultHostname,
		"  \t\n":        defaultHostname,
		"vm-1\n":        "vm-1",
		" box \n":       "box",
		"localhost\n\n": "localhost",
	} {
		if got := hostnameFrom(in); got != want {
			t.Errorf("hostnameFrom(%q) = %q, want %q", in, got, want)
		}
	}
}
