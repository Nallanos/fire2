// Command mcp is an MCP server (stdio) for fire2: it lets an MCP client such
// as Claude Code create, list, inspect and delete sandboxes and run commands
// in them, through the orchestrator's HTTP API. It is a client of that API
// like the web app, never of the database.
//
// Environment:
//
//	FIRE2_API_URL   orchestrator URL (default https://fire-orchestrator.duckdns.org)
//	FIRE2_TOKEN     bearer token, e.g. from cmd/devtoken
//	FIRE2_EMAIL     \ or an account to log in with; the server logs in again
//	FIRE2_PASSWORD  / by itself when the session expires
//
// Logs go to stderr: stdout carries the MCP protocol.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultAPIURL = "https://fire-orchestrator.duckdns.org"

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log.SetOutput(os.Stderr)
	log.SetPrefix("fire2-mcp: ")

	apiURL := os.Getenv("FIRE2_API_URL")
	if apiURL == "" {
		apiURL = defaultAPIURL
	}
	client := newAPIClient(apiURL, os.Getenv("FIRE2_TOKEN"), os.Getenv("FIRE2_EMAIL"), os.Getenv("FIRE2_PASSWORD"))
	if client.currentToken() == "" && !client.canLogin() {
		log.Fatal("set FIRE2_TOKEN, or FIRE2_EMAIL and FIRE2_PASSWORD")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newServer(client).Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
