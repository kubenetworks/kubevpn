//go:build integration

package action

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/network"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/elevate"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/exitcode"
)

const documentedClusterContext = "kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027"

func TestClusterAcceptanceContextRewrite(t *testing.T) {
	original := []byte(`apiVersion: v1
kind: Config
clusters:
- name: orbstack
  cluster: {server: "https://orbstack.invalid"}
- name: ack
  cluster: {server: "https://ack.example.invalid"}
contexts:
- name: orbstack
  context: {cluster: orbstack, user: orbstack}
- name: remote
  context: {cluster: ack, user: remote}
current-context: orbstack
users:
- name: orbstack
  user: {token: orbstack-token}
- name: remote
  user: {token: remote-token}
`)
	rewritten, restConfig, err := rewriteClusterAcceptanceKubeconfig(original, "remote")
	if err != nil {
		t.Fatal(err)
	}
	if restConfig.Host != "https://ack.example.invalid" || restConfig.BearerToken != "remote-token" {
		t.Fatalf("selected REST config=%+v", restConfig)
	}
	parsed, err := clientcmd.Load(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.CurrentContext != "remote" {
		t.Fatalf("serialized current context=%q", parsed.CurrentContext)
	}
	factoryConfig, err := util.InitFactoryByBytes(rewritten, "test").ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	if factoryConfig.Host != restConfig.Host || string(rewritten) == string(original) {
		t.Fatalf("factory did not consume the serialized selected context: host=%q", factoryConfig.Host)
	}
}

func TestClusterDockerNetworkPreflight(t *testing.T) {
	tests := []struct {
		name    string
		inspect network.Inspect
		err     error
		want    string
	}{
		{name: "confirmed absent", err: errors.New("network kubevpn-traffic-manager not found")},
		{name: "already exists", inspect: network.Inspect{Name: config.ConfigMapPodTrafficManager}, want: "pre-existing Docker network"},
		{name: "missing docker binary", err: fmt.Errorf("docker binary: %w", osexec.ErrNotFound), want: "refusing to run production Uninstall"},
		{name: "daemon unavailable", err: fmt.Errorf("docker unavailable: %w", config.ErrDockerDaemonNotRunning), want: "refusing to run production Uninstall"},
		{name: "unrelated not found", err: errors.New("unrelated resource not found"), want: "refusing to run production Uninstall"},
		{name: "unknown failure", err: errors.New("permission denied"), want: "refusing to run production Uninstall"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateClusterDockerPreflight(test.inspect, test.err)
			if test.want == "" && err != nil {
				t.Fatalf("preflight failed: %v", err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("preflight error=%v, want substring %q", err, test.want)
			}
		})
	}
}

func TestClusterHostCleanupAlwaysFallsBackToRoot(t *testing.T) {
	userErr := errors.New("user cleanup failed")
	rootErr := errors.New("root cleanup failed")
	var events []string
	cleanup := func(name string, err error) func(context.Context) error {
		return func(ctx context.Context) error {
			if _, bounded := ctx.Deadline(); !bounded {
				t.Errorf("%s cleanup has no independent timeout", name)
			}
			events = append(events, name)
			return err
		}
	}
	err := runClusterHostCleanup(func() { events = append(events, "workers") }, cleanup("user", userErr), cleanup("root", rootErr))
	if !errors.Is(err, userErr) || !errors.Is(err, rootErr) {
		t.Fatalf("cleanup errors=%v, want joined user/root causes", err)
	}
	if got := strings.Join(events, ","); got != "workers,user,root" {
		t.Fatalf("cleanup events=%s, want workers,user,root", got)
	}
}

// TestResourceLifecycleClusterAcceptance uses production connection and sync
// admission, recovery, and Uninstall paths against an isolated real API server.
// It requires privileges for the real root data plane. The only domain fault
// injection is one SyncClone delete error; no clone/route implementation is replaced.
const clusterAcceptanceIsolatedChild = "KUBEVPN_CLUSTER_ACCEPTANCE_ISOLATED_CHILD"

func TestResourceLifecycleClusterAcceptance(t *testing.T) {
	if os.Getenv(clusterAcceptanceIsolatedChild) != "1" {
		home := t.TempDir()
		command := osexec.Command(os.Args[0], "-test.run=^TestResourceLifecycleClusterAcceptance$", "-test.v")
		command.Env = clusterAcceptanceIsolatedEnvironment(os.Environ(), home)
		output, err := command.CombinedOutput()
		t.Logf("isolated acceptance child output:\n%s", output)
		if strings.Contains(string(output), "--- SKIP: TestResourceLifecycleClusterAcceptance") {
			t.Skip("isolated real-cluster acceptance prerequisites are unavailable")
		}
		if err != nil {
			t.Fatalf("isolated real-cluster acceptance child: %v", err)
		}
		return
	}
	assertClusterAcceptanceHomeIsolation(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	clientset, kubeconfig, expectedHost, expectedContext := clusterAcceptanceClient(t, ctx)
	if !elevate.IsAdmin() {
		t.Skip("real-cluster production data-plane acceptance requires elevated TUN/route/DNS privileges")
	}
	preflightCtx, preflightCancel := context.WithTimeout(ctx, 30*time.Second)
	preflightErr := clusterDockerNetworkPreflight(preflightCtx)
	preflightCancel()
	if preflightErr != nil {
		t.Skipf("real-cluster disposable-host prerequisite failed: %v", preflightErr)
	}
	env := newClusterLifecycleEnv(t, ctx, clientset, kubeconfig, expectedHost, expectedContext)

	connectionA := env.connect(ctx, "work-a")
	connectionB := env.connect(ctx, "work-b")
	if connectionA == connectionB {
		t.Fatalf("two manager namespaces produced the same ConnectionID %q", connectionA)
	}
	for _, id := range []string{connectionA, connectionB} {
		env.assertPhase(lifecycle.KindConnection, id, lifecycle.PhaseActive)
		env.assertControlFactory(id)
	}
	env.sync(ctx, "work-a")
	env.sync(ctx, "work-b")
	sessionA := lifecycle.StableID(connectionA, env.namespaces["work-a"], fullStorySource)
	sessionB := lifecycle.StableID(connectionB, env.namespaces["work-b"], fullStorySource)
	for _, id := range []string{sessionA, sessionB} {
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
			env.assertPhase(kind, id, lifecycle.PhaseActive)
		}
	}
	if !env.syncRoutePresent(ctx, "work-a") || !env.syncRoutePresent(ctx, "work-b") {
		t.Fatal("production SyncRoutes were not published")
	}

	if err := env.use(ctx, connectionA); err != nil {
		t.Fatal(err)
	}
	if err := env.unsync(ctx); err != nil {
		t.Fatal(err)
	}
	env.assertPhase(lifecycle.KindSyncSession, sessionA, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindSyncSession, sessionB, lifecycle.PhaseActive)
	env.assertCloneAbsent(sessionA)
	env.assertClonePresent(sessionB)
	if env.syncRoutePresent(ctx, "work-a") || !env.syncRoutePresent(ctx, "work-b") {
		t.Fatal("partial unsync did not preserve exactly route B")
	}

	// Restart root cleanly so no privileged objects are abandoned, then restart
	// the user process. Store replay must recreate the missing root data planes.
	env.restartRoot(ctx)
	env.restartUser(ctx)
	if got := env.current(); got != connectionA {
		t.Fatalf("current after user/root restart=%q, want A", got)
	}
	for _, kind := range []lifecycle.Kind{lifecycle.KindSyncSession, lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
		record := env.record(kind, sessionB)
		if record == nil || record.Phase != lifecycle.PhaseActive || record.Health != lifecycle.HealthUnhealthy {
			t.Fatalf("recovered %s=%+v, want Active/Unhealthy", kind, record)
		}
	}
	if got := env.root.registryList(); len(got) != 2 {
		t.Fatalf("root sessions after restart=%v, want A and B", got)
	}

	cloneErr := errors.New("injected cluster clone delete failure")
	env.cloneFailures[sessionB] = 1
	err := env.disconnect(ctx, connectionB)
	if err == nil || !strings.Contains(err.Error(), cloneErr.Error()) {
		t.Fatalf("disconnect B error=%v", err)
	}
	if got := exitcode.FromError(err); got != exitcode.CleanupFailed {
		t.Fatalf("disconnect B exit code=%d, want %d: %v", got, exitcode.CleanupFailed, err)
	}
	env.assertPhase(lifecycle.KindSyncRoute, sessionB, lifecycle.PhaseRemoved)
	env.assertPhase(lifecycle.KindSyncClone, sessionB, lifecycle.PhaseCleanupPending)
	env.assertPhase(lifecycle.KindConnection, connectionB, lifecycle.PhaseCleanupPending)
	env.assertClonePresent(sessionB)
	if got := env.current(); got != connectionA {
		t.Fatalf("failed cleanup changed current=%q", got)
	}

	if err = env.disconnect(ctx, connectionB); err != nil {
		t.Fatalf("retry disconnect B: %v", err)
	}
	env.assertCloneAbsent(sessionB)
	env.assertPhase(lifecycle.KindConnection, connectionB, lifecycle.PhaseRemoved)
	if got := env.current(); got != connectionA {
		t.Fatalf("current after retry=%q, want A", got)
	}
	env.assertManagerPresent(ctx, "work-a")
	env.assertManagerPresent(ctx, "work-b")

	if err = env.disconnect(ctx, connectionA); err != nil {
		t.Fatal(err)
	}
	env.assertPhase(lifecycle.KindConnection, connectionA, lifecycle.PhaseRemoved)
	env.assertManagerPresent(ctx, "work-a")
	env.assertManagerPresent(ctx, "work-b")
	if got := env.root.registryList(); len(got) != 0 {
		t.Fatalf("root sessions after disconnect=%v", got)
	}
	for _, workload := range []string{"work-a", "work-b"} {
		if _, err = env.clientset.AppsV1().Deployments(env.namespaces[workload]).Get(ctx, "web", metav1.GetOptions{}); err != nil {
			t.Fatalf("disconnect deleted source %s/web: %v", workload, err)
		}
	}
	env.assertNoOrphans(ctx, sessionA, sessionB)

	// Only production Uninstall may remove either shared manager. It receives
	// the same selected-context bytes used by discovery, Connect and Sync.
	for _, workload := range []string{"work-a", "work-b"} {
		if err = env.uninstall(ctx, workload); err != nil {
			t.Fatalf("uninstall %s: %v", workload, err)
		}
		_, err = env.clientset.AppsV1().Deployments(env.managerNamespaces[workload]).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("manager %s still exists after explicit uninstall: %v", workload, err)
		}
	}
}

func clusterAcceptanceIsolatedEnvironment(environment []string, home string) []string {
	result := make([]string, 0, len(environment)+4)
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME", "USERPROFILE", "KUBECONFIG", clusterAcceptanceIsolatedChild:
			continue
		}
		result = append(result, entry)
	}
	return append(result,
		"HOME="+home, "USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "ambient-must-not-be-used"),
		clusterAcceptanceIsolatedChild+"=1",
	)
}

func assertClusterAcceptanceHomeIsolation(t *testing.T) {
	t.Helper()
	home := os.Getenv("HOME")
	if home == "" || home != os.Getenv("USERPROFILE") {
		t.Fatalf("isolated HOME/USERPROFILE are not established before initialization: %q/%q", home, os.Getenv("USERPROFILE"))
	}
	paths := map[string]string{
		"config": config.GetConfigFile(), "legacy Store": config.GetDBPath(), "lifecycle Store": config.GetLifecycleStorePath(),
		"temp": config.GetTempPath(), "process references": config.GetProcessReferencePath(),
		"user log": config.GetDaemonLogPath(false), "root log": config.GetDaemonLogPath(true),
		"user socket": config.GetSockPath(false), "root socket": config.GetSockPath(true),
		"user pid": config.GetPidPath(false), "root pid": config.GetPidPath(true), "syncthing": config.GetSyncthingPath(),
	}
	for owner, path := range paths {
		relative, err := filepath.Rel(home, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			t.Fatalf("%s path %q escapes pre-initialization HOME %q", owner, path, home)
		}
	}
}

func rewriteClusterAcceptanceKubeconfig(content []byte, contextName string) ([]byte, *rest.Config, error) {
	raw, err := clientcmd.Load(content)
	if err != nil {
		return nil, nil, fmt.Errorf("parse acceptance kubeconfig: %w", err)
	}
	if contextName == "" {
		return nil, nil, errors.New("acceptance context is empty")
	}
	if raw.Contexts[contextName] == nil {
		return nil, nil, fmt.Errorf("acceptance context %q not found", contextName)
	}
	// Rewrite and serialize the selection once. All discovery clients, control
	// sessions, root requests, and sync factories consume only these bytes.
	raw.CurrentContext = contextName
	rewritten, err := clientcmd.Write(*raw)
	if err != nil {
		return nil, nil, fmt.Errorf("serialize selected acceptance context: %w", err)
	}
	clientConfig, err := clientcmd.NewClientConfigFromBytes(rewritten)
	if err != nil {
		return nil, nil, fmt.Errorf("load selected acceptance bytes: %w", err)
	}
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("build REST config from selected bytes: %w", err)
	}
	return rewritten, restConfig, nil
}

func clusterAcceptanceClient(t *testing.T, ctx context.Context) (kubernetes.Interface, []byte, string, string) {
	t.Helper()
	path := os.Getenv("KUBEVPN_TEST_KUBECONFIG")
	if path == "" {
		path = "/data/.kube/config"
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("real-cluster acceptance unavailable: read explicit kubeconfig %s: %v", path, err)
	}
	contextName := os.Getenv("KUBEVPN_TEST_CONTEXT")
	if contextName == "" && path == "/data/.kube/config" {
		// Never use the documented file's unreachable orbstack default.
		contextName = documentedClusterContext
	}
	kubeconfig, restConfig, err := rewriteClusterAcceptanceKubeconfig(content, contextName)
	if err != nil {
		t.Fatalf("rewrite acceptance kubeconfig %s to context %q: %v", path, contextName, err)
	}
	timeout := 30 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	restConfig.Timeout = timeout
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = clientset.Discovery().ServerVersion(); err != nil {
		t.Fatalf("acceptance API server %s is unavailable: %v", restConfig.Host, err)
	}
	return clientset, kubeconfig, restConfig.Host, contextName
}

func validateClusterDockerPreflight(inspect network.Inspect, inspectErr error) error {
	if inspectErr == nil {
		return fmt.Errorf("pre-existing Docker network %q found; production Uninstall requires a disposable host or prior external removal", inspect.Name)
	}
	// Reject tool/transport failures before considering textual absence. A missing
	// docker binary also uses the phrase "not found" but proves nothing about the
	// target network.
	if errors.Is(inspectErr, osexec.ErrNotFound) || errors.Is(inspectErr, config.ErrDockerDaemonNotRunning) {
		return fmt.Errorf("cannot verify that Docker network %q is absent; refusing to run production Uninstall on a non-disposable host: %w", config.ConfigMapPodTrafficManager, inspectErr)
	}
	lower := strings.ToLower(inspectErr.Error())
	if strings.Contains(lower, strings.ToLower(config.ConfigMapPodTrafficManager)) &&
		(strings.Contains(lower, "not found") || strings.Contains(lower, "no such network")) {
		return nil
	}
	return fmt.Errorf("cannot verify that Docker network %q is absent; refusing to run production Uninstall on a non-disposable host: %w", config.ConfigMapPodTrafficManager, inspectErr)
}

func clusterDockerNetworkPreflight(ctx context.Context) error {
	inspect, err := util.NetworkInspect(ctx, config.ConfigMapPodTrafficManager)
	return validateClusterDockerPreflight(inspect, err)
}

const clusterHostCleanupTimeout = 2 * time.Minute

func runClusterHostCleanup(stopWorkers func(), userCleanup, rootCleanup func(context.Context) error) error {
	stopWorkers()
	var userErr error
	if userCleanup != nil {
		ctx, cancel := context.WithTimeout(context.Background(), clusterHostCleanupTimeout)
		userErr = userCleanup(ctx)
		cancel()
	}
	var rootErr error
	if rootCleanup != nil {
		// Always use a fresh timeout: user failure, cancellation, or timeout must
		// never prevent privileged root cleanup.
		ctx, cancel := context.WithTimeout(context.Background(), clusterHostCleanupTimeout)
		rootErr = rootCleanup(ctx)
		cancel()
	}
	return errors.Join(userErr, rootErr)
}

type clusterLifecycleEnv struct {
	t                 *testing.T
	testCtx           context.Context
	cleanupOnce       sync.Once
	users             []*Server
	clientset         kubernetes.Interface
	kubeconfig        string
	expectedHost      string
	expectedContext   string
	storePath         string
	store             *lifecyclestore.FileStore
	namespaces        map[string]string
	managerNamespaces map[string]string
	managerKeys       map[string]lifecycle.ResourceKey
	ids               map[string]string
	ownerIDs          map[string]string
	logFile           *lumberjack.Logger
	svr               *Server
	root              *Server
	rootRPC           *resourceLifecycleRPC
	rootClient        rpc.DaemonClient
	userRPC           *resourceLifecycleRPC
	userClient        rpc.DaemonClient
	cloneFailures     map[string]int
}

func newClusterLifecycleEnv(t *testing.T, testCtx context.Context, clientset kubernetes.Interface, kubeconfig []byte, expectedHost, expectedContext string) *clusterLifecycleEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KUBECONFIG", filepath.Join(home, "ambient-must-not-be-used"))
	originalProcessAlive := sudoProcessAlive
	sudoProcessAlive = func() bool { return true }
	t.Cleanup(func() { sudoProcessAlive = originalProcessAlive })

	prefix := "kubevpn-lc-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	env := &clusterLifecycleEnv{
		t: t, testCtx: testCtx, clientset: clientset, kubeconfig: string(kubeconfig), expectedHost: expectedHost, expectedContext: expectedContext,
		storePath: filepath.Join(home, "resources.yaml"), logFile: &lumberjack.Logger{Filename: filepath.Join(home, "user.log")},
		namespaces:        map[string]string{"work-a": prefix + "-work-a", "work-b": prefix + "-work-b"},
		managerNamespaces: map[string]string{"work-a": prefix + "-manager-a", "work-b": prefix + "-manager-b"},
		managerKeys:       map[string]lifecycle.ResourceKey{}, ids: map[string]string{}, ownerIDs: map[string]string{}, cloneFailures: map[string]int{},
	}
	for _, workload := range []string{"work-a", "work-b"} {
		env.managerKeys[workload] = lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: env.managerNamespaces[workload] + "/" + config.ConfigMapPodTrafficManager}
	}
	ctx, cancel := context.WithTimeout(testCtx, time.Minute)
	defer cancel()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cleanupCancel()
		for _, workload := range []string{"work-b", "work-a"} {
			for _, namespace := range []string{env.namespaces[workload], env.managerNamespaces[workload]} {
				if err := clientset.CoreV1().Namespaces().Delete(cleanupCtx, namespace, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					t.Errorf("delete test namespace %s: %v", namespace, err)
				}
			}
		}
		_ = env.logFile.Close()
	})
	for _, workload := range []string{"work-a", "work-b"} {
		for _, namespace := range []string{env.namespaces[workload], env.managerNamespaces[workload]} {
			if _, err := clientset.CoreV1().Namespaces().Create(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create test namespace %s: %v", namespace, err)
			}
		}
		if _, err := clientset.AppsV1().Deployments(env.namespaces[workload]).Create(ctx, clusterSourceDeployment(env.namespaces[workload]), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	env.startRoot()
	store, err := lifecyclestore.Open(env.storePath)
	if err != nil {
		t.Fatal(err)
	}
	env.store = store
	env.svr = env.newUser(store)
	env.startUser()
	return env
}

func clusterSourceDeployment(namespace string) *appsv1.Deployment {
	labels := map[string]string{"app": "web"}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "web", Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "pause", Image: "busybox:1.36", Command: []string{"sh", "-c", "sleep 3600"}}}}},
		},
	}
}

func (e *clusterLifecycleEnv) startRoot() {
	logFile := &lumberjack.Logger{Filename: filepath.Join(e.t.TempDir(), "root.log")}
	e.root = &Server{IsSudo: true, LogFile: logFile}
	e.t.Cleanup(func() { _ = logFile.Close() })
	e.rootRPC, e.rootClient = startResourceLifecycleRPC(e.t, &clusterRootTransport{Server: e.root, env: e})
	e.registerHostCleanup()
}

type clusterRootTransport struct {
	*Server
	env *clusterLifecycleEnv
}

func (r *clusterRootTransport) Connect(stream rpc.Daemon_ConnectServer) error {
	request, err := stream.Recv()
	if err != nil {
		return err
	}
	if request.KubeconfigBytes != r.env.kubeconfig {
		return errors.New("root RPC kubeconfig differs from serialized selected context")
	}
	return r.Server.Connect(&clusterCapturedConnectStream{Daemon_ConnectServer: stream, first: request})
}

type clusterCapturedConnectStream struct {
	rpc.Daemon_ConnectServer
	first *rpc.ConnectRequest
}

func (s *clusterCapturedConnectStream) Recv() (*rpc.ConnectRequest, error) {
	if s.first != nil {
		request := s.first
		s.first = nil
		return request, nil
	}
	return s.Daemon_ConnectServer.Recv()
}

func (e *clusterLifecycleEnv) newUser(store lifecycle.Store) *Server {
	svr := &Server{LogFile: e.logFile, resourceStore: store}
	svr.GetClient = func(isSudo bool) (rpc.DaemonClient, error) {
		if isSudo {
			return e.rootClient, nil
		}
		if e.userClient == nil {
			return nil, errors.New("user RPC is stopped")
		}
		return e.userClient, nil
	}
	hooks := resourceadapter.SyncHooks{
		EnsureClone: svr.ensureSyncClone, EnsureRoute: svr.ensureSyncRoute,
		DeleteRoute: svr.deleteSyncRoute, DeleteClone: func(ctx context.Context, record *lifecycle.ResourceRecord) error {
			payload, err := syncPayload(record)
			if err != nil {
				return err
			}
			if e.cloneFailures[payload.SessionID] > 0 {
				e.cloneFailures[payload.SessionID]--
				return errors.New("injected cluster clone delete failure")
			}
			return svr.deleteSyncClone(ctx, record)
		},
		StopWorkers: svr.stopSyncWorkers, Observe: svr.observeSyncResource,
	}
	adapters := svr.lifecycleAdapters()
	adapters[lifecycle.KindSyncClone] = resourceadapter.SyncCloneAdapter{Hooks: hooks}
	svr.resources = lifecycle.NewManager(store, adapters)
	e.users = append(e.users, svr)
	return svr
}

func (e *clusterLifecycleEnv) startUser() {
	e.userRPC, e.userClient = startResourceLifecycleRPC(e.t, e.svr)
	e.registerHostCleanup()
}

func (e *clusterLifecycleEnv) registerHostCleanup() {
	e.t.Cleanup(e.cleanupHost)
}

func (e *clusterLifecycleEnv) cleanupHost() {
	e.cleanupOnce.Do(func() {
		stopWorkers := func() {
			for _, svr := range e.users {
				svr.syncRuntimeMu.Lock()
				runtimes := make([]*syncRuntime, 0, len(svr.syncRuntimes))
				for _, runtime := range svr.syncRuntimes {
					runtimes = append(runtimes, runtime)
				}
				svr.syncRuntimeMu.Unlock()
				for _, runtime := range runtimes {
					if runtime == nil {
						continue
					}
					if runtime.options != nil {
						runtime.options.StopWorkers()
					}
					if runtime.session != nil {
						runtime.session.Teardown()
					}
				}
			}
		}
		var userCleanup func(context.Context) error
		if e.userClient != nil {
			userCleanup = func(ctx context.Context) error { return disconnectAllForHostCleanup(ctx, e.userClient) }
		}
		var rootCleanup func(context.Context) error
		if e.rootClient != nil {
			rootCleanup = func(ctx context.Context) error { return disconnectAllForHostCleanup(ctx, e.rootClient) }
		}
		if err := runClusterHostCleanup(stopWorkers, userCleanup, rootCleanup); err != nil {
			e.t.Logf("real-cluster failure cleanup errors (primary test result preserved): %v", err)
		}
	})
}

func disconnectAllForHostCleanup(ctx context.Context, client rpc.DaemonClient) error {
	stream, err := client.Disconnect(ctx)
	if err != nil {
		return err
	}
	all := true
	if err = stream.Send(&rpc.DisconnectRequest{All: &all}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *clusterLifecycleEnv) connect(ctx context.Context, workload string) string {
	e.t.Helper()
	stream, err := e.userClient.Connect(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	request := &rpc.ConnectRequest{Namespace: e.namespaces[workload], ManagerNamespace: e.managerNamespaces[workload], KubeconfigBytes: e.kubeconfig, Image: config.Image}
	if err = stream.Send(request); err != nil {
		e.t.Fatal(err)
	}
	_ = stream.CloseSend()
	var id string
	for {
		response, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			e.t.Fatalf("production Connect %s: %v", workload, recvErr)
		}
		if response.GetConnectionID() != "" {
			id = response.GetConnectionID()
		}
	}
	if id == "" {
		e.t.Fatal("production Connect returned empty ConnectionID")
	}
	e.ids[workload] = id
	connection, _ := e.svr.registry.find(id)
	control, ok := connection.(*handler.ConnectOptions)
	if !ok {
		e.t.Fatalf("production connection %s has type %T", id, connection)
	}
	e.ownerIDs[workload] = control.GetOwnerID()
	var retained rpc.ConnectRequest
	if err = proto.Unmarshal(control.GetRequestRaw(), &retained); err != nil {
		e.t.Fatal(err)
	}
	if retained.KubeconfigBytes != e.kubeconfig {
		e.t.Fatal("retained control request lost serialized selected context")
	}
	return id
}

func (e *clusterLifecycleEnv) sync(ctx context.Context, workload string) {
	e.t.Helper()
	stream, err := e.userClient.Sync(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	request := &rpc.SyncRequest{Namespace: e.namespaces[workload], Workloads: []string{fullStorySource}, KubeconfigBytes: e.kubeconfig, Image: config.Image, LocalDir: e.t.TempDir(), RemoteDir: "/tmp/kubevpn-lifecycle", TargetContainer: "pause"}
	if err = stream.Send(request); err != nil {
		e.t.Fatal(err)
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			e.t.Fatalf("production Sync %s: %v", workload, err)
		}
	}
	sessionID := lifecycle.StableID(e.ids[workload], e.namespaces[workload], fullStorySource)
	runtime := e.svr.getSyncRuntime(sessionID)
	if runtime == nil {
		e.t.Fatalf("sync runtime %s is missing", sessionID)
	}
	if err = e.assertFactory(runtime.options.GetFactory(), "sync "+sessionID); err != nil {
		e.t.Fatal(err)
	}
}

func (e *clusterLifecycleEnv) unsync(ctx context.Context) error {
	stream, err := e.userClient.Unsync(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.UnsyncRequest{Workloads: []string{fullStorySource}}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *clusterLifecycleEnv) use(ctx context.Context, id string) error {
	_, err := e.userClient.ConnectionUse(ctx, &rpc.ConnectionUseRequest{ConnectionID: id})
	return err
}

func (e *clusterLifecycleEnv) disconnect(ctx context.Context, id string) error {
	stream, err := e.userClient.Disconnect(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(&rpc.DisconnectRequest{ConnectionID: &id}); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *clusterLifecycleEnv) uninstall(ctx context.Context, workload string) error {
	stream, err := e.userClient.Uninstall(ctx)
	if err != nil {
		return err
	}
	request := &rpc.UninstallRequest{Namespace: e.managerNamespaces[workload], KubeconfigBytes: e.kubeconfig}
	if err = stream.Send(request); err != nil {
		return err
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (e *clusterLifecycleEnv) restartRoot(ctx context.Context) {
	stream, err := e.rootClient.Disconnect(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	all := true
	if err = stream.Send(&rpc.DisconnectRequest{All: &all}); err != nil {
		e.t.Fatal(err)
	}
	_ = stream.CloseSend()
	for {
		_, err = stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			e.t.Fatalf("clean root restart: %v", err)
		}
	}
	e.rootRPC.Close()
	e.startRoot()
}

func (e *clusterLifecycleEnv) restartUser(ctx context.Context) {
	for _, runtime := range e.svr.syncRuntimes {
		if runtime != nil {
			if runtime.options != nil {
				runtime.options.StopWorkers()
			}
			if runtime.session != nil {
				runtime.session.Teardown()
			}
		}
	}
	e.userRPC.Close()
	e.userClient = nil
	store, err := lifecyclestore.Open(e.storePath)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = store
	e.svr = e.newUser(store)
	e.startUser()
	e.svr.RestoreAndReconcile(ctx)
}

func (e *clusterLifecycleEnv) assertFactory(factory cmdutil.Factory, owner string) error {
	if factory == nil {
		return fmt.Errorf("%s factory is nil", owner)
	}
	config, err := factory.ToRESTConfig()
	if err != nil {
		return fmt.Errorf("%s REST config: %w", owner, err)
	}
	if config.Host != e.expectedHost {
		return fmt.Errorf("%s REST host %q, want selected context host %q", owner, config.Host, e.expectedHost)
	}
	raw, err := clientcmd.Load([]byte(e.kubeconfig))
	if err != nil {
		return fmt.Errorf("%s selected kubeconfig: %w", owner, err)
	}
	if raw.CurrentContext != e.expectedContext {
		return fmt.Errorf("%s current context %q, want %q", owner, raw.CurrentContext, e.expectedContext)
	}
	return nil
}

func (e *clusterLifecycleEnv) assertControlFactory(id string) {
	e.t.Helper()
	connection, _ := e.svr.registry.find(id)
	control, ok := connection.(*handler.ConnectOptions)
	if !ok {
		e.t.Fatalf("control %s has type %T", id, connection)
	}
	if err := e.assertFactory(control.GetFactory(), "control "+id); err != nil {
		e.t.Fatal(err)
	}
	rootConnection, _ := e.root.registry.find(id)
	dataPlane, ok := rootConnection.(*handler.DataSession)
	if !ok {
		e.t.Fatalf("root connection %s has type %T", id, rootConnection)
	}
	if err := e.assertFactory(dataPlane.GetFactory(), "root "+id); err != nil {
		e.t.Fatal(err)
	}
}

func (e *clusterLifecycleEnv) record(kind lifecycle.Kind, id string) *lifecycle.ResourceRecord {
	return e.store.Snapshot().Resources[lifecycle.ResourceKey{Kind: kind, ID: id}]
}

func (e *clusterLifecycleEnv) assertPhase(kind lifecycle.Kind, id string, phase lifecycle.Phase) {
	e.t.Helper()
	if record := e.record(kind, id); record == nil || record.Phase != phase {
		e.t.Fatalf("%s/%s=%+v, want %s", kind, id, record, phase)
	}
}

func (e *clusterLifecycleEnv) assertClonePresent(sessionID string) {
	e.t.Helper()
	ref := e.record(lifecycle.KindSyncClone, sessionID).ObjectRef
	if _, err := e.clientset.AppsV1().Deployments(ref.Namespace).Get(e.testCtx, ref.Name, metav1.GetOptions{}); err != nil {
		e.t.Fatalf("clone %s/%s absent: %v", ref.Namespace, ref.Name, err)
	}
}

func (e *clusterLifecycleEnv) assertCloneAbsent(sessionID string) {
	e.t.Helper()
	ref := e.record(lifecycle.KindSyncClone, sessionID).ObjectRef
	if _, err := e.clientset.AppsV1().Deployments(ref.Namespace).Get(e.testCtx, ref.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		e.t.Fatalf("clone %s/%s still exists: %v", ref.Namespace, ref.Name, err)
	}
}

func (e *clusterLifecycleEnv) assertManagerPresent(ctx context.Context, workload string) {
	e.t.Helper()
	if _, err := e.clientset.AppsV1().Deployments(e.managerNamespaces[workload]).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{}); err != nil {
		e.t.Fatalf("shared manager %s missing before explicit uninstall: %v", workload, err)
	}
	e.assertPhase(lifecycle.KindTrafficManager, e.managerKeys[workload].ID, lifecycle.PhaseActive)
}

func (e *clusterLifecycleEnv) syncRoutePresent(ctx context.Context, workload string) bool {
	cm, err := e.clientset.CoreV1().ConfigMaps(e.managerNamespaces[workload]).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	var virtuals []controlplane.Virtual
	if err = yaml.Unmarshal([]byte(cm.Data[config.KeyEnvoy]), &virtuals); err != nil {
		e.t.Fatal(err)
	}
	for _, virtual := range virtuals {
		for _, rule := range virtual.Rules {
			if rule.OwnerID == e.ownerIDs[workload] && rule.SyncTarget != nil {
				return true
			}
		}
	}
	return false
}

func (e *clusterLifecycleEnv) assertNoOrphans(ctx context.Context, sessionIDs ...string) {
	e.t.Helper()
	for _, sessionID := range sessionIDs {
		for _, kind := range []lifecycle.Kind{lifecycle.KindSyncClone, lifecycle.KindSyncRoute} {
			if record := e.record(kind, sessionID); record != nil && record.Phase != lifecycle.PhaseRemoved {
				e.t.Fatalf("orphan lifecycle record %s/%s=%s", kind, sessionID, record.Phase)
			}
		}
		e.assertCloneAbsent(sessionID)
	}
	for _, workload := range []string{"work-a", "work-b"} {
		if e.syncRoutePresent(ctx, workload) {
			e.t.Fatalf("orphan production SyncRoute for %s", workload)
		}
	}
}

func (e *clusterLifecycleEnv) current() string {
	_, current := e.svr.registry.snapshot()
	return current
}
