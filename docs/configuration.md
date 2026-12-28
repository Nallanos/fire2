# Configuration

Fire is configured with environment variables. The Ansible roles set them for you on deployed hosts. Durations use Go's format, such as `15s` or `2m`.

- [Orchestrator](#orchestrator)
- [Worker](#worker)
- [Jailer](#jailer)
- [MCP server](#mcp-server)
- [Make helpers](#make-helpers)

## Orchestrator

| Variable | Default | What it does |
|---|---|---|
| `DATABASE_URL` | `postgresql://temporal:temporal@localhost/temporal` | PostgreSQL connection string |
| `PORT` | `8080` | HTTP port. The Ansible role uses `8081` |
| `ORCHESTRATOR_GRPC_PORT` | `7001` | Port workers connect to |
| `ORCHESTRATOR_GRPC_BIND_HOST` | the host's Tailscale IP, or every interface without Tailscale | Address the gRPC server listens on. **Must be private**: gRPC is not authenticated |
| `HEARTBEAT_TIMEOUT` | `15s` | Silence after which a worker is marked inactive |
| `REAPER_INTERVAL` | `10s` | How often workers are checked |
| `SANDBOX_LIVENESS_TIMEOUT` | `15s` | How long a live worker may omit a sandbox before it is failed |
| `SANDBOX_WORKER_LOST_TIMEOUT` | `2m` | How long a worker may be inactive before its sandboxes are failed. Keep it above the longest outage that should cost no sandbox |
| `SANDBOX_REAPER_INTERVAL` | `1m` | How often expired and lost sandboxes are looked for |
| `SANDBOX_CREATE_TIMEOUT` | `5m` | How long a sandbox may stay `pending` or `scheduling` |
| `FIRE2_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

## Worker

Run one worker per host, as root.

| Variable | Default | What it does |
|---|---|---|
| `ORCHESTRATOR_GRPC_ADDR` | `127.0.0.1:7001` | Where the orchestrator is |
| `WORKER_ID` | the hostname | Stable name of the worker |
| `WORKER_PORT` | `0` | gRPC port. `0` lets the system choose, and the worker reports it |
| `WORKER_ADVERTISED_HOST` | the host's Tailscale IP | Address the orchestrator uses to reach the worker |
| `WORKER_GRPC_BIND_HOST` | same as `WORKER_ADVERTISED_HOST` | Address the gRPC server listens on. **Must be private** |
| `WORKER_HEARTBEAT_INTERVAL` | `5s` | Time between heartbeats |
| `WORKER_CPU_BUDGET` | every core | Cores Fire may use |
| `WORKER_MEM_BUDGET` | all the RAM | Memory Fire may use, in MiB |
| `WORKER_MAX_SANDBOXES` | none | Lowers the number of sandboxes below what the budget allows |
| `FIRECRACKER_IMAGE_DIR` | required | Directory that holds `vmlinux` |
| `FIRECRACKER_SANDBOX_DIR` | `/tmp` | Working directory of each sandbox |
| `FIRECRACKER_BIN` | `/usr/local/bin/firecracker` | The Firecracker binary |
| `FIRECRACKER_INIT` | `agent` | `agent`: Fire's agent is the VM's first process. `systemd`: the image's own init, slower to boot |
| `FIRECRACKER_KERNEL_LOG` | `quiet` | `verbose` writes the whole boot log to the sandbox's `firecracker.log` |
| `FIRE2_SHIM_PATH` | `/opt/fire2/fire2-shim` | The process that watches each VM |
| `FIRE2_THINPOOL_CONF` | `/etc/fire2/thinpool.conf` | Settings of the disk pool |
| `FIRE2_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

**How many sandboxes fit on a host?** One per core, as long as memory allows it: Fire keeps 384 MiB for the host and counts 320 MiB per sandbox (256 for the guest, 64 for the VM itself). A host with 4 cores and 8 GiB of RAM runs 4 sandboxes.

## Jailer

The jailer cannot be turned off. The worker refuses to start if one of these settings is unusable. [Architecture](ARCHITECTURE.md#isolation-of-a-vm-the-jailer) explains the choices behind them.

| Variable | Default | What it does |
|---|---|---|
| `FIRE2_JAILER_BIN` | `/usr/local/bin/jailer` | Firecracker's jailer |
| `FIRE2_JAILER_CHROOT_BASE` | `/srv/jailer` | Where jails are built. The file system must allow device files (no `nodev`) |
| `FIRE2_JAILER_CGROUP` | `fire2` | Parent cgroup of the VMs. Do not share it with anything else |
| `FIRE2_JAILER_UID_BASE` | `700000000` | First user ID given to a VM. The range must not overlap `/etc/subuid`, `/etc/subgid` or an existing user or group |
| `FIRE2_JAILER_UID_COUNT` | `4096` | Number of user IDs, one per live VM |
| `FIRE2_JAILER_MEM_MARGIN_MIB` | `64` | Memory a VM may use on top of its guest's |
| `FIRE2_JAILER_PIDS_MARGIN` | `8` | Threads a VM may have on top of its own |
| `FIRE2_JAILER_FSIZE_MIB` | `64` | Largest regular file the VM's process may write |

## MCP server

See [API reference](api.md#mcp-server).

## Make helpers

The Makefile reads a `.env` file at the root of the repository, which Git ignores.

| Variable | Used by | What it does |
|---|---|---|
| `POSTGRESQL_VERSION` | `sandbox-up` | Tag of the `postgres` image, such as `16` |
| `POSTGRES_DEFAULT_PORT` | `sandbox-up` | Local port of PostgreSQL, `5432` by default |
| `API_HOST` | `sandbox-smoke`, `sandbox-list` and the other API helpers | Host and port to call. **Set it**: the default is the maintainer's private deployment |

The variables that Ansible needs are in the [deployment guide](deployment.md#3-fill-in-your-settings).
