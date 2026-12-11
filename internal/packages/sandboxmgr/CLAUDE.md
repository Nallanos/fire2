# sandboxmgr package

Owns every sandbox hosted by a worker. The worker (`internal/packages/worker`) goes through it for every sandbox operation and never talks to Firecracker itself.

## Key types

| Type | File | Role |
|------|------|------|
| `Manager` | `manager.go`, `audit.go` | Map of sandboxes, capacity, state snapshot, event stream, audit loop |
| `Service` | `service.go` | Actor of one sandbox: one goroutine owning its VM |
| `vm` | `vm.go` | What a Service drives; `firecrackerVM` (a VM under its `fire2-shim`) in production, a fake in tests |
| `Config` | `vm.go` | `FIRECRACKER_IMAGE_DIR`, `FIRE2_THINPOOL_CONF`, `FIRE2_SHIM_PATH`, `FIRECRACKER_BIN`, `FIRECRACKER_INIT` (kernel `init=`), `FIRECRACKER_KERNEL_LOG` (`quiet`/`verbose`; both go through `Config.bootArgs`, which also holds the fixed kernel arguments and why), sandbox base dir, read once |
| `JailerConfig` | `jailer.go` | The jailer settings (`FIRE2_JAILER`, `_BIN`, `_CHROOT_BASE`, `_CGROUP`, `_UID_BASE`, `_UID_COUNT`, `_MEM_MARGIN_MIB`, `_PIDS_MARGIN`), the per-VM limits (`jail()`), the UID pool. The jailer is mandatory: `Config.Validate` refuses a nil or unusable one (binary, chroot base, cgroup v2, UID range) and `cmd/worker` exits; `Create` also refuses without it. `FIRE2_JAILER` itself is ignored |
| `LockBaseDir` | `lock.go` | Exclusive `flock` on the base dir: one worker process per dir |

## States

`State` is the proto `SandboxState`: `STARTING`, `RUNNING`, `PAUSED`, `UNKNOWN` (process alive, API query failed), `DEAD` (`Wait()` returned: the shim reported Firecracker's exit, or the shim itself died: a jailed VM is then killed through its cgroup, a *legacy* one, see below, dies with its shim). DEAD is final. It is a worker-side state, not a Firecracker one.

A Service reports a state only when it differs from the last one (diff-only). The Manager records it for `Snapshot()` (heartbeat inventory) and pushes a `StateChange` on `Events()` without blocking — a full buffer drops the change; the heartbeat is the guarantee.

## Service (actor)

`run` selects over: commands (create / stop / remove, each with a reply channel), the VM's exit (`Wait`), a 2s state poll, and ctx. Only this goroutine touches the VM, so the VM needs no lock.

- **create** — builds the VM (creates its directory), creates the thin volume (`thin.Pool.CreateVolume`, pure Go), takes a UID from the pool, rebuilds the VM's jail (`runtime.Client.Spawn`), spawns its `fire2-shim`, which boots it from `vm.json`, then waits for RUNNING, bounded (`waitRunning`, 30s, or worker shutdown). On failure it cleans up and the actor exits.
- **stop** — kills the VM; the sandbox stays tracked with its volume and directory, and turns DEAD once the process exits.
- **remove** — stop + jail and cgroup (`Client.RemoveJail`: kill what is left of the cgroup, `rmdir` it, remove the jail) + volume + directory, then the UID goes back to the pool and the actor exits.
- A panic is recovered and turns the sandbox DEAD.

## Manager

- **Ownership rule** — an ID in `services` or `deleting` owns its resources on disk; nothing else touches them. `Create` registers the ID (STARTING) *before* its Service touches the disk.
- **Create** is idempotent; an ID in `deleting` gets `ErrBusy`; `len(services)+len(deleting) >= capacity` gets `ErrAtCapacity` (DEAD sandboxes count: they still hold a volume). Capacity 0 means not known yet, no limit.
- **Exec** runs a command in a sandbox that is `RUNNING` (`ErrSandboxNotFound` if unknown, `ErrSandboxNotRunning` otherwise, DEAD included) with the caller's context: cancelling it kills the command in the VM. It reads the state under the lock, then runs the command **without** it, so a command of minutes stalls nothing else; `Exec` talks to the VM from the caller's goroutine, not through the Service.
- **Remove** is the only path that drops a sandbox, DEAD ones included: a DEAD sandbox stays tracked (and reported) until the orchestrator's cleanup removes it. If the actor is already gone, the sandbox is reaped from disk.
- **Recover** (once, at startup, after `New` has marked the UIDs of the VMs already on the host as taken): every sandbox directory whose shim is alive is adopted (`Service.adopt`: no create, its exit watched as usual) in its current state; everything else is reaped, which for a jailed VM means killing its cgroup (the VM survives its shim). Jails and cgroups with no sandbox directory are reaped too (`Config.listDisk` lists them). A shim whose VM already exited counts as gone (`shim.Attach` refuses it, see `internal/packages/shim/CLAUDE.md`): it is reaped, not adopted as DEAD, and the orchestrator fails it as lost in the first inventory.
- **Run** (audit, every 30s):
  - *liveness* — a tracked sandbox whose Service goroutine exited is marked DEAD;
  - *disk reconciliation* — lists the sandbox directories in the base dir, plus the jails and cgroups of this host (`JailLayout.ListIDs`), **first**, then, under the lock, claims (`deleting`) every ID not in the map and reaps it (`runtime.ReapSandbox`). Listing before locking is what keeps it from reaping a sandbox being created.

## Constraints

- The sandbox directory is the ownership marker: created before the volume, removed after it, kept if the volume removal fails. Volumes live in the host-wide device-mapper namespace, so nothing reaps by listing volumes.
- One worker per host. Two processes on the same base dir would reap each other's sandboxes: `cmd/worker` takes `LockBaseDir` before reaping anything and exits if another process holds it.
- Only directory names that parse as UUIDs are considered (`runtime.IsSandboxID`): the base dir defaults to `/tmp`.
- A sandbox ID is a path under the base dir that the worker, as root, creates and removes recursively. `Create` and `Remove` refuse any ID that is not a UUID (`runtime.ErrInvalidSandboxID`) before registering or touching anything, as do `runtime.NewClient` and `runtime.Attach`; the gRPC layer turns it into `InvalidArgument`. Do not rely on a later step (the volume removal, whose regex used to be the only guard) to reject a bad ID.

## Jailer

Each VM runs under the jailer: see `docs/ARCHITECTURE.md` ("Isolation of a VM") for what that means and why, and `internal/packages/shim/CLAUDE.md` for the shim's side.

- **UIDs**: `runtime.UIDPool`, lowest free in `[FIRE2_JAILER_UID_BASE, +FIRE2_JAILER_UID_COUNT)` (default 700000000, 4096). Held from `Create` until the sandbox is removed or reaped, so never two live VMs on one UID. After a worker restart `New` re-reads them (`jail.json`, or the owner of the jail) before the first `Create`; `attach` adopts each recovered VM's UID again.
- **Limits** (`JailerConfig.jail`): `memory.max` = guest + `FIRE2_JAILER_MEM_MARGIN_MIB` (64), `memory.swap.max=0`, `cpu.max` = vCPUs × 100000 / 100000, `pids.max` = vCPUs + 2 + `FIRE2_JAILER_PIDS_MARGIN` (8), `RLIMIT_NOFILE` 2048, `RLIMIT_FSIZE` 64 MiB. Measured, see ARCHITECTURE.md. Always at least one `--cgroup`: with none the jailer tries to move itself into the parent cgroup and fails (`EBUSY`, cgroup v2 "no internal processes").
- **Cleanup order** (`firecrackerVM.Cleanup`): jail and cgroup, volume, directory, UID. The sandbox directory stays the ownership marker, removed last.
- **Parent cgroup**: `FIRE2_JAILER_CGROUP` (default `fire2`). Everything below it whose name is a UUID that no sandbox directory owns is reaped: do not share it with anything else.

### Legacy sandboxes (provisional)

A sandbox directory without `jail.json` is a VM launched by a worker from before the jailer, under an old shim. The worker still attaches to it, stops it, reaps it and recovers it (`Config.attach`, `ReapSandbox` with no jail), but never starts one. **Remove** this code (the `jail == nil` branches in `runtime` and `shim`, `launchLegacy` in the e2e tests) once no VM from before the jailer runs on any worker of the fleet. B7 plays such a VM through the shim's test-only `-unconfined` path.

### Integration tests (`jailer_e2e_test.go`, tag `jailer_e2e`)

Real Manager, real VMs, root + KVM + a thin pool. One test per criterion (`TestJailerConfinement`: process confinement of two live VMs including the cross-VM checks; `TestJailerB2..B8`: lifecycle, with a *helper worker process* (`TestJailerHelperWorker`) that is killed with SIGKILL to play a crashing worker; `TestJailerCreateExecDeleteLoop`: ten create → exec → delete with the nothing-left check after each; `TestJailerMeasureLimits`, `TestJailerLatency`). Environment and command: `docs/ARCHITECTURE.md`, "Running the integration tests".

Create → first exec, p50 of 10, systemd guest (≈ 4.4 s of boot), jailer on vs off, same code (measured before the off switch was removed; `TestJailerLatency` now only times the jailed path, there is nothing left to compare with). Honest numbers: my own runs (two series each, in turn) gave 4.374 / 4.399 s on vs 4.361 / 4.458 s off, i.e. −60 to +38 ms, but an independent verifier did **not** reproduce it: pooled p50 **+63 ms**, series from +24 to +160 ms on the shared devbox (Atom C2750, loaded by other sessions, so the spread is as large as the effect). Read it as "roughly 25–60 ms, at best a few tens of ms over the noise"; the 150 ms budget has little margin on this machine and should be re-measured on a quiet host. Where the cost comes from: the jail (`mknod`, `link`, `chown`, a `RemoveAll`/`rmdir` of the previous attempt, which finds nothing), the jailer's own exec and cgroup setup, and a few more syscalls in `Spawn`.
- **UID range**: default base 700000000 (above every default subuid range); `Config.Validate` makes `cmd/worker` refuse a range that overlaps `/etc/subuid`, `/etc/subgid`, `/etc/passwd` or `/etc/group`.
- **File size / console**: Firecracker's console goes through a pipe the shim copies into `firecracker.log` up to 8 MiB (see `internal/packages/shim/CLAUDE.md`), so a flooding guest neither fills the host's disk nor freezes: the sandbox stays RUNNING and answers `exec`. `RLIMIT_FSIZE` = `FIRE2_JAILER_FSIZE_MIB` (64) stays as a backstop; raise it before snapshots (ARCHITECTURE.md).
