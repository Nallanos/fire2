// Command firecracker-smoke drives one real Firecracker VM through
// sandboxmgr.Manager end to end (create, boot, exec, remove) and reports
// pass/fail. It is the exact code the worker runs for CreateSandbox,
// ExecCommand and DeleteSandbox, with the worker's configuration: not a fake,
// so it catches the class of bug that only shows up against a real
// kernel/rootfs/socket (bad boot args, permissions, missing images, a jailer
// that cannot start, a cgroup that cannot be created).
//
// Reads the same environment variables the deployed worker does
// (FIRECRACKER_IMAGE_DIR, FIRECRACKER_SANDBOX_DIR, FIRE2_THINPOOL_CONF,
// FIRE2_SHIM_PATH, FIRECRACKER_BIN, FIRE2_JAILER_*, FIRECRACKER_INIT), so it
// validates whatever host it runs on with no separate config to keep in sync.
// Run it as root, like the worker. Self-cleaning: removes the sandbox (VM,
// jail, cgroup, volume, directory) before exiting, pass or fail, and checks
// that nothing of it is left.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github/nallanos/fire2/internal/packages/sandboxmgr"
	"github/nallanos/fire2/internal/packages/thin"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("FAIL: %v", err)
	}
	fmt.Println("PASS: VM created, booted, ran a command, and was removed cleanly")
}

// agentTimeout is how long the guest may take to start its agent once the VM
// runs: Firecracker reports RUNNING as soon as it has started, the guest's init
// comes seconds later.
const agentTimeout = 60 * time.Second

func run() (err error) {
	if os.Geteuid() != 0 {
		return errors.New("run as root, like the worker")
	}
	cfg := sandboxmgr.ConfigFromEnv()
	if cfg.Jailer == nil {
		log.Print("warning: FIRE2_JAILER is off, the VM runs unconfined")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := sandboxmgr.New(ctx, cfg)

	// A sandbox ID is a UUID, nothing else.
	id := uuid.NewString()
	defer func() {
		// Always attempt cleanup, even on a failed create or exec: it keeps
		// repeated runs from littering the host.
		if rerr := m.Remove(id); rerr != nil && !errors.Is(rerr, sandboxmgr.ErrSandboxNotFound) {
			err = errors.Join(err, fmt.Errorf("remove: %w", rerr))
		}
		for _, p := range []string{filepath.Join(cfg.BaseDir, id), thin.VolumePath(id)} {
			if _, serr := os.Lstat(p); serr == nil {
				err = errors.Join(err, fmt.Errorf("left behind after remove: %s", p))
			}
		}
	}()

	if err := m.Create(sandboxmgr.CreateInput{ID: id, VcpuCount: 1, MemSizeMib: 256}); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	return checkExec(m, id)
}

// checkExec runs a command in the VM through the agent. It retries while the
// agent is not reachable yet.
func checkExec(m *sandboxmgr.Manager, id string) error {
	deadline := time.Now().Add(agentTimeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		res, err := m.Exec(ctx, &sandboxmgr.Command{SandboxID: id, Argv: []string{"echo", "hello"}})
		cancel()
		if err == nil {
			if res.ExitCode != 0 || string(res.Stdout) != "hello\n" {
				return fmt.Errorf("exec echo hello: exit %d, stdout %q, stderr %q", res.ExitCode, res.Stdout, res.Stderr)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("exec in the VM: %w (does the rootfs hold the agent? see rootfs/install-agent.sh)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
