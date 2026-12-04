# RPC Method → Daemon Mapping

## Overview

Both user daemon and root daemon register the same `Server` struct with all RPC methods. The `IsSudo` flag distinguishes which daemon is running. Some RPCs run in both daemons (branching on `IsSudo`), some only make sense in one.

## Method Matrix

| RPC Method | CLI calls | Runs in | IsSudo check | Forwards to | Notes |
|---|---|---|---|---|---|
| `Connect` | user daemon | **both** | ✅ line 18,38 | user→sudo (via `redirectConnectToSudoDaemon`) | User: control plane (traffic mgr, proxy inject; also starts the managed SOCKS5 proxy when `ConnectRequest.EnableSocks`, mode per `SocksEgress`/`SocksListen`). Sudo: data plane (TUN, DHCP, DNS) |
| `Disconnect` | user daemon | **both** | ✅ | user→root through RootDataPlane adapter | User Manager deletes proxy/sync children before their required data plane; partial failure returns CleanupFailed=92 and retains retry state |
| `Proxy` | user daemon | **user only** | ❌ | user→user self-call (`Connect`), then publish node-agent attachment | Calls `GetClient(false)` to run Connect flow on itself |
| `Leave` | user daemon | **user only** | ❌ | — | Operates on the selected ConnectionID in the user registry |
| `Sync` | user daemon | **user only** | ❌ | user→user self-call (`Connect`) | Connects first, creates the Syncthing clone, then publishes clone routes |
| `Unsync` | user daemon | **user only** | ❌ | — | Removes routes before deleting sync clones on the selected ConnectionID |
| `Reset` | user daemon | **user only** | ❌ | — | Removes node-agent proxy state without changing workload specs |
| `Uninstall` | user daemon | **user only** | ❌ | — | Deletes traffic manager deployment |
| `Status` | user daemon | **both** | ✅ line 27 | user queries sudo for TUN IPs + status verdict | User: enriches with TUN IPs from sudo and reuses sudo's computed `Status` string (data-plane verdict). Sudo: computes `Status` from local TUN + heartbeat |
| `Route` | user daemon | **both** | ✅ line 17 | user→sudo (resolves TUN device, forwards) | User: finds TUN IP + device name. Sudo: executes `tun.AddRoutes` |
| `Quit` | user daemon | **both** | ✅ | user graph deletion → root RPC per DataPlaneRef | User retains failed Store graphs and cleans unreferenced temp files; root cleans only data plane/DNS/hosts and never opens the user Store |
| `ConnectionList` | user daemon | **both** | ✅ line 27 | user queries sudo for TUN IPs | Same pattern as Status |
| `ConnectionUse` | user daemon | **user only** | ❌ | — | Updates runtime selection and Store v2 CurrentConnectionID atomically |
| `Logs` | local CLI by default; RPC when explicitly used | either | ❌ | — | Shared LogReader reads existing user/root files; the CLI does not start a daemon |
| `SshStart` | **sudo daemon** | **sudo only** | ❌ | — | Creates TUN device (needs root) |
| `SshStop` | **sudo daemon** | **sudo only** | ❌ | — | Stops SSH TUN server |
| `Identify` | user daemon | **both** | ❌ | — | Returns `svr.ID` (works in either) |
| `Upgrade` | user daemon | **both** | ❌ | — | Version comparison (works in either) |
| `Version` | user daemon | **both** | ❌ | — | Returns `config.Version` (works in either) |

### Internal helpers (not RPC)

| Method | Runs in | Purpose |
|---|---|---|
| `redirectConnectToSudoDaemon` | user only | Control plane: create traffic mgr, generate OwnerID/ConnectionID, forward to sudo |
| `forwardConnectToSudo` | user only | Create outbound pod, upgrade deploy, forward connect request to sudo daemon |
| `detectAndSetManagerNamespace` | user only | Auto-detect which namespace has the traffic manager |
| `registry.find/removeByID/removeInstance` | both | Mutex-guarded runtime membership; final removal follows successful graph cleanup |
| `selectConnection` | user only | Persist Store selection and publish exact-instance runtime current selection |
| `initStreamLogger` | both | Create per-RPC logger with StreamHook |
| `getSudoTunIPs` | user only | Query sudo daemon Status for TUN IPs + computed status verdict (data-plane liveness) |
| `LoadFromConfig` | user only | Legacy compatibility reader; normal startup uses Store v2 and legacy data is migration input only |
| `RestoreAndReconcile` | user only | Validate Store, replay connections, restore selection/sync ownership, observe recovered graphs, then reconcile roots only after complete restore |
| `lifecyclestore.FileStore.Update` | user only | Validate and atomically persist schema-v2 graph snapshots with 0600 replacement |
| `CleanupConfig` | user only | Remove obsolete legacy config after fully successful quit; Store retry state is retained |

## Data flow: who calls whom

```
CLI ──→ User Daemon (GetClient(false))
          │
          ├── Connect ──→ redirectConnectToSudoDaemon
          │                  │
          │                  └── GetClient(true) ──→ Sudo Daemon
          │                                           └── Connect (IsSudo=true)
          │                                                └── DoConnect (TUN, DHCP, DNS)
          │
          ├── Proxy ──→ GetClient(false) ──→ self Connect flow (above)
          │              then: CreateRemoteInboundPod (node-agent attachment)
          │
          ├── Sync ──→ GetClient(false) ──→ self Connect flow
          │             then: DoSync + CreateRemoteSyncRoutes (clone routes)
          │
          ├── Disconnect ──→ lifecycle.Manager.Delete(Connection)
          │                   ├── child adapters (proxy/routes/clones/workers)
          │                   └── RootDataPlane.Delete ──→ Sudo Daemon Disconnect
          │                       only after dependents no longer require the data plane
          │
          ├── Route ──→ GetClient(true) ──→ Sudo Daemon Route
          │              (user resolves TUN device, sudo executes)
          │
          ├── Status ──→ getSudoTunIPs (queries sudo Status)
          │               then: enrich with TUN IP info
          │
          └── Leave/Reset/Uninstall/Unsync ──→ direct (user daemon only)

CLI ──→ Sudo Daemon (GetClient(true))
          │
          ├── Logs (reads both log files)
          ├── SshStart (creates TUN, needs root)
          └── SshStop
```

## Potential issues found

### ✅ Correct patterns

1. **Connect**: properly branches on `IsSudo` — user daemon does control plane, sudo daemon does data plane
2. **Disconnect**: the user Manager removes proxy/sync dependents before the required root data plane; final control cleanup runs only after all owned children converge
3. **Route**: user resolves TUN device name (needs `getSudoTunIPs`), forwards to sudo for `tun.AddRoutes` (needs root)
4. **Status/ConnectionList**: user enriches with TUN IPs and reuses the sudo daemon's computed status verdict (data-plane liveness) — see [08-heartbeat-health.md](08-heartbeat-health.md)
5. **Proxy/Sync**: self-call via `GetClient(false)` to reuse Connect flow — correct, not a bug

### ⚠️ Methods without IsSudo guard

These methods run in whichever daemon receives the RPC. If called on the wrong daemon, they'll fail silently or produce wrong results:

| Method | Expected daemon | Risk if called on wrong daemon |
|---|---|---|
| `Leave` | user | Root has no control-session selection → "no connection found" |
| `Unsync` | user | Same — no sync state in sudo |
| `Reset` | user | Would work (creates own K8s client) but shouldn't be called on sudo |
| `Uninstall` | user | Would work but shouldn't be called on sudo |
| `Logs` | local CLI by default; either RPC endpoint | Reads local files only — no issue and no daemon autostart |
| `SshStart` | sudo | Needs root for TUN device — would fail on user daemon |
| `SshStop` | sudo | References `svr.sshCancelFunc` — would be nil on user |

None of these are actually called on the wrong daemon (CLI always uses `GetClient(false)` for user-only RPCs, `GetClient(true)` for sudo-only). But there's no compile-time or runtime guard preventing it.
