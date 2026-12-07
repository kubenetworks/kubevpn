# Cross-Namespace DNS Reliability Implementation Plan

> **Superseded on 2026-12-07:** The all-namespace bare-name/search design below was
> reviewed and rejected. The implemented contract is workload-only bare names and
> explicit namespace-qualified cross-namespace names; see
> `docs/19-dns-resolution.md` and
> `docs/superpowers/plans/2026-12-07-workload-namespace-dns.md`.
> The remainder is retained only as historical analysis, not implementation guidance.

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Resolve bare Service short names such as `details` reliably across namespaces by combining existing server-driven per-namespace discovery with client-owned hosts priority, reconciliation, and namespace-error recovery.

**Architecture:** Keep the existing `WatchNamespaceRoutes` RPC and shared per-namespace server hubs. Linux/macOS clients open independent namespace streams; `dns.Config` owns each namespace's Service set and reconciles selected short-name hosts entries. Search domains remain scoped split-DNS configuration and recover after an initial Namespace List failure.

**Tech Stack:** Go 1.26+, client-go fake/informers, gRPC server streaming, miekg/dns, systemd-resolved/resolvectl, macOS `/etc/resolver`, Go integration tests.

## Global Constraints

- Approved spec: `docs/superpowers/specs/2026-12-06-cross-namespace-dns-design.md`; update design docs in the same commit when behavior changes.
- No client-side all-namespace Service List. In particular, never call `Services(v1.NamespaceAll).List` from `pkg/network`.
- Reuse `WatchNamespaceRoutes`; do not edit `pkg/daemon/rpc/daemon.proto` or any `*.pb.go` file.
- `WorkloadNamespace` remains first in `dns.Config.Ns`; the shared server never chooses a global same-name Service winner.
- No new cluster-scoped RBAC, global `/etc/resolv.conf` write, CLI flag, or existing `cmd/` behavior change.
- Windows retains its existing single namespace watcher and LUID/netsh setup.
- One namespace's snapshot, RBAC failure, reconnect, or cancellation must not clear or stop another namespace.
- Hosts reconciliation changes only records marked for the current TUN. Preserve user hosts rows, ExtraDomain records, other devices, and other connections.
- The hosts read-modify-write sequence, not only its final write, holds the existing inter-process lock.
- Tests without the `integration` tag must use fake clients, loopback/gRPC, and temporary files only. Real-cluster E2E stays behind `//go:build integration`.
- Use `plog.G(ctx)`, `%w` for wrapped errors, `errors.Is`/`errors.As`, and `k8s.io/utils/ptr` where applicable.
- Every production behavior change needs a RED test observed before implementation and a GREEN run afterward.
- Run `go build ./...` first after each change, then affected `go vet`/`go test`; each task ends in one logical commit.

---

### Task 1: Namespace-Scoped Service State in DNS

**Files:**
- Modify: `pkg/dns/dns.go`
- Modify: `pkg/dns/services_integration_test.go`
- Modify: `pkg/dns/dns_lock_unix.go`
- Modify: `pkg/dns/dns_lock_windows.go`
- Modify: `pkg/network/routes.go:443-517`
- Test: `pkg/dns/services_integration_test.go`

**Interfaces:**
- Consumes: existing `Config.Lock`, `ResolverServices`, `Ns`, and `generateAppendHosts`.
- Produces: `func (c *Config) UpdateServices(ctx context.Context, namespace string, services []corev1.Service)`, per-namespace Service storage, and `Config.HostsFile` for hermetic watcher tests.

- [ ] **Step 1: Write the failing two-namespace lifecycle test**

Add this test to `pkg/dns/services_integration_test.go`:

```go
func TestIntegrationUpdateServicesNamespaceIsolation(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Ns = []string{"kubevpn", "default"}

	c.UpdateServices(ctx, "kubevpn", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "kubevpn-traffic-manager", Namespace: "kubevpn"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.50"},
	}})
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
	}})
	assertServiceHosts(t, path, "kubevpn-traffic-manager", "details")

	// An empty snapshot from kubevpn replaces only kubevpn. It must not erase default/details.
	c.UpdateServices(ctx, "kubevpn", nil)
	if len(c.Services) != 1 || c.Services[0].Namespace != "default" || c.Services[0].Name != "details" {
		t.Fatalf("one namespace snapshot replaced the global Service set: %+v", c.Services)
	}
	assertServiceHosts(t, path, "details")
}
```

Also change the existing calls in `TestIntegration_UpdateServicesHostsLifecycle` and `TestIntegration_UpdateServicesHostsFailureRecovery` from:

```go
c.UpdateServices(ctx, services)
```

to:

```go
c.UpdateServices(ctx, "default", services)
```

Use the same `"default"` argument for every update in those tests, including nil updates.

- [ ] **Step 2: Run the test and observe RED**

Run:

```bash
go test ./pkg/dns -run '^TestIntegrationUpdateServicesNamespaceIsolation$' -count=1
```

Expected: compilation fails because `UpdateServices` currently accepts only `(ctx, services)`.

- [ ] **Step 3: Implement per-namespace Service sets**

Add the following private fields to `dns.Config`:

```go
serviceSets          map[string]map[string]corev1.Service // live watcher state only; safe for applyResolvers
hostsOnlyServiceSets map[string]map[string]corev1.Service // ResolverServices seeds; never exposed through Config.Services
```

Add these helpers to `pkg/dns/dns.go`:

```go
func cloneServices(services []corev1.Service) []corev1.Service {
	return append([]corev1.Service(nil), services...)
}

func flattenServiceSets(sets map[string]map[string]corev1.Service) []corev1.Service {
	namespaces := make([]string, 0, len(sets))
	for namespace := range sets {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	var result []corev1.Service
	for _, namespace := range namespaces {
		set := sets[namespace]
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			result = append(result, set[name])
		}
	}
	return result
}

func (c *Config) hostsServicesLocked() []corev1.Service {
	if c.serviceSets == nil {
		return append(cloneServices(c.ResolverServices), cloneServices(c.Services)...)
	}
	hostsServices := flattenServiceSets(c.hostsOnlyServiceSets)
	return append(hostsServices, c.Services...)
}

func (c *Config) replaceServiceSetLocked(namespace string, services []corev1.Service) []corev1.Service {
	if c.serviceSets == nil {
		c.serviceSets = make(map[string]map[string]corev1.Service)
		c.hostsOnlyServiceSets = make(map[string]map[string]corev1.Service)
		// Services are resolver-facing live state. ResolverServices are hosts-only
		// seeds and must never be flattened into Config.Services/applyResolvers.
		for _, service := range cloneServices(c.Services) {
			ns := service.Namespace
			if ns == "" {
				ns = namespace
			}
			if c.serviceSets[ns] == nil {
				c.serviceSets[ns] = make(map[string]corev1.Service)
			}
			c.serviceSets[ns][service.Name] = service
		}
		for _, service := range cloneServices(c.ResolverServices) {
			ns := service.Namespace
			if ns == "" {
				ns = namespace
			}
			if c.hostsOnlyServiceSets[ns] == nil {
				c.hostsOnlyServiceSets[ns] = make(map[string]corev1.Service)
			}
			c.hostsOnlyServiceSets[ns][service.Name] = service
		}
	}
	set := make(map[string]corev1.Service, len(services))
	for _, service := range services {
		ns := service.Namespace
		if ns == "" {
			ns = namespace
		}
		service.Namespace = ns
		set[service.Name] = service
	}
	c.serviceSets[namespace] = set
	// The first live snapshot supersedes only this namespace's hosts-only seed.
	// Seeds for namespaces without a live snapshot continue feeding hosts generation.
	delete(c.hostsOnlyServiceSets, namespace)
	c.Services = flattenServiceSets(c.serviceSets)
	return c.hostsServicesLocked()
}
```

Change `UpdateServices` to the following while retaining the existing add-only hosts behavior until Task 3:

```go
func (c *Config) UpdateServices(ctx context.Context, namespace string, services []corev1.Service) {
	c.Lock.Lock()
	services = c.replaceServiceSetLocked(namespace, services)
	appendHosts := c.generateAppendHosts(services, c.extra)
	plog.G(ctx).Debugf("UpdateServices: namespace %q, processing %d services, %d hosts entries to append", namespace, len(services), len(appendHosts))
	err := c.appendHosts(appendHosts)
	c.Lock.Unlock()
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			plog.G(ctx).Errorf("Failed to add hosts(%s) to hosts: %v", c.entryList2String(appendHosts), err)
		}
	} else if ctx.Err() == nil && len(appendHosts) > 0 {
		plog.G(ctx).Infof("Added %d hosts entries from service discovery", len(appendHosts))
	}
	c.applyResolvers(ctx)
}
```

Add `HostsFile string` to `dns.Config` and isolate all hosts reads, appends, cleanup, and locks to that path when it is non-empty. The default remains the platform hosts file:

```go
func (c *Config) hostsPath() string {
	if c.HostsFile != "" {
		return c.HostsFile
	}
	return getHostFile()
}

func (c *Config) appendHostsFile(content string) error {
	if c.writeHosts != nil {
		return c.writeHosts(content)
	}
	return withHostsFileLockAt(c.hostsPath(), func() error {
		file, err := os.OpenFile(c.hostsPath(), os.O_APPEND|os.O_WRONLY, config.FileModeFile)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = file.WriteString(content)
		return err
	})
}
```

`AddServiceNameToHosts` must obtain its input through `hostsServicesLocked`. `Config.Services` and `applyResolvers` contain live watcher Services only. `ResolverServices` remain hosts-only: the first live snapshot for a namespace deletes only that namespace's entry from `hostsOnlyServiceSets`, while other namespace seeds continue feeding hosts generation. Add `TestIntegrationUpdateServicesKeepsResolverServicesHostsOnly` to prove this boundary.

Do not add `O_CREATE` to `appendHostsFile`: a missing default or explicit hosts file must return the previous open error rather than being recreated. Add `TestIntegrationHostsFileRealIOAndMissingFile` with no read/write hooks. Its real-I/O subtest must pre-create a temporary `HostsFile`, append through `AddServiceNameToHosts`, clean up through `removeHosts`, and preserve unrelated rows. Its missing-file subtest must assert an error and `os.IsNotExist` on the hosts path afterward.

`readHostsFile` uses `os.ReadFile(c.hostsPath())` when no test reader is installed. Add path-aware locks and retain the existing global wrappers:

```go
// dns_lock_unix.go
func withHostsFileLock(fn func() error) error {
	return withHostsFileLockAt(getHostFile(), fn)
}

func withHostsFileLockAt(path string, fn func() error) error {
	lockFile, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDONLY, config.FileModeFile)
	if err != nil {
		return fn()
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fn()
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}
```

On Windows, `withHostsFileLock` delegates to `withHostsFileLockAt(path, fn)`; the new function may reuse the existing global named mutex because its scope is intentionally process-global.

Add `filterHostsFileAt(path, keyword)` by moving the existing read/filter/write body under `withHostsFileLockAt(path, ...)`. Keep `filterHostsFile(keyword)` as `filterHostsFileAt(getHostFile(), keyword)`, and make `Config.removeHosts` call `filterHostsFileAt(c.hostsPath(), keyword)`. No watcher test may read, append, lock, or clean up the real system hosts file.

In `pkg/network/routes.go`, change only the existing callback for compilation:

```go
func(svcs []v1.Service) {
	if nm.dns.dnsConfig != nil {
		nm.dns.dnsConfig.UpdateServices(ctx, nm.cfg.WorkloadNamespace, svcs)
	}
},
```

- [ ] **Step 4: Verify GREEN and existing DNS behavior**

Run:

```bash
go build ./...
go vet ./pkg/dns ./pkg/network
go test ./pkg/dns -count=1
go test ./pkg/network -run '^(TestApplyRouteFrame|TestServiceRecordsToServices|TestIntegration_ServiceIPRouted_SameNamespaceAsManager)$' -count=1
```

Expected: all pass. The test `TestIntegration_UpdateServicesHostsLifecycle` remains add-only at this task's boundary.

- [ ] **Step 5: Commit the isolated state-model change**

```bash
git add pkg/dns/dns.go pkg/dns/dns_lock_unix.go pkg/dns/dns_lock_windows.go pkg/dns/services_integration_test.go pkg/network/routes.go
git commit -m "refactor: scope DNS service state by namespace"
```

---

### Task 2: Independent Multi-Namespace Route Watchers

**Files:**
- Modify: `pkg/network/routes.go:405-580`
- Create: `pkg/network/route_watcher_namespaces_integration_test.go`
- Test: `pkg/network/route_watcher_test.go`

**Interfaces:**
- Consumes: `Config.UpdateServices(ctx, namespace, services)` from Task 1 and existing `transportSupervisor.startWatchWorker`, `watchGeneration`, and `applyGeneration`.
- Produces: `watchNamespaceRoutes(ctx, namespace)` and `doWatchNamespaceRoutes(ctx, version, namespace)` for Task 4, plus the reusable test fixture `newRouteWatcherRuntime`.

- [ ] **Step 1: Add a failing real-gRPC multi-namespace watcher test**

Create `pkg/network/route_watcher_namespaces_integration_test.go` without an `integration` build tag. Use the real `TunConfigServer`, gRPC loopback, existing SPDY forwarder, and real client watch method:

```go
package network

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"google.golang.org/grpc"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	kubevpndns "github.com/wencaiwulue/kubevpn/v2/pkg/dns"
	"github.com/wencaiwulue/kubevpn/v2/pkg/xds"
)

func TestIntegrationRouteWatchersPreserveMultipleNamespaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn-traffic-manager", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	server, err := xds.NewTunConfigServer(ctx, clientset, "kubevpn")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	grpcServer := grpc.NewServer()
	rpc.RegisterTunConfigServiceServer(grpcServer, server)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcServer.Serve(listener) }()
	defer grpcServer.Stop()

	forwarder, _ := transportForwardServer(t, map[int]string{config.PortXDS: listener.Addr().String()})
	nm := transportManager(t, forwarder.URL)
	nm.cfg.WorkloadNamespace = "kubevpn"
	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nm.dns.dnsConfig = &kubevpndns.Config{
		Config:    &miekgdns.ClientConfig{},
		Ns:        []string{"kubevpn", "default"},
		Lock:      &sync.Mutex{},
		HostsFile: hostsPath,
	}
	generation, err := nm.transport.prepareTransport(ctx, transportPF)
	if err != nil {
		t.Fatal(err)
	}
	if !nm.transport.publishTransport(generation) {
		t.Fatal("failed to publish test transport")
	}

	var workers sync.WaitGroup
	for _, namespace := range []string{"kubevpn", "default"} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			nm.watchNamespaceRoutes(ctx, namespace)
		}(namespace)
	}
	defer func() { cancel(); workers.Wait() }()

	for {
		nm.dns.dnsConfig.Lock.Lock()
		services := append([]corev1.Service(nil), nm.dns.dnsConfig.Services...)
		nm.dns.dnsConfig.Lock.Unlock()
		byNamespace := map[string]string{}
		for _, service := range services {
			byNamespace[service.Namespace] = service.Name
		}
		if byNamespace["kubevpn"] == "kubevpn-traffic-manager" && byNamespace["default"] == "details" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("namespace Services did not arrive: %+v", byNamespace)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
```

Extract the fixture setup (context creation through `publishTransport`) into this reusable helper in the same file; the test then calls it instead of duplicating setup:

```go
func newRouteWatcherRuntime(t *testing.T, clientset *fake.Clientset, namespaces []string) (context.Context, *Runtime, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	server, err := xds.NewTunConfigServer(ctx, clientset, "kubevpn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	grpcServer := grpc.NewServer()
	rpc.RegisterTunConfigServiceServer(grpcServer, server)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	forwarder, _ := transportForwardServer(t, map[int]string{config.PortXDS: listener.Addr().String()})
	nm := transportManager(t, forwarder.URL)
	nm.cfg.ManagerNamespace = "kubevpn"
	nm.cfg.WorkloadNamespace = "kubevpn"
	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nm.dns.dnsConfig = &kubevpndns.Config{
		Config:    &miekgdns.ClientConfig{},
		Ns:        slices.Clone(namespaces),
		Lock:      &sync.Mutex{},
		HostsFile: hostsPath,
	}
	generation, err := nm.transport.prepareTransport(ctx, transportPF)
	if err != nil {
		t.Fatal(err)
	}
	if !nm.transport.publishTransport(generation) {
		t.Fatal("failed to publish test transport")
	}
	return ctx, nm, hostsPath
}
```

The returned Runtime owns an active real transport and a DNS Config using `namespaces` and the returned temporary hosts file. The helper starts no namespace watcher; each test starts only the watchers it needs.

- [ ] **Step 2: Run the watcher test and observe RED**

Run:

```bash
go test ./pkg/network -run '^TestIntegrationRouteWatchersPreserveMultipleNamespaces$' -count=1 -v
```

Expected: compilation fails because `watchNamespaceRoutes` currently takes only `context.Context`.

- [ ] **Step 3: Parameterize every watcher by namespace**

In `pkg/network/routes.go`, import `runtime` and replace `StartRouteWatcher`/`watchNamespaceRoutes` with:

```go
func (nm *Runtime) routeWatcherNamespaces() []string {
	if runtime.GOOS == "windows" || nm.dns.dnsConfig == nil || len(nm.dns.dnsConfig.Ns) == 0 {
		return []string{nm.cfg.WorkloadNamespace}
	}
	return slices.Clone(nm.dns.dnsConfig.Ns)
}

func (nm *Runtime) StartRouteWatcher(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	for _, namespace := range nm.routeWatcherNamespaces() {
		nm.transport.startWatchWorker(ctx, func(ctx context.Context) {
			nm.watchNamespaceRoutes(ctx, namespace)
		})
	}
}

func (nm *Runtime) watchNamespaceRoutes(ctx context.Context, namespace string) {
	if ctx.Err() != nil {
		return
	}
	plog.G(ctx).Infof("[RouteWatcher] Starting route watcher for namespace %q at %s", namespace, managerTarget)
	warnings := plog.NewThrottle(time.Minute)
	var version int64
	for ctx.Err() == nil {
		err := nm.doWatchNamespaceRoutes(ctx, &version, namespace)
		if err != nil && ctx.Err() == nil {
			if warnings.Allow("retry") {
				plog.G(ctx).Warnf("[RouteWatcher] %s (namespace %q) disconnected: %v, retrying in %s", managerTarget, namespace, err, ipWatcherRetryInterval)
			} else {
				plog.G(ctx).Debugf("[RouteWatcher] %s (namespace %q) disconnected: %v, retrying in %s", managerTarget, namespace, err, ipWatcherRetryInterval)
			}
		}
		select {
		case <-time.After(ipWatcherRetryInterval):
		case <-ctx.Done():
			return
		}
	}
}
```

Change the next method signature to:

```go
func (nm *Runtime) doWatchNamespaceRoutes(ctx context.Context, version *int64, namespace string) error
```

Within that method, replace every `nm.cfg.WorkloadNamespace` used for discovery logs, RPC request, or disabled error with `namespace`. The request must be:

```go
stream, err := client.WatchNamespaceRoutes(ctx, &rpc.NamespaceRoutesRequest{Namespace: namespace})
```

The DNS callback must be:

```go
func(svcs []v1.Service) {
	if nm.dns.dnsConfig != nil {
		nm.dns.dnsConfig.UpdateServices(ctx, namespace, svcs)
	}
},
```

Keep route application and `transport.applyGeneration` fencing unchanged. Each invocation retains its own local `services` map and `version`.

Update existing direct callers in `pkg/network/network_watcher_integration_test.go` and `pkg/network/network_transport_integration_test.go` to pass `nm.cfg.WorkloadNamespace` as the final argument. Existing test doubles that call `watchNamespaceRoutes` must accept the same namespace parameter.

- [ ] **Step 4: Verify multi-namespace GREEN and no-cluster safety**

Run:

```bash
go build ./...
go vet ./pkg/network
go test ./pkg/network -run '^(TestIntegrationRouteWatchersPreserveMultipleNamespaces|TestIntegration_ServiceIPRouted_SameNamespaceAsManager|TestApplyRouteFrame)$' -count=1
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c ./pkg/network -o /tmp/kubevpn-network-windows.test
```

Expected: tests pass, and the Windows test binary compiles with the single namespace branch.

- [ ] **Step 5: Commit the watcher change**

```bash
git add pkg/network/routes.go pkg/network/route_watcher_namespaces_integration_test.go pkg/network/network_watcher_integration_test.go pkg/network/network_transport_integration_test.go
git commit -m "feat: subscribe DNS discovery across namespaces"
```

---

### Task 3: Reconcile Service Hosts Instead of Add-Only Appends

**Files:**
- Modify: `pkg/dns/dns.go`
- Modify: `pkg/dns/services_integration_test.go`
- Modify: `pkg/dns/dns_unix_test.go`
- Modify: `pkg/dns/dns_test.go`
- Modify: `pkg/dns/dns_dedup_test.go`
- Modify: `pkg/network/route_watcher_namespaces_integration_test.go`
- Docs: `docs/19-dns-resolution.md`, `docs/44-server-side-route-discovery.md`
- Plan: this document and `.superpowers/sdd/cross-dns-task-3-brief.md`

**Interfaces:**
- Consumes: Task 1's `serviceSets`, `hostsOnlyServiceSets`, `hostsServicesLocked`, path-aware `Config.HostsFile`, Task 2's per-namespace updates, and existing `preferServiceNamespaces`.
- Produces: full Service-host update/delete semantics.

**Approved implementation clarifications (these override the illustrative helper and logging sketches below):**

1. Preserve Task 1's missing-file behavior. The initial read error is fatal, and the real full-file writer opens an existing file with `O_WRONLY|O_TRUNC` (never `O_CREATE`), writes all bytes, and joins write/close errors. A delete between read and write returns an error without recreating the file.
2. Hold `withHostsFileLockAt` across the entire default production read/filter/truncate/write sequence. Split the locked outer reconciliation from an unlocked content-write helper so locking is never nested. When both test I/O hooks are installed they may bypass the OS lock; any default file I/O remains inside the single production lock.
3. Preserve `AddServiceNameToHosts`'s public count contract: an ExtraDomain-only write returns 1. Successful writes return the number of managed entries written (ExtraDomain plus selected Service entries), and logging describes managed entries rather than claiming they are new Service records. Unchanged snapshots return zero, do not invoke the writer, and emit no successful-write log.
4. `pkg/dns/dns_test.go` and `pkg/dns/dns_dedup_test.go` are included in this task. Replace all removed add-only helper tests with temporary-file reconciliation coverage; no test may require deleted Service records to remain. A pure desired-entry helper is allowed only when production reconciliation calls it.
5. Reconciliation changes only hosts-file state and `Config.Hosts`. It never assigns the combined hosts view to live `Config.Services` and never leaks `ResolverServices` into resolver state. The real gRPC watcher test must observe the actual isolated temporary hosts row without writing the system hosts file.
6. Keep test replacement writers non-creating as well, so the existing open-failure case still exercises a real error. Managed-host formatting must be idempotent: repeated snapshots must not accumulate separator blank lines.

- [ ] **Step 1: Write failing update/delete and preservation tests**

Add this test to `pkg/dns/services_integration_test.go`:

```go
func TestIntegrationUpdateServicesReconcilesOwnedHosts(t *testing.T) {
	c, path, ctx, _ := serviceHostsEnv(t)
	c.Ns = []string{"kubevpn", "default"}
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n192.0.2.10 user-owned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.100"},
	}})
	c.UpdateServices(ctx, "default", []corev1.Service{{
		ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.101"},
	}})
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	if strings.Contains(text, "10.96.0.100") || !strings.Contains(text, "10.96.0.101") {
		t.Fatalf("ClusterIP update left a stale hosts address: %s", text)
	}
	if !strings.Contains(text, "192.0.2.10 user-owned") || !strings.Contains(text, "127.0.0.1 localhost") {
		t.Fatalf("reconciliation removed unrelated hosts rows: %s", text)
	}

	c.UpdateServices(ctx, "default", nil)
	content, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		if lineHasDomain(line, "details") && strings.Contains(line, config.HostsKeyword) {
			t.Fatalf("deleted Service remains in managed hosts: %s", content)
		}
	}
}
```

Add `config` to the test imports:

```go
"github.com/wencaiwulue/kubevpn/v2/pkg/config"
```

Change `TestIntegration_UpdateServicesHostsLifecycle` so its final nil update asserts that `later` was removed from managed hosts. Keep `extra` and `localhost` assertions. Do not retain assertions that require deleted Service records to remain.

- [ ] **Step 2: Run the reconciliation test and observe RED**

Run:

```bash
go test ./pkg/dns -run '^TestIntegrationUpdateServicesReconcilesOwnedHosts$' -count=1
```

Expected: failure contains the stale `10.96.0.100` address after the update.

- [ ] **Step 3: Implement locked full-file reconciliation**

Using Task 1's `HostsFile`, `hostsPath`, and path-aware locks, add the following helpers to `pkg/dns/dns.go`:

```go
func (c *Config) replaceHostsFile(content string) error {
	if c.writeHosts != nil {
		return c.writeHosts(content)
	}
	return withHostsFileLockAt(c.hostsPath(), func() error {
		return os.WriteFile(c.hostsPath(), []byte(content), config.FileModeFile)
	})
}

func (c *Config) reconcileHosts(services []corev1.Service) (int, error) {
	serviceList := preferServiceNamespaces(services, c.Ns)
	var desired []Entry
	for _, service := range serviceList {
		if strings.EqualFold(service.Name, "kubernetes") {
			continue
		}
		var ip net.IP
		if service.Spec.ClusterIP != "" {
			ip = net.ParseIP(service.Spec.ClusterIP)
		}
		if service.Spec.ExternalName != "" && c.HowToGetExternalName != nil {
			name, _ := c.HowToGetExternalName(service.Spec.ExternalName)
			ip = net.ParseIP(name)
		}
		if ip != nil {
			desired = append(desired, Entry{IP: ip.String(), Domain: service.Name})
		}
	}
	sort.SliceStable(desired, func(i, j int) bool { return desired[i].Domain > desired[j].Domain })
	managed := append(cloneEntries(c.extra), desired...)
	content, err := c.readHostsFile()
	if err != nil {
		return 0, err
	}
	keyword := fmt.Sprintf(config.HostsDeviceKeyword, c.TunName)
	var retained strings.Builder
	reader := bufio.NewReader(bytes.NewReader(content))
	for {
		line, readErr := reader.ReadString('\n')
		if !strings.Contains(line, keyword) {
			retained.WriteString(line)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, readErr
		}
	}
	next := retained.String() + c.entryList2String(managed)
	if next == string(content) {
		c.Hosts = cloneEntries(managed)
		return 0, nil
	}
	if err = c.replaceHostsFile(next); err != nil {
		return 0, err
	}
	c.Hosts = cloneEntries(managed)
	return len(desired), nil
}

func cloneEntries(entries []Entry) []Entry {
	return append([]Entry(nil), entries...)
}
```

Change `AddServiceNameToHosts` and `UpdateServices` to call `reconcileHosts` while holding `c.Lock`, then release the lock before `applyResolvers`. Both must pass the hosts view returned by `hostsServicesLocked`/`replaceServiceSetLocked`. Neither path may assign that combined hosts view to `c.Services`: it contains hosts-only seeds, while `c.Services` is exclusively live watcher state consumed by `applyResolvers`. `replaceServiceSetLocked` has already updated `c.Services` before the file write, so discovery state survives a write error:

```go
// AddServiceNameToHosts, under c.Lock after assigning c.extra:
n, err := c.reconcileHosts(c.hostsServicesLocked())

// UpdateServices, under c.Lock:
services = c.replaceServiceSetLocked(namespace, services)
n, err := c.reconcileHosts(services)
```

`reconcileHosts` updates only hosts-file state and `c.Hosts`; it must never modify `c.Services`, `serviceSets`, or `hostsOnlyServiceSets`. In particular, do not restore `c.Services = cloneServices(services)` in either the unchanged-content or successful-write branch. Keep `TestIntegrationUpdateServicesKeepsResolverServicesHostsOnly` passing after reconciliation: same-namespace seeds are superseded by the first live snapshot, other namespace seeds remain in hosts, and no seed appears in `Config.Services`.

Log `n` as reconciled Service entries, not as newly appended entries. Return write errors from `AddServiceNameToHosts`; preserve `UpdateServices`'s log-and-continue behavior and always update in-memory live Service state before attempting the file write.

Remove the now-unused `appendHosts`, `appendHostsFile`, and `generateAppendHosts` production functions. Update their former unit tests to exercise `reconcileHosts` with temporary files rather than retaining tests for removed behavior.

Extend Task 2's watcher test after both namespace Services arrive. Add `strings` to its imports and assert the real hosts output through the isolated file:

```go
content, err := os.ReadFile(hostsPath)
if err != nil {
	t.Fatal(err)
}
foundDetails := false
for _, line := range strings.Split(string(content), "\n") {
	fields := strings.Fields(line)
	if len(fields) >= 2 && fields[0] == "10.96.0.100" && fields[1] == "details" {
		foundDetails = true
		break
	}
}
if !foundDetails {
	t.Fatalf("default/details did not reach the temporary hosts file: %s", content)
}
```

This assertion must pass through the real `UpdateServices` path; do not write the expected hosts row from the test itself.

- [ ] **Step 4: Verify reconciliation GREEN and failure recovery**

Update `serviceHostsEnv` so its injected writer replaces file content rather than appending:

```go
c.writeHosts = func(content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}
```

Retain the existing open/canceled-write failure cases. Run:

```bash
go build ./...
go vet ./pkg/dns ./pkg/network
go test ./pkg/dns -count=1
go test ./pkg/network -run '^(TestIntegrationRouteWatchersPreserveMultipleNamespaces|TestApplyRouteFrame)$' -count=1
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c ./pkg/dns -o /tmp/kubevpn-dns-windows.test
```

Expected: all pass. Repeating `UpdateServices` with an unchanged snapshot must leave file content unchanged and emit no success log implying a new write.

- [ ] **Step 5: Update DNS documentation and commit**

In `docs/19-dns-resolution.md` and `docs/44-server-side-route-discovery.md`, replace statements that Service hosts are add-only with the new rules: current-TUN Service records are reconciled on snapshot/delta; unrelated hosts and ExtraDomain records are preserved; the full read-modify-write holds the existing hosts lock.

Commit:

```bash
git add pkg/dns/dns.go pkg/dns/services_integration_test.go pkg/dns/dns_unix_test.go pkg/dns/dns_test.go pkg/dns/dns_dedup_test.go pkg/network/route_watcher_namespaces_integration_test.go docs/19-dns-resolution.md docs/44-server-side-route-discovery.md docs/superpowers/plans/2026-12-06-cross-namespace-dns.md
git commit -m "fix: reconcile service hosts across snapshots"
```

---

### Task 4: Recover Namespace Discovery and Constrain Search Suffixes

**Files:**
- Modify: `pkg/network/dns.go`
- Modify: `pkg/network/routes.go`
- Modify: `pkg/dns/dns.go`
- Modify: `pkg/dns/dns_linux.go`
- Modify: `pkg/network/dns_test.go`
- Modify: `pkg/network/network_helpers_test.go`
- Create: `pkg/network/namespace_recovery_integration_test.go`
- Create: `pkg/dns/namespace_update_integration_test.go`
- Docs: `docs/19-dns-resolution.md`, `docs/46-server-side-cidr-dns-detection.md`

**Interfaces:**
- Consumes: Task 2's namespace-parameterized watchers and Task 3's reconciliation.
- Produces: `listResolvableNamespaces(ctx) ([]string, error)`, `Config.UpdateNamespaces(ctx, namespaces, search)`, and initial namespace-error recovery.

- [x] **Step 1: Write failing suffix and namespace-recovery tests**

Replace the existing `TestExtendSearchDomains` table with cases that assert exact results, including:

```go
func TestExtendSearchDomainsOnlyAddsServiceSuffix(t *testing.T) {
	search := []string{"kubevpn.svc.cluster.local", "svc.cluster.local", "cluster.local", "example.internal"}
	got := ExtendSearchDomains(search, []string{"kubevpn", "default", "test"})
	want := []string{
		"kubevpn.svc.cluster.local", "svc.cluster.local", "cluster.local", "example.internal",
		"default.svc.cluster.local", "test.svc.cluster.local",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected search domains:\n got %v\nwant %v", got, want)
	}
}

func TestExtendSearchDomainsIncludesWorkloadWhenManagerDiffers(t *testing.T) {
	got := ExtendSearchDomains([]string{"kubevpn.svc.cluster.local"}, []string{"default", "kubevpn"})
	want := []string{"kubevpn.svc.cluster.local", "default.svc.cluster.local"}
	if !slices.Equal(got, want) {
		t.Fatalf("workload namespace was skipped: got %v, want %v", got, want)
	}
}
```

For recovery, add `TestIntegrationNamespaceListRecovery` to `pkg/network/namespace_recovery_integration_test.go`. It uses Task 2's real transport/server fixture and a fail-once Namespace List reactor:

```go
func TestIntegrationNamespaceListRecovery(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "uid-default"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	var calls atomic.Int32
	clientset.Fake.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		if calls.Add(1) == 1 {
			return true, nil, apierrors.NewServiceUnavailable("injected namespace outage")
		}
		return false, nil, nil
	})
	ctx, nm, _ := newRouteWatcherRuntime(t, clientset, []string{"kubevpn"})
	nm.cfg.Clientset = clientset
	nm.dns.namespaces = []string{"kubevpn"}
	nm.dns.namespaceListFailed = true
	nm.dns.watchingNamespaces = map[string]struct{}{"kubevpn": {}}

	watchCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		nm.retryNamespaceDiscovery(watchCtx)
	}()
	defer func() { cancel(); workers.Wait() }()

	for {
		namespaces, failed := nm.namespaceSnapshot()
		nm.dns.dnsConfig.Lock.Lock()
		services := append([]corev1.Service(nil), nm.dns.dnsConfig.Services...)
		search := slices.Clone(nm.dns.dnsConfig.Config.Search)
		nm.dns.dnsConfig.Lock.Unlock()
		if !failed && slices.Equal(namespaces, []string{"kubevpn", "default"}) && slices.Contains(search, "default.svc.cluster.local") {
			found := false
			for _, service := range services {
				if service.Namespace == "default" && service.Name == "details" {
					found = true
				}
			}
			if found {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("namespace discovery did not recover: namespaces=%v failed=%v search=%v services=%v", namespaces, failed, search, services)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if calls.Load() < 2 {
		t.Fatalf("Namespace List was not retried, calls=%d", calls.Load())
	}
}
```

The test file imports `sync`, `sync/atomic`, `k8sruntime "k8s.io/apimachinery/pkg/runtime"`, `apierrors "k8s.io/apimachinery/pkg/api/errors"`, and `k8stesting "k8s.io/client-go/testing"` in addition to the Task 2 fixture's Service/Namespace/config imports. `newRouteWatcherRuntime` uses an empty DNS server list, so the test performs no host resolver mutation; `UpdateNamespaces` must skip platform SetupDNS for that explicit no-server fixture.

Fixture corrections (approved during implementation): use `apierrors.NewServiceUnavailable` (the Kubernetes API has no `NewUnavailable`), and assign `nm.cfg.Clientset = clientset` in this new test because Task 2's fixture wires the fake only into its server. Do not modify Task 2's approved fixture solely for this test.

Atomic-recovery regressions: the retry test must observe a completed failed apply and assert the last good Runtime/config Ns and search remain published (including no `default.svc.cluster.local`). Add real-temporary-hosts tests for candidate hosts and platform failures, joined rollback errors, Service-state preservation, and hosts-before-platform rollback ordering. Add an empty-workload recovery transition proving valid recovered Ns/config watchers contain no empty entry while the separate initial uninitialized diagnostic fallback still starts.

- [x] **Step 2: Run the tests and observe RED**

Run:

```bash
go test ./pkg/network -run '^(TestExtendSearchDomainsOnlyAddsServiceSuffix|TestExtendSearchDomainsIncludesWorkloadWhenManagerDiffers|TestIntegrationNamespaceListRecovery)$' -count=1
```

Expected: suffix tests fail because `<ns>.cluster.local`, `<ns>.local`, and cloud-derived entries are currently generated; the recovery test fails because no retry/publication path exists.

- [x] **Step 3: Implement exact Service-suffix expansion**

Replace `ExtendSearchDomains` with:

```go
func ExtendSearchDomains(search []string, namespaces []string) []string {
	result := slices.Clone(search)
	seen := sets.New[string](result...)
	serviceSuffix := "svc.cluster.local"
	for _, entry := range search {
		parts := strings.SplitN(entry, ".", 2)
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

This deliberately examines every namespace, including index zero. Existing search entries remain unchanged and deduplication handles an already-present workload suffix.

- [x] **Step 4: Add namespace publication and initial-error retry**

Change the namespace list signature to:

```go
func (nm *Runtime) listResolvableNamespaces(ctx context.Context) ([]string, error)
```

Return `[]string{nm.cfg.WorkloadNamespace}` plus the actual error on List failure (including the legacy uninitialized empty fallback). On success, include the workload only when non-empty, append unique non-empty namespace names, and return nil error. Thus an empty-workload failure can preserve initial diagnostics, but successful recovery never publishes an empty namespace. Update existing tests to check both values.

Extend `dnsState` in `pkg/network/dns.go`:

```go
type dnsState struct {
	extraHost []dns.Entry
	dnsConfig *dns.Config

	mu                   sync.RWMutex
	namespaces           []string
	namespaceListFailed  bool
	watchingNamespaces   map[string]struct{}
}
```

Initialize `namespaces` from the list during `setupDNS`, store whether it failed, and set `dnsConfig.Ns` from a clone of the same list:

```go
ns, namespaceListErr := nm.listResolvableNamespaces(ctx)
relovConf.Search = ExtendSearchDomains(relovConf.Search, ns)
plog.G(ctx).Debugf("Using DNS search domains: %v", relovConf.Search)

nm.dns.mu.Lock()
nm.dns.namespaces = slices.Clone(ns)
nm.dns.namespaceListFailed = namespaceListErr != nil
nm.dns.mu.Unlock()

// Use this exact slice when constructing dns.Config.
Ns: slices.Clone(ns),
```

Keep the existing initial connection behavior when the list fails. Replace Task 2's now-redundant `routeWatcherNamespaces` helper with the synchronized `namespaceSnapshot`/`startNamespaceWatchers` path rather than reading `dns.Config.Ns` concurrently with recovery.

Add these Runtime methods:

```go
func (nm *Runtime) namespaceSnapshot() ([]string, bool) {
	nm.dns.mu.RLock()
	defer nm.dns.mu.RUnlock()
	return slices.Clone(nm.dns.namespaces), nm.dns.namespaceListFailed
}

func (nm *Runtime) startNamespaceWatchers(ctx context.Context, namespaces []string, allowEmpty bool) {
	nm.dns.mu.Lock()
	if nm.dns.watchingNamespaces == nil {
		nm.dns.watchingNamespaces = make(map[string]struct{})
	}
	var missing []string
	for _, namespace := range namespaces {
		if namespace == "" && !allowEmpty {
			continue
		}
		if _, exists := nm.dns.watchingNamespaces[namespace]; !exists {
			nm.dns.watchingNamespaces[namespace] = struct{}{}
			missing = append(missing, namespace)
		}
	}
	nm.dns.mu.Unlock()
	for _, namespace := range missing {
		nm.transport.startWatchWorker(ctx, func(ctx context.Context) {
			nm.watchNamespaceRoutes(ctx, namespace)
		})
	}
}

func (nm *Runtime) retryNamespaceDiscovery(ctx context.Context) {
	warnings := plog.NewThrottle(time.Minute)
	for ctx.Err() == nil {
		namespaces, err := nm.listResolvableNamespaces(ctx)
		if err == nil {
			config := nm.dns.dnsConfig
			if config != nil && config.Config != nil {
				search := ExtendSearchDomains(config.Config.Search, namespaces)
				if err := config.UpdateNamespaces(ctx, namespaces, search); err != nil {
					plog.G(ctx).Warnf("Failed to apply recovered DNS namespaces: %v; retrying in %s", err, ipWatcherRetryInterval)
					select {
					case <-time.After(ipWatcherRetryInterval):
					case <-ctx.Done():
					}
					continue
				}
			}
			nm.dns.mu.Lock()
			nm.dns.namespaces = slices.Clone(namespaces)
			nm.dns.namespaceListFailed = false
			nm.dns.mu.Unlock()
			if runtime.GOOS != "windows" {
				nm.startNamespaceWatchers(ctx, namespaces, false)
			}
			return
		}
		if warnings.Allow("namespace-list") {
			plog.G(ctx).Warnf("Namespace discovery is degraded: %v; retrying in %s", err, ipWatcherRetryInterval)
		}
		select {
		case <-time.After(ipWatcherRetryInterval):
		case <-ctx.Done():
			return
		}
	}
}
```

Change `StartRouteWatcher` to use `namespaceSnapshot` and `startNamespaceWatchers`; Windows passes only `[]string{nm.cfg.WorkloadNamespace}`. If the initial list failed, start one additional worker with `nm.retryNamespaceDiscovery`. Do not start that worker after a successful initial list. Preserve the existing startup diagnostic for an uninitialized empty workload namespace by passing `allowEmpty=true` only from initial startup. Recovery passes `false`, and successful Namespace List results omit an empty workload, so recovery can neither publish nor watch an empty namespace. Add an empty-workload-to-valid-recovery regression.

Add an atomic `dns.Config.UpdateNamespaces` transaction. Its public entry point delegates to an internal implementation with a platform-setup seam so tests can fail candidate and rollback setup without executing resolver commands:

```go
func (c *Config) UpdateNamespaces(ctx context.Context, namespaces []string, search []string) error {
	return c.updateNamespaces(ctx, namespaces, search, func(ctx context.Context, config *Config) error {
		return config.SetupDNS(ctx)
	})
}
```

Hold the live config lock throughout. Reconcile hosts and run platform setup against candidate copies with cloned Ns/search/hosts and a candidate-local lock (required by macOS `SetupDNS`). Publish Ns/search/hosts/OSConfigurator to the live config only after every step succeeds. On hosts reconciliation failure, attempt to restore the previous desired hosts and join any rollback error with the original. On platform failure, restore previous hosts **before** reapplying previous platform DNS, and join all rollback errors without masking the candidate error. `Config.Services` and `ResolverServices` remain unchanged, and an empty server list still skips platform setup for hermetic tests. Runtime `namespaceListFailed` remains true until this complete transaction succeeds.

Add `slices` to `pkg/dns/dns.go`. In `UseLibraryDNS`, reuse an existing configurator rather than replacing it:

```go
if c.OSConfigurator != nil {
	return c.OSConfigurator.SetDNS(buildLibraryOSConfig(clientConfig))
}
```

The resolvectl path remains a complete per-link domain replacement. macOS `SetupDNS` adds newly required resolver files under the existing lock. No global resolver file is changed.

- [x] **Step 5: Verify recovery and all affected packages**

Run:

```bash
go build ./...
go vet ./pkg/network ./pkg/dns
go test ./pkg/network -run '^(TestExtendSearchDomains.*|TestListResolvableNamespaces_.*|TestIntegrationNamespaceListRecovery|TestIntegrationRouteWatchersPreserveMultipleNamespaces)$' -count=1
go test ./pkg/dns -count=1
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c ./pkg/network -o /tmp/kubevpn-network-windows.test
```

Expected: all pass; a first Namespace List error recovers without reconnecting the transport, and no duplicate watcher starts.

- [x] **Step 6: Update design documentation and commit**

Update `docs/19-dns-resolution.md` with initial Namespace List recovery and Service-only suffixes. Update `docs/46-server-side-cidr-dns-detection.md` without moving namespace enumeration into the manager: enumeration remains client-owned and now retries only after initial failure.

```bash
git add pkg/network/dns.go pkg/network/routes.go pkg/network/dns_test.go pkg/network/network_helpers_test.go pkg/network/namespace_recovery_integration_test.go pkg/dns/dns.go pkg/dns/dns_linux.go docs/19-dns-resolution.md docs/46-server-side-cidr-dns-detection.md
git commit -m "fix: recover namespace DNS discovery after startup errors"
```

---

### Task 5: Real-Cluster Hosts Assertions, Diagnostics, and Acceptance

**Files:**
- Create: `pkg/handler/dns_hosts_integration_test.go` (`//go:build integration`)
- Modify: `pkg/handler/function_test.go` (`shortDomainDetails`)
- Modify: `pkg/handler/function_ssh_test.go` (`shortDomainDetails` and failure diagnostics)
- Docs: `docs/19-dns-resolution.md`, `docs/44-server-side-route-discovery.md`, `docs/07-namespace-model.md`
- Modify: `.superpowers/sdd/progress.md` with actual evidence only

**Interfaces:**
- Consumes: Tasks 1-4 and existing E2E `getServiceIP`, `healthChecker`, and central `--namespace kubevpn` flow.
- Produces: real-cluster proof that the bare `details` lookup uses the expected KubeVPN-managed hosts record.

- [ ] **Step 1: Add the real-cluster hosts gate and diagnostics**

Create `pkg/handler/dns_hosts_integration_test.go`:

```go
//go:build integration

package handler

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func requireServiceHostsRecord(t *testing.T, serviceIP string, dumpFailureDiagnostics func()) {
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
				if strings.Contains(line, config.HostsKeyword) && len(fields) >= 2 && fields[0] == serviceIP && fields[1] == "details" {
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
			t.Fatalf("missing KubeVPN hosts record for details -> %s: %v", serviceIP, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func dumpDNSResolverDiagnostics(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "resolvectl", "status").CombinedOutput()
		t.Logf("resolvectl status (err=%v):\n%s", err, output)
	}
	content, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Logf("read hosts: %v", err)
		return
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.Contains(line, config.HostsKeyword) {
			t.Logf("managed hosts: %s", line)
		}
	}
}

func shortDomainEndpoint(t *testing.T, serviceIP string, dumpFailureDiagnostics func()) string {
	requireServiceHostsRecord(t, serviceIP, dumpFailureDiagnostics)
	return "http://details:9080/health"
}
```

In both `ut.shortDomainDetails` and `sshUt.shortDomainDetails`, first obtain the Service IP through the existing `getServiceIP("details")`, then call the helper and health check with a callback that reuses the suite's established failure-dump path. The ordinary callback invokes `u.kubectl(t)`; the SSH callback invokes `dumpClientDataPlaneLogs(t)` and then `u.kubectl(t)`, which includes the macOS `/etc/resolver` and `scutil --dns` evidence:

```go
ip, err := u.getServiceIP("details")
if err != nil {
	t.Fatal(err)
}
u.healthChecker(t, shortDomainEndpoint(t, ip, dumpFailureDiagnostics), nil, "")
```

The hosts gate uses the actual `default/details` ClusterIP returned by the existing `getServiceIP`; do not confuse the manager namespace with the test fixture namespace and do not create/delete the existing bookinfo Service.

- [ ] **Step 2: Compile the integration test and confirm the intended gate**

Run:

```bash
make ut-compile
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -tags=integration -c ./pkg/handler -o /tmp/kubevpn-handler-linux-integration.test
GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go test -tags=integration -c ./pkg/handler -o /tmp/kubevpn-handler-darwin-integration.test
```

Expected: both compile. If the gate is run against the previous implementation, it may fail when only search-based resolution is available; record that result as RED evidence rather than weakening the hosts assertion.

- [ ] **Step 3: Update architecture documentation**

Document the final boundary:

- `docs/19-dns-resolution.md`: hosts are the bare-short-name guarantee; resolver configuration serves qualified names/fallback; Service hosts reconcile on snapshot/delta.
- `docs/44-server-side-route-discovery.md`: Linux/macOS use multiple independent subscriptions to shared server hubs; no per-client cluster-wide informer or all-namespace Service List.
- `docs/07-namespace-model.md`: `WorkloadNamespace` comes from `ConnectRequest.Namespace`; later Service access or proxy operations do not rewrite it; central tests explicitly select `kubevpn` while targeting `default/details`.

- [ ] **Step 4: Run the complete no-cluster verification loop**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
git diff --check
```

Expected: all pass. If `TestTransportIntegration_LateDialNeverPublished` fails locally, reproduce it on an unmodified `git archive HEAD~<n>` baseline before classifying it; do not silently skip or claim the full suite passed. Do not bundle an unrelated transport fix into this DNS change.

- [ ] **Step 5: Commit tests/docs separately from implementation**

```bash
git add pkg/handler/dns_hosts_integration_test.go pkg/handler/function_test.go pkg/handler/function_ssh_test.go docs/19-dns-resolution.md docs/44-server-side-route-discovery.md docs/07-namespace-model.md
git commit -m "test: verify central short DNS names through hosts"
```

- [ ] **Step 6: Obtain real-cluster and CI acceptance**

With an authorized test cluster and the remote context explicitly selected, run the central SSH scenario. Do not use the unavailable default `orbstack` context. Then push the existing PR branch and verify:

- Coverage/Linux and Test/Linux pass on the final HEAD.
- The central short-name scenario passes in at least two independent final-HEAD runs.
- macOS `TestFunctions` and `TestSSHFunctions`, Windows, linux-multinode, image, and Node-Boundary PoC complete on that HEAD.
- Logs contain the expected default-Service snapshot and successful hosts update.
- No test-created namespace, connection, watcher, or managed hosts record remains.

If any check fails, collect its actual log and preserve the failure state; do not infer success from a different job or an older HEAD.

---

### Task 6: Final Whole-Branch Review Corrections

**Files:**
- Modify: `pkg/dns/dns.go`, `pkg/dns/dns_unix.go`, `pkg/network/dns.go`, `pkg/network/routes.go`, `pkg/network/transport.go`
- Test: `pkg/dns/services_integration_test.go`, `pkg/dns/namespace_update_integration_test.go`, `pkg/dns/dns_unix_test.go`, `pkg/network/namespace_recovery_integration_test.go`, `pkg/network/route_watcher_namespaces_integration_test.go`
- Docs: `docs/19-dns-resolution.md`, `docs/46-server-side-cidr-dns-detection.md`, the approved spec, and this plan

- [x] Abort hosts reconciliation on ExternalName lookup errors, log the real error, and retain the complete previous managed file/cache state for a later retry.
- [x] Roll back namespace updates from an exact previous desired-entry snapshot, without resolving Services again; preserve hosts-before-platform ordering and joined errors.
- [x] Cancel and join the initial empty-namespace diagnostic stream after successful recovery, remove its registry entry, and clear its Service bucket before starting session-owned recovered watchers. Windows retains one watcher.
- [x] Drain Namespace List continuation pages until empty as one workload-first enumeration, with duplicate/empty filtering and actual error propagation.
- [x] On Darwin, hold the live lock across one Services/Search/Ns snapshot and resolver generation/application, coordinated with candidate namespace publication.
- [x] Cover sibling reconnect/snapshot, Forbidden, and cancellation isolation plus same-name higher-priority deletion through real gRPC, fake clientsets, and temporary hosts files.
- [x] Reuse the non-creating short-write/close-checked writer for cleanup and cover deletion between cleanup read/write.
- [x] Keep `lineHasDomain` in shared test code and use `errors.Is(err, os.ErrNotExist)` for missing-file assertions.

Focused RED evidence included managed-row deletion after an injected ExternalName failure, three lookups during rollback, cleanup bypassing its read phase, recovery stopping after the first Namespace page, an active empty stream/registry after recovery, and a Darwin resolver snapshot mixing old Services with new Search/Ns. Each behavioral regression passed after its correction. The additional multi-phase isolation scenarios passed as behavior-preserving coverage. External real-cluster and CI acceptance remains outside this no-cluster task.

---

### Task 7: Re-review Transaction and Harness Corrections

- [x] Clone and prune candidate Darwin hosts-only seed buckets absent from successful recovery, retain selected namespaces awaiting snapshots, and publish the map only after complete success without mutating live Service state or ResolverServices.
- [x] Pass coherent cleanup read/write hooks and preserve the both-hooks lock bypass while retaining production non-creating checked writes.
- [x] Exercise actual public Darwin `UpdateServices` and `UpdateNamespaces`/candidate `SetupDNS` concurrency hermetically, proving candidate-local locking and candidate/newer snapshot ordering.
- [x] Delete the unsafe test-only retry wrapper and make all tests pass explicit retry/session contexts.

The stale-seed regression was RED with `ghost` still present after recovery; paired-hook cleanup was RED with its managed row left in the hooked file; the public Darwin protocol test first required its deterministic pre-application seam. All became GREEN after the corrections. The public protocol and wrapper changes are behavior-preserving coverage/hygiene, not claims of a production failure beyond the confirmed seed and cleanup-hook defects.

---

### Task 8: Closure Seed Initialization and Hermetic Coverage

- [x] Initialize candidate hosts-only state from ResolverServices when no snapshot has initialized the maps, prune before candidate hosts reconciliation, and publish a non-nil pruned map only on success.
- [x] Preserve a published pruned map during later first-live-map initialization so late snapshots and empty-bucket cleanup cannot reseed deleted namespaces; retain selected seeds and rollback atomicity.
- [x] Capture/no-op every relevant Darwin resolver application in no-cluster recovery tests, assert captured empty-snapshot application, and use the logger-bearing fixture context in paired cleanup coverage.

Distinct pre-snapshot and late-snapshot regressions were RED respectively because no initialized pruned map was published and the late snapshot recreated `ghost`. Both became GREEN with final internal-map, cache, ResolverServices, and actual hosts-byte assertions. All relevant Darwin recovery tests install resolver hooks before public update calls; no real resolver I/O, scutil, netstat, race detector, or external cluster is used.

---

## Final Review Checklist

- [ ] `rg -n 'Services\((v1\.)?NamespaceAll\)' pkg/network` returns no all-namespace Service List.
- [ ] `git diff -- pkg/daemon/rpc` is empty and no generated file changed.
- [ ] `git diff -- cmd` is empty.
- [ ] Every watcher passes its namespace through RPC, logs, per-stream state, and `UpdateServices`.
- [ ] An empty snapshot from namespace A preserves namespace B.
- [ ] Hosts address update, deletion, priority change, reconnect, and cancellation are covered by real file tests.
- [ ] Hosts read-modify-write holds the path-appropriate inter-process lock.
- [ ] Windows uses only its previous single namespace watcher.
- [ ] Search expansion emits only `<namespace>.svc.<cluster-domain>` additions.
- [ ] Initial Namespace List failure recovers without reconnecting the VPN.
- [ ] Final CI evidence refers to one exact final HEAD and includes the required real-cluster scenarios.
