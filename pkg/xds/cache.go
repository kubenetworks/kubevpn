package xds

import (
	"fmt"
	"strings"
	"sync"
	"time"

	xdscore "github.com/cncf/xds/go/xds/core/v3"
	xdsmatcher "github.com/cncf/xds/go/xds/type/matcher/v3"
	v31 "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	accesslogfilev3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/file/v3"
	corsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/cors/v3"
	grpcwebv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/grpc_web/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	httpinspector "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/listener/http_inspector/v3"
	httpconnectionmanager "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tcpproxy "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/tcp_proxy/v3"
	udpproxyv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/udp/udp_proxy/v3"
	preservecasev3 "github.com/envoyproxy/go-control-plane/envoy/extensions/http/header_formatters/preserve_case/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	matcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	corev1 "k8s.io/api/core/v1"

	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
)

// warnedEmptyOwnerID tracks (namespace/uid) pairs we've already warned about to avoid log spam
var warnedEmptyOwnerID sync.Map

// The envoy config data types (Virtual, Rule, ContainerPort, PortMapping) and their
// pure helpers now live in the leaf package pkg/controlplane, so pkg/inject can use
// them without importing pkg/xds (which lets pkg/xds import pkg/inject to run
// injection server-side). These aliases keep the envoy-resource-building code below —
// which does pull in the heavy go-control-plane deps — readable with short names.
type (
	Virtual         = controlplane.Virtual
	Rule            = controlplane.Rule
	ContainerPort   = controlplane.ContainerPort
	PortMapping     = controlplane.PortMapping
	AgentOrigin     = controlplane.AgentOrigin
	AgentOriginPort = controlplane.AgentOriginPort
)

// CurrentSchemaVersion re-exports controlplane.CurrentSchemaVersion for xds-internal use.
const CurrentSchemaVersion = controlplane.CurrentSchemaVersion

// ConvertContainerPort re-exports controlplane.ConvertContainerPort so the xds
// envoy-building code and its tests can call it with a short name.
func ConvertContainerPort(ports ...corev1.ContainerPort) []ContainerPort {
	return controlplane.ConvertContainerPort(ports...)
}

const (
	// envoyClusterConnectTimeout is the upstream connect timeout for generated Envoy clusters.
	envoyClusterConnectTimeout = 5 * time.Second
	// envoyClusterIdleTimeout is the upstream HTTP idle timeout for generated Envoy clusters.
	envoyClusterIdleTimeout = 10 * time.Second
	// envoyUDPProxyIdleTimeout is the idle timeout for the Envoy UDP proxy listener.
	envoyUDPProxyIdleTimeout = 5 * time.Minute
)

// mustMarshalAny marshals a protobuf message into an Any.
// All call sites pass statically-typed envoy config messages that are always valid.
func mustMarshalAny(m proto.Message) *anypb.Any {
	pbst, _ := anypb.New(m)
	return pbst
}

// createPreserveCaseConfig creates a TypedExtensionConfig for preserving header case
func createPreserveCaseConfig() *core.TypedExtensionConfig {
	return &core.TypedExtensionConfig{
		Name:        "preserve_case",
		TypedConfig: mustMarshalAny(&preservecasev3.PreserveCaseFormatterConfig{}),
	}
}

// tunIPs returns the rule's local TUN IPs: IPv4 only, or IPv4 + IPv6 when enabled.
// A free function (not a method) because Rule lives in pkg/controlplane; the envoy
// builders below are the only callers and stay in pkg/xds.
func tunIPs(r *Rule, enableIPv6 bool) []string {
	if enableIPv6 {
		return []string{r.LocalTunIPv4, r.LocalTunIPv6}
	}
	return []string{r.LocalTunIPv4}
}

// envoyPort returns the envoy upstream port mapped for the given container port,
// or 0 if the rule has no mapping for it.
func envoyPort(r *Rule, containerPort int32) int32 {
	for _, pm := range r.ParsePortMap() {
		if pm.ContainerPort == containerPort {
			return pm.EnvoyPort
		}
	}
	return 0
}

// xdsResources accumulates the four Envoy xDS resource lists a Virtual produces. The
// per-port builders write into it so To() does not have to spread/merge slices by hand.
type xdsResources struct {
	listeners   []types.Resource
	clusters    []types.Resource
	routes      []types.Resource
	endpoints   []types.Resource
	tunClusters map[string]struct{}
}

// addTunCluster appends the cluster + endpoint routing to ip:port and returns the shared
// cluster name (also used as the route target). This is the one place the cluster/endpoint
// pair is created, for both the TCP and UDP builders.
func (r *xdsResources) addTunCluster(ip string, port int32) string {
	name := fmt.Sprintf("%s_%v", ip, port)
	if r.tunClusters == nil {
		r.tunClusters = make(map[string]struct{})
	}
	if _, exists := r.tunClusters[name]; exists {
		return name
	}
	r.tunClusters[name] = struct{}{}
	r.clusters = append(r.clusters, toCluster(name))
	r.endpoints = append(r.endpoints, toEndPoint(name, ip, port))
	return name
}

// To converts the Virtual into Envoy xDS resources (listeners, clusters, routes,
// endpoints). Each port is turned into per-protocol resources; in mesh mode a single
// virtual-inbound capture listener is added as the bound entry point for the sidecar's
// iptables DNAT.
func To(a *Virtual, enableIPv6 bool, logger *log.Entry) (
	listeners []types.Resource,
	clusters []types.Resource,
	routes []types.Resource,
	endpoints []types.Resource,
) {
	var res xdsResources
	if len(a.AgentOrigins) == 0 {
		logger.Debugf("[xDS] %s/%s is a base Virtual without direct origins; skipping data-plane resources", a.Namespace, a.UID)
		return nil, nil, nil, nil
	}

	// Filter out zombie rules with empty OwnerID only for schema v2+ (schema violation)
	// For schema v0/v1 (legacy), preserve backward compatibility and keep empty OwnerID rules
	// Log empty OwnerID rules clearly for debugging regardless of schema version.
	validRules := make([]*Rule, 0, len(a.Rules))
	key := fmt.Sprintf("%s/%s", a.Namespace, a.UID)
	for _, r := range a.Rules {
		if r.OwnerID == "" {
			if a.SchemaVersion >= 2 {
				if _, alreadyWarned := warnedEmptyOwnerID.LoadOrStore(key, true); !alreadyWarned {
					logger.Warnf("[xDS] %s/%s: removing zombie rule (headers=%v, tunV4=%q, tunV6=%q) - empty OwnerID (schema v%d violation); this warning will not repeat for this virtual service",
						a.Namespace, a.UID, r.Headers, r.LocalTunIPv4, r.LocalTunIPv6, a.SchemaVersion)
				}
				continue
			} else {
				if _, alreadyWarned := warnedEmptyOwnerID.LoadOrStore(key, true); !alreadyWarned {
					logger.Warnf("[xDS] %s/%s: legacy rule with empty OwnerID (headers=%v, tunV4=%q, tunV6=%q) - schema v%d, keeping for backward compatibility; this warning will not repeat for this virtual service",
						a.Namespace, a.UID, r.Headers, r.LocalTunIPv4, r.LocalTunIPv6, a.SchemaVersion)
				}
			}
		}
		validRules = append(validRules, r)
	}

	// Create a copy of Virtual with only valid rules for processing
	// (original is not modified)
	validVirtual := *a
	validVirtual.Rules = validRules

	logger.Debugf("[xDS] convert %s/%s: direct=true ipv6=%v ports=%d rules=%d (filtered from %d)",
		a.Namespace, a.UID, enableIPv6, len(a.Ports), len(validRules), len(a.Rules))
	for _, port := range a.Ports {
		if len(validVirtual.AgentOrigins) != 0 {
			for _, origin := range validVirtual.AgentOrigins {
				for _, originPort := range origin.Ports {
					if originPort.ContainerPort != port.ContainerPort || originPort.Protocol != port.Protocol {
						continue
					}
					listenPort := originPort.AgentListenerPort
					logger.Debugf("[xDS] %s/%s pod %s port %d/%s -> direct listen on %d", a.Namespace, a.UID, origin.PodUID, port.ContainerPort, port.Protocol, listenPort)
					if port.Protocol == corev1.ProtocolUDP {
						addUDPPort(&validVirtual, &res, port, listenPort, enableIPv6, logger)
					} else {
						addTCPPort(&validVirtual, &res, port, listenPort, enableIPv6, logger, origin)
					}
				}
			}
			continue
		}
	}
	// Info-level rule-set summary so the actual generated rules are visible in the
	// traffic-manager sidecar log even when it does not run at debug level. Reveals, per
	// workload, whether a full-proxy (empty-headers) rule exists and its TUN IP / owner —
	// the key signal for diagnosing "traffic fell through to origin_cluster".
	rules := make([]string, 0, len(validRules))
	for _, r := range validRules {
		rules = append(rules, fmt.Sprintf("{headers=%v tunV4=%q tunV6=%q owner=%q portmap=%v}",
			r.Headers, r.LocalTunIPv4, r.LocalTunIPv6, r.OwnerID, r.PortMap))
	}
	logger.Infof("[xDS] %s/%s direct=true rules=%v -> %d listeners, %d clusters, %d routes, %d endpoints",
		a.Namespace, a.UID, rules, len(res.listeners), len(res.clusters), len(res.routes), len(res.endpoints))
	return res.listeners, res.clusters, res.routes, res.endpoints
}

// addUDPPort builds one udp_proxy listener per IP family for a UDP origin. UDP has no
// headers, so the first valid rule in Virtual.Rules deterministically owns each family;
// additional rules are warned about and skipped instead of producing same-name listeners
// whose snapshot representation would silently collapse to last-wins.
func addUDPPort(a *Virtual, res *xdsResources, port ContainerPort, listenPort int32, enableIPv6 bool, logger *log.Entry) {
	listenerName := fmt.Sprintf("%s_%s_%v_%s", a.Namespace, a.UID, listenPort, port.Protocol)
	selectedOwners := make(map[string]string, 2)
	for _, rule := range a.Rules {
		envoyRulePort := envoyPort(rule, port.ContainerPort)
		for _, ip := range tunIPs(rule, enableIPv6) {
			if ip == "" {
				logger.Warnf("[xDS] %s/%s UDP %d: skip rule (headers=%v, owner=%s) — empty TUN IP (not allocated/propagated yet)",
					a.Namespace, a.UID, port.ContainerPort, rule.Headers, rule.OwnerID)
				continue
			}
			family, bindAddr, name := "IPv4", "0.0.0.0", listenerName
			if strings.Contains(ip, ":") {
				family, bindAddr, name = "IPv6", "::", listenerName+"_v6"
			}
			if selectedOwner, exists := selectedOwners[family]; exists {
				logger.Warnf("[xDS] %s/%s UDP %d: skipping additional %s route for owner %s (headers=%v); keeping first valid rule for owner %s",
					a.Namespace, a.UID, port.ContainerPort, family, rule.OwnerID, rule.Headers, selectedOwner)
				continue
			}
			selectedOwners[family] = rule.OwnerID
			clusterName := res.addTunCluster(ip, envoyRulePort)
			logger.Debugf("[xDS] %s/%s UDP %d -> tunIP=%s envoyPort=%d headers=%v owner=%s",
				a.Namespace, a.UID, port.ContainerPort, ip, envoyRulePort, rule.Headers, rule.OwnerID)
			res.listeners = append(res.listeners, toUDPListener(name, bindAddr, listenPort, clusterName))
		}
	}
}

// addTCPPort builds one direct TCP listener and routes unmatched traffic to
// the explicit origin supplied by the manager.
func addTCPPort(a *Virtual, res *xdsResources, port ContainerPort, listenPort int32, enableIPv6 bool, logger *log.Entry, origin *AgentOrigin) {
	listenerName := fmt.Sprintf("%s_%s_%v_%s", a.Namespace, a.UID, listenPort, port.Protocol)
	// The listener resolves its routes from an RDS config of the same name.
	routeName := listenerName
	originCluster := ""
	if origin != nil {
		destinationPort := port.ContainerPort
		for _, originPort := range origin.Ports {
			if originPort.AgentListenerPort == listenPort {
				destinationPort = originPort.DestinationPort()
				break
			}
		}
		originCluster = res.addTunCluster(origin.ReturnIP(), destinationPort)
	}
	res.listeners = append(res.listeners, toListener(listenerName, routeName, listenPort, port.Protocol, originCluster))

	var rr []*route.Route
	for _, rule := range a.Rules {
		envoyRulePort := envoyPort(rule, port.ContainerPort)
		for _, ip := range tunIPs(rule, enableIPv6) {
			// Skip an empty TUN IP (e.g. a rule whose IP has not been allocated/propagated
			// yet, or an absent IPv6 in a v4-only rule). Routing to an empty upstream address
			// makes envoy fail every request with 503 "connection refused"; an empty-headers
			// rule would do so for ALL traffic. Skipping lets mesh fall through to
			// origin_cluster instead. Mirrors addUDPPort's guard.
			if ip == "" {
				logger.Warnf("[xDS] %s/%s TCP %d: skip rule (headers=%v, owner=%s) — empty TUN IP (not allocated/propagated yet); mesh falls through to origin_cluster",
					a.Namespace, a.UID, port.ContainerPort, rule.Headers, rule.OwnerID)
				continue
			}
			logger.Debugf("[xDS] %s/%s TCP %d -> tunIP=%s envoyPort=%d headers=%v owner=%s",
				a.Namespace, a.UID, port.ContainerPort, ip, envoyRulePort, rule.Headers, rule.OwnerID)
			rr = append(rr, toRoute(res.addTunCluster(ip, envoyRulePort), rule.Headers))
		}
	}

	if origin != nil {
		rr = append(rr, defaultRouteToCluster(originCluster))
	}

	res.routes = append(res.routes, &route.RouteConfiguration{
		Name: routeName,
		VirtualHosts: []*route.VirtualHost{{
			Name:    "local_service",
			Domains: []string{"*"},
			Routes:  rr,
		}},
	})
}

func toEndPoint(clusterName string, localTunIP string, port int32) *endpoint.ClusterLoadAssignment {
	return &endpoint.ClusterLoadAssignment{
		ClusterName: clusterName,
		Endpoints: []*endpoint.LocalityLbEndpoints{{
			LbEndpoints: []*endpoint.LbEndpoint{{
				HostIdentifier: &endpoint.LbEndpoint_Endpoint{
					Endpoint: &endpoint.Endpoint{
						Address: &core.Address{
							Address: &core.Address_SocketAddress{
								SocketAddress: &core.SocketAddress{
									Address: localTunIP,
									PortSpecifier: &core.SocketAddress_PortValue{
										PortValue: uint32(port),
									},
								},
							},
						},
					},
				},
			}},
		}},
	}
}

func toCluster(clusterName string) *cluster.Cluster {
	return &cluster.Cluster{
		Name:                 clusterName,
		ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_EDS},
		EdsClusterConfig: &cluster.Cluster_EdsClusterConfig{
			EdsConfig: &core.ConfigSource{
				ResourceApiVersion: resource.DefaultAPIVersion,
				ConfigSourceSpecifier: &core.ConfigSource_Ads{
					Ads: &core.AggregatedConfigSource{},
				},
			},
		},
		ConnectTimeout: durationpb.New(envoyClusterConnectTimeout),
		LbPolicy:       cluster.Cluster_ROUND_ROBIN,
		TypedExtensionProtocolOptions: map[string]*anypb.Any{
			"envoy.extensions.upstreams.http.v3.HttpProtocolOptions": mustMarshalAny(&httpv3.HttpProtocolOptions{
				CommonHttpProtocolOptions: &core.HttpProtocolOptions{
					IdleTimeout: durationpb.New(envoyClusterIdleTimeout),
				},
				UpstreamProtocolOptions: &httpv3.HttpProtocolOptions_UseDownstreamProtocolConfig{
					UseDownstreamProtocolConfig: &httpv3.HttpProtocolOptions_UseDownstreamHttpConfig{
						HttpProtocolOptions: &core.Http1ProtocolOptions{
							HeaderKeyFormat: &core.Http1ProtocolOptions_HeaderKeyFormat{
								HeaderFormat: &core.Http1ProtocolOptions_HeaderKeyFormat_StatefulFormatter{
									StatefulFormatter: createPreserveCaseConfig(),
								},
							},
						},
					},
				},
			}),
		},
		DnsLookupFamily: cluster.Cluster_ALL,
	}
}

func toRoute(clusterName string, headers map[string]string) *route.Route {
	var r []*route.HeaderMatcher
	for k, v := range headers {
		r = append(r, &route.HeaderMatcher{
			Name: k,
			HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
				StringMatch: &matcher.StringMatcher{
					MatchPattern: &matcher.StringMatcher_Exact{
						Exact: v,
					},
					IgnoreCase: true,
				},
			},
		})
	}
	return &route.Route{
		Match: &route.RouteMatch{
			PathSpecifier: &route.RouteMatch_Prefix{
				Prefix: "/",
			},
			Headers: r,
		},
		Action: &route.Route_Route{
			Route: &route.RouteAction{
				ClusterSpecifier: &route.RouteAction_Cluster{
					Cluster: clusterName,
				},
				Timeout:     durationpb.New(0),
				IdleTimeout: durationpb.New(0),
				MaxStreamDuration: &route.RouteAction_MaxStreamDuration{
					MaxStreamDuration:    durationpb.New(0),
					GrpcTimeoutHeaderMax: durationpb.New(0),
				},
			},
		},
	}
}

func defaultRouteToCluster(clusterName string) *route.Route {
	return &route.Route{
		Match: &route.RouteMatch{
			PathSpecifier: &route.RouteMatch_Prefix{
				Prefix: "/",
			},
		},
		Action: &route.Route_Route{
			Route: &route.RouteAction{
				ClusterSpecifier: &route.RouteAction_Cluster{
					Cluster: clusterName,
				},
				Timeout:     durationpb.New(0),
				IdleTimeout: durationpb.New(0),
				MaxStreamDuration: &route.RouteAction_MaxStreamDuration{
					MaxStreamDuration:    durationpb.New(0),
					GrpcTimeoutHeaderMax: durationpb.New(0),
				},
			},
		},
	}
}

// buildFilterChains creates the HTTP connection manager filter chain and a TCP proxy
// fallback filter chain. Used for all protocol types (TCP, UDP, SCTP). tcpFallbackCluster
// is the cluster the non-HTTP (raw TCP) fallback chain proxies to — loopback_<port> for
// mesh declared ports, origin_cluster for fargate.
func buildFilterChains(routeName string, tcpFallbackCluster string) []*listener.FilterChain {
	httpManager := &httpconnectionmanager.HttpConnectionManager{
		CodecType:  httpconnectionmanager.HttpConnectionManager_AUTO,
		StatPrefix: "http",
		RouteSpecifier: &httpconnectionmanager.HttpConnectionManager_Rds{
			Rds: &httpconnectionmanager.Rds{
				// Routes ride the same ADS stream as CDS/LDS/EDS rather than a
				// separate RDS gRPC stream. With an independent stream, a
				// traffic-manager restart (Recreate → Service endpoint blackout)
				// could drop RDS while CDS/LDS kept a stale snapshot, leaving the
				// listener up but its routes empty — empty-header full-proxy
				// traffic then fell through to origin_cluster. ADS reconnects all
				// resource types atomically on a single stream.
				ConfigSource: &core.ConfigSource{
					ResourceApiVersion: resource.DefaultAPIVersion,
					ConfigSourceSpecifier: &core.ConfigSource_Ads{
						Ads: &core.AggregatedConfigSource{},
					},
				},
				RouteConfigName: routeName,
			},
		},
		// terminal filter envoy.filters.http.router must be the last filter in a http filter chain
		HttpFilters: []*httpconnectionmanager.HttpFilter{
			{
				Name: wellknown.GRPCWeb,
				ConfigType: &httpconnectionmanager.HttpFilter_TypedConfig{
					TypedConfig: mustMarshalAny(&grpcwebv3.GrpcWeb{}),
				},
			},
			{
				Name: wellknown.CORS,
				ConfigType: &httpconnectionmanager.HttpFilter_TypedConfig{
					TypedConfig: mustMarshalAny(&corsv3.Cors{}),
				},
			},
			{
				Name: wellknown.Router,
				ConfigType: &httpconnectionmanager.HttpFilter_TypedConfig{
					TypedConfig: mustMarshalAny(&routerv3.Router{}),
				},
			},
		},
		StreamIdleTimeout: durationpb.New(0),
		UpgradeConfigs: []*httpconnectionmanager.HttpConnectionManager_UpgradeConfig{{
			UpgradeType: "websocket",
		}},
		AccessLog: []*v31.AccessLog{{
			Name: wellknown.FileAccessLog,
			ConfigType: &v31.AccessLog_TypedConfig{
				TypedConfig: mustMarshalAny(&accesslogfilev3.FileAccessLog{
					Path: "/dev/stdout",
					// Explicit format so the sidecar log directly shows which backend each
					// request hit: response code + flags (e.g. UF/NR), the matched route, the
					// chosen UPSTREAM_CLUSTER (tun cluster vs origin_cluster) and host, plus the
					// env header. This is the primary diagnostic for "wrong backend" / 503 in
					// full-proxy mode — see docs/17-sidecar-injection.md.
					AccessLogFormat: &accesslogfilev3.FileAccessLog_LogFormat{
						LogFormat: &core.SubstitutionFormatString{
							Format: &core.SubstitutionFormatString_TextFormatSource{
								TextFormatSource: &core.DataSource{
									Specifier: &core.DataSource_InlineString{
										InlineString: "[envoy-access] \"%REQ(:METHOD)% %REQ(X-ENVOY-ORIGINAL-PATH?:PATH)%\" code=%RESPONSE_CODE% flags=%RESPONSE_FLAGS% route=%ROUTE_NAME% cluster=%UPSTREAM_CLUSTER% upstream=%UPSTREAM_HOST% env=%REQ(ENV)%\n",
									},
								},
							},
						},
					},
				}),
			},
		}},
		HttpProtocolOptions: &core.Http1ProtocolOptions{
			HeaderKeyFormat: &core.Http1ProtocolOptions_HeaderKeyFormat{
				HeaderFormat: &core.Http1ProtocolOptions_HeaderKeyFormat_StatefulFormatter{
					StatefulFormatter: createPreserveCaseConfig(),
				},
			},
		},
	}

	tcpConfig := &tcpproxy.TcpProxy{
		StatPrefix: "tcp",
		ClusterSpecifier: &tcpproxy.TcpProxy_Cluster{
			Cluster: tcpFallbackCluster,
		},
	}

	return []*listener.FilterChain{
		{
			FilterChainMatch: &listener.FilterChainMatch{
				ApplicationProtocols: []string{"http/1.0", "http/1.1", "h2c"},
			},
			Filters: []*listener.Filter{
				{
					Name: wellknown.HTTPConnectionManager,
					ConfigType: &listener.Filter_TypedConfig{
						TypedConfig: mustMarshalAny(httpManager),
					},
				},
			},
		},
		{
			Filters: []*listener.Filter{
				{
					Name: wellknown.TCPProxy,
					ConfigType: &listener.Filter_TypedConfig{
						TypedConfig: mustMarshalAny(tcpConfig),
					},
				},
			},
		},
	}
}

func toListener(listenerName string, routeName string, port int32, p corev1.Protocol, directOriginCluster string) *listener.Listener {
	var protocol core.SocketAddress_Protocol
	switch p {
	case corev1.ProtocolTCP:
		protocol = core.SocketAddress_TCP
	case corev1.ProtocolUDP:
		protocol = core.SocketAddress_UDP
	case corev1.ProtocolSCTP:
		protocol = core.SocketAddress_TCP
	}

	return &listener.Listener{
		Name:             listenerName,
		TrafficDirection: core.TrafficDirection_INBOUND,
		BindToPort:       &wrapperspb.BoolValue{Value: true},
		UseOriginalDst:   &wrapperspb.BoolValue{Value: false},
		Address: &core.Address{
			Address: &core.Address_SocketAddress{
				SocketAddress: &core.SocketAddress{
					Protocol: protocol,
					Address:  "0.0.0.0",
					PortSpecifier: &core.SocketAddress_PortValue{
						PortValue: uint32(port),
					},
				},
			},
		},
		FilterChains: buildFilterChains(routeName, directOriginCluster),
		ListenerFilters: []*listener.ListenerFilter{{
			Name: wellknown.HttpInspector,
			ConfigType: &listener.ListenerFilter_TypedConfig{
				TypedConfig: mustMarshalAny(&httpinspector.HttpInspector{}),
			},
		}},
	}
}

// toUDPListener creates a UDP listener with the udp_proxy filter routing to the given cluster.
// UDP does not support use_original_dst or header-based routing — all traffic goes to the cluster.
func toUDPListener(name string, bindAddr string, port int32, clusterName string) *listener.Listener {
	return &listener.Listener{
		Name:             name,
		TrafficDirection: core.TrafficDirection_INBOUND,
		Address: &core.Address{
			Address: &core.Address_SocketAddress{
				SocketAddress: &core.SocketAddress{
					Protocol: core.SocketAddress_UDP,
					Address:  bindAddr,
					PortSpecifier: &core.SocketAddress_PortValue{
						PortValue: uint32(port),
					},
				},
			},
		},
		ListenerFilters: []*listener.ListenerFilter{
			{
				Name: "envoy.filters.udp_listener.udp_proxy",
				ConfigType: &listener.ListenerFilter_TypedConfig{
					TypedConfig: mustMarshalAny(&udpproxyv3.UdpProxyConfig{
						StatPrefix: "udp_proxy",
						// The single-cluster `cluster` field is deprecated; route via the
						// matcher API instead. With no match criteria, every datagram falls
						// through to OnNoMatch -> the udp_proxy Route action for the cluster.
						RouteSpecifier: &udpproxyv3.UdpProxyConfig_Matcher{
							Matcher: &xdsmatcher.Matcher{
								OnNoMatch: &xdsmatcher.Matcher_OnMatch{
									OnMatch: &xdsmatcher.Matcher_OnMatch_Action{
										Action: &xdscore.TypedExtensionConfig{
											Name:        "route",
											TypedConfig: mustMarshalAny(&udpproxyv3.Route{Cluster: clusterName}),
										},
									},
								},
							},
						},
						IdleTimeout: durationpb.New(envoyUDPProxyIdleTimeout),
					}),
				},
			},
		},
	}
}
