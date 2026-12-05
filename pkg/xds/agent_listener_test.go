package xds

import (
	"testing"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"github.com/sirupsen/logrus"
)

func TestBaseVirtualWithoutOriginsProducesNoResources(t *testing.T) {
	virtual := &Virtual{
		Namespace: "default", UID: "deployments.apps.reviews",
		Ports: []ContainerPort{{ContainerPort: 9080, Protocol: "TCP"}},
		Rules: []*Rule{{OwnerID: "owner-a", LocalTunIPv4: "198.18.0.1", PortMap: map[int32]string{9080: "9080"}}},
	}
	listeners, clusters, routes, endpoints := To(virtual, false, logrus.NewEntry(logrus.New()))
	if len(listeners) != 0 || len(clusters) != 0 || len(routes) != 0 || len(endpoints) != 0 {
		t.Fatalf("base Virtual must not produce legacy data-plane resources: %d %d %d %d", len(listeners), len(clusters), len(routes), len(endpoints))
	}
}

func TestAgentOrigins_DirectListenersAndExplicitPodRoutes(t *testing.T) {
	virtual := &Virtual{
		Namespace:         "default",
		UID:               "deployments.apps.reviews.nodes.node-a",
		AgentListenerPort: 20000,
		Ports: []ContainerPort{
			{ContainerPort: 9080, Protocol: "TCP"},
			{ContainerPort: 9081, Protocol: "UDP"},
		},
		AgentOrigins: []*AgentOrigin{
			{PodUID: "pod-a", PodIP: "10.244.0.5", Ports: []AgentOriginPort{
				{ContainerPort: 9080, Protocol: "TCP", AgentListenerPort: 20001},
				{ContainerPort: 9081, Protocol: "UDP", AgentListenerPort: 20002},
			}},
			{PodUID: "pod-b", PodIP: "10.244.0.6", Ports: []AgentOriginPort{
				{ContainerPort: 9080, Protocol: "TCP", AgentListenerPort: 20003},
				{ContainerPort: 9081, Protocol: "UDP", AgentListenerPort: 20004},
			}},
			{PodUID: "service-reviews", ServiceName: "reviews", PodIP: "10.96.0.10", OriginIP: "10.96.0.10", Ports: []AgentOriginPort{
				{ContainerPort: 9080, Protocol: "TCP", OriginPort: 80, AgentListenerPort: 20005},
			}},
		},
		Rules: []*Rule{{
			OwnerID:      "owner-1",
			LocalTunIPv4: "198.18.0.1",
			LocalTunIPv6: "2001:2::1",
			PortMap:      map[int32]string{9080: "9080", 9081: "9081"},
			IsAgent:      true,
		}},
	}
	listeners, clusters, routes, endpoints := To(virtual, true, logrus.NewEntry(logrus.New()))

	wantTCP := map[string]int32{"10.244.0.5": 20001, "10.244.0.6": 20003, "10.96.0.10": 20005}
	wantUDP := map[uint32]bool{20002: true, 20004: true}
	for _, resource := range listeners {
		l := resource.(*listener.Listener)
		if l.Name == "default_deployments.apps.reviews.nodes.node-a_inbound" {
			t.Fatal("node-boundary virtual must not use the sidecar capture listener")
		}
		port := l.Address.GetSocketAddress().GetPortSpecifier().(*core.SocketAddress_PortValue).PortValue
		switch port {
		case 20001, 20003, 20005:
			if !l.BindToPort.Value || l.UseOriginalDst.Value {
				t.Fatalf("TCP listener %s is not direct: bind=%v originalDst=%v", l.Name, l.BindToPort.Value, l.UseOriginalDst.Value)
			}
			if len(l.ListenerFilters) != 1 {
				t.Fatalf("direct TCP listener must not use original_dst filter: %s", l.Name)
			}
		case 20002, 20004:
			delete(wantUDP, port)
		}
	}
	if len(wantUDP) != 0 {
		t.Fatalf("missing per-pod UDP listeners: %v", wantUDP)
	}

	for _, resource := range routes {
		rc := resource.(*route.RouteConfiguration)
		var originIP string
		switch rc.Name {
		case "default_deployments.apps.reviews.nodes.node-a_20001_TCP":
			originIP = "10.244.0.5"
		case "default_deployments.apps.reviews.nodes.node-a_20003_TCP":
			originIP = "10.244.0.6"
		case "default_deployments.apps.reviews.nodes.node-a_20005_TCP":
			originIP = "10.96.0.10"
		default:
			continue
		}
		routeList := rc.VirtualHosts[0].Routes
		gotCluster := routeList[len(routeList)-1].GetRoute().GetCluster()
		wantCluster := originIP + "_9080"
		if originIP == "10.96.0.10" {
			wantCluster = originIP + "_80"
		}
		if gotCluster != wantCluster {
			t.Fatalf("default route cluster = %q, want explicit pod origin %q", gotCluster, wantCluster)
		}
		delete(wantTCP, originIP)
	}
	if len(wantTCP) != 0 {
		t.Fatalf("missing per-pod TCP routes: %v", wantTCP)
	}

	clusterNames := map[string]bool{}
	for _, resource := range clusters {
		name := resource.(*cluster.Cluster).Name
		if clusterNames[name] {
			t.Fatalf("duplicate cluster in xDS snapshot: %s", name)
		}
		clusterNames[name] = true
	}

	wantEndpoints := map[string]bool{"10.244.0.5_9080": true, "10.244.0.6_9080": true, "10.96.0.10_80": true}
	endpointNames := map[string]bool{}
	for _, resource := range endpoints {
		cla := resource.(*endpoint.ClusterLoadAssignment)
		if endpointNames[cla.ClusterName] {
			t.Fatalf("duplicate endpoint in xDS snapshot: %s", cla.ClusterName)
		}
		endpointNames[cla.ClusterName] = true
		if !wantEndpoints[cla.ClusterName] {
			continue
		}
		address := cla.Endpoints[0].LbEndpoints[0].GetEndpoint().Address.GetSocketAddress()
		if cla.ClusterName == "10.96.0.10_80" {
			if address.Address != "10.96.0.10" || address.GetPortValue() != 80 {
				t.Fatalf("service endpoint does not preserve ClusterIP:port: %s:%d", address.Address, address.GetPortValue())
			}
			delete(wantEndpoints, cla.ClusterName)
			continue
		}
		if address.Address+"_9080" != cla.ClusterName || address.GetPortValue() != 9080 {
			t.Fatalf("origin endpoint does not target the real pod: %s", cla.ClusterName)
		}
		delete(wantEndpoints, cla.ClusterName)
	}
	if len(wantEndpoints) != 0 {
		t.Fatalf("missing explicit pod origin endpoints: %v", wantEndpoints)
	}
}

func TestAgentOrigins_ServicePortsSharingTargetUseDistinctFallbacks(t *testing.T) {
	virtual := &Virtual{
		Namespace: "default", UID: "services.reviews.nodes.node-a", AgentListenerPort: 20000,
		Ports: []ContainerPort{{ContainerPort: 9080, Protocol: "TCP"}},
		AgentOrigins: []*AgentOrigin{{PodUID: "service-reviews", ServiceName: "reviews", PodIP: "10.96.0.10", OriginIP: "10.96.0.10", Ports: []AgentOriginPort{
			{ContainerPort: 9080, OriginPort: 80, Protocol: "TCP", AgentListenerPort: 20005},
			{ContainerPort: 9080, OriginPort: 8080, Protocol: "TCP", AgentListenerPort: 20006},
		}}},
		Rules: []*Rule{{OwnerID: "owner-a", LocalTunIPv4: "198.18.0.1", PortMap: map[int32]string{9080: "18080"}}},
	}
	listeners, _, routes, _ := To(virtual, false, logrus.NewEntry(logrus.New()))
	seenListeners := map[uint32]bool{}
	for _, resource := range listeners {
		port := resource.(*listener.Listener).Address.GetSocketAddress().GetPortValue()
		seenListeners[port] = true
	}
	if !seenListeners[20005] || !seenListeners[20006] {
		t.Fatalf("missing direct Service listeners: %v", seenListeners)
	}
	wantFallbacks := map[string]string{
		"default_services.reviews.nodes.node-a_20005_TCP": "10.96.0.10_80",
		"default_services.reviews.nodes.node-a_20006_TCP": "10.96.0.10_8080",
	}
	for _, resource := range routes {
		rc := resource.(*route.RouteConfiguration)
		want, ok := wantFallbacks[rc.Name]
		if !ok {
			continue
		}
		routeList := rc.VirtualHosts[0].Routes
		if got := routeList[len(routeList)-1].GetRoute().GetCluster(); got != want {
			t.Fatalf("fallback for %s = %q, want %q", rc.Name, got, want)
		}
		delete(wantFallbacks, rc.Name)
	}
	if len(wantFallbacks) != 0 {
		t.Fatalf("missing Service fallback routes: %v", wantFallbacks)
	}
}

func TestAgentOrigins_UDPFirstValidRuleSkipsEmptyIPv4(t *testing.T) {
	virtual := &Virtual{
		Namespace: "default", UID: "deployments.apps.reviews.nodes.node-a",
		Ports: []ContainerPort{{ContainerPort: 9081, Protocol: "UDP"}},
		AgentOrigins: []*AgentOrigin{{PodUID: "uid-1", PodIP: "10.244.0.5", Ports: []AgentOriginPort{
			{ContainerPort: 9081, Protocol: "UDP", AgentListenerPort: 20002},
		}}},
		Rules: []*Rule{
			{
				OwnerID: "owner-a", LocalTunIPv4: "", LocalTunIPv6: "2001:db8::1", IsAgent: true,
				Headers: map[string]string{"env": "alice"}, PortMap: map[int32]string{9081: "19081"},
			},
			{
				OwnerID: "owner-b", LocalTunIPv4: "198.18.0.2", LocalTunIPv6: "2001:db8::2", IsAgent: true,
				Headers: map[string]string{"env": "bob"}, PortMap: map[int32]string{9081: "29081"},
			},
		},
	}
	listeners, _, _, _ := To(virtual, true, logrus.NewEntry(logrus.New()))
	type observation struct {
		count            int
		address, cluster string
	}
	got := map[string]observation{}
	for _, resource := range listeners {
		l := resource.(*listener.Listener)
		socket := l.Address.GetSocketAddress()
		if socket.GetProtocol() != core.SocketAddress_UDP {
			continue
		}
		observed := got[l.Name]
		observed.count++
		observed.address = socket.GetAddress()
		observed.cluster = udpProxyCluster(t, l)
		got[l.Name] = observed
	}
	want := map[string]observation{
		"default_deployments.apps.reviews.nodes.node-a_20002_UDP": {
			count: 1, address: "0.0.0.0", cluster: "198.18.0.2_29081",
		},
		"default_deployments.apps.reviews.nodes.node-a_20002_UDP_v6": {
			count: 1, address: "::", cluster: "2001:db8::1_19081",
		},
	}
	if len(got) != len(want) {
		t.Fatalf("UDP listeners = %v, want exactly IPv4 and IPv6 listeners", got)
	}
	for name, expected := range want {
		if got[name] != expected {
			t.Errorf("UDP listener %s = %+v, want %+v (IPv4 first valid is Bob; IPv6 first valid is Alice)", name, got[name], expected)
		}
	}
}
