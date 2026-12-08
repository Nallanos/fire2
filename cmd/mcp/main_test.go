package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeAPI mimics the orchestrator routes the MCP server calls. validToken is
// the only token it accepts; login hands it out.
func fakeAPI(t *testing.T, validToken string, logins *atomic.Int32) *httptest.Server {
	t.Helper()
	running := sandbox{ID: "sb-1", Runtime: "node", Status: "running", TTL: 3600, VcpuCount: 1, MemSizeMib: 256}
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+validToken {
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		logins.Add(1)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["email"] != "me@x.io" || body["password"] != "secret123" {
			http.Error(w, "invalid email or password", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": validToken, "user": map[string]string{"id": "u1"}})
	})
	mux.HandleFunc("GET /api/sandboxes", auth(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]sandbox{running})
	}))
	mux.HandleFunc("GET /api/sandboxes/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != running.ID {
			http.Error(w, "sandbox not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(running)
	}))
	mux.HandleFunc("POST /api/sandboxes", auth(func(w http.ResponseWriter, r *http.Request) {
		var body createRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Runtime == "" {
			http.Error(w, "runtime is required", http.StatusBadRequest)
			return
		}
		sb := running
		sb.ID, sb.Runtime = "sb-2", body.Runtime
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(sb)
	}))
	mux.HandleFunc("DELETE /api/sandboxes/{id}", auth(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	mux.HandleFunc("POST /api/sandboxes/{id}/exec", auth(func(w http.ResponseWriter, r *http.Request) {
		var body execRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.PathValue("id") == "booting" {
			http.Error(w, "sandbox unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(execResult{ExitCode: 3, Stdout: strings.Join(body.Command, " ") + "\n"})
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func connect(t *testing.T, c *apiClient) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := newServer(c).Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) (map[string]any, *mcp.CallToolResult) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	out, _ := res.StructuredContent.(map[string]any)
	return out, res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestTools(t *testing.T) {
	var logins atomic.Int32
	srv := fakeAPI(t, "tok", &logins)
	cs := connect(t, newAPIClient(srv.URL, "tok", "", ""))

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 5 {
		t.Fatalf("got %d tools, want 5", len(tools.Tools))
	}

	out, res := call(t, cs, "list_sandboxes", map[string]any{})
	if res.IsError || len(out["sandboxes"].([]any)) != 1 {
		t.Fatalf("list: %v %s", out, text(res))
	}

	out, res = call(t, cs, "get_sandbox", map[string]any{"id": "sb-1"})
	if res.IsError || out["status"] != "running" {
		t.Fatalf("get: %v %s", out, text(res))
	}

	_, res = call(t, cs, "get_sandbox", map[string]any{"id": "nope"})
	if !res.IsError || !strings.Contains(text(res), "404") {
		t.Fatalf("get unknown: want a 404 tool error, got %s", text(res))
	}

	out, res = call(t, cs, "create_sandbox", map[string]any{"runtime": "python"})
	if res.IsError || out["id"] != "sb-2" || out["runtime"] != "python" {
		t.Fatalf("create: %v %s", out, text(res))
	}

	out, res = call(t, cs, "exec_command", map[string]any{"id": "sb-1", "command": []string{"echo", "hi"}})
	if res.IsError || fmt.Sprint(out["exit_code"]) != "3" || out["stdout"] != "echo hi\n" {
		t.Fatalf("exec: %v %s", out, text(res))
	}

	_, res = call(t, cs, "exec_command", map[string]any{"id": "booting", "command": []string{"true"}})
	if !res.IsError || !strings.Contains(text(res), "retry") {
		t.Fatalf("exec 503: want a retry hint, got %s", text(res))
	}

	out, res = call(t, cs, "delete_sandbox", map[string]any{"id": "sb-1"})
	if res.IsError || out["result"] != "cleanup requested" {
		t.Fatalf("delete: %v %s", out, text(res))
	}
	if logins.Load() != 0 {
		t.Fatalf("logged in %d times with a fixed token", logins.Load())
	}
}

func TestLoginAndRelogin(t *testing.T) {
	var logins atomic.Int32
	srv := fakeAPI(t, "fresh", &logins)
	// Starts with an expired token: the first call gets a 401, logs in, retries.
	c := newAPIClient(srv.URL, "expired", "me@x.io", "secret123")
	cs := connect(t, c)

	_, res := call(t, cs, "list_sandboxes", map[string]any{})
	if res.IsError {
		t.Fatalf("list after relogin: %s", text(res))
	}
	_, res = call(t, cs, "get_sandbox", map[string]any{"id": "sb-1"})
	if res.IsError {
		t.Fatalf("get: %s", text(res))
	}
	if n := logins.Load(); n != 1 {
		t.Fatalf("logged in %d times, want 1", n)
	}

	bad := connect(t, newAPIClient(srv.URL, "", "me@x.io", "wrong"))
	_, res = call(t, bad, "list_sandboxes", map[string]any{})
	if !res.IsError || !strings.Contains(text(res), "login") {
		t.Fatalf("bad creds: want a login error, got %s", text(res))
	}
}
