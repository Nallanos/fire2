//go:build integration

package divergence

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"testing"
	"time"

	"github/nallanos/fire2/internal/timing"
)

// TestBenchLatency measures, over loopback and with instant fake VMs, what the
// orchestrator itself adds to create, exec, get and list: River, SQL, auth,
// the dial of the worker. Run on demand:
//
//	FIRE2_BENCH=1 go test -tags integration ./test/divergence -run TestBenchLatency -v -count=1
func TestBenchLatency(t *testing.T) {
	if os.Getenv("FIRE2_BENCH") == "" {
		t.Skip("set FIRE2_BENCH=1 to run the latency benchmark")
	}
	if os.Getenv("FIRE2_BENCH_LOGS") != "" {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
	}
	c := newCluster(t)
	c.AddWorker("w1", WithCapacity(200))

	const n = 40
	var creates, execs, gets, lists []time.Duration
	var ids []string
	steps := map[string]map[string][]time.Duration{} // endpoint -> step -> samples
	note := func(endpoint string, resp *http.Response) {
		if steps[endpoint] == nil {
			steps[endpoint] = map[string][]time.Duration{}
		}
		for _, s := range timing.Parse(resp.Header.Get("Server-Timing")) {
			steps[endpoint][s.Name] = append(steps[endpoint][s.Name], s.Dur)
		}
	}
	createBody, _ := json.Marshal(map[string]any{"runtime": "node", "ttl": 3600})
	for i := 0; i < n; i++ {
		t0 := time.Now()
		resp := c.do(http.MethodPost, "/api/sandboxes", createBody)
		var sbx struct{ ID string }
		_ = json.NewDecoder(resp.Body).Decode(&sbx)
		resp.Body.Close()
		creates = append(creates, time.Since(t0))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create: HTTP %d", resp.StatusCode)
		}
		note("create", resp)
		ids = append(ids, sbx.ID)
		time.Sleep(30 * time.Millisecond) // do not align with River's own cadence
	}
	id := ids[0]
	body, _ := json.Marshal(map[string]any{"command": []string{"true"}})
	for i := 0; i < 100; i++ {
		t0 := time.Now()
		resp := c.do(http.MethodPost, "/api/sandboxes/"+id+"/exec", body)
		resp.Body.Close()
		note("exec", resp)
		execs = append(execs, time.Since(t0))
		t0 = time.Now()
		resp = c.do(http.MethodGet, "/api/sandboxes/"+id, nil)
		resp.Body.Close()
		note("get", resp)
		gets = append(gets, time.Since(t0))
		t0 = time.Now()
		resp = c.do(http.MethodGet, "/api/sandboxes", nil)
		resp.Body.Close()
		note("list", resp)
		lists = append(lists, time.Since(t0))
	}
	report := func(name string, d []time.Duration) {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		var sum time.Duration
		for _, x := range d {
			sum += x
		}
		t.Logf("BENCH %-7s n=%-3d min=%-9s p50=%-9s p95=%-9s max=%-9s mean=%s", name, len(d),
			d[0].Round(10*time.Microsecond), d[len(d)/2].Round(10*time.Microsecond),
			d[len(d)*95/100].Round(10*time.Microsecond), d[len(d)-1].Round(10*time.Microsecond),
			(sum / time.Duration(len(d))).Round(10*time.Microsecond))
	}
	report("create", creates)
	report("exec", execs)
	report("get", gets)
	report("list", lists)

	for _, endpoint := range []string{"create", "exec", "get", "list"} {
		var names []string
		for name := range steps[endpoint] {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			d := steps[endpoint][name]
			sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
			t.Logf("STEP %-7s %-22s p50=%s", endpoint, name, d[len(d)/2].Round(10*time.Microsecond))
		}
	}
}
