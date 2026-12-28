# Orchestration

How Fire creates a sandbox, keeps track of it and recovers when something breaks. For what happens on a worker host, see [Architecture](ARCHITECTURE.md).

## Life of a sandbox

```mermaid
stateDiagram-v2
    direction LR
    [*] --> pending
    pending --> scheduling
    scheduling --> assigned
    assigned --> starting
    starting --> running
    running --> cleanup_pending
    cleanup_pending --> stopped: deleted or expired
    cleanup_pending --> failed: failure
    stopped --> [*]
    failed --> [*]
```

A sandbox can enter `cleanup_pending` from any earlier status, not only from `running`.

1. `POST /api/sandboxes` inserts the sandbox row (`pending`) **and** enqueues its [River](https://riverqueue.com) job **in the same transaction**. A sandbox can never exist without the job that drives it, or the reverse.
2. The job moves the sandbox through the states above. Every transition is a conditional update on the expected previous status, so a retried or duplicated job cannot move a sandbox backwards.
3. The scheduler skips workers with a stale heartbeat and asks the others for their live load over gRPC. It then picks one by weighted random draw, favouring the least used.
4. The chosen worker boots the microVM, or refuses if it is already full.
5. The HTTP call starts listening for the end of the job before inserting it. It answers `201` as soon as the sandbox is running, without polling.

## When creation fails

Failures are retried with exponential backoff: 5 attempts, about 60 seconds in the worst case. When they are used up, a cleanup job tears the VM down and marks the sandbox `failed`.

`DELETE` uses the same cleanup path and ends in `stopped`.

## When a worker fails

Workers send heartbeats to the orchestrator over gRPC, with the list of the sandboxes they host.

| What happens | What Fire does |
|---|---|
| A worker stops sending heartbeats | It is marked inactive and receives no new sandboxes. It comes back with its next heartbeat |
| A worker stays inactive for 2 minutes | Its sandboxes are failed and cleaned up |
| A worker sends heartbeats without listing a sandbox it should host | That sandbox is failed after 15 seconds |
| A worker process crashes or restarts | Its VMs keep running. The new process takes them back before its first heartbeat |
| A worker starts and finds leftovers it cannot take back | It removes them: processes, jails, volumes and directories |
| The database no longer knows a worker, for example after restoring a backup | The worker is told, and registers again by itself |
| The orchestrator or the database is down for less than 2 minutes | No sandbox is lost. Liveness is measured on the workers' heartbeats, not on the orchestrator's uptime |

The delays are [configurable](configuration.md#orchestrator).

Workers have no database credentials: everything they report goes through the orchestrator.

[State divergence](state-divergence.md) (in French) lists the failure scenarios covered by the test suite.
