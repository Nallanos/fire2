package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type idInput struct {
	ID string `json:"id" jsonschema:"sandbox id (UUID)"`
}

type createInput struct {
	Runtime    string `json:"runtime" jsonschema:"runtime of the sandbox, e.g. node, python or go (not yet mapped to distinct images: every sandbox boots the same root filesystem)"`
	TTL        int64  `json:"ttl,omitempty" jsonschema:"lifetime in seconds (default 3600)"`
	VcpuCount  int32  `json:"vcpu_count,omitempty" jsonschema:"vCPUs (default and maximum 1)"`
	MemSizeMib int32  `json:"mem_size_mib,omitempty" jsonschema:"memory in MiB (default and maximum 256)"`
	Image      string `json:"image,omitempty" jsonschema:"image override (rarely needed)"`
	Port       int32  `json:"port,omitempty" jsonschema:"port the sandbox exposes (rarely needed)"`
}

type execInput struct {
	ID      string            `json:"id" jsonschema:"sandbox id (UUID), the sandbox must be running"`
	Command []string          `json:"command" jsonschema:"argv: the program then its arguments, no shell. For pipes, redirections or several commands use [\"sh\", \"-c\", \"...\"]"`
	Env     map[string]string `json:"env,omitempty" jsonschema:"extra environment variables"`
	Cwd     string            `json:"cwd,omitempty" jsonschema:"working directory (default /home/user)"`
}

type listOutput struct {
	Sandboxes []sandbox `json:"sandboxes"`
}

type deleteOutput struct {
	ID     string `json:"id"`
	Result string `json:"result"`
}

func ptr[T any](v T) *T { return &v }

// toolError turns an API error into a message the model can act on. The SDK
// returns it as a tool result with isError set, not as a protocol error.
func toolError(op string, err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.Status {
		case http.StatusServiceUnavailable:
			return fmt.Errorf("%s: %w (the cluster is full or the sandbox agent is not up yet: retry in a few seconds)", op, err)
		case http.StatusNotFound:
			return fmt.Errorf("%s: %w (no such sandbox for this account)", op, err)
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}

func newServer(c *apiClient) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "fire2", Title: "fire2 sandboxes", Version: version}, &mcp.ServerOptions{
		Instructions: "fire2 runs sandboxes as Firecracker microVMs on a fleet of workers. " +
			"Create a sandbox, run commands in it with exec_command, and delete it when done: " +
			"each one holds a worker slot until its TTL ends. A sandbox is reported running a few " +
			"seconds before its agent answers, so a first exec_command may fail with 503: retry it.",
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_sandboxes",
		Description: "List this account's sandboxes that are running on a worker, newest first.",
		Annotations: &mcp.ToolAnnotations{Title: "List sandboxes", ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listOutput, error) {
		list, err := c.List(ctx)
		if err != nil {
			return nil, listOutput{}, toolError("list sandboxes", err)
		}
		if list == nil {
			list = []sandbox{}
		}
		return nil, listOutput{Sandboxes: list}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "get_sandbox",
		Description: "Get one sandbox by id, whatever its status: pending, scheduling, assigned, starting, " +
			"running, cleanup_pending, failed or stopped.",
		Annotations: &mcp.ToolAnnotations{Title: "Get a sandbox", ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, sandbox, error) {
		sb, err := c.Get(ctx, in.ID)
		if err != nil {
			return nil, sandbox{}, toolError("get sandbox", err)
		}
		return nil, sb, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "create_sandbox",
		Description: "Create a sandbox (a Firecracker microVM) and wait until it is running, up to about 45 s. " +
			"Returns the sandbox with its id.",
		Annotations: &mcp.ToolAnnotations{Title: "Create a sandbox", DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createInput) (*mcp.CallToolResult, sandbox, error) {
		sb, err := c.Create(ctx, createRequest{
			Runtime: in.Runtime, Image: in.Image, Port: in.Port, TTL: in.TTL,
			VcpuCount: in.VcpuCount, MemSizeMib: in.MemSizeMib,
		})
		if err != nil {
			return nil, sandbox{}, toolError("create sandbox", err)
		}
		return nil, sb, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "delete_sandbox",
		Description: "Stop a sandbox and tear its microVM down. Asynchronous: the sandbox goes to cleanup_pending, " +
			"then stopped. Deleting a sandbox that is already stopped or failed is a no-op.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete a sandbox", DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, deleteOutput, error) {
		if err := c.Delete(ctx, in.ID); err != nil {
			return nil, deleteOutput{}, toolError("delete sandbox", err)
		}
		return nil, deleteOutput{ID: in.ID, Result: "cleanup requested"}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "exec_command",
		Description: "Run a command in a running sandbox and return its exit code, stdout and stderr. " +
			"A non-zero exit code is a normal result, not an error. Times out after 4 minutes.",
		Annotations: &mcp.ToolAnnotations{Title: "Run a command in a sandbox", DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in execInput) (*mcp.CallToolResult, execResult, error) {
		if len(in.Command) == 0 {
			return nil, execResult{}, errors.New("command is required")
		}
		res, err := c.Exec(ctx, in.ID, execRequest{Command: in.Command, Env: in.Env, Cwd: in.Cwd})
		if err != nil {
			return nil, execResult{}, toolError("exec", err)
		}
		return nil, res, nil
	})

	return s
}
