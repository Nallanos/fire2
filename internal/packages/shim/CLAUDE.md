# shim package (+ cmd/fire2-shim)

Keeps a Firecracker VM alive independently of the worker. One `fire2-shim` process per VM, spawned detached by the worker (`Setsid`), direct parent of Firecracker (or of the jailer that execs it: same PID). A worker crash, restart or redeploy leaves VMs running; the next worker re-attaches (`Attach`) instead of reaping them.

**Not** what restarts the worker: systemd does that. The shim does the opposite job, keeping VMs alive while the worker is gone.

## Files in the sandbox dir

| File | Written by | Role |
|---|---|---|
| `vm.json` | worker | Firecracker `--config-file`: boot-source, root drive, machine-config. The VM boots with no API calls |
| `shim.pid` | shim (atomic rename) | shim PID, read by `Attach` / `KillStale` |
| `shim.sock` | shim | control socket, listened on before Firecracker starts |
| `shim.exit` | shim (atomic rename) | Firecracker's exit code (`-1` if it never started), written before clients are told. Lets a worker that connects after the exit still learn it; removed by `Spawn` |
| `jail.json` | worker (atomic rename) | how the VM runs under the jailer: UID, jail and cgroup paths, limits (`shim.Jail`). **Its absence marks a sandbox that predates the jailer; a current shim refuses to start Firecracker without it** (see "No jail, no VM"). The shim builds the jailer's command line from it; every worker incarnation finds the jail, cgroup and UID from it |
| `firecracker.sock` | Firecracker | API, used by the worker for `GET /` (state). Under the jailer it is in the jail root (`Jail.Root()`), not here; so is `exec.sock`, and the jail's own `vm.json` copy is the one Firecracker reads |
| `firecracker.log` | shim | Firecracker's stdout/stderr, serial console included: the first 8 MiB after each start (the file is truncated at each start), then a one-line marker; the rest is dropped. See "Console" |
| `shim.log` | worker | the shim's own stdout/stderr |

## Protocol

A client connects to `shim.sock`; the shim writes exactly one line, `exited <code>\n`, when Firecracker exits (code 128+N if killed by signal N), then closes. **EOF without that line and without `shim.exit` = the shim died**, and its VM with it (`Pdeathsig`) when it predates the jailer; a jailed VM is killed through its cgroup by the `Handle` that sees the shim die, or by `Recover`/`KillStale` if no worker was watching. The same code is also recorded in `shim.exit` first: if Firecracker exits before `Spawn` ever connects (a bad config does so in ~3ms), `Spawn` returns an already-done `Handle` carrying that code instead of an error. No `shim.exit` and no socket = the shim itself died. To stop the VM: `SIGTERM` to the shim, which forwards it to Firecracker and sends `SIGKILL` after 3s; under the jailer it sends `SIGKILL` at once and writes `1` to the VM's `cgroup.kill` (a PID 1 of a PID namespace ignores a SIGTERM from an ancestor namespace, so a forwarded SIGTERM would be lost). Keep this backward compatible: old shims keep running across worker upgrades.

A connection can also drop **unanswered**: one still in the socket's queue (`Dial` succeeded, `Accept` not run) when the shim, done telling its clients, closes its listener. The line never comes, but `shim.exit` was written before the shim told anyone (and `Spawn` removes the previous one), so:

- `Handle.read` (EOF or an unreadable line) takes the code of `shim.exit` when it exists, with no error; only a missing file means the shim died;
- `Attach` returns `ErrShimGone` when `shim.exit` exists: the VM is over, the shim is only finishing, and a connection made now may never be answered. `runtime.Attach` fails, `Manager.Recover` reaps the sandbox, and the first inventory has the orchestrator mark it lost.

## Console

Firecracker's stdout and stderr (its own log and the guest's serial console) go into a **pipe**, not into a file: the shim copies it into `firecracker.log` (`copyConsole`), keeping the first `consoleCap` (8 MiB; `FIRE2_SHIM_CONSOLE_CAP` overrides it, for tests only) bytes, then writes a one-line marker and keeps **reading and dropping**: Firecracker is never blocked by a full pipe. A write error on the log (disk full...) turns into dropping too, and `copyConsole` recovers from any panic and still drains the pipe to the end (`drainConsole`): a log line must never kill the shim, and a pipe nobody reads would block Firecracker. Stdin is a closed pipe (no `/dev/null` opened on the host). So Firecracker holds no descriptor to a host file outside its jail, and a guest flooding `ttyS0` costs at most 8 MiB of disk.

- One code path for every shim of this version. Shims of earlier versions keep writing straight into the file (nothing to migrate: they are untouched processes).
- The shim reports Firecracker's exit only after the copier has drained the pipe (2 s at most), so the log holds the last lines.
- **If the shim dies, the pipe breaks** and Firecracker's next write fails. Observed (`TestJailerBrokenConsolePipe`): the process stays alive but stops answering on its API (the SIGPIPE handler of Firecracker tries to log into the broken pipe and hangs, same as SIGXFSZ on a full file), so nothing relies on it: the VM is killed through its cgroup like in every shim-death case (B2: the worker's `Handle`; B3: `Recover`).
- `RLIMIT_FSIZE` of the jail (64 MiB) stays as a backstop; the 8 MiB cap keeps the console far from it.

## No jail, no VM

A shim started without `jail.json` in its directory logs an error, writes `shim.exit` = -1, tells its clients `exited -1` and exits non-zero: Firecracker is never started, so `Spawn` returns an already-done handle with code -1. The only exception is the `-unconfined` flag (`shim.UnconfinedFlag`), for tests: they run a fake Firecracker without root, and cannot create namespaces. `Spawn` never passes it; `SpawnUnconfined` does, and `TestNoProductionCallerSpawnsUnconfined` fails if any non-test file outside `shim/client.go`, `shim/server.go` and `runtime/client.go` names it (`runtime.SpawnRequest.unconfined`, the only route to it, is unexported). `TestShimRefusesWithoutJail` checks the refusal. Old shims (started by earlier workers) are untouched processes and keep their old behaviour: that is the legacy case below.

**Legacy sandboxes (provisional).** `Attach`, `Stop`, `KillStale` and `Handle.read` still handle a sandbox without `jail.json` (old shim, `Pdeathsig` ties the VM to it). Remove those branches once no VM from before the jailer runs on the fleet.

## Invariants

- **The VM's cgroup, not Pdeathsig, is what ties a jailed VM to its shim's lifetime.** The kernel clears `Pdeathsig` when the jailer changes UID/GID (prctl(2)): killing the shim leaves Firecracker running, adopted by init. So everything that used to count on "killing the shim kills the VM" kills the cgroup (`Jail.KillCgroup`): `Handle.Stop` (fallback and final check: it returns only once the cgroup is empty), `Handle.read` (shim died while the worker watched), `KillStale`, the shim itself on a signal and after Firecracker's exit. `Pdeathsig` (set on a `LockOSThread`ed goroutine, since it follows the forking *thread*) is still set: it covers the instants before the jailer drops privileges.
- The jailer is started with `CLONE_NEWPID|CLONE_NEWNET` (not `--new-pid-ns`/`--daemonize`, which fork and make the shim believe the VM died): it is PID 1 of the new namespace, then execs Firecracker, same PID, still the shim's child.
- A jail is rebuilt from scratch before every spawn (the jailer fails on a used one): see `runtime.Client.Spawn`.
- The shim is never given Pdeathsig: it must outlive the worker.
- `Attach` and `KillStale` check `/proc/<pid>/cmdline` (`fire2-shim ... -dir <dir>`): a recycled PID is never mistaken for a shim.
- Standard library + `x/sys` only (and `cmd/fire2-shim` also links `internal/logging`, itself standard library only). This is the process that must never crash: `cmd/fire2-shim/main_test.go` runs `go list -deps` and fails on any other package, so importing `internal/app` for its logger, which dragged River, pgx, chi, gRPC and the orchestrator into every shim, cannot come back unnoticed.

## Tests

The test binary doubles as the shim and as a fake Firecracker (`FIRE2_SHIM_TEST_HELPER=1`, role picked from argv), so the real process tree, signals and Pdeathsig are exercised without root or KVM. `jail_test.go` covers the jailer side without root: command line, paths, `jail.json`, `cgroup.kill` and its fallback (a fake cgroup directory), and a `Handle` that kills the cgroup when its shim dies. The jailer itself (namespaces, cgroup, real VM) is covered by `sandboxmgr`'s `jailer_e2e` tests. The fake writes `fc.pid` atomically and `fcPid` waits for a valid PID: an empty read is PID 0, which every liveness check takes for "gone". Race-prone paths (the dropped connection, `Attach` after the exit) have deterministic tests (`TestWaitFallsBackToTheExitFile`, `TestAttachRefusesAShimWhoseVMExited`); under CPU load, check the lot with `go test -count=40` while `nproc` busy loops run. Same trick in `internal/packages/runtime` for the worker-side end-to-end test (`TestVMSurvivesTheWorker`).
