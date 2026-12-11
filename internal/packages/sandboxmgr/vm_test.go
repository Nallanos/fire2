package sandboxmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	runtimeClient "github/nallanos/fire2/internal/packages/runtime"
)

func TestWaitRunningReturnsOnceRunning(t *testing.T) {
	var calls atomic.Int32
	state := func(context.Context) (State, error) {
		switch calls.Add(1) {
		case 1:
			return 0, errors.New("api socket not there yet")
		case 2:
			return StateStarting, nil
		default:
			return StateRunning, nil
		}
	}
	if err := waitRunning(context.Background(), state, nil, time.Second, time.Millisecond); err != nil {
		t.Fatalf("waitRunning: %v", err)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("polled %d times, want 3", n)
	}
}

func TestWaitRunningTimesOut(t *testing.T) {
	state := func(context.Context) (State, error) { return StateStarting, nil }
	began := time.Now()
	err := waitRunning(context.Background(), state, nil, 20*time.Millisecond, time.Millisecond)
	if err == nil {
		t.Fatal("a VM that never runs must fail")
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Fatalf("returned after %s, want about the timeout", elapsed)
	}
}

func TestWaitRunningFailsWhenTheVMIsGone(t *testing.T) {
	gone := make(chan struct{})
	close(gone)
	state := func(context.Context) (State, error) { return 0, errors.New("connection refused") }
	if err := waitRunning(context.Background(), state, gone, time.Hour, time.Millisecond); err == nil {
		t.Fatal("a VM gone while booting must fail")
	}
}

func TestWaitRunningAbortsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	state := func(context.Context) (State, error) { return StateStarting, nil }
	if err := waitRunning(ctx, state, nil, time.Hour, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestBootArgs(t *testing.T) {
	const quiet = "console=ttyS0 reboot=k panic=1 pci=off i8042.dumbkbd quiet"
	const verbose = "console=ttyS0 reboot=k panic=1 pci=off i8042.dumbkbd"
	const agent = " init=/usr/local/bin/fire2-agent"
	tests := []struct {
		init, log string
		want      string
		wantErr   string
	}{
		{"", "", quiet + agent, ""},
		{"systemd", "quiet", quiet, ""},
		{"agent", "", quiet + agent, ""},
		{"systemd", "verbose", verbose, ""},
		{"", "verbose", verbose + agent, ""},
		{"upstart", "", "", "FIRECRACKER_INIT"},
		{"Agent", "", "", "FIRECRACKER_INIT"},
		{"", "debug", "", "FIRECRACKER_KERNEL_LOG"},
		{"agent", "Quiet", "", "FIRECRACKER_KERNEL_LOG"},
	}
	for _, tt := range tests {
		got, err := Config{Init: tt.init, KernelLog: tt.log}.bootArgs()
		if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) || got != tt.want {
			t.Errorf("Init=%q KernelLog=%q: bootArgs = %q, %v; want %q (error %q)", tt.init, tt.log, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestBootArgsAlwaysKeepTheSerialConsole(t *testing.T) {
	for _, log := range []string{"", "quiet", "verbose"} {
		got, err := Config{KernelLog: log}.bootArgs()
		if err != nil || !strings.Contains(got, "console=ttyS0") {
			t.Errorf("KernelLog=%q: %q, %v: the serial console must stay available", log, got, err)
		}
	}
}

func TestConfigFromEnvKernelLog(t *testing.T) {
	t.Setenv("FIRECRACKER_KERNEL_LOG", "")
	if got := ConfigFromEnv().KernelLog; got != "quiet" {
		t.Errorf("default KernelLog = %q, want quiet", got)
	}
	t.Setenv("FIRECRACKER_KERNEL_LOG", "verbose")
	if got := ConfigFromEnv().KernelLog; got != "verbose" {
		t.Errorf("KernelLog = %q, want verbose", got)
	}
}

func TestConfigFromEnvInit(t *testing.T) {
	t.Setenv("FIRECRACKER_INIT", "")
	if got := ConfigFromEnv().Init; got != "agent" {
		t.Errorf("default Init = %q, want agent", got)
	}
	t.Setenv("FIRECRACKER_INIT", "systemd")
	if got := ConfigFromEnv().Init; got != "systemd" {
		t.Errorf("Init = %q, want systemd", got)
	}
}

func TestNewFirecrackerVMRejectsUnknownInit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vmlinux"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ImageDir: dir, Init: "bogus"}
	_, err := cfg.newFirecrackerVM(CreateInput{})
	if err == nil || !strings.Contains(err.Error(), "FIRECRACKER_INIT") {
		t.Fatalf("an unknown FIRECRACKER_INIT must fail the create, got %v", err)
	}
}

func TestNewFirecrackerVMRejectsUnknownKernelLog(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vmlinux"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ImageDir: dir, KernelLog: "bogus"}
	_, err := cfg.newFirecrackerVM(CreateInput{})
	if err == nil || !strings.Contains(err.Error(), "FIRECRACKER_KERNEL_LOG") {
		t.Fatalf("an unknown FIRECRACKER_KERNEL_LOG must fail the create, got %v", err)
	}
}

func TestJailerLimits(t *testing.T) {
	jc := &JailerConfig{Bin: "/usr/local/bin/jailer", ChrootBase: "/srv/jailer", CgroupRoot: "/sys/fs/cgroup", ParentCgroup: "fire2",
		MemMarginMiB: 64, PidsMargin: 8, NoFile: 2048, FSizeBytes: 64 << 20}
	j := jc.jail("/usr/local/bin/firecracker", "11111111-1111-4111-8111-111111111111", 100003, 2, 512)
	want := []string{"memory.max=603979776", "memory.swap.max=0", "cpu.max=200000 100000", "pids.max=12"}
	if !reflect.DeepEqual(j.Cgroup, want) {
		t.Errorf("limits = %v, want %v", j.Cgroup, want)
	}
	if j.FSize != 64<<20 {
		t.Errorf("fsize = %d", j.FSize)
	}
	if j.UID != 100003 || j.NoFile != 2048 || j.Jailer != jc.Bin {
		t.Errorf("jail = %+v", j)
	}
}

func TestJailerFromEnv(t *testing.T) {
	t.Setenv("FIRE2_JAILER", "")
	jc := ConfigFromEnv().Jailer
	if jc == nil || jc.Bin != "/usr/local/bin/jailer" || jc.ChrootBase != "/srv/jailer" || jc.ParentCgroup != "fire2" || jc.UIDBase != 700000000 {
		t.Errorf("defaults = %+v", jc)
	}
	// The old off switch does nothing any more.
	for _, off := range []string{"off", "0", "false", "no"} {
		t.Setenv("FIRE2_JAILER", off)
		if ConfigFromEnv().Jailer == nil {
			t.Errorf("FIRE2_JAILER=%s must not turn the jailer off", off)
		}
	}
}

// The jailer is mandatory: Validate refuses a missing or unusable setting.
func TestValidateRequiresTheJailer(t *testing.T) {
	if err := (Config{}).Validate(); err == nil || !strings.Contains(err.Error(), "jailer not configured") {
		t.Fatalf("Validate with no jailer = %v, want a refusal", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "jailer")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "cgroup.controllers"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	good := func() *JailerConfig {
		return &JailerConfig{Bin: bin, ChrootBase: "/srv/jailer", CgroupRoot: cg, ParentCgroup: "fire2",
			UIDBase: 1 << 30, UIDCount: 4, UIDs: runtimeClient.NewUIDPool(1<<30, 4)}
	}
	if err := (Config{Jailer: good()}).Validate(); err != nil {
		t.Fatalf("a complete config: %v", err)
	}
	for name, mut := range map[string]func(*JailerConfig){
		"missing binary": func(j *JailerConfig) { j.Bin = filepath.Join(dir, "nope") },
		"not executable": func(j *JailerConfig) {
			_ = os.WriteFile(filepath.Join(dir, "plain"), nil, 0o644)
			j.Bin = filepath.Join(dir, "plain")
		},
		"relative chroot": func(j *JailerConfig) { j.ChrootBase = "jail" },
		"bad cgroup":      func(j *JailerConfig) { j.ParentCgroup = "../x" },
		"no cgroup v2":    func(j *JailerConfig) { j.CgroupRoot = dir },
		"empty UID range": func(j *JailerConfig) { j.UIDCount = 0 },
	} {
		j := good()
		mut(j)
		if err := (Config{Jailer: j}).Validate(); err == nil {
			t.Errorf("%s: Validate accepted it", name)
		}
	}
}

func TestCheckUIDRange(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("subuid", "allan:100000:65536\n# c\n")
	write("subgid", "allan:100000:65536\n")
	write("passwd", "root:x:0:0::/root:/bin/sh\nnobody:x:65534:65534::/:/bin/false\n")
	write("group", "root:x:0:\n")
	if err := CheckUIDRange(700000000, 4096, dir); err != nil {
		t.Errorf("default range refused: %v", err)
	}
	for _, c := range []struct{ base, count int }{{100000, 4096}, {90000, 20000}, {165535, 10}, {65000, 1000}} {
		if err := CheckUIDRange(c.base, c.count, dir); err == nil {
			t.Errorf("range %v overlaps subuid/passwd, accepted", c)
		}
	}
	if err := CheckUIDRange(165536, 10, dir); err != nil {
		t.Errorf("range just after subuid refused: %v", err)
	}
	write("subgid", "bob:699999000:2000\n")
	if err := CheckUIDRange(700000000, 4096, dir); err == nil {
		t.Error("overlap with subgid accepted")
	}
	write("subgid", "")
	write("group", "vm:x:700000010:\n")
	if err := CheckUIDRange(700000000, 4096, dir); err == nil {
		t.Error("an id of /etc/group inside the range accepted")
	}
}
