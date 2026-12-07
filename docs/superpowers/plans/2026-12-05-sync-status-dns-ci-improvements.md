# Sync Namespace, DNS Expansion, and CI Improvements Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Correct per-session Sync namespaces, eliminate redundant DNS search expansion for already-qualified cluster names, prove real two-user header routing, and bound CI Pod readiness waits.

**Architecture:** Keep each change small and independent. Propagate Sync workload namespaces through the existing read-only status snapshot; make DNS candidate generation suffix-aware without changing resolver concurrency or caching; exercise two real CLI users against one workload in the existing E2E suite; replace the unbounded macOS wait loop with a testable script.

**Tech Stack:** Go 1.26+, client-go, miekg/dns, Cobra CLI, os/exec, GitHub Actions, Bash, `sigs.k8s.io/yaml`.

## Global Constraints

- Existing CLI parameters, behavior, and output contracts must not change except for correcting the SyncSession namespace value itself.
- Do not change `cmd/` files, generated protobuf files, OwnerID generation, DHCP identity, node-agent routing, DNS caching, singleflight, or fan-out behavior.
- Tests needing a real cluster use `//go:build integration`; all other tests must run without a kubeconfig.
- No-cluster tests must use fake clients, `httptest`, temporary files, or local subprocesses; never use the ambient kubeconfig.
- Integration tests must be multi-phase and use real production components, not isolated mock-only assertions.
- Use `plog.G(ctx)` for production logging and `%w` for wrapped errors. Do not swallow cleanup errors.
- One logical change per commit. Run `go build ./...` before other verification after every implementation change.
- Before implementation, read `docs/07-namespace-model.md`, `docs/19-dns-resolution.md`, `docs/26-sync-mode.md`, `docs/05-owner-id.md`, `docs/43-macos-ci-apiserver-flakiness.md`, and `docs/55-node-hosted-agent.md`.
- Do not start implementation on `master`; create a feature branch from the merged master before Task 1.

---

### Task 1: Preserve each SyncSession's workload namespace in status

**Files:**
- Modify: `pkg/handler/connection.go`
- Modify: `pkg/handler/connect.go`
- Modify: `pkg/handler/sync_sessions_test.go`
- Modify: `pkg/daemon/action/status.go`
- Modify: `pkg/daemon/action/status_test.go`
- Create: `pkg/handler/mode_sync_namespace_integration_test.go`
- Modify: `pkg/handler/function_test.go`
- Modify: `docs/07-namespace-model.md`
- Modify: `docs/26-sync-mode.md`

**Interfaces:**
- Consumes: existing `SyncOptions.WorkloadNamespace`, `ConnectOptions.StatusSnapshot`, and `buildProxyAndSyncStatus`.
- Produces: `handler.SyncStatus.WorkloadNamespace string`, populated per session and consumed only for RPC status presentation. Empty legacy values fall back to the connection namespace.
- New E2E imports: `appsv1 "k8s.io/api/apps/v1"`, `corev1 "k8s.io/api/core/v1"`, `apierrors "k8s.io/apimachinery/pkg/api/errors"`, `metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"`, plus `context`, `encoding/json`, `fmt`, `os/exec`, `path/filepath`, `testing`, and `time`.

- [ ] **Step 1: Add failing no-cluster tests for two sessions in different namespaces**

Add this standalone test to `pkg/handler/sync_sessions_test.go`:

```go
func TestControlSessionStatusPreservesSyncNamespaces(t *testing.T) {
    client := fake.NewSimpleClientset(&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
        Name: config.ConfigMapPodTrafficManager, Namespace: "manager",
    }})
    c := &ConnectOptions{ManagerNamespace: "manager", SessionBase: SessionBase{K8sClient: K8sClient{clientset: client}}}
    defer c.getConfigMapStore().Stop()
    if err := c.EnsureConfigMapSynced(context.Background()); err != nil {
        t.Fatal(err)
    }
    c.SetSyncSession("session-a", &SyncOptions{
        WorkloadNamespace: "team-a", Workloads: []string{"deployments/z"},
        TargetWorkloadNames: map[string]string{"deployments/z": "deployments/z-sync-a"},
    })
    c.SetSyncSession("session-b", &SyncOptions{
        WorkloadNamespace: "team-b", Workloads: []string{"deployments/a"},
        TargetWorkloadNames: map[string]string{"deployments/a": "deployments/a-sync-b"},
    })

    snapshot, err := c.StatusSnapshot(context.Background())
    if err != nil {
        t.Fatal(err)
    }
    if len(snapshot.Syncs) != 2 {
        t.Fatalf("sync count = %d, want 2", len(snapshot.Syncs))
    }
    if snapshot.Syncs[0].WorkloadNamespace != "team-a" || snapshot.Syncs[1].WorkloadNamespace != "team-b" {
        t.Fatalf("per-session namespaces = %q, %q", snapshot.Syncs[0].WorkloadNamespace, snapshot.Syncs[1].WorkloadNamespace)
    }
    snapshot.Syncs[0].WorkloadNamespace = "mutated"
    again, err := c.StatusSnapshot(context.Background())
    if err != nil {
        t.Fatal(err)
    }
    if again.Syncs[0].WorkloadNamespace != "team-a" {
        t.Fatalf("snapshot aliases session namespace: %q", again.Syncs[0].WorkloadNamespace)
    }
}
```

Add this test to `pkg/daemon/action/status_test.go`:

```go
func TestBuildProxyAndSyncStatus_UsesPerSessionNamespace(t *testing.T) {
    conn := statusSnapshotConnection{
        ConnectOptions: &handler.ConnectOptions{WorkloadNamespace: "connection-ns"},
        syncs: []handler.SyncStatus{
            {WorkloadNamespace: "team-a", Workloads: []string{"deployments.apps/a"}},
            {WorkloadNamespace: "team-b", Workloads: []string{"deployments.apps/b"}},
        },
    }
    _, syncs, err := buildProxyAndSyncStatus(context.Background(), conn)
    if err != nil {
        t.Fatal(err)
    }
    if len(syncs) != 2 || syncs[0].Namespace != "team-a" || syncs[1].Namespace != "team-b" {
        t.Fatalf("sync namespaces = %+v, want team-a and team-b", syncs)
    }
}

func TestBuildProxyAndSyncStatus_LegacyEmptyNamespaceFallsBack(t *testing.T) {
    conn := statusSnapshotConnection{
        ConnectOptions: &handler.ConnectOptions{WorkloadNamespace: "connection-ns"},
        syncs: []handler.SyncStatus{{Workloads: []string{"deployments.apps/a"}}},
    }
    _, syncs, err := buildProxyAndSyncStatus(context.Background(), conn)
    if err != nil {
        t.Fatal(err)
    }
    if len(syncs) != 1 || syncs[0].Namespace != "connection-ns" {
        t.Fatalf("legacy namespace = %+v, want connection-ns", syncs)
    }
}
```

- [ ] **Step 2: Run the no-cluster tests and record RED**

Run:

```bash
go test ./pkg/handler ./pkg/daemon/action -run 'TestControlSessionStatusPreservesSyncNamespaces|TestBuildProxyAndSyncStatus_UsesPerSessionNamespace|TestBuildProxyAndSyncStatus_LegacyEmptyNamespaceFallsBack' -count=1
```

Expected: compilation fails because `handler.SyncStatus.WorkloadNamespace` does not exist. This proves the test requires the new propagation contract.

- [ ] **Step 3: Add the real-cluster cross-namespace E2E scenario before changing production code**

Create `pkg/handler/mode_sync_namespace_integration_test.go` with `//go:build integration`. Add a helper that copies the existing `authors` Deployment and Service into a second namespace without copying server-assigned identity:

```go
func prepareAuthorsNamespace(t *testing.T, u *ut, namespace string) {
    t.Helper()
    ctx := context.Background()
    _, err := u.clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
        ObjectMeta: metav1.ObjectMeta{Name: namespace},
    }, metav1.CreateOptions{})
    if err != nil && !apierrors.IsAlreadyExists(err) {
        t.Fatal(err)
    }
    t.Cleanup(func() {
        _ = u.clientset.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{})
    })

    deployment, err := u.clientset.AppsV1().Deployments(u.namespace).Get(ctx, "authors", metav1.GetOptions{})
    if err != nil {
        t.Fatal(err)
    }
    deployment = deployment.DeepCopy()
    deployment.ObjectMeta = metav1.ObjectMeta{
        Name: deployment.Name, Namespace: namespace,
        Labels: deployment.Labels, Annotations: deployment.Annotations,
    }
    deployment.Status = appsv1.DeploymentStatus{}
    if _, err = u.clientset.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
        t.Fatal(err)
    }

    service, err := u.clientset.CoreV1().Services(u.namespace).Get(ctx, "authors", metav1.GetOptions{})
    if err != nil {
        t.Fatal(err)
    }
    service = service.DeepCopy()
    service.ObjectMeta = metav1.ObjectMeta{
        Name: service.Name, Namespace: namespace,
        Labels: service.Labels, Annotations: service.Annotations,
    }
    service.Spec.ClusterIP = ""
    service.Spec.ClusterIPs = nil
    service.Status = corev1.ServiceStatus{}
    if _, err = u.clientset.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
        t.Fatal(err)
    }

    rolloutCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
    defer cancel()
    cmd := exec.CommandContext(rolloutCtx, "kubectl", "-n", namespace, "rollout", "status", "deployment/authors", "--timeout=4m")
    if output, err := cmd.CombinedOutput(); err != nil {
        t.Fatalf("authors rollout in %s: %v\n%s", namespace, err, output)
    }
}
```

Add the scenario in the same file. It deliberately creates simultaneous default-namespace and second-namespace sessions, then checks each entry independently:

```go
func (u *ut) checkCrossNamespaceSyncStatus(t *testing.T) {
    const otherNamespace = "sync-status-e2e"
    u.kubevpnSyncWithFullProxy(t)
    prepareAuthorsNamespace(t, u, otherNamespace)

    path := u.writeTempFile(t)
    args := []string{
        "sync", "deploy/authors", "--namespace", otherNamespace,
        "--sync", fmt.Sprintf("%s:/app/test", filepath.Dir(path)),
        "-c", "authors", "--target-image", "ghcr.io/kubenetworks/authors:latest",
    }
    runSyncCommand(t, context.Background(), u.clientset, args)

    output, err := exec.Command("kubevpn", "status", "-o", "json").Output()
    if err != nil {
        t.Fatal(err)
    }
    var statuses connStatus
    if err = json.Unmarshal(output, &statuses); err != nil {
        t.Fatal(err)
    }
    found := map[string]bool{}
    for _, connection := range statuses.List {
        for _, sync := range connection.SyncList {
            if sync.Workload == "deploy/authors" {
                found[sync.Namespace] = true
            }
        }
    }
    if !found[u.namespace] || !found[otherNamespace] {
        t.Fatalf("cross-namespace sync status namespaces = %v, want %s and %s; output=%s", found, u.namespace, otherNamespace, output)
    }

    for _, namespace := range []string{u.namespace, otherNamespace} {
        cmd := exec.Command("kubevpn", "unsync", "deploy/authors", "--namespace", namespace)
        if output, err := cmd.CombinedOutput(); err != nil {
            t.Fatalf("unsync in %s: %v\n%s", namespace, err, output)
        }
    }
}
```

Register it in `TestFunctions` before `11-central-sync/kubevpnQuit`:

```go
t.Run("11-central-sync/statusNamespaces", u.checkCrossNamespaceSyncStatus)
```

- [ ] **Step 4: Run the E2E test against the selected remote context and record RED**

Use the remote test cluster explicitly; do not use the unreachable local `orbstack` context:

```bash
kubectl config use-context kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027
E2E_RUN='^TestFunctions$/11-central-sync/statusNamespaces$' make ut
```

Expected: both Sync entries use the connection namespace, so `found` does not contain both namespaces. If clone creation itself fails, stop and diagnose the fixture rather than weakening the status assertion.

- [ ] **Step 5: Implement namespace propagation and per-session rendering**

Add the field in `pkg/handler/connection.go`:

```go
type SyncStatus struct {
    WorkloadNamespace   string
    Workloads           []string
    RequestWorkloads    []string
    Headers             map[string]string
    TargetWorkloadNames map[string]string
    SyncthingGUIAddr    string
}
```

Populate it in `pkg/handler/connect.go` inside the existing sorted session loop:

```go
status.Syncs = append(status.Syncs, SyncStatus{
    WorkloadNamespace: s.WorkloadNamespace,
    Workloads: slices.Clone(s.Workloads), RequestWorkloads: slices.Clone(s.RequestWorkloads), Headers: maps.Clone(s.Headers),
    TargetWorkloadNames: maps.Clone(s.TargetWorkloadNames), SyncthingGUIAddr: s.GetSyncthingGUIAddr(),
})
```

Replace connection-level namespace assignment in `pkg/daemon/action/status.go`:

```go
namespace = sync.WorkloadNamespace
if namespace == "" && connect != nil {
    namespace = connect.GetWorkloadNamespace()
}
```

Keep `connectionID`, `cluster`, `kubeconfig`, canonical clone lookup, and `RequestWorkloads` behavior unchanged.

- [ ] **Step 6: Document the namespace contract**

Append to `docs/07-namespace-model.md` under Sync Mode Propagation:

```markdown
Each `SyncSession` also has its own `WorkloadNamespace`. Status rendering must use
`SyncOptions.WorkloadNamespace` propagated through the read-only `SyncStatus`
snapshot, not the connection's namespace. The connection namespace is only a
compatibility fallback for snapshots created before this field existed.
```

Append to `docs/26-sync-mode.md` in the RPC flow section:

```markdown
Status preserves each session's target namespace independently. Two simultaneous
sessions may therefore show different namespaces even when their source aliases
are identical; clone lookup remains keyed by canonical source.
```

- [ ] **Step 7: Verify and commit**

Run:

```bash
go build ./...
go vet ./pkg/handler ./pkg/daemon/action
go test ./pkg/handler ./pkg/daemon/action -count=1
E2E_RUN='^TestFunctions$/11-central-sync/statusNamespaces$' make ut
git diff --check
```

Expected: all commands pass. Commit:

```bash
git add pkg/handler/connection.go pkg/handler/connect.go pkg/handler/sync_sessions_test.go \
  pkg/daemon/action/status.go pkg/daemon/action/status_test.go \
  pkg/handler/mode_sync_namespace_integration_test.go pkg/handler/function_test.go \
  docs/07-namespace-model.md docs/26-sync-mode.md
git commit -m "fix: preserve sync session namespaces in status"
```

---

### Task 2: Avoid redundant DNS expansion for already-qualified cluster names

**Files:**
- Modify: `pkg/dns/forward_server.go`
- Modify: `pkg/dns/forward_server_test.go`
- Modify: `pkg/dns/forward_server_cache_test.go`
- Modify: `docs/19-dns-resolution.md`

**Interfaces:**
- Consumes: existing `fix(name string, suffix []string) []string` and `forwardDNS.Search`.
- Produces: the same function signature and candidate ordering for short names; only names already ending in a configured suffix are short-circuited.
- Add `reflect` to `pkg/dns/forward_server_test.go` imports; `sync/atomic` and `miekgdns` are already used by the cache test file.

- [ ] **Step 1: Replace the FQDN test and add short-name/fallback tests**

Replace `TestFixFQDN` in `pkg/dns/forward_server_test.go`:

```go
func TestFixFQDN(t *testing.T) {
    result := fix("myservice.default.svc.cluster.local.", []string{"default.svc.cluster.local"})
    expected := []string{"myservice.default.svc.cluster.local."}
    if !reflect.DeepEqual(result, expected) {
        t.Fatalf("fix FQDN = %v, want only %v", result, expected)
    }
}
```

Add:

```go
func TestFixShortNameWithRootDotStillExpands(t *testing.T) {
    result := fix("kubevpn-traffic-manager.", []string{"default.svc.cluster.local", "svc.cluster.local"})
    expected := []string{
        "kubevpn-traffic-manager.",
        "kubevpn-traffic-manager.default.svc.cluster.local.",
        "kubevpn-traffic-manager.svc.cluster.local.",
    }
    if !reflect.DeepEqual(result, expected) {
        t.Fatalf("short name expansion = %v, want %v", result, expected)
    }
}

func TestFixUnmatchedDomainKeepsFallback(t *testing.T) {
    result := fix("example.com.", []string{"default.svc.cluster.local"})
    expected := []string{"example.com.", "example.com.default.svc.cluster.local."}
    if !reflect.DeepEqual(result, expected) {
        t.Fatalf("unmatched expansion = %v, want %v", result, expected)
    }
}

func TestFixSuffixMatchIsCaseInsensitive(t *testing.T) {
    result := fix("MyService.Default.SVC.Cluster.Local.", []string{"default.svc.cluster.local"})
    expected := []string{"MyService.Default.SVC.Cluster.Local."}
    if !reflect.DeepEqual(result, expected) {
        t.Fatalf("case-insensitive suffix match = %v, want %v", result, expected)
    }
}
```

Add a real UDP upstream-count test to `pkg/dns/forward_server_cache_test.go`:

```go
func TestServeDNS_QualifiedNameDoesNotRefanout(t *testing.T) {
    const qualified = "authors.default.svc.cluster.local."
    host, port, count := startMockUpstream(t, func(w miekgdns.ResponseWriter, r *miekgdns.Msg) {
        msg := new(miekgdns.Msg)
        msg.SetReply(r)
        if r.Question[0].Name == qualified {
            rr, _ := miekgdns.NewRR(qualified + " 60 IN A 10.96.0.10")
            msg.Answer = []miekgdns.RR{rr}
        } else {
            msg.Rcode = miekgdns.RcodeNameError
        }
        _ = w.WriteMsg(msg)
    })
    s := newTestServer(host, port, "default.svc.cluster.local", "svc.cluster.local")
    response := doQuery(s, qualified, miekgdns.TypeA)
    if response == nil || len(response.Answer) != 1 {
        t.Fatalf("qualified response = %+v", response)
    }
    if got := atomic.LoadInt64(count); got != 1 {
        t.Fatalf("qualified name produced %d upstream queries, want 1", got)
    }
}
```

- [ ] **Step 2: Run DNS tests and record RED**

Run:

```bash
go test ./pkg/dns -run 'TestFixFQDN|TestFixShortNameWithRootDotStillExpands|TestFixUnmatchedDomainKeepsFallback|TestFixSuffixMatchIsCaseInsensitive|TestServeDNS_QualifiedNameDoesNotRefanout' -count=1
```

Expected: FQDN tests return additional suffixed candidates; the UDP test reports more than one upstream query. Short-name and unmatched-domain tests already pass and must remain unchanged through implementation.

- [ ] **Step 3: Implement suffix-aware candidate generation**

Replace `fix` in `pkg/dns/forward_server.go`:

```go
func fix(name string, suffix []string) []string {
    for strings.HasSuffix(name, ".") {
        name = strings.TrimSuffix(name, ".")
    }
    bare := name + "."
    lowerName := strings.ToLower(name)
    for _, search := range suffix {
        normalized := strings.Trim(strings.ToLower(search), ".")
        if normalized != "" && name != search && strings.HasSuffix(lowerName, "."+normalized) {
            return []string{bare}
        }
    }

    result := []string{bare}
    for _, search := range suffix {
        result = append(result, fmt.Sprintf("%s.%s.", name, search))
    }
    return result
}
```

The `name != search` guard preserves the existing behavior for a name equal to the entire search suffix. Do not change `resolve`, cache keys, timeout handling, singleflight, or fan-out code.

- [ ] **Step 4: Document the precise expansion rule**

Replace the search expansion sentence in `docs/19-dns-resolution.md` §3 step 3 with:

```markdown
Short names expand with every configured search suffix and fan out concurrently.
A name already ending in a configured suffix (for example,
`my-svc.default.svc.cluster.local`) is treated as qualified and queried only once;
trailing dots alone do not suppress expansion, so single-label names such as
`kubevpn-traffic-manager.` retain their existing search behavior. Names not matching
any configured suffix retain the existing fallback expansion.
```

- [ ] **Step 5: Verify and commit**

Run:

```bash
go build ./...
go vet ./pkg/dns
go test ./pkg/dns -count=1
git diff --check
```

Expected: all DNS tests pass, including existing cache, cancellation, negative-cache, and singleflight tests. Commit:

```bash
git add pkg/dns/forward_server.go pkg/dns/forward_server_test.go pkg/dns/forward_server_cache_test.go docs/19-dns-resolution.md
git commit -m "fix: avoid redundant DNS search expansion"
```

---

### Task 3: Add real two-user proxy routing coverage to GitHub CI

**Files:**
- Create: `pkg/handler/multiuser_proxy_integration_test.go`
- Modify: `pkg/handler/function_test.go`
- Modify: `docs/05-owner-id.md`

**Interfaces:**
- Consumes: the existing `TestFunctions` cluster, real `kubevpn` binary, independent HOME directories, OwnerID rules, and `ut.healthChecker`.
- Produces: a characterization test proving two separate CLI users can proxy one workload with different headers and leave independently. No production interface changes are planned.
- New E2E imports: `context`, `fmt`, `net/http`, `os`, `os/exec`, `sort`, `testing`, `time`, `clientcmd "k8s.io/client-go/tools/clientcmd"`, `metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"`, `sigs.k8s.io/yaml`, and the existing project `config` and `controlplane` packages.

- [ ] **Step 1: Add the two-process, two-HOME characterization test**

Create `pkg/handler/multiuser_proxy_integration_test.go` with `//go:build integration` and these helpers:

```go
func runKubevpnAs(t *testing.T, home string, args ...string) {
    t.Helper()
    ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
    defer cancel()
    cmd := exec.CommandContext(ctx, "kubevpn", args...)
    cmd.Env = append(os.Environ(),
        "HOME="+home,
        "KUBECONFIG="+clientcmd.RecommendedHomeFile,
    )
    cmd.Stdout = os.Stdout
    cmd.Stderr = os.Stderr
    if err := cmd.Run(); err != nil {
        t.Fatalf("kubevpn %v with HOME=%s: %v", args, home, err)
    }
}

func startUserHTTPServer(t *testing.T, address, body string) {
    t.Helper()
    mux := http.NewServeMux()
    mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
        _, _ = w.Write([]byte(body))
    })
    go func() {
        if err := http.ListenAndServe(address, mux); err != nil {
            panic(err)
        }
    }()
}

func proxyOwnerIDs(t *testing.T, u *ut) []string {
    t.Helper()
    cm, err := u.clientset.CoreV1().ConfigMaps(u.namespace).Get(
        context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
    if err != nil {
        t.Fatal(err)
    }
    var virtuals []controlplane.Virtual
    if err = yaml.Unmarshal([]byte(cm.Data[config.KeyEnvoy]), &virtuals); err != nil {
        t.Fatal(err)
    }
    var owners []string
    for _, virtual := range virtuals {
        if virtual.UID != "deployments.apps.reviews" {
            continue
        }
        for _, rule := range virtual.Rules {
            owners = append(owners, rule.OwnerID)
        }
    }
    sort.Strings(owners)
    return owners
}
```

Add the scenario as `func (u *ut) multiUserProxyRoutes(t *testing.T)`:

```go
func (u *ut) multiUserProxyRoutes(t *testing.T) {
    homeA, homeB := t.TempDir(), t.TempDir()
    runKubevpnAs(t, homeA, "connect", "--debug")
    runKubevpnAs(t, homeB, "connect", "--debug")
    t.Cleanup(func() {
        runKubevpnAs(t, homeA, "disconnect")
        runKubevpnAs(t, homeB, "disconnect")
    })

    startUserHTTPServer(t, "127.0.0.1:19080", `{"status":"alice local"}`)
    startUserHTTPServer(t, "127.0.0.1:29080", `{"status":"bob local"}`)
    runKubevpnAs(t, homeA, "proxy", "deployments/reviews", "--headers", "env=alice", "--portmap", "9080:19080")
    runKubevpnAs(t, homeB, "proxy", "deployments/reviews", "--headers", "env=bob", "--portmap", "9080:29080")

    owners := proxyOwnerIDs(t, u)
    if len(owners) != 2 || owners[0] == owners[1] {
        t.Fatalf("OwnerIDs = %v, want two distinct users", owners)
    }

    endpoint := fmt.Sprintf("http://reviews.%s.svc.cluster.local:9080/health", u.namespace)
    u.meshHealthChecker(t, endpoint, map[string]string{"env": "alice"}, "alice local")
    u.meshHealthChecker(t, endpoint, map[string]string{"env": "bob"}, "bob local")
    u.meshHealthChecker(t, endpoint, nil, remote)

    runKubevpnAs(t, homeA, "leave", "deployments/reviews")
    u.meshHealthChecker(t, endpoint, map[string]string{"env": "bob"}, "bob local")
    u.meshHealthChecker(t, endpoint, nil, remote)

    owners = proxyOwnerIDs(t, u)
    if len(owners) != 1 {
        t.Fatalf("OwnerIDs after Alice leaves = %v, want only Bob", owners)
    }
}
```

Register the scenario immediately after `01-connect/init` in `TestFunctions`, before the ordinary single-user connection starts:

```go
t.Run("01-connect/multiUserProxyRoutes", u.multiUserProxyRoutes)
```

The cleanup uses `disconnect`, not `quit`, so Alice cannot tear down Bob's shared root daemon. Both `KUBECONFIG` values point to the original runner kubeconfig because each new HOME intentionally has no kubeconfig file.

- [ ] **Step 2: Run the new test as a baseline characterization**

Run on Linux against the selected remote context:

```bash
kubectl config use-context kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027
E2E_RUN='^TestFunctions$/01-connect/multiUserProxyRoutes$' make ut
```

This is new coverage of existing behavior, so no artificial RED is required. Expected: two distinct OwnerIDs and all header/origin/leave assertions pass. If the test fails, stop and diagnose the real routing defect; do not weaken assertions, share HOME directories, or replace the two real users with fake sessions.

- [ ] **Step 3: Document the process-level coverage**

Add to `docs/05-owner-id.md` §5:

```markdown
`TestFunctions/01-connect/multiUserProxyRoutes` launches two real `kubevpn`
processes with independent HOME directories and OwnerIDs. Both proxy the same
workload with different headers and port maps. The test proves header A/B routing,
unmatched origin return, and Bob remaining unaffected after Alice leaves. It runs
in the normal Linux/macOS E2E suites and complements the fake-ConfigMap multi-user tests.
```

- [ ] **Step 4: Verify and commit**

Run:

```bash
go build ./...
go vet ./pkg/handler
make ut-compile
E2E_RUN='^TestFunctions$/01-connect/multiUserProxyRoutes$' make ut
git diff --check
```

Expected: build and the real two-user scenario pass. Commit:

```bash
git add pkg/handler/multiuser_proxy_integration_test.go pkg/handler/function_test.go docs/05-owner-id.md
git commit -m "test: verify multi-user proxy routing end to end"
```

---

### Task 4: Bound macOS Pod readiness waits with a testable script

**Files:**
- Create: `build/ci/wait_for_pods.sh`
- Create: `pkg/wait_for_pods_test.go`
- Modify: `.github/workflows/test.yml`
- Modify: `docs/43-macos-ci-apiserver-flakiness.md`

**Interfaces:**
- Consumes: `POD_WAIT_DEADLINE_SECONDS` (default `900`) and `POD_WAIT_INTERVAL_SECONDS` (default `30`) from the script environment.
- Produces: exit `0` when all Pods become Ready; exit `1` with Pod diagnostics when the total deadline expires.
- Test imports: `os`, `os/exec`, `path/filepath`, `strings`, and `testing`.

- [ ] **Step 1: Add a failing script-level integration test**

Create `pkg/wait_for_pods_test.go` with `//go:build !windows`. The test uses a fake `kubectl` and never accesses a cluster:

```go
func TestWaitForPodsScript(t *testing.T) {
    root, err := filepath.Abs("..")
    if err != nil {
        t.Fatal(err)
    }
    script := filepath.Join(root, "build", "ci", "wait_for_pods.sh")

    t.Run("success", func(t *testing.T) {
        dir := t.TempDir()
        kubectl := filepath.Join(dir, "kubectl")
        if err = os.WriteFile(kubectl, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
            t.Fatal(err)
        }
        cmd := exec.Command("bash", script)
        cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
        if output, err := cmd.CombinedOutput(); err != nil {
            t.Fatalf("successful wait failed: %v\n%s", err, output)
        }
    })

    t.Run("deadline", func(t *testing.T) {
        dir := t.TempDir()
        kubectl := filepath.Join(dir, "kubectl")
        if err = os.WriteFile(kubectl, []byte("#!/bin/sh\nprintf 'not ready\\n'\nexit 1\n"), 0o755); err != nil {
            t.Fatal(err)
        }
        cmd := exec.Command("bash", script)
        cmd.Env = append(os.Environ(),
            "PATH="+dir+":"+os.Getenv("PATH"),
            "POD_WAIT_DEADLINE_SECONDS=1",
            "POD_WAIT_INTERVAL_SECONDS=1",
        )
        output, err := cmd.CombinedOutput()
        if err == nil {
            t.Fatal("deadline wait unexpectedly succeeded")
        }
        if !strings.Contains(string(output), "pods did not become ready within 1s") {
            t.Fatalf("missing bounded diagnostic: %s", output)
        }
    })
}
```

Run:

```bash
go test ./pkg -run '^TestWaitForPodsScript$' -count=1
```

Expected: FAIL because `build/ci/wait_for_pods.sh` does not exist.

- [ ] **Step 2: Implement the bounded script**

Create `build/ci/wait_for_pods.sh`:

```bash
#!/usr/bin/env bash
set -euo pipefail

deadline_seconds="${POD_WAIT_DEADLINE_SECONDS:-900}"
interval_seconds="${POD_WAIT_INTERVAL_SECONDS:-30}"
start=$SECONDS

until kubectl wait --for=condition=Ready pods --all --timeout="${interval_seconds}s"; do
  if (( SECONDS - start >= deadline_seconds )); then
    echo "::error::pods did not become ready within ${deadline_seconds}s"
    kubectl get pods -A -o wide || true
    kubectl describe pods -A || true
    exit 1
  fi
  sleep 2
done
```

Make it executable and replace `.github/workflows/test.yml`'s macOS wait invocation:

```yaml
      - name: Wait for pods reviews to be ready
        timeout-minutes: 20
        run: |
          bash build/ci/wait_for_pods.sh
          kubectl get svc -A -o wide || true
          kubectl get pod -A -o wide || true
          kubectl get all -o wide || true
          kubectl get nodes -o yaml || true
          ifconfig
          netstat -anr
          docker run -d \
            --name=ssh \
            -e PUID=1000 \
            -e PGID=0 \
            -e TZ=Etc/UTC \
            -e LANG=C.UTF-8 \
            -e SUDO_ACCESS=true \
            -e PASSWORD_ACCESS=true \
            -e USER_PASSWORD=naison \
            -e USER_NAME=naison \
            -e DOCKER_MODS=linuxserver/mods:openssh-server-ssh-tunnel \
            -p 127.0.0.1:2222:2222 \
            --restart always \
            --privileged \
            --net host \
            lscr.io/linuxserver/openssh-server:latest
```

Do not change the Linux wait steps in this task.

- [ ] **Step 3: Verify the script turns GREEN and document the timeout**

Run:

```bash
go test ./pkg -run '^TestWaitForPodsScript$' -count=5
bash -n build/ci/wait_for_pods.sh
```

Expected: success and deadline cases pass five times. Append to `docs/43-macos-ci-apiserver-flakiness.md` §4:

```markdown
The macOS Pod Ready wait is bounded by `build/ci/wait_for_pods.sh`: 15 minutes by
default, with a 20-minute workflow step hard limit. Timeout prints Pod status and
descriptions and fails the job instead of restarting a fresh one-hour wait forever.
Set `POD_WAIT_DEADLINE_SECONDS` only for deliberate local diagnostics.
```

- [ ] **Step 4: Commit**

```bash
git add build/ci/wait_for_pods.sh pkg/wait_for_pods_test.go .github/workflows/test.yml docs/43-macos-ci-apiserver-flakiness.md
git diff --check
git commit -m "ci: bound macOS pod readiness wait"
```

---

## Final Verification and Review

- [ ] Run the full no-cluster loop:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/... -count=1
make ut-compile
```

- [ ] Run targeted real-cluster acceptance on the remote context:

```bash
kubectl config use-context kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027
E2E_RUN='^TestFunctions$' make ut
E2E_RUN='^TestSSHFunctions$' make ut
```

- [ ] Run Windows-compatible no-cluster verification:

```bash
make ut-no-cluster
```

- [ ] Push the feature branch and confirm all GitHub checks: Test (Linux, both macOS suites, Windows, linux-multinode), Coverage, and Node-Boundary PoC. A green run is required before merging.
- [ ] Request a separate review for each task. Confirm the per-session namespace field is read-only and detached, DNS short-name behavior is unchanged, two OwnerIDs are genuinely independent, and the CI timeout cannot hide a real NotReady failure.
- [ ] Do not bundle Task 117 legacy migration work, bounded DNS fan-out, or unrelated resolver rewrites into this series.
