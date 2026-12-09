# Fire

A sandbox orchestration service written in Go. The API accepts sandbox creation
requests, schedules them onto a fleet of workers through a Postgres-backed job queue,
and tracks each sandbox until it is running, stopped or failed. Workers boot each
sandbox as a **Firecracker microVM**.

## Architecture

```
  HTTP client ──► API (cmd/api)                       Worker (cmd/worker) × N
                  · Chi router, auth, ownership        · Firecracker microVMs
                  · River jobs on PostgreSQL ──gRPC──► · capacity limit (CPU / memory budget)
                  · gRPC receiver :7001 ◄──────────── · heartbeat, orphan reaper
                          │
                     PostgreSQL
            (sandboxes, workers, events, users, River tables)
```

Workers and the API talk over gRPC on a private Tailscale network; nothing gRPC is
exposed on a public interface.

### Creating a sandbox

1. `POST /api/sandboxes` inserts the sandbox row (`pending`) **and** enqueues its River
   job **in the same transaction**: a sandbox can never exist without the job that
   drives it, or the reverse.
2. The job moves the sandbox through a state machine:
   `pending → scheduling → assigned → starting → running`. Every transition is a
   conditional update on the expected previous status, so a retried or duplicated job
   cannot move a sandbox backwards.
3. The scheduler skips workers with a stale heartbeat, asks the others for their live
   load over gRPC, and picks one by weighted random draw favouring the least used. The
   chosen worker boots the microVM (kernel + root filesystem, per-sandbox vCPU and
   memory size) and refuses the call if it is already at capacity.
4. Failures are retried with exponential backoff (5 attempts, about 60 s worst case).
   When attempts are exhausted, a cleanup job tears the VM down and marks the sandbox
   `failed`. `DELETE` reuses the same cleanup path and ends in `stopped`.

The HTTP call subscribes to River completion events before inserting, so it returns
`201` once the sandbox is running, or an error, without polling.

### Keeping the fleet honest

- Workers send heartbeats to the API over gRPC. A periodic **reaper** job demotes workers
  whose heartbeat went stale, so they stop receiving sandboxes; a worker that comes back
  re-registers on its next heartbeat. A worker the database no longer knows (row lost,
  backup restored) is told so and registers again by itself.
- A sandbox is failed and cleaned up when its worker keeps heartbeating without listing
  it (`SANDBOX_LIVENESS_TIMEOUT`, 15 s), or when its worker stays inactive for
  `SANDBOX_WORKER_LOST_TIMEOUT` (2 min). Liveness is measured on the worker's heartbeats,
  not on the API's own uptime: an API restart or a database outage shorter than that
  costs no sandbox.
- On startup, a worker **reaps orphaned VMs** left behind by a crash (leftover sandbox
  directories and Firecracker processes).
- Workers never touch the database: everything goes through the API.

## Sandbox status

| Status | Meaning |
|--------|---------|
| `pending` | Row and job created |
| `scheduling` | Selecting a worker |
| `assigned` | Worker chosen, gRPC call in flight |
| `starting` | microVM created, booting |
| `running` | microVM is up |
| `cleanup_pending` | Cleanup job running (retries exhausted, or deleted) |
| `failed` | Terminal failure |
| `stopped` | Deleted by its owner |

## API

All `/api/sandboxes` routes require a bearer token (`Authorization: Bearer <token>`)
and only ever return the caller's own sandboxes.

| Method | Route | |
|--------|-------|-|
| `GET` | `/health` | `ok` |
| `POST` | `/api/auth/signup` · `/api/auth/login` · `/api/auth/logout` | session token |
| `POST` | `/api/sandboxes` | create, blocks until running (~45 s timeout) |
| `GET` | `/api/sandboxes` | list, newest first |
| `GET` | `/api/sandboxes/{id}` | one sandbox, `404` if not yours |
| `DELETE` | `/api/sandboxes/{id}` | stop and clean up |
| `POST` | `/api/sandboxes/{id}/exec` | run a command in a `running` sandbox |

```json
POST /api/sandboxes
{ "runtime": "node", "ttl": 3600, "vcpu_count": 1, "mem_size_mib": 256 }
```

`runtime` is required; `ttl` defaults to 3600 s, `vcpu_count` to 1, `mem_size_mib` to 256. Those defaults are also the maximum: a worker counts its capacity in sandboxes of that size, so a larger `vcpu_count` or `mem_size_mib` is refused with `400`.

```json
POST /api/sandboxes/{id}/exec
{ "command": ["sh", "-c", "echo hi; exit 3"], "env": { "NAME": "value" }, "cwd": "/home/user" }

200 { "exit_code": 3, "stdout": "hi\n", "stderr": "" }
```

`command` is required (`argv`: the program, then its arguments), `cwd` defaults to `/home/user`.
A command that exits non-zero is a `200` with its `exit_code`; `stdout` and `stderr` are text.
`400` for a command, directory or environment the sandbox refuses (the body says which) or a
sandbox that is not `running`, `404` if the sandbox is not yours, `503` while its agent is not
reachable yet (a VM is `running` seconds before its guest has started the agent), `504` after
4 minutes. The command is killed if the client goes away.

### MCP server

`cmd/mcp` exposes the same API as an [MCP](https://modelcontextprotocol.io) server over stdio,
so an agent such as Claude Code can drive sandboxes: `create_sandbox`, `list_sandboxes`,
`get_sandbox`, `exec_command`, `delete_sandbox`. It is an HTTP client of the API, like the web
app, and never touches the database.

```bash
go build -o ~/.local/bin/fire2-mcp ./cmd/mcp
claude mcp add fire2 --scope user \
  -e FIRE2_EMAIL=you@example.com -e FIRE2_PASSWORD=... \
  -- ~/.local/bin/fire2-mcp
```

| Variable | |
|----------|-|
| `FIRE2_API_URL` | orchestrator URL, default `https://fire-orchestrator.duckdns.org` |
| `FIRE2_TOKEN` | bearer token (e.g. from `cmd/devtoken` against a local stack) |
| `FIRE2_EMAIL` · `FIRE2_PASSWORD` | or an account: the server logs in, and again when the session expires |

## Project status

The orchestration layer (API, job queue, state machine, retries, cleanup, heartbeats,
auth) is complete and covered by integration tests. The Firecracker runtime boots VMs
end to end on provisioned workers, but the root filesystem is still a minimal Alpine
smoke-test image: per-runtime images (Node, Python, Go) are the next step, and the
`runtime` / `image` fields are not yet mapped to them.

## Running it

Requirements: Go 1.23+, PostgreSQL, [dbmate](https://github.com/amacneil/dbmate), and
for workers a Linux host with KVM and Firecracker.

```bash
make sandbox-up        # PostgreSQL via docker compose
make sandbox-migrate   # apply migrations (River creates its tables at API startup)
make sandbox-start     # API + workers in the background, logs in .sandbox/
make sandbox-smoke     # smoke-test the endpoints
```

| Variable | Used by | |
|----------|---------|-|
| `DATABASE_URL` | API | Postgres connection string |
| `PORT` | API | HTTP port |
| `ORCHESTRATOR_GRPC_PORT` · `ORCHESTRATOR_GRPC_BIND_HOST` | API | gRPC receiver |
| `HEARTBEAT_TIMEOUT` · `REAPER_INTERVAL` | API | worker liveness |
| `SANDBOX_LIVENESS_TIMEOUT` · `SANDBOX_WORKER_LOST_TIMEOUT` | API | when a sandbox is failed for its worker's sake |
| `ORCHESTRATOR_GRPC_ADDR` | worker | where to reach the API |
| `WORKER_ID` · `WORKER_PORT` · `WORKER_GRPC_BIND_HOST` · `WORKER_ADVERTISED_HOST` | worker | identity and gRPC listener |
| `WORKER_CPU_BUDGET` · `WORKER_MEM_BUDGET` | worker | capacity |
| `FIRECRACKER_IMAGE_DIR` | worker | directory holding `vmlinux` and `rootfs.ext4` |
| `FIRECRACKER_SANDBOX_DIR` | worker | per-sandbox working directories (default `/tmp`) |
| `FIRECRACKER_INIT` | worker | `agent` (default): the agent as the VM's PID 1 (kernel arg `init=/usr/local/bin/fire2-agent`), no systemd; or `systemd`: the image's init |
| `FIRECRACKER_KERNEL_LOG` | worker | `quiet` (default: the kernel prints only errors on the serial console) or `verbose` (whole boot log in the sandbox's `firecracker.log`, to debug a boot) |

### The sandbox root filesystem

Commands reach a sandbox through an **agent** (`cmd/agent`) that runs inside the VM and
listens on vsock port 1024; Firecracker exposes that port to the worker as `exec.sock` in the
sandbox's directory. So the root filesystem must hold the agent, started at boot, and
`/home/user`. `make rootfs` adds them to a base image (an ext4 with systemd, such as
Firecracker's Ubuntu 24.04 one), without root and without mounting anything:

```bash
make rootfs ROOTFS_BASE=~/ubuntu-24.04.ext4   # -> dist/rootfs.ext4
```

The script also removes what must not be shared by every VM or published with the image: the
base's SSH host keys and `/root/.ssh/authorized_keys` (blocks zeroed, then checked in the
image's raw bytes). Do not bake a secret into a base image.

The agent starts as soon as the file systems are mounted (`rootfs/fire2-agent.service`, no
default dependencies), and the units listed in `rootfs/masked-units` (with the reason for each) are
masked so the boot does not spend time on them; the default target is `multi-user.target`. That is
the `FIRECRACKER_INIT=systemd` mode. By default (`FIRECRACKER_INIT=agent`) the worker boots the
kernel with `init=/usr/local/bin/fire2-agent` and the agent is PID 1 (see `cmd/agent/init.go`): it
mounts `/proc /sys /dev /run /tmp`..., runs itself as a child and reaps zombies; there is no systemd
in the VM, and the first command runs ~0.45 s after Firecracker starts instead of ~1.85 s. The same
rootfs serves both, but it must be built from this repository: an older agent cannot be init.

Host `dist/rootfs.ext4` where `firecracker_rootfs_url` points. `make firecracker-smoke` boots a
VM from the images on a worker and runs a command in it, which fails if the agent is missing.

### Deploying workers

`ansible/playbook.yml` provisions a worker VM end to end: Firecracker, kernel and root
filesystem images, Tailscale, a dedicated user and systemd units (several workers per
host supported). `make ansible-deploy` runs it, `make ansible-smoke` checks the result.

## Development

```bash
make test                          # unit tests
go test -tags integration ./...    # integration tests against a real Postgres (Docker)
make proto                         # regenerate gRPC code
```

SQL lives in `internal/db` (migrations with dbmate, queries generated with sqlc).
`web/` holds a small React front end for signup and sandbox management.
