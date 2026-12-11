package shim

import (
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testID = "11111111-1111-4111-8111-111111111111"

func testJail(t *testing.T) Jail {
	t.Helper()
	root := t.TempDir()
	return Jail{
		Jailer: "/opt/jailer", ExecFile: "/usr/local/bin/firecracker", ID: testID, UID: 100007,
		ChrootBase: filepath.Join(root, "jail"), CgroupRoot: filepath.Join(root, "cg"), ParentCgroup: "fire2",
		Cgroup: []string{"memory.max=1", "pids.max=9"}, NoFile: 2048,
	}
}

func TestJailPathsAndArgs(t *testing.T) {
	j := Jail{Jailer: "/j", ExecFile: "/usr/local/bin/firecracker", ID: testID, UID: 100007,
		ChrootBase: "/srv/jailer", CgroupRoot: "/sys/fs/cgroup", ParentCgroup: "fire2",
		Cgroup: []string{"memory.max=1", "pids.max=9"}, NoFile: 2048, FSize: 67108864}
	if got, want := j.Root(), "/srv/jailer/firecracker/"+testID+"/root"; got != want {
		t.Errorf("Root = %s, want %s", got, want)
	}
	if got, want := j.CgroupDir(), "/sys/fs/cgroup/fire2/"+testID; got != want {
		t.Errorf("CgroupDir = %s, want %s", got, want)
	}
	want := []string{
		"--id", testID, "--exec-file", "/usr/local/bin/firecracker", "--uid", "100007", "--gid", "100007",
		"--chroot-base-dir", "/srv/jailer", "--cgroup-version", "2", "--parent-cgroup", "fire2",
		"--cgroup", "memory.max=1", "--cgroup", "pids.max=9", "--resource-limit", "no-file=2048", "--resource-limit", "fsize=67108864",
		"--", "--api-sock", "/firecracker.sock", "--config-file", "/vm.json",
	}
	if got := j.jailerArgs(); !slices.Equal(got, want) {
		t.Errorf("jailerArgs =\n%v\nwant\n%v", got, want)
	}
	// Firecracker is never started without its seccomp filter.
	if slices.Contains(j.jailerArgs(), "--no-seccomp") {
		t.Error("--no-seccomp")
	}
}

func TestJailFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if j, err := ReadJail(dir); j != nil || err != nil {
		t.Fatalf("a sandbox without jail.json predates the jailer: got %v, %v", j, err)
	}
	want := testJail(t)
	if err := WriteJail(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadJail(dir)
	if err != nil || got == nil || got.UID != want.UID || got.Root() != want.Root() || !slices.Equal(got.Cgroup, want.Cgroup) {
		t.Fatalf("ReadJail = %+v, %v; want %+v", got, err, want)
	}
	if err := os.WriteFile(Path(dir, JailFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJail(dir); err == nil {
		t.Error("a corrupt jail.json must be an error, not a legacy sandbox")
	}
}

// fakeCgroup makes j's cgroup directory hold a process, as the kernel lists it.
func fakeCgroup(t *testing.T, j Jail) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if err := os.MkdirAll(j.CgroupDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(j.CgroupDir(), "cgroup.procs"), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func waited(cmd *exec.Cmd) chan error {
	ch := make(chan error, 1)
	go func() { ch <- cmd.Wait() }()
	return ch
}

// Without cgroup.kill (kernel older than 5.14) the processes are killed one by one.
func TestKillCgroupWithoutCgroupKill(t *testing.T) {
	j := testJail(t)
	cmd := fakeCgroup(t, j)
	done := waited(cmd)
	if err := j.KillCgroup(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("the process exited normally, it should have been killed")
	}
}

func TestKillCgroupWithCgroupKill(t *testing.T) {
	j := testJail(t)
	if err := os.MkdirAll(j.CgroupDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(j.CgroupDir(), "cgroup.kill"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := j.KillCgroup(); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(j.CgroupDir(), "cgroup.kill")); string(raw) != "1" {
		t.Errorf("cgroup.kill = %q, want 1", raw)
	}
}

func TestKillCgroupMissingIsNotAnError(t *testing.T) {
	if err := testJail(t).KillCgroup(); err != nil {
		t.Fatal(err)
	}
}

// A VM does not die with its shim under the jailer: a handle that sees the
// shim die kills the cgroup.
func TestHandleKillsTheCgroupWhenTheShimDies(t *testing.T) {
	j := testJail(t)
	dir := t.TempDir()
	if err := WriteJail(dir, j); err != nil {
		t.Fatal(err)
	}
	cmd := fakeCgroup(t, j)
	done := waited(cmd)
	client, server := net.Pipe()
	h := newHandle(dir, 1, client)
	server.Close() // the shim dies without a word
	<-h.Done()
	if h.err == nil {
		t.Fatal("a shim that died must be reported as an error")
	}
	if err := <-done; err == nil {
		t.Fatal("the VM survived the death of its shim")
	}
}

// Close is the worker letting go of a VM that lives on: it must not kill it.
func TestHandleCloseLeavesTheVM(t *testing.T) {
	j := testJail(t)
	dir := t.TempDir()
	if err := WriteJail(dir, j); err != nil {
		t.Fatal(err)
	}
	cmd := fakeCgroup(t, j)
	client, _ := net.Pipe()
	h := newHandle(dir, 1, client)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	<-h.Done()
	if !alive(cmd.Process.Pid) {
		t.Fatal("Close killed the VM")
	}
}

// A sandbox directory from before the jailer: no jail.json, nothing to kill
// but the shim, and no cgroup involved.
func TestPreJailerSandboxHasNoJail(t *testing.T) {
	h, dir := spawn(t, "run")
	if h.jail != nil {
		t.Fatal("a handle of a sandbox without jail.json has a jail")
	}
	if j, err := ReadJail(dir); j != nil || err != nil {
		t.Fatalf("ReadJail = %v, %v", j, err)
	}
	if err := h.Stop(5 * time.Second); err != nil {
		t.Fatal(err)
	}
}

// Without jail.json the shim refuses to start Firecracker (and says so in
// shim.exit = -1): a sandbox directory that lost its jail settings must not
// boot unconfined. -unconfined is the tests' escape hatch.
func TestShimRefusesWithoutJail(t *testing.T) {
	t.Setenv(helperEnv, "1")
	t.Setenv(fakeModeEnv, "run")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	h, err := Spawn(self, dir, self) // what the worker calls: no -unconfined
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	code, err := waitDone(t, h)
	if err != nil || code != -1 {
		t.Fatalf("Wait = %d, %v; want -1: the shim must refuse", code, err)
	}
	if code, err := readExit(dir); err != nil || code != -1 {
		t.Fatalf("shim.exit = %d, %v; want -1", code, err)
	}
	if _, err := os.Stat(Path(dir, VMLogFile)); err == nil {
		t.Error("Firecracker was started (firecracker.log exists)")
	}
}

// Spawn, the worker's way in, never passes -unconfined; and nothing outside
// tests calls SpawnUnconfined or names the flag.
func TestNoProductionCallerSpawnsUnconfined(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// The definitions themselves, and runtime.Client.Spawn, whose only way
		// to reach SpawnUnconfined is SpawnRequest.unconfined, unexported: set
		// by runtime's own tests, unreachable from the worker.
		switch rel, _ := filepath.Rel(root, path); rel {
		case "internal/packages/shim/client.go", "internal/packages/shim/server.go", "internal/packages/runtime/client.go":
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, w := range []string{"SpawnUnconfined", "UnconfinedFlag", "-unconfined"} {
			if strings.Contains(string(raw), w) {
				t.Errorf("%s mentions %s: only tests may run a VM unconfined", path, w)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Spawn itself.
	src, _ := os.ReadFile("client.go")
	if !strings.Contains(string(src), "return spawnShim(shimPath, dir, firecrackerPath, false)") {
		t.Error("Spawn must pass unconfined=false")
	}
}
