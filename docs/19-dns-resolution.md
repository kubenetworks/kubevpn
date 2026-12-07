# DNS Resolution Design

## 1. Overview

The DNS package (`pkg/dns`) configures the local machine's DNS to resolve Kubernetes service names when connected via KubeVPN. It has two main components: a DNS forward server that runs in the traffic manager pod, and platform-specific client-side DNS setup that configures the local machine to use the cluster's DNS.

> **Service records source:** the `/etc/hosts` short-name entries (and macOS resolver files)
> are no longer driven by a client-side service informer. The traffic manager discovers
> services and pushes them to the client, which feeds them to `dns.Config.UpdateServices`
> (see [44-server-side-route-discovery.md](44-server-side-route-discovery.md)). Each
> snapshot/delta reconciles the current TUN's Service-host records, including ClusterIP
> updates and deletions. On Linux/macOS, the managed hosts row is the guaranteed
> bare-short-name mapping; resolver configuration serves qualified names and fallback
> resolution, but search-domain success alone is not evidence that the Linux/macOS
> bare-name hosts contract is satisfied. Windows retains only its workload-namespace
> watcher and likewise adds no other-namespace Service search prefixes; cross-namespace
> access uses explicit namespace-qualified names. If server discovery is unavailable,
> newly pushed Service hosts entries are absent.

## 2. Architecture

```
Local Machine                          Traffic Manager Pod
┌──────────────────────────┐           ┌─────────────────────────────┐
│  App resolves "my-svc"   │           │  DNS Forward Server (:53)   │
│         │                │           │  ├── LRU cache (10k entries) │
│         ▼                │           │  ├── search domain expansion │
│  TUN Device DNS config   │ ─────────►│  └── fan-out to upstream DNS │
│  (systemd-resolved /     │           │         │                    │
│   /etc/resolver /        │           │         ▼                    │
│   LUID.SetDNS)           │           │  kube-dns / CoreDNS          │
│         +                │           └─────────────────────────────┘
│  /etc/hosts entries      │
│  (service.name → ClusterIP)
└──────────────────────────┘
```

## 3. DNS Forward Server (`forward_server.go`)

Runs as the DNS component of the unified `manager` container, started by `kubevpn server`, and listens on port 53/UDP.

### Resolution Strategy

For each query (e.g., `my-svc`):

1. **Answer cache check**: an LRU cache (10k entries) keyed by `(name, qtype, qclass)` stores the
   **full response** (positive or negative). On a hit the cached response is served directly — the
   query's ID is stamped in and record TTLs are decremented by the time spent in cache — with **zero
   upstream queries**.
2. **Single-flight**: concurrent identical misses are collapsed (`golang.org/x/sync/singleflight`)
   into a single upstream resolution shared by all waiters, avoiding a thundering herd.
3. **Search domain expansion + fan-out**: Short names expand with every configured search suffix and fan out concurrently.
   A name already ending in a configured suffix (for example,
   `my-svc.default.svc.cluster.local`) is treated as qualified and produces only one candidate name.
   That candidate is still fanned out concurrently to every configured upstream server;
   trailing dots alone do not suppress expansion, so single-label names such as
   `kubevpn-traffic-manager.` retain their existing search behavior. Names not matching
   any configured suffix retain the existing fallback expansion. The **first** answer wins (atomic
   `CompareAndSwap`) and the remaining in-flight branches are **cancelled** (ctx cancel) so a slow /
   NXDOMAIN branch never delays the response or lingers to the 5s timeout.
4. **Cache update**: cache the winning response — positive entries expire at the answer's **minimum
   record TTL** (capped at 30 min); a real NXDOMAIN/NODATA is **negatively cached** for the authority
   SOA minimum (capped at 30s). A transient all-upstreams-failed result returns SERVFAIL and is **not**
   cached (so the next query retries).
5. **Response rewrite**: answer/question names are rewritten from the expanded name back to the
   original queried name before caching, so cached responses are ready to serve.

This makes the forward server a proper caching resolver: repeat lookups (the common `curl my-svc`
pattern) never touch CoreDNS, and search-domain misses are absorbed by the negative cache.

## 4. Client-Side DNS Setup

### 4.1 Linux (`dns_linux.go`)

**Split DNS only — the cluster nameserver is always scoped to cluster domains on the TUN
interface, never written to the global `/etc/resolv.conf`.** Two tiers:

1. **systemd-resolved** (preferred, via CLI):
   - `resolvectl dns <tun> <dnsIP>` — set DNS server on the TUN interface
   - `resolvectl domain <tun> <search domains>` — scope those domains to the TUN (no `~.`, so
     it is a split resolver, not a global default route)
   - Falls back to `systemd-resolve --set-dns` for older systems
2. **Library DNS** (tailscale `dns.OSConfigurator`) — used only if `SupportsSplitDNS()`:
   - Covers systemd-resolved (D-Bus), NetworkManager, openresolv and debian-resolvconf
   - `buildLibraryOSConfig` sets **`MatchDomains` = cluster search domains**. This is what makes
     the library configure a *split* resolver: an **empty** `MatchDomains` would trip
     `SetLinkDefaultRoute` in tailscale's `resolved.go` and hijack **all** host DNS through the
     TUN. Non-empty routes only cluster domains there.

There is **no `/etc/resolv.conf` fallback**. On a host with no split-capable DNS manager
(`SupportsSplitDNS()` false → `errNotSupportSplitDNS`), setup logs a warning and returns
without touching the global resolver; cluster **service names still resolve via `/etc/hosts`**
entries pushed by the traffic manager, while other cluster FQDNs (e.g. raw pod DNS) do not
resolve on such hosts. This is a deliberate trade-off: never pollute the global resolver.

**Cleanup** (`CancelDNS`): closes the OS configurator (reverts the library split config) and
removes hosts file entries. The resolvectl/systemd-resolve per-interface settings are dropped
by systemd-resolved when the TUN device is destroyed; nothing was written to
`/etc/resolv.conf`, so there is nothing to undo there.

### 4.2 macOS (`dns_unix.go`)

Uses the `/etc/resolver/` directory for split DNS:

- Creates resolver files (e.g., `/etc/resolver/svc.cluster.local`) pointing to the cluster DNS
- Applies pushed per-namespace Service snapshots to per-service resolver files for short-name resolution
- Captures Services, Search, and Ns in one locked live snapshot and holds that lock through resolver generation/application. Namespace recovery holds the live lock across candidate setup and publication, preventing an older live update from overwriting newly published resolver state.
- Filters out common TLDs (`com`, `io`, `net`, `org`, `cn`, `ru`) to avoid hijacking real domains

### 4.3 Windows (`dns_windows.go`)

Uses Windows LUID APIs via `winipcfg`, **best-effort** (like Linux):

- `luid.SetDNS(AF_INET, servers, searchDomains)` — sets DNS servers on TUN interface for IPv4
- `luid.SetDNS(AF_INET6, servers, searchDomains)` — same for IPv6
- Each family is programmed **independently**: a host with IPv6 disabled must not let the
  AF_INET6 attempt abort a successful AF_INET setup (and vice versa). Only families that
  actually have a matching nameserver are judged.
- **netsh fallback**: `luid.SetDNS` calls `SetInterfaceDnsSettings` (iphlpapi); the vendored
  code only falls back to `netsh` on `ERROR_PROC_NOT_FOUND` (Windows < 1809), **never** on
  `ERROR_ACCESS_DENIED`. On any API error we therefore retry via our own `netsh interface
  ipv4|ipv6 set/add dnsservers name=<ifIndex> …` (`buildNetshDNSCmds` / `setDNSByNetsh`).
- **Degraded mode (non-fatal)**: DNS programming can fail with "Access is denied" even in an
  elevated process when security software, an EDR agent, or group policy locks DNS settings
  (the underlying `SetInterfaceDnsSettings` call is intercepted). This is **not fatal** — the
  TUN device and routes are already up. If both the API and the netsh fallback fail for every
  attempted family, `SetupDNS` logs an actionable warning and returns `nil`, so the connect
  flow continues to write hosts entries. Cluster **Service names still resolve via the hosts
  file**; other cluster FQDNs (e.g. raw pod DNS) may not — the same trade-off Linux makes
  without a split DNS manager. (Previously any such failure aborted the whole connection with
  `dns setup failed`, and even the hosts-file fallback was skipped — GitHub #798.)
- Cleanup flushes DNS and routes from the TUN interface (both families)

## 5. Hosts File Management (`dns.go`)

For service short-name resolution (e.g., `curl my-svc:8080`), KubeVPN adds entries to `/etc/hosts`:

```
10.96.0.1    my-svc    # kubevpn-tun0
10.96.0.2    other-svc # kubevpn-tun0
```

### Entry Management

- **Reconciliation**: `reconcileHosts()` builds the complete managed set from ExtraDomain entries plus selected Service ClusterIPs, replacing only the current TUN's rows on every snapshot/delta. Updates and deletions therefore remove stale addresses. Exact-entry deduplication covers both bare and qualified rows. An ExternalName resolution error aborts that reconciliation with the real error, preserving the complete previous managed file/cache state; a later snapshot or reconnect resolves and retries it.
- **Preservation**: unrelated user-managed hosts rows and KubeVPN rows owned by other TUN devices are retained. ExtraDomain entries remain managed until explicitly changed.
- **Namespace policy**: `WorkloadNamespace` is immutable for the connection and is the sole source of bare Service aliases. `Ns` is discovery state, not short-name priority; Services discovered outside `WorkloadNamespace` produce only namespace-qualified rows.
- **Discovery**: per-namespace traffic-manager gRPC watchers feed full Service sets to `UpdateServices`; no client-side Service informer remains. Repeating an unchanged snapshot performs no write and emits no successful-write log.
- **Cleanup**: `CleanupHosts()` removes all lines containing the KubeVPN marker keyword. Filtering uses the same non-creating, short-write/close-checked full-file writer as reconciliation, including when the file disappears between read and replacement.

### Hosts File Locking

`withHostsFileLockAt()` uses `flock(LOCK_EX)` on Unix (`dns_lock_unix.go`) or a global named Mutex on Windows (`dns_lock_windows.go`, via `windows.CreateMutex`/`WaitForSingleObject`) to prevent concurrent writes from multiple KubeVPN instances. Reconciliation holds that lock across the entire read/filter/truncate/write sequence, not just the final write, and opens an existing file without `O_CREATE` so a missing or concurrently deleted hosts file is never recreated. If the lock cannot be acquired, `fn` runs unlocked as a best-effort fallback (single-instance usage stays correct) on both platforms.

## 6. Workload-Namespace and Explicit Cross-Namespace Resolution

KubeVPN scopes its own short-name additions to the connection's WorkloadNamespace.
For example, with WorkloadNamespace `kubevpn`, KubeVPN creates a bare `details` hosts
row only for `kubevpn/details`; it does not turn `default/details` into another bare
hosts alias or add `default.svc.cluster.local` as another namespace search prefix.

Initial setup and recovery retain the WorkloadNamespace Service suffix plus the
cluster-wide `svc.<cluster-domain>` and `<cluster-domain>` entries. A Kubernetes
Service suffix is inferred only from the corroborated pair `svc.<cluster-domain>`
and `<cluster-domain>` (case-insensitively); only namespace entries matching that
validated suffix are replaced. Unrelated custom `X.svc.*` entries are preserved.
When resolver input has no search entries, the standard `svc.cluster.local` and
`cluster.local` entries are synthesized together with the WorkloadNamespace suffix,
so explicit qualified names still route to cluster DNS. Discovered namespaces never
add other namespace-specific search prefixes.

Standard Kubernetes search semantics remain intact, including the legal `svc`
namespace collision edge: a bare name can still expand through the cluster-wide
`svc.<cluster-domain>` suffix and resolve a same-named Service in the `svc` namespace.
This is normal Kubernetes suffix behavior, not a cross-namespace alias added by
KubeVPN. Use a fully qualified Service name when resolution must be unambiguous.

For Linux/macOS hosts reconciliation, a Service in WorkloadNamespace produces both
`details` and `details.kubevpn` rows. A discovered Service in another namespace
produces only a qualified row such as `details.default`. Namespace-qualified names
therefore remain available without KubeVPN creating other-namespace bare-name aliases.

Use `details.default`, `details.default.svc`, or
`details.default.svc.cluster.local` to access another namespace explicitly. The
fully qualified form is preferred when resolution must be independent of local
search-domain behavior. Windows retains its single WorkloadNamespace watcher and
uses the same policy of adding no other-namespace Service search prefixes.

## 7. Related Files

| File | Purpose |
|------|---------|
| `pkg/dns/forward_server.go` | DNS forward server (traffic manager pod) |
| `pkg/dns/dns.go` | Hosts file management, Config struct |
| `pkg/dns/dns_linux.go` | Linux DNS setup (split DNS: systemd-resolved / tailscale library) |
| `pkg/dns/dns_unix.go` | macOS DNS setup (/etc/resolver) |
| `pkg/dns/dns_windows.go` | Windows DNS setup (LUID API) |
| `pkg/dns/dns_lock_unix.go` | Unix hosts file locking (flock) |
| `pkg/network/dns.go` | Runtime DNS setup, namespace listing, and search domain extension |
| `pkg/dns/dns_lock_windows.go` | Windows hosts file locking (Mutex) |
