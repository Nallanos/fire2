package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// apiClient is a thin client of the orchestrator's HTTP API
// (internal/packages/orchestrator/http.go and auth_http.go). It holds either a
// fixed token (FIRE2_TOKEN, such as one from cmd/devtoken) or credentials it
// logs in with, and logs in again once when a session expires.
type apiClient struct {
	baseURL  string
	http     *http.Client
	email    string
	password string

	mu    sync.Mutex
	token string
}

// apiError is a non-2xx answer. The API answers errors in plain text.
type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("fire2 API: %d %s", e.Status, msg)
}

type sandbox struct {
	ID         string    `json:"id"`
	Runtime    string    `json:"runtime"`
	Status     string    `json:"status"`
	TTL        int64     `json:"ttl"`
	CreatedAt  time.Time `json:"created_at"`
	Port       int32     `json:"port"`
	PreviewURL string    `json:"preview_url"`
	Image      string    `json:"image"`
	WorkerID   *string   `json:"worker_id"`
	VcpuCount  int32     `json:"vcpu_count"`
	MemSizeMib int32     `json:"mem_size_mib"`
}

type createRequest struct {
	Runtime    string `json:"runtime"`
	Image      string `json:"image,omitempty"`
	Port       int32  `json:"port,omitempty"`
	TTL        int64  `json:"ttl,omitempty"`
	VcpuCount  int32  `json:"vcpu_count,omitempty"`
	MemSizeMib int32  `json:"mem_size_mib,omitempty"`
}

type execRequest struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
}

type execResult struct {
	ExitCode int32  `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func newAPIClient(baseURL, token, email, password string) *apiClient {
	return &apiClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		// Above the API's own limits: create blocks up to ~45 s, exec up to 4 min.
		http:     &http.Client{Timeout: 5 * time.Minute},
		token:    token,
		email:    email,
		password: password,
	}
}

func (c *apiClient) canLogin() bool { return c.email != "" && c.password != "" }

func (c *apiClient) currentToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

func (c *apiClient) login(ctx context.Context) error {
	var out struct {
		Token string `json:"token"`
	}
	body := map[string]string{"email": c.email, "password": c.password}
	if err := c.send(ctx, http.MethodPost, "/api/auth/login", "", body, &out); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	if out.Token == "" {
		return errors.New("login: empty token in response")
	}
	c.mu.Lock()
	c.token = out.Token
	c.mu.Unlock()
	return nil
}

// do calls an authenticated route. Without a token yet, or on a 401 with
// credentials at hand, it logs in and tries once more.
func (c *apiClient) do(ctx context.Context, method, path string, in, out any) error {
	if c.currentToken() == "" {
		if !c.canLogin() {
			return errors.New("no credentials: set FIRE2_TOKEN, or FIRE2_EMAIL and FIRE2_PASSWORD")
		}
		if err := c.login(ctx); err != nil {
			return err
		}
	}
	err := c.send(ctx, method, path, c.currentToken(), in, out)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized && c.canLogin() {
		if lerr := c.login(ctx); lerr != nil {
			return lerr
		}
		err = c.send(ctx, method, path, c.currentToken(), in, out)
	}
	return err
}

func (c *apiClient) send(ctx context.Context, method, path, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &apiError{Status: resp.StatusCode, Body: string(data)}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode response of %s %s: %w", method, path, err)
		}
	}
	return nil
}

func sandboxPath(id string) string { return "/api/sandboxes/" + url.PathEscape(id) }

func (c *apiClient) List(ctx context.Context) ([]sandbox, error) {
	var out []sandbox
	err := c.do(ctx, http.MethodGet, "/api/sandboxes", nil, &out)
	return out, err
}

func (c *apiClient) Get(ctx context.Context, id string) (sandbox, error) {
	var out sandbox
	err := c.do(ctx, http.MethodGet, sandboxPath(id), nil, &out)
	return out, err
}

func (c *apiClient) Create(ctx context.Context, req createRequest) (sandbox, error) {
	var out sandbox
	err := c.do(ctx, http.MethodPost, "/api/sandboxes", req, &out)
	return out, err
}

func (c *apiClient) Delete(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, sandboxPath(id), nil, nil)
}

func (c *apiClient) Exec(ctx context.Context, id string, req execRequest) (execResult, error) {
	var out execResult
	err := c.do(ctx, http.MethodPost, sandboxPath(id)+"/exec", req, &out)
	return out, err
}
