package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	sandboxpkg "github/nallanos/fire2/internal/packages/sandbox"
	workerpkg "github/nallanos/fire2/internal/packages/worker"
	"github/nallanos/fire2/internal/timing"
)

// CreateSandboxArgs are the arguments for the create-sandbox river job.
// Only the sandbox ID is stored; all other fields are read from the DB row
// so job args never drift from the source of truth.
type CreateSandboxArgs struct {
	SandboxID string `json:"sandbox_id"`
}

func (CreateSandboxArgs) Kind() string { return "create_sandbox" }

// Bounds on the orchestrator's calls to a worker. A worker the network drops
// packets to (not one that refuses the connection) would otherwise hold the job
// until River's own timeout, and keep a HTTP caller waiting.
const (
	// candidatesTimeout bounds all the GetWorkerInfo calls of one scheduling
	// step (buildCandidates).
	candidatesTimeout = 5 * time.Second
	// defaultCreateSandboxCallTimeout bounds one CreateSandbox call. The worker
	// bounds the boot to 30s itself (sandboxmgr bootTimeout), then answers.
	defaultCreateSandboxCallTimeout = 45 * time.Second
	// defaultRemoveSandboxCallTimeout bounds one removal, from the database
	// read of the worker to the worker's answer. Removing includes stopping the
	// VM (3s of grace, then a kill) and the device-mapper EBUSY retries, up to 5s.
	defaultRemoveSandboxCallTimeout = 15 * time.Second

	// JobTimeout is what a River job gets (river.Config.JobTimeout): the slowest
	// attempt of the create job, a scheduling step then a CreateSandbox call,
	// plus room for its database round trips. Left to River's default (1m) the
	// room would be 10s, one slow query from a job cancelled mid-call.
	JobTimeout = candidatesTimeout + defaultCreateSandboxCallTimeout + 30*time.Second
)

// Variables so a test does not wait the real delays.
var (
	createSandboxCallTimeout = defaultCreateSandboxCallTimeout
	removeSandboxCallTimeout = defaultRemoveSandboxCallTimeout
)

// CleanupSandboxArgs are the arguments for the cleanup river job.
type CleanupSandboxArgs struct {
	SandboxID string `json:"sandbox_id"`
	// TargetStatus is the terminal status to set once cleanup completes.
	// Empty defaults to StatusFailed, matching the original caller
	// (maybeCleanup, after exhausted create-job retries). A user-initiated
	// delete sets this to StatusStopped instead — same teardown, different
	// terminal meaning.
	TargetStatus string `json:"target_status,omitempty"`
}

func (CleanupSandboxArgs) Kind() string { return "cleanup_sandbox" }

// CreateSandboxWorker processes create_sandbox jobs.
// It drives the sandbox through the state machine one step per attempt;
// because status is written only after a step succeeds, retries are safe.
type CreateSandboxWorker struct {
	river.WorkerDefaults[CreateSandboxArgs]
	pool        *pgxpool.Pool
	sandboxRepo sandboxpkg.Repository
	workerRepo  workerpkg.Repository
	scheduler   *Scheduler
}

func NewCreateSandboxWorker(
	pool *pgxpool.Pool,
	sandboxRepo sandboxpkg.Repository,
	workerRepo workerpkg.Repository,
) *CreateSandboxWorker {
	return &CreateSandboxWorker{
		pool:        pool,
		sandboxRepo: sandboxRepo,
		workerRepo:  workerRepo,
		scheduler:   NewScheduler(),
	}
}

func (w *CreateSandboxWorker) Work(ctx context.Context, job *river.Job[CreateSandboxArgs]) (err error) {
	sandboxID := job.Args.SandboxID
	isFinalAttempt := job.Attempt >= job.MaxAttempts

	// Where the attempt spends its time, logged when it ends (see logJobTiming).
	rec := timing.New()
	ctx = timing.NewContext(ctx, rec)
	defer func() {
		// Tell the waiting HTTP request now, not when River's completer gets to it.
		if out, ok := outcomeOf(err); ok {
			createDone.done(sandboxID, out)
		}
		logJobTiming(ctx, job, rec, err)
	}()

	sbx, err := w.sandboxRepo.GetByID(ctx, sandboxID)
	rec.Mark("db_get_sandbox")
	if err != nil {
		return fmt.Errorf("get sandbox %s: %w", sandboxID, err)
	}

	switch sbx.Status {
	case sandboxpkg.StatusPending:
		return w.stepScheduling(ctx, sandboxID, isFinalAttempt, job)
	case sandboxpkg.StatusScheduling:
		return w.stepAssign(ctx, sbx, isFinalAttempt, job)
	case sandboxpkg.StatusAssigned:
		return w.stepStartSandbox(ctx, sbx, isFinalAttempt, job)
	case sandboxpkg.StatusStarting:
		return w.stepAcknowledge(ctx, sandboxID, isFinalAttempt, job)
	case sandboxpkg.StatusRunning,
		sandboxpkg.StatusStopped,
		sandboxpkg.StatusFailed,
		sandboxpkg.StatusCleanupPending,
		sandboxpkg.StatusCleanedUp:
		_, err := settled(sbx)
		return err
	default:
		return fmt.Errorf("unexpected sandbox status %q for sandbox %s", sbx.Status, sandboxID)
	}
}

// settled reports whether the create job has nothing left to do for sbx: it
// is running (nil), or it ended without coming up (a cancellation).
//
// A sandbox can end under its job: liveness, the TTL, a delete, a dead VM.
// Such a job must be cancelled, not completed. A completed job tells the HTTP
// handler the sandbox was created, and it answers 201 for a sandbox that is
// gone. Cancelling also stops River from retrying a job that cannot succeed.
func settled(sbx sandboxpkg.Sandbox) (bool, error) {
	switch sbx.Status {
	case sandboxpkg.StatusRunning:
		return true, nil
	case sandboxpkg.StatusStopped, sandboxpkg.StatusFailed, sandboxpkg.StatusCleanupPending, sandboxpkg.StatusCleanedUp:
		return true, river.JobCancel(fmt.Errorf("sandbox %s ended as %s before it came up", sbx.ID, sbx.Status))
	}
	return false, nil
}

// movedUnder is what a step does when its guarded update changed nothing: the
// sandbox moved since the job read it (a delete, the TTL, the creation timeout,
// the event handler). It reads the sandbox again and reports what it became:
// nil if it is running, a cancellation if it ended, and otherwise an error so
// River retries the job from the sandbox's real status. Returning nil here
// would complete the job for a sandbox that did not come up.
func (w *CreateSandboxWorker) movedUnder(ctx context.Context, sandboxID, step string, isFinal bool, job *river.Job[CreateSandboxArgs]) error {
	sbx, err := w.sandboxRepo.GetByID(ctx, sandboxID)
	if err != nil {
		return w.maybeCleanup(ctx, sandboxID, isFinal, job, err)
	}
	if done, err := settled(sbx); done {
		return err
	}
	return w.maybeCleanup(ctx, sandboxID, isFinal, job, fmt.Errorf("sandbox %s moved to %s during %s", sandboxID, sbx.Status, step))
}

// stepScheduling transitions pending → scheduling.
func (w *CreateSandboxWorker) stepScheduling(ctx context.Context, sandboxID string, isFinal bool, job *river.Job[CreateSandboxArgs]) error {
	_, n, err := w.sandboxRepo.UpdateStatus(ctx, sandboxID, sandboxpkg.StatusScheduling, sandboxpkg.StatusPending)
	timing.FromContext(ctx).Mark("db_set_scheduling")
	if err != nil {
		return w.maybeCleanup(ctx, sandboxID, isFinal, job, fmt.Errorf("set scheduling: %w", err))
	}
	if n == 0 {
		return w.movedUnder(ctx, sandboxID, "scheduling", isFinal, job)
	}
	// Re-enter to run the scheduling step in the same Work() call.
	sbx, err := w.sandboxRepo.GetByID(ctx, sandboxID)
	if err != nil {
		return w.maybeCleanup(ctx, sandboxID, isFinal, job, err)
	}
	return w.stepAssign(ctx, sbx, isFinal, job)
}

// stepAssign picks a worker and transitions scheduling → assigned.
func (w *CreateSandboxWorker) stepAssign(ctx context.Context, sbx sandboxpkg.Sandbox, isFinal bool, job *river.Job[CreateSandboxArgs]) error {
	if sbx.WorkerID != nil {
		// Already assigned — skip straight to container start.
		return w.stepStartSandbox(ctx, sbx, isFinal, job)
	}

	rec := timing.FromContext(ctx)
	workers, err := w.workerRepo.List(ctx)
	rec.Mark("db_list_workers")
	if err != nil {
		return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("list workers: %w", err))
	}

	// The load info behind candidates is a snapshot, so the chosen worker may
	// have filled up since. AssignWorker is the authoritative check: when it
	// reports the worker full, drop it and choose again among the others.
	candidates := buildCandidates(ctx, workers)
	rec.Mark("candidates")
	var assigned sandboxpkg.Sandbox
	droppedFull := false
	for {
		chosen, err := w.scheduler.ChooseLeastUsedWorker(candidates)
		if errors.Is(err, ErrClusterFull) {
			// Retrying with backoff won't free capacity fast enough to be useful
			// and the HTTP caller is waiting: fail fast, treat as final.
			return w.maybeCleanup(ctx, sbx.ID, true, job, fmt.Errorf("choose worker: %w", err))
		}
		if err != nil {
			if droppedFull && errors.Is(err, ErrNoWorkerCandidates) {
				// Every candidate was dropped for being full.
				return w.maybeCleanup(ctx, sbx.ID, true, job, fmt.Errorf("choose worker: %w", ErrClusterFull))
			}
			return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("choose worker: %w", err))
		}

		assigned, err = w.sandboxRepo.AssignWorker(ctx, sbx.ID, chosen.Worker.ID)
		rec.Mark("db_assign")
		if errors.Is(err, sandboxpkg.ErrWorkerFull) {
			droppedFull = true
			candidates = slices.DeleteFunc(candidates, func(c WorkerCandidate) bool {
				return c.Worker.ID == chosen.Worker.ID
			})
			continue
		}
		if err != nil {
			return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("assign worker: %w", err))
		}
		break
	}
	if assigned.WorkerID == nil {
		// Guard rejected the update: the status moved since the job read it.
		return w.movedUnder(ctx, sbx.ID, "assignment", isFinal, job)
	}

	return w.stepStartSandbox(ctx, assigned, isFinal, job)
}

// stepStartSandbox calls the worker gRPC and transitions assigned → starting.
func (w *CreateSandboxWorker) stepStartSandbox(ctx context.Context, sbx sandboxpkg.Sandbox, isFinal bool, job *river.Job[CreateSandboxArgs]) error {
	if sbx.WorkerID == nil {
		return w.maybeCleanup(ctx, sbx.ID, isFinal, job, errors.New("sandbox has no worker_id at assigned step"))
	}

	// Start the timer to measure how long it takes to start the sandbox. This is useful for monitoring and debugging.
	startTime := time.Now()

	// Resolve full address from worker row.
	rec := timing.FromContext(ctx)
	worker, err := w.workerRepo.Get(ctx, *sbx.WorkerID)
	rec.Mark("db_get_worker")
	if err != nil {
		return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("get worker %s: %w", *sbx.WorkerID, err))
	}
	address := normalizeWorkerAddress(worker.Address, int32(worker.Port))

	client, err := WorkerClient(ctx, address)
	if err != nil {
		return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("connect worker %s: %w", *sbx.WorkerID, err))
	}
	defer client.Close()

	callCtx, cancel := context.WithTimeout(ctx, createSandboxCallTimeout)
	defer cancel()
	_, grpcErr := client.CreateSandbox(callCtx, &workerv1.CreateSandboxRequest{
		Id:         sbx.ID,
		Runtime:    sbx.Runtime,
		Image:      sbx.Image,
		Port:       sbx.Port,
		Ttl:        sbx.TTL,
		PreviewUrl: sbx.PreviewURL,
		VcpuCount:  sbx.VcpuCount,
		MemSizeMib: sbx.MemSizeMib,
	})
	if grpcErr != nil {
		return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("worker CreateSandbox: %w", grpcErr))
	}

	// Measure the time it takes to start the sandbox.
	slog.Info("create_sandbox: sandbox started", "sandbox_id", sbx.ID, "duration", time.Since(startTime).String())

	rec.Skip() // the call recorded its own steps
	_, n, err := w.sandboxRepo.UpdateStatus(ctx, sbx.ID, sandboxpkg.StatusStarting, sandboxpkg.StatusAssigned)
	rec.Mark("db_set_starting")
	if err != nil {
		return w.maybeCleanup(ctx, sbx.ID, isFinal, job, fmt.Errorf("set starting: %w", err))
	}
	if n == 0 {
		slog.Info("create_sandbox: status guard rejected starting update, may have been advanced by event handler", "sandbox_id", sbx.ID)
	}

	return w.stepAcknowledge(ctx, sbx.ID, isFinal, job)
}

// stepAcknowledge transitions starting → running (the event handler may have done this already).
func (w *CreateSandboxWorker) stepAcknowledge(ctx context.Context, sandboxID string, isFinal bool, job *river.Job[CreateSandboxArgs]) error {
	rec := timing.FromContext(ctx)
	rec.Skip()
	sbx, err := w.sandboxRepo.GetByID(ctx, sandboxID)
	rec.Mark("db_get_sandbox_ack")
	if err != nil {
		return w.maybeCleanup(ctx, sandboxID, isFinal, job, err)
	}
	// Running: the event handler already flipped it. Ended: it died under us.
	if done, err := settled(sbx); done {
		return err
	}

	_, n, err := w.sandboxRepo.UpdateStatus(ctx, sandboxID, sandboxpkg.StatusRunning,
		sandboxpkg.StatusStarting)
	rec.Mark("db_set_running")
	if err != nil {
		return w.maybeCleanup(ctx, sandboxID, isFinal, job, fmt.Errorf("set running: %w", err))
	}
	if n == 0 {
		return w.movedUnder(ctx, sandboxID, "acknowledgement", isFinal, job)
	}
	return nil
}

// maybeCleanup: on the final attempt, enqueue a cleanup job and mark the sandbox;
// otherwise just return the error so river retries.
func (w *CreateSandboxWorker) maybeCleanup(ctx context.Context, sandboxID string, isFinal bool, job *river.Job[CreateSandboxArgs], origErr error) error {
	if !isFinal {
		return origErr
	}

	slog.Error("create_sandbox: final attempt failed, enqueueing cleanup", "sandbox_id", sandboxID, "err", origErr)

	tx, txErr := w.pool.Begin(ctx)
	if txErr != nil {
		slog.Error("create_sandbox: could not begin cleanup tx", "sandbox_id", sandboxID, "err", txErr)
		return origErr
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, _, updateErr := w.sandboxRepo.WithTx(tx).UpdateStatus(ctx, sandboxID, sandboxpkg.StatusCleanupPending,
		sandboxpkg.StatusPending, sandboxpkg.StatusScheduling, sandboxpkg.StatusAssigned, sandboxpkg.StatusStarting, sandboxpkg.StatusRunning)
	if updateErr != nil {
		slog.Error("create_sandbox: could not set cleanup_pending", "sandbox_id", sandboxID, "err", updateErr)
		return origErr
	}

	riverClient := river.ClientFromContext[pgx.Tx](ctx)
	_, insertErr := riverClient.InsertTx(ctx, tx, CleanupSandboxArgs{SandboxID: sandboxID}, &river.InsertOpts{Queue: "cleanup"})
	if insertErr != nil {
		slog.Error("create_sandbox: could not insert cleanup job", "sandbox_id", sandboxID, "err", insertErr)
		return origErr
	}

	if commitErr := tx.Commit(ctx); commitErr != nil {
		slog.Error("create_sandbox: cleanup tx commit failed", "sandbox_id", sandboxID, "err", commitErr)
		return origErr
	}

	return river.JobCancel(fmt.Errorf("max attempts exhausted for sandbox=%s: %w", sandboxID, origErr))
}

// buildCandidates contacts every live worker via gRPC to fetch its current load
// info. The workers are asked at the same time: a call is a network round trip,
// and asking them one after the other made the step last the sum of their
// distances instead of the longest.
func buildCandidates(ctx context.Context, workers []workerpkg.Worker) []WorkerCandidate {
	gctx, cancel := context.WithTimeout(ctx, candidatesTimeout)
	defer cancel()

	infos := make([]*workerv1.GetWorkerInfoResponse, len(workers))
	var wg sync.WaitGroup
	for i, w := range workers {
		// Defensive liveness check: skip workers whose heartbeat has gone stale
		// before the reaper has flipped their status. This also avoids wasting
		// the 5s GetWorkerInfo timeout below on a worker that is already dead.
		// A zero timeout uses the package default (15s).
		if workerpkg.HeartbeatExpired(w.Last_heartbeat, 0) {
			continue
		}
		addr := normalizeWorkerAddress(w.Address, int32(w.Port))
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := WorkerClient(gctx, addr)
			if err != nil {
				return
			}
			info, err := c.GetWorkerInfo(gctx, &workerv1.GetWorkerInfoRequest{})
			if err != nil {
				return
			}
			infos[i] = info
		}()
	}
	wg.Wait()

	candidates := make([]WorkerCandidate, 0, len(workers))
	for i, w := range workers {
		if infos[i] == nil {
			continue
		}
		// Wrap in the db.Worker-shaped struct the scheduler expects.
		candidates = append(candidates, WorkerCandidate{
			Worker: w,
			Info:   infos[i],
		})
	}
	return candidates
}

// logJobTiming logs where one attempt of the create job spent its time: the
// steps it recorded (worker_* ones are the CreateSandbox call, split as the
// worker reported it), and queue_ms, how long River held the job before this
// attempt started (a difference of the database's clock; it includes the retry
// backoff on a later attempt). Info level when the attempt failed or took more
// than a second, debug otherwise.
func logJobTiming(ctx context.Context, job *river.Job[CreateSandboxArgs], rec *timing.Recorder, err error) {
	level := slog.LevelDebug
	if err != nil || rec.Total() > time.Second {
		level = slog.LevelInfo
	}
	if !slog.Default().Enabled(ctx, level) {
		return
	}
	attrs := []any{"sandbox_id", job.Args.SandboxID, "attempt", job.Attempt}
	if job.AttemptedAt != nil {
		attrs = append(attrs, "queue_ms", float64(job.AttemptedAt.Sub(job.CreatedAt).Microseconds())/1000)
	}
	attrs = append(attrs, rec.LogAttrs()...)
	if err != nil {
		attrs = append(attrs, "err", err.Error())
	}
	slog.Log(ctx, level, "create_sandbox: job timing", attrs...)
}
