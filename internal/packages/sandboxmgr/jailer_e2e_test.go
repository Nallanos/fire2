//go:build jailer_e2e

package sandboxmgr

// End-to-end tests of the jailer on a real host: a real Manager, real
// Firecracker VMs, a real thin pool. They need root and KVM, so they are not
// part of `go test ./...`. See docs/ARCHITECTURE.md ("Isolation of a VM") for
// the command that runs them, and the environment they read.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	runtimeClient "github/nallanos/fire2/internal/packages/runtime"
	"github/nallanos/fire2/internal/packages/shim"
	"github/nallanos/fire2/internal/packages/thin"
)

func e2eConfig(t *testing.T) Config {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	cfg := ConfigFromEnv()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the jailer is not configured: %v", err)
	}
	return cfg
}

// e2eManager is a worker process: a Manager over cfg. cancel ends it the way a
// worker restart does: VMs and shims live on.
func e2eManager(t *testing.T, cfg Config) (*Manager, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m := New(ctx, cfg)
	t.Cleanup(cancel)
	return m, cancel
}

func e2eCreate(t *testing.T, m *Manager, id string) {
	t.Helper()
	vcpus, _ := strconv.Atoi(os.Getenv("FIRE2_E2E_VCPU")) // default 1
	if vcpus == 0 {
		vcpus = 1
	}
	if err := m.Create(CreateInput{ID: id, VcpuCount: int32(vcpus), MemSizeMib: 256}); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// e2eExec runs `echo ok`, retrying while the guest's agent comes up.
func e2eExec(t *testing.T, m *Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := m.Exec(ctx, &Command{SandboxID: id, Argv: []string{"echo", "ok"}, Env: map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin"}})
		cancel()
		if err == nil && res.ExitCode == 0 && string(res.Stdout) == "ok\n" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("exec in %s: %v %+v", id, err, res)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// e2eCleanup removes whatever a failed test leaves.
func e2eCleanup(t *testing.T, cfg Config, ids ...string) {
	t.Cleanup(func() {
		for _, id := range ids {
			if err := cfg.reap(id); err != nil {
				t.Logf("cleanup %s: %v", id, err)
			}
		}
	})
}

// firecrackerPIDs returns the host PIDs of the processes of sandbox id's VM
// (its cgroup).
func cgroupPIDs(cfg Config, id string) []int {
	j := cfg.Jailer.jail(cfg.FirecrackerPath, id, 0, 1, 256)
	raw, _ := os.ReadFile(filepath.Join(j.CgroupDir(), "cgroup.procs"))
	var pids []int
	for _, f := range strings.Fields(string(raw)) {
		n, _ := strconv.Atoi(f)
		pids = append(pids, n)
	}
	return pids
}

// assertB1 checks nothing of sandbox id is left: process, jail, cgroup,
// volume, directory; and that its UID is free again.
func assertB1(t *testing.T, cfg Config, id string) {
	t.Helper()
	j := cfg.Jailer.jail(cfg.FirecrackerPath, id, 0, 1, 256)
	if pids := cgroupPIDs(cfg, id); len(pids) != 0 {
		t.Errorf("B1 %s: processes left in the cgroup: %v", id, pids)
	}
	procs, _ := os.ReadDir("/proc")
	for _, p := range procs {
		raw, err := os.ReadFile("/proc/" + p.Name() + "/cmdline")
		if err == nil && strings.Contains(string(raw), id) {
			t.Errorf("B1 %s: process %s left: %q", id, p.Name(), raw)
		}
	}
	for what, path := range map[string]string{
		"jail":    j.Dir(),
		"cgroup":  j.CgroupDir(),
		"volume":  thin.VolumePath(id),
		"sandbox": filepath.Join(cfg.BaseDir, id),
	} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("B1 %s: %s left: %s", id, what, path)
		}
	}
	if out, _ := exec.Command("dmsetup", "ls").Output(); strings.Contains(string(out), id) {
		t.Errorf("B1 %s: dm volume left:\n%s", id, out)
	}
	if uid, ok := cfg.Jailer.UIDs.Lookup(id); ok {
		t.Errorf("B1 %s: its UID %d is still held", id, uid)
	}
	t.Logf("B1 %s: no process, jail, cgroup, volume nor directory left", id)
}

func status(t *testing.T, pid int) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok {
			m[k] = strings.TrimSpace(v)
		}
	}
	return m
}

func ns(pid int, kind string) string {
	l, _ := os.Readlink(fmt.Sprintf("/proc/%d/ns/%s", pid, kind))
	return l
}

func cg(cfg Config, id, file string) string {
	j := cfg.Jailer.jail(cfg.FirecrackerPath, id, 0, 1, 256)
	raw, _ := os.ReadFile(filepath.Join(j.CgroupDir(), file))
	return strings.TrimSpace(string(raw))
}

func fcPID(t *testing.T, cfg Config, id string) int {
	t.Helper()
	pids := cgroupPIDs(cfg, id)
	if len(pids) != 1 {
		t.Fatalf("cgroup of %s holds %v, want exactly one process", id, pids)
	}
	return pids[0]
}

// TestJailerConfinement checks A1..A12 on two live VMs.
func TestJailerConfinement(t *testing.T) {
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	a, b := uuid.NewString(), uuid.NewString()
	e2eCleanup(t, cfg, a, b)
	e2eCreate(t, m, a)
	e2eCreate(t, m, b)
	e2eExec(t, m, a)
	e2eExec(t, m, b)

	uids := map[string]int{}
	for _, id := range []string{a, b} {
		pid := fcPID(t, cfg, id)
		st := status(t, pid)
		j, err := shim.ReadJail(filepath.Join(cfg.BaseDir, id))
		if err != nil || j == nil {
			t.Fatalf("no jail.json for %s: %v", id, err)
		}
		uids[id] = j.UID
		uid := strconv.Itoa(j.UID)
		// A1
		for _, k := range []string{"Uid", "Gid"} {
			if st[k] != strings.Join([]string{uid, uid, uid, uid}, "\t") {
				t.Errorf("A1 %s: %s = %q, want 4x %s", id, k, st[k], uid)
			}
		}
		if j.UID < 100000 && cfg.Jailer.UIDBase >= 100000 {
			t.Errorf("A1: uid %d < 100000", j.UID)
		}
		for _, f := range []string{"/etc/passwd", "/etc/group"} {
			raw, _ := os.ReadFile(f)
			for _, l := range strings.Split(string(raw), "\n") {
				if strings.Split(l, ":")[0] != "" && len(strings.Split(l, ":")) > 2 && strings.Split(l, ":")[2] == uid {
					t.Errorf("A1: uid %s is in %s: %s", uid, f, l)
				}
			}
		}
		// A2
		for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
			if st[k] != "0000000000000000" {
				t.Errorf("A2 %s: %s = %s", id, k, st[k])
			}
		}
		// A3
		if st["NoNewPrivs"] != "1" || st["Seccomp"] != "2" {
			t.Errorf("A3 %s: NoNewPrivs=%s Seccomp=%s", id, st["NoNewPrivs"], st["Seccomp"])
		}
		if n, _ := strconv.Atoi(st["Seccomp_filters"]); n < 1 {
			t.Errorf("A3 %s: Seccomp_filters=%s", id, st["Seccomp_filters"])
		}
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if strings.Contains(string(raw), "no-seccomp") || strings.Contains(string(raw), "seccomp-filter") {
			t.Errorf("A3 %s: custom seccomp in %q", id, raw)
		}
		// A4
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/root", pid))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		want := []string{"dev", "exec.sock", "firecracker", "firecracker.pid", "firecracker.sock", "rootfs", "run", "vm.json", "vmlinux"}
		if strings.Join(names, " ") != strings.Join(want, " ") {
			t.Errorf("A4 %s: jail holds %v, want %v", id, names, want)
		}
		devs, _ := os.ReadDir(fmt.Sprintf("/proc/%d/root/dev", pid))
		var dn []string
		for _, e := range devs {
			dn = append(dn, e.Name())
			if e.IsDir() {
				sub, _ := os.ReadDir(fmt.Sprintf("/proc/%d/root/dev/%s", pid, e.Name()))
				for _, s := range sub {
					dn = append(dn, e.Name()+"/"+s.Name())
				}
			}
		}
		sort.Strings(dn)
		t.Logf("A4 %s: root=%v dev=%v", id, names, dn)
		// A5
		var rst, vst syscall.Stat_t
		if err := syscall.Stat(fmt.Sprintf("/proc/%d/root/rootfs", pid), &rst); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Stat(thin.VolumePath(id), &vst); err != nil {
			t.Fatal(err)
		}
		if rst.Mode&syscall.S_IFMT != syscall.S_IFBLK || rst.Rdev != vst.Rdev || int(rst.Uid) != j.UID || rst.Mode&0o7777 != 0o600 {
			t.Errorf("A5 %s: rootfs mode=%o rdev=%x uid=%d, volume rdev=%x", id, rst.Mode, rst.Rdev, rst.Uid, vst.Rdev)
		}
		// A6
		var jst syscall.Stat_t
		_ = syscall.Stat(j.Root(), &jst)
		if jst.Mode&0o007 != 0 {
			t.Errorf("A6 %s: jail root mode %o has others rights", id, jst.Mode)
		}
		var kst syscall.Stat_t
		_ = syscall.Stat(filepath.Join(j.Root(), "vmlinux"), &kst)
		if int(kst.Uid) == j.UID || kst.Mode&0o022 != 0 {
			t.Errorf("A6 %s: kernel writable by the VM: uid=%d mode=%o", id, kst.Uid, kst.Mode)
		}
		// A7, A8, A9
		for _, k := range []string{"mnt", "net", "pid"} {
			if ns(pid, k) == ns(1, k) {
				t.Errorf("A7-9 %s: same %s namespace as PID 1", id, k)
			}
		}
		out, err := exec.Command("nsenter", fmt.Sprintf("--net=/proc/%d/ns/net", pid), "ip", "-o", "link").Output()
		links := strings.Fields(string(out))
		if err != nil || strings.Count(string(out), "\n") != 1 || !strings.Contains(string(out), ": lo:") {
			t.Errorf("A8 %s: links %q (%v)", id, out, err)
		}
		_ = links
		nspid := strings.Fields(st["NSpid"])
		if len(nspid) != 2 {
			t.Errorf("A9 %s: NSpid = %v", id, nspid)
		} else if nspid[1] != "1" {
			t.Logf("A9 %s: NSpid = %v (last is not 1: the jailer wrapper of the lab, fcwrap, is PID 1)", id, nspid)
		}
		// A10
		cgl, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		if strings.TrimSpace(string(cgl)) != "0::/"+cfg.Jailer.ParentCgroup+"/"+id {
			t.Errorf("A10 %s: /proc/pid/cgroup = %q", id, cgl)
		}
		mem := cg(cfg, id, "memory.max")
		t.Logf("A10 %s: memory.max=%s swap.max=%s cpu.max=%q pids.max=%s pids.current=%s memory.current=%s",
			id, mem, cg(cfg, id, "memory.swap.max"), cg(cfg, id, "cpu.max"), cg(cfg, id, "pids.max"), cg(cfg, id, "pids.current"), cg(cfg, id, "memory.current"))
		if mem != strconv.Itoa((256+cfg.Jailer.MemMarginMiB)<<20) || cg(cfg, id, "memory.swap.max") != "0" || cg(cfg, id, "cpu.max") != "100000 100000" {
			t.Errorf("A10 %s: limits not as configured", id)
		}
		if p := cg(cfg, id, "pids.max"); p == "max" || p == "" {
			t.Errorf("A10 %s: pids.max = %q", id, p)
		}
		// A11
		lim, _ := os.ReadFile(fmt.Sprintf("/proc/%d/limits", pid))
		for _, l := range strings.Split(string(lim), "\n") {
			if strings.HasPrefix(l, "Max open files") {
				t.Logf("A11 %s: %s", id, strings.Join(strings.Fields(l), " "))
				if !strings.Contains(l, strconv.Itoa(cfg.Jailer.NoFile)) {
					t.Errorf("A11 %s: %s", id, l)
				}
			}
		}
	}
	if uids[a] == uids[b] {
		t.Errorf("A1: both VMs run as uid %d", uids[a])
	}
	// A12: A's identity against B.
	ja, _ := shim.ReadJail(filepath.Join(cfg.BaseDir, a))
	jb, _ := shim.ReadJail(filepath.Join(cfg.BaseDir, b))
	as := func(args ...string) error {
		u := strconv.Itoa(ja.UID)
		return exec.Command("setpriv", append([]string{"--reuid=" + u, "--regid=" + u, "--clear-groups"}, args...)...).Run()
	}
	for what, args := range map[string][]string{
		"read B's rootfs": {"head", "-c", "1", filepath.Join(jb.Root(), "rootfs")},
		"list B's jail":   {"ls", jb.Root()},
		"kill -0 B":       {"kill", "-0", strconv.Itoa(fcPID(t, cfg, b))},
	} {
		if err := as(args...); err == nil {
			t.Errorf("A12: as A, %q succeeded", what)
		} else {
			t.Logf("A12: as uid %d, %s: %v", ja.UID, what, err)
		}
	}
	for _, id := range []string{a, b} {
		if err := m.Remove(id); err != nil {
			t.Errorf("remove %s: %v", id, err)
		}
		assertB1(t, cfg, id)
	}
}

// TestJailerCreateExecDeleteLoop is C2: ten create → exec → delete, no leak.
func TestJailerCreateExecDeleteLoop(t *testing.T) {
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	for i := range 10 {
		id := uuid.NewString()
		e2eCleanup(t, cfg, id)
		e2eCreate(t, m, id)
		e2eExec(t, m, id)
		if err := m.Remove(id); err != nil {
			t.Fatalf("round %d: remove: %v", i, err)
		}
		assertB1(t, cfg, id)
	}
}

// TestJailerHelperWorker is not a test: it is the worker process the others
// start (and kill) to play a worker that crashes. It creates the VMs of
// FIRE2_E2E_IDS, then waits for ever.
func TestJailerHelperWorker(t *testing.T) {
	ids := os.Getenv("FIRE2_E2E_IDS")
	if ids == "" {
		t.Skip("helper process only")
	}
	cfg := ConfigFromEnv()
	m, _ := e2eManager(t, cfg)
	for _, id := range strings.Split(ids, ",") {
		e2eCreate(t, m, id)
		e2eExec(t, m, id)
	}
	fmt.Println("READY")
	select {}
}

// startWorker runs a worker process holding VMs ids, and returns a function
// that kills it with SIGKILL, as a crash does: the shims and VMs live on.
func startWorker(t *testing.T, env []string, ids ...string) (crash func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestJailerHelperWorker$", "-test.v", "-test.timeout", "10m")
	cmd.Env = append(os.Environ(), append(env, "FIRE2_E2E_IDS="+strings.Join(ids, ","))...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if sc.Text() == "READY" {
				ready <- true
				break
			}
		}
		io.Copy(io.Discard, out)
		ready <- false
	}()
	if !<-ready {
		cmd.Process.Kill()
		t.Fatal("the helper worker did not come up")
	}
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}

func killShim(t *testing.T, cfg Config, id string) int {
	t.Helper()
	raw, err := os.ReadFile(shim.Path(filepath.Join(cfg.BaseDir, id), shim.PidFile))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	return pid
}

func waitUntil(t *testing.T, d time.Duration, what string, f func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !f() {
		if time.Since(start) > d {
			t.Fatalf("after %s: %s", d, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return time.Since(start)
}

// TestJailerB2 kills the shim of a live VM while the worker lives.
func TestJailerB2ShimKilledWorkerAlive(t *testing.T) {
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	e2eCreate(t, m, id)
	e2eExec(t, m, id)
	pid := fcPID(t, cfg, id)
	killShim(t, cfg, id)
	d := waitUntil(t, 30*time.Second, "the VM still runs", func() bool { return len(cgroupPIDs(cfg, id)) == 0 })
	t.Logf("B2: firecracker %d killed %s after its shim", pid, d)
	if err := m.Remove(id); err != nil {
		t.Fatal(err)
	}
	assertB1(t, cfg, id)
}

// TestJailerB3 kills the shim while no worker runs, then restarts the worker.
func TestJailerB3ShimKilledWorkerStopped(t *testing.T) {
	cfg := e2eConfig(t)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	crash := startWorker(t, nil, id)
	crash() // the worker is gone
	time.Sleep(200 * time.Millisecond)
	pid := fcPID(t, cfg, id)
	killShim(t, cfg, id)
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
		t.Fatalf("B3: the VM did not survive its shim, nothing to prove: %v", err)
	}
	t.Logf("B3: firecracker %d is an orphan (shim killed, no worker)", pid)

	cfg2 := ConfigFromEnv() // a new process: a new UID pool
	m2, _ := e2eManager(t, cfg2)
	n, err := m2.Recover()
	if err != nil || n != 0 {
		t.Fatalf("Recover = %d, %v; want 0 adopted", n, err)
	}
	assertB1(t, cfg2, id)
}

// TestJailerB4 restarts the worker with a live VM.
func TestJailerB4WorkerRestart(t *testing.T) {
	cfg := e2eConfig(t)
	id, other := uuid.NewString(), uuid.NewString()
	e2eCleanup(t, cfg, id, other)
	startWorker(t, nil, id)()
	j1, _ := shim.ReadJail(filepath.Join(cfg.BaseDir, id))

	cfg2 := ConfigFromEnv()
	m2, _ := e2eManager(t, cfg2)
	n, err := m2.Recover()
	if err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v; want 1", n, err)
	}
	e2eExec(t, m2, id)
	e2eCreate(t, m2, other)
	e2eExec(t, m2, other)
	j2, _ := shim.ReadJail(filepath.Join(cfg.BaseDir, other))
	if j1.UID == j2.UID {
		t.Fatalf("B4: uid %d reassigned to a new VM", j1.UID)
	}
	t.Logf("B4: recovered VM keeps uid %d, exec still works, new VM got uid %d", j1.UID, j2.UID)
	for _, x := range []string{id, other} {
		if err := m2.Remove(x); err != nil {
			t.Fatal(err)
		}
		assertB1(t, cfg2, x)
	}
}

// TestJailerB5 replays a create over the jail and cgroup an earlier attempt of
// the same ID left.
func TestJailerB5SameIDAgain(t *testing.T) {
	cfg := e2eConfig(t)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	startWorker(t, nil, id)()
	// What a crashed attempt leaves: no VM, but the jail, the cgroup... and no
	// volume nor directory (cleaned up by the failure path).
	if _, err := shim.ReadJail(filepath.Join(cfg.BaseDir, id)); err != nil {
		t.Fatal(err)
	}
	j := cfg.Jailer.jail(cfg.FirecrackerPath, id, 0, 1, 256)
	killShim(t, cfg, id)
	if err := j.Kill(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := cfg.RemoveVolume(id); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(cfg.BaseDir, id)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{j.Dir(), j.CgroupDir()} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("B5: setup: %s should be left: %v", p, err)
		}
	}
	cfg2 := ConfigFromEnv()
	m2, _ := e2eManager(t, cfg2)
	e2eCreate(t, m2, id)
	e2eExec(t, m2, id)
	t.Logf("B5: create over a left jail %s and cgroup %s worked", j.Dir(), j.CgroupDir())
	if err := m2.Remove(id); err != nil {
		t.Fatal(err)
	}
	assertB1(t, cfg2, id)
}

// TestJailerB6 is `worker -reap-all` (Config.ReapAll) with live VMs.
func TestJailerB6ReapAll(t *testing.T) {
	cfg := e2eConfig(t)
	ids := []string{uuid.NewString(), uuid.NewString()}
	e2eCleanup(t, cfg, ids...)
	startWorker(t, nil, ids...)()
	for _, id := range ids {
		if len(cgroupPIDs(cfg, id)) != 1 {
			t.Fatalf("B6: no live VM for %s", id)
		}
	}
	if err := cfg.ReapAll(); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		assertB1(t, cfg, id)
	}
}

// launchLegacy starts a VM the way a worker from before the jailer did: a
// thin volume, a vm.json, and an old-style shim running Firecracker straight
// (no jail.json, no namespace, no cgroup). A current worker cannot do that
// (the jailer is mandatory), so the test goes through the shim's test-only
// path, shim.SpawnUnconfined. Returns once Firecracker answers on its API.
func launchLegacy(t *testing.T, cfg Config, id, legacyFC string) {
	t.Helper()
	kernel, err := cfg.kernelPath()
	if err != nil {
		t.Fatal(err)
	}
	bootArgs, err := cfg.bootArgs()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := cfg.pool()
	if err != nil {
		t.Fatal(err)
	}
	c, err := runtimeClient.NewClient(id)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := pool.CreateVolume(id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"boot-source":    map[string]any{"kernel_image_path": kernel, "boot_args": bootArgs},
		"drives":         []map[string]any{{"drive_id": "rootfs", "path_on_host": drive, "is_root_device": true}},
		"machine-config": map[string]any{"vcpu_count": 1, "mem_size_mib": 256},
		"vsock":          map[string]any{"uds_path": shim.Path(c.Dir, "exec.sock"), "guest_cid": 3},
	})
	if err := os.WriteFile(shim.Path(c.Dir, shim.ConfigFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := shim.SpawnUnconfined(cfg.ShimPath, c.Dir, legacyFC)
	if err != nil {
		t.Fatal(err)
	}
	_ = h.Close() // the worker "dies": the shim and the VM live on
	ac, err := runtimeClient.Attach(id)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 60*time.Second, "the legacy VM runs", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		st, err := ac.State(ctx)
		return err == nil && st == StateRunning
	})
}

// TestJailerB7 adopts and reaps a VM that predates the jailer. A current
// worker cannot start one, so it is launched through the shim's test-only
// -unconfined path (launchLegacy), then handled by a jailer-aware worker.
func TestJailerB7LegacySandbox(t *testing.T) {
	legacyFC := os.Getenv("FIRE2_E2E_LEGACY_FIRECRACKER")
	if legacyFC == "" {
		t.Skip("FIRE2_E2E_LEGACY_FIRECRACKER (a firecracker the test shim runs unconfined) is not set")
	}
	cfg := e2eConfig(t)
	adopt, reap := uuid.NewString(), uuid.NewString()
	e2eCleanup(t, cfg, adopt, reap)
	launchLegacy(t, cfg, adopt, legacyFC)
	launchLegacy(t, cfg, reap, legacyFC)
	if j, _ := shim.ReadJail(filepath.Join(cfg.BaseDir, adopt)); j != nil {
		t.Fatal("the legacy sandbox has a jail.json")
	}
	// A shim that never answers makes Recover reap it: kill the second one.
	killShim(t, cfg, reap)

	m2, _ := e2eManager(t, cfg)
	n, err := m2.Recover()
	if err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v; want 1 (the legacy VM adopted)", n, err)
	}
	e2eExec(t, m2, adopt)
	if err := m2.Remove(adopt); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{adopt, reap} {
		assertLegacyGone(t, cfg, id)
	}
	t.Logf("B7: a sandbox without jail.json was adopted, used, and removed; another was reaped after its shim died")
}

func assertLegacyGone(t *testing.T, cfg Config, id string) {
	t.Helper()
	procs, _ := os.ReadDir("/proc")
	for _, p := range procs {
		raw, err := os.ReadFile("/proc/" + p.Name() + "/cmdline")
		if err == nil && strings.Contains(string(raw), filepath.Join(cfg.BaseDir, id)) {
			t.Errorf("B7 %s: process %s left: %q", id, p.Name(), raw)
		}
	}
	for _, p := range []string{filepath.Join(cfg.BaseDir, id), thin.VolumePath(id)} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("B7 %s: %s left", id, p)
		}
	}
}

// TestJailerB8Stop checks Stop within stopGrace, and the fallback.
func TestJailerB8Stop(t *testing.T) {
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	e2eCreate(t, m, id)
	e2eExec(t, m, id)
	start := time.Now()
	if err := m.Stop(id); err != nil {
		t.Fatal(err)
	}
	d := time.Since(start)
	if pids := cgroupPIDs(cfg, id); len(pids) != 0 {
		t.Fatalf("B8: Stop returned with %v alive", pids)
	}
	if d > 5*time.Second {
		t.Errorf("B8: Stop took %s", d)
	}
	t.Logf("B8: Stop returned after %s, cgroup empty", d)
	if err := m.Remove(id); err != nil {
		t.Fatal(err)
	}
	assertB1(t, cfg, id)

	// The fallback: a shim that does not answer SIGTERM (stopped), so Stop
	// kills it, and with it the VM, through the cgroup.
	id2 := uuid.NewString()
	e2eCleanup(t, cfg, id2)
	e2eCreate(t, m, id2)
	e2eExec(t, m, id2)
	raw, _ := os.ReadFile(shim.Path(filepath.Join(cfg.BaseDir, id2), shim.PidFile))
	spid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	_ = syscall.Kill(spid, syscall.SIGSTOP)
	start = time.Now()
	if err := m.Stop(id2); err != nil {
		t.Fatal(err)
	}
	if pids := cgroupPIDs(cfg, id2); len(pids) != 0 {
		t.Fatalf("B8 fallback: Stop returned with %v alive", pids)
	}
	t.Logf("B8 fallback: shim frozen, Stop killed shim and VM after %s", time.Since(start))
	if err := m.Remove(id2); err != nil {
		t.Fatal(err)
	}
	assertB1(t, cfg, id2)
}

// TestJailerLatency is C3: create → first exec, p50 over 10 runs, jailed. There
// is no unjailed run to compare with any more (the jailer is mandatory): the
// figures measured against one, before it went, are in the sandboxmgr CLAUDE.md.
func TestJailerLatency(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	var ds []time.Duration
	for range 10 {
		id := uuid.NewString()
		e2eCleanup(t, cfg, id)
		start := time.Now()
		e2eCreate(t, m, id)
		e2eExec(t, m, id)
		ds = append(ds, time.Since(start))
		if err := m.Remove(id); err != nil {
			t.Fatal(err)
		}
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	t.Logf("LATENCY create→exec: p50=%s min=%s max=%s all=%v", (ds[4]+ds[5])/2, ds[0], ds[9], ds)
}

var _ = runtimeClient.IsSandboxID

// TestJailerMeasureLimits is how memory.max's margin and pids.max were chosen:
// it loads a guest (every page of its RAM, a burst of disk writes, many
// commands at once) and reports the peaks of memory.current and pids.current
// of the VM's cgroup. Not an assertion: read the log.
func TestJailerMeasureLimits(t *testing.T) {
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	e2eCreate(t, m, id)
	e2eExec(t, m, id)
	read := func(f string) int64 { n, _ := strconv.ParseInt(cg(cfg, id, f), 10, 64); return n }
	t.Logf("pids.current=%s memory.max=%s cpu.max=%s", cg(cfg, id, "pids.current"), cg(cfg, id, "memory.max"), cg(cfg, id, "cpu.max"))
	t.Logf("idle: memory.current=%d MiB pids.current=%d", read("memory.current")>>20, read("pids.current"))
	var peakMem, peakPids int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if v := read("memory.current"); v > peakMem {
				peakMem = v
			}
			if v := read("pids.current"); v > peakPids {
				peakPids = v
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	script := `dd if=/dev/zero of=/dev/shm/ram bs=1M count=100 2>/dev/null
dd if=/dev/zero of=/var/tmp/disk$$ bs=1M count=200 conv=fsync 2>/dev/null
cat /var/tmp/disk$$ > /dev/null
for i in 1 2 3 4 5 6 7 8; do (dd if=/dev/zero of=/var/tmp/d$$_$i bs=1M count=10 conv=fsync 2>/dev/null &) ; done
sleep 3; rm -f /var/tmp/disk$$ /var/tmp/d$$_*; free -m | head -2; exit 0`
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			res, err := m.Exec(ctx, &Command{SandboxID: id, Argv: []string{"/bin/sh", "-c", script}, Env: map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin"}})
			if err != nil || res.ExitCode != 0 || len(res.Stdout) == 0 {
				t.Logf("workload: %v %+v", err, res)
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-done
	t.Logf("PEAK memory.current=%d MiB (guest 256 MiB) pids.current=%d threads; limits memory.max=%s pids.max=%s; memory.events: %s",
		peakMem>>20, peakPids, cg(cfg, id, "memory.max"), cg(cfg, id, "pids.max"), strings.ReplaceAll(cg(cfg, id, "memory.events"), "\n", " "))
	e2eExec(t, m, id) // still alive
	if err := m.Remove(id); err != nil {
		t.Fatal(err)
	}
}

// TestJailerHold creates FIRE2_E2E_HOLD VMs (default 2), prints their IDs, keeps
// them alive until the file FIRE2_E2E_RELEASE exists, then removes them through
// the Manager. It lets an external checker (check-isolation.sh) inspect live
// VMs started by the real code path, and their removal.
func TestJailerHold(t *testing.T) {
	release := os.Getenv("FIRE2_E2E_RELEASE")
	if release == "" {
		t.Skip("FIRE2_E2E_RELEASE not set")
	}
	cfg := e2eConfig(t)
	m, _ := e2eManager(t, cfg)
	n, _ := strconv.Atoi(os.Getenv("FIRE2_E2E_HOLD"))
	if n == 0 {
		n = 2
	}
	var ids []string
	for range n {
		id := uuid.NewString()
		e2eCleanup(t, cfg, id)
		e2eCreate(t, m, id)
		e2eExec(t, m, id)
		ids = append(ids, id)
	}
	fmt.Println("HOLDING", strings.Join(ids, " "))
	for {
		if _, err := os.Stat(release); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, id := range ids {
		if err := m.Remove(id); err != nil {
			t.Errorf("remove %s: %v", id, err)
		}
	}
	fmt.Println("REMOVED")
}

// TestJailerA15ConsoleFlood: the shim owns the console. A guest that floods its
// serial port gets firecracker.log stopped at the shim's cap, and keeps working:
// exec answers during and after the flood, Firecracker is RUNNING, not wedged.
// No descriptor of Firecracker points to a host file outside its jail. RLIMIT_FSIZE
// (A14) stays as a backstop, untouched here.
func TestJailerA15ConsoleFlood(t *testing.T) {
	cfg := e2eConfig(t)
	// The emulated UART moves ~5-20 KB/s on the devbox: the 8 MiB cap would
	// take most of an hour. The mechanism is the same with a 256 KiB cap.
	const capBytes = 256 << 10
	t.Setenv("FIRE2_SHIM_CONSOLE_CAP", strconv.Itoa(capBytes))
	m, _ := e2eManager(t, cfg)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	e2eCreate(t, m, id)
	e2eExec(t, m, id)
	pid := fcPID(t, cfg, id)

	// No fd of Firecracker to a regular file or directory outside its jail.
	jailRoot := cfg.Jailer.jail(cfg.FirecrackerPath, id, 0, 1, 256).Root()
	fds, _ := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	for _, fd := range fds {
		target, _ := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
		var st syscall.Stat_t
		_ = syscall.Stat(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()), &st)
		kind := st.Mode & syscall.S_IFMT
		t.Logf("A15 fd %s -> %s (mode %o)", fd.Name(), target, kind)
		if (kind == syscall.S_IFREG || kind == syscall.S_IFDIR) && !strings.HasPrefix(target, jailRoot) {
			t.Errorf("A15: fd %s is a host file or directory outside the jail: %s", fd.Name(), target)
		}
	}

	logPath := filepath.Join(cfg.BaseDir, id, shim.VMLogFile)
	floodDone := make(chan struct{})
	go func() {
		defer close(floodDone)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		res, err := m.Exec(ctx, &Command{SandboxID: id, Argv: []string{"/bin/sh", "-c", "systemctl stop serial-getty@ttyS0.service; head -c 3000000 /dev/zero | tr '\\0' 'f' | fold -w 100 > /dev/ttyS0"}, Env: map[string]string{"PATH": "/usr/bin:/bin"}})
		t.Logf("flood exec ended: err=%v exit=%d stderr=%q", err, res.ExitCode, res.Stderr)
	}()
	var maxSize int64
	execsDuring := 0
	start := time.Now()
	capped := false
	for time.Since(start) < 4*time.Minute {
		if st, err := os.Stat(logPath); err == nil && st.Size() > maxSize {
			maxSize = st.Size()
		}
		// exec during the flood
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		res, err := m.Exec(ctx, &Command{SandboxID: id, Argv: []string{"echo", "ok"}, Env: map[string]string{"PATH": "/usr/bin:/bin"}})
		cancel()
		if err != nil || string(res.Stdout) != "ok\n" {
			t.Fatalf("A15: exec during the flood failed after %s: %v %q", time.Since(start), err, res.Stdout)
		}
		execsDuring++
		if maxSize >= capBytes {
			capped = true
			select {
			case <-floodDone:
			default:
				continue
			}
			break
		}
		time.Sleep(time.Second)
	}
	if !capped {
		t.Fatalf("A15: the flood never reached the cap (log %d bytes)", maxSize)
	}
	<-floodDone
	time.Sleep(time.Second)
	st := "?"
	for _, e := range m.Snapshot() {
		if e.SandboxId == id {
			st = e.State.String()
		}
	}
	e2eExec(t, m, id) // after the flood
	final, _ := os.Stat(logPath)
	tail, _ := exec.Command("tail", "-c", "160", logPath).Output()
	t.Logf("A15: firecracker.log final %d bytes (cap %d), peak %d; %d execs answered during the flood; state after: %s; exec after the flood: ok; log tail: %q",
		final.Size(), capBytes, maxSize, execsDuring, st, tail)
	if final.Size() > capBytes+200 {
		t.Errorf("A15: firecracker.log is %d bytes, over the cap %d", final.Size(), capBytes)
	}
	if st != StateRunning.String() {
		t.Errorf("A15: state after the flood is %s, want RUNNING", st)
	}
	if err := m.Remove(id); err != nil {
		t.Fatal(err)
	}
	assertB1(t, cfg, id)
}

// TestJailerBrokenConsolePipe observes what Firecracker does when its console
// pipe is broken (the shim was killed and no worker watches): an API request
// makes it log, i.e. write to the pipe. Documents the result; the VM is reaped
// either way (B3).
func TestJailerBrokenConsolePipe(t *testing.T) {
	cfg := e2eConfig(t)
	id := uuid.NewString()
	e2eCleanup(t, cfg, id)
	startWorker(t, nil, id)()
	time.Sleep(200 * time.Millisecond)
	pid := fcPID(t, cfg, id)
	killShim(t, cfg, id)
	time.Sleep(500 * time.Millisecond)
	alive := func() bool { return len(cgroupPIDs(cfg, id)) == 1 }
	t.Logf("broken pipe: orphan alive right after the shim's death: %v", alive())
	sock := filepath.Join(cfg.Jailer.jail(cfg.FirecrackerPath, id, 0, 1, 256).Root(), shim.APISocket)
	for i := range 3 {
		out, err := exec.Command("curl", "-s", "--max-time", "5", "--unix-socket", sock, "http://localhost/").CombinedOutput()
		time.Sleep(time.Second)
		t.Logf("broken pipe: API request %d: %v %q; Firecracker %d alive: %v", i+1, err, out, pid, alive())
	}
}
