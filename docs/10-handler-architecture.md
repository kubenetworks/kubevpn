# Handler Package Architecture

## Overview

`pkg/handler` owns control/data session orchestration and the options consumed by the frozen CLI. Domain mechanisms and their resources live in dedicated components:

```
Session orchestration (control and data remain separate)
├── DataSession → network.Runtime      — transports, TUN, addresses, routes and DNS
├── ConnectOptions → cluster/manager   — traffic manager deployment and upgrade
├── ProxyController → xds             — node-agent attachment and sync-route lifecycle
├── SyncOptions → internal/syncworkload — clone and local Syncthing lifecycle
├── ConfigMapStore                     — session-owned cache and live writes
└── K8sClient                          — Kubernetes access (embedded)
```

## Session Membership, Status and Persistence (Stage 4)

`daemon/action.Server` is defined in `server.go` and explicitly owns a
`connectionRegistry` (`registry.go`). The registry owns its mutex, ordered session
list and selected ID. Snapshots clone the slice; ID lookup returns the first match,
ID removal removes every duplicate and atomically reselects the first remaining
session when necessary. Instance removal compares identity, so delayed retirement
cannot remove a same-ID replacement. Setup, cleanup, status rendering and peer RPC
run outside the registry lock; `connectMu` still spans connect decision through
publication.

`handler.Connection` exposes shared identity/lifecycle, value status and detached
sync-session collection reads. `GetClusterName` replaces factory access by status
consumers; `StatusSnapshot` returns cached Envoy text and deterministically ordered,
deep-copied sync presentation fields, never a Kubernetes client, informer or
`SyncOptions`. `DataPlane` owns initialization, rollback registration and networking
operations; `ProxyController` owns proxy/sync operations and the pod/cache-refresh
capabilities those operations consume. Concrete control and sync types retain
CLI-facing Kubernetes initialization/accessors. Control `Context()` still returns nil
when no runtime context exists. No root proxy/sync stubs are needed.

Persistence serializes `connectionRecord` and dedicated `syncRecord`/`routeRecord`
values, not runtime session types. Explicit mapping retains the existing JSON
names, null/omitempty behavior, original request bytes, OwnerID, SOCKS, route and
sync configuration. Legacy `Sync` remains available to migration, and sorted
`SyncSessions` records preserve every active session ID and detached configuration.
Only concrete control sessions are persisted. Replay still replays `RequestRaw`
through Connect and overrides its OwnerID with the stored nonempty owner. It then
converts historical `Sync` sources to deterministic per-source metadata and reattaches
all old/new session metadata so the next offload cannot erase it, without starting
Syncthing, initializing sync Kubernetes clients, or recovering runtime workers.
Ambiguous source/session ownership fails before metadata publication or automatic
offload. Lifecycle migration retains single-source explicit IDs and splits identified
multi-source groups with `StableID(explicitSessionID, source)` for every session,
clone, and route key. SessionLifecycle remains logging-context teardown; handler
rollback and ConfigMapStore remain session-owned.

## Session Types — C2-A Split

After the C2-A refactoring, two distinct session types implement the `Connection` interface:

```
SessionBase (shared base)
├── K8sClient              — embedded: clientset, restclient, config, factory
├── rollbackMu             — rollback list lifecycle
├── rollbackFuncList
├── cleanupMu / cleanedUp  — idempotent cleanup gate
└── configMapStore *ConfigMapStore  — lazily initialized

ConnectOptions (= ControlSession)     DataSession
├── SessionBase (embedded)            ├── SessionBase (embedded)
├── ManagerNamespace     string       ├── ManagerNamespace     string
├── WorkloadNamespace    string       ├── WorkloadNamespace    string
├── ExtraRouteInfo                    ├── ExtraRouteInfo
├── OriginKubeconfigPath string       ├── OriginKubeconfigPath string
├── Image                string       ├── Image                string
├── ImagePullSecretName  string       ├── ImagePullSecretName  string
├── OwnerID              string       ├── OwnerID              string
├── ConnectionID         string       ├── ConnectionID         string
├── RequestRaw           []byte       ├── Lock  *sync.Mutex
├── SshHosts             []net.IP     ├── ReservedTunIPs func() []net.IP
├── syncMu + SyncSessions             ├── ctx    context.Context    (set at start of DoConnect)
└── ProxyController role             ├── cancel context.CancelFunc
                                      ├── nm     *network.Runtime
                                      └── DataPlane role
```

`ControlSession = ConnectOptions` is a type alias for semantic clarity. Both names compile identically.

### Dual-Daemon Session Roles

| | User Daemon (ConnectOptions/ControlSession) | Root Daemon (DataSession) |
|---|---|---|
| Entry point | `redirectConnectToSudoDaemon` | `Connect` → `ds.DoConnect` |
| IP acquisition | queries sudo daemon via `getSudoTunIPs` | `network.Runtime.rentIP` (in startTUN) |
| Sub-managers | configMapStore | nm (*network.Runtime), configMapStore |
| Cleanup path | always `cleanupControlPlane` | always `cleanupDataPlane` |
| Persistence | ✅ OffloadToConfig (json tags) | ❌ never persisted |

### IP Allocation Flow

```
User Daemon:
  CreateOutboundPod → UpgradeDeploy
  → req.OwnerID = connect.OwnerID
  → cli.Connect(ctx) → forwards to Root Daemon

Root Daemon:
  connect.OwnerID = req.OwnerID
  DoConnect → network.Runtime.Start()
    → startTUN → rentIP(OwnerID, ExcludeIPs)
      → gRPC GetTunIP(ownerID) → TunConfigServer DHCP rent (via rentIP)
      → 198.18.0.5/32
    → create TUN device
  → StartIPWatcher(ctx)
    → WatchTunIP(ownerID) stream
    → IP change → ChangeTunIP()

User Daemon (when IP is needed):
  ips := svr.getSudoTunIPs(ctx)         // query sudo daemon Status
  v4, v6 := resolveTunIP(connect, ips)  // match by ConnectionID
```

**IP is entirely managed by the Root Daemon's network.Runtime.** The User Daemon no longer holds `LocalTunIPv4/v6`.

## network.Runtime — Full Networking Lifecycle

Networking lives in `pkg/network`, not `pkg/handler`. `DataSession.nm` holds
`*network.Runtime`, constructed with `network.New(network.Config)`. There is no
handler alias. `DoConnect` explicitly copies `ExtraRouteInfo` into the independent
`network.RouteConfig`; the network package never imports handler.

```go
// pkg/network/runtime.go
type Runtime struct {
    cfg        Config
    transport  *transportSupervisor
    addresses  tunAddresses
    routeTable routeTable
    device     tunDevice
    dns        dnsState
    stopOnce   sync.Once
}
```

`transportSupervisor` owns generation publication/retirement, connections, health
checks, network monitoring, terminal errors, shared context and worker admission.
It has no Runtime pointer: its cross-component dependencies are route addition,
stale-route repair and a read-only route snapshot callback. Runtime coordinates
address/route/DNS transactions through the supervisor's existing `applyGeneration`
barrier. The recovery algorithm and generation cancellation semantics are unchanged.

Source ownership: `config.go`, `runtime.go`, `transport.go`, `transport_policy.go`,
`monitor.go`, `address.go`, `routes.go`, `dns.go`/`dns_helpers.go`, and `device.go`.
OS routing seams belong to `routeTable`; listener construction belongs to `tunDevice`;
monitor construction belongs to the supervisor. All seams remain private.

### Lifecycle API

| Method | Description |
|--------|-------------|
| `Start(ctx)` | Starts: port-forward → TUN → routes → DNS |
| `Stop()` | Reject new work → cancel → retire/close transports → join startup/workers → clear DNS/state |
| `Done()` / `Err()` | Observe cancellation and terminal cause without accessing private context; Stop is the join barrier |
| `ChangeTunIP(ctx, v4, v6)` | Hot-reload TUN IP (without rebuilding the network stack) |
| `StartIPWatcher(ctx)` | Background listener for TunConfigService IP change pushes |
| `TunName()` | Returns the TUN device name |

### Extra-Domain / ExternalName Resolution

`--extra-domain` entries (`AddExtraRoute`) and `ExternalName` services (the DNS
`HowToGetExternalName` callback) resolve to IPs by querying the in-cluster
kubevpn DNS forward server directly over the TUN (`resolveDomainViaClusterDNS`
in `pkg/network/dns_helpers.go`, a plain miekg/dns A/AAAA query to `<server>:53`), not by
shelling `dig` inside the sidecar pod. The forward server handles search-list
expansion and upstream forwarding, so cluster-internal names (private-link,
ExternalName) resolve correctly. `AddExtraRoute` falls back to ingress
load-balancer records when DNS yields no answer. Because nothing execs `dig`
anymore, the sidecar image no longer depends on `dnsutils`.

### IP Hot-Reload Flow

```
TunConfigService push (WatchTunIP stream)
  → network.Runtime.ChangeTunIP(newIPv4, newIPv6)
    → tun.ChangeIP(tunName, old, new)     // OS-level change (fd unchanged)
    → update Runtime address state
    → heartbeat automatically uses new IP on next tick   // re-read from OS
    → Server RouteHub automatically registers new IP     // AddRoute per packet
```

## TunConfigService — IP Configuration Hub

Runs on the Traffic Manager Pod's control-plane gRPC server (port 9002):

```protobuf
service TunConfigService {
  rpc GetTunIP(TunIPRequest) returns (TunIPResponse);      // allocate/renew
  rpc WatchTunIP(TunIPRequest) returns (stream TunIPResponse); // change push
  // No ReleaseTunIP — follows DHCP protocol, leases expire and are reclaimed automatically
}

message TunIPRequest {
  string OwnerID = 1;
  string Namespace = 2;
  repeated string ExcludeIPs = 4;  // client local interface IPs, skipped during allocation
}
```

### Conflict Avoidance — ExcludeIPs

- `rentIP` passes all local interface IPs as `ExcludeIPs` to the server
- The server calls `dhcp.RentIPExcluding(excludeIPs)`, skipping conflicting IPs in a single DHCP transaction
- Typically succeeds in one call; a lightweight retry (up to 15 attempts) handles non-atomic race conditions

### Lease Renewal Mechanism

- Each `GetTunIP` call refreshes the `LastRenew` timestamp (doubles as lease renewal)
- While a `WatchTunIP` stream is active, the server automatically refreshes `LastRenew` every `LeaseDuration/3` (~100s) (implicit renewal)
- `StartLeaseReaper` runs in the background, scanning for expired allocations every 30s (TTL = 5 min)
- Expired IPs are automatically reclaimed to the DHCP pool
- **Explicit Release is no longer needed** — after a crash, leases expire and are reclaimed automatically
- After a WatchTunIP stream disconnects, if the client no longer calls GetTunIP, the IP is reclaimed after 5 minutes

### OwnerID

| Scenario | OwnerID Value | Lifecycle |
|----------|---------------|-----------|
| Client (connect/proxy) | `uuid.New().String()[:12]` | Unique per connection |
| Node-agent tunnel | `nodeName` | Node-local tunnel and lease lifecycle |

**Why not connectionID:** connectionID = last 12 hex chars of the namespace UID, which is per-namespace. Multiple clients connecting to the same namespace would conflict.

## ProxyController — Node-agent Attachment Lifecycle

`ProxyController` owns manager-facing proxy and sync operations. There is no
client-side sidecar registry or SSH port Mapper.

| Method | Description |
|--------|-------------|
| `CreateRemoteInboundPod(...)` | Publish workload or explicit Service attachment rules |
| `CreateRemoteSyncRoutes(...)` | Publish declarative original-to-clone sync routes |
| `LeaveAllProxyResources(ctx)` | Remove all rules owned by the current connection |
| `LeaveResource(ctx, resources, ownerID)` | Remove selected workload/Service rules without mutating targets |

The manager's `AttachmentPublisher` derives per-node Virtuals and direct
listeners. Sync clone PodIPs appear only in derived rules.

## ConfigMapStore — traffic manager ConfigMap access

```go
type ConfigMapStore struct {
    clientset, managerNamespace
    informerOnce, informer, informerStop
}
```

**Lazy initialization:** Created on first access via `getConfigMapStore()`, ensuring `ManagerNamespace` has already been corrected by `detectAndSetManagerNamespace`.

**Cache-only reads (no live-API fallback):** `Get`/`GetConfigMap` read only the shared informer cache; a miss returns empty. `EnsureSynced` warms the cache once at connection establishment (bounded by `config.ConfigMapSyncTimeout`) so steady-state reads are served from memory. Writes (`Set`) still go straight to the API. See [11-configmap-informer.md](11-configmap-informer.md) for why the fallback was removed (it blocked `status` on the TCP timeout when the cluster was unreachable).

## Namespace Conventions

| Field | Meaning |
|-------|---------|
| `ManagerNamespace` / `managerNamespace` | Namespace where the traffic manager resides |
| `WorkloadNamespace` / `workloadNamespace` | User workload namespace |
| RPC `req.Namespace` | Always the workload namespace |
| RPC `req.ManagerNamespace` | Always the manager namespace |

## Dependency Rules

```
pkg/daemon/action  → pkg/handler (via Connection interface)
pkg/daemon/grpcutil → pkg/daemon/rpc
pkg/handler        → pkg/config, pkg/util, pkg/endpoint, pkg/inject, pkg/dns, pkg/tun
pkg/handler        → pkg/daemon/rpc (gRPC client only: TunConfigService)
pkg/ssh            → pkg/config, pkg/util (no dependency on daemon/rpc)
pkg/util           → pkg/config (no dependency on upper-layer packages)
pkg/xds   → pkg/dhcp, pkg/daemon/rpc (server-side DHCP + TunConfigService)
```

**Client side no longer depends on pkg/dhcp** — IP allocation is entirely managed by the server-side TunConfigService.

**Known reverse dependency:** `pkg/handler` imports `pkg/daemon/rpc` (gRPC client for TunConfigService). A medium-term improvement is to define an `IPAllocator` interface in `pkg/handler` and inject the implementation from the daemon layer.

## Completed Refactoring

- **C1: Connection interface migration** (DONE): the ordered registry stores
  `handler.Connects` (`[]Connection`), not concrete control sessions. Network-specific
  accessors belong to `DataPlane`; status consumes identity and value snapshots.
  Persistence explicitly maps concrete control-session configuration to disk DTOs.
- **C2-A: Full type split** (DONE): The dual-role `ConnectOptions` god struct was split into two
  types by role. An interim step (`dataPlaneState` pointer + `isDataPlane` bool) was explored and
  then superseded by the full split: `ConnectOptions` (= `ControlSession`, user daemon) and
  `DataSession` (root daemon). Both implement `Connection` and embed `SessionBase`. Cleanup routes
  by type identity — no nil-check or flag needed. `DoConnect` exists only on `DataSession`.
  All interim types (`dataPlaneState`, `isDataPlane`) are gone.
- **Stage 4: Registry and session boundary** (DONE): explicit registry ownership,
  disk-only connection/sync records, and role-specific capabilities replace shared
  Kubernetes/cache/sync access and wrong-plane stubs.

## File Layout

```
pkg/handler/
├── session_base.go       SessionBase (shared base for ConnectOptions + DataSession)
├── connect.go            ConnectOptions (ControlSession) — control-plane methods + value status
├── control_session.go    type ControlSession = ConnectOptions (alias)
├── data_session.go       DataSession — data-plane methods, DoConnect, cleanupDataPlane
├── connection.go         Connection interface + compile-time assertions for both types
├── rollback.go           rollbackList — mutex-guarded rollback registry (embedded by SessionBase + SyncOptions)
├── cleaner.go            ConnectOptions.Cleanup + cleanupControlPlane + executeRollbackFuncs
├── connect_tun.go        Run() delegates to endpoint.Serve
├── connect_route.go      newTickerResetHandler
├── connect_upgrade.go    upgradeDeploy
├── configmap_store.go    ConfigMapStore (EnsureSynced/Get/GetConfigMap/Set)
├── proxy.go              Workload resource identity for leave
├── inject_client.go      Manager-facing attachment and sync-route clients
├── k8s_client.go         K8sClient embedded struct
├── sync.go               SyncOptions, DoSync, route-before-clone cleanup
├── traffmgr.go           Traffic manager pod creation
├── traffmgr_resources.go K8s resource generators
├── leave.go              Proxy rule removal delegation
├── reset.go              Reset node-agent proxy state without workload mutation
├── once.go               Server-side helpers (labelNs, genTLS, getCIDR)
├── sort.go               Connects sorting
├── extraoptions.go       ExtraRouteInfo + RPC conversion
├── sshconv.go            SSH config ↔ RPC conversion
└── testing.go            Test helpers
```
