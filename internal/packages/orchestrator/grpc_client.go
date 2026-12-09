package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	workerpkg "github/nallanos/fire2/internal/packages/worker"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github/nallanos/fire2/internal/timing"
)

type Client struct {
	conn   *grpc.ClientConn
	worker workerv1.WorkerServiceClient
	pooled bool // shared (see WorkerClient): Close does nothing
}

func newClient(conn *grpc.ClientConn) *Client {
	return &Client{conn: conn, worker: workerv1.NewWorkerServiceClient(conn)}
}

func NewClient(ctx context.Context, address string) (*Client, error) {
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}

	return newClient(conn), nil
}

// Close closes the connection of a client made by NewClient. It does nothing
// for a pooled one (WorkerClient): the pool owns that connection.
func (c *Client) Close() error {
	if c.pooled {
		return nil
	}
	return c.conn.Close()
}

func (c *Client) CreateSandbox(ctx context.Context, req *workerv1.CreateSandboxRequest) (*workerv1.CreateSandboxResponse, error) {
	return timedCall(ctx, "worker_create", c.worker.CreateSandbox, req)
}

func (c *Client) StopSandbox(ctx context.Context, req *workerv1.StopSandboxRequest) (*workerv1.StopSandboxResponse, error) {
	return c.worker.StopSandbox(ctx, req)
}

func (c *Client) RemoveSandbox(ctx context.Context, req *workerv1.RemoveSandboxRequest) (*workerv1.RemoveSandboxResponse, error) {
	return c.worker.RemoveSandbox(ctx, req)
}

func (c *Client) GetWorkerInfo(ctx context.Context, req *workerv1.GetWorkerInfoRequest) (*workerv1.GetWorkerInfoResponse, error) {
	return timedCall(ctx, "worker_info", c.worker.GetWorkerInfo, req)
}

func (c *Client) ListRunningSandboxes(ctx context.Context, req *workerv1.ListRunningSandboxesRequest) (*workerv1.ListRunningSandboxesResponse, error) {
	return timedCall(ctx, "worker_list", c.worker.ListRunningSandboxes, req)
}

func CreateSandboxOnLeastUsedWorker(ctx context.Context, workers []workerpkg.Worker, req *workerv1.CreateSandboxRequest) (*workerv1.CreateSandboxResponse, error) {
	return CreateSandboxOnLeastUsedWorkerWithScheduler(ctx, NewScheduler(), workers, req)
}

func (c *Client) Exec(ctx context.Context, req *workerv1.ExecInSandboxRequest) (*workerv1.ExecInSandboxResponse, error) {
	return timedCall(ctx, "worker_exec", c.worker.ExecInSandbox, req)
}

func CreateSandboxOnLeastUsedWorkerWithScheduler(ctx context.Context, scheduler *Scheduler, workers []workerpkg.Worker, req *workerv1.CreateSandboxRequest) (*workerv1.CreateSandboxResponse, error) {
	if scheduler == nil {
		scheduler = NewScheduler()
	}

	candidates := make([]WorkerCandidate, 0, len(workers))

	for _, worker := range workers {
		address := normalizeWorkerAddress(worker.Address, int32(worker.Port))
		if address == "" {
			continue
		}

		client, err := NewClient(ctx, address)
		if err != nil {
			continue
		}

		info, infoErr := client.GetWorkerInfo(ctx, &workerv1.GetWorkerInfoRequest{})
		_ = client.Close()
		if infoErr != nil {
			continue
		}

		candidates = append(candidates, WorkerCandidate{
			Worker: worker,
			Info:   info,
		})
	}

	selected, err := scheduler.ChooseLeastUsedWorker(candidates)
	if err != nil {
		return nil, err
	}

	selectedAddress := normalizeWorkerAddress(selected.Worker.Address, int32(selected.Worker.Port))
	client, err := NewClient(ctx, selectedAddress)
	if err != nil {
		return nil, fmt.Errorf("connect selected worker %q: %w", selected.Worker.ID, err)
	}
	defer client.Close()

	return client.CreateSandbox(ctx, req)
}

// DestroySandboxOnWorker stops and removes the container at sandboxID on the
// worker at workerAddress. Errors are logged but not returned — this is
// best-effort cleanup for the abandoned-sandbox case.
func DestroySandboxOnWorker(ctx context.Context, workerAddress, sandboxID string) {
	client, err := NewClient(ctx, workerAddress)
	if err != nil {
		slog.Error("destroy sandbox: connect failed", "address", workerAddress, "err", err)
		return
	}
	defer client.Close()
	if _, err := client.StopSandbox(ctx, &workerv1.StopSandboxRequest{ContainerId: sandboxID}); err != nil {
		slog.Error("destroy sandbox: stop failed", "sandbox_id", sandboxID, "address", workerAddress, "err", err)
	}
	if _, err := client.RemoveSandbox(ctx, &workerv1.RemoveSandboxRequest{ContainerId: sandboxID}); err != nil {
		slog.Error("destroy sandbox: remove failed", "sandbox_id", sandboxID, "address", workerAddress, "err", err)
	}
}

// normalizeWorkerAddress builds a dial target from a worker's stored address
// and port. Workers self-report an ephemeral port via heartbeat, so a port of
// 0 means "not reported yet" — there is no port to guess, so we return "" and
// the caller skips that worker.
func normalizeWorkerAddress(address string, port int32) string {
	address = strings.TrimSpace(address)
	if address == "" {
		address = "127.0.0.1"
	}

	// An address that already embeds a port is a complete dial target.
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}

	if port <= 0 {
		return ""
	}

	return net.JoinHostPort(address, strconv.Itoa(int(port)))
}

// serverTimingKey is the trailer in which a worker reports where its own
// handler spent its time (see worker.TimingInterceptor).
const serverTimingKey = "server-timing"

// timedCall makes one unary call to a worker and, when ctx carries a
// timing.Recorder, records it: the worker's own steps (prefixed "worker.", from
// its trailer) and "<name>_net", the rest of the call: the connection setup
// when the client is new, the network both ways, gRPC's framing. Against a
// worker that sends no trailer it records the whole call under name.
func timedCall[Req, Resp any](ctx context.Context, name string, call func(context.Context, Req, ...grpc.CallOption) (Resp, error), req Req) (Resp, error) {
	rec := timing.FromContext(ctx)
	if rec == nil {
		return call(ctx, req)
	}
	var trailer metadata.MD
	t0 := time.Now()
	resp, err := call(ctx, req, grpc.Trailer(&trailer))
	rpc := time.Since(t0)
	if vals := trailer.Get(serverTimingKey); len(vals) > 0 {
		var handler time.Duration
		for _, s := range timing.Parse(vals[0]) {
			if s.Name == "total" {
				handler = s.Dur
			}
		}
		rec.Add(name+"_net", rpc-handler)
		rec.Merge("worker.", vals[0])
	} else {
		rec.Add(name, rpc)
	}
	rec.Skip()
	return resp, err
}
