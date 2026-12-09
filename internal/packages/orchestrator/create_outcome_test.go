package orchestrator

import (
	"errors"
	"fmt"
	"testing"

	"github.com/riverqueue/river"
)

func TestOutcomeOf(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want createOutcome
		ok   bool
	}{
		{"nil: running", nil, createRunning, true},
		{"plain error: River retries", errors.New("boom"), 0, false},
		{"cancelled", river.JobCancel(errors.New("ended")), createFailed, true},
		{"cancelled, cluster full", river.JobCancel(fmt.Errorf("max attempts exhausted: %w", fmt.Errorf("choose worker: %w", ErrClusterFull))), createClusterFull, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := outcomeOf(tc.err)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("outcomeOf = (%v, %v), want (%v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCreateWaitersDeliverOnceAndForgetOnCancel(t *testing.T) {
	w := &createWaiters{ch: make(map[string]chan createOutcome)}

	w.done("nobody", createRunning) // no waiter: must not block or panic

	ch, cancel := w.wait("a")
	w.done("a", createRunning)
	w.done("a", createFailed) // already told: dropped, not blocking
	if got := <-ch; got != createRunning {
		t.Fatalf("got %v, want the first outcome", got)
	}

	cancel()
	w.done("a", createFailed)
	select {
	case got := <-ch:
		t.Fatalf("outcome %v delivered after cancel", got)
	default:
	}
	if len(w.ch) != 0 {
		t.Fatalf("waiter leaked: %v", w.ch)
	}
}
