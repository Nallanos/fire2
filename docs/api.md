# API reference

Fire has two interfaces with the same features: an HTTP API, and an MCP server that calls it.

- [Authentication](#authentication)
- [Sandboxes](#sandboxes)
- [Running a command](#running-a-command)
- [Sandbox status](#sandbox-status)
- [MCP server](#mcp-server)

## Routes

| Method | Route | What it does |
|---|---|---|
| `GET` | `/health` | Answers `ok` |
| `POST` | `/api/auth/signup` | Creates an account and returns a token |
| `POST` | `/api/auth/login` | Returns a token |
| `POST` | `/api/auth/logout` | Ends the session |
| `POST` | `/api/sandboxes` | Creates a sandbox, answers once it is running |
| `GET` | `/api/sandboxes` | Lists your running sandboxes |
| `GET` | `/api/sandboxes/{id}` | Returns one sandbox |
| `DELETE` | `/api/sandboxes/{id}` | Stops a sandbox and cleans up |
| `POST` | `/api/sandboxes/{id}/exec` | Runs a command in a running sandbox |

Bodies are JSON. Errors are plain text with an HTTP status.

## Authentication

Sign up, or log in, with an email and a password of at least 8 characters:

```bash
curl -s "$FIRE/api/auth/login" \
  -d '{"email": "you@example.com", "password": "change-me-please"}'
```

```json
{ "token": "...", "user": { "id": "...", "email": "you@example.com" } }
```

Send the token with every `/api/sandboxes` call: `Authorization: Bearer <token>`.

You only ever see your own sandboxes. Someone else's answers `404`, as if it did not exist.

## Sandboxes

### Create

```http
POST /api/sandboxes

{ "runtime": "python", "ttl": 3600, "vcpu_count": 1, "mem_size_mib": 256 }
```

| Field | Default | Notes |
|---|---|---|
| `runtime` | required | A label such as `node`, `python` or `go`. All of them boot the same image today |
| `ttl` | `3600` | Lifetime in seconds. An expired sandbox is removed at the next check, which runs every minute |
| `vcpu_count` | `1` | `1` is also the maximum |
| `mem_size_mib` | `256` | `256` is also the maximum |

The call answers `201` with the sandbox once it is running. When Fire has to retry, the call can take a minute or more, so use a generous client timeout.

| Status | Meaning |
|---|---|
| `400` | Missing `runtime`, invalid JSON, or a size above the maximum |
| `502` | The sandbox could not be created |
| `503` | No worker is registered, or all of them are full. When they are full, a `Retry-After` header says when to try again |

### List and get

`GET /api/sandboxes` asks the active workers what they are running, so it only shows running sandboxes. `GET /api/sandboxes/{id}` returns one of yours whatever its status.

### Delete

`DELETE /api/sandboxes/{id}` answers `202` and cleans up in the background: the sandbox goes to `cleanup_pending`, then `stopped`. Deleting one that has already ended answers `204` and does nothing.

## Running a command

```http
POST /api/sandboxes/{id}/exec

{ "command": ["sh", "-c", "echo hi; exit 3"], "env": { "NAME": "value" }, "cwd": "/home/user" }
```

```json
{ "exit_code": 3, "stdout": "hi\n", "stderr": "" }
```

| Field | Default | Notes |
|---|---|---|
| `command` | required | The program, then its arguments. No shell is involved: for pipes or several commands, use `["sh", "-c", "..."]` |
| `env` | none | Extra environment variables |
| `cwd` | `/home/user` | Working directory |

A command that exits with an error is still a `200`: read `exit_code`. Output is returned as text, so bytes that are not valid UTF-8 are replaced. If the client disconnects, the command is killed.

| Status | Meaning |
|---|---|
| `400` | The sandbox refused the command, directory or environment (the body says why), or it is not running |
| `404` | Not one of your sandboxes |
| `503` | The agent inside the VM does not answer yet. Retry in a few seconds |
| `504` | The command ran for more than 4 minutes |

> [!NOTE]
> A sandbox can be reported as running shortly before its agent is ready. If the first command answers `503`, retry it.

## Sandbox status

| Status | Meaning |
|---|---|
| `pending` | Saved, with its creation job |
| `scheduling` | Fire is choosing a worker |
| `assigned` | A worker is chosen and being called |
| `starting` | The microVM is booting |
| `running` | The microVM is up |
| `cleanup_pending` | Being cleaned up |
| `stopped` | Ended normally: deleted, or its `ttl` ran out |
| `failed` | Ended because of a failure |

[Orchestration](orchestration.md) explains how a sandbox moves from one to the next.

## MCP server

`cmd/mcp` is an [MCP](https://modelcontextprotocol.io) server over stdio. It is a client of the HTTP API, like the web app, and never touches the database.

| Tool | Arguments |
|---|---|
| `create_sandbox` | `runtime`, and optionally `ttl`, `vcpu_count`, `mem_size_mib` |
| `list_sandboxes` | none |
| `get_sandbox` | `id` |
| `exec_command` | `id`, `command`, and optionally `env`, `cwd` |
| `delete_sandbox` | `id` |

```bash
go build -o ~/.local/bin/fire2-mcp ./cmd/mcp
```

| Variable | What it is |
|---|---|
| `FIRE2_API_URL` | Your orchestrator's URL. Always set it: the default is the maintainer's instance |
| `FIRE2_EMAIL`, `FIRE2_PASSWORD` | An account. The server logs in, and again when the session expires |
| `FIRE2_TOKEN` | A token, instead of an account |

With Claude Code:

```bash
claude mcp add fire2 --scope user \
  -e FIRE2_API_URL=https://fire.example.com \
  -e FIRE2_EMAIL=you@example.com \
  -e FIRE2_PASSWORD=change-me-please \
  -- ~/.local/bin/fire2-mcp
```
