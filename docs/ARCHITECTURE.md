# Architecture

Where each piece of a worker host lives, and why. Package-level details are in each package's `CLAUDE.md`; this file holds what spans several of them.

## A sandbox on a worker host

```
fire2-worker (root, systemd)            one per host; owns every sandbox, never a VM's parent
  └─ sandboxmgr.Manager → Service       one actor per sandbox
       └─ runtime.Client                builds the jail, writes vm.json/jail.json, talks to the VM
fire2-shim (root, own session)          one per VM; survives the worker; direct parent of the VM
  └─ jailer → firecracker               same PID: the jailer execs Firecracker (uid N, chroot, namespaces, cgroup)
```

Per-sandbox state on the host, and who owns it (the sandbox directory is the ownership marker; it is created first and removed last):

| What | Where |
|---|---|
| sandbox directory (`shim.pid`, `shim.sock`, `shim.log`, `jail.json`, `firecracker.log`) | `$FIRECRACKER_SANDBOX_DIR/<id>` |
| thin volume | `/dev/mapper/fire2-sb-<id>` |
| jail (what the VM sees as `/`) | `$FIRE2_JAILER_CHROOT_BASE/firecracker/<id>/root` |
| cgroup | `/sys/fs/cgroup/$FIRE2_JAILER_CGROUP/<id>` |
| UID/GID of the VM | `jail.json` (`uid`); also the owner of the jail root |

## Isolation of a VM (the jailer)

Every VM runs under Firecracker's `jailer` (v1.16). Turn it off only for local development and tests (`FIRE2_JAILER=off`); the worker then logs a warning at startup.

What the VM's Firecracker process is, once running:

| Property | Value | How |
|---|---|---|
| Identity | UID = GID = one per live VM, in `[FIRE2_JAILER_UID_BASE, +FIRE2_JAILER_UID_COUNT)` (default 100000, 4096); in no `/etc/passwd` | `runtime.UIDPool`: lowest free UID, held from create to remove/reap, re-read from `jail.json` / jail owner at worker start |
| Capabilities | none (`CapInh/Prm/Eff/Amb` = 0), `NoNewPrivs` | jailer |
| Syscalls | seccomp filter (Firecracker's default, never `--no-seccomp`) | Firecracker |
| Root | the jail: `firecracker`, `vmlinux`, `rootfs`, `vm.json`, `firecracker.sock`, `exec.sock`, `firecracker.pid`, `run/`, `dev/{kvm,net/tun,urandom}` | jailer: copies the binary, mknods the devices, `pivot_root` |
| Disk | `rootfs` is a **block device node** with the major:minor of `/dev/mapper/fire2-sb-<id>`, owned by the VM's UID, mode 0600. No file copy, no other device | `runtime.buildJail` |
| Kernel | hard link to `$FIRECRACKER_IMAGE_DIR/vmlinux` (root's, read-only for the VM; copy if another filesystem or not world-readable) | `runtime.linkKernel` |
| Namespaces | own mount, PID (the VM is PID 1) and network (only `lo`) | the shim starts the jailer with `CLONE_NEWPID\|CLONE_NEWNET`; the jailer unshares the mount namespace |
| cgroup (v2) | `memory.max` = guest + 64 MiB, `memory.swap.max` = 0, `cpu.max` = vCPUs × 100000 / 100000, `pids.max` = vCPUs + 2 + 8 | jailer `--cgroup` |
| Limits | `RLIMIT_NOFILE` 2048 | jailer `--resource-limit` |

Between VMs: each jail root is `0700` and owned by its VM's UID, the rootfs node `0600`, so a VM's UID can neither read another VM's disk, list its jail, nor signal its Firecracker.

**Why `CLONE_NEWPID|CLONE_NEWNET` on the shim's child, not `--new-pid-ns`/`--daemonize`.** The jailer's own options fork: the shim would see its child exit and take the VM for dead. With the clone flags the jailer is PID 1 of the new namespace and then `exec`s Firecracker: same PID, still the shim's direct child, protocol and `cmd.Wait` unchanged.

**A VM no longer dies with its shim.** The kernel clears `Pdeathsig` when a process changes UID, which the jailer does before the exec. The old invariant ("a VM never outlives its shim") is replaced by: *the VM's cgroup is the handle on the VM; whoever needs the VM dead writes `1` to its `cgroup.kill`* (`shim.Jail.KillCgroup`; kernels without it: kill each PID of `cgroup.procs`). Done by:

- the shim on SIGTERM/SIGINT (a PID 1 of a namespace ignores a SIGTERM from an ancestor namespace it has no handler for, so the shim sends SIGKILL and kills the cgroup; Firecracker has no graceful stop that SIGTERM would have reached anyway);
- `shim.Handle` when its shim dies without reporting (worker alive): the VM is killed at once;
- `Handle.Stop`: after SIGTERM and `stopGrace`, SIGKILL on the shim **and** the cgroup; it returns only when the cgroup is empty;
- `shim.KillStale` / `runtime.ReapSandbox`: for a sandbox nobody can attach to;
- `Manager.Recover` and the 30 s reconciliation: `Config.listDisk` also lists jails and cgroups that have no sandbox directory, and `reap` kills and removes them.

**The jailer is not idempotent and does not clean up.** A jail already used makes it fail (`mknod /dev/net/tun: File exists`), and it leaves the jail (with the rootfs node) and the cgroup behind. So `runtime.Client.Spawn` always rebuilds the jail from scratch (killing and removing what an earlier attempt of the same ID left: the create job is replayed up to 5 times), and `Cleanup` removes cgroup (with `rmdir`, once empty, never `rm -rf`) and jail before the volume and the directory, then frees the UID.

**Compatibility.** `jail.json` (written by the worker into the sandbox directory) is the marker: without it a sandbox predates the jailer, its shim and Firecracker run unconfined, and every path above falls back to the old behaviour (sockets in the sandbox directory, death by `Pdeathsig`). Old shims keep working under a new worker, and a new shim without `jail.json` behaves as an old one.

### Measured limits

Method: `TestJailerMeasureLimits` (below) boots a VM, fills its RAM (tmpfs), writes 200 MiB to the disk with `fsync`, reads it back, and runs 4 such workloads at once, sampling `memory.current` and `pids.current` every 10 ms. devbox, 256 MiB guest, Firecracker 1.16.1, systemd guest.

| | idle (agent up) | peak under load | limit |
|---|---|---|---|
| `memory.current` | 180 MiB | 290 MiB (guest + 34 MiB) | 320 MiB (guest + 64 MiB, `FIRE2_JAILER_MEM_MARGIN_MIB`) |
| `pids.current`, 1 vCPU | 3 | 3 | 11 (`FIRE2_JAILER_PIDS_MARGIN`=8) |
| `pids.current`, 2 vCPU | 4 | 4 | 12 |
| `memory.events` `max`/`oom_kill` | | 0 / 0 | |

The margin is Firecracker's own heap and stacks plus page cache charged to the cgroup for the root drive (reclaimable, but `memory.max` is a hard wall for the rest). `RLIMIT_NOFILE` 2048 is the jailer's default, kept explicit; Firecracker holds a few dozen descriptors.

### Cost

create → first `exec`, p50 over 10 runs, same machine and code, jailer on vs off (`TestJailerLatency`): see `internal/packages/sandboxmgr/CLAUDE.md`, "Jailer".

## Running the integration tests

They need root, KVM and a thin pool (see `ansible/roles/fire2_worker/tasks/thinpool.yml`), so they are behind a build tag and not part of `go test ./...`:

```
sudo -E go test -tags jailer_e2e -run TestJailer -v ./internal/packages/sandboxmgr
```

with the environment of a worker: `FIRECRACKER_IMAGE_DIR` (holds `vmlinux` and the base rootfs imported in the pool), `FIRE2_THINPOOL_CONF`, `FIRE2_SHIM_PATH` (built `cmd/fire2-shim`), `FIRECRACKER_BIN` (a file named `firecracker`), `FIRE2_JAILER_BIN`, `FIRE2_JAILER_CHROOT_BASE`, `FIRE2_JAILER_CGROUP`, `FIRECRACKER_SANDBOX_DIR`, and `FIRECRACKER_INIT=systemd` for a rootfs whose agent is not an init. `TestJailerB7LegacySandbox` and `TestJailerLatency` also read `FIRE2_E2E_LEGACY_FIRECRACKER`, a Firecracker to run unconfined. Each test checks B1 (nothing left) after itself.
