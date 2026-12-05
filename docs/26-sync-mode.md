# Sync Mode Design

## 1. Overview

Sync mode (`kubevpn sync`) creates a clone of a Kubernetes workload with syncthing-based bidirectional file synchronization. It connects to the cluster network, synchronizes a local directory with the cloned pod, and routes matching traffic from the original workload to the clone through the node-boundary agent.

The original workload is never patched or restarted. The clone is the only workload whose PodSpec is modified.

## 2. Architecture

```shell cli-checked
kubevpn sync deployment/myapp --sync ./src:/app
```

```
  ┌─ User Daemon / Control Session ─────────────────────────┐
  │  1. Connect to the cluster                              │
  │  2. DoSync:                                             │
  │     a. Clone workload → myapp-sync-{uuid}               │
  │     b. Modify only the target application container     │
  │     c. Add the Syncthing helper and shared EmptyDir     │
  │     d. Create clone and wait for its pod to be Ready    │
  │     e. Start local Syncthing client and IP tracker      │
  │  3. CreateRemoteSyncRoutes through the existing manager │
  │     connection and OwnerID                              │
  └─────────────────────────────────────────────────────────┘
                             │
                             ▼
  ┌─ Traffic manager / AttachmentPublisher ─────────────────┐
  │  ENVOY_CONFIG: original workload + declarative          │
  │  Rule.SyncTarget(clone UID, clone selector)             │
  │                                                         │
  │  AGENT_XDS_CONFIG: resolve the newest Ready clone pod   │
  │  and route matched traffic to clonePodIP                │
  └─────────────────────────────────────────────────────────┘
```

There is no VPN/Envoy container, nested `kubevpn proxy`, nested DHCP lease, or kubeconfig inside the sync clone. Syncthing remains as a file-synchronization helper; it is not a traffic-attachment sidecar.

## 3. SyncOptions

```go
type SyncOptions struct {
    K8sClient
    WorkloadNamespace     string
    Headers               map[string]string
    Workloads             []string
    RequestWorkloads      []string
    TargetContainer       string
    TargetImage           string
    TargetWorkloadNames   map[string]string // original → clone name
    LocalDir              string
    RemoteDir             string
}
```

`SyncOptions` adapts one daemon-managed source session to `internal/syncworkload.Runtime`. Each session has exactly one canonical source workload in exactly one workload namespace; the `Workloads` slice retains the existing runtime/CLI shape but contains only that source. The canonical source string remains namespace-free (`deployments.apps/authors`); the workload namespace is part of the session identity, not of the source spelling. `RequestWorkloads` preserves the corresponding user-requested resource spelling solely for status presentation, so canonical identity and clone lookups never rewrite the public alias. Only a genuinely new session initializes this display identity from the current request before publication. Rebuilding a runtime for an existing non-Removed record inherits the per-source payload instead, and successful reconstruction atomically replaces the public options pointer. Canonical-equivalent retries never replace the published display identity, and payload creation copies the same identity so status, Store, and unsync stay consistent. Recovery constructs fresh options from each per-source payload under the same admission lock used by Sync, never mutates an already published options object, and atomically publishes the replacement. `TargetWorkloadNames` remains keyed by the canonical source. The runtime owns the cloned workload, local Syncthing client, and Pod IP tracker. The outer `ProxyController` owns manager route creation/removal. `TargetWorkloadNames` is copied back after `DoSync`, including on failure, and `GetSyncthingGUIAddr` reads runtime status.

The manager namespace is already resolved by the outer Connect. Sync does not start another connection and therefore does not propagate a separate manager namespace into the clone.

## 4. Clone and Route Creation

### 4.1 Workload cloning

1. Resolve the top-level owner (Deployment/StatefulSet) of the source workload.
2. Deep-copy the object, force one replica, and clear resource version, UID, status, and managed fields.
3. Name it `{original}-sync-{uuid[:5]}`.
4. Give it unique labels: `manage-by`, `owner-ref`, and `origin-workload`; use those labels for the clone selector. New clones also carry `kubevpn.io/connection-id`, `kubevpn.io/sync-session-id`, and `kubevpn.io/owner-id` on both the cloned controller and Pod template so orphan ownership is explicit.
5. Reject hostNetwork or legacy sidecar-injected sources before creating the clone.

### 4.2 Pod template modifications

- Add one `EmptyDir` shared by the target application and Syncthing helper.
- Optionally replace the target image.
- When `LocalDir` is set, mount the shared directory, replace the application command with `tail -f /dev/null`, and remove health probes.
- Add only `genSyncthingContainer`. Do not add VPN/Envoy containers, kubeconfig annotations, DownwardAPI kubeconfig volumes, or lifecycle networking hooks.
- Pod selectors use only the generated labels `config.ManageBy`, `owner-ref`, and `origin-workload`, constructed by `syncworkload.GeneratedPodLabels`. Source-only labels may remain on the cloned controller but are never included in Runtime readiness/IP tracking or adoption observation selectors.

### 4.3 Declarative sync routes

After all clones and local clients are ready, the sync action submits original→clone `SyncRoute` entries over the existing manager connection.

For each original workload, the base Virtual records:

- the original workload UID and pod selector;
- the outer connection OwnerID and requested headers;
- identity port mappings;
- `Rule.SyncTarget{UID, Selector}` for the clone.

The base rule does not store a resolved clone PodIP. `ENVOY_CONFIG` contains only these desired base rules; `AGENT_XDS_CONFIG` contains the derived per-node projection. `AttachmentPublisher` reads desired state but never writes it, and is the sole writer of the derived projection.

On every reconcile, `AttachmentPublisher`:

1. Builds normal source pod/Service attachments for the original workload.
2. Lists Ready, Running, non-deleting clone pods using `SyncTarget.Selector`.
3. Selects the newest Ready pod deterministically.
4. Deep-copies rules into each derived per-node Virtual and writes the clone PodIP only into that derived rule.
5. Never creates a NodeAttachment, host DNAT rule, Envoy process, or DHCP lease for the clone itself.

`xds/internal/envoy/Rules.Sync` skips sync-target rules so a user DHCP renewal cannot overwrite the clone endpoint. A clone List failure preserves the last good ConfigMap; an absent Ready clone never leaves a stale resolved address. Initial attach waits for both source direct listeners and a resolved derived sync rule.

## 5. Local Syncthing Client

After the clone pod is ready, the runtime:

1. Reads its PodIP and allocates a random local TCP port.
2. Starts `syncthing.StartClient` and retains its `ClientHandle`.
3. Logs the local GUI URL.
4. Polls the clone every two seconds and updates the remote device address after pod recreation.

`ClientHandle.Stop()` cancels and waits for the application and early service supervisor. Runtime cleanup joins all clients and IP trackers without cancelling the parent session before route and clone cleanup have finished.

## 6. Cleanup

Cleanup is deliberately ordered. The daemon `ResourceManager` selects only the requested `SyncSession` graphs (by canonical source or clone name), and the separate route, clone, and session adapters execute the same domain stages without invoking the old all-in-one cleanup once per resource:

1. Map requested clone names back to their source workloads (or select all sources).
2. Remove the source sync rules through the outer `ProxyController` and OwnerID.
3. Only after route removal succeeds, delete the selected clone workloads.
4. Stop and join local Syncthing applications, early services, and Pod IP trackers.
5. Execute session/SSH rollback functions.

If route removal fails, the clone is preserved for retry and no stale route is deliberately pointed at a deleted backend. The original workload has no rollout to wait for because sync never modifies it. Disconnect cleanup and manager lease reaping use the same OwnerID ownership model.

## 7. Daemon RPC Flow

1. Receive `SyncRequest` and establish the normal outer Connect.
2. For each requested workload independently, resolve its canonical source and UID using an in-memory factory explicitly set to `SyncRequest.Namespace` (not the retained connection's possibly different workload namespace), then derive `StableID(ConnectionID, SyncRequest.Namespace, canonicalSource)`. The payload `Source` stays the namespace-free canonical spelling. An active duplicate in the same namespace returns `AlreadyExists` (exit code 53); the same name with a different non-empty UID returns `ResourceConflict` (54). The same canonical source in another namespace is an independent session. A pre-namespace Schema v2 identity `StableID(ConnectionID, canonicalSource)` remains readable: it is reused only when its payload `WorkloadNamespace` (falling back to the connection namespace for legacy empty values) and canonical `Source` match the request. A pending retry therefore keeps the old key, runtime, and clone without creating a second graph; an active old-key duplicate still returns `AlreadyExists`; another namespace ignores the old key. A pending legacy retry with an empty `SourceUID` accepts the freshly resolved UID and persists it instead of reporting a false UID change. The published-session fallback duplicate scan is also namespace-scoped.
3. Build a per-source graph: daemon `SyncSession`, cluster `SyncClone`, and cluster `SyncRoute`. The route requires the data plane, resolved traffic manager, and clone. `EnsureGraph` creates the clone and local workers, publishes the route, and finally activates the session. Retrying a pending operation reuses its existing runtime and parent, carries forward nonzero ObjectRefs, and observes clone UID/readiness before adoption; transient observation failures remain retryable and never call the fresh-clone path.
4. Register that source's `SyncOptions` only after the whole graph succeeds. Continue processing later sources and join errors. If A succeeds and B fails, A remains active; B retains `CleanupPending` and any real clone `ObjectRef` for selective retry/cleanup.
5. `Unsync` resolves source or clone selectors to session IDs, calls `Delete` only for those graphs, and removes runtime/session metadata only after successful deletion. Literal original/canonical/clone matching runs first; an unmatched selector is then canonicalized through the same RESTMapper-based source resolution as Sync and matched against `payload.Source`. Canonical fallback groups candidates by each payload's `WorkloadNamespace` (using the connection namespace only for legacy empty values), so an object with the same name in another namespace cannot authorize or block deletion. Every accepted canonical-equivalent alias can therefore select the same session without changing its single display value. Because `UnsyncRequest` carries no namespace, the same literal or canonical alias matching multiple namespaces returns `ResourceConflict` and deletes nothing; callers such as E2E cleanup should use the session's unique clone path rather than a global delete. Unknown selectors remain no-ops, while conflicts and deletion failures remain errors. Initial selection is only a hint: each deletion acquires the same per-session admission lock used by Sync and Recovery, re-reads and revalidates the current Store, then performs graph deletion and public/runtime removal before releasing the lock. This prevents deletion/publication interleaving and stale recovery resurrection. Unselected sessions and their workers are untouched. Missing route/clone/worker deletion hooks are explicit errors that leave `CleanupPending` and metadata intact; domain NotFound results are converted to success.

The public `SyncRequest` and CLI flags are unchanged. `InjectRequest.SyncRoutes` is an internal manager API and cannot be mixed with ordinary `Workloads` in one request.

Status preserves each session's target namespace independently. Two simultaneous
sessions may therefore show different namespaces even when their source aliases
are identical; clone lookup remains keyed by canonical source.

After connection replay, daemon recovery loads and validates the complete Schema v2 lifecycle store before reconstructing each non-Removed `SyncSession`. Legacy source-ownership claims are keyed by `(WorkloadNamespace, canonicalSource)`, not source alone, so migration and metadata replay preserve identical canonical sources from different namespaces as two identities. The initial snapshot only enumerates candidates: after acquiring each session's admission lock, recovery re-reads the current session, payload, and clone, skips missing/Removed records, and publishes only when runtime is still absent. It restores the canonical source→clone mapping, explicit in-memory Kubernetes Factory/clientset, route controller, `ObjectRef`, and session context needed for status and deletion. Each runtime starts with an empty target map and adopts only its own canonical SyncClone or normalized CloneRef. Legacy payloads repeat all historical sources and targets, so neither those shared maps nor their multi-source Workloads lists are used to select another session during unsync. A legacy CloneRef.Name containing `resource/name` is treated as the canonical path rather than prefixed again.

Active clone and route records are observed without `Ensure`; no Syncthing worker is started, so recovered sessions remain `Active/Unhealthy` rather than being deleted or falsely reported healthy. One recovery deadline covers the entire clone observation: discovery, object retrieval, and a single Pod List all honor the same context through a context-aware workload getter. Startup never enters the creation-time 60-minute WaitPodReady loop while the persistence lock is held. Other workload callers retain the original getter wrapper, and ordinary sync creation/adoption retains its readiness wait. Observation failure preserves the Active graph and its deletion reference. Legacy clones without ownership labels are adopted only through their exact persisted `ObjectRef`; startup never infers ownership from a clone name or source label.

A non-Active session graph is retried from its session root, preserving route→clone→worker cleanup order. Successful recovery removes only that session's runtime metadata; failures retain `CleanupPending` and its `SyncOptions`. Route Ensure retains a stable nonzero `ObjectRef` even when publication fails after its side effect, preventing a restart from losing route deletion ownership. A store/migration/runtime reconstruction failure skips sync recovery, legacy-source writes, and root orphan reconciliation. Syncthing worker recovery remains intentionally deferred.

Disconnect deletes the Connection graph through `lifecycle.Manager`; it does not iterate sessions through a separate all-in-one `SyncOptions.Cleanup` bridge. Graph adapters remove routes and clones, stop only their own workers, and retain failed retry state. `ConnectionAdapter.Delete` invokes control Cleanup once only after all owned children converge; independent cleanup errors are joined without erasing successful sibling progress.

## 8. Related Files

| File | Purpose |
|------|---------|
| `pkg/handler/sync.go` | SyncOptions, route cleanup ordering, runtime adapter |
| `pkg/handler/internal/syncworkload/runtime.go` | Clone orchestration and local-client lifecycle |
| `pkg/handler/internal/syncworkload/podspec.go` | Application/Syncthing-only clone mutation |
| `pkg/handler/internal/syncworkload/containers.go` | Syncthing helper, local sync and Pod IP tracking |
| `pkg/handler/inject_client.go` | Outer manager SyncRoute client |
| `pkg/controlplane/virtual.go` | Declarative `SyncTarget` model |
| `pkg/xds/attachment_publisher.go` | Clone endpoint resolution in derived Virtuals |
| `pkg/xds/inject_service.go` | Internal SyncRoute admission |
| `pkg/daemon/action/sync.go` | Outer Connect and per-source Sync RPC iteration |
| `pkg/daemon/action/sync_resources.go` | Sync admission, graph construction, domain hooks, and runtime ownership |
| `pkg/daemon/resourceadapter/sync.go` | Independent SyncSession, SyncClone, and SyncRoute lifecycle adapters |
| `docs/23-syncthing-file-sync.md` | Syncthing library integration |
| `docs/55-node-hosted-agent.md` | Node-boundary attachment architecture |
| `docs/57-resource-lifecycle.md` | Store v2, graph ownership, recovery, cleanup and acceptance |
