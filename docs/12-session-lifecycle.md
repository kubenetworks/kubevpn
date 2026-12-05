# Context Lifecycle & SessionLifecycle Design

## Overview

KubeVPN daemon actions (Connect, Sync) use `context.Context` to manage the lifecycle of SSH tunnels and VPN connections. The `SessionLifecycle` struct centralizes the session context + teardown, replacing the previous ad-hoc pattern of scattered `ctx/cancel` calls. `SessionLifecycle.Teardown` cancels context and detaches the logger; it is not a join barrier. The separate `SessionBase`/`SyncOptions` rollback registry and `network.Runtime.Stop` own resource cleanup and joined shutdown. Daemon actions keep kubeconfig in memory, with no temp kubeconfig file to remove (see [15-ssh-architecture.md](15-ssh-architecture.md)).

## Why Not `resp.Context()`?

Daemon sessions are **long-lived state** that outlive the initial gRPC call:

```go
// WRONG — kills the VPN when the CLI process exits:
ctx, cancel := context.WithCancel(resp.Context())

// CORRECT — VPN survives CLI disconnect:
session := NewSessionLifecycle(logger)  // uses context.Background()
```

The user runs `kubevpn connect`, the CLI prints "Connected" and exits. The tunnel stays alive. `resp.Context()` would kill it on exit. Instead, `ListenCancel(resp, session.Cancel)` provides **opt-in cancellation** — the client can send a Cancel message to explicitly tear down, but a normal exit doesn't.

## SessionLifecycle

```go
// pkg/daemon/action/lifecycle.go

type SessionLifecycle struct {
    Ctx    context.Context      // session lifecycle — cancel to tear down everything
    Cancel context.CancelFunc   // explicit cancel (e.g., duplicate connection, client cancel)
}
```

### API

| Method | Purpose |
|--------|---------|
| `NewSessionLifecycle(logger)` | Creates session with `context.Background()` + attached logger |
| `session.Ctx` | Use as the parent context for all session operations |
| `session.Cancel` | Cancel the context (triggers SSH tunnel close, port-forward stop, etc.) |
| `session.Teardown()` | Cancel the context + detach logger. **Idempotent.** Wired into each connection's rollback list. |

### Properties

- **Idempotent**: `Teardown()` can be called multiple times safely (context cancel + logger detach are both idempotent)
- **Context outlives the RPC**: `Ctx` derives from `context.Background()`, so a CLI exit does not tear the session down
- **Automatic logger detach**: `Teardown()` calls `plog.WithoutLogger()` so post-teardown logs fall back to the default logger

## The Three Session Scopes

### 1. Connect — Sudo Daemon (Data Plane)

Kubeconfig is built in-process from bytes (`util.InitFactoryByBytes`), without a temp file.
The root daemon can also own SSH **data-plane** forwarding to the manager ClusterIP;
this is separate from the user daemon's SSH API-server tunnel.

```
session := NewSessionLifecycle(logger)

ds.AddRollbackFunc(session.Teardown)          ← teardown on disconnect
go grpcutil.ListenCancel(resp, session.Cancel)    ← client cancel → session cancel

ds.InitClient(InitFactoryByBytes(req.KubeconfigBytes, ns))  ← Factory from bytes, no file
ds.DoConnect(session.Ctx)                     ← DataSession, root daemon
    └── ds.ctx = WithCancel(session.Ctx)      ← internal lifecycle
           └── network.Runtime.Start(ds.ctx)
                  ├── transport supervisor (SSH or port-forward generation)
                  ├── TUN + current-generation heartbeat readiness (60s startup budget)
                  └── network monitor, routes and DNS

Teardown: cancellation requests shutdown; network.Runtime.Stop joins owned workers/resources
```

### 2. Connect — User Daemon (Control Plane + SSH)

SSH tunnel to bastion host, then forwards to sudo daemon. The kubeconfig stays in
memory as bytes throughout — no temp file, no bytes→file→bytes round-trip.

```
session := NewSessionLifecycle(logger)

connect.AddRollbackFunc(session.Teardown)          ← teardown on disconnect

resolvedBytes = resolveKubeconfigBytes(session.Ctx, SshJump, ...)  ← SSH tunnel, returns bytes
    └── ssh.SshJumpBytes(session.Ctx, ...)         ← rewritten bytes, NO file
           └── PortMapUntil(session.Ctx, ...)
                  └── go func() { <-session.Ctx.Done(); close tunnel }

connect.InitClient(InitFactoryByBytes(resolvedBytes, ns))   ← Factory from bytes
detectAndSetManagerNamespace(session.Ctx, ...)
connect.InitDHCP(session.Ctx)
forwardConnectToSudo(session.Ctx, ..., resolvedBytes, ...)  ← forwards bytes directly
    ├── req.KubeconfigBytes = string(resolvedBytes)         ← no os.ReadFile round-trip
    ├── req.OwnerID = connect.OwnerID
    └── cli.Connect(ctx)                           ← to sudo daemon

Teardown: session.Cancel() → SSH tunnel closes
```

### 3. Sync

SSH tunnel for kubeconfig (bytes only), independent VPN connection.

```
session := NewSessionLifecycle(logger)

options.AddRollbackFunc(session.Teardown)

cli.Connect(context.Background())                  ← independent! survives sync
resolvedBytes = resolveKubeconfigBytes(session.Ctx, ...)   ← SSH tunnel, no file
options.SetContext(session.Ctx)
options.DoSync(session.Ctx, ...)

Teardown (on error): session.Cancel() → SSH closes, BUT VPN stays alive
    (because cli.Connect used Background, not session.Ctx)
```

**Key design**: `cli.Connect(context.Background())` is intentional — the VPN connection must survive sync failure so the user can retry without reconnecting.

## Registry Lock Boundary

`daemon/action.connectionRegistry` owns ordered membership and the selected ID,
not resource lifetime. Removal publishes the new membership/selection atomically,
then callers sort and clean up detached sessions without holding its mutex.
`ConnectionList` and `Status` likewise copy membership before peer-daemon RPC or
session status reads. `connectMu` still serializes connect decisions through joined
cleanup and replacement publication. Retirement by instance cannot erase a newer
session sharing the same ConnectionID. These boundaries do not merge
`SessionLifecycle` logging/context teardown with the handler rollback registry.
A separate Server-level `selectionMu` serializes Store selection persistence plus exact-instance
runtime selection with graph finalization (`registry.removeByID` plus deterministic replacement
selection). ConnectionUse, reconnect, new connection publication, startup restore, and replacement
selection all use the shared `selectConnection` helper. New connection setup first publishes
membership with `selectCurrent=false`, completes graph Ensure, then selects outside the Manager lock;
Proxy performs no redundant selection write. Adapter side effects and peer-daemon RPCs run outside
this gate. If the user Store cannot open, quit still enumerates and independently cleans every
runtime connection; successful runtime-only removals use the same gate, while failed cleanup
handles remain registered.

The lifecycle Manager has no global operation lock. Ordinary child Ensure/Observe operations hold
their Connection's read admission and then one ResourceKey lock; EnsureGraph also holds its graph
root lock, allowing different Connections and independent session graphs to run concurrently. After
admission and key acquisition, the complete persisted Owner chain is checked from one fresh Store
snapshot; any Deleting, CleanupPending, or Removed ancestor rejects the child with
`ErrParentDeleting`, even when a fresh Manager has no in-memory gate history.
Disconnect, quit, and Connection replacement close new child admission before joining started
readers. Connection deletion also publishes Deleting before waiting on the root ResourceKey, joins
admitted readers before acquiring that root key, then holds exclusive admission and the graph root
through cleanup. Store updates
are never held across Adapter/RPC/Kubernetes calls. Creating and adapter-result writebacks compare
the expected Revision and return `ErrResourceConflict` rather than overwriting newer state. Recover
re-reads every record immediately before dispatch, and ObserveOnly observation failures retain the
Active graph while persisting Unhealthy/LastError.

## Persistent lifecycle boundary

Session cancellation is not the resource database. The user daemon persists the Connection graph,
all per-source SyncSessions, CurrentConnectionID, ObjectRefs, and CleanupPending errors in Store v2;
root never opens that Store. Restart replays Connection RequestRaw, restores exact selection and sync
deletion ownership, observes recovered sync graphs as Active/Unhealthy without starting Syncthing,
and retries pending cleanup without a second control Cleanup call. Legacy DB files are migration
input only and are not rewritten during ordinary teardown. See
[57-resource-lifecycle.md](57-resource-lifecycle.md).

## Cleanup Two-Path Design

Cleanup dispatches by type identity — no flag or nil-check needed:

- **`ConnectOptions.Cleanup()`** is always the control-plane path (user daemon). It calls
  `cleanupControlPlane` directly.
- **`DataSession.Cleanup()`** is always the data-plane path (root daemon). It calls
  `cleanupDataPlane` directly.

User-daemon disconnect does not call either Cleanup directly. `lifecycle.Manager.Delete(Connection)`
orders child teardown before `RootDataPlane.Delete`; `ConnectionAdapter.Delete` invokes the real
`ConnectOptions.Cleanup` only when all owned children have converged. The root RPC still invokes
`DataSession.Cleanup` directly and never opens the user Store. Failed cleanup retains its runtime
session and Store record for retry; successful graph deletion drops registry references without a
second Cleanup call.

Both delegate common mechanics (mutex gate, ConfigMapStore stop, 10 s timeout) to
`SessionBase.cleanup`. Cleanup uses a `cleanupMu sync.Mutex` + `cleanedUp bool` (not `sync.Once`)
so that failed cleanups can be retried on the next call. The rollback registry lives in the
embedded `rollbackList` (`pkg/handler/rollback.go`, shared by `SessionBase` and `SyncOptions`);
its internal `mu sync.Mutex` guards `AddRollbackFunc`/`getRollbackFuncs` against concurrent use.

```
ConnectOptions.Cleanup() — user daemon (ControlSession), ALWAYS control-plane:
    1. Delete CNI pod/job
    2. Leave all proxy resources (LeaveAllProxyResources)
    3. Execute rollback funcs → session.Teardown()
        → cancels session context (closes SSH tunnel, port-forwards)
        → detaches logger
       (no temp kubeconfig files to remove — kubeconfig stays in memory as bytes)
    Note: TUN IP is NOT explicitly released — DHCP lease expiry handles reclaim

DataSession.Cleanup() — root daemon, ALWAYS data-plane:
    1. Execute rollback funcs
    2. nm.Stop() → reject new workers/events, cancel parent context
    3. Retire/join active transport; wait startupDone, then join TUN handlers/workers
    4. Clear DNS/state after joins
```

`Stop` is idempotent and serializes worker admission with shutdown. Each generation owns
joinable SSH/port-forward handles plus pending and returned data/xDS connections; late dials
cannot publish after retirement. `generation.mu` protects `retired/conns` and serializes
`dials.Add` against retirement, with lock order `applyMu → supervisor.mu → generation.mu`;
actual Dial/TLS/Close/Stop and watcher effects run outside metadata locks. The supervisor's
serial loop is the only normal prepare/publish/retire/retry owner; `generationHealth` only
evaluates evidence, and its timers are stopped on return. TUN serving routines join before
their final queue drain. Terminal transport errors cancel the manager; `DataSession` observes
cancellation outside the supervisor and runs cleanup, avoiding a supervisor self-join.

## Server Shutdown and Stack Ownership

This increment leaves the root-client `network.Runtime` completion path unchanged:
`tunCompletionHandler` cancels the manager when its TUN handler returns, and the external
owner performs joined cleanup. `SessionLifecycle.Teardown` remains cancellation plus
logger detach, not a join barrier.

For the traffic-manager **server role**, `TunHandler` implements `FatalOnReturn() == true`
(no forwarder). Its return is terminal for `endpoint.Serve` (delegated by `handler.Run`), even if the TUN listener remains
blocked in `Accept`. `Run` cancels its context, closes listeners, joins accept loops, closes
accepted connections outside its bookkeeping mutex, and joins their handlers before
returning. An ordinary accepted TCP handler returning on EOF is **not** server-fatal.

Server shutdown has explicit ownership boundaries:

- Server device sends to `tunInbound`/`tunOutbound` select on cancellation. The private
  `tunBridge.send` transfers a packet reference on success and leaves it with the caller
  on failure. `tunBridge.stop` signals shutdown, joins in-flight admissions, then drains
  without closing the data channel. `deviceSession` owns cancel → device Close → routine
  join → transport/device final drain.
- `bufferedTCP` closes its transport on stop, including an idle or pre-canceled writer.
  Its stop callback removes routes, and registration rejects closed writers. Admission
  is joined before the writer's final drain; its `done` signals admission stop, not a
  general goroutine join. Route metadata locks are not held during socket Close or I/O.
- Per-client gvisor `clientStack.done` closes after **both** the owned output loop and
  stack destruction finish. Grace expiry validates stack identity, epoch, and absence of
  a current data route under `routeTable.mu` then `peerRegistry.mu`; late callbacks cannot delete a
  restored/replacement stack. A control-before-data stack gets one bounded grace interval,
  not an interval refreshed by probes; data registration cancels it. This is not a claim
  that all foreign-library goroutines are joined (see [48](48-shared-server-gvisor-stack.md)).
- `wire.Conn` serializes reads and writes separately; cancellation/Close unblocks
  active I/O by closing the transport without acquiring those I/O mutexes.
  `relayUDPOverTCP` cancels and closes both TCP and UDP endpoints on cancellation or first
  copy completion, then joins both copy workers before returning. This contract is for
  that owned relay, not every gvisor forwarder or library goroutine.

## Before & After

### Before (ad-hoc)

```go
sshCtx, sshCancel := context.WithCancel(context.Background())
sshCtx = plog.WithLogger(sshCtx, logger)
defer plog.WithoutLogger(sshCtx)

connect.AddRollbackFunc(func() error {
    sshCancel()
    _ = os.Remove(file)
    return nil
})

defer func() {
    if err != nil {
        connect.Cleanup(...)
        sshCancel()
    }
}()
```

**Problems:**
- `sshCtx` naming misleading when no SSH is involved
- `sshCancel()` scattered in 5+ locations
- `defer plog.WithoutLogger` easy to forget
- `os.Remove(file)` manual and inconsistent
- Not thread-safe, not idempotent

### After (SessionLifecycle)

```go
session := NewSessionLifecycle(logger)
connect.AddRollbackFunc(func() error {
    session.Teardown()
    return nil
})

defer func() {
    if err != nil {
        connect.Cleanup(...)
        session.Cancel()
    }
}()
```

**Improvements:**
- `session.Ctx` — one clear name regardless of SSH or not
- `session.Teardown()` — single call cancels the context + detaches the logger (idempotent)
- Logger detach automatic
- No temp kubeconfig file to remove (kubeconfig stays in memory as bytes)

## Source Files

| File | Purpose |
|------|---------|
| `pkg/daemon/action/lifecycle.go` | `SessionLifecycle` struct + `NewSessionLifecycle`, `Teardown` |
| `pkg/daemon/action/lifecycle_test.go` | new, cancel, teardown idempotent |
| `pkg/daemon/action/connect.go` | Uses `SessionLifecycle` in `Connect` and `redirectConnectToSudoDaemon` |
| `pkg/daemon/action/sync.go` | Uses `SessionLifecycle` in `Sync` |
