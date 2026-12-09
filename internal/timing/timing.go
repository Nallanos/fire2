// Package timing records how long the steps of one request take, for the
// Server-Timing response header and for structured logs.
//
// It depends on the standard library only, so any package of the request path
// (HTTP handler, River job, worker, runtime) can record into the Recorder its
// caller put in the context, without importing the layers above it. A nil
// *Recorder is valid and records nothing: code on the path calls it without
// checking whether anyone listens.
package timing

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Step is one named duration.
type Step struct {
	Name string
	Dur  time.Duration
}

// Recorder collects steps. It is safe for concurrent use.
type Recorder struct {
	mu    sync.Mutex
	start time.Time
	last  time.Time
	steps []Step
}

// New starts a Recorder: the first Mark measures from now.
func New() *Recorder {
	now := time.Now()
	return &Recorder{start: now, last: now}
}

// Mark records the time since the previous Mark (or New) under name.
func (r *Recorder) Mark(name string) {
	if r == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	r.steps = append(r.steps, Step{name, now.Sub(r.last)})
	r.last = now
	r.mu.Unlock()
}

// Add records a duration measured elsewhere. It does not move the Mark clock.
func (r *Recorder) Add(name string, d time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.steps = append(r.steps, Step{name, d})
	r.mu.Unlock()
}

// Skip moves the Mark clock to now without recording: what happened since the
// last Mark is accounted for by Add calls.
func (r *Recorder) Skip() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.last = time.Now()
	r.mu.Unlock()
}

// Total is the time since New.
func (r *Recorder) Total() time.Duration {
	if r == nil {
		return 0
	}
	return time.Since(r.start)
}

// Steps returns a copy of the recorded steps.
func (r *Recorder) Steps() []Step {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Step(nil), r.steps...)
}

// Merge adds the steps of a Server-Timing value (as Header writes it), each
// name prefixed with prefix. Entries it cannot read are ignored.
func (r *Recorder) Merge(prefix, header string) {
	if r == nil {
		return
	}
	for _, s := range Parse(header) {
		r.Add(prefix+s.Name, s.Dur)
	}
}

// Header formats the steps as a Server-Timing value ("a;dur=1.5, b;dur=20.1"),
// with a final "total" entry. Names are limited to token characters.
func (r *Recorder) Header() string {
	if r == nil {
		return ""
	}
	steps := r.Steps()
	var b strings.Builder
	for _, s := range steps {
		fmt.Fprintf(&b, "%s;dur=%.2f, ", token(s.Name), ms(s.Dur))
	}
	fmt.Fprintf(&b, "total;dur=%.2f", ms(r.Total()))
	return b.String()
}

// LogAttrs returns the steps and the total as slog attributes in milliseconds,
// one attribute per step named "<name>_ms".
func (r *Recorder) LogAttrs() []any {
	if r == nil {
		return nil
	}
	steps := r.Steps()
	attrs := make([]any, 0, 2*len(steps)+2)
	for _, s := range steps {
		attrs = append(attrs, slog.Float64(token(s.Name)+"_ms", round(ms(s.Dur))))
	}
	return append(attrs, slog.Float64("total_ms", round(ms(r.Total()))))
}

// Parse reads a Server-Timing value into steps. Entries without a duration are
// skipped.
func Parse(header string) []Step {
	var out []Step
	for _, entry := range strings.Split(header, ",") {
		parts := strings.Split(strings.TrimSpace(entry), ";")
		name := strings.TrimSpace(parts[0])
		if name == "" {
			continue
		}
		for _, p := range parts[1:] {
			p = strings.TrimSpace(p)
			if v, ok := strings.CutPrefix(p, "dur="); ok {
				var f float64
				if _, err := fmt.Sscanf(v, "%g", &f); err == nil {
					out = append(out, Step{name, time.Duration(f * float64(time.Millisecond))})
				}
			}
		}
	}
	return out
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func round(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }

// token keeps the characters a Server-Timing metric name allows.
func token(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			return r
		}
		return '_'
	}, s)
}

type ctxKey struct{}

// NewContext returns ctx carrying r.
func NewContext(ctx context.Context, r *Recorder) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

// FromContext returns the Recorder in ctx, or nil (which records nothing).
func FromContext(ctx context.Context) *Recorder {
	r, _ := ctx.Value(ctxKey{}).(*Recorder)
	return r
}
