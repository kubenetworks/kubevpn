package endpoint

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/containernetworking/cni/pkg/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/tun"
	"github.com/wencaiwulue/kubevpn/v2/pkg/tunnel"
)

func init() {
	RegisterProtocol("tun", tunProtocolFactory)
	RegisterProtocol("gtcp", gtcpProtocolFactory)
	RegisterProtocol("gudp", gudpProtocolFactory)
	RegisterProtocol("ssh", sshProtocolFactory)
}

func tunProtocolFactory(node *Node, hub *tunnel.Router) (net.Listener, Handler, error) {
	var forwarder *Forwarder
	if node.Forward != "" {
		var err error
		forwarder, err = ParseForwarder(node.Forward)
		if err != nil {
			return nil, nil, err
		}
	}

	addr := node.Get("net")
	addr6 := node.Get("net6")
	if forwarder != nil && addr != "" {
		return nil, nil, fmt.Errorf("static TUN address %q has no matching lease; omit net to use DHCP", addr)
	}

	// Self-DHCP via xds: if net= is empty, request IP from TunConfigService.
	// agent=<identity> marks this tunnel as a node-agent connection: its lease is
	// allocated from the agent pool and recorded with OwnerID=<identity>
	// IsAgent=true, so the traffic manager can tell agent tunnels apart.
	// Without the param (mesh sidecar / user data plane) identity is unchanged.
	ownerID, isAgent := resolveTunIPOwner(node.Get("agent"))
	if addr == "" {
		var err error
		addr, addr6, err = requestTunIPFromXDSForOwner(ownerID, isAgent)
		if err != nil {
			return nil, nil, fmt.Errorf("request TUN IP from xds: %w", err)
		}
	}

	if forwarder != nil {
		forwarder.OwnerID = ownerID
	}
	handler := tunnel.TunHandler(forwarder.TunnelConfig(), hub, nil)
	listener, err := tun.Listener(tun.Config{
		Name:    node.Get("name"),
		Addr:    addr,
		Addr6:   addr6,
		MTU:     node.GetInt("mtu"),
		Routes:  parseRoutes(node.Get("route")),
		Gateway: node.Get("gw"),
	})
	if err != nil {
		return nil, nil, err
	}

	return listener, handler, nil
}

// leaseHeartbeatInterval is how often a self-DHCP tunnel renews its TUN lease.
// The traffic manager's agent reconciler treats a lease as alive while LastRenew
// is recent (<30s), so the heartbeat must be well under that window.
var leaseHeartbeatInterval = 5 * time.Second

// resolveTunIPOwner maps the -l URL's agent= query param to the GetTunIP
// identity. A non-empty param means "this is a node-agent tunnel": the supplied
// node identity becomes the lease owner and IsAgent=true selects the agent pool.
// An empty param keeps the legacy sidecar identity (POD_NAME env, else
// "unknown") with IsAgent=false — user/mesh connections are unaffected.
func resolveTunIPOwner(agentUID string) (ownerID string, isAgent bool) {
	if agentUID != "" {
		return agentUID, true
	}
	ownerID = os.Getenv(config.EnvPodName)
	if ownerID == "" {
		ownerID = "unknown"
	}
	return ownerID, false
}

// requestTunIPFromXDSForOwner allocates a TUN IP for this sidecar and keeps
// the lease alive for the tunnel's process lifetime.
func requestTunIPFromXDSForOwner(ownerID string, isAgent bool) (ipv4, ipv6 string, err error) {
	trafficManagerAddr := os.Getenv("TrafficManagerService")
	if trafficManagerAddr == "" {
		return "", "", fmt.Errorf("env TrafficManagerService not set")
	}
	namespace := os.Getenv(config.EnvPodNamespace)

	const controlPlaneDialTimeout = 30 * time.Second
	target := fmt.Sprintf("%s:%d", trafficManagerAddr, config.PortXDS)
	ctx, cancel := context.WithTimeout(context.Background(), controlPlaneDialTimeout)
	defer cancel()

	conn, err := grpc.DialContext(ctx, target, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil {
		return "", "", fmt.Errorf("dial xds %s: %w", target, err)
	}

	hostname, _ := os.Hostname() // sidecar pod hostname, for TUN_ALLOCS debugging
	client := rpc.NewTunConfigServiceClient(conn)
	req := &rpc.TunIPRequest{
		OwnerID:   ownerID,
		Namespace: namespace,
		Hostname:  hostname,
		IsAgent:   isAgent,
	}
	resp, err := client.GetTunIP(ctx, req)
	if err != nil {
		conn.Close()
		return "", "", fmt.Errorf("get tun IP: %w", err)
	}

	plog.G(ctx).Debugf("[TUN] Got IP from xds: v4=%s v6=%s (owner=%s isAgent=%v)", resp.IPv4, resp.IPv6, ownerID, isAgent)

	// Keep the gRPC connection and lease alive for every self-DHCP tunnel, not
	// only agents. A replacement address cannot be applied to this static TUN
	// from the heartbeat goroutine, so keepLeaseAlive stops renewing in that case.
	go keepLeaseAlive(context.Background(), client, req, resp.IPv4, resp.IPv6)

	return resp.IPv4, resp.IPv6, nil
}

// keepLeaseAlive renews the tunnel's TUN lease by re-issuing the same GetTunIP
// request. A replacement IP cannot be applied to this static TUN from a
// background goroutine, so renewal stops instead of reporting a healthy but
// unusable lease. An agent's reconciler will observe the stale heartbeat and
// recreate the tunnel with the replacement address.
func keepLeaseAlive(ctx context.Context, client rpc.TunConfigServiceClient, req *rpc.TunIPRequest, ipv4, ipv6 string) {
	ticker := time.NewTicker(leaseHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			callCtx, cancel := context.WithTimeout(ctx, leaseHeartbeatInterval)
			resp, err := client.GetTunIP(callCtx, req)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					plog.G(ctx).Warnf("[TUN] lease heartbeat failed: %v", err)
				}
				continue
			}
			if resp.IPv4 != ipv4 || resp.IPv6 != ipv6 {
				plog.G(ctx).Warnf("[TUN] lease address changed from %s/%s to %s/%s; stopping heartbeat so the tunnel can be recreated", ipv4, ipv6, resp.IPv4, resp.IPv6)
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func parseRoutes(str string) []types.Route {
	var routes []types.Route
	for _, s := range strings.Split(str, ",") {
		if _, ipNet, _ := net.ParseCIDR(strings.TrimSpace(s)); ipNet != nil {
			routes = append(routes, types.Route{Dst: *ipNet})
		}
	}
	return routes
}

func gtcpProtocolFactory(node *Node, hub *tunnel.Router) (net.Listener, Handler, error) {
	// This is the listener client data connections terminate on (the traffic manager's
	// own data plane). Mark the manager's own ClusterIP hub-owned so the route table
	// never learns a route for it — see reserveManagerServiceIP.
	reserveManagerServiceIP(hub)
	handler := tunnel.GvisorTCPHandler(hub)
	listener, err := GvisorTCPListener(node.Addr)
	if err != nil {
		return nil, nil, err
	}
	return listener, handler, nil
}

func gudpProtocolFactory(node *Node, hub *tunnel.Router) (net.Listener, Handler, error) {
	handler := GvisorUDPHandler()
	listener, err := GvisorUDPListener(node.Addr)
	if err != nil {
		return nil, nil, err
	}
	return listener, handler, nil
}

func sshProtocolFactory(node *Node, hub *tunnel.Router) (net.Listener, Handler, error) {
	handler := SSHHandler()
	listener, err := SSHListener(node.Addr)
	if err != nil {
		return nil, nil, err
	}
	return listener, handler, nil
}
