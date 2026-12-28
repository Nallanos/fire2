<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.svg">
    <img src="docs/assets/banner-light.svg" alt="Fire: sandboxes for AI agents, on your own servers." width="100%">
  </picture>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="docs/api.md">API</a> ·
  <a href="docs/deployment.md">Deployment</a> ·
  <a href="docs/configuration.md">Configuration</a> ·
  <a href="#project-status">Status</a>
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-c2410c" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/go-1.26%2B-c2410c" alt="Go 1.26 or later">
  <img src="https://img.shields.io/badge/firecracker-1.16-c2410c" alt="Firecracker 1.16">
  <img src="https://img.shields.io/badge/status-pre--v1-59636e" alt="Status: pre-v1">
</p>

AI agents write code, then they need somewhere to run it. Your laptop and your production servers are bad places for that.

**Fire gives each agent its own disposable Linux machine.** You install Fire on servers you control. An agent asks for a sandbox, runs commands in it and throws it away. Every sandbox is a [Firecracker](https://firecracker-microvm.github.io/) microVM: it has its own kernel, not a shared one like a container.

> [!IMPORTANT]
> Fire is pre-v1. Creating sandboxes and running commands in them works. Sandboxes have **no network access** yet, so `pip install` or `git clone` inside one will fail. See [Project status](#project-status).

## What it looks like

An agent connected through [MCP](https://modelcontextprotocol.io) gets five tools:

| Tool | What it does |
|---|---|
| `create_sandbox` | Boots a microVM and waits until it is running |
| `exec_command` | Runs a command, returns its exit code, stdout and stderr |
| `list_sandboxes` | Lists the account's running sandboxes |
| `get_sandbox` | Shows one sandbox, whatever its status |
| `delete_sandbox` | Stops the VM and removes everything it left on the host |

Your own code can do the same over HTTP:

```bash
# FIRE is your orchestrator's URL, TOKEN comes from /api/auth/login
ID=$(curl -s "$FIRE/api/sandboxes" -H "Authorization: Bearer $TOKEN" \
  -d '{"runtime": "python", "ttl": 600}' | jq -r .id)

curl -s "$FIRE/api/sandboxes/$ID/exec" -H "Authorization: Bearer $TOKEN" \
  -d '{"command": ["sh", "-c", "echo hi; exit 3"]}'
# {"exit_code":3,"stdout":"hi\n","stderr":""}

curl -s -X DELETE "$FIRE/api/sandboxes/$ID" -H "Authorization: Bearer $TOKEN"
```

A command that fails is a normal answer with its exit code, not an API error. If you forget to delete a sandbox, Fire removes it when its `ttl` (in seconds) runs out.

## Why Fire

- **Strong isolation by default.** Code runs behind a virtual machine boundary, and the process running that VM is itself locked down. There is no setting to turn this off.
- **Your servers, your data.** Code and output stay on machines you control. Fire has no hosted service you must use.
- **Many hosts, one API.** Add worker hosts and Fire picks one with room for each new sandbox.
- **Built for failure.** Creation is retried, dead hosts are detected, expired sandboxes are removed. Restarting or redeploying a worker does not kill its VMs.

## Quick start

There are two ways in, depending on the machine you have.

| | You need | You get |
|---|---|---|
| [**1. Explore the API**](#1-explore-the-api) | Any Linux or macOS machine | The orchestrator and its database, without running sandboxes |
| [**2. Run real sandboxes**](#2-run-real-sandboxes) | An x86_64 Linux server with KVM | The whole system |

### 1. Explore the API

You need [Go](https://go.dev/dl/) 1.26+, Docker, `make`, `curl`, `jq` and [dbmate](https://github.com/amacneil/dbmate#installation), which applies the database migrations.

```bash
git clone https://github.com/Nallanos/fire2.git
cd fire2

cat > .env <<'ENV'
POSTGRESQL_VERSION=16
DATABASE_URL=postgresql://temporal:temporal@localhost:5432/temporal?sslmode=disable
PORT=8081
API_HOST=localhost:8081
ENV

make sandbox-up        # starts PostgreSQL in Docker
make sandbox-migrate   # creates the tables
make sandbox-api       # starts the orchestrator, keep it running
```

In a second terminal, create an account and make your first call:

```bash
export FIRE=http://localhost:8081

TOKEN=$(curl -s "$FIRE/api/auth/signup" \
  -d '{"email": "you@example.com", "password": "change-me-please"}' | jq -r .token)

curl -s "$FIRE/api/sandboxes" -H "Authorization: Bearer $TOKEN"
# []
```

Creating a sandbox now answers `503 no workers available`. That is expected: no host has joined yet. Next time, get a token from `/api/auth/login` with the same body.

> [!TIP]
> Keep `API_HOST` in your `.env`. Without it, the `make sandbox-*` helpers call the maintainer's own private deployment instead of your machine.

### 2. Run real sandboxes

A worker needs an **x86_64 Linux host with `/dev/kvm` and cgroup v2**. It runs as root and sets up block devices, jails and Firecracker, so use a dedicated server, not your laptop. Ansible does the setup:

```bash
make ansible-install                          # Ansible, in a local .venv
make orchestrator-build orchestrator-deploy   # the API
make ansible-build ansible-deploy             # the workers
```

These commands need your own hosts, database, kernel and root filesystem first. The [deployment guide](docs/deployment.md) covers each one in order.

### 3. Connect your agent

Build the MCP server and register it, here with Claude Code:

```bash
go build -o ~/.local/bin/fire2-mcp ./cmd/mcp

claude mcp add fire2 --scope user \
  -e FIRE2_API_URL=https://fire.example.com \
  -e FIRE2_EMAIL=you@example.com \
  -e FIRE2_PASSWORD=change-me-please \
  -- ~/.local/bin/fire2-mcp
```

Then ask your agent: *“Create a sandbox, check which kernel it runs, then delete it.”*

Any MCP client that can start a stdio server works the same way. Always set `FIRE2_API_URL`: its default is the maintainer's instance.

## How it works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.svg">
    <img src="docs/assets/architecture-light.svg" alt="Clients reach the orchestrator over MCP or HTTP. The orchestrator keeps its state in PostgreSQL and drives worker hosts over gRPC on a private network. On each worker, every microVM runs inside its own jailer, with its own kernel, the Fire agent and the untrusted command." width="100%">
  </picture>
</p>

What happens when an agent creates a sandbox:

1. **The API saves the request.** The sandbox and the job that will create it are written in one database transaction, so neither can exist without the other.
2. **The scheduler picks a host.** It asks the live workers for their current load and favours the least used.
3. **The worker prepares the VM.** The disk is a copy-on-write snapshot of a base image, so nothing is copied up front. The jail is built from scratch.
4. **The microVM boots.** Fire's agent is the first process in the VM. There is no systemd to wait for.
5. **Commands go in over vsock**, a direct channel between the host and the VM. No SSH and no network involved.

Each VM is watched by a small process of its own, the shim. That is why a worker can crash, restart or be upgraded while its sandboxes keep running: the new worker finds them and takes them back.

[Orchestration](docs/orchestration.md) explains states, retries and failure detection. [Architecture](docs/ARCHITECTURE.md) goes through a worker host in detail.

## Isolation

To reach your server, code has to escape the VM, and then the Firecracker process around it. That process runs under Firecracker's jailer with:

| Layer | What it means |
|---|---|
| Its own user ID | One per live VM, never shared, outside the ranges ordinary users can map |
| No privileges | No Linux capabilities, and a seccomp filter on system calls |
| Its own root directory | It sees its jail, not the host's files |
| Its own namespaces | Separate mounts, processes and network |
| Resource limits | Hard caps on memory, CPU, processes and file size |
| A capped console | A sandbox flooding its output cannot fill the host's disk |

Fire **fails closed**: if the jailer is missing or badly configured, the worker refuses to start.

Two things to know before you deploy:

- Traffic between the orchestrator and the workers is **not encrypted or authenticated by Fire**. Keep it on a private network. The provided setup uses Tailscale.
- Anyone who can reach the API can create an account. Put it behind your own access control if it is on the internet.

## Performance

Measured in December 2026 from an MCP client on the project's own hosts, with cold boots and no snapshots:

| Operation | Time |
|---|---|
| Create a sandbox | 1.6 s |
| Run a simple command | about 500 ms |
| Delete a sandbox | about 100 ms |

These are full round trips, network included, taken before the jailer was added. The jailer adds roughly 25 to 60 ms to creation. Inside the VM, the first command can run about 0.45 s after Firecracker starts.

## Project status

| Works today | Not there yet |
|---|---|
| Create, list, inspect and delete sandboxes | Network access from inside a sandbox |
| Run commands with arguments, environment and working directory | Snapshots, for much faster starts |
| MCP server, HTTP API and a small web app | A distinct image per runtime: `node`, `python` and `go` boot the same one today |
| Several worker hosts, with retries and failure detection | Sandboxes larger than 1 vCPU and 256 MiB |
| Mandatory jailer around every VM | A one-command install |

The API and the configuration can still change before v1.

**Do you run AI agents on your own machines?** I am looking for a few people to try Fire and tell me what they need. [Open an issue](https://github.com/Nallanos/fire2/issues/new) and describe your setup.

## Documentation

| Page | Read it to |
|---|---|
| [API reference](docs/api.md) | Call Fire over HTTP or MCP |
| [Deployment](docs/deployment.md) | Install the orchestrator and the workers |
| [Configuration](docs/configuration.md) | Look up an environment variable |
| [Orchestration](docs/orchestration.md) | Understand sandbox states, retries and failures |
| [Architecture](docs/ARCHITECTURE.md) | Understand a worker host and its isolation |
| [State divergence](docs/state-divergence.md) (in French) | See how Fire recovers when the database and the hosts disagree |

## Development

```bash
make test                         # unit tests
go test -tags integration ./...   # integration tests, needs Docker
make proto                        # regenerate the gRPC code
```

| Path | Contents |
|---|---|
| `cmd/` | The programs: `api`, `worker`, `fire2-shim`, `agent`, `mcp` and a few tools |
| `internal/` | Their packages, most with a `CLAUDE.md` that explains the design |
| `proto/`, `gen/` | gRPC definitions and generated code |
| `rootfs/` | Builds the root filesystem sandboxes boot from |
| `ansible/` | Deploys the orchestrator and the workers |
| `web/` | The web app, in React |

Issues and pull requests are welcome. For a large change, open an issue first so we can agree on the direction.

## License

Fire is licensed under the [Apache License 2.0](LICENSE).
