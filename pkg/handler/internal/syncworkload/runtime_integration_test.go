package syncworkload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	clusterworkload "github.com/wencaiwulue/kubevpn/v2/pkg/cluster/workload"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

type testLocalClient struct {
	stopping    chan struct{}
	done        chan struct{}
	stopOnce    sync.Once
	releaseOnce sync.Once
}

func (c *testLocalClient) Stop()                 { c.stopOnce.Do(func() { close(c.stopping) }); <-c.done }
func (c *testLocalClient) Done() <-chan struct{} { return c.done }
func (c *testLocalClient) Err() error            { return nil }
func (c *testLocalClient) release()              { c.releaseOnce.Do(func() { close(c.done) }) }

// Exercise real owner resolution, pod mutation, dynamic create/delete, ready-pod
// discovery, and runtime cancellation without starting the user's embedded
// Syncthing process or reading an ambient kubeconfig.
func TestRuntime_CloneReadyCancelCleanup(t *testing.T) {
	for _, failStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("startFailure=%v", failStart), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			client := fake.NewSimpleClientset()
			original := appsv1.Deployment{
				TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "test", Generation: 1, ResourceVersion: "1", UID: "original", Labels: map[string]string{"source-only": "controller-label"}},
				Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "app"}},
					Template: v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "app"}}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "app", Image: "original:v1"}}}}},
				Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
			}
			var mu sync.Mutex
			var clone *unstructured.Unstructured
			var events []string
			write := func(w http.ResponseWriter, obj any) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(obj)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Query().Get("watch") == "true" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					<-req.Context().Done()
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch req.URL.Path {
				case "/api":
					write(w, metav1.APIVersions{Versions: []string{"v1"}})
				case "/api/v1":
					write(w, metav1.APIResourceList{GroupVersion: "v1"})
				case "/apis":
					write(w, metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}}})
				case "/apis/apps/v1":
					write(w, metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
				case "/apis/apps/v1/namespaces/test/deployments/app":
					events = append(events, "original-get")
					write(w, original)
				case "/apis/apps/v1/namespaces/test/deployments":
					if req.Method != http.MethodPost {
						events = append(events, "rollout")
						write(w, appsv1.DeploymentList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DeploymentList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []appsv1.Deployment{original}})
						return
					}
					clone = &unstructured.Unstructured{}
					if err := json.NewDecoder(req.Body).Decode(clone); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					events = append(events, "create")
					_, err := client.CoreV1().Pods("test").Create(ctx, &v1.Pod{
						ObjectMeta: metav1.ObjectMeta{Name: "clone-pod", Namespace: "test", Labels: clone.GetLabels()},
						Status:     v1.PodStatus{Phase: v1.PodRunning, PodIP: "10.0.0.2", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
					}, metav1.CreateOptions{})
					if err != nil {
						t.Error(err)
					}
					write(w, clone)
				default:
					if clone != nil && strings.HasSuffix(req.URL.Path, "/"+clone.GetName()) {
						if req.Method == http.MethodDelete {
							events = append(events, "delete")
							write(w, metav1.Status{Status: metav1.StatusSuccess})
							return
						}
						write(w, clone)
						return
					}
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			factory := util.InitFactoryByBytes([]byte("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: "+server.URL+"\ncontexts:\n- name: test\n  context:\n    cluster: test\n    namespace: test\ncurrent-context: test\n"), "test")
			cfg := Config{WorkloadNamespace: "test", Workloads: []string{"deployments/app"}, Headers: map[string]string{"user": "alice"}, LocalDir: t.TempDir(), RemoteDir: "/app", TargetContainer: "app", TargetImage: "debug:v2", ConnectionID: "conn-a", SyncSessionID: "session-a", OwnerID: "owner-a"}
			r := New(ctx, cfg, client, factory, nil, nil)
			defer r.Stop()
			var workerCtx context.Context
			startErr := errors.New("syncthing startup failed")
			localHandle := &testLocalClient{stopping: make(chan struct{}), done: make(chan struct{})}
			defer localHandle.release()
			r.startClient = func(c context.Context, dir, local, remote string) (localClient, error) {
				workerCtx = c
				if dir != cfg.LocalDir || remote != "10.0.0.2:22000" || !strings.HasPrefix(local, "127.0.0.1:") {
					t.Errorf("unexpected client arguments: %s %s %s", dir, local, remote)
				}
				if failStart {
					return nil, startErr
				}
				return localHandle, nil
			}
			err := r.DoSync(ctx, "vpn:v1")
			if failStart && !errors.Is(err, startErr) || !failStart && err != nil {
				t.Fatalf("DoSync: %v", err)
			}
			mu.Lock()
			created := clone.DeepCopy()
			mu.Unlock()
			spec, _, err := clusterworkload.GetPodTemplateSpecPath(created)
			if err != nil {
				t.Fatal(err)
			}
			if created.GetLabels()["source-only"] != "controller-label" {
				t.Fatal("source controller labels should remain on the cloned controller")
			}
			generatedLabels := GeneratedPodLabels("app", created.GetName())
			wantLabels := maps.Clone(generatedLabels)
			wantLabels["kubevpn.io/connection-id"] = cfg.ConnectionID
			wantLabels["kubevpn.io/sync-session-id"] = cfg.SyncSessionID
			wantLabels["kubevpn.io/owner-id"] = cfg.OwnerID
			for key, value := range wantLabels {
				if created.GetLabels()[key] != value {
					t.Errorf("controller label %s=%q, want %q", key, created.GetLabels()[key], value)
				}
			}
			if !maps.Equal(spec.Labels, wantLabels) {
				t.Fatalf("pod labels=%v, want generated sync and ownership labels", spec.Labels)
			}
			selector, found, err := unstructured.NestedStringMap(created.Object, "spec", "selector", "matchLabels")
			if err != nil || !found {
				t.Fatalf("clone selector: found=%v err=%v", found, err)
			}
			if !maps.Equal(selector, generatedLabels) {
				t.Fatalf("controller selector=%v, want only generated sync labels %v", selector, generatedLabels)
			}
			wantSelector := labels.SelectorFromSet(generatedLabels).String()
			var podListSelectors []string
			for _, action := range client.Actions() {
				if action.GetResource().Resource != "pods" {
					continue
				}
				listAction, ok := action.(k8stesting.ListAction)
				if !ok {
					continue
				}
				podListSelectors = append(podListSelectors, listAction.GetListRestrictions().Labels.String())
			}
			if len(podListSelectors) < 2 {
				t.Fatalf("pod List selectors=%v, want readiness and IP-tracking observations", podListSelectors)
			}
			for _, selector := range podListSelectors {
				if selector != wantSelector {
					t.Errorf("pod List selector=%q, want generated-only selector %q", selector, wantSelector)
				}
			}
			if created.GetUID() != "" || created.GetName() == original.Name || len(spec.Spec.Containers) != 2 {
				t.Fatalf("invalid clone: %v", created)
			}
			app := spec.Spec.Containers[0]
			if app.Image != cfg.TargetImage || app.Command[0] != "tail" || spec.Annotations[config.KUBECONFIG] != "" {
				t.Fatalf("clone configuration lost: %+v", spec)
			}
			if spec.Spec.Containers[1].Name != config.ContainerSidecarSyncthing {
				t.Fatalf("clone must contain only app and syncthing: %v", spec.Spec.Containers)
			}
			targets := r.TargetWorkloadNames()
			if targets["deployments/app"] != "deployments/"+created.GetName() {
				t.Fatalf("missing clone status: %v", targets)
			}
			delete(targets, "deployments/app")
			if len(r.TargetWorkloadNames()) != 1 {
				t.Fatal("status snapshot aliases runtime state")
			}
			if !failStart && r.GetSyncthingGUIAddr() == "" {
				t.Fatal("GUI status missing")
			}
			r.cancel()
			if workerCtx == nil || workerCtx.Err() == nil {
				t.Fatal("local sync was not cancelled")
			}
			if ctx.Err() != nil {
				t.Fatal("runtime stop cancelled session")
			}
			cleanupDone := make(chan error, 1)
			go func() { cleanupDone <- r.Cleanup(ctx) }()
			if !failStart {
				select {
				case <-localHandle.stopping:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				select {
				case err := <-cleanupDone:
					t.Fatalf("cleanup returned before local client exited: %v", err)
				default:
				}
				localHandle.release()
			}
			select {
			case err := <-cleanupDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			mu.Lock()
			defer mu.Unlock()
			deleteIndex, rolloutIndex := -1, -1
			for i, event := range events {
				if event == "delete" {
					deleteIndex = i
				}
				if event == "rollout" {
					rolloutIndex = i
				}
			}
			if deleteIndex < 0 {
				t.Fatalf("clone was not deleted: %v", events)
			}
			if rolloutIndex >= 0 {
				t.Fatalf("original workload must not be rolled or watched during sync cleanup: %v", events)
			}
		})
	}
}

func TestRuntimeCleanupSelectedSessionStopsOnlyItsWorkers(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metav1.APIVersions{Versions: []string{"v1"}})
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metav1.APIResourceList{GroupVersion: "v1"})
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}}}})
	})
	mux.HandleFunc("/apis/apps/v1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment"}}})
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/test/deployments/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/apis/apps/v1/namespaces/test/deployments/")
		clone := appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test"}}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleted = append(deleted, name)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusSuccess})
			return
		}
		_ = json.NewEncoder(w).Encode(clone)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	factory := util.InitFactoryByBytes([]byte("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: "+server.URL+"\ncontexts:\n- name: test\n  context:\n    cluster: test\n    namespace: test\ncurrent-context: test\n"), "test")
	runtimeA := New(context.Background(), Config{WorkloadNamespace: "test", Workloads: []string{"deployments/a"}}, fake.NewSimpleClientset(), factory, nil, map[string]string{"deployments/a": "deployments/a-sync"})
	runtimeB := New(context.Background(), Config{WorkloadNamespace: "test", Workloads: []string{"deployments/b"}}, fake.NewSimpleClientset(), factory, nil, map[string]string{"deployments/b": "deployments/b-sync"})
	clientA := &testLocalClient{stopping: make(chan struct{}), done: make(chan struct{})}
	clientB := &testLocalClient{stopping: make(chan struct{}), done: make(chan struct{})}
	runtimeA.clients = []localClient{clientA}
	runtimeB.clients = []localClient{clientB}
	defer clientA.release()
	defer clientB.release()

	cleanupDone := make(chan error, 1)
	go func() { cleanupDone <- runtimeA.Cleanup(context.Background()) }()
	select {
	case <-clientA.stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime A did not stop its worker")
	}
	mu.Lock()
	gotDeleted := slices.Clone(deleted)
	mu.Unlock()
	if !slices.Equal(gotDeleted, []string{"a-sync"}) {
		t.Fatalf("worker stopped before its clone was deleted: %v", gotDeleted)
	}
	select {
	case <-clientB.stopping:
		t.Fatal("cleaning runtime A stopped runtime B's worker")
	default:
	}
	if got := runtimeB.TargetWorkloadNames()["deployments/b"]; got != "deployments/b-sync" {
		t.Fatalf("runtime A cleared B's clone mapping: %q", got)
	}
	clientA.release()
	if err := <-cleanupDone; err != nil {
		t.Fatal(err)
	}
	if got := runtimeA.TargetWorkloadNames()["deployments/a"]; got != "deployments/a-sync" {
		t.Fatalf("cleanup erased its ownership mapping instead of preserving a retry snapshot: %q", got)
	}
}
