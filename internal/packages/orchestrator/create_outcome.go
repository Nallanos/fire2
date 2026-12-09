package orchestrator

import (
	"errors"
	"strings"
	"sync"

	"github.com/riverqueue/river/rivertype"
)

// createOutcome is how a create job ended, as the HTTP handler waiting for it
// needs to know.
type createOutcome int

const (
	// createRunning: the job returned nil, the sandbox is running.
	createRunning createOutcome = iota + 1
	// createClusterFull: the job was cancelled because no worker had room.
	createClusterFull
	// createFailed: the job was cancelled for another reason.
	createFailed
)

// createWaiters lets the create job tell the HTTP request waiting for it that it
// is done, without waiting for River to say so.
//
// River reports a finished job through its client's subscription, but only once
// its completer wrote the job as completed, and the completer writes in batches:
// every 250 ms (see river's BatchCompleter) when few jobs finish. A create that
// is done in ~20 ms of work answered 0 to 250 ms late, 125 ms on average. The
// River event stays: it covers the endings this signal does not (a job that
// retries out of its attempts, one cancelled by River, a restart of the job
// before the signal), and the HTTP handler takes whichever comes first.
//
// The signal is local to the process, like River's subscription: the process
// that serves the request is the one that works the job, so one process is what
// the handler already needed.
//
// Keyed by sandbox ID, which the handler knows before the job exists, so the
// handler registers before inserting the job and cannot miss the signal.
type createWaiters struct {
	mu sync.Mutex
	ch map[string]chan createOutcome
}

var createDone = &createWaiters{ch: make(map[string]chan createOutcome)}

// wait registers the caller for sandboxID's outcome. cancel unregisters; call
// it when done waiting.
func (w *createWaiters) wait(sandboxID string) (<-chan createOutcome, func()) {
	ch := make(chan createOutcome, 1)
	w.mu.Lock()
	w.ch[sandboxID] = ch
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		if w.ch[sandboxID] == ch {
			delete(w.ch, sandboxID)
		}
		w.mu.Unlock()
	}
}

// done tells the waiter of sandboxID, if there is one, how its job ended.
func (w *createWaiters) done(sandboxID string, out createOutcome) {
	w.mu.Lock()
	ch := w.ch[sandboxID]
	w.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- out:
	default: // already told
	}
}

// outcomeOf maps what an attempt of the create job returned onto what to tell
// the waiter. ok is false when the attempt does not end the job: it failed and
// River will retry it.
func outcomeOf(err error) (out createOutcome, ok bool) {
	if err == nil {
		return createRunning, true
	}
	if !isJobCancel(err) {
		return 0, false
	}
	if strings.Contains(err.Error(), ErrClusterFull.Error()) {
		return createClusterFull, true
	}
	return createFailed, true
}

func isJobCancel(err error) bool {
	return errors.Is(err, &rivertype.JobCancelError{})
}
