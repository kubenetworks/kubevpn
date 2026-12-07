# Cross-Namespace Service DNS Reliability Design

> **Superseded on 2026-12-07:** The all-namespace bare-name/search design below was
> reviewed and rejected. The implemented contract is workload-only bare names and
> explicit namespace-qualified cross-namespace names; see
> `docs/19-dns-resolution.md` and
> `docs/superpowers/plans/2026-12-07-workload-namespace-dns.md`.
> The remainder is retained only as historical analysis, not implementation guidance.

## 1. Problem and evidence

A central connection explicitly using `--namespace kubevpn` must resolve the short name
`details` for Service `default/details`. `WorkloadNamespace` is the namespace selected by the
connect request; it is not automatically the namespace of every Service accessed later.

The failing request is:

```text
http://details:9080/health
```

The observed error is:

```text
dial tcp: lookup details on 168.63.129.16:53: no such host
```

The same failure occurred in master Coverage run 47005935840 before this PR's changes. The
Linux DNS setup and failing SSH test were unchanged between that master commit, the current
master baseline, and the failing PR commit. The same commit can pass in Test/Linux and fail in
Coverage, proving that the behavior depends on connection-local initialization state rather than
a deterministic PR-only code path.

Two existing resolution paths can serve a bare Service name:

1. A KubeVPN-owned hosts entry maps `details` directly to its ClusterIP.
2. The operating system expands `details` through search domains and eventually queries
   `details.default.svc.cluster.local` through cluster DNS.

The current implementation has platform-specific weaknesses:

- Linux seeds no initial Service hosts and subscribes only to `WorkloadNamespace`. A central
  `kubevpn` connection therefore receives no `default/details` hosts record through discovery.
- Linux treats successful `resolvectl` setup as configured without verifying that the effective
  resolver applies the per-link search domains to single-label names.
- macOS can seed short-name hosts through per-namespace Service Lists. Its domain-specific
  `/etc/resolver` files route qualified names; the macOS resolver manual assigns search-list
  expansion to the Super resolver, not independently to every domain resolver file.
- `listResolvableNamespaces` currently converts one Namespace List failure into a permanent
  WorkloadNamespace-only configuration.
- `ExtendSearchDomains` generates irrelevant entries such as `<ns>.local` and
  `<ns>.<cloud-provider-suffix>`.
- Service-derived hosts are add-only, so an address update or Service deletion can leave a stale
  short-name override.

## 2. Goals

- Make bare Service short names reliable on Linux through KubeVPN-owned hosts entries.
- Discover Service facts in the traffic manager and deliver them through existing
  `WatchNamespaceRoutes` snapshot/delta streams.
- Keep namespace visibility, per-connection priority, local hosts writes, and platform DNS setup
  on the client.
- Preserve independent namespace initialization, recovery, and teardown.
- Recover when the initial Namespace List fails instead of retaining a degraded namespace set for
  the connection lifetime.
- Reconcile Service-derived hosts on address changes, deletion, priority changes, and reconnect.
- Generate only Kubernetes Service search suffixes.
- Preserve existing CLI parameters and public command behavior.
- Add deterministic no-cluster integration tests and real-cluster E2E evidence for the failing
  central-connection scenario.

## 3. Non-goals

- No client-side all-namespace Service List.
- No new cluster-scoped RBAC object or requirement.
- No global `/etc/resolv.conf` hijack.
- No global same-name Service selection in the shared traffic manager or DNS forward server.
- No new CLI flags or changes to existing command parameters/output contracts.
- No protobuf changes, generated-file edits, or new RPC.
- No expansion of Windows to additional namespace watchers in this change; its existing single
  namespace watcher and LUID/netsh behavior remain unchanged.
- No permanent polling for newly created namespaces after a successful namespace enumeration.
- No change to Envoy routing, TUN forwarding, DHCP, or OwnerID rule ownership.

## 4. Architecture and ownership

### 4.1 Client namespace policy

The client retains `listResolvableNamespaces`. Its ordered namespace list is the per-connection
policy:

- `WorkloadNamespace` is always first.
- Other successfully listed namespaces follow in deterministic API List order across all continuation pages.
- Duplicate and empty names are omitted.
- Enumeration drains `Continue` until empty; any page error is an enumeration error, not partial success.
- The ordered list becomes `dns.Config.Ns`, which defines short-name priority.

A Namespace List error is logged with the actual error. The connection initially continues with
WorkloadNamespace only. A background retry, owned by the session context, retries enumeration with
the existing watcher-style backoff and warning throttling. Once enumeration succeeds, the retry
loop ends. There is no permanent namespace polling after success.

On recovery, the client:

1. Publishes the new ordered namespace set.
2. Starts subscriptions for newly visible namespaces.
3. Updates platform search domains without replacing the global resolver.
4. Applies subsequent Service snapshots through the same hosts path.

If legacy startup created an empty-namespace diagnostic stream, successful recovery cancels and
joins that stream, removes its registration, and clears its Service bucket through normal
reconciliation before starting recovered session-owned subscriptions. The retry worker exits;
its context never owns long-lived replacement watchers. Windows keeps its existing single watcher.

### 4.2 Existing per-namespace server streams

The client invokes the existing RPC independently for each selected namespace:

```protobuf
rpc WatchNamespaceRoutes(NamespaceRoutesRequest)
    returns (stream NamespaceRoutesResponse)
```

No protocol change is needed because `ServiceRecord` already carries `Name`, `Namespace`,
`ClusterIPs`, and `ExternalName`, and removal keys are already `namespace/name`.

The existing server `Broadcaster` continues to own one shared pod+Service informer hub per
namespace. Additional client subscriptions increase gRPC stream counts but do not create duplicate
Kubernetes informers. Existing reference counting, 30-second initialization budgets, forbidden
responses, snapshot/delta behavior, hub garbage collection, and manager-lifetime ownership remain
in force.

A namespace Forbidden response disables only that namespace's discovery. Other namespaces and the
existing data tunnel remain usable. Existing `Enabled=false` retry behavior and old-manager
`Unimplemented` degradation remain unchanged.

### 4.3 Client Service aggregation

Each stream owns an independent per-namespace Service map:

- A snapshot replaces only that namespace's map.
- A delta changes only that namespace's map.
- A reconnect affects only the disconnected stream.
- A namespace removal deletes only that namespace's entries.
- Versions and lifecycle state are tracked independently per stream.

The aggregator flattens all current maps and calls the existing DNS update path with the complete
current Service set. It never treats one namespace's snapshot as a replacement for all namespaces.

The same aggregation path serves Linux and macOS. macOS retains its existing initial Service hosts
seed. Windows retains its existing single namespace watcher.

If an empty diagnostic snapshot distributes hosts-only seeds by real namespace, recovery clones and
prunes that map inside the namespace candidate: buckets absent from the recovered enumeration are
removed, while selected namespaces awaiting their first live snapshot retain their seeds. Before
any snapshot, the candidate instead initializes this view from ResolverServices so pruning still
applies. Only a fully successful candidate publishes the initialized non-nil pruned map (possibly
empty); a failed candidate leaves the prior live map, including nil, unchanged. Later first-live-map
initialization cannot overwrite or reseed the published map. Namespace publication does not mutate
live `serviceSets`, `Config.Services`, or `ResolverServices`, and hosts-only seeds never feed resolver
file generation.

### 4.4 Hosts selection and reconciliation

Before generating hosts entries, Services are grouped by short `Service.Name` and selected using
`dns.Config.Ns` priority:

- WorkloadNamespace wins when it contains the name.
- Otherwise the earliest namespace in `Ns` wins.
- Exactly one Service-derived short-name mapping is emitted for a name.
- Server code does not make this per-client decision.

Service-derived hosts must support update and deletion rather than remaining add-only:

- ClusterIP changes replace the prior KubeVPN-managed address.
- Service deletion removes the corresponding managed short-name record when no replacement is
  selected.
- A priority change can replace the selected address.
- A reconnect snapshot can remove stale records.
- `ExtraDomain` records, user-authored hosts lines, other TUN devices, and other connections'
  records are preserved.

The complete read-modify-write for reconciliation must hold the existing inter-process hosts lock,
not merely lock the final write. The existing in-process DNS lock continues to serialize updates
within one connection. An ExternalName lookup failure aborts reconciliation and preserves the
previous managed hosts file and cache; a later snapshot or reconnect retries the lookup. Namespace
rollback restores an exact snapshot of previous desired managed entries rather than resolving
Services again.

Hosts write results remain distinct from discovery snapshot logs: receiving a record is not
reported as successful name resolution until the hosts update succeeds.

### 4.5 Platform DNS responsibilities

Hosts are the supported path for bare Service short names. Platform resolver configuration remains
responsible for qualified-name split DNS and as a fallback when discovery is unavailable.

Linux:

- Continues using `resolvectl`/`systemd-resolve` or the supported library configurator.
- Does not modify the global `/etc/resolv.conf`.
- Does not assume a successful configuration command proves single-label search works.
- Records the final search list and captures resolver state in E2E failure diagnostics.

macOS:

- Retains current initial hosts population and `/etc/resolver` files.
- Reuses the common priority and reconciliation rules.
- Captures Services, Search, and Ns in one locked live snapshot and serializes resolver generation/application with namespace candidate publication.
- Does not assume a domain-specific resolver file independently provides global short-name search
  expansion.

Windows:

- Keeps the existing single namespace watcher and platform DNS setup.
- Is not assigned the new client-side all-namespace Service discovery work.

### 4.6 Search-domain construction

`ExtendSearchDomains` preserves the original search entries and their order. It appends only:

```text
<namespace>.svc.<cluster-domain>
```

The cluster suffix is derived from an existing `<namespace>.svc.<cluster-domain>` entry. If no such
entry exists, `svc.cluster.local` remains the fallback. It no longer generates `<ns>.local`,
`<ns>.cluster.local`, or cloud-provider-derived namespace suffixes.

A namespace recovery updates search domains through the platform's scoped DNS configuration. Any
prior KubeVPN-owned per-link or resolver-file state that becomes obsolete must be replaced or
removed without touching unrelated resolver configuration. Reconfiguration reuses or closes any
existing library configurator as required by that platform; it must not leak an old configurator.

## 5. Failure and cancellation semantics

| Condition | Required behavior |
|---|---|
| Initial Namespace List fails | Log the error, continue with WorkloadNamespace, retry in background |
| Namespace List later succeeds | Publish namespaces, add missing subscriptions, update scoped search domains |
| One namespace lacks discovery RBAC | Preserve other namespaces and existing routes; use current Enabled=false retry |
| Old manager lacks the RPC | Preserve current search-based degradation; do not create client informers |
| One stream disconnects | Reconnect only that namespace; preserve all other namespace state |
| Reconnected snapshot arrives | Replace only that namespace and reconcile hosts |
| Service address changes | Replace only the selected KubeVPN-managed hosts address |
| Service is deleted | Remove its managed record or select the next namespace by priority |
| Hosts update fails | Retain discovery state, log the write error, and retry on a later update/reconnect |
| ExternalName lookup fails | Log the real error and preserve the complete previous managed hosts state |
| Namespace candidate apply fails | Restore exact previous desired hosts entries before previous platform DNS; join rollback errors |
| Session is cancelled | Stop subscriptions, namespace retries, and pending writes owned by the session |

No single namespace failure may tear down a healthy data tunnel or cancel sibling watchers.

## 6. Compatibility

- `NamespaceRoutesRequest`, `NamespaceRoutesResponse`, and generated RPC files are unchanged.
- Existing managers already expose the required per-namespace stream.
- Older managers without the RPC retain current `Unimplemented` behavior.
- Existing per-namespace server RBAC is reused. No new cluster-scoped privilege is introduced.
- Existing connection IDs, OwnerIDs, manager/workload namespace mapping, and persisted session data
  are unchanged.
- The intentional internal behavior change is Service-derived hosts reconciliation replacing the
  old add-only behavior. Design documents and tests must be updated in the same commits.
- Existing public command parameters, output shape, and daemon RPC contracts outside this existing
  manager stream are unchanged.

## 7. Test design

### 7.1 No-cluster integration tests

Wire the real gRPC TunConfigServer, fake clientset, real discovery Broadcaster, real client route
watchers, and temporary hosts files into multi-phase scenarios:

1. **Cross-namespace initial resolution:** a `kubevpn` connection discovers `default/details` and
   writes the correct hosts entry. Record fake-client actions and assert no all-namespace Service
   List is made by the Linux client.
2. **Same-name priority:** `kubevpn/details` and `default/details` have different addresses; only
   the workload namespace address is written. Removing the higher-priority Service selects the
   remaining address.
3. **Snapshot isolation:** reconnecting one namespace replaces only that namespace's state.
4. **Address update and deletion:** old managed addresses are replaced or removed while unrelated
   hosts entries remain unchanged.
5. **Namespace recovery:** an initial Namespace List error is followed by success, causing new
   subscriptions and search-domain updates without reconnecting the VPN.
6. **RBAC isolation:** a forbidden namespace does not prevent another namespace from publishing.
7. **Lifecycle:** cancelling one stream leaves its sibling active; session teardown releases all
   subscriptions, retries, and hub references.
8. **Search construction:** no `<ns>.local`, `<ns>.cluster.local`, or cloud-derived suffixes are
   generated; original entries and WorkloadNamespace priority are retained.

Existing add-only hosts assertions are changed to reconciliation assertions where they contradict
this contract.

### 7.2 Real-cluster E2E

For the existing central SSH scenario, explicitly connect with `--namespace kubevpn` while keeping
`default/details` as the target:

1. Read the target Service's current ClusterIP.
2. Wait with a bounded deadline for the matching KubeVPN-owned `details` hosts record.
3. Request `http://details:9080/health`.
4. Retain the full-domain and direct Service-IP checks as independent controls.
5. On failure, collect KubeVPN-managed hosts rows, final search-domain logs, discovery snapshot
   logs, and `resolvectl status/domain` output.
6. Repeat the central short-name scenario in at least two independent final-HEAD runs. Both
   Coverage and Test/Linux must pass; one successful rerun is not proof of stability.
7. Remove only resources created by the test. Existing user resources, unrelated hosts entries, and
   other connections must remain intact.

macOS retains real hosts/resolver coverage. Windows completes build and no-cluster regression
coverage.

## 8. Expected code/documentation boundaries

- `pkg/network/routes.go`: independent namespace subscriptions, per-namespace aggregation,
  generation/cancellation fencing, and route application.
- `pkg/network/dns.go`: ordered namespace policy, initial-failure recovery, DNS state publication,
  and no client all-namespace Service List.
- `pkg/dns/dns.go` and platform files: Service-priority selection, hosts reconciliation, scoped
  search-domain updates, and lifecycle-safe cleanup.
- `pkg/xds/route_discovery.go` and `pkg/xds/internal/discovery`: reuse existing behavior; changes
  require evidence of a concrete server-side gap.
- `pkg/daemon/rpc/daemon.proto`: unchanged.
- `docs/19-dns-resolution.md`, `docs/44-server-side-route-discovery.md`,
  `docs/46-server-side-cidr-dns-detection.md`, and `docs/07-namespace-model.md`: update whichever
  documented contracts change.

Each production change follows RED/GREEN with a failing integration test first. Commits remain
separated by logical behavior: client subscription aggregation, hosts reconciliation, namespace
recovery/search updates, and E2E/diagnostic coverage need not be bundled into one commit.

## 9. Acceptance criteria

The design is accepted only when:

- No Linux client all-namespace Service List exists.
- The central `kubevpn` connection resolves `default/details` through a verified hosts record.
- Same-name selection follows the client WorkloadNamespace-first priority.
- Namespace snapshots, failures, and cancellation are isolated by namespace.
- Initial Namespace List failure can recover without reconnecting the VPN.
- Service address update/deletion cannot leave a stale KubeVPN-owned short-name override.
- Only Kubernetes Service search suffixes are generated.
- No new proto, CLI, global resolver, or cluster-scoped RBAC change is introduced.
- The no-cluster integration suite, build, vet, integration compile checks, and final-HEAD real
  cluster checks pass with the diagnostic evidence described above.
