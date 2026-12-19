# Status Automatic Daemon Recovery Design

## Problem

After an unexpected macOS restart, KubeVPN processes and the TUN device are gone,
but the user-owned lifecycle Store still contains the connections that should be
recreated. The current `status` command deliberately uses read-only acquisition:
it does not start either daemon and falls back to an offline Store snapshot. That
is safe for automation, but it leaves users without a practical recovery path:
they must know to start the user daemon and the sudo daemon separately.

The desired behavior is that `kubevpn status` itself starts both daemons and does
not print its normal result until persisted connection recovery has finished.
This is an explicit, user-approved exception to the repository's normal `cmd/`
freeze. The exception applies only to `status` startup and its startup/recovery
error behavior. Successful Status RPC output formats remain unchanged, and
`connection list` remains read-only.

## Existing behavior and constraints

- `daemon.StartupDaemon` starts the user daemon before the sudo daemon.
- `SvrOption.Start` launches `RestoreAndReconcile` asynchronously on the user
  daemon. Recovery replays the validated Store, restores the selected connection,
  route and sync state, then reconciles root sessions.
- Replay waits for both daemon clients, so starting the user daemon first does
  not prevent later recovery once the sudo daemon is available.
- A successful process/PID/socket startup does not imply replay has completed.
  Returning from `StartupDaemon` and immediately querying Status would race the
  asynchronous replay and could produce an empty or `daemon-not-running` result.
- Existing gRPC health checks already use the standard gRPC health protocol. No
  protobuf or generated-file change is needed to add a named health service.
- Existing `cmd/` commands are frozen except for this explicitly approved
  `status` exception. No other command behavior, flags or output may change.

## Decision

`status` will start both daemons and wait for a dedicated recovery-health signal
before calling the normal Status RPC. The signal reports completion of the
recovery attempt, not a guarantee that every recovered connection is healthy.

### Rejected alternatives

1. **Only restore the old `StartupDaemon` pre-run hook.** This is small but races
   asynchronous replay, so the first status result can still be empty or stale.
2. **Poll Status until it looks recovered.** An empty Store and a not-yet-replayed
   Store are indistinguishable. Presence of a connection is not a valid readiness
   condition, and an arbitrary sleep is not deterministic.
3. **Add a recovery subcommand instead.** The user explicitly selected automatic
   startup by `status` for this exception.

## Architecture

### Recovery health service

The user daemon registers the standard gRPC health service name
`kubevpn.recovery` as `NOT_SERVING` during startup. After the complete
`RestoreAndReconcile` call returns, the daemon marks that name `SERVING`.

The sudo daemon does not register this service. The name is intentionally not an
empty service name: existing daemon health/version acquisition remains unchanged.

`SERVING` means that the recovery attempt has ended. Individual replay or
connection failures remain visible through the normal Status response and its
existing error fields. A stuck recovery that never returns leaves the service
`NOT_SERVING`.

### Client wait helper

`pkg/daemon` gains a `WaitForRecovery(ctx)` helper. It uses the standard gRPC
health client over the existing user-daemon Unix socket and checks
`kubevpn.recovery` every 50 milliseconds.

- Return `nil` only after the service reports `SERVING`.
- Retry `NOT_SERVING`, `Unavailable`, and service-not-found responses while the
  daemon is starting or an older process is being replaced.
- Stop on context cancellation and on a 60-second recovery-wait deadline,
  whichever comes first.
- Return a descriptive timeout/health error without deleting sockets, PID files,
  the Store, routes, or any recovered state.

The helper is internal to daemon startup orchestration, not a new RPC and not a
new CLI command. Existing daemon version negotiation still handles outdated
processes.

### Status command flow

The `status` pre-run path becomes:

1. Install the normal client logger.
2. Call `daemon.StartupDaemon`, which starts the user daemon and then the sudo
   daemon.
3. Call `daemon.WaitForRecovery` so replay cannot race the query.
4. Acquire the normal daemon client with `daemon.GetClient(false)` and invoke the
   existing Status RPC.
5. Render the existing table, wide, JSON, or YAML representation.

The offline Store fallback remains available to `connection list`, which stays
read-only. `status` no longer uses that fallback after an automatic startup
failure: returning a startup/recovery error is clearer than presenting stale
offline data as if automatic recovery had succeeded.

Successful Status RPC output does not change. Only automatic startup and errors
before a successful query change under this exception.

## Failure handling

- **User daemon startup failure:** return immediately; do not query the offline
  Store and do not remove persisted state.
- **Sudo daemon startup failure:** return immediately with the existing daemon
  role and diagnostic log paths; replay may remain pending, but no destructive
  cleanup is performed.
- **Recovery timeout or cancellation:** return a clear recovery-wait error. A
  timeout is not evidence that a daemon process died and must not trigger a kill.
- **Replayed connection failure:** recovery may finish with unhealthy sessions.
  Display their existing lifecycle/health/LastError fields rather than flattening
  them into a generic startup failure.
- **Version mismatch:** retain the existing negotiated daemon replacement path;
  do not add a second version policy.
- **Empty Store:** replay finishes normally and the recovery service becomes
  `SERVING`; status returns the existing empty response.

## Test plan

### Integration tests

Wire real daemon startup, health checks and Store replay together, using isolated
HOME directories and existing fake root/control peers rather than a live cluster:

1. Start with a persisted Store and no daemon processes. Invoke the status startup
   path and verify both daemon processes start, recovery health becomes ready,
   and the persisted connection is replayed before Status returns.
2. Verify the recovery health service is `NOT_SERVING` while a test-controlled
   replay is blocked and becomes `SERVING` only after replay returns.
3. Verify an empty Store completes recovery without waiting for any connection to
   appear.
4. Verify sudo-daemon health does not expose the recovery service.
5. Verify startup failure prevents Status RPC/output and leaves the Store intact.
6. Verify a blocked replay reaches the bounded wait error and is canceled by the
   caller's context.
7. Verify `connection list` remains read-only and does not create daemon files or
   processes.

### Command tests

Use injectable startup/wait/client seams to assert exact call order:
`StartupDaemon` → `WaitForRecovery` → Status RPC → rendering. Test startup error,
wait error, empty response, and all existing output formats. Update the previous
status read-only expectations while preserving tests that cover `connection list`.

### Verification and real smoke

Run the required verification loop before every commit:

```sh
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Also run the affected `cmd/kubevpn/cmds` and `pkg/daemon` tests. Perform an
isolated restart smoke with no active daemon processes and a retained Store;
verify `status` performs the full automatic recovery without changing the host's
existing VPN connection. Do not restart or disconnect the host's active VPN for
this test.

## Documentation updates

- `CLAUDE.md` and `AGENTS.md`: record the narrow `status` exception to the `cmd/`
  freeze. Existing exceptions for new subcommands and the `server.go` rename
  remain unchanged.
- `docs/35-daemon-bootstrap.md`: document automatic status startup, the named
  recovery health service, readiness semantics, timeout, and the distinction
  between process health and completed replay.
- Other command and lifecycle documents: update any statement that currently
  says `status` is read-only, without changing `connection list` semantics.

## Non-goals

- No new recovery subcommand or new user-facing flags.
- No protobuf or generated-file edits.
- No change to `connection list`, `disconnect`, `connect`, or daemon cleanup.
- No manual deletion of stale sockets, PID files, Store data, TUN routes, or
  cluster resources as part of status startup.
- No claim that recovery-health readiness guarantees healthy cluster traffic.
