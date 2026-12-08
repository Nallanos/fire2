package sandboxmgr

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	runtimeClient "github/nallanos/fire2/internal/packages/runtime"
)

type fakeVM struct {
	mu        sync.Mutex
	state     State
	stateErr  error
	panicOn   bool
	stopped   bool
	cleaned   bool
	createErr error
	gate      chan struct{} // Create blocks until closed, if set
	exit      chan error    // Wait returns what is sent here

	execResp    ExecResponse
	execErr     error
	execGate    chan struct{}   // Exec blocks until closed, if set
	execEntered chan struct{}   // Exec signals here when it is called, if set
	execGot     []*Command      // the commands Exec received
	execCtx     context.Context // the context of the last Exec
}

func (f *fakeVM) Create(context.Context) error {
	if f.gate != nil {
		<-f.gate
	}
	return f.createErr
}

func (f *fakeVM) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	return nil
}

func (f *fakeVM) Wait(ctx context.Context) error {
	select {
	case err := <-f.exit:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeVM) State(context.Context) (State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panicOn {
		panic("boom")
	}
	return f.state, f.stateErr
}

func (f *fakeVM) Cleanup() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleaned = true
	return nil
}

// Exec answers with execResp and execErr, after execGate if set.
func (f *fakeVM) Exec(ctx context.Context, cmd *Command) (ExecResponse, error) {
	f.mu.Lock()
	f.execGot = append(f.execGot, cmd)
	f.execCtx = ctx
	resp, err, gate, entered := f.execResp, f.execErr, f.execGate, f.execEntered
	f.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}
	return resp, err
}

// execCalls returns the commands the VM received.
func (f *fakeVM) execCalls() []*Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*Command(nil), f.execGot...)
}

func (f *fakeVM) set(fn func(*fakeVM)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

type harness struct {
	m *Manager

	mu       sync.Mutex
	vms      map[string]*fakeVM
	alive    map[string]*fakeVM // VMs a previous worker left running
	reaped   []string
	disk     []string
	reapGate chan struct{}
}

// newHarness builds a Manager whose next VMs come from template (copied per
// sandbox), polling every millisecond.
func newHarness(t *testing.T, template func(id string) *fakeVM) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &harness{vms: make(map[string]*fakeVM), alive: make(map[string]*fakeVM)}
	newVM := func(in CreateInput) (vm, error) {
		v := template(in.ID)
		h.mu.Lock()
		h.vms[in.ID] = v
		h.mu.Unlock()
		return v, nil
	}
	reap := func(id string) error {
		h.mu.Lock()
		gate := h.reapGate
		h.reaped = append(h.reaped, id)
		h.mu.Unlock()
		if gate != nil {
			<-gate
		}
		return nil
	}
	listDisk := func() ([]string, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return append([]string(nil), h.disk...), nil
	}
	attach := func(id string) (vm, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if v, ok := h.alive[id]; ok {
			return v, nil
		}
		return nil, errors.New("no live shim")
	}
	h.m = newManager(ctx, newVM, attach, reap, listDisk)
	h.m.pollInterval = time.Millisecond
	return h
}

func runningVM(string) *fakeVM {
	return &fakeVM{state: StateRunning, exit: make(chan error, 1)}
}

func (h *harness) vm(id string) *fakeVM {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.vms[id]
}

func (h *harness) reapedIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.reaped...)
}

func nextEvent(t *testing.T, m *Manager) StateChange {
	t.Helper()
	select {
	case ev := <-m.Events():
		return ev
	case <-time.After(time.Second):
		t.Fatal("no state change emitted")
		return StateChange{}
	}
}

func noEvent(t *testing.T, m *Manager, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-m.Events():
		t.Fatalf("unexpected state change: %+v", ev)
	case <-time.After(wait):
	}
}

func snapshotState(m *Manager, id string) (State, bool) {
	for _, e := range m.Snapshot() {
		if e.GetSandboxId() == id {
			return e.GetState(), true
		}
	}
	return 0, false
}

const sbx = "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c01"

func TestCreateReportsRunningOnceOnly(t *testing.T) {
	h := newHarness(t, runningVM)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if ev := nextEvent(t, h.m); ev.SandboxID != sbx || ev.State != StateRunning {
		t.Fatalf("event = %+v, want %s RUNNING", ev, sbx)
	}
	// The state is polled every millisecond but doesn't change: diff-only.
	noEvent(t, h.m, 30*time.Millisecond)

	if st, ok := snapshotState(h.m, sbx); !ok || st != StateRunning {
		t.Fatalf("snapshot state = %v (tracked=%v), want RUNNING", st, ok)
	}
}

func TestQueryFailureIsUnknown(t *testing.T) {
	h := newHarness(t, runningVM)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	nextEvent(t, h.m) // RUNNING

	h.vm(sbx).set(func(f *fakeVM) { f.stateErr = errors.New("api timeout") })
	if ev := nextEvent(t, h.m); ev.State != StateUnknown {
		t.Fatalf("event = %+v, want UNKNOWN", ev)
	}
}

func TestProcessExitIsDeadAndStaysTracked(t *testing.T) {
	h := newHarness(t, runningVM)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	nextEvent(t, h.m) // RUNNING

	h.vm(sbx).exit <- errors.New("signal: killed")
	if ev := nextEvent(t, h.m); ev.State != StateDead {
		t.Fatalf("event = %+v, want DEAD", ev)
	}
	// DEAD is final: polling stops, nothing else is reported.
	noEvent(t, h.m, 30*time.Millisecond)

	if st, ok := snapshotState(h.m, sbx); !ok || st != StateDead {
		t.Fatalf("snapshot state = %v (tracked=%v), want DEAD and still tracked", st, ok)
	}

	if err := h.m.Remove(sbx); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok := snapshotState(h.m, sbx); ok {
		t.Fatal("removed sandbox still tracked")
	}
}

func TestPanickingServiceIsDeadAndRemoveReaps(t *testing.T) {
	h := newHarness(t, runningVM)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	nextEvent(t, h.m) // RUNNING

	h.vm(sbx).set(func(f *fakeVM) { f.panicOn = true })
	if ev := nextEvent(t, h.m); ev.State != StateDead {
		t.Fatalf("event = %+v, want DEAD", ev)
	}

	if err := h.m.Remove(sbx); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := h.reapedIDs(); len(got) != 1 || got[0] != sbx {
		t.Fatalf("reaped = %v, want [%s]: no actor left to clean up", got, sbx)
	}
}

func TestLivenessMarksExitedServiceDead(t *testing.T) {
	h := newHarness(t, runningVM)

	// A Service whose goroutine exited without reporting (not a panic).
	done := make(chan struct{})
	close(done)
	h.m.mu.Lock()
	h.m.services[sbx] = &entry{svc: &Service{id: sbx, done: done}, state: StateRunning}
	h.m.mu.Unlock()

	h.m.checkLiveness()
	if ev := nextEvent(t, h.m); ev.SandboxID != sbx || ev.State != StateDead {
		t.Fatalf("event = %+v, want %s DEAD", ev, sbx)
	}
	if st, ok := snapshotState(h.m, sbx); !ok || st != StateDead {
		t.Fatalf("snapshot state = %v (tracked=%v), want DEAD and still tracked", st, ok)
	}
	h.m.checkLiveness()
	noEvent(t, h.m, 10*time.Millisecond)
}

func TestCreateIsIdempotent(t *testing.T) {
	h := newHarness(t, runningVM)
	h.m.SetCapacity(1)
	for range 2 {
		if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}
	if n := len(h.m.Snapshot()); n != 1 {
		t.Fatalf("tracked = %d, want 1", n)
	}
}

func TestCapacityCountsDeadSandboxes(t *testing.T) {
	h := newHarness(t, runningVM)
	h.m.SetCapacity(1)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	nextEvent(t, h.m) // RUNNING
	h.vm(sbx).exit <- nil
	nextEvent(t, h.m) // DEAD

	err := h.m.Create(CreateInput{ID: "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c02"})
	if !errors.Is(err, ErrAtCapacity) {
		t.Fatalf("Create = %v, want ErrAtCapacity: a DEAD sandbox still holds its volume", err)
	}
}

func TestFailedCreateCleansUpAndUntracks(t *testing.T) {
	h := newHarness(t, func(string) *fakeVM {
		return &fakeVM{createErr: errors.New("no kernel"), exit: make(chan error, 1)}
	})
	if err := h.m.Create(CreateInput{ID: sbx}); err == nil {
		t.Fatal("Create succeeded, want error")
	}
	if _, ok := snapshotState(h.m, sbx); ok {
		t.Fatal("failed sandbox still tracked")
	}
	v := h.vm(sbx)
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.stopped || !v.cleaned {
		t.Fatalf("stopped=%v cleaned=%v, want both", v.stopped, v.cleaned)
	}
}

func TestStopKeepsSandboxUntilRemove(t *testing.T) {
	h := newHarness(t, runningVM)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := h.m.Stop(sbx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	v := h.vm(sbx)
	v.mu.Lock()
	stopped, cleaned := v.stopped, v.cleaned
	v.mu.Unlock()
	if !stopped || cleaned {
		t.Fatalf("stopped=%v cleaned=%v, want stopped only", stopped, cleaned)
	}
	if _, ok := snapshotState(h.m, sbx); !ok {
		t.Fatal("stopped sandbox must stay tracked until Remove")
	}

	if err := h.m.Remove(sbx); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.cleaned {
		t.Fatal("Remove did not clean up")
	}
}

func TestUnknownSandbox(t *testing.T) {
	h := newHarness(t, runningVM)
	if err := h.m.Stop(sbx); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Stop = %v, want ErrSandboxNotFound", err)
	}
	if err := h.m.Remove(sbx); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Remove = %v, want ErrSandboxNotFound", err)
	}
}

// A sandbox ID names directories the worker creates and removes recursively as
// root: one that is not a UUID never reaches a Service, a VM or the disk.
func TestInvalidIDsNeverReachTheDisk(t *testing.T) {
	h := newHarness(t, runningVM)
	for _, id := range []string{"../../etc", "..", "/", "a/b", "", "sbx-1"} {
		if err := h.m.Create(CreateInput{ID: id}); !errors.Is(err, runtimeClient.ErrInvalidSandboxID) {
			t.Errorf("Create(%q) = %v, want ErrInvalidSandboxID", id, err)
		}
		if err := h.m.Remove(id); !errors.Is(err, runtimeClient.ErrInvalidSandboxID) {
			t.Errorf("Remove(%q) = %v, want ErrInvalidSandboxID", id, err)
		}
	}
	h.mu.Lock()
	built := len(h.vms)
	h.mu.Unlock()
	if built != 0 || len(h.m.Snapshot()) != 0 || len(h.reapedIDs()) != 0 {
		t.Errorf("refused IDs reached the manager: %d VM(s) built, %d tracked, %v reaped", built, len(h.m.Snapshot()), h.reapedIDs())
	}
}

// The race the ownership rule exists for: a sandbox booting already has its
// directory and volume on disk. The reconciliation must not reap it.
func TestReconciliationSkipsBootingSandbox(t *testing.T) {
	gate := make(chan struct{})
	h := newHarness(t, func(string) *fakeVM {
		return &fakeVM{state: StateRunning, gate: gate, exit: make(chan error, 1)}
	})
	orphan := "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c09"

	created := make(chan error, 1)
	go func() { created <- h.m.Create(CreateInput{ID: sbx}) }()

	// Wait until the Service is blocked inside vm.Create.
	deadline := time.Now().Add(time.Second)
	for h.vm(sbx) == nil {
		if time.Now().After(deadline) {
			t.Fatal("Create never reached the VM")
		}
		time.Sleep(time.Millisecond)
	}

	h.mu.Lock()
	h.disk = []string{sbx, orphan}
	h.mu.Unlock()
	h.m.reconcileDisk()

	if got := h.reapedIDs(); len(got) != 1 || got[0] != orphan {
		t.Fatalf("reaped = %v, want only [%s]", got, orphan)
	}

	close(gate)
	if err := <-created; err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestCreateDuringReapIsBusy(t *testing.T) {
	h := newHarness(t, runningVM)
	gate := make(chan struct{})
	h.mu.Lock()
	h.disk = []string{sbx}
	h.reapGate = gate
	h.mu.Unlock()

	reconciled := make(chan struct{})
	go func() { h.m.reconcileDisk(); close(reconciled) }()

	deadline := time.Now().Add(time.Second)
	for len(h.reapedIDs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("reconciliation never started reaping")
		}
		time.Sleep(time.Millisecond)
	}

	if err := h.m.Create(CreateInput{ID: sbx}); !errors.Is(err, ErrBusy) {
		t.Fatalf("Create during reap = %v, want ErrBusy", err)
	}

	close(gate)
	<-reconciled
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create after reap: %v", err)
	}
}

func TestFullEventBufferDoesNotBlockServices(t *testing.T) {
	h := newHarness(t, runningVM)
	for range cap(h.m.events) {
		h.m.events <- StateChange{}
	}

	done := make(chan error, 1)
	go func() { done <- h.m.Create(CreateInput{ID: sbx}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Create blocked on a full event buffer")
	}
	// The state is still recorded for the heartbeat.
	if st, _ := snapshotState(h.m, sbx); st != StateRunning {
		t.Fatalf("snapshot state = %v, want RUNNING", st)
	}
}

// A restarted worker takes over the VMs whose shim survived, in their current
// state, and reaps whatever it cannot attach to.
func TestRecoverAdoptsLiveShimsAndReapsTheRest(t *testing.T) {
	h := newHarness(t, runningVM)
	live := runningVM(sbx)
	lost := "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c05"
	unreachable := "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c06"
	unknownVM := &fakeVM{stateErr: errors.New("api timeout"), exit: make(chan error, 1)}
	h.mu.Lock()
	h.disk = []string{sbx, lost, unreachable}
	h.alive[sbx] = live
	h.alive[unreachable] = unknownVM
	h.mu.Unlock()

	n, err := h.m.Recover()
	if err != nil || n != 2 {
		t.Fatalf("Recover = %d, %v; want 2 adopted", n, err)
	}
	if got := h.reapedIDs(); len(got) != 1 || got[0] != lost {
		t.Fatalf("reaped = %v, want only [%s]", got, lost)
	}
	if st, ok := snapshotState(h.m, sbx); !ok || st != StateRunning {
		t.Fatalf("adopted sandbox state = %v (tracked=%v), want RUNNING", st, ok)
	}
	if st, _ := snapshotState(h.m, unreachable); st != StateUnknown {
		t.Fatalf("adopted sandbox whose API fails = %v, want UNKNOWN", st)
	}

	// The adopted VM is watched like any other: its exit turns it DEAD.
	live.exit <- errors.New("firecracker exited with code 137")
	for {
		ev := nextEvent(t, h.m)
		if ev.SandboxID == sbx && ev.State == StateDead {
			break
		}
	}

	// And removed like any other.
	if err := h.m.Remove(sbx); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	live.mu.Lock()
	defer live.mu.Unlock()
	if !live.stopped || !live.cleaned {
		t.Fatalf("stopped=%v cleaned=%v, want both", live.stopped, live.cleaned)
	}
}

// An adopted sandbox counts against capacity and makes Create idempotent.
func TestRecoveredSandboxesAreTracked(t *testing.T) {
	h := newHarness(t, runningVM)
	h.mu.Lock()
	h.disk = []string{sbx}
	h.alive[sbx] = runningVM(sbx)
	h.mu.Unlock()
	if _, err := h.m.Recover(); err != nil {
		t.Fatal(err)
	}
	h.m.SetCapacity(1)
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create of an adopted sandbox = %v, want idempotent nil", err)
	}
	if h.vm(sbx) != nil {
		t.Fatal("Create of an adopted sandbox must not build a new VM")
	}
	if err := h.m.Create(CreateInput{ID: "6f1c2a52-58a4-4f4e-9a5f-0d1d2f6b7c07"}); !errors.Is(err, ErrAtCapacity) {
		t.Fatalf("Create = %v, want ErrAtCapacity", err)
	}
}

// runningSandbox creates sbx on a VM that answers Exec with resp and err, and
// waits until the manager has seen it RUNNING: only then does it take commands.
func runningSandbox(t *testing.T, resp ExecResponse, err error) *harness {
	t.Helper()
	h := newHarness(t, func(string) *fakeVM {
		return &fakeVM{state: StateRunning, exit: make(chan error, 1), execResp: resp, execErr: err}
	})
	if err := h.m.Create(CreateInput{ID: sbx}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if ev := nextEvent(t, h.m); ev.State != StateRunning {
		t.Fatalf("event = %+v, want RUNNING", ev)
	}
	return h
}

func TestExecRunsTheCommandInTheVM(t *testing.T) {
	want := ExecResponse{ExitCode: 3, Stdout: []byte("out"), Stderr: []byte("err")}
	h := runningSandbox(t, want, nil)

	cmd := &Command{SandboxID: sbx, Argv: []string{"echo", "hi"}, Env: map[string]string{"A": "b"}, Cwd: "/tmp"}
	got, err := h.m.Exec(context.Background(), cmd)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Exec = %+v, want %+v", got, want)
	}
	calls := h.vm(sbx).execCalls()
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], cmd) {
		t.Errorf("the VM received %+v, want [%+v]", calls, cmd)
	}
}

func TestExecUnknownSandbox(t *testing.T) {
	h := newHarness(t, runningVM)
	_, err := h.m.Exec(context.Background(), &Command{SandboxID: sbx, Argv: []string{"true"}})
	if !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Exec = %v, want ErrSandboxNotFound", err)
	}
}

// A sandbox whose VM is still booting is tracked, but takes no command yet.
// Create is slow here (gate): the manager sees STARTING.
func TestExecRefusesASandboxThatIsStillStarting(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	h := newHarness(t, func(string) *fakeVM {
		return &fakeVM{state: StateRunning, gate: gate, exit: make(chan error, 1)}
	})

	created := make(chan error, 1)
	go func() { created <- h.m.Create(CreateInput{ID: sbx}) }()
	deadline := time.Now().Add(time.Second)
	for h.vm(sbx) == nil {
		if time.Now().After(deadline) {
			t.Fatal("Create never reached the VM")
		}
		time.Sleep(time.Millisecond)
	}

	_, err := h.m.Exec(context.Background(), &Command{SandboxID: sbx, Argv: []string{"true"}})
	if !errors.Is(err, ErrSandboxNotRunning) {
		t.Fatalf("Exec = %v, want ErrSandboxNotRunning", err)
	}
	if calls := h.vm(sbx).execCalls(); len(calls) != 0 {
		t.Errorf("the VM received %d command(s) while starting", len(calls))
	}

	release()
	if err := <-created; err != nil {
		t.Fatalf("Create: %v", err)
	}
}

// DEAD is final and the sandbox stays tracked: it must answer "not running",
// not "not found", and never reach the VM.
func TestExecRefusesADeadSandbox(t *testing.T) {
	h := runningSandbox(t, ExecResponse{}, nil)
	h.vm(sbx).exit <- errors.New("signal: killed")
	if ev := nextEvent(t, h.m); ev.State != StateDead {
		t.Fatalf("event = %+v, want DEAD", ev)
	}

	_, err := h.m.Exec(context.Background(), &Command{SandboxID: sbx, Argv: []string{"true"}})
	if !errors.Is(err, ErrSandboxNotRunning) {
		t.Fatalf("Exec = %v, want ErrSandboxNotRunning", err)
	}
	if calls := h.vm(sbx).execCalls(); len(calls) != 0 {
		t.Errorf("the VM received %d command(s) once dead", len(calls))
	}
}

// What the VM fails with reaches the caller, with the sandbox it happened to.
func TestExecReturnsTheVMsErrorWithTheSandboxID(t *testing.T) {
	boom := errors.New("agent unreachable")
	h := runningSandbox(t, ExecResponse{ExitCode: 7, Stdout: []byte("partial")}, boom)

	got, err := h.m.Exec(context.Background(), &Command{SandboxID: sbx, Argv: []string{"true"}})
	if !errors.Is(err, boom) {
		t.Fatalf("Exec = %v, want it to wrap %v", err, boom)
	}
	if !strings.Contains(err.Error(), sbx) {
		t.Errorf("error %q does not name the sandbox", err)
	}
	if !reflect.DeepEqual(got, ExecResponse{}) {
		t.Errorf("response = %+v on error, want the zero value", got)
	}
}

// A command can run for minutes: while it does, the manager must keep serving
// everything else, so Exec must not hold the manager's lock around it.
func TestExecDoesNotHoldTheManagerLockWhileTheCommandRuns(t *testing.T) {
	h := runningSandbox(t, ExecResponse{}, nil)
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	entered := make(chan struct{}, 1)
	h.vm(sbx).set(func(f *fakeVM) { f.execGate, f.execEntered = release, entered })

	done := make(chan error, 1)
	go func() {
		_, err := h.m.Exec(context.Background(), &Command{SandboxID: sbx, Argv: []string{"sleep", "60"}})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("Exec never reached the VM")
	}

	served := make(chan struct{})
	go func() {
		h.m.Snapshot()
		close(served)
	}()
	select {
	case <-served:
	case <-time.After(time.Second):
		t.Fatal("Snapshot blocked while a command runs: Exec holds the manager's lock")
	}

	once.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatalf("Exec: %v", err)
	}
}

// The caller's context reaches the VM, so that a caller who leaves can stop the
// command.
func TestExecPassesTheCallersContextToTheVM(t *testing.T) {
	h := runningSandbox(t, ExecResponse{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := h.m.Exec(ctx, &Command{SandboxID: sbx, Argv: []string{"true"}}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	v := h.vm(sbx)
	v.mu.Lock()
	got := v.execCtx
	v.mu.Unlock()
	if got != ctx {
		t.Fatalf("the VM got context %v, want the caller's %v", got, ctx)
	}
}
