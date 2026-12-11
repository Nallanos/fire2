# runtime package

The worker's side of one VM: `Client` writes the VM's config, spawns its shim (`internal/packages/shim`), asks Firecracker for its state over its API socket, runs commands through the vsock agent, and reaps what a sandbox left on the host. Used by `sandboxmgr`; nothing else touches a VM.

## Files

| File | Role |
|---|---|
| `client.go` | `Client`: `NewClient` / `Attach`, `Spawn`, `Stop`, `Exec`. `RunDir()` is where Firecracker's sockets are: the jail root, or the sandbox directory for a VM without a jail |
| `jail.go` | The jail: `buildJail`, `removeJail`, `linkKernel`; `JailLayout` (where jails and cgroups are, to find them without a `jail.json`); `UIDPool` |
| `reconcile.go` | `ReapSandbox`, `ListSandboxDirs`, `IsSandboxID` |
| `state.go` | `State`: `GET /` on Firecracker's API |

## Jail (see docs/ARCHITECTURE.md, "Isolation of a VM")

- `Spawn` with `SpawnRequest.Jail` set: removes whatever an earlier attempt of the ID left (kill the cgroup, `rmdir` it, remove the jail: the jailer is not idempotent), builds `<base>/firecracker/<id>/root` (kernel hard link, root drive as a block device node of the same major:minor owned by the VM's UID, `vm.json` with paths seen from inside the jail), writes `jail.json` into the sandbox directory, then spawns the shim. The cgroup is created by the jailer.
- The sandbox directory has **no** `vm.json` for a jailed VM: Firecracker reads the one in the jail (`ReadVMConfig` follows `RunDir`). Sockets: `<jail root>/firecracker.sock`, `<jail root>/exec.sock`.
- Never `RemoveAll` a cgroup: `removeJail` `rmdir`s it once empty (it retries for a moment after the kill: the kernel frees it when the last process is reaped).
- `ReapSandbox(baseDir, id, layout, removeVolume)`: `shim.KillStale` (shim and, through the cgroup, the VM), then the jail named by the sandbox's `jail.json`, or else the one `layout` says (a jail or cgroup whose directory is gone), then the volume and the directory. A sandbox without `jail.json` and a nil/empty layout is the pre-jailer path, kept only to clean up VMs started before the jailer existed (provisional: remove once none is left on the fleet; `Spawn` no longer starts one) (`findProcessHoldingSocket` still finds a Firecracker that predates the shim).
- `UIDPool`: lowest free UID, `Adopt` for the VMs found at startup (`Scan`), `Release` once nothing of the VM is left. Never hands out a UID a live VM holds.
