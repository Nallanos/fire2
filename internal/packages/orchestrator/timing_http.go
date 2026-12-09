package orchestrator

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github/nallanos/fire2/internal/timing"
)

// slowLogThreshold is when a request's timing is logged at info level instead
// of debug.
const slowLogThreshold = 250 * time.Millisecond

// ServerTiming is chi middleware that puts a timing.Recorder in the request
// context and answers with its steps in a Server-Timing header, the standard
// way for a client (curl -i, browser devtools) to see where a request spent its
// time. Handlers and what they call record into timing.FromContext. The same
// steps go to the log: at debug level, and at info level for a request slower
// than slowLogThreshold.
//
// The header is written with the status line, so a step recorded after the
// handler wrote its response is only in the log.
func ServerTiming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := timing.New()
		tw := &timingWriter{ResponseWriter: w, rec: rec}
		next.ServeHTTP(tw, r.WithContext(timing.NewContext(r.Context(), rec)))
		level := slog.LevelDebug
		if rec.Total() > slowLogThreshold {
			level = slog.LevelInfo
		}
		route := r.URL.Path
		if rc := chi.RouteContext(r.Context()); rc != nil && rc.RoutePattern() != "" {
			route = rc.RoutePattern()
		}
		attrs := append([]any{"method", r.Method, "route", route, "status", tw.status}, rec.LogAttrs()...)
		slog.Log(r.Context(), level, "request timing", attrs...)
	})
}

type timingWriter struct {
	http.ResponseWriter
	rec    *timing.Recorder
	status int
}

func (w *timingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
		w.Header().Set("Server-Timing", w.rec.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *timingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *timingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
