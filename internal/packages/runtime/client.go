package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentv1 "github/nallanos/fire2/gen/agent/v1"
	"github/nallanos/fire2/internal/packages/shim"
	"github/nallanos/fire2/internal/timing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// stopGrace is how long Stop lets the shim stop the VM gracefully before
// killing the shim, which kills the VM.
const stopGrace = 5 * time.Second

// Client drives one sandbox's VM through its shim. The worker is never the
// VM's parent: the shim is, so the VM survives a worker crash or restart.
type Client struct {
	sandboxId string
	Dir       string
	handle    *shim.Handle // nil until Spawn or Attach
	api       *http.Client // Firecracker's API, over its unix socket
	jail      *shim.Jail   // nil only for a sandbox started before the jailer existed (see "Legacy sandboxes" in CLAUDE.md)
}

// SpawnRequest describes the VM to boot.
type SpawnRequest struct {
	ShimPath        string
	FirecrackerPath string

	KernelPath string
	// RootDrivePath is the block device holding the sandbox's root
	// filesystem (see internal/packages/thin).
	RootDrivePath string

	VcpuCount  int32
	MemSizeMib int32
	BootArgs   string

	// Jail runs the VM under the jailer: Spawn builds the jail (KernelPath
	// and RootDrivePath are put in it) and records these settings for the
	// shim. Required: Spawn refuses a request without one.
	Jail *shim.Jail

	// unconfined runs a fake Firecracker with no jail, for this package's
	// tests (no root, no namespaces). Unexported on purpose: no other
	// package, the worker included, can set it.
	unconfined bool
}

// ExecRequest describes a command to run inside the VM.
type ExecRequest struct {
	Argv []string
	Cwd  string
	Env  map[string]string
}

type ExecResponse struct {
	ExitCode int32
	Stdout   []byte
	Stderr   []byte
}

const (
	sandboxDirEnv         = "FIRECRACKER_SANDBOX_DIR"
	defaultSandboxBaseDir = "/tmp"
	execSocketName        = "exec.sock"
	execSocketPort        = 1024
	guestCID              = 3
	execTimeout           = 4 * 60 * time.Second
)

// SandboxBaseDir returns the directory under which every sandbox gets its
// own subdirectory (sockets, vm.json, logs). Configurable via
// FIRECRACKER_SANDBOX_DIR; defaults to /tmp for local dev. Shared with
// ReapOrphans so both agree on where sandbox directories live.
func SandboxBaseDir() string {
	if dir := os.Getenv(sandboxDirEnv); dir != "" {
		return dir
	}
	return defaultSandboxBaseDir
}

// NewClient creates the sandbox's directory, for a VM about to be spawned.
func NewClient(sandboxId string) (*Client, error) {
	if err := CheckSandboxID(sandboxId); err != nil {
		return nil, err
	}
	dir := filepath.Join(SandboxBaseDir(), sandboxId)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create sandbox dir: %w", err)
	}
	return newClient(sandboxId, dir), nil
}

// Attach reconnects to the VM a previous worker process left running. It
// fails with shim.ErrShimGone if the sandbox has no live shim.
func Attach(sandboxId string) (*Client, error) {
	if err := CheckSandboxID(sandboxId); err != nil {
		return nil, err
	}
	c := newClient(sandboxId, filepath.Join(SandboxBaseDir(), sandboxId))
	h, err := shim.Attach(c.Dir)
	if err != nil {
		return nil, err
	}
	c.handle = h
	// No jail.json: a VM that predates the jailer (legacy, provisional).
	if c.jail, err = shim.ReadJail(c.Dir); err != nil {
		h.Close()
		return nil, err
	}
	return c, nil
}

func newClient(sandboxId, dir string) *Client {
	c := &Client{sandboxId: sandboxId, Dir: dir}
	c.api = apiClient(func() string { return shim.Path(c.RunDir(), shim.APISocket) })
	return c
}

// RunDir is where Firecracker's sockets are: the jail's root, or the sandbox
// directory for a VM without a jail.
func (c *Client) RunDir() string {
	if c.jail != nil {
		return c.jail.Root()
	}
	return c.Dir
}

// Jail returns the VM's jail settings, nil if it runs without one.
func (c *Client) Jail() *shim.Jail { return c.jail }

// RemoveJail kills whatever still runs in the VM's cgroup, then removes the
// cgroup and the jail. A no-op without a jail.
func (c *Client) RemoveJail() error {
	if c.jail == nil {
		return nil
	}
	return removeJail(*c.jail)
}

// Spawn writes the VM's config and starts its shim, which boots it right
// away (no API calls). It returns once the shim is up, not once the VM runs:
// poll State for that.
func (c *Client) Spawn(req SpawnRequest) error {
	if c.handle != nil {
		return fmt.Errorf("sandbox %s: already spawned", c.sandboxId)
	}
	if req.RootDrivePath == "" {
		return fmt.Errorf("no root drive")
	}
	spawn := shim.Spawn
	switch {
	case req.Jail != nil:
		if err := c.buildJail(req); err != nil {
			return err
		}
	case req.unconfined:
		spawn = shim.SpawnUnconfined
		if err := writeVMConfig(shim.Path(c.Dir, shim.ConfigFile), req, shim.Path(c.RunDir(), execSocketName)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("sandbox %s: no jail settings, refusing to start a VM outside the jailer", c.sandboxId)
	}
	h, err := spawn(req.ShimPath, c.Dir, req.FirecrackerPath)
	if err != nil {
		return err
	}
	c.handle = h
	return nil
}

// buildJail builds the VM's jail, and records its settings for the shim. The
// config Firecracker reads has paths seen from inside the jail.
func (c *Client) buildJail(req SpawnRequest) error {
	jail := *req.Jail
	c.jail = &jail // from now on Cleanup removes it, whatever part got built
	inside := req
	inside.KernelPath, inside.RootDrivePath = "/vmlinux", "/rootfs"
	raw, err := vmConfigJSON(inside, "/"+execSocketName)
	if err != nil {
		return err
	}
	if err := buildJail(jail, req.KernelPath, req.RootDrivePath, raw); err != nil {
		return err
	}
	return shim.WriteJail(c.Dir, jail)
}

// VMConfig is Firecracker's --config-file format.
type VMConfig struct {
	BootSource    bootSource    `json:"boot-source"`
	Drives        []drive       `json:"drives"`
	MachineConfig machineConfig `json:"machine-config"`
	VSock         vsock         `json:"vsock"`
}

type bootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type drive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

type machineConfig struct {
	VcpuCount  int32 `json:"vcpu_count"`
	MemSizeMib int32 `json:"mem_size_mib"`
}

type vsock struct {
	UDSPath  string `json:"uds_path"`
	GuestCID uint32 `json:"guest_cid"`
}

func writeVMConfig(path string, req SpawnRequest, vsockPath string) error {
	raw, err := vmConfigJSON(req, vsockPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		return fmt.Errorf("write vm config: %w", err)
	}
	return nil
}

func vmConfigJSON(req SpawnRequest, vsockPath string) ([]byte, error) {
	return json.MarshalIndent(VMConfig{
		BootSource: bootSource{KernelImagePath: req.KernelPath, BootArgs: req.BootArgs},
		Drives: []drive{{
			DriveID:      "rootfs",
			PathOnHost:   req.RootDrivePath,
			IsRootDevice: true,
		}},
		MachineConfig: machineConfig{VcpuCount: req.VcpuCount, MemSizeMib: req.MemSizeMib},
		VSock:         vsock{UDSPath: vsockPath, GuestCID: guestCID},
	}, "", "  ")
}

func (c *Client) ReadVMConfig() (VMConfig, error) {
	configPath := shim.Path(c.RunDir(), shim.ConfigFile)
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return VMConfig{}, fmt.Errorf("read vm config: %w", err)
	}
	var cfg VMConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return VMConfig{}, fmt.Errorf("parse vm config: %w", err)
	}
	return cfg, nil
}

// Stop stops the VM and returns once it is gone. A no-op if it was never
// spawned, so it is safe on a rollback path.
func (c *Client) Stop() error {
	if c.handle == nil {
		return nil
	}
	return c.handle.Stop(stopGrace)
}

// Wait blocks until the VM is gone: Firecracker exited, or its shim died
// (which kills it). It is the only reliable signal that a VM is dead:
// Firecracker's API has no "exited" state, it just stops answering.
func (c *Client) Wait(ctx context.Context) error {
	if c.handle == nil {
		return fmt.Errorf("vm not spawned")
	}
	code, err := c.handle.Wait(ctx)
	if err != nil {
		return err
	}
	return fmt.Errorf("firecracker exited with code %d", code)
}

// Done is closed once the VM is gone; nil before Spawn or Attach.
func (c *Client) Done() <-chan struct{} {
	if c.handle == nil {
		return nil
	}
	return c.handle.Done()
}

func dialer(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", addr)
	if err != nil {
		return nil, fmt.Errorf("dial exec socket: %w", err)
	}
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()
	// Firecracker answers once the guest has: a frozen VM leaves the handshake
	// waiting for ever. It gets the dial's own deadline, then the connection is
	// gRPC's, with its own.
	if deadline, ok := ctx.Deadline(); ok {
		if err = conn.SetDeadline(deadline); err != nil {
			return nil, fmt.Errorf("set exec socket deadline: %w", err)
		}
	}
	_, err = fmt.Fprintf(conn, "CONNECT %d\n", execSocketPort)
	if err != nil {
		return nil, fmt.Errorf("write exec socket handshake: %w", err)
	}
	line, err := readHandshake(conn)
	if err != nil {
		return nil, fmt.Errorf("read exec socket handshake: %w", err)
	}
	if !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, fmt.Errorf("exec socket: %s", strings.TrimSpace(line))
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("clear exec socket deadline: %w", err)
	}
	return conn, nil
}

// Exec runs a command in the VM and returns once it ended. It stops with ctx:
// the command is killed in the VM, and execTimeout bounds it whatever ctx says.
func (c *Client) Exec(ctx context.Context, req ExecRequest) (ExecResponse, error) {
	if c.handle == nil {
		return ExecResponse{}, fmt.Errorf("vm not spawned")
	}

	rec := timing.FromContext(ctx)
	rec.Skip()
	// gRPC dials on the first call: the vsock handshake is timed where it runs.
	dialOpt := grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		t0 := time.Now()
		conn, err := dialer(ctx, addr)
		rec.Add("vsock_connect", time.Since(t0))
		return conn, err
	})
	transportCreds := grpc.WithTransportCredentials(insecure.NewCredentials())
	conn, err := grpc.NewClient("passthrough:///"+shim.Path(c.RunDir(), execSocketName), dialOpt, transportCreds)
	if err != nil {
		return ExecResponse{}, fmt.Errorf("create grpc client: %w", err)
	}
	defer conn.Close()
	client := agentv1.NewAgentServiceClient(conn)
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	stream, err := client.Exec(ctx)
	rec.Mark("agent_stream_open") // the vsock handshake and gRPC's setup, then the stream
	if err != nil {
		return ExecResponse{}, fmt.Errorf("exec failed: %w", err)
	}

	err = stream.Send(&agentv1.ExecInput{
		Input: &agentv1.ExecInput_Start{
			Start: &agentv1.ExecStart{
				Args: req.Argv,
				Cwd:  req.Cwd,
				Env:  req.Env,
			},
		},
	})
	if err != nil {
		return ExecResponse{}, fmt.Errorf("send exec start: %w", err)
	}
	closeErr := stream.CloseSend()
	if closeErr != nil {
		return ExecResponse{}, fmt.Errorf("close exec stream: %w", closeErr)
	}
	res := ExecResponse{}
	for {
		out, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ExecResponse{}, fmt.Errorf("recv exec output: %w", err)
		}
		switch o := out.Output.(type) {
		case *agentv1.ExecOutput_Stdout:
			res.Stdout = append(res.Stdout, o.Stdout...)
		case *agentv1.ExecOutput_Stderr:
			res.Stderr = append(res.Stderr, o.Stderr...)
		case *agentv1.ExecOutput_ExitCode:
			res.ExitCode = o.ExitCode
			rec.Mark("agent_run")
			return res, nil
		default:
			return ExecResponse{}, fmt.Errorf("unknown exec output type %T", o)
		}
	}
	// The only way out of the loop is io.EOF: the exit code message returns.
	return ExecResponse{}, fmt.Errorf("exec stream closed without exit code")
}
