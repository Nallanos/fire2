package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github/nallanos/fire2/internal/packages/shim"
)

const (
	idA = "11111111-1111-4111-8111-111111111111"
	idB = "22222222-2222-4222-8222-222222222222"
	idC = "33333333-3333-4333-8333-333333333333"
)

func TestUIDPool(t *testing.T) {
	p := NewUIDPool(100000, 2)
	a, _ := p.Acquire(idA)
	b, _ := p.Acquire(idB)
	if a != 100000 || b != 100001 {
		t.Fatalf("got %d, %d: lowest free first", a, b)
	}
	if again, _ := p.Acquire(idA); again != a {
		t.Errorf("a sandbox keeps its UID: %d then %d", a, again)
	}
	if _, err := p.Acquire(idC); err == nil {
		t.Error("an exhausted pool must refuse")
	}
	p.Release(idA)
	if c, err := p.Acquire(idC); err != nil || c != a {
		t.Errorf("a released UID is reused: %d, %v", c, err)
	}
	if err := p.Adopt(idA, b); err == nil {
		t.Error("adopting a UID held by another sandbox must fail")
	}
}

// A restarted worker adopts the UIDs of the VMs it finds, from jail.json or,
// failing that, from the owner of the jail.
func TestUIDPoolScan(t *testing.T) {
	base, root := t.TempDir(), t.TempDir()
	l := JailLayout{ChrootBase: filepath.Join(root, "jail"), ExecFile: "/x/firecracker", CgroupRoot: filepath.Join(root, "cg"), ParentCgroup: "fire2"}
	dir := filepath.Join(base, idA)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	j := l.Jail(idA)
	j.UID = 100005
	if err := shim.WriteJail(dir, j); err != nil {
		t.Fatal(err)
	}
	p := NewUIDPool(100000, 16)
	if errs := p.Scan(base, l); len(errs) != 0 {
		t.Fatal(errs)
	}
	if uid, ok := p.Lookup(idA); !ok || uid != 100005 {
		t.Fatalf("Lookup = %d, %v", uid, ok)
	}
	if got, _ := p.Acquire(idB); got != 100000 {
		t.Errorf("new sandbox got %d", got)
	}
	for uid := 100001; uid < 100005; uid++ {
		_, _ = p.Acquire("x" + string(rune('a'+uid-100001)))
	}
	if got, _ := p.Acquire("last"); got == 100005 {
		t.Error("the adopted UID was handed out")
	}
}

func TestJailLayoutListIDs(t *testing.T) {
	root := t.TempDir()
	l := JailLayout{ChrootBase: filepath.Join(root, "jail"), ExecFile: "/x/firecracker", CgroupRoot: filepath.Join(root, "cg"), ParentCgroup: "fire2"}
	for _, d := range []string{
		filepath.Join(l.ChrootBase, "firecracker", idA),
		filepath.Join(l.CgroupRoot, "fire2", idB),
		filepath.Join(l.CgroupRoot, "fire2", "not-a-sandbox"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := l.ListIDs()
	if len(got) != 2 || got[0] != idA || got[1] != idB {
		t.Errorf("ListIDs = %v", got)
	}
}

func TestLinkKernel(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "vmlinux")
	if err := os.WriteFile(src, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "jail-vmlinux")
	if err := linkKernel(link, dst); err != nil { // through a symlink
		t.Fatal(err)
	}
	a, _ := os.Stat(src)
	b, _ := os.Stat(dst)
	if !os.SameFile(a, b) {
		t.Error("a readable kernel must be a hard link, not a copy")
	}

	// Not world readable: the VM's UID could not read a link to it.
	priv := filepath.Join(dir, "private")
	if err := os.WriteFile(priv, []byte("kernel"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst2 := filepath.Join(dir, "jail-private")
	if err := linkKernel(priv, dst2); err != nil {
		t.Fatal(err)
	}
	c, _ := os.Stat(dst2)
	d, _ := os.Stat(priv)
	if os.SameFile(c, d) || c.Mode().Perm() != 0o444 {
		t.Errorf("an unreadable kernel is copied read-only: same=%v mode=%v", os.SameFile(c, d), c.Mode().Perm())
	}
}

// A sandbox directory from before the jailer, reaped by a worker that has the
// jailer on: nothing of its own to kill, no jail nor cgroup, no error.
func TestReapPreJailerSandbox(t *testing.T) {
	base, root := t.TempDir(), t.TempDir()
	l := JailLayout{ChrootBase: filepath.Join(root, "jail"), ExecFile: "/x/firecracker", CgroupRoot: filepath.Join(root, "cg"), ParentCgroup: "fire2"}
	dir := filepath.Join(base, idA)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var removed []string
	if err := ReapSandbox(base, idA, &l, func(id string) error { removed = append(removed, id); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the directory is left")
	}
	if len(removed) != 1 {
		t.Errorf("volume removals: %v", removed)
	}
}

// A jail and a cgroup whose sandbox directory is gone are removed by layout.
func TestReapJailWithoutDirectory(t *testing.T) {
	base, root := t.TempDir(), t.TempDir()
	l := JailLayout{ChrootBase: filepath.Join(root, "jail"), ExecFile: "/x/firecracker", CgroupRoot: filepath.Join(root, "cg"), ParentCgroup: "fire2"}
	j := l.Jail(idA)
	for _, d := range []string{filepath.Join(j.Root(), "dev"), j.CgroupDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := ReapSandbox(base, idA, &l, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{j.Dir(), j.CgroupDir()} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s is left", p)
		}
	}
}

// Spawn refuses a request without jail settings: nothing outside this
// package's tests can start a VM unconfined.
func TestSpawnRefusesWithoutJail(t *testing.T) {
	t.Setenv("FIRECRACKER_SANDBOX_DIR", t.TempDir())
	c, err := NewClient("6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c09")
	if err != nil {
		t.Fatal(err)
	}
	err = c.Spawn(SpawnRequest{ShimPath: "/nonexistent", FirecrackerPath: "/nonexistent", KernelPath: "/k", RootDrivePath: "/d"})
	if err == nil || !strings.Contains(err.Error(), "outside the jailer") {
		t.Fatalf("Spawn without a jail = %v, want a refusal", err)
	}
	if _, err := os.Stat(shim.Path(c.Dir, shim.ConfigFile)); err == nil {
		t.Error("a VM config was written")
	}
}
