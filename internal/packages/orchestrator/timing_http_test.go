package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github/nallanos/fire2/internal/timing"
)

func TestServerTimingHeaderCarriesTheHandlersSteps(t *testing.T) {
	h := ServerTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timing.FromContext(r.Context()).Mark("db_sandbox")
		_, _ = w.Write([]byte("ok")) // implicit 200: the header must still go out
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/x", nil))

	got := rr.Header().Get("Server-Timing")
	if !strings.HasPrefix(got, "db_sandbox;dur=") || !strings.Contains(got, "total;dur=") {
		t.Fatalf("Server-Timing = %q", got)
	}
	if rr.Body.String() != "ok" {
		t.Fatalf("body = %q", rr.Body.String())
	}
}
