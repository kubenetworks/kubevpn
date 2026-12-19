# Unified Resource Lifecycle

## 1. Purpose and boundaries

KubeVPN keeps its existing command surface and dual-daemon privilege split, but coordinates
persistent resources through one user-daemon lifecycle graph. The graph records intent,
ownership, dependencies, observed references, failures, and recovery policy. It does not replace
Kubernetes as the source of truth for cluster objects, the root registry as the owner of live data
planes, or the user registry as the owner of live control sessions.

The authoritative implementation is split by dependency direction:

- `pkg/lifecycle`: stable identities, graph validation/order, state transitions, admission,
  `Manager`, `Store`, and `Adapter` contracts. It has no Kubernetes or daemon-action dependency.
- `pkg/daemon/lifecyclestore`: schema-v2 snapshots, validated legacy migration, read-only snapshots,
  and the private atomic `FileStore`.
- `pkg/daemon/resourceadapter`: root RPC, sync, proxy/SOCKS, traffic-manager, and temp-file adapters.
- `pkg/daemon/action`: connection admission/publication, runtime registries, RPC orchestration,
  recovery, selection, quit, and uninstall.

Only the user daemon opens or writes the global Store. The root daemon owns real TUN/DNS/route
resources and never reads or writes that file. Ordinary connection cleanup never uninstalls the
shared traffic manager.

## 2. Resource catalog and scope

| Kind | Stable ID | Scope | Owner | Recovery |
|---|---|---|---|---|
| `Connection` | manager-namespace UID suffix (ConnectionID) | Daemon | none | `Recreate` from versioned `ConnectionPayload.RequestRaw` |
| `DataPlaneRef` | ConnectionID | Daemon | Connection | `Recreate`; actual runtime is root-owned |
| `ProxyAttachment` | connection-scoped attachment identity | Cluster | Connection | `ObserveOnly`; Kubernetes/OwnerID retain actual state |
| `ManagedSOCKS` | ConnectionID | Daemon | Connection | `Recreate`; listener conflict does not destroy a healthy VPN |
| `Route` | ConnectionID + normalized route identity | Daemon | Connection | follows data-plane recovery |
| `SyncSession` | `StableID(ConnectionID, WorkloadNamespace, canonical source)` | Daemon | Connection | `ObserveOnly`; deletion ownership survives restart |
| `SyncClone` | SyncSession ID; ObjectRef retains UID + namespace/name | Cluster | SyncSession | `ObserveOnly`; no automatic worker recreation |
| `SyncRoute` | SyncSession ID | Cluster | SyncSession | `ObserveOnly`; route references remain retryable |
| `TrafficManager` | manager namespace + fixed manager name | Cluster | **none** | shared `Recreate` dependency; explicit uninstall only |
| `TempKubeconfig` | normalized path/content identity | Daemon | user/connection references | age/reference-based reaping |
| `ProcessSession` | per-invocation UUID | Process | foreground runner | `Ephemeral`; not written to the daemon Store |

Logs and alias YAML are External: their owners remain lumberjack and the user respectively. Docker
containers without `--rm` are likewise not adopted by daemon startup. Sync cardinality is
Connection 1:N SyncSession, and each SyncSession owns exactly one source, one current clone, and one
route/worker set. A same-name source with a different UID is a conflict, not the same session, within one workload namespace. The same canonical source in different namespaces owns independent sessions and may naturally have different UIDs. The canonical `Source` string remains namespace-free. For compatibility, a Schema v2 `StableID(ConnectionID, canonical source)` record is reused only when its payload namespace and source match: pending retries keep that key/runtime/clone, active duplicates return `AlreadyExists`, and another namespace creates its own namespace-scoped key. A legacy empty `SourceUID` is unknown rather than a UID change.

## 3. Owner versus Requires

`Owner` means cascade lifetime. `Requires` means ordering and retry dependency. A shared requirement
is never deleted merely because its dependent is deleted.

```text
TrafficManager (shared, no Connection owner)
        ▲
        │ Requires
    Connection
    ├── DataPlaneRef
    ├── ManagedSOCKS (0..1)
    ├── Route[] ───────────Requires──> DataPlaneRef
    ├── ProxyAttachment[] ──Requires──> DataPlaneRef + TrafficManager
    └── SyncSession[]
        ├── SyncClone
        └── SyncRoute ──Requires──────> DataPlaneRef + TrafficManager + SyncClone
```

Creation follows requirements: manager and data plane, clone, route, then active session. Deletion
processes dependents before their owners/requirements. In particular, routes and proxy attachments
are removed while the data plane is available. If route deletion fails, its required data plane stays
available for retry. If the route is already Removed and only clone deletion fails, independent data
plane cleanup may finish. A Connection reaches Removed only after every owned child has converged.

## 4. State machine and health

```text
Absent ──> Creating ──> Active ──> Deleting ──> Removed
             │             │          │
             │             │          └─failure─> CleanupPending ──retry──> Deleting
             │             └─partial side effect───────┘
             └─partial side effect──────────────────────┘

Active/Healthy ──health observation──> Active/Unhealthy   (phase remains Active)

Creating/Delete failure with no actual ObjectRef may return to Absent.
```

Phases are `Creating`, `Active`, `Deleting`, `CleanupPending`, and `Removed`. Health is orthogonal:
`Unknown`, `Healthy`, or `Unhealthy`. A recovered sync clone with no Syncthing worker is therefore
`Active/Unhealthy`, not removed and not falsely healthy. Failed deletion retains the actual ObjectRef,
`LastError`, runtime retry handle where needed, and a CleanupPending graph root. Repeating
`disconnect` or `unsync` is the explicit cleanup retry; domain NotFound is successful idempotent
completion.

Store result writebacks compare Revision. A stale adapter result cannot overwrite newer state.
Connection deletion closes new child admission, joins admitted readers, and rejects later child
Ensure/Observe operations rather than allowing a clone to appear during teardown. Proxy injection and
Route Ensure/Delete hold that Connection read admission through both the domain RPC and Store
publication. Same-source Sync additionally holds a per-session lock across UID/Store validation,
runtime installation, graph Ensure, and public publication. Unsync uses that identical per-session
admission for fresh selection revalidation, graph deletion, and public/runtime removal; Recovery uses
it for fresh session/payload/clone reads before replacement publication. These per-session locks are
not Store locks and never wrap lifecycle Store transactions around RPC or Kubernetes calls, preserving
the Store/root lock ordering. A daemon-wide terminal gate closes new user/root Connect and Sync
mutations before Quit target enumeration and joins admitted work.

Connection publication is evidence-based: an early failure before manager/root work leaves no
Connection or child record; a manager-partial failure retains only the Connection reference; once the
root request is dispatched, the DataPlaneRef remains available for idempotent cleanup after a stream
failure. Cleanup of a live runtime with missing required Store records fails closed instead of
finalizing a no-op graph deletion.

## 5. Adapter contract

```go
type Adapter interface {
    Ensure(context.Context, *ResourceRecord) (Observation, error)
    Delete(context.Context, *ResourceRecord) error
    Observe(context.Context, *ResourceRecord) (Observation, error)
}
```

Ensure and Delete are keyed/idempotent operations. A retry adopts a matching existing object or
continues waiting; it never creates a duplicate clone/TUN/listener. Ownership mismatch is a conflict.
Delete treats NotFound as success. Observe is read-only: it cannot create, repair, delete, or persist a
fresh observation by itself.

`SyncAdapter`, `SyncCloneAdapter`, and `SyncRouteAdapter` deliberately separate worker, clone, and
route side effects. `RootDataPlane` uses the real root Disconnect RPC. `TrafficManagerAdapter` is the
explicit shared-manager deletion boundary. Proxy creation runs through its admitted Adapter.Ensure;
SOCKS listener setup stays in connection admission and atomically persists both ConnectionPayload and
ManagedSOCKS after publication. Route adapters replay normalized CIDR/device records through the root
Route RPC and remove those records through the same graph. Manager Store transactions never contain RPC,
Kubernetes, Docker, SSH, or adapter calls.

## 6. Store v2, atomicity, and migration

The on-disk snapshot contains `SchemaVersion=2`, `CurrentConnectionID`, sorted `ResourceRecord`
values, and `StoreRevision`. Versioned DomainRefs include `ConnectionPayload`, `SyncPayload`,
`SocksPayload`, and `RouteRulePayload`; arbitrary unversioned maps are not the persistence contract.

`FileStore.Update` clones and validates the complete graph under one lock, increments StoreRevision,
writes a 0600 same-directory temporary file, syncs and closes it, then atomically renames it. Invalid
Owner/Requires edges, duplicate IDs, cycles, and revision conflicts fail before publication. Readers
receive cloned snapshots. `CurrentConnectionID` is updated with runtime selection under the Server
selection gate and survives user restart; deterministic replacement selection ignores Removed graphs.
Sync source ownership during legacy migration is scoped by workload namespace as well as canonical source,
so two namespaces may retain the same canonical source without a false duplicate-identity error.

Legacy JSON is migration input only. Migration preserves RequestRaw, OwnerID, SOCKS, routes, every
identified SyncSession, and historical per-source sync mappings. Ambiguous IDs, missing RequestRaw,
null records, empty documents, and future schema versions fail closed. The legacy source is not
rewritten as a side effect of normal connect/disconnect/quit. A failed or partial restore cannot
authorize orphan deletion. The v1 backup is copied into a private same-directory temporary inode,
synced and closed, then published with atomic no-clobber hard-link semantics; a partial or different
existing backup is preserved and migration fails.

## 7. Restart, recovery, and local reaping

Startup validates/opens Store v2 first, replays non-Removed Connections through the normal user/root
connect path with their persisted OwnerID and RequestRaw, restores CurrentConnectionID, then replays
active dynamic Routes through `RestoreAndReconcile`. Route recovery resolves the current TUN device
from the owning Connection and fresh root health rather than trusting a stored name that may have
changed, and persists the refreshed device before deletion. Startup then rebuilds
sync runtime deletion ownership from DomainRefs and ObjectRefs, preserving each payload's
`(WorkloadNamespace, Source)` identity rather than merging equal canonical sources. The initial sync snapshot only
enumerates candidates; after acquiring each session's admission lock, recovery re-reads the current
session, payload, and clone, skips missing/Removed records, and publishes fresh options only when
runtime is still absent. Recovered sync clients serialize the
retained control Factory first because it carries the SSH-rewritten endpoint; original RequestRaw is
only a fallback. It does not start Syncthing. Active
sync graphs are observed and retained as Active/Unhealthy; pending graphs are retried from the session
root. Root orphan reconciliation runs only after complete authoritative recovery. Live but unhealthy
root sessions are not replaced merely because they are unhealthy; terminal canceled sessions are
joined and recreated.

The temp-file reaper runs only after successful state loading. Startup removes only stale,
unreferenced regular files; user quit forces removal of unreferenced files. Store references and live
alias ProcessSession file references protect files throughout dependency execution. Each file-backed
reference records PID and process start time; dead or PID-reused identities are reaped, active and
unverifiable identities fail closed, and ProcessSession remains outside Store. Before executing an
alias child, `ProcessSession.ApplyToCommand` atomically transfers each parent's held lock as an
inherited file descriptor (Unix) or handle (Windows `AdditionalInheritedHandles`) together with the
record's immutable PID/start identity. Unix retains the inherited open-file-description lock. Windows
`LockFileEx` ownership is process-scoped, so a child only closes the inherited handle and reaping a
dead/PID-reused parent additionally checks the Windows process tree for live descendants before
removing its record. `cmd/kubevpn/main.go` validates descriptor/file identity and
republishes the paths under the child's own identity. Held locks, live descendants, or validation errors
preserve the record and paths. Thus parent death before child
publication has no grace-period race, and the last participant Close/exit releases protection.
Platforms without inherited locks fail closed and do not publish alias references. Symlinks,
directories, and other non-regular entries are not followed or recursively removed. Root quit neither
opens the user Store nor deletes user-owned temp files.

## 8. CLI and RPC mapping

| Existing command | Lifecycle operation |
|---|---|
| `connect` | Ensure shared manager, Connection/DataPlane, optional SOCKS and routes |
| `disconnect ID` / `--all` | Delete selected/all graphs; retain and retry CleanupPending; join independent errors |
| `proxy` / `leave` | Admission creates attachments; leave removes owner-scoped proxy state |
| `reset` | Deliberate all-owner manager state reset; does not fabricate other users' local records |
| `sync` | Ensure an independent SyncSession graph per canonical source |
| `unsync` | Delete only selected source/clone sessions |
| `status` | Start both daemons and wait for `kubevpn.recovery`, then query the live user daemon; merge runtime and non-Removed Store-only phase/health/LastError; no offline Store fallback |
| `connection list` | Read-only acquisition and offline Store fallback; merge runtime and non-Removed Store-only phase/health/LastError without starting daemons or triggering recovery |
| `connection use` | Persist and publish exact-instance current selection |
| `route add/delete` | Current Connection route admission; `route search` remains local/read-only |
| `logs` | Shared LogReader; direct local read by default, no daemon autostart |
| `quit` | Close admission, clean every graph, reap unreferenced files, stop daemons, preserve failures |
| `uninstall` | Attempt target graph cleanup and independently delete the shared manager |
| `run` / `ssh` / `proxy-out` / `mcp` | Process-scoped runner; no mandatory daemon Store records |

There is no generic `resource list/get/delete` command. Status can expose `LifecyclePhase`, `Health`,
`LastError`, and resource references without changing the existing command names. Read-only local
commands (`connection list`, `logs`, and `route search`) do not start daemons or trigger replay.
`status` is the sole startup exception: its successful Status RPC and rendering remain read-only,
but startup errors and live-client acquisition errors are returned without an offline Store fallback.
`connection use` is a write operation and may start the user daemon.

## 9. Errors, exit codes, and logs

- Duplicate source: `AlreadyExists=53`.
- Identity/revision conflict: `ResourceConflict=54`.
- Partial disconnect/unsync/quit/uninstall cleanup: `CleanupFailed=92`; original causes remain joined.
- Ctrl-C remains `130`.
- A completed data-plane disconnect does not hide a failed cluster cleanup or produce blanket success.

Lifecycle logs retain connection/resource context and OperationID where available. LastError and log
messages must not contain kubeconfig documents, tokens, private keys, or complete sensitive payloads.
Logs and route search are observation commands, not recovery triggers.

## 10. Acceptance entry points

```bash
# Real Manager + FileStore + user/root gRPC + fake ConfigMap + SyncAdapter + LogReader
go test ./pkg/daemon/action -run '^TestResourceLifecycleFullStory$' -count=1 -v

# Production Server.Connect/Server.Proxy admission, reuse, injection and failure
go test ./pkg/daemon/action -run '^TestResourceLifecycleProductionConnectAndProxy$' -count=1 -v

# Integration compilation, including the real-cluster test
make ut-compile

# Real API server; explicit kubeconfig is mandatory when /data/.kube/config is absent
KUBEVPN_TEST_KUBECONFIG=/data/.kube/config \
KUBEVPN_TEST_CONTEXT=kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027 \
  go test -tags=integration ./pkg/daemon/action \
  -run '^TestResourceLifecycleClusterAcceptance$' -count=1 -v
```

The no-cluster graph story uses an established-session publication seam and covers two connections,
proxy state, two SyncSessions, a read-only Status RPC, selective unsync, user restart, Active/Unhealthy
recovery, injected clone failure, CleanupPending, retry, stable selection, quit, and readable logs.
The separate production admission test drives real `Server.Connect` and `Server.Proxy` for two
connections, manager injection, exact root-session reuse, status, and an injected manager failure;
no claim about production admission rests on the graph-story publication seam.

The cluster test uses production Connect/Sync/Disconnect/Uninstall and the real root data plane, so it
requires elevated TUN/route/DNS privileges. The parent test re-executes exactly this test in a child
process with HOME, USERPROFILE, and an isolated KUBECONFIG established before package initialization.
Before cluster or host setup, the child asserts every config-derived Store/log/temp/reference/socket/PID
path is under that isolated HOME; child skips are propagated as skips, not success. It selects and serializes one explicit CurrentContext and
uses those exact bytes for discovery, retained control requests, observed root RPC requests, sync
factories, and uninstall. Discovery uses a 30-second REST timeout (shortened to the remaining test
deadline), and API operations use the test context where supported.

A disposable host is also required. Before creating any resource, the test calls
`util.NetworkInspect("kubevpn-traffic-manager")`: only an error that names that target network and
contains a recognized network-not-found phrase allows execution; an existing network skips with a
disposable-host prerequisite error. `exec.ErrNotFound` (including a missing Docker binary),
`ErrDockerDaemonNotRunning`, unrelated NotFound text, and every unrecognized inspection failure are
rejected before absence matching because none proves the target network is absent. No existing Docker
network is ever removed by the harness itself.

After each RPC harness start (including restarts), an idempotent cleanup is registered ahead of
transport close. On any Connect/Sync/assertion failure it stops every retained sync worker, attempts
user `Disconnect(All=true)`, and always attempts root `Disconnect(All=true)` with a fresh independent
timeout. Joined cleanup errors are logged without replacing the primary test result. Successful-path
Disconnect/Uninstall results remain intact, while privileged TUN/route/DNS resources still receive the
root fallback on failure.

Four unique test-owned workload/manager namespaces yield two real ConnectionIDs and two SyncSessions.
The story covers partial unsync, clean root restart plus user restart, clone failure/retry, orphan
checks, and both managers surviving disconnect until production Uninstall. It never uses the ambient
default context and never deletes pre-existing user resources.

A skipped real-cluster test is not acceptance evidence. The main specification remains open for
real-cluster acceptance until that command actually runs against a usable cluster. The known
`TestPing` raw-socket limitation is reported separately when encountered, never counted as a pass.
