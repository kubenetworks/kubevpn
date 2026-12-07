# Workload-Namespace DNS Semantics Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Scope KubeVPN-added bare Service aliases and namespace-specific search prefixes to the connection's WorkloadNamespace. Cross-namespace Services use namespace-qualified names such as `details.default` or `details.default.svc.cluster.local`; standard Kubernetes cluster-wide suffix behavior remains, and an FQDN is recommended when callers need unambiguous resolution.

**Architecture:** Separate discovery state from short-name policy. `dns.Config.Ns` remains the discovered namespace set used for explicit resolution, while `dns.Config.WorkloadNamespace` is the sole owner of bare-name hosts entries. Initial setup and namespace-list recovery replace only namespace entries belonging to a corroborated Kubernetes Service suffix with the WorkloadNamespace suffix. The cluster-wide Service suffix and cluster domain are retained or synthesized for sparse input, unrelated custom `X.svc.*` entries are preserved, and discovered Services outside the WorkloadNamespace produce only `service.namespace` hosts entries.

**Tech Stack:** Go 1.26+, `pkg/network` runtime DNS setup and gRPC route watchers, `pkg/dns` hosts reconciliation, fake Kubernetes clientset and real gRPC integration tests, platform DNS configuration for Linux/macOS/Windows.

## Global Constraints

- KubeVPN creates bare `details` hosts aliases only for `details.<WorkloadNamespace>` and adds no other-namespace Service search prefixes. Deleting the workload Service removes its bare hosts row; standard Kubernetes suffix behavior, including a possible same-named Service in the `svc` namespace, is intentionally unchanged.
- `details.default`, `details.default.svc`, and `details.default.svc.cluster.local` remain valid explicit cross-namespace forms when cluster DNS/discovery is available. Use the FQDN when all search-related ambiguity must be avoided.
- Keep existing discovery streams as sources for qualified names. Do not add an on-demand subscription protocol, new RBAC objects, CLI flags, protobuf fields, or generated-file changes in this plan.
- Windows retains its existing single WorkloadNamespace watcher; KubeVPN adds no other-namespace Service search prefixes there either.
- `cmd/` is frozen. Do not edit `pkg/daemon/rpc/*.pb.go` or `pkg/syncthing/auto/gui.files.go`.
- Follow project conventions: wrap errors with `%w`, use `errors.Is`/`errors.As`, and use `plog.G(ctx)` with the `plog` import alias.
- Tests that do not need a cluster must not use the ambient kubeconfig. Real-cluster tests remain behind `//go:build integration`.
- `CGO_ENABLED=0`, so do not use `-race`. `TestPing` is known to fail in this environment because it needs a raw socket.
- Start from PR #835 head (`97e7323ed4d134d450bf5fdbb35eb422c0120a1f`, currently `origin/feat/sync-dns-ci-improvements`). Preserve the existing local `feat/linux-dns-reliability` branch and do not rebase or reset it.

---

### Task 1: Scope Search Domains to WorkloadNamespace

**Files:**
- Modify: `pkg/network/dns.go:77-95,127-156,176-200`
- Modify: `pkg/network/routes.go:488-527`
- Test: `pkg/network/dns_test.go`
- Test: `pkg/network/namespace_recovery_integration_test.go:129-220`
- Include: `docs/superpowers/plans/2026-12-07-workload-namespace-dns.md`

**Interfaces:**
- Consumes: existing `Runtime.cfg.WorkloadNamespace`, `ExtendSearchDomains(search []string, namespaces []string) []string`, and `dns.Config.UpdateNamespaces`.
- Produces: `func scopeSearchDomains(search []string, workloadNamespace string) []string`. It infers a Kubernetes Service suffix only from case-insensitive corroboration between standalone `svc.<cluster-domain>` and `<cluster-domain>` entries, replaces only namespace entries matching that validated suffix, and preserves unrelated custom `X.svc.*` entries. It retains or synthesizes the WorkloadNamespace suffix, cluster-wide Service suffix, and cluster domain without adding other namespace-specific suffixes. `dns.Config.Ns` remains the discovery set.

- [ ] **Step 1: Create a non-destructive implementation branch from the PR head**

Run:

```bash
git switch -c fix/workload-namespace-dns origin/feat/sync-dns-ci-improvements
```

Expected: Git switches to `fix/workload-namespace-dns` at the PR head. The existing `feat/linux-dns-reliability` branch and its local documentation commit remain untouched. The new plan file is uncommitted and does not conflict with the branch switch.

- [ ] **Step 2: Add failing search-scope tests, including inherited manager suffixes**

Add to `pkg/network/dns_test.go`:

```go
func TestScopeSearchDomainsUsesOnlyWorkloadNamespace(t *testing.T) {
	search := []string{
		"kubevpn.svc.cluster.local", "svc.cluster.local", "cluster.local", "example.internal",
	}
	got := scopeSearchDomains(search, "default")
	want := []string{
		"default.svc.cluster.local", "svc.cluster.local", "cluster.local", "example.internal",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("scoped search domains:\n got %v\nwant %v", got, want)
	}

	got = scopeSearchDomains(search, "")
	want = []string{"svc.cluster.local", "cluster.local", "example.internal"}
	if !slices.Equal(got, want) {
		t.Fatalf("empty workload must remove inherited namespace suffixes:\n got %v\nwant %v", got, want)
	}
}
```

Add focused regressions for the final review cases as well:

- `TestScopeSearchDomainsPreservesCustomServiceLikeDomains` covers the exact input `tenant.svc.corp.internal`, `kubevpn.svc.cluster.local`, `svc.cluster.local`, `cluster.local` and a nonstandard-order variant. The custom tenant entry must survive and the workload entry must use `svc.cluster.local`.
- `TestScopeSearchDomainsSynthesizesSparseKubernetesEntries` covers both nil and empty input and requires `default.svc.cluster.local`, `svc.cluster.local`, and `cluster.local`.
- `TestScopeSearchDomainsSetupClassifiesMixedCase` requires case-insensitive classification while generated entries retain the corroborated suffix's spelling.
- `TestScopeSearchDomainsSparseLinuxConfiguration` passes nil/empty scoped input through `dns.Config.UseLibraryDNS` and checks both `SearchDomains` and `MatchDomains`.
- `TestIntegrationNamespaceRecoveryReplacesEmptyWorkload` sets both `nm.cfg.WorkloadNamespace` and `nm.dns.dnsConfig.WorkloadNamespace` to the legacy empty value. Its mixed-case search predicate requires default/kubevpn Service suffixes to be absent and the cluster-wide pair to remain, while retaining the single-empty-watcher and Service-state checks. A headless Service remains discovered but produces no hosts rows.

In `TestIntegrationNamespaceListRecovery`, replace the `recovered` predicate with:

```go
recovered := !failed &&
	slices.Equal(namespaces, []string{"kubevpn", "default"}) &&
	slices.Contains(search, "kubevpn.svc.cluster.local") &&
	!slices.Contains(search, "default.svc.cluster.local")
```

Keep the following existing assertions unchanged:

```go
if runtime.GOOS != "windows" {
	found := false
	for _, service := range services {
		if service.Namespace == "default" && service.Name == "details" {
			found = true
		}
	}
	recovered = recovered && found
}
```

This deliberately separates two expectations: `default` discovery recovers, but `default.svc.cluster.local` is not added as a bare-name search suffix.

- [ ] **Step 3: Run the search tests and verify the old behavior fails**

Run:

```bash
go test ./pkg/network -run '^(TestScopeSearchDomainsUsesOnlyWorkloadNamespace|TestIntegrationNamespaceListRecovery)$' -count=1 -v
```

Expected: compilation fails with `undefined: scopeSearchDomains`, proving the new search-scope behavior is not present.

- [ ] **Step 4: Filter inherited suffixes in one helper and use it in setup and recovery**

Add to `pkg/network/dns.go`:

```go
// inferKubernetesSearchDomains accepts a Service suffix only when both its
// standalone svc.<cluster-domain> entry and <cluster-domain> entry are present.
// This avoids treating an unrelated custom X.svc.* domain as Kubernetes state.
func inferKubernetesSearchDomains(search []string) (serviceSuffix, clusterDomain string) {
	for _, entry := range search {
		parts := strings.SplitN(entry, ".", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "svc") || parts[1] == "" {
			continue
		}
		for _, candidate := range search {
			if strings.EqualFold(candidate, parts[1]) {
				return entry, candidate
			}
		}
	}
	return "svc.cluster.local", "cluster.local"
}

func isNamespacedServiceSearchDomain(entry, serviceSuffix string) bool {
	if len(entry) <= len(serviceSuffix)+1 {
		return false
	}
	suffixOffset := len(entry) - len(serviceSuffix)
	if entry[suffixOffset-1] != '.' || !strings.EqualFold(entry[suffixOffset:], serviceSuffix) {
		return false
	}
	namespace := entry[:suffixOffset-1]
	return namespace != "" && !strings.Contains(namespace, ".")
}

func hasSearchDomain(search []string, candidate string) bool {
	for _, entry := range search {
		if strings.EqualFold(entry, candidate) {
			return true
		}
	}
	return false
}

// scopeSearchDomains replaces only namespace entries belonging to the validated
// Kubernetes Service suffix. Cluster-wide entries are synthesized when sparse
// resolver input omits them; unrelated custom X.svc.* entries remain untouched.
func scopeSearchDomains(search []string, workloadNamespace string) []string {
	serviceSuffix, clusterDomain := inferKubernetesSearchDomains(search)
	result := make([]string, 0, len(search)+3)
	inserted := false
	for _, entry := range search {
		if isNamespacedServiceSearchDomain(entry, serviceSuffix) {
			if !inserted && workloadNamespace != "" {
				result = append(result, workloadNamespace+"."+serviceSuffix)
				inserted = true
			}
			continue
		}
		result = append(result, entry)
	}
	if workloadNamespace != "" {
		candidate := workloadNamespace + "." + serviceSuffix
		if !hasSearchDomain(result, candidate) {
			result = append(result, candidate)
		}
	}
	if !hasSearchDomain(result, serviceSuffix) {
		result = append(result, serviceSuffix)
	}
	if !hasSearchDomain(result, clusterDomain) {
		result = append(result, clusterDomain)
	}
	return result
}
```

Change `ExtendSearchDomains` to use the same validated suffix and case-insensitive duplicate detection:

```go
serviceSuffix, _ := inferKubernetesSearchDomains(search)
// For each namespace, append namespace+"."+serviceSuffix only when
// hasSearchDomain(result, candidate) is false.
```

In `setupDNS`, keep the discovery list for watchers, resolver generation, and qualified hosts, but replace inherited search suffixes:

```go
namespaces, namespaceListErr := nm.listResolvableNamespaces(ctx)

// Discovery and bare-name search are separate policies. Other namespaces are
// reachable only through namespace-qualified names.
relovConf.Search = scopeSearchDomains(relovConf.Search, nm.cfg.WorkloadNamespace)
plog.G(ctx).Debugf("Using DNS search domains: %v", relovConf.Search)
```

Keep these existing assignments based on the full discovery list:

```go
nm.dns.namespaces = slices.Clone(namespaces)
Ns:               slices.Clone(namespaces),
ResolverServices: nm.listServicesForHosts(ctx, namespaces),
```

In `retryNamespaceDiscoveryWithWatcherContext`, use the same complete replacement logic and retain the existing retry block:

```go
search := scopeSearchDomains(config.Config.Search, nm.cfg.WorkloadNamespace)
if err := config.UpdateNamespaces(ctx, namespaces, search); err != nil {
	plog.G(ctx).Warnf("Failed to apply recovered DNS namespaces: %v; retrying in %s", err, ipWatcherRetryInterval)
	select {
	case <-time.After(ipWatcherRetryInterval):
	case <-ctx.Done():
	}
	continue
}
```

The full `namespaces` argument must remain in `UpdateNamespaces`: it is discovery/resolver state, not permission to add bare-name search suffixes.

- [ ] **Step 5: Run focused tests**

Run:

```bash
go test ./pkg/network -run '^(TestScopeSearchDomains|TestExtendSearchDomains|TestIntegrationNamespaceListRecovery|TestIntegrationNamespaceRecoveryReplacesEmptyWorkload)' -count=1 -v
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/kubevpn-network-linux.test ./pkg/network
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/kubevpn-network-windows.test.exe ./pkg/network
```

Expected: PASS on the host, with Linux/Windows test binaries cross-compiled when those platforms are unavailable. Cross-compilation is not evidence that platform-specific tests executed. The generic `ExtendSearchDomains` helper still accepts an explicit list; production search scoping removes only namespace entries matching the validated Kubernetes suffix.

- [ ] **Step 6: Commit the search-policy change and plan**

```bash
git add pkg/network/dns.go pkg/network/dns_test.go pkg/network/routes.go pkg/network/namespace_recovery_integration_test.go docs/superpowers/plans/2026-12-07-workload-namespace-dns.md
git commit -m "fix: scope DNS search domains to workload namespace"
```

---

### Task 2: Separate Bare and Qualified Hosts Entries

**Files:**
- Modify: `pkg/dns/dns.go:27-57,75-87,290-326,461-490`
- Modify: `pkg/network/dns.go:90-106`
- Test: `pkg/dns/services_integration_test.go`
- Test: `pkg/dns/namespace_update_integration_test.go`
- Test: `pkg/network/route_watcher_namespaces_integration_test.go`

**Interfaces:**
- Consumes: `scopeSearchDomains` from Task 1 and the unchanged per-namespace `UpdateServices(ctx, namespace, services)` discovery path.
- Produces: `dns.Config.WorkloadNamespace string` and `serviceHostDomains(service corev1.Service, workloadNamespace string) []string`.
- Bare `service` is emitted only when `service.Namespace == workloadNamespace`; `service.namespace` is emitted whenever namespace is non-empty. Empty legacy namespace/workload values retain bare-only behavior and never produce a trailing-dot domain.

- [ ] **Step 1: Add a failing multi-namespace hosts lifecycle test**

Add this helper and test to `pkg/dns/services_integration_test.go`:

```go
func managedServiceHostIP(t *testing.T, path, domain string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && lineHasDomain(line, domain) && strings.Contains(line, config.HostsKeyword) {
			return fields[0]
		}
	}
	return ""
}

func TestIntegrationServiceHostsScopeBareNamesToWorkloadNamespace(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.WorkloadNamespace = "kubevpn"
	c.Ns = []string{"kubevpn", "default"}

	c.UpdateServices(ctx, "kubevpn", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "kubevpn"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.50"},
	}})
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
	}})

	if got := managedServiceHostIP(t, path, "details"); got != "10.96.0.50" {
		t.Fatalf("bare details IP = %q, want workload IP 10.96.0.50", got)
	}
	if got := managedServiceHostIP(t, path, "details.kubevpn"); got != "10.96.0.50" {
		t.Fatalf("details.kubevpn IP = %q, want 10.96.0.50", got)
	}
	if got := managedServiceHostIP(t, path, "details.default"); got != "10.96.0.100" {
		t.Fatalf("details.default IP = %q, want 10.96.0.100", got)
	}

	// Removing the workload Service removes the bare name. It must not silently
	// transfer bare details to default/details.
	c.UpdateServices(ctx, "kubevpn", nil)
	assertManagedHostAbsent(t, path, c.TunName, "details")
	assertManagedHostAbsent(t, path, c.TunName, "details.kubevpn")
	if got := managedServiceHostIP(t, path, "details.default"); got != "10.96.0.100" {
		t.Fatalf("qualified default Service was not preserved: IP %q", got)
	}
}
```

Set the shared fixture's intended same-namespace owner so existing same-namespace tests remain meaningful:

```go
c := &Config{
	Lock:              &sync.Mutex{},
	TunName:           "test-services",
	WorkloadNamespace: "default",
}
```

- [ ] **Step 2: Run the new test and verify failure**

Run:

```bash
go test ./pkg/dns -run '^TestIntegrationServiceHostsScopeBareNamesToWorkloadNamespace$' -count=1 -v
```

Expected before implementation: compilation fails with `unknown field WorkloadNamespace in struct literal of type Config`, proving the new ownership policy is not present.

- [ ] **Step 3: Implement explicit WorkloadNamespace ownership**

Add to `dns.Config` next to `Ns`:

```go
// WorkloadNamespace owns bare Service names. Ns is the discovery set used for
// namespace-qualified resolution; it never overrides this explicit identity.
WorkloadNamespace string
```

Set it in `pkg/network/dns.go` when constructing `dns.Config`:

```go
nm.dns.dnsConfig = &dns.Config{
	Config:            relovConf,
	Ns:                slices.Clone(namespaces),
	WorkloadNamespace: nm.cfg.WorkloadNamespace,
	Services:          []v1.Service{},
	ResolverServices:  nm.listServicesForHosts(ctx, namespaces),
	TunName:           nm.device.tunName,
	Hosts:             nm.dns.extraHost,
	Lock:              nm.cfg.Lock,
	HowToGetExternalName: func(domain string) (string, error) {
		ip, err := resolveDomainViaClusterDNS(ctx, relovConf.Servers, domain)
		if err != nil {
			return "", err
		}
		return ip.String(), nil
	},
}
```

Add this helper to `pkg/dns/dns.go`:

```go
func serviceHostDomains(service corev1.Service, workloadNamespace string) []string {
	var domains []string
	if service.Namespace == workloadNamespace {
		domains = append(domains, service.Name)
	}
	if service.Namespace != "" {
		domains = append(domains, service.Name+"."+service.Namespace)
	}
	return domains
}
```

In `managedHostEntries`, remove the call to `preferServiceNamespaces` and emit every selected domain after resolving the Service IP:

```go
for _, service := range services {
	if strings.EqualFold(service.Name, "kubernetes") {
		continue
	}
	var ip net.IP
	if service.Spec.ClusterIP != "" {
		ip = net.ParseIP(service.Spec.ClusterIP)
	}
	if service.Spec.ExternalName != "" && c.HowToGetExternalName != nil {
		name, err := c.HowToGetExternalName(service.Spec.ExternalName)
		if err != nil {
			return nil, fmt.Errorf("resolve external name %q for service %s/%s: %w", service.Spec.ExternalName, service.Namespace, service.Name, err)
		}
		ip = net.ParseIP(name)
	}
	if ip == nil {
		continue
	}
	for _, domain := range serviceHostDomains(service, c.WorkloadNamespace) {
		desired = append(desired, Entry{IP: ip.String(), Domain: domain})
	}
}
```

Delete the now-unused `preferServiceNamespaces` function; its only caller was `managedHostEntries`. Keep exact-entry deduplication unchanged so repeated snapshots do not duplicate either bare or qualified rows.

Update the `UpdateNamespaces` comment to describe discovery rather than bare-name priority:

```go
// UpdateNamespaces atomically applies a recovered discovery namespace set and
// workload-scoped search domains. WorkloadNamespace, which owns bare hosts names,
// is immutable for the life of the connection.
```

- [ ] **Step 4: Update existing tests to the new explicit-domain contract**

Apply these exact expectation changes rather than deleting coverage:

- `TestIntegration_UpdateServicesHostsLifecycle`: after `web` arrives assert `web` and `web.default`; expected managed counts become 3 after the first snapshot, 3 after `later` replaces it, and 1 after all Services are deleted.
- `TestIntegrationUpdateServicesKeepsResolverServicesHostsOnly`: initially assert `details`, `details.default`, and `reviews.other`; do not assert bare `reviews`. After the live default snapshot assert `ratings`, `ratings.default`, and `reviews.other`, and assert both `details` and `details.default` are removed.
- `TestIntegrationUpdateServicesNamespaceIsolation`: assert `kubevpn-traffic-manager.kubevpn`, `details`, and `details.default`. After the kubevpn snapshot becomes empty, only the manager's qualified row is removed; default rows remain.
- `TestIntegrationHostsPreferWorkloadNamespaceForDuplicateServiceNames`: set `c.WorkloadNamespace = "kubevpn"`, expect 3 entries, and assert `details -> 10.96.0.50`, `details.kubevpn -> 10.96.0.50`, and `details.default -> 10.96.0.100`. Both ClusterIPs must remain because the qualified names are distinct.
- Rollback tests in `namespace_update_integration_test.go`: remove assertions that changing discovery order moves all addresses between `10.96.0.50` and `10.96.0.100`. Keep the exact `oldContent`, `oldHosts`, `oldSearch`, and `oldNamespaces` rollback comparisons. Assert qualified rows by domain (`details.default`/`details.kubevpn`) instead of asserting that one namespace's IP must be globally absent.

In `newRouteWatcherRuntimeWithStats`, initialize the new field:

```go
nm.dns.dnsConfig = &kubevpndns.Config{
	Config:            &miekgdns.ClientConfig{},
	Ns:                slices.Clone(namespaces),
	WorkloadNamespace: nm.cfg.WorkloadNamespace,
	Lock:              &sync.Mutex{},
	HostsFile:         hostsPath,
}
```

Update route-watcher acceptance as follows:

- `TestIntegrationRouteWatchersPreserveMultipleNamespaces`: require `details.default -> 10.96.0.100`, not bare `details`.
- `TestIntegrationRouteWatcherCancellationAndReconnectPreserveSibling`: use `sibling-after-cancel.default`, `details.default`, and `manager.kubevpn` for hosts assertions.
- `TestIntegrationRouteWatchersSameNameDeletionSelectsRemainingNamespace`: before deletion require bare `details -> 10.96.0.50` and `details.default -> 10.96.0.100`; after deleting `kubevpn/details`, require bare `details` to be absent and `details.default -> 10.96.0.100` to remain. Rename the test to `TestIntegrationRouteWatchersWorkloadDeletionDoesNotTransferBareName`.

- [ ] **Step 5: Run DNS and watcher tests**

Run:

```bash
go test ./pkg/dns ./pkg/network -count=1
```

Expected: PASS. In particular, no test may require bare `details` to move to `default/details` after `kubevpn/details` is deleted.

Also confirm the deleted helper has no callers:

```bash
rg 'preferServiceNamespaces' pkg || true
```

Expected: no output.

- [ ] **Step 6: Commit the hosts-policy change**

```bash
git add pkg/dns/dns.go pkg/dns/services_integration_test.go pkg/dns/namespace_update_integration_test.go pkg/network/dns.go pkg/network/route_watcher_namespaces_integration_test.go
git commit -m "fix: require namespace-qualified cross-namespace hosts"
```

---

### Task 3: Align Real-Cluster Acceptance and Design Documentation

**Files:**
- Modify: `pkg/handler/dns_hosts_integration_test.go`
- Modify: `pkg/handler/function_test.go:169-182,338-367`
- Modify: `pkg/handler/function_ssh_test.go:204-212,359-379`
- Modify: `docs/19-dns-resolution.md`
- Modify: `docs/44-server-side-route-discovery.md`
- Modify: `docs/46-server-side-cidr-dns-detection.md`
- Modify: `docs/superpowers/specs/2026-12-06-cross-namespace-dns-design.md`
- Modify: `docs/superpowers/plans/2026-12-06-cross-namespace-dns.md`
- Modify: `docs/superpowers/plans/2026-12-06-linux-dns-reliability.md`

**Interfaces:**
- Consumes: `dns.Config.WorkloadNamespace` and `service.namespace` hosts rows from Task 2.
- Produces: real-cluster acceptance that same-namespace bare names work, central/cross-namespace access uses qualified names, and documentation cannot reintroduce all-namespace bare-name search.

- [ ] **Step 1: Make hosts acceptance assert the requested domain**

Replace the helper in `pkg/handler/dns_hosts_integration_test.go` with this complete domain-aware version:

```go
func requireServiceHostsRecord(t *testing.T, serviceIP, domain string, dumpFailureDiagnostics func()) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for {
		content, err := os.ReadFile("/etc/hosts")
		if err == nil {
			for _, line := range strings.Split(string(content), "\n") {
				fields := strings.Fields(line)
				if strings.Contains(line, config.HostsKeyword) && len(fields) >= 2 && fields[0] == serviceIP && fields[1] == domain {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			dumpDNSResolverDiagnostics(t)
			if dumpFailureDiagnostics != nil {
				dumpFailureDiagnostics()
			}
			t.Fatalf("missing KubeVPN hosts record for %s -> %s: %v", domain, serviceIP, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
```

Keep `shortDomainEndpoint` explicitly bare:

```go
func shortDomainEndpoint(t *testing.T, serviceIP string, dumpFailureDiagnostics func()) string {
	requireServiceHostsRecord(t, serviceIP, "details", dumpFailureDiagnostics)
	return "http://details:9080/health"
}
```

Add this helper to the same integration-tagged file; `connStatus` is already shared by the handler integration tests:

```go
func activeWorkloadNamespace(t *testing.T) string {
	t.Helper()
	output, err := exec.Command("kubevpn", "status", "-o", "json").Output()
	if err != nil {
		t.Fatalf("read active workload namespace: %v", err)
	}
	var statuses connStatus
	if err := json.Unmarshal(output, &statuses); err != nil {
		t.Fatalf("decode status while reading workload namespace: %v", err)
	}
	for _, connection := range statuses.List {
		if connection != nil && connection.Status == "connected" {
			return connection.Namespace
		}
	}
	t.Fatal("no connected session while checking bare-name namespace")
	return ""
}
```

Add `encoding/json` to that file's imports.

- [ ] **Step 2: Run bare-name E2E only in the owning namespace and require qualified hosts elsewhere**

At the start of both `ut.shortDomainDetails` and `sshUt.shortDomainDetails`, add:

```go
if workloadNamespace := activeWorkloadNamespace(t); workloadNamespace != u.namespace {
	t.Skipf("bare details belongs to workload namespace %q, not Service namespace %q", workloadNamespace, u.namespace)
}
```

The existing bare-name health check remains unchanged after this guard, so default-namespace connections still prove `details` works.

Replace `ut.fullDomainDetails` with:

```go
func (u *ut) fullDomainDetails(t *testing.T) {
	app := "details"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	requireServiceHostsRecord(t, ip, "details."+u.namespace, func() { u.kubectl(t) })
	domains := []string{
		fmt.Sprintf("%s.%s.svc.cluster.local", app, u.namespace),
		fmt.Sprintf("%s.%s.svc", app, u.namespace),
		fmt.Sprintf("%s.%s", app, u.namespace),
	}
	for _, domain := range domains {
		endpoint := fmt.Sprintf("http://%s:%v/health", domain, 9080)
		u.healthChecker(t, endpoint, nil, "")
	}
}
```

Replace `sshUt.fullDomainDetails` with the same behavior and its existing diagnostics:

```go
func (u *sshUt) fullDomainDetails(t *testing.T) {
	app := "details"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	requireServiceHostsRecord(t, ip, "details."+u.namespace, func() {
		dumpClientDataPlaneLogs(t)
		u.kubectl(t)
	})
	domains := []string{
		fmt.Sprintf("%s.%s.svc.cluster.local", app, u.namespace),
		fmt.Sprintf("%s.%s.svc", app, u.namespace),
		fmt.Sprintf("%s.%s", app, u.namespace),
	}
	for _, domain := range domains {
		endpoint := fmt.Sprintf("http://%s:%v/health", domain, 9080)
		u.healthChecker(t, endpoint, nil, "")
	}
}
```

- [ ] **Step 3: Replace the canonical DNS design contract**

Replace the cross-namespace section of `docs/19-dns-resolution.md` with:

```markdown
## 6. Workload-Namespace and Explicit Cross-Namespace Resolution

KubeVPN scopes its own short-name additions to the connection's WorkloadNamespace.
It creates bare hosts rows only for Services in that namespace and adds no
other-namespace Service search prefixes. Initial setup and recovery retain the
WorkloadNamespace Service suffix plus the cluster-wide `svc.<cluster-domain>` and
`<cluster-domain>` entries. A Kubernetes suffix is accepted only when those two
cluster-wide entries corroborate each other case-insensitively; unrelated custom
`X.svc.*` domains are preserved. Sparse resolver input receives the standard
WorkloadNamespace, Service, and cluster-domain entries so explicit qualified names
continue to route to cluster DNS.

Standard Kubernetes search semantics remain intact, including the legal `svc`
namespace collision edge: a bare name can expand through `svc.<cluster-domain>` and
resolve a same-named Service in the `svc` namespace. This is standard suffix behavior,
not a cross-namespace alias added by KubeVPN. Use a fully qualified Service name when
resolution must be unambiguous.

For Linux/macOS hosts reconciliation, a Service in WorkloadNamespace produces both
`details` and `details.kubevpn` rows. A discovered Service in another namespace
produces only a qualified row such as `details.default`. Use `details.default`,
`details.default.svc`, or `details.default.svc.cluster.local` for explicit access.
Windows retains its single WorkloadNamespace watcher and likewise adds no
other-namespace Service search prefixes.
```

Update the hosts-management bullets in the same document to say that exact-entry deduplication covers bare and qualified rows, `WorkloadNamespace` is immutable for the connection, and `Ns` is discovery state rather than short-name priority.

In `docs/44-server-side-route-discovery.md` and `docs/46-server-side-cidr-dns-detection.md`, keep the discovery/recovery architecture but remove statements that discovered namespaces automatically receive search suffixes or bare hosts aliases. Point their resolution-policy references to `docs/19-dns-resolution.md` section 6.

- [ ] **Step 4: Mark the rejected all-namespace design as superseded**

Add this notice immediately after the title of `docs/superpowers/specs/2026-12-06-cross-namespace-dns-design.md` and both older DNS plan documents listed above:

```markdown
> **Superseded on 2026-12-07:** The all-namespace bare-name/search design below was
> reviewed and rejected. KubeVPN-added bare hosts aliases belong to the workload
> namespace and cross-namespace access uses explicit qualified names; standard
> Kubernetes cluster-wide suffix behavior remains. See
> `docs/19-dns-resolution.md` and
> `docs/superpowers/plans/2026-12-07-workload-namespace-dns.md`.
> The remainder is retained only as historical analysis, not implementation guidance.
```

This is required because the old goals and recovery assertions otherwise instruct a future implementer to restore the behavior this plan removes.

- [ ] **Step 5: Run the complete verification loop**

Run the no-cluster verification contract:

```bash
go test ./pkg/network -run '^(TestScopeSearchDomains|TestExtendSearchDomains|TestIntegrationNamespaceListRecovery|TestIntegrationNamespaceRecoveryReplacesEmptyWorkload)' -count=1 -v
go test ./pkg/dns ./pkg/network -count=1
go build ./...
go vet ./pkg/...
make ut-compile
make ut-no-cluster
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/kubevpn-network-linux.test ./pkg/network
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/kubevpn-network-windows.test.exe ./pkg/network
```

Expected: host-runnable commands PASS. Report exactly which platform-specific tests were only cross-compiled, and do not use an ambient kubeconfig. Real-cluster acceptance is a separate later activity requiring an explicitly supplied cluster; it is not claimed by this no-cluster verification.

- [ ] **Step 6: Commit acceptance and documentation alignment**

```bash
git add pkg/handler/dns_hosts_integration_test.go pkg/handler/function_test.go pkg/handler/function_ssh_test.go docs/19-dns-resolution.md docs/44-server-side-route-discovery.md docs/46-server-side-cidr-dns-detection.md docs/superpowers/specs/2026-12-06-cross-namespace-dns-design.md docs/superpowers/plans/2026-12-06-cross-namespace-dns.md docs/superpowers/plans/2026-12-06-linux-dns-reliability.md
git commit -m "test: align DNS acceptance with namespace semantics"
```
