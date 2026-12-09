package timing

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHeaderAndParseRoundTrip(t *testing.T) {
	r := New()
	r.Add("db sandbox", 1500*time.Microsecond)
	r.Add("rpc", 20*time.Millisecond)
	h := r.Header()
	if !strings.HasPrefix(h, "db_sandbox;dur=1.50, rpc;dur=20.00, total;dur=") {
		t.Fatalf("header = %q", h)
	}
	got := Parse(h)
	if len(got) != 3 || got[0].Name != "db_sandbox" || got[0].Dur != 1500*time.Microsecond {
		t.Fatalf("parse = %+v", got)
	}
}

func TestMarkMeasuresFromPreviousMark(t *testing.T) {
	r := New()
	time.Sleep(20 * time.Millisecond)
	r.Mark("a")
	r.Mark("b")
	s := r.Steps()
	if s[0].Dur < 15*time.Millisecond || s[1].Dur > 10*time.Millisecond {
		t.Fatalf("steps = %+v", s)
	}
}

func TestMergePrefixes(t *testing.T) {
	r := New()
	r.Merge("worker.", "agent;dur=3.5, junk, x;desc=y")
	s := r.Steps()
	if len(s) != 1 || s[0].Name != "worker.agent" || s[0].Dur != 3500*time.Microsecond {
		t.Fatalf("steps = %+v", s)
	}
}

func TestNilRecorderIsInert(t *testing.T) {
	var r *Recorder
	r.Mark("a")
	r.Add("b", time.Second)
	r.Skip()
	r.Merge("p", "a;dur=1")
	if r.Header() != "" || r.Steps() != nil || r.LogAttrs() != nil || r.Total() != 0 {
		t.Fatal("nil recorder must record nothing")
	}
	if FromContext(context.Background()) != nil {
		t.Fatal("no recorder in a bare context")
	}
}

func TestContextCarriesRecorder(t *testing.T) {
	r := New()
	if FromContext(NewContext(context.Background(), r)) != r {
		t.Fatal("recorder lost")
	}
}
