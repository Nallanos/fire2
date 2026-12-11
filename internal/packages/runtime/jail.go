package runtime

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github/nallanos/fire2/internal/packages/shim"
)

// JailLayout says where the jailer puts a VM's jail and cgroup. It lets the
// reaper find what a sandbox left even when its directory (and so its
// jail.json) is gone.
type JailLayout struct {
	ChrootBase   string // the jailer's --chroot-base-dir
	ExecFile     string // Firecracker's binary: its name is part of the jail's path
	CgroupRoot   string // cgroup v2 mount point
	ParentCgroup string // the cgroup under which every VM's has its own
}

// Jail returns the settings of sandboxID's jail, limits and UID aside.
func (l JailLayout) Jail(sandboxID string) shim.Jail {
	return shim.Jail{ID: sandboxID, ExecFile: l.ExecFile, ChrootBase: l.ChrootBase, CgroupRoot: l.CgroupRoot, ParentCgroup: l.ParentCgroup}
}

// ListIDs returns the sandbox IDs that have a jail or a cgroup on this host,
// whatever the sandbox directories say.
func (l JailLayout) ListIDs() []string {
	seen := map[string]struct{}{}
	for _, dir := range []string{
		filepath.Join(l.ChrootBase, filepath.Base(l.ExecFile)),
		filepath.Join(l.CgroupRoot, l.ParentCgroup),
	} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() && IsSandboxID(e.Name()) {
				seen[e.Name()] = struct{}{}
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// removeJail kills what runs in j's cgroup, then removes the cgroup and the
// jail (rootfs node and sockets included). Safe on a jail that is partly or
// not built. The cgroup goes with rmdir, never RemoveAll: its files belong to
// the kernel, and the directory only goes once it is empty.
func removeJail(j shim.Jail) error {
	if j.ID == "" || !IsSandboxID(j.ID) {
		return fmt.Errorf("refusing to remove the jail of %q: not a sandbox id", j.ID)
	}
	if err := j.Kill(5 * time.Second); err != nil {
		return err
	}
	// The kernel frees a cgroup a moment after its last process is reaped.
	var err error
	for range 100 {
		if err = os.Remove(j.CgroupDir()); err == nil || errors.Is(err, os.ErrNotExist) {
			err = nil
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("remove cgroup %s: %w", j.CgroupDir(), err)
	}
	if err := os.RemoveAll(j.Dir()); err != nil {
		return fmt.Errorf("remove jail %s: %w", j.Dir(), err)
	}
	return nil
}

// buildJail builds j from scratch and fills it with what the VM needs: its
// kernel, its root drive as a device node, and its config (vmConfig, already
// written with paths seen from inside the jail). The jailer is not idempotent
// (it fails on a jail it already used: mknod of /dev/net/tun, EEXIST), and a
// create is retried: whatever an earlier attempt of the same ID left is
// removed first.
func buildJail(j shim.Jail, kernelPath, rootDrive string, vmConfig []byte) error {
	if err := removeJail(j); err != nil {
		return fmt.Errorf("clear the jail of an earlier attempt: %w", err)
	}
	if err := os.MkdirAll(j.Dir(), 0o700); err != nil {
		return fmt.Errorf("create jail: %w", err)
	}
	root := j.Root()
	if err := os.Mkdir(root, 0o700); err != nil {
		return fmt.Errorf("create jail root: %w", err)
	}
	// Firecracker creates its sockets in the root, as the VM's UID.
	if err := os.Chown(root, j.UID, j.UID); err != nil {
		return fmt.Errorf("chown jail root: %w", err)
	}
	if err := linkKernel(kernelPath, filepath.Join(root, "vmlinux")); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Stat(rootDrive, &st); err != nil {
		return fmt.Errorf("stat root drive: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return fmt.Errorf("root drive %s is not a block device", rootDrive)
	}
	node := filepath.Join(root, "rootfs")
	if err := unix.Mknod(node, unix.S_IFBLK|0o600, int(st.Rdev)); err != nil {
		return fmt.Errorf("mknod root drive in the jail: %w", err)
	}
	if err := os.Chown(node, j.UID, j.UID); err != nil {
		return fmt.Errorf("chown root drive node: %w", err)
	}
	// Root's, read-only for the VM.
	if err := os.WriteFile(filepath.Join(root, shim.ConfigFile), vmConfig, 0o444); err != nil {
		return fmt.Errorf("write vm config: %w", err)
	}
	return nil
}

// linkKernel puts the kernel in the jail as a hard link: no copy of 40 MiB per
// VM, and the inode stays root's and read-only for the VM's UID. Its owner
// must not change: the inode is shared by every jail. It falls back to a copy
// when the link is impossible (another filesystem) or the file is not world
// readable (the VM's UID could not read it).
func linkKernel(src, dst string) error {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("resolve kernel: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Stat(real, &st); err != nil {
		return fmt.Errorf("stat kernel: %w", err)
	}
	if st.Mode&0o004 != 0 {
		err = os.Link(real, dst)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EMLINK) {
			return fmt.Errorf("link kernel: %w", err)
		}
	}
	in, err := os.Open(real)
	if err != nil {
		return fmt.Errorf("open kernel: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		return fmt.Errorf("copy kernel: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("copy kernel: %w", err)
	}
	return out.Close()
}

// UIDPool hands out the UID (and GID) each live VM runs as: the lowest free
// one of [base, base+count). A UID is held from the VM's creation until its
// sandbox is removed or reaped, so no two live VMs share one, and a worker
// that restarts re-reads the UIDs of the VMs it finds (Adopt) before it
// hands out any.
type UIDPool struct {
	base, count int

	mu   sync.Mutex
	byID map[string]int
	used map[int]string
}

// NewUIDPool returns a pool of count UIDs starting at base.
func NewUIDPool(base, count int) *UIDPool {
	return &UIDPool{base: base, count: count, byID: map[string]int{}, used: map[int]string{}}
}

// Acquire returns the UID of sandboxID, drawing one if it has none.
func (p *UIDPool) Acquire(sandboxID string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if uid, ok := p.byID[sandboxID]; ok {
		return uid, nil
	}
	for uid := p.base; uid < p.base+p.count; uid++ {
		if _, taken := p.used[uid]; !taken {
			p.byID[sandboxID] = uid
			p.used[uid] = sandboxID
			return uid, nil
		}
	}
	return 0, fmt.Errorf("no free UID in [%d, %d)", p.base, p.base+p.count)
}

// Adopt records that sandboxID's VM runs as uid. It fails if another sandbox
// holds it.
func (p *UIDPool) Adopt(sandboxID string, uid int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if other, ok := p.used[uid]; ok && other != sandboxID {
		return fmt.Errorf("uid %d of sandbox %s is already held by sandbox %s", uid, sandboxID, other)
	}
	if old, ok := p.byID[sandboxID]; ok && old != uid {
		delete(p.used, old)
	}
	p.byID[sandboxID] = uid
	p.used[uid] = sandboxID
	return nil
}

// Lookup returns the UID held by sandboxID.
func (p *UIDPool) Lookup(sandboxID string) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	uid, ok := p.byID[sandboxID]
	return uid, ok
}

// Release frees sandboxID's UID, once nothing of its VM is left.
func (p *UIDPool) Release(sandboxID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if uid, ok := p.byID[sandboxID]; ok {
		delete(p.used, uid)
		delete(p.byID, sandboxID)
	}
}

// Scan adopts the UID of every VM that has a jail on this host: the one in
// its sandbox directory's jail.json, or else the owner of its jail's root.
// Call it before the first Acquire of a process. It returns the sandboxes
// whose UID clashed with another's.
func (p *UIDPool) Scan(baseDir string, l JailLayout) []error {
	var errs []error
	ids, _ := ListSandboxDirs(baseDir)
	for _, id := range ids {
		if j, err := shim.ReadJail(filepath.Join(baseDir, id)); err == nil && j != nil {
			if err := p.Adopt(id, j.UID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, id := range l.ListIDs() {
		p.mu.Lock()
		_, known := p.byID[id]
		p.mu.Unlock()
		if known {
			continue
		}
		var st unix.Stat_t
		if err := unix.Stat(l.Jail(id).Root(), &st); err == nil && int(st.Uid) >= p.base && strings.TrimSpace(id) != "" {
			if err := p.Adopt(id, int(st.Uid)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errs
}
