package xds

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	udpproxyv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/udp/udp_proxy/v3"
	envoycache "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	logrus "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

func TestIntegration_StateSeparation_PublisherFeedsXDSWithoutMutatingDesired(t *testing.T) {
	ctx := context.Background()
	desired := []*controlplane.Virtual{{
		SchemaVersion: controlplane.CurrentSchemaVersion,
		Namespace:     "default",
		UID:           "deployments.apps.reviews",
		Selector:      "app=reviews",
		Ports: []controlplane.ContainerPort{
			{ContainerPort: 9080, Protocol: corev1.ProtocolTCP},
			{ContainerPort: 9081, Protocol: corev1.ProtocolUDP},
		},
		Rules: []*controlplane.Rule{
			{
				OwnerID: "owner-a", LocalTunIPv4: "198.18.0.1", LocalTunIPv6: "2001:db8::1", IsAgent: true,
				Headers: map[string]string{"env": "alice"}, PortMap: map[int32]string{9080: "19080", 9081: "19081"},
			},
			{
				OwnerID: "owner-b", LocalTunIPv4: "198.18.0.2", LocalTunIPv6: "2001:db8::2", IsAgent: true,
				Headers: map[string]string{"env": "bob"}, PortMap: map[int32]string{9080: "29080", 9081: "29081"},
			},
		},
	}}
	desiredYAML, err := yaml.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"},
		Data:       map[string]string{config.KeyEnvoy: string(desiredYAML)},
	}
	podA := newPublisherTestPod()
	podB := newPublisherTestPod()
	podB.Name, podB.UID, podB.Status.PodIP = "reviews-y", "uid-2", "10.244.0.6"
	clientset := fake.NewSimpleClientset(cm, podA, podB)
	publisher := NewAttachmentPublisher(clientset, "kubevpn")
	if err := publisher.reconcileOnce(ctx); err != nil {
		t.Fatalf("first publisher reconcile with two UDP owners failed: %v", err)
	}
	stored, err := clientset.CoreV1().ConfigMaps("kubevpn").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Data[config.KeyEnvoy] != string(desiredYAML) {
		t.Fatal("publisher rewrote desired state")
	}
	firstDerivedYAML := stored.Data[config.KeyAgentXDS]
	if err := publisher.reconcileOnce(ctx); err != nil {
		t.Fatalf("second publisher reconcile with two UDP owners failed: %v", err)
	}
	stored, err = clientset.CoreV1().ConfigMaps("kubevpn").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Data[config.KeyAgentXDS] != firstDerivedYAML {
		t.Fatal("identical publisher reconcile changed derived state")
	}

	var derived []*controlplane.Virtual
	if err := yaml.Unmarshal([]byte(firstDerivedYAML), &derived); err != nil {
		t.Fatal(err)
	}
	if len(derived) != 1 || len(derived[0].AgentOrigins) != 2 {
		t.Fatalf("derived state did not preserve both pod origins: %+v", derived)
	}
	owners := map[string]bool{}
	for _, rule := range derived[0].Rules {
		owners[rule.OwnerID] = true
	}
	if len(derived[0].Rules) != 2 || !owners["owner-a"] || !owners["owner-b"] {
		t.Fatalf("derived state did not preserve Alice and Bob OwnerIDs: %+v", derived[0].Rules)
	}

	var logs bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&logs)
	listeners, _, _, _ := To(derived[0], true, logrus.NewEntry(logger))
	udpCounts := map[string]int{}
	udpAddresses := map[string]string{}
	udpClusters := map[string]string{}
	for _, resource := range listeners {
		l := resource.(*listener.Listener)
		socket := l.Address.GetSocketAddress()
		if socket.GetProtocol() != core.SocketAddress_UDP {
			continue
		}
		udpCounts[l.Name]++
		udpAddresses[l.Name] = socket.GetAddress()
		udpClusters[l.Name] = udpProxyCluster(t, l)
	}
	// Keep the expected origins, ports, and listener names independent of the
	// generated AgentOrigins so deleting an origin's UDP port cannot vacuously pass.
	wantOriginUDP := map[string]int32{"uid-1": 20002, "uid-2": 20004}
	for _, origin := range derived[0].AgentOrigins {
		listenPort, knownOrigin := wantOriginUDP[origin.PodUID]
		found := false
		for _, port := range origin.Ports {
			if port.ContainerPort == 9081 && port.Protocol == corev1.ProtocolUDP && port.AgentListenerPort == listenPort {
				found = true
				break
			}
		}
		if !knownOrigin || !found {
			t.Errorf("origin %s does not contain its required UDP 9081 listener %d: %+v", origin.PodUID, listenPort, origin.Ports)
		}
		delete(wantOriginUDP, origin.PodUID)
	}
	if len(wantOriginUDP) != 0 {
		t.Errorf("missing required origin UDP ports: %v", wantOriginUDP)
	}
	expectedUDPListeners := map[string]struct {
		address, cluster string
	}{
		"default_deployments.apps.reviews.nodes.node-a_20002_UDP":    {address: "0.0.0.0", cluster: "198.18.0.1_19081"},
		"default_deployments.apps.reviews.nodes.node-a_20002_UDP_v6": {address: "::", cluster: "2001:db8::1_19081"},
		"default_deployments.apps.reviews.nodes.node-a_20004_UDP":    {address: "0.0.0.0", cluster: "198.18.0.1_19081"},
		"default_deployments.apps.reviews.nodes.node-a_20004_UDP_v6": {address: "::", cluster: "2001:db8::1_19081"},
	}
	// ProcessFile uses host IPv6 detection rather than To's explicit true above.
	// Filter only the independent expected set; never derive it from actual origins.
	enableIPv6, _ := netutil.DetectSupportIPv6()
	expectedSnapshotUDPListeners := make(map[string]struct {
		address, cluster string
	}, len(expectedUDPListeners))
	for name, expected := range expectedUDPListeners {
		if !enableIPv6 && strings.HasSuffix(name, "_v6") {
			continue
		}
		expectedSnapshotUDPListeners[name] = expected
	}
	for name, expected := range expectedUDPListeners {
		if udpCounts[name] != 1 {
			t.Errorf("UDP listener %s count = %d, want exactly one per origin/family", name, udpCounts[name])
		}
		if udpAddresses[name] != expected.address {
			t.Errorf("UDP listener %s address = %q, want %q", name, udpAddresses[name], expected.address)
		}
		if udpClusters[name] != expected.cluster {
			t.Errorf("UDP listener %s cluster = %q, want deterministic first rule %q", name, udpClusters[name], expected.cluster)
		}
	}
	if len(udpCounts) != len(expectedUDPListeners) {
		t.Errorf("UDP listener names = %v, want independent expected set %v", udpCounts, expectedUDPListeners)
	}
	for _, warning := range []string{
		"UDP 9081: skipping additional IPv4 route for owner owner-b",
		"UDP 9081: skipping additional IPv6 route for owner owner-b",
	} {
		if !strings.Contains(logs.String(), warning) {
			t.Errorf("missing warning %q in logs:\n%s", warning, logs.String())
		}
	}

	snapshotCache := envoycache.NewSnapshotCache(false, envoycache.IDHash{}, logrus.New())
	processor := newProcessor(snapshotCache, logrus.NewEntry(logrus.New()))
	if err := processor.ProcessFile(NotifyMessage{Content: firstDerivedYAML}); err != nil {
		t.Fatal(err)
	}
	nodeID := util.GenEnvoyUID("default", "deployments.apps.reviews.nodes.node-a")
	snapshot, err := snapshotCache.GetSnapshot(nodeID)
	if err != nil {
		t.Fatalf("derived state did not reach xDS: %v", err)
	}
	snapshotUDPListeners := map[string]*listener.Listener{}
	for name, resource := range snapshot.GetResources(resource.ListenerType) {
		l := resource.(*listener.Listener)
		if l.Address.GetSocketAddress().GetProtocol() == core.SocketAddress_UDP {
			snapshotUDPListeners[name] = l
		}
	}
	if len(snapshotUDPListeners) != len(expectedSnapshotUDPListeners) {
		t.Errorf("ProcessFile published UDP listeners %v, want independent expected set %v (IPv6 enabled=%v)", snapshotUDPListeners, expectedSnapshotUDPListeners, enableIPv6)
	}
	for name, expected := range expectedSnapshotUDPListeners {
		l := snapshotUDPListeners[name]
		if l == nil {
			t.Errorf("ProcessFile snapshot is missing UDP listener %s", name)
			continue
		}
		if l.Name != name {
			t.Errorf("ProcessFile snapshot key %s contains listener %s", name, l.Name)
		}
		if got := l.Address.GetSocketAddress().GetAddress(); got != expected.address {
			t.Errorf("ProcessFile UDP listener %s address = %q, want %q", name, got, expected.address)
		}
		if got := udpProxyCluster(t, l); got != expected.cluster {
			t.Errorf("ProcessFile UDP listener %s cluster = %q, want %q", name, got, expected.cluster)
		}
	}
	routeResources := snapshot.GetResources(resource.RouteType)
	if len(routeResources) != 2 {
		t.Fatalf("TCP RDS resource count = %d, want one per pod origin", len(routeResources))
	}
	wantOrigins := map[string]bool{"10.244.0.5_9080": true, "10.244.0.6_9080": true}
	for _, resource := range routeResources {
		rc := resource.(*route.RouteConfiguration)
		routes := rc.VirtualHosts[0].Routes
		if len(routes) < 3 {
			t.Fatalf("TCP RDS %s has %d routes, want Alice, Bob, and origin", rc.Name, len(routes))
		}
		originRoute := routes[len(routes)-1]
		originCluster := originRoute.GetRoute().GetCluster()
		if len(originRoute.GetMatch().GetHeaders()) != 0 || !wantOrigins[originCluster] {
			t.Errorf("TCP RDS %s last route is not the explicit origin: %+v", rc.Name, originRoute)
		}
		delete(wantOrigins, originCluster)
		seenUsers := map[string]bool{}
		for _, r := range routes[:len(routes)-1] {
			headers := r.GetMatch().GetHeaders()
			if len(headers) != 1 || headers[0].Name != "env" {
				t.Fatalf("unexpected TCP header match in %s: %+v", rc.Name, headers)
			}
			user := headers[0].GetStringMatch().GetExact()
			clusterName := r.GetRoute().GetCluster()
			switch user {
			case "alice":
				if clusterName != "198.18.0.1_19080" && clusterName != "2001:db8::1_19080" {
					t.Errorf("Alice TCP route cluster = %q, want her PortMap endpoint", clusterName)
				}
			case "bob":
				if clusterName != "198.18.0.2_29080" && clusterName != "2001:db8::2_29080" {
					t.Errorf("Bob TCP route cluster = %q, want his PortMap endpoint", clusterName)
				}
			default:
				t.Errorf("unexpected TCP user route %q in %s", user, rc.Name)
			}
			seenUsers[user] = true
		}
		if !seenUsers["alice"] || !seenUsers["bob"] {
			t.Errorf("TCP RDS %s does not contain both Alice and Bob: %+v", rc.Name, routes)
		}
	}
	if len(wantOrigins) != 0 {
		t.Errorf("missing TCP origin fallback routes: %v", wantOrigins)
	}
}

func udpProxyCluster(t *testing.T, l *listener.Listener) string {
	t.Helper()
	proxyConfig := &udpproxyv3.UdpProxyConfig{}
	if err := l.ListenerFilters[0].GetTypedConfig().UnmarshalTo(proxyConfig); err != nil {
		t.Fatalf("decode UDP proxy config for %s: %v", l.Name, err)
	}
	proxyRoute := &udpproxyv3.Route{}
	if err := proxyConfig.GetMatcher().GetOnNoMatch().GetAction().GetTypedConfig().UnmarshalTo(proxyRoute); err != nil {
		t.Fatalf("decode UDP route for %s: %v", l.Name, err)
	}
	return proxyRoute.GetCluster()
}

func TestAttachmentPublisher_IdenticalReconcileSkipsUpdate(t *testing.T) {
	ctx := context.Background()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"},
		Data:       map[string]string{config.KeyEnvoy: publisherVirtualsYAML},
	}
	clientset := fake.NewSimpleClientset(cm, newPublisherTestPod())
	publisher := NewAttachmentPublisher(clientset, "kubevpn")
	if err := publisher.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := clientset.CoreV1().ConfigMaps("kubevpn").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Data[config.KeyEnvoy] != publisherVirtualsYAML || stored.Data[config.KeyAgentXDS] == "" {
		t.Fatal("publisher did not preserve desired state and publish separate derived state")
	}

	var updates int32
	clientset.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		atomic.AddInt32(&updates, 1)
		return false, nil, nil
	})
	if err := publisher.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&updates); got != 0 {
		t.Fatalf("identical reconcile performed %d updates", got)
	}
}

func TestAttachmentPublisher_RestartRebuildsSameDerivedState(t *testing.T) {
	ctx := context.Background()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"},
		Data:       map[string]string{config.KeyEnvoy: publisherVirtualsYAML},
	}
	clientset := fake.NewSimpleClientset(cm, newPublisherTestPod())
	if err := NewAttachmentPublisher(clientset, "kubevpn").reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := clientset.CoreV1().ConfigMaps("kubevpn").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Data[config.KeyEnvoy] != publisherVirtualsYAML {
		t.Fatal("publisher changed desired state")
	}
	derivedBefore := stored.Data[config.KeyAgentXDS]
	allocationsBefore := stored.Data[config.KeyAgentPortAllocations]
	if derivedBefore == "" || allocationsBefore == "" {
		t.Fatal("initial derived state or allocations are missing")
	}
	stored.Data[config.KeyAgentXDS] = `- Namespace: stale
  Uid: stale.nodes.node-a
  agentOrigins:
  - podUID: stale
`
	if _, err := clientset.CoreV1().ConfigMaps("kubevpn").Update(ctx, stored, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := NewAttachmentPublisher(clientset, "kubevpn").reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := clientset.CoreV1().ConfigMaps("kubevpn").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.Data[config.KeyAgentXDS] != derivedBefore || rebuilt.Data[config.KeyAgentPortAllocations] != allocationsBefore {
		t.Fatal("publisher restart did not deterministically rebuild derived state")
	}
	if rebuilt.Data[config.KeyEnvoy] != publisherVirtualsYAML {
		t.Fatal("publisher restart changed desired state")
	}
}

func TestAttachmentPublisher_ConflictRecomputesLatestDesired(t *testing.T) {
	ctx := context.Background()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"},
		Data:       map[string]string{config.KeyEnvoy: publisherVirtualsYAML},
	}
	clientset := fake.NewSimpleClientset(cm, newPublisherTestPod())
	publisher := NewAttachmentPublisher(clientset, "kubevpn")
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	var attempts int32
	clientset.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if atomic.AddInt32(&attempts, 1) != 1 {
			return false, nil, nil
		}
		current, err := clientset.Tracker().Get(gvr, "kubevpn", config.ConfigMapPodTrafficManager)
		if err != nil {
			return true, nil, err
		}
		latest := current.(*corev1.ConfigMap).DeepCopy()
		latest.Data[config.KeyEnvoy] = strings.Replace(
			latest.Data[config.KeyEnvoy], "198.18.0.1", "198.18.0.99", 1,
		)
		if err := clientset.Tracker().Update(gvr, latest, "kubevpn"); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Resource: "configmaps"},
			config.ConfigMapPodTrafficManager,
			fmt.Errorf("injected conflict"),
		)
	})
	if err := publisher.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Fatalf("publisher performed %d update attempts, want 2", got)
	}

	stored, err := clientset.CoreV1().ConfigMaps("kubevpn").Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var desired, derived []*controlplane.Virtual
	if err := yaml.Unmarshal([]byte(stored.Data[config.KeyEnvoy]), &desired); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(stored.Data[config.KeyAgentXDS]), &derived); err != nil {
		t.Fatal(err)
	}
	if len(desired) != 1 || len(derived) != 1 || desired[0].Rules[0].LocalTunIPv4 != "198.18.0.99" || derived[0].Rules[0].LocalTunIPv4 != "198.18.0.99" {
		t.Fatalf("publisher did not recompute latest desired: desired=%+v derived=%+v", desired, derived)
	}
}
