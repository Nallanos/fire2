package shim

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// JailFile describes how a sandbox's VM runs under Firecracker's jailer. The
// worker writes it before it spawns the shim; the shim reads it to build the
// jailer's command line; every later worker reads it to find the VM's jail,
// cgroup and UID. A sandbox directory without it predates the jailer: its
// shim and Firecracker run unconfined (an old shim: a current one refuses to start such a sandbox), and nothing here applies to it.
const JailFile = "jail.json"

// Jail is one VM's jailer settings. The paths it derives are the ones the
// jailer itself builds: <ChrootBase>/<exec-file name>/<ID>/root, and the
// cgroup <CgroupRoot>/<ParentCgroup>/<ID>.
type Jail struct {
	Jailer       string   `json:"jailer"`        // the jailer binary
	ExecFile     string   `json:"exec_file"`     // the Firecracker binary (the jailer copies it into the jail)
	ID           string   `json:"id"`            // sandbox ID, also the jailer's --id
	UID          int      `json:"uid"`           // the VM's UID and GID: one per live VM
	ChrootBase   string   `json:"chroot_base"`   // --chroot-base-dir
	CgroupRoot   string   `json:"cgroup_root"`   // where cgroup v2 is mounted
	ParentCgroup string   `json:"parent_cgroup"` // --parent-cgroup, below CgroupRoot
	Cgroup       []string `json:"cgroup"`        // "<file>=<value>", the VM's limits
	NoFile       int      `json:"no_file"`       // RLIMIT_NOFILE of Firecracker
	FSize        int64    `json:"fsize"`         // RLIMIT_FSIZE of Firecracker, bytes (0: none)
}

// Dir is the jail's top directory, which the jailer never reuses cleanly:
// it is rebuilt from scratch before each spawn (see runtime.Client.Spawn).
func (j Jail) Dir() string {
	return filepath.Join(j.ChrootBase, filepath.Base(j.ExecFile), j.ID)
}

// Root is the jail's root, as seen from the host. Firecracker's sockets are
// there: Root()/firecracker.sock and Root()/exec.sock.
func (j Jail) Root() string { return filepath.Join(j.Dir(), "root") }

// CgroupDir is the VM's cgroup.
func (j Jail) CgroupDir() string { return filepath.Join(j.CgroupRoot, j.ParentCgroup, j.ID) }

// jailerArgs is the jailer's command line. Firecracker's own arguments use
// paths inside the jail.
func (j Jail) jailerArgs() []string {
	args := []string{
		"--id", j.ID,
		"--exec-file", j.ExecFile,
		"--uid", strconv.Itoa(j.UID),
		"--gid", strconv.Itoa(j.UID),
		"--chroot-base-dir", j.ChrootBase,
		"--cgroup-version", "2",
		"--parent-cgroup", j.ParentCgroup,
	}
	for _, c := range j.Cgroup {
		args = append(args, "--cgroup", c)
	}
	if j.NoFile > 0 {
		args = append(args, "--resource-limit", "no-file="+strconv.Itoa(j.NoFile))
	}
	if j.FSize > 0 {
		args = append(args, "--resource-limit", "fsize="+strconv.FormatInt(j.FSize, 10))
	}
	return append(args, "--", "--api-sock", "/"+APISocket, "--config-file", "/"+ConfigFile)
}

// WriteJail records j in dir, atomically.
func WriteJail(dir string, j Jail) error {
	raw, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := Path(dir, JailFile+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write jail file: %w", err)
	}
	if err := os.Rename(tmp, Path(dir, JailFile)); err != nil {
		return fmt.Errorf("write jail file: %w", err)
	}
	return nil
}

// ReadJail returns dir's jail settings, or (nil, nil) for a sandbox that
// predates the jailer.
func ReadJail(dir string) (*Jail, error) {
	raw, err := os.ReadFile(Path(dir, JailFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j Jail
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("parse %s: %w", Path(dir, JailFile), err)
	}
	if j.ID == "" || j.ChrootBase == "" || j.CgroupRoot == "" || j.ParentCgroup == "" {
		return nil, fmt.Errorf("%s: incomplete jail settings", Path(dir, JailFile))
	}
	return &j, nil
}

// KillCgroup kills every process of the VM's cgroup, at once. Since the
// kernel clears Pdeathsig when the jailer drops privileges, this is what makes
// sure a VM never outlives its shim. A cgroup that does not exist is not an
// error: the VM never started, or is already cleaned up.
func (j Jail) KillCgroup() error {
	dir := j.CgroupDir()
	err := writeExisting(filepath.Join(dir, "cgroup.kill"), "1")
	switch {
	case err == nil:
		return nil
	case errors.Is(err, os.ErrNotExist):
		if _, serr := os.Stat(dir); serr != nil {
			return nil // no cgroup
		}
		// A cgroup without cgroup.kill: kernel older than 5.14.
		return j.killProcs()
	default:
		return fmt.Errorf("kill cgroup %s: %w", dir, err)
	}
}

// writeExisting writes to a file that must already exist: a cgroup file the
// kernel does not offer must not be created as a plain file.
func writeExisting(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// killProcs is KillCgroup for kernels without cgroup.kill. A process can fork
// between the read and the kill, hence the loop.
func (j Jail) killProcs() error {
	for range 5 {
		pids, err := j.procs()
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func (j Jail) procs() ([]int, error) {
	raw, err := os.ReadFile(filepath.Join(j.CgroupDir(), "cgroup.procs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, f := range strings.Fields(string(raw)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// WaitCgroupEmpty waits until the VM's cgroup holds no process. A killed
// process leaves it once the kernel has torn it down (and its parent reaped
// it, for a zombie).
func (j Jail) WaitCgroupEmpty(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pids, err := j.procs()
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cgroup %s still holds %d process(es) after %s", j.CgroupDir(), len(pids), timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Kill kills the VM's cgroup and waits for it to empty.
func (j Jail) Kill(timeout time.Duration) error {
	if err := j.KillCgroup(); err != nil {
		return err
	}
	return j.WaitCgroupEmpty(timeout)
}
