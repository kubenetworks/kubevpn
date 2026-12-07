# Linux DNS Reliability Implementation Plan

> **Superseded on 2026-12-07:** The all-namespace bare-name/search design below was
> reviewed and rejected. The implemented contract is workload-only bare names and
> explicit namespace-qualified cross-namespace names; see
> `docs/19-dns-resolution.md` and
> `docs/superpowers/plans/2026-12-07-workload-namespace-dns.md`.
> The remainder is retained only as historical analysis, not implementation guidance.

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make Linux cross-namespace Kubernetes short-name resolution reliable and diagnosable without hijacking host DNS.

**Architecture:** `pkg/network` discovers resolvable namespaces and produces the search list; `pkg/dns/dns_linux.go` programs the per-TUN systemd-resolved configuration. Preserve split DNS and the legacy `systemd-resolve`/library fallbacks. Add evidence at namespace discovery, generate only Kubernetes Service suffixes, and verify the preferred `resolvectl` path by reading back the actual link configuration.

**Tech Stack:** Go 1.26+, `miekg/dns`, systemd-resolved (`resolvectl`, legacy `systemd-resolve`), tailscale DNS configurator, `fake.NewSimpleClientset`, Linux shell-based command fixtures, GitHub Actions minikube E2E.

## Global Constraints

- Never write the cluster nameserver into global `/etc/resolv.conf`; do not configure `~.` on the TUN.
- Keep `systemd-resolve` as a legacy compatibility entry point, not as an independent resolver implementation.
- Keep the tailscale library fallback and existing hosts-file behavior.
- Do not change existing `cmd/` command parameters, behavior, or output.
- Do not extend CI timeouts or treat a rerun as a fix.
- Do not add all-namespace Service short names to `/etc/hosts`; duplicate short names across namespaces remain search-order sensitive.
- Errors use lowercase text, no trailing punctuation, and `%w` when wrapping. Logging uses `plog.G(ctx)`.
- Every behavior change follows red-green TDD and uses real components where practical: fake Kubernetes clients for namespace discovery and executable fixtures for `resolvectl`.
- Real-cluster E2E is evidence only when the named test actually runs and passes; compilation, skips, and no-cluster tests are not E2E evidence.
- Commit each task separately. Before every commit run the affected tests and `git diff --check`.
- Push only after all local verification succeeds, using ordinary fast-forward push to the existing PR branch; never force push.

## File Structure

- `pkg/network/dns.go` — namespace discovery logging, final search-list diagnostics, and Service-suffix-only extension.
- `pkg/network/network_helpers_test.go` — Namespace List failure logging through a fake clientset and an injected API error.
- `pkg/network/dns_test.go` — realistic search-extension regression cases.
- `pkg/dns/dns_linux.go` — per-link `resolvectl` configuration and read-back verification.
- `pkg/dns/dns_linux_test.go` — Linux-only executable fixtures covering configuration, status parsing, and verification failures.
- `docs/19-dns-resolution.md` — final search-generation, compatibility, verification, and evidence contract.

---

### Task 1: Make Namespace Discovery and Search Configuration Observable

**Files:**
- Modify: `pkg/network/dns.go:64-70,108-121`
- Test: `pkg/network/network_helpers_test.go:159-246`
- Docs: `docs/19-dns-resolution.md:65-94,146-169`

**Interfaces:**
- Consumes: existing `Runtime.listResolvableNamespaces(context.Context) []string`, `ExtendSearchDomains([]string, []string) []string`, and `plog.WithLogger`.
- Produces: warning text containing `list namespaces for DNS search expansion failed` and debug text containing `using DNS search domains` plus the final list. Function signatures remain unchanged.

- [ ] **Step 1: Write a failing Namespace List error-log test**

Add imports for `bytes`, `errors`, `strings`, `github.com/sirupsen/logrus`, `k8s.io/apimachinery/pkg/runtime`, `k8s.io/client-go/testing` (alias `k8stesting`), and project `plog`. Add:

```go
func TestListResolvableNamespaces_LogsListError(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	clientset.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("injected namespace list failure")
	})
	nm := newNMWithFakeClient(clientset, "kubevpn")

	var output bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&output)
	logger.SetLevel(logrus.DebugLevel)
	logger.SetFormatter(&logrus.TextFormatter{DisableTimestamp: true})
	ctx := plog.WithLogger(context.Background(), logger)

	got := nm.listResolvableNamespaces(ctx)
	if len(got) != 1 || got[0] != "kubevpn" {
		t.Fatalf("fallback namespaces = %v, want [kubevpn]", got)
	}
	if !strings.Contains(output.String(), "list namespaces for DNS search expansion failed") ||
		!strings.Contains(output.String(), "injected namespace list failure") {
		t.Fatalf("missing namespace-list diagnostic: %s", output.String())
	}
}
```

- [ ] **Step 2: Run the test and verify RED**

Run:

```bash
go test ./pkg/network -run '^TestListResolvableNamespaces_LogsListError$' -count=1 -v
```

Expected: FAIL because the fallback namespace is returned without the warning.

- [ ] **Step 3: Add minimal diagnostics**

In `listResolvableNamespaces`, log the actual error before returning the workload-only fallback:

```go
	list, err := nm.cfg.Clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{Limit: 500})
	if err != nil {
		plog.G(ctx).Warnf("list namespaces for DNS search expansion failed: %v; using workload namespace %q only", err, nm.cfg.WorkloadNamespace)
		return ns
	}
```

Keep the existing namespace ordering and deduplication. Immediately after the existing extension call in `setupDNS`, add:

```go
	relovConf.Search = ExtendSearchDomains(relovConf.Search, ns)
	plog.G(ctx).Debugf("using DNS search domains on %s: %v", nm.device.tunName, relovConf.Search)
```

Do not add a readiness retry in this task; this change only exposes evidence.

- [ ] **Step 4: Run focused tests and verify GREEN**

Run:

```bash
gofmt -w pkg/network/dns.go pkg/network/network_helpers_test.go
go test ./pkg/network -run '^TestListResolvableNamespaces_' -count=1
go test ./pkg/network -run '^TestExtendSearchDomains$' -count=1
```

Expected: all commands exit 0. The new test logs the injected error while preserving `[kubevpn]`.

- [ ] **Step 5: Update diagnostics documentation and commit**

In `docs/19-dns-resolution.md`, state that Namespace List failures emit a warning and the final per-TUN search list is logged at debug level. Then run:

```bash
git diff --check
go test ./pkg/network -count=1
git add pkg/network/dns.go pkg/network/network_helpers_test.go docs/19-dns-resolution.md
git commit -m "fix: expose Linux DNS namespace diagnostics"
```

Expected: one commit containing only Task 1 files.

---

### Task 2: Generate Only Kubernetes Service Search Suffixes

**Files:**
- Modify: `pkg/network/dns.go:142-190`
- Test: `pkg/network/dns_test.go:199-273`
- Docs: `docs/19-dns-resolution.md:146-169`

**Interfaces:**
- Consumes: the diagnostics added in Task 1.
- Produces: unchanged public signature `ExtendSearchDomains(search []string, namespaces []string) []string`; original search entries remain in their original order, and each discovered namespace contributes only `<namespace>.svc.<cluster-domain>`.

- [ ] **Step 1: Add a realistic failing cross-namespace regression**

Add `reflect` to the test imports and add:

```go
func TestExtendSearchDomains_OnlyServiceSuffixes(t *testing.T) {
	search := []string{
		"kubevpn.svc.cluster.local",
		"svc.cluster.local",
		"cluster.local",
		"host.xx.internal.cloudapp.net",
	}
	got := ExtendSearchDomains(search, []string{"kubevpn", "default", "test"})
	want := []string{
		"kubevpn.svc.cluster.local",
		"svc.cluster.local",
		"cluster.local",
		"host.xx.internal.cloudapp.net",
		"default.svc.cluster.local",
		"test.svc.cluster.local",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("search domains = %v, want %v", got, want)
	}
	for _, forbidden := range []string{
		"default.cluster.local",
		"default.local",
		"default.xx.internal.cloudapp.net",
		"test.xx.internal.cloudapp.net",
	} {
		if slices.Contains(got, forbidden) {
			t.Errorf("unexpected non-Service search domain %q in %v", forbidden, got)
		}
	}
}

func TestExtendSearchDomains_CustomClusterDomain(t *testing.T) {
	got := ExtendSearchDomains(
		[]string{"kubevpn.svc.corp.internal", "svc.corp.internal"},
		[]string{"kubevpn", "default"},
	)
	want := []string{"kubevpn.svc.corp.internal", "svc.corp.internal", "default.svc.corp.internal"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("custom-domain search = %v, want %v", got, want)
	}
}
```

Add `slices` alongside `reflect` in the imports. In the existing `empty search uses default suffixes` case, replace `wantDomains` with only `default.svc.cluster.local`; remove the old `default.cluster.local` expectation because this task deliberately stops generating non-Service suffixes.

- [ ] **Step 2: Run the new tests and verify RED**

Run:

```bash
go test ./pkg/network -run '^(TestExtendSearchDomains_OnlyServiceSuffixes|TestExtendSearchDomains_CustomClusterDomain)$' -count=1 -v
```

Expected: the realistic test fails because the current implementation appends `default.cluster.local`, `default.local`, and host-derived suffixes. The custom-domain case must fail only if it exposes an additional mismatch; record its actual output rather than assuming it fails.

- [ ] **Step 3: Implement Service-suffix-only extension**

Replace the body of `ExtendSearchDomains` with:

```go
func ExtendSearchDomains(search []string, namespaces []string) []string {
	result := slices.Clone(search)
	seen := sets.New[string](result...)

	serviceSuffix := "svc.cluster.local"
	for _, domain := range search {
		normalized := strings.TrimSuffix(domain, ".")
		parts := strings.SplitN(normalized, ".", 2)
		if len(parts) == 2 && strings.HasPrefix(parts[1], "svc.") {
			serviceSuffix = parts[1]
			break
		}
	}
	for _, namespace := range namespaces {
		if namespace == "" {
			continue
		}
		candidate := namespace + "." + serviceSuffix
		if !seen.Has(candidate) {
			seen.Insert(candidate)
			result = append(result, candidate)
		}
	}
	return result
}
```

This preserves every original host entry, deduplicates existing cluster entries, adds the workload namespace only if it was absent, and never derives namespace domains from `cluster.local`, `local`, or host-specific suffixes.

- [ ] **Step 4: Run all extension and namespace tests**

Run:

```bash
gofmt -w pkg/network/dns.go pkg/network/dns_test.go
go test ./pkg/network -run '^TestExtendSearchDomains' -count=10
go test ./pkg/network -run '^TestListResolvableNamespaces_' -count=1
```

Expected: ten consecutive extension runs pass, including unchanged single-namespace behavior, deduplication, empty search, realistic host suffixes, and custom cluster domains.

- [ ] **Step 5: Update cross-namespace documentation and commit**

Replace the example in `docs/19-dns-resolution.md` with the exact rule `<namespace>.svc.<cluster-domain>`. Explicitly state that host search suffixes remain unchanged and do not produce `<namespace>.local` or `<namespace>.cloudapp.net` entries. Then run:

```bash
git diff --check
go test ./pkg/network -count=1
git add pkg/network/dns.go pkg/network/dns_test.go docs/19-dns-resolution.md
git commit -m "fix: scope namespace DNS search to service domains"
```

Expected: one commit containing only Task 2 changes on top of Task 1.

---

### Task 3: Verify Actual Per-Link Resolvectl State

**Files:**
- Modify: `pkg/dns/dns_linux.go:83-100`
- Test: `pkg/dns/dns_linux_test.go`
- Docs: `docs/19-dns-resolution.md:69-94`

**Interfaces:**
- Consumes: the final `miekgdns.ClientConfig.Search` produced by Task 2.
- Produces: `verifyResolvedDNS(context.Context, string, *miekgdns.ClientConfig) error`; the preferred `setupDnsByCmdResolvectl` returns an error when its configured DNS server or any search domain is absent from `resolvectl --no-pager status <tun>`.

- [ ] **Step 1: Add a real executable fixture and failing verification tests**

Append the following Linux-only test helper and tests. They execute the real setup function through a fake `resolvectl` binary, not a mocked Go function:

```go
func installResolvectlFixture(t *testing.T, status string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "${RESOLVECTL_CALLS:?}"
if [ "${1:-}" = "--no-pager" ]; then
  shift
fi
if [ "${1:-}" = "status" ]; then
  printf '%s\n' "${RESOLVECTL_STATUS:-}"
  exit "${RESOLVECTL_STATUS_EXIT:-0}"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "resolvectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RESOLVECTL_CALLS", calls)
	t.Setenv("RESOLVECTL_STATUS", status)
	return calls
}

func readResolvectlCalls(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestSetupDNSByResolvectl_ReadsBackLinkConfiguration(t *testing.T) {
	calls := installResolvectlFixture(t, "DNS Servers: 10.96.0.10\nDNS Domain: kubevpn.svc.cluster.local default.svc.cluster.local")
	config := &miekgdns.ClientConfig{
		Servers: []string{"10.96.0.10"},
		Search:  []string{"kubevpn.svc.cluster.local", "default.svc.cluster.local"},
	}
	if err := setupDnsByCmdResolvectl(context.Background(), "utun0", config); err != nil {
		t.Fatalf("valid per-link configuration was rejected: %v", err)
	}
	want := []string{
		"dns utun0 10.96.0.10",
		"domain utun0 kubevpn.svc.cluster.local default.svc.cluster.local",
		"--no-pager status utun0",
	}
	if got := readResolvectlCalls(t, calls); !reflect.DeepEqual(got, want) {
		t.Fatalf("resolvectl calls = %v, want %v", got, want)
	}
}

func TestSetupDNSByResolvectl_RejectsMissingSearchDomain(t *testing.T) {
	installResolvectlFixture(t, "DNS Servers: 10.96.0.10\nDNS Domain: kubevpn.svc.cluster.local")
	config := &miekgdns.ClientConfig{
		Servers: []string{"10.96.0.10"},
		Search:  []string{"kubevpn.svc.cluster.local", "default.svc.cluster.local"},
	}
	err := setupDnsByCmdResolvectl(context.Background(), "utun0", config)
	if err == nil || !strings.Contains(err.Error(), "default.svc.cluster.local") {
		t.Fatalf("missing-domain verification error = %v", err)
	}
}
```

Add imports for `context`, `os`, `path/filepath`, `reflect`, and `strings`.

- [ ] **Step 2: Run the executable tests and verify RED**

Run on Linux:

```bash
go test ./pkg/dns -run '^TestSetupDNSByResolvectl_' -count=1 -v
```

Expected: the success test fails because no status read-back occurs; the missing-domain test fails because setup currently returns nil.

On a non-Linux development host, run only the compile check and record that behavior execution is deferred:

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/kubevpn-dns-linux.test ./pkg/dns
```

Expected: compilation succeeds, but this is not a behavioral pass.

- [ ] **Step 3: Implement minimal read-back verification**

After the successful `resolvectl domain` call in `setupDnsByCmdResolvectl`, return the verification result:

```go
	if err != nil {
		plog.G(ctx).Debugf("Failed to exec cmd '%s': %s", strings.Join(cmd.Args, " "), string(output))
		return err
	}
	return verifyResolvedDNS(ctx, tunName, config)
```

Add:

```go
func verifyResolvedDNS(ctx context.Context, tunName string, config *miekgdns.ClientConfig) error {
	if len(config.Servers) == 0 {
		return fmt.Errorf("no DNS server found in pod resolv.conf")
	}
	cmd := exec.CommandContext(ctx, "resolvectl", "--no-pager", "status", tunName)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("read resolvectl status for %s: %w", tunName, err)
	}
	fields := make(map[string]bool)
	for _, field := range strings.Fields(string(output)) {
		field = strings.TrimSuffix(strings.Trim(field, ","), ".")
		fields[field] = true
	}
	if !fields[config.Servers[0]] {
		return fmt.Errorf("resolvectl link %s is missing DNS server %s", tunName, config.Servers[0])
	}
	for _, domain := range config.Search {
		normalized := strings.TrimSuffix(domain, ".")
		if !fields[normalized] {
			return fmt.Errorf("resolvectl link %s is missing search domain %s", tunName, normalized)
		}
	}
	plog.G(ctx).Debugf("verified DNS server and %d search domains on %s", len(config.Search), tunName)
	return nil
}
```

Do not strip a leading `~`: a routing-only domain is not equivalent to the requested search domain. A verification error returns from the preferred path so the existing legacy/library fallback sequence remains available. Do not change global resolver settings.

- [ ] **Step 4: Add status-command failure coverage and verify GREEN**

Append:

```go
func TestSetupDNSByResolvectl_ReportsStatusFailure(t *testing.T) {
	installResolvectlFixture(t, "")
	t.Setenv("RESOLVECTL_STATUS_EXIT", "1")
	config := &miekgdns.ClientConfig{Servers: []string{"10.96.0.10"}, Search: []string{"default.svc.cluster.local"}}
	if err := setupDnsByCmdResolvectl(context.Background(), "utun0", config); err == nil || !strings.Contains(err.Error(), "read resolvectl status") {
		t.Fatalf("status failure = %v, want read-back error", err)
	}
}
```

Run on Linux:

```bash
gofmt -w pkg/dns/dns_linux.go pkg/dns/dns_linux_test.go
go test ./pkg/dns -run '^TestSetupDNSByResolvectl_' -count=10
go test ./pkg/dns -run '^TestBuildLibraryOSConfig_' -count=1
```

Expected: ten consecutive executable-fixture runs pass, and the existing split-not-global library tests remain green.

- [ ] **Step 5: Document verification and commit**

In `docs/19-dns-resolution.md`, document that the preferred `resolvectl` path reads back `--no-pager status <tun>`, requires the selected DNS server and every search domain, and falls back on verification failure. State that legacy/library behavior remains best-effort. Then run:

```bash
git diff --check
go test ./pkg/dns -count=1
git add pkg/dns/dns_linux.go pkg/dns/dns_linux_test.go docs/19-dns-resolution.md
git commit -m "fix: verify Linux resolvectl DNS configuration"
```

Expected: one commit containing only Task 3 changes on top of Tasks 1–2.

---

### Task 4: Run Full Verification and Real-Cluster Acceptance

**Files:**
- No planned source changes; failures return to the task owning the observed behavior.
- Evidence: named local commands and GitHub Actions job/test results.

**Interfaces:**
- Consumes: all changes from Tasks 1–3.
- Produces: a verification report separating no-cluster tests, Linux executable tests, real-cluster E2E, and final CI.

- [ ] **Step 1: Run the required no-cluster verification loop in order**

Run:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Expected: every command exits 0. `make ut-compile` only type-checks integration-tagged tests; it does not execute real-cluster E2E.

- [ ] **Step 2: Exercise the real SSH central-deployment acceptance cases**

When a usable cluster and elevated VPN prerequisites are available, run the full suite with its existing ordered setup:

```bash
make ut
```

Expected: the following existing tests actually run and pass, rather than being absent or skipped:

```text
TestSSHFunctions/07-central-connect/centerCommonTest/shortDomainDetails
TestSSHFunctions/08-central-proxy/centerCommonTest/shortDomainDetails
TestSSHFunctions/09-central-proxy-mesh/commonTest/shortDomainDetails
TestFunctions/11-central-sync/statusNamespaces
```

Inspect the debug logs for:

```text
using DNS search domains
```

Confirm the list contains `default.svc.cluster.local` and does not contain `default.local` or a host-derived namespace suffix. If local prerequisites are unavailable, record `make ut` as not executed and use CI as the only real-cluster evidence.

- [ ] **Step 3: Push with fast-forward only and collect final CI evidence**

Run:

```bash
git status --short
git fetch origin feat/sync-dns-ci-improvements
git push origin HEAD:refs/heads/feat/sync-dns-ci-improvements
```

Expected: a normal fast-forward with no force. Do not push if any local verification failed or the worktree contains unrelated changes.

For the resulting head, record Coverage and Test/Linux job IDs and confirm the four E2E names above. A successful Windows job remains required, but Windows does not exercise systemd-resolved and must not be cited as Linux DNS evidence.

- [ ] **Step 4: Report outcomes without extrapolation**

The final report must list:

- commits created for Tasks 1–3;
- exact local commands and exit results;
- whether `make ut` actually ran;
- Coverage, Test/Linux, Windows, and macOS status by head SHA;
- any unexecuted or failed verification, with logs and remaining diagnosis.

Do not claim that DNS is fixed solely because a rerun became green. Acceptance requires the final search-list evidence and the named short-domain cases on the final head.

## Self-Review

- Spec coverage: diagnostics map to Task 1; safe namespace expansion maps to Task 2; actual `resolvectl` state verification maps to Task 3; compatibility and split DNS are global constraints; real E2E and CI evidence map to Task 4.
- Type consistency: existing `listResolvableNamespaces`, `ExtendSearchDomains`, and `setupDnsByCmdResolvectl` signatures remain unchanged; the only new helper is `verifyResolvedDNS(context.Context, string, *miekgdns.ClientConfig) error`.
- Test consistency: the fixture uses the exact command sequence `--no-pager status <tun>` produced by the implementation, and status parsing treats routing-only `~domain` as distinct from a search domain.
- Placeholder scan: all implementation and test steps contain concrete code, commands, and expected outcomes; no deferred code or unspecified test steps remain.
