package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	sandboxpkg "github/nallanos/fire2/internal/packages/sandbox"
	workerpkg "github/nallanos/fire2/internal/packages/worker"
	"github/nallanos/fire2/internal/timing"
)

// listWorkerTimeout bounds how long listSandboxes waits on any single worker.
const listWorkerTimeout = 3 * time.Second

type HTTPHandlers struct {
	pool        *pgxpool.Pool
	sandboxRepo sandboxpkg.Repository
	workerRepo  workerpkg.Repository
	riverClient *river.Client[pgx.Tx]
}

func NewHTTPHandlers(
	pool *pgxpool.Pool,
	sandboxRepo sandboxpkg.Repository,
	workerRepo workerpkg.Repository,
	riverClient *river.Client[pgx.Tx],
) *HTTPHandlers {
	return &HTTPHandlers{
		pool:        pool,
		sandboxRepo: sandboxRepo,
		workerRepo:  workerRepo,
		riverClient: riverClient,
	}
}

func (h *HTTPHandlers) Routes() http.Handler {
	r := chi.NewRouter()
	r.Post("/", h.createSandbox)
	r.Get("/", h.listSandboxes)
	r.Get("/{id}", h.getSandboxByID)
	r.Delete("/{id}", h.deleteSandbox)
	r.Post("/{id}/exec", h.exec)
	return r
}

type createSandboxRequest struct {
	Runtime    string `json:"runtime"`
	Image      string `json:"image"`
	Port       int32  `json:"port"`
	TTL        int64  `json:"ttl"`
	PreviewURL string `json:"preview_url"`
	VcpuCount  int32  `json:"vcpu_count"`
	MemSizeMib int32  `json:"mem_size_mib"`
}

type execRequest struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env"`
	Cwd     string            `json:"cwd"`
}

// execResponse is what a finished command returns. A command that exits
// non-zero is a normal answer (200 with its exit_code), not an error.
// stdout and stderr are text: bytes that are not valid UTF-8 come out as
// U+FFFD.
type execResponse struct {
	ExitCode int32  `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

const errMsgSandboxNotRunning = "sandbox not running"

// Defaults match the Firecracker config validated manually during
// development. Applied whenever the caller doesn't specify a value, so
// requests from clients unaware of these fields still get a Firecracker-valid
// machine-config instead of a rejected vcpu_count of 0. They are the size of
// one worker slot, which is also the most a sandbox may ask for
// (workerpkg.CheckSandboxSize): the worker sizes its capacity in these slots.
const (
	defaultVcpuCount  int32 = workerpkg.SandboxVcpu
	defaultMemSizeMib int32 = workerpkg.SandboxMemMiB
)

func (h *HTTPHandlers) createSandbox(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	var body createSandboxRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, sandboxpkg.ErrMsgInvalidJSON, http.StatusBadRequest)
		return
	}
	if body.Runtime == "" {
		http.Error(w, sandboxpkg.ErrMsgRuntimeRequired, http.StatusBadRequest)
		return
	}
	if err := workerpkg.CheckSandboxSize(body.VcpuCount, body.MemSizeMib); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.TTL <= 0 {
		body.TTL = 3600
	}
	if h.riverClient == nil {
		slog.Error("river client is not configured")
		http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusInternalServerError)
		return
	}

	rec := timing.FromContext(r.Context())
	rec.Mark("parse")

	// Fast-path: refuse early if no workers are registered.
	workers, err := h.workerRepo.List(r.Context())
	if err != nil {
		slog.Error("list workers failed", "err", err)
		http.Error(w, "failed to list workers", http.StatusInternalServerError)
		return
	}
	rec.Mark("db_workers")
	if len(workers) == 0 {
		slog.Warn("no workers available for sandbox creation")
		http.Error(w, "no workers available", http.StatusServiceUnavailable)
		return
	}

	image := body.Image
	if image == "" {
		image = defaultImageForRuntime(body.Runtime)
	}
	port := body.Port
	if port <= 0 {
		port = defaultSandboxPort()
	}
	vcpuCount := body.VcpuCount
	if vcpuCount <= 0 {
		vcpuCount = defaultVcpuCount
	}
	memSizeMib := body.MemSizeMib
	if memSizeMib <= 0 {
		memSizeMib = defaultMemSizeMib
	}

	// Subscribe before the insert so we don't miss the completion event. The job
	// also tells this request directly when it ends (see createWaiters): River's
	// event comes late, so the request takes whichever arrives first.
	eventCh, cancelSub := h.riverClient.Subscribe(
		river.EventKindJobCompleted,
		river.EventKindJobFailed,
		river.EventKindJobCancelled,
	)
	defer cancelSub()

	// Atomically create the sandbox row and enqueue the river job.
	sandboxID := uuid.NewString()
	doneCh, cancelDone := createDone.wait(sandboxID)
	defer cancelDone()
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		slog.Error("begin tx failed", "err", err)
		http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	_, err = h.sandboxRepo.WithTx(tx).Create(r.Context(), sandboxpkg.Sandbox{
		ID:         sandboxID,
		Runtime:    body.Runtime,
		Status:     sandboxpkg.StatusPending,
		Image:      image,
		Port:       port,
		TTL:        body.TTL,
		PreviewURL: body.PreviewURL,
		CreatedAt:  time.Now().UTC(),
		VcpuCount:  vcpuCount,
		MemSizeMib: memSizeMib,
		UserID:     &user.ID,
	})
	if err != nil {
		slog.Error("create sandbox record failed", "sandbox_id", sandboxID, "err", err)
		http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusInternalServerError)
		return
	}

	rec.Mark("db_insert_sandbox")
	insertRes, err := h.riverClient.InsertTx(r.Context(), tx, CreateSandboxArgs{SandboxID: sandboxID}, nil)
	if err != nil {
		slog.Error("insert river job failed", "sandbox_id", sandboxID, "err", err)
		http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusInternalServerError)
		return
	}

	rec.Mark("river_insert")
	if err := tx.Commit(r.Context()); err != nil {
		slog.Error("commit tx failed", "sandbox_id", sandboxID, "err", err)
		http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusInternalServerError)
		return
	}
	rec.Mark("db_commit")

	jobID := insertRes.Job.ID

	respondCreated := func() {
		sbx, fetchErr := h.sandboxRepo.GetByID(r.Context(), sandboxID)
		if fetchErr != nil {
			http.Error(w, sandboxpkg.ErrMsgFetchSandboxFailed, http.StatusInternalServerError)
			return
		}
		rec.Mark("db_fetch")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(sbx)
	}
	respondCancelled := func(clusterFull bool) {
		if clusterFull {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "no worker capacity available", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusBadGateway)
	}

	for {
		select {
		case <-r.Context().Done():
			slog.Warn("create sandbox request canceled", "sandbox_id", sandboxID, "err", r.Context().Err())
			return
		case out := <-doneCh:
			rec.Mark("wait_job")
			switch out {
			case createRunning:
				respondCreated()
			default:
				respondCancelled(out == createClusterFull)
			}
			return
		case event, ok := <-eventCh:
			if !ok {
				slog.Error("river subscription closed before job completion", "sandbox_id", sandboxID, "job_id", jobID)
				http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusBadGateway)
				return
			}
			if event == nil || event.Job == nil || event.Job.ID != jobID {
				continue
			}

			switch event.Kind {
			case river.EventKindJobCompleted:
				rec.Mark("wait_job")
				recordJobTiming(rec, insertRes.Job, event.Job)
				respondCreated()
				return
			case river.EventKindJobCancelled:
				rec.Mark("wait_job")
				recordJobTiming(rec, insertRes.Job, event.Job)
				respondCancelled(jobFailedClusterFull(event.Job))
				return
			case river.EventKindJobFailed:
				if event.Job.State != rivertype.JobStateDiscarded {
					continue
				}
				rec.Mark("wait_job")
				recordJobTiming(rec, insertRes.Job, event.Job)
				http.Error(w, sandboxpkg.ErrMsgCreateSandboxFailed, http.StatusBadGateway)
				return
			}
		}
	}
}

// recordJobTiming splits the wait for the create job into what River's own
// rows say: the queue wait (inserted to first attempt started), the attempts
// (started to finalized, the retries' backoff included), and the lag until the
// handler heard of the end. These overlap wait_job, they do not add to it. The
// first two are differences of the database's clock. The last compares the
// database's clock with this process's, so it is only as good as their
// synchronisation.
func recordJobTiming(rec *timing.Recorder, inserted, ended *rivertype.JobRow) {
	if rec == nil || inserted == nil || ended == nil || ended.FinalizedAt == nil {
		return
	}
	if at := ended.AttemptedAt; at != nil {
		rec.Add("job_queue", at.Sub(inserted.CreatedAt))
		rec.Add("job_run", ended.FinalizedAt.Sub(*at))
	}
	rec.Add("job_event_lag", time.Since(*ended.FinalizedAt))
}

// jobFailedClusterFull reports whether the job's last attempt failed because
// the scheduler found every active worker saturated. River only keeps error
// strings on the job row, so the match is on ErrClusterFull's message.
func jobFailedClusterFull(job *rivertype.JobRow) bool {
	if job == nil || len(job.Errors) == 0 {
		return false
	}
	return strings.Contains(job.Errors[len(job.Errors)-1].Error, ErrClusterFull.Error())
}

func (h *HTTPHandlers) getSandboxByID(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, sandboxpkg.ErrMsgIDRequired, http.StatusBadRequest)
		return
	}

	sbx, err := h.sandboxRepo.GetByID(r.Context(), id)
	timing.FromContext(r.Context()).Mark("db_sandbox")
	if err != nil {
		if errors.Is(err, sandboxpkg.ErrNotFound) {
			http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusNotFound)
			return
		}
		http.Error(w, sandboxpkg.ErrMsgFetchSandboxFailed, http.StatusInternalServerError)
		return
	}

	// 404 rather than 403 for someone else's sandbox — don't confirm the ID
	// exists to a caller who doesn't own it.
	if sbx.UserID == nil || *sbx.UserID != user.ID {
		http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sbx)
}

func (h *HTTPHandlers) listSandboxes(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	// List all active workers in the database
	workers, err := h.workerRepo.ListActive(r.Context())
	rec := timing.FromContext(r.Context())
	rec.Mark("db_workers")
	if err != nil {
		slog.Error("list workers failed", "err", err)
		http.Error(w, "failed to list workers", http.StatusInternalServerError)
		return
	}

	// Collect running sandboxes from all active workers
	// Workers are queried in parallel, each with its own timeout, so one slow
	// or unreachable worker can't stall the whole listing. Each goroutine
	// writes only to its own slot in perWorker, so no mutex is needed.
	perWorker := make([][]sandboxpkg.Sandbox, len(workers))
	var wg sync.WaitGroup

	for i, worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			ctx, cancel := context.WithTimeout(r.Context(), listWorkerTimeout)
			defer cancel()

			client, err := WorkerClient(ctx, normalizeWorkerAddress(worker.Address, int32(worker.Port)))
			if err != nil {
				slog.Error("create worker gRPC client failed", "worker_id", worker.ID, "err", err)
				return
			}
			defer client.Close()

			sbxResp, err := client.ListRunningSandboxes(ctx, &workerv1.ListRunningSandboxesRequest{})
			if err != nil {
				slog.Error("list running sandboxes failed", "worker_id", worker.ID, "err", err)
				return
			}

			for _, sbx := range sbxResp.ContainerIds {
				sandbox, err := h.sandboxRepo.GetByID(ctx, sbx)
				if err != nil {
					slog.Error("fetch sandbox details failed", "sandbox_id", sbx, "err", err)
					continue
				}
				if sandbox.UserID == nil || *sandbox.UserID != user.ID {
					continue
				}
				perWorker[i] = append(perWorker[i], sandbox)
			}
		}()
	}
	wg.Wait()
	rec.Mark("workers")

	sandboxes := make([]sandboxpkg.Sandbox, 0)
	for _, s := range perWorker {
		sandboxes = append(sandboxes, s...)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sandboxes)
}

// deleteSandbox asks for a sandbox to be torn down. Deletion is asynchronous
// — this only transitions the row to cleanup_pending and enqueues the same
// cleanup_sandbox job the create-job's exhausted-retry path uses, with
// TargetStatus set to "stopped" so a deliberate delete reads differently
// from a genuine failure once cleanup completes.
func (h *HTTPHandlers) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, sandboxpkg.ErrMsgIDRequired, http.StatusBadRequest)
		return
	}

	sbx, err := h.sandboxRepo.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, sandboxpkg.ErrNotFound) {
			http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusNotFound)
			return
		}
		http.Error(w, sandboxpkg.ErrMsgFetchSandboxFailed, http.StatusInternalServerError)
		return
	}
	if sbx.UserID == nil || *sbx.UserID != user.ID {
		http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusNotFound)
		return
	}

	// Already terminal (or already being cleaned up): idempotent no-op.
	switch sbx.Status {
	case sandboxpkg.StatusStopped, sandboxpkg.StatusFailed, sandboxpkg.StatusCleanupPending, sandboxpkg.StatusCleanedUp:
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if h.riverClient == nil {
		slog.Error("river client is not configured")
		http.Error(w, "delete sandbox failed", http.StatusInternalServerError)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		slog.Error("delete sandbox: begin tx failed", "sandbox_id", id, "err", err)
		http.Error(w, "delete sandbox failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	_, n, err := h.sandboxRepo.WithTx(tx).UpdateStatus(r.Context(), id, sandboxpkg.StatusCleanupPending,
		sandboxpkg.StatusPending, sandboxpkg.StatusScheduling, sandboxpkg.StatusAssigned,
		sandboxpkg.StatusStarting, sandboxpkg.StatusRunning)
	if err != nil {
		slog.Error("delete sandbox: set cleanup_pending failed", "sandbox_id", id, "err", err)
		http.Error(w, "delete sandbox failed", http.StatusInternalServerError)
		return
	}
	if n == 0 {
		// Status advanced concurrently (e.g. it just failed on its own) —
		// idempotent from the caller's point of view.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if _, err := h.riverClient.InsertTx(r.Context(), tx, CleanupSandboxArgs{
		SandboxID:    id,
		TargetStatus: string(sandboxpkg.StatusStopped),
	}, &river.InsertOpts{Queue: "cleanup"}); err != nil {
		slog.Error("delete sandbox: insert cleanup job failed", "sandbox_id", id, "err", err)
		http.Error(w, "delete sandbox failed", http.StatusInternalServerError)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		slog.Error("delete sandbox: commit tx failed", "sandbox_id", id, "err", err)
		http.Error(w, "delete sandbox failed", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

func (h *HTTPHandlers) exec(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	var body execRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, sandboxpkg.ErrMsgInvalidJSON, http.StatusBadRequest)
		return
	}
	if len(body.Command) == 0 {
		http.Error(w, "command required", http.StatusBadRequest)
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, sandboxpkg.ErrMsgIDRequired, http.StatusBadRequest)
		return
	}

	rec := timing.FromContext(r.Context())
	rec.Mark("parse")
	sandbox, err := h.sandboxRepo.GetByID(r.Context(), id)
	rec.Mark("db_sandbox")
	if err != nil {
		if errors.Is(err, sandboxpkg.ErrNotFound) {
			http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusNotFound)
			return
		}
		http.Error(w, sandboxpkg.ErrMsgFetchSandboxFailed, http.StatusInternalServerError)
		return
	}
	if sandbox.UserID == nil || *sandbox.UserID != user.ID {
		http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusNotFound)
		return
	}

	if sandbox.Status != sandboxpkg.StatusRunning {
		http.Error(w, errMsgSandboxNotRunning, http.StatusBadRequest)
		return
	}

	worker, err := h.workerRepo.Get(r.Context(), *sandbox.WorkerID)
	rec.Mark("db_worker")
	if err != nil {
		http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusInternalServerError)
		return
	}

	client, err := WorkerClient(r.Context(), normalizeWorkerAddress(worker.Address, int32(worker.Port)))
	rec.Mark("client_new")
	if err != nil {
		http.Error(w, sandboxpkg.ErrMsgNotFound, http.StatusInternalServerError)
		return
	}

	defer client.Close()

	// The exec request is proxied to the worker, which will handle the actual execution inside the sandbox.
	resp, err := client.Exec(r.Context(), &workerv1.ExecInSandboxRequest{
		SandboxId: sandbox.ID,
		Argv:      body.Command,
		Env:       body.Env,
		Cwd:       body.Cwd,
	})
	if err != nil {
		if r.Context().Err() != nil {
			return // the client left, and the worker killed the command: nobody reads an answer
		}
		code, msg := execHTTPError(err)
		if code >= http.StatusInternalServerError {
			slog.Error("exec in sandbox failed", "sandbox_id", sandbox.ID, "worker_id", worker.ID, "err", err)
		}
		http.Error(w, msg, code)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(execResponse{
		ExitCode: resp.GetExitCode(),
		Stdout:   string(resp.GetStdout()),
		Stderr:   string(resp.GetStderr()),
	})
}

// execHTTPError maps what the worker answered to an exec call onto an HTTP
// status and a message for the caller. Only InvalidArgument carries the
// worker's own words: they say what is wrong with the command, the cwd or the
// environment. The others get a fixed message.
func execHTTPError(err error) (int, string) {
	st, _ := status.FromError(err) // not a gRPC error: codes.Unknown, the default case
	switch st.Code() {
	case codes.InvalidArgument:
		return http.StatusBadRequest, st.Message()
	case codes.NotFound:
		// The database says running, the worker does not know the sandbox: it
		// is on its way to being failed by the reaper.
		return http.StatusNotFound, sandboxpkg.ErrMsgNotFound
	case codes.FailedPrecondition:
		return http.StatusBadRequest, errMsgSandboxNotRunning
	case codes.Unavailable:
		return http.StatusServiceUnavailable, "sandbox unavailable"
	case codes.DeadlineExceeded:
		return http.StatusGatewayTimeout, "command timed out"
	default:
		return http.StatusInternalServerError, "failed to execute command in sandbox"
	}
}

func defaultImageForRuntime(runtime string) string {
	switch strings.ToLower(strings.TrimSpace(runtime)) {
	case "node", "nodejs", "javascript", "typescript":
		return "node:20-alpine"
	case "python", "py":
		return "python:3.12-alpine"
	case "go", "golang":
		return "golang:1.23-alpine"
	default:
		return "node:20-alpine"
	}
}

func defaultSandboxPort() int32 {
	return int32(10000 + (time.Now().UnixNano() % 50000))
}
