package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	authpkg "github/nallanos/fire2/internal/packages/auth"
	sandboxpkg "github/nallanos/fire2/internal/packages/sandbox"
	workerpkg "github/nallanos/fire2/internal/packages/worker"
	"github/nallanos/fire2/internal/testutil"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// execSandboxRepo and execWorkerRepo implement only what the exec handler
// calls: anything else would hit the nil interface they embed and panic.
type execSandboxRepo struct {
	sandboxpkg.Repository
	sandbox sandboxpkg.Sandbox
	err     error
}

func (r execSandboxRepo) GetByID(context.Context, string) (sandboxpkg.Sandbox, error) {
	return r.sandbox, r.err
}

type execWorkerRepo struct {
	workerpkg.Repository
	worker workerpkg.Worker
}

func (r execWorkerRepo) Get(context.Context, string) (workerpkg.Worker, error) {
	return r.worker, nil
}

const (
	execTestSandboxID = "sbx-1"
	execTestUserID    = "user-1"
)

func runningSandbox() sandboxpkg.Sandbox {
	userID, workerID := execTestUserID, "worker-1"
	return sandboxpkg.Sandbox{
		ID:       execTestSandboxID,
		Status:   sandboxpkg.StatusRunning,
		UserID:   &userID,
		WorkerID: &workerID,
	}
}

// execEnv is the exec route in front of a fake worker, which records what it
// is asked.
type execEnv struct {
	handler http.Handler

	mu   sync.Mutex
	reqs []*workerv1.ExecInSandboxRequest
}

func (e *execEnv) workerCalls() []*workerv1.ExecInSandboxRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*workerv1.ExecInSandboxRequest(nil), e.reqs...)
}

// newExecEnv serves the routes for sandbox (or the error getting it), with a
// worker that answers every exec with answer.
func newExecEnv(t *testing.T, sandbox sandboxpkg.Sandbox, getErr error,
	answer func(*workerv1.ExecInSandboxRequest) (*workerv1.ExecInSandboxResponse, error)) *execEnv {
	t.Helper()
	env := &execEnv{}
	fake := testutil.NewFakeWorkerServer(0, 0)
	fake.ExecFunc = func(req *workerv1.ExecInSandboxRequest) (*workerv1.ExecInSandboxResponse, error) {
		env.mu.Lock()
		env.reqs = append(env.reqs, req)
		env.mu.Unlock()
		return answer(req)
	}
	host, port := fake.StartServer(t)

	h := &HTTPHandlers{
		sandboxRepo: execSandboxRepo{sandbox: sandbox, err: getErr},
		workerRepo:  execWorkerRepo{worker: workerpkg.Worker{ID: "worker-1", Address: host, Port: port}},
	}
	env.handler = h.Routes()
	return env
}

// post sends body to the exec route, as the user RequireAuth would have put in
// the context, or as nobody if anonymous.
func (e *execEnv) post(body string, anonymous bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/"+execTestSandboxID+"/exec", strings.NewReader(body))
	if !anonymous {
		req = req.WithContext(context.WithValue(req.Context(), userContextKey{}, authpkg.User{ID: execTestUserID}))
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func answerWith(resp *workerv1.ExecInSandboxResponse, err error) func(*workerv1.ExecInSandboxRequest) (*workerv1.ExecInSandboxResponse, error) {
	return func(*workerv1.ExecInSandboxRequest) (*workerv1.ExecInSandboxResponse, error) { return resp, err }
}

func TestExecRouteReturnsTheCommandsResult(t *testing.T) {
	env := newExecEnv(t, runningSandbox(), nil, answerWith(
		&workerv1.ExecInSandboxResponse{ExitCode: 3, Stdout: []byte("hi\n"), Stderr: []byte("oops")}, nil))

	rec := env.post(`{"command":["sh","-c","echo hi; exit 3"],"env":{"A":"b"},"cwd":"/tmp"}`, false)

	// A command that exits non-zero is an answer, not an error.
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	want := map[string]any{"exit_code": float64(3), "stdout": "hi\n", "stderr": "oops"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("body = %v, want %v", got, want)
	}

	calls := env.workerCalls()
	if len(calls) != 1 {
		t.Fatalf("the worker got %d calls, want 1", len(calls))
	}
	c := calls[0]
	if c.GetSandboxId() != execTestSandboxID || !reflect.DeepEqual(c.GetArgv(), []string{"sh", "-c", "echo hi; exit 3"}) ||
		!reflect.DeepEqual(c.GetEnv(), map[string]string{"A": "b"}) || c.GetCwd() != "/tmp" {
		t.Errorf("the worker got %v", c)
	}
}

func TestExecRouteMapsWorkerErrorsToHTTPStatuses(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		wantCode int
		wantBody string // must be in the body
		hide     string // must not be in the body
	}{
		"the worker refuses the command": {
			err:      status.Error(codes.InvalidArgument, `exec: "nope": executable file not found in $PATH`),
			wantCode: http.StatusBadRequest,
			wantBody: `exec: "nope": executable file not found in $PATH`,
		},
		"the worker does not know the sandbox": {
			err:      status.Error(codes.NotFound, "sandbox not found on worker: sbx-1"),
			wantCode: http.StatusNotFound,
			wantBody: "not found",
		},
		"the sandbox is not running": {
			err:      status.Error(codes.FailedPrecondition, "sandbox is not running: sbx-1"),
			wantCode: http.StatusBadRequest,
			wantBody: "sandbox not running",
		},
		"the agent is unreachable": {
			err:      status.Error(codes.Unavailable, "sandbox agent unreachable"),
			wantCode: http.StatusServiceUnavailable,
			wantBody: "sandbox unavailable",
		},
		"the command ran out of time": {
			err:      status.Error(codes.DeadlineExceeded, "command timed out"),
			wantCode: http.StatusGatewayTimeout,
			wantBody: "command timed out",
		},
		"the worker failed": {
			err:      status.Error(codes.Internal, "secret detail of the worker"),
			wantCode: http.StatusInternalServerError,
			wantBody: "failed to execute command in sandbox",
			hide:     "secret detail",
		},
		"an error that is not a status": {
			err:      errors.New("secret detail of the worker"), // the gRPC server turns it into Unknown
			wantCode: http.StatusInternalServerError,
			wantBody: "failed to execute command in sandbox",
			hide:     "secret detail",
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newExecEnv(t, runningSandbox(), nil, answerWith(nil, tc.err))
			rec := env.post(`{"command":["true"]}`, false)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body, tc.wantCode)
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body = %q, want it to contain %q", rec.Body, tc.wantBody)
			}
			if tc.hide != "" && strings.Contains(rec.Body.String(), tc.hide) {
				t.Errorf("body %q leaks %q", rec.Body, tc.hide)
			}
		})
	}
}

// Every refusal that does not need the worker comes before the call to it.
func TestExecRouteRefusesBeforeCallingTheWorker(t *testing.T) {
	otherUser := "someone-else"
	notRunning := runningSandbox()
	notRunning.Status = sandboxpkg.StatusStarting
	notMine := runningSandbox()
	notMine.UserID = &otherUser

	for name, tc := range map[string]struct {
		sandbox   sandboxpkg.Sandbox
		getErr    error
		body      string
		anonymous bool
		wantCode  int
	}{
		"nobody is logged in":     {sandbox: runningSandbox(), body: `{"command":["true"]}`, anonymous: true, wantCode: http.StatusUnauthorized},
		"the body is not JSON":    {sandbox: runningSandbox(), body: `not json`, wantCode: http.StatusBadRequest},
		"no command":              {sandbox: runningSandbox(), body: `{"command":[]}`, wantCode: http.StatusBadRequest},
		"the sandbox is unknown":  {getErr: sandboxpkg.ErrNotFound, body: `{"command":["true"]}`, wantCode: http.StatusNotFound},
		"the sandbox is not mine": {sandbox: notMine, body: `{"command":["true"]}`, wantCode: http.StatusNotFound},
		"the sandbox is not running": {
			sandbox: notRunning, body: `{"command":["true"]}`, wantCode: http.StatusBadRequest,
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newExecEnv(t, tc.sandbox, tc.getErr, answerWith(&workerv1.ExecInSandboxResponse{}, nil))
			rec := env.post(tc.body, tc.anonymous)
			if rec.Code != tc.wantCode {
				t.Errorf("status = %d (%s), want %d", rec.Code, rec.Body, tc.wantCode)
			}
			if n := len(env.workerCalls()); n != 0 {
				t.Errorf("the worker was called %d time(s)", n)
			}
		})
	}
}
