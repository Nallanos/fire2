package worker

import (
	"sync"
	"time"

	orchestratorv1 "github/nallanos/fire2/gen/orchestrator/v1"
)

type WorkerStatus string

const (
	WorkerStatusActive   WorkerStatus = "active"
	WorkerStatusInactive WorkerStatus = "inactive"
)

type Worker struct {
	ID                string
	Address           string
	Port              int
	Status            WorkerStatus
	Budget            Worker_Budget
	Capacity          int
	FencingToken      int64
	Last_heartbeat    time.Time
	running_sandboxes int
	cpu_usage         int
	mem_usage         int
}

type Worker_Budget struct {
	Cpu_budget int // theoretical CPU budget in number of cores, not actual CPU usage, used for scheduling decisions
	Mem_budget int // theoretical memory budget in MB, not actual memory usage, used for scheduling decisions
}

// HeartbeatParams carries all fields sent in a worker heartbeat, including
// runtime metrics that are unexported on Worker. Used by the orchestrator to
// construct a fully-populated Worker for upsert without exposing internals.
type HeartbeatParams struct {
	ID           string
	Status       WorkerStatus
	Address      string
	Port         int
	Capacity     int
	CpuBudget    int
	MemBudget    int
	CpuUsage     int
	MemUsage     int
	FencingToken int64
}

type WorkerService struct {
	orchestratorClient orchestratorv1.OrchestratorServiceClient

	mu          sync.Mutex
	heartbeatMu sync.Mutex
	worker      Worker
	sandboxes   SandboxManager
	// needsRegister is true until the process holds a fencing token, and again
	// when the orchestrator says it no longer knows the worker. The token
	// held is then kept and presented, so the new one is above it. Guarded by
	// heartbeatMu.
	needsRegister bool
}

type CreateSandboxInput struct {
	ID         string
	Runtime    string
	Image      string
	Port       int32
	TTL        int64
	VcpuCount  int32
	MemSizeMib int32
	PreviewURL string
}

type ExecInSandboxInput struct {
	Argv      []string
	Env       map[string]string
	SandboxID string
	cwd       string
}

// NewWorkerFromHeartbeat builds a Worker ready for repo.Register or repo.Update
// from heartbeat params received by the orchestrator.
func NewWorkerFromHeartbeat(p HeartbeatParams) Worker {
	return Worker{
		ID:           p.ID,
		Status:       p.Status,
		Address:      p.Address,
		Port:         p.Port,
		Capacity:     p.Capacity,
		FencingToken: p.FencingToken,
		Budget: Worker_Budget{
			Cpu_budget: p.CpuBudget,
			Mem_budget: p.MemBudget,
		},
		Last_heartbeat: time.Now().UTC(),
		cpu_usage:      p.CpuUsage,
		mem_usage:      p.MemUsage,
	}
}
