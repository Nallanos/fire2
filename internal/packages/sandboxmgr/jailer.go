package sandboxmgr

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	runtimeClient "github/nallanos/fire2/internal/packages/runtime"
	"github/nallanos/fire2/internal/packages/shim"
)

// JailerConfig runs every VM under Firecracker's jailer: its own UID, a
// chroot holding only what the VM needs, new mount, PID and network
// namespaces, a cgroup with limits, no capabilities, seccomp. See
// docs/ARCHITECTURE.md ("Isolation of a VM").
type JailerConfig struct {
	Bin          string // the jailer binary (FIRE2_JAILER_BIN)
	ChrootBase   string // jails live in <ChrootBase>/<firecracker binary name>/<id>/root (FIRE2_JAILER_CHROOT_BASE)
	CgroupRoot   string // cgroup v2 mount point
	ParentCgroup string // each VM's cgroup is <CgroupRoot>/<ParentCgroup>/<id> (FIRE2_JAILER_CGROUP)

	// Every live VM runs as its own UID (and GID) in [UIDBase, UIDBase+UIDCount):
	// FIRE2_JAILER_UID_BASE and FIRE2_JAILER_UID_COUNT.
	UIDBase, UIDCount int
	UIDs              *runtimeClient.UIDPool

	// MemMarginMiB is what a VM's cgroup may use above its guest memory:
	// Firecracker itself, its stacks, and the page cache charged to it for the
	// root drive. Page cache is reclaimable, but memory.max is a hard wall for
	// the rest.
	MemMarginMiB int
	// PidsMargin is the number of threads a VM's cgroup may have beyond
	// Firecracker's own (one per vCPU, plus fixed ones).
	PidsMargin int
	// NoFile is RLIMIT_NOFILE of Firecracker.
	NoFile int
	// FSizeBytes is RLIMIT_FSIZE of Firecracker (FIRE2_JAILER_FSIZE_MIB): the
	// largest regular file it can write. The guest's console goes to firecracker.log on the host through
	// an inherited descriptor, so a guest flooding its serial port would
	// otherwise fill the host's disk.
	FSizeBytes int64
}

// Limits, measured on a live VM (see docs/ARCHITECTURE.md, "Isolation of a
// VM", for the method and numbers).
const (
	defaultMemMarginMiB = 64
	defaultPidsMargin   = 8
	// A Firecracker has 2 threads of its own (measured: 3 with one vCPU),
	// plus one per vCPU.
	fixedFirecrackerThreads = 2
	defaultNoFile           = 2048
	defaultFSizeMiB         = 64
	// The default UID range sits above every subuid/subgid range login.defs
	// hands out by default (SUB_UID_MAX = 600100000), so that no ordinary user
	// can map a user namespace onto a VM's UID (and open its jail and disk).
	defaultUIDBase = 700000000
)

func jailerFromEnv() *JailerConfig {
	switch os.Getenv("FIRE2_JAILER") {
	case "off", "0", "false", "no":
		slog.Warn("FIRE2_JAILER is off: VMs run WITHOUT the jailer, unconfined. Never in production")
		return nil
	}
	base := envInt("FIRE2_JAILER_UID_BASE", defaultUIDBase)
	count := envInt("FIRE2_JAILER_UID_COUNT", 4096)
	return &JailerConfig{
		Bin:          envOr("FIRE2_JAILER_BIN", "/usr/local/bin/jailer"),
		ChrootBase:   envOr("FIRE2_JAILER_CHROOT_BASE", "/srv/jailer"),
		CgroupRoot:   "/sys/fs/cgroup",
		ParentCgroup: envOr("FIRE2_JAILER_CGROUP", "fire2"),
		UIDBase:      base,
		UIDCount:     count,
		UIDs:         runtimeClient.NewUIDPool(base, count),
		MemMarginMiB: envInt("FIRE2_JAILER_MEM_MARGIN_MIB", defaultMemMarginMiB),
		PidsMargin:   envInt("FIRE2_JAILER_PIDS_MARGIN", defaultPidsMargin),
		NoFile:       defaultNoFile,
		FSizeBytes:   int64(envInt("FIRE2_JAILER_FSIZE_MIB", defaultFSizeMiB)) << 20,
	}
}

func (j *JailerConfig) layout(firecrackerPath string) *runtimeClient.JailLayout {
	return &runtimeClient.JailLayout{ChrootBase: j.ChrootBase, ExecFile: firecrackerPath, CgroupRoot: j.CgroupRoot, ParentCgroup: j.ParentCgroup}
}

// jail returns the settings of one VM.
func (j *JailerConfig) jail(firecrackerPath, sandboxID string, uid int, vcpus, memMiB int32) shim.Jail {
	jl := j.layout(firecrackerPath).Jail(sandboxID)
	jl.Jailer = j.Bin
	jl.UID = uid
	jl.NoFile = j.NoFile
	jl.FSize = j.FSizeBytes
	jl.Cgroup = []string{
		"memory.max=" + strconv.FormatInt((int64(memMiB)+int64(j.MemMarginMiB))<<20, 10),
		"memory.swap.max=0", // a VM that outgrows its memory is killed, not swapped
		fmt.Sprintf("cpu.max=%d 100000", int64(vcpus)*100000),
		fmt.Sprintf("pids.max=%d", int(vcpus)+fixedFirecrackerThreads+j.PidsMargin),
	}
	return jl
}

// Validate refuses a UID range that an ordinary user, or the host's own
// accounts, could reach: it must overlap no range of /etc/subuid or
// /etc/subgid (a user could create a user namespace mapped onto a VM's UID)
// and no id of /etc/passwd or /etc/group. Nil without the jailer.
func (c Config) Validate() error {
	if c.Jailer == nil {
		return nil
	}
	return CheckUIDRange(c.Jailer.UIDBase, c.Jailer.UIDCount, "/etc")
}

// CheckUIDRange checks [base, base+count) against the files of etcDir.
func CheckUIDRange(base, count int, etcDir string) error {
	end := base + count // exclusive
	for _, f := range []string{"subuid", "subgid"} {
		lines, err := idLines(filepath.Join(etcDir, f))
		if err != nil {
			return err
		}
		for _, l := range lines {
			// name:start:count
			if len(l) < 3 {
				continue
			}
			start, err1 := strconv.Atoi(l[1])
			n, err2 := strconv.Atoi(l[2])
			if err1 != nil || err2 != nil {
				continue
			}
			if base < start+n && start < end {
				return fmt.Errorf("UID range [%d, %d) (FIRE2_JAILER_UID_BASE/_COUNT) overlaps %s/%s: %s: a user could map a user namespace onto a VM's UID. Pick a base above every sub-id range (default %d)", base, end, etcDir, f, strings.Join(l, ":"), defaultUIDBase)
			}
		}
	}
	for _, f := range []string{"passwd", "group"} {
		lines, err := idLines(filepath.Join(etcDir, f))
		if err != nil {
			return err
		}
		for _, l := range lines {
			// name:x:id:...
			if len(l) < 3 {
				continue
			}
			id, err := strconv.Atoi(l[2])
			if err == nil && id >= base && id < end {
				return fmt.Errorf("UID range [%d, %d) (FIRE2_JAILER_UID_BASE/_COUNT) contains id %d of %s/%s (%s)", base, end, id, etcDir, f, l[0])
			}
		}
	}
	return nil
}

// idLines returns the colon-separated fields of each line of an /etc id file;
// a missing file has none.
func idLines(path string) ([][]string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, strings.Split(l, ":"))
	}
	return out, nil
}
