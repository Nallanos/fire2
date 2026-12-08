package worker

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	"github/nallanos/fire2/internal/packages/sandboxmgr"
)

// notSandboxIDs are IDs a caller of the unauthenticated gRPC API could send. The
// worker runs as root and an ID becomes a directory it creates and removes
// recursively: none of these may get past the door.
var notSandboxIDs = []string{
	"../../x",
	"../escape",
	"..",
	".",
	"/etc",
	"a/b",
	"",
	"not-a-uuid",
	"6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c01/../..",
	"6f1c2a5258a44f4e9a5f0d1d2f6b7c01",       // a UUID without dashes
	"{6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c01}", // a UUID in braces
	"6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c0\x00",
}

type countingManager struct {
	sandboxManagerStub
	calls int
}

func (m *countingManager) Create(sandboxmgr.CreateInput) error { m.calls++; return nil }
func (m *countingManager) Stop(string) error                   { m.calls++; return nil }
func (m *countingManager) Remove(string) error                 { m.calls++; return nil }

// CreateSandbox, StopSandbox and RemoveSandbox turn an ID that is not a UUID
// away with InvalidArgument, before the sandbox manager sees it.
func TestGRPCRefusesAnIDThatIsNotASandboxID(t *testing.T) {
	mgr := &countingManager{}
	srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, mgr))
	ctx := context.Background()

	for _, id := range notSandboxIDs {
		_, err := srv.CreateSandbox(ctx, &workerv1.CreateSandboxRequest{Id: id})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateSandbox(%q) = %v, want InvalidArgument", id, err)
		}
		_, err = srv.StopSandbox(ctx, &workerv1.StopSandboxRequest{ContainerId: id})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("StopSandbox(%q) = %v, want InvalidArgument", id, err)
		}
		_, err = srv.RemoveSandbox(ctx, &workerv1.RemoveSandboxRequest{ContainerId: id})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("RemoveSandbox(%q) = %v, want InvalidArgument", id, err)
		}
	}
	if mgr.calls != 0 {
		t.Errorf("the sandbox manager was called %d time(s) for IDs that are not sandbox IDs", mgr.calls)
	}

	// A UUID goes through, in either case.
	for _, id := range []string{"6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c01", "6F1C2A52-58A4-4F4E-9A5F-0D1D2F6B7C01"} {
		if _, err := srv.CreateSandbox(ctx, &workerv1.CreateSandboxRequest{Id: id}); err != nil {
			t.Errorf("CreateSandbox(%q) = %v, want it accepted", id, err)
		}
	}
	if mgr.calls != 2 {
		t.Errorf("manager calls = %d, want 2", mgr.calls)
	}
}

// The same through the real sandbox manager and its base dir: "../../x" is
// refused and no directory appears, in the base dir or anywhere above it. This
// is what the check is for; before it, the only thing standing between a
// crafted ID and `rm -rf` as root was the volume removal failing first.
func TestGRPCCreatesNoDirectoryForAnIDThatIsNotASandboxID(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIRECRACKER_SANDBOX_DIR", base)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := sandboxmgr.New(ctx, sandboxmgr.ConfigFromEnv())
	srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, mgr))

	for _, id := range notSandboxIDs {
		if _, err := srv.CreateSandbox(ctx, &workerv1.CreateSandboxRequest{Id: id}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateSandbox(%q) = %v, want InvalidArgument", id, err)
		}
		if _, err := srv.RemoveSandbox(ctx, &workerv1.RemoveSandboxRequest{ContainerId: id}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("RemoveSandbox(%q) = %v, want InvalidArgument", id, err)
		}
	}

	var found []string
	_ = filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != root {
			found = append(found, path)
		}
		return nil
	})
	if want := []string{filepath.Join(root, "a"), base}; len(found) != len(want) || found[0] != want[0] || found[1] != want[1] {
		t.Errorf("files under %s = %v, want only %v: a refused ID created something", root, found, want)
	}
	if got := mgr.Snapshot(); len(got) != 0 {
		t.Errorf("the manager tracks %d sandbox(es) after refused IDs", len(got))
	}
}

// The worker enforces the slot size too, whatever the orchestrator checked: its
// capacity counts slots, and a 4 GiB sandbox would pass for one on a worker of
// 1 GiB without swap.
func TestGRPCRefusesASandboxLargerThanASlot(t *testing.T) {
	mgr := &countingManager{}
	srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, mgr))
	const id = "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c01"

	for name, req := range map[string]*workerv1.CreateSandboxRequest{
		"4 GiB":   {Id: id, VcpuCount: SandboxVcpu, MemSizeMib: 4096},
		"2 vCPUs": {Id: id, VcpuCount: SandboxVcpu + 1, MemSizeMib: SandboxMemMiB},
	} {
		if _, err := srv.CreateSandbox(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: CreateSandbox = %v, want InvalidArgument", name, err)
		}
	}
	if mgr.calls != 0 {
		t.Errorf("the sandbox manager was called %d time(s) for oversized sandboxes", mgr.calls)
	}

	if _, err := srv.CreateSandbox(context.Background(), &workerv1.CreateSandboxRequest{Id: id, VcpuCount: SandboxVcpu, MemSizeMib: SandboxMemMiB}); err != nil {
		t.Errorf("a sandbox of exactly one slot: CreateSandbox = %v, want it accepted", err)
	}
}

// execManager answers every Exec with what it is given, and keeps the command
// it received.
type execManager struct {
	sandboxManagerStub
	resp sandboxmgr.ExecResponse
	err  error
	got  *sandboxmgr.Command
	ctx  context.Context
}

func (m *execManager) Exec(ctx context.Context, cmd *sandboxmgr.Command) (sandboxmgr.ExecResponse, error) {
	m.got, m.ctx = cmd, ctx
	return m.resp, m.err
}

const execSandboxID = "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c01"

func TestGRPCExecInSandboxPassesTheCommandAndTheResult(t *testing.T) {
	mgr := &execManager{resp: sandboxmgr.ExecResponse{ExitCode: 3, Stdout: []byte("out\n"), Stderr: []byte("err\n")}}
	srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, mgr))

	resp, err := srv.ExecInSandbox(context.Background(), &workerv1.ExecInSandboxRequest{
		SandboxId: execSandboxID,
		Argv:      []string{"sh", "-c", "exit 3"},
		Env:       map[string]string{"A": "b"},
		Cwd:       "/tmp",
	})
	if err != nil {
		t.Fatalf("ExecInSandbox: %v", err)
	}
	if resp.GetExitCode() != 3 || string(resp.GetStdout()) != "out\n" || string(resp.GetStderr()) != "err\n" {
		t.Errorf("response = %v, want exit 3, stdout %q, stderr %q", resp, "out\n", "err\n")
	}
	want := &sandboxmgr.Command{
		Argv:      []string{"sh", "-c", "exit 3"},
		Env:       map[string]string{"A": "b"},
		Cwd:       "/tmp",
		SandboxID: execSandboxID,
	}
	if !reflect.DeepEqual(mgr.got, want) {
		t.Errorf("the manager got %+v, want %+v", mgr.got, want)
	}
}

// What an exec failed with decides the gRPC code the orchestrator sees. The
// runtime wraps the agent's own status, as it does here.
func TestGRPCExecInSandboxMapsErrorsToCodes(t *testing.T) {
	agentRefusal := status.Error(codes.InvalidArgument, `exec: "nope": executable file not found in $PATH`)
	agentDown := status.Error(codes.Unavailable, "connection error: dial unix /var/lib/fire/abc/exec.sock: connect: no such file or directory")

	for name, tc := range map[string]struct {
		err      error
		wantCode codes.Code
		wantMsg  string // exact message, if set
		hideMsg  string // text that must not reach the caller, if set
	}{
		"sandbox unknown to the worker": {
			err:      fmt.Errorf("%w: %s", sandboxmgr.ErrSandboxNotFound, execSandboxID),
			wantCode: codes.NotFound,
		},
		"sandbox not running": {
			err:      fmt.Errorf("%w: %s", sandboxmgr.ErrSandboxNotRunning, execSandboxID),
			wantCode: codes.FailedPrecondition,
		},
		"request refused by the agent": {
			err:      fmt.Errorf("recv exec output: %w", agentRefusal),
			wantCode: codes.InvalidArgument,
			wantMsg:  `exec: "nope": executable file not found in $PATH`, // the agent's words, without our layers
		},
		"agent unreachable": {
			err:      fmt.Errorf("exec failed: %w", agentDown),
			wantCode: codes.Unavailable,
			hideMsg:  "/var/lib/fire",
		},
		"command out of time": {
			err:      fmt.Errorf("recv exec output: %w", status.Error(codes.DeadlineExceeded, "context deadline exceeded")),
			wantCode: codes.DeadlineExceeded,
		},
		"anything else": {
			err:      fmt.Errorf("stream closed without exit code, see /var/lib/fire/abc"),
			wantCode: codes.Internal,
			hideMsg:  "/var/lib/fire",
		},
		"the caller left": {
			err:      fmt.Errorf("recv exec output: %w", status.Error(codes.Canceled, "context canceled")),
			wantCode: codes.Canceled,
		},
		"the agent failed itself": {
			err:      fmt.Errorf("recv exec output: %w", status.Error(codes.Internal, "pipe: too many open files")),
			wantCode: codes.Internal,
			hideMsg:  "too many open files",
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, &execManager{err: tc.err}))
			_, err := srv.ExecInSandbox(context.Background(), &workerv1.ExecInSandboxRequest{
				SandboxId: execSandboxID,
				Argv:      []string{"true"},
			})
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.wantCode)
			}
			msg := status.Convert(err).Message()
			if tc.wantMsg != "" && msg != tc.wantMsg {
				t.Errorf("message = %q, want %q", msg, tc.wantMsg)
			}
			if tc.hideMsg != "" && strings.Contains(msg, tc.hideMsg) {
				t.Errorf("message %q leaks %q to the caller", msg, tc.hideMsg)
			}
		})
	}
}

// A sandbox ID that is not a UUID is turned away before the manager is called.
func TestGRPCExecInSandboxRefusesAnIDThatIsNotASandboxID(t *testing.T) {
	mgr := &execManager{}
	srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, mgr))
	for _, id := range notSandboxIDs {
		_, err := srv.ExecInSandbox(context.Background(), &workerv1.ExecInSandboxRequest{SandboxId: id, Argv: []string{"true"}})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ExecInSandbox(%q) = %v, want InvalidArgument", id, err)
		}
	}
	if mgr.got != nil {
		t.Errorf("the manager was called for an ID that is not a sandbox ID: %+v", mgr.got)
	}
}

// The request's context reaches the sandbox manager: a client that leaves kills
// the command.
func TestGRPCExecInSandboxPassesTheRequestContext(t *testing.T) {
	mgr := &execManager{}
	srv := NewWorkerGRPCServer(NewWorkerService(&heartbeatClientStub{}, mgr))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := srv.ExecInSandbox(ctx, &workerv1.ExecInSandboxRequest{SandboxId: execSandboxID, Argv: []string{"true"}}); err != nil {
		t.Fatalf("ExecInSandbox: %v", err)
	}
	if mgr.ctx != ctx {
		t.Errorf("the manager got context %v, want the request's %v", mgr.ctx, ctx)
	}
}
