package sandboxmgr

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"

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
}

// Limits, measured on a live VM (see docs/ARCHITECTURE.md, "Isolation of a
// VM", for the method and numbers).
const (
	defaultMemMarginMiB = 64
	defaultPidsMargin   = 8
	// A Firecracker has 2 threads of its own (API, VMM) besides the main
	// thread, plus one per vCPU.
	fixedFirecrackerThreads = 3
	defaultNoFile           = 2048
)

func jailerFromEnv() *JailerConfig {
	switch os.Getenv("FIRE2_JAILER") {
	case "off", "0", "false", "no":
		slog.Warn("FIRE2_JAILER is off: VMs run WITHOUT the jailer, unconfined. Never in production")
		return nil
	}
	base := envInt("FIRE2_JAILER_UID_BASE", 100000)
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
	jl.Cgroup = []string{
		"memory.max=" + strconv.FormatInt((int64(memMiB)+int64(j.MemMarginMiB))<<20, 10),
		"memory.swap.max=0", // a VM that outgrows its memory is killed, not swapped
		fmt.Sprintf("cpu.max=%d 100000", int64(vcpus)*100000),
		fmt.Sprintf("pids.max=%d", int(vcpus)+fixedFirecrackerThreads+j.PidsMargin),
	}
	return jl
}
