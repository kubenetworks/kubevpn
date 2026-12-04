package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"github.com/containernetworking/cni/pkg/types"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/tun"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

// Route handles the Route RPC, adding or deleting a CIDR route on the TUN device for the active connection.
func (svr *Server) Route(ctx context.Context, req *rpc.RouteRequest) (*rpc.RouteResponse, error) {
	if !svr.IsSudo {
		conn := svr.registry.current()
		if conn == nil {
			return nil, config.ErrConnectionNotFound
		}

		ips := svr.getSudoTunIPs(ctx)
		tunName, err := currentRouteDevice(conn, ips)
		if err != nil {
			return nil, err
		}
		_, ipNet, err := net.ParseCIDR(req.Cidr)
		if err != nil {
			return nil, err
		}
		resources, err := svr.lifecycleResources()
		if err != nil {
			return nil, err
		}
		connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: conn.GetConnectionID()}
		dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: conn.GetConnectionID()}
		routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindRoute, ID: lifecycle.StableID(conn.GetConnectionID(), ipNet.String())}
		domain, err := marshalRouteDomain(ipNet.String(), tunName)
		if err != nil {
			return nil, err
		}
		switch req.Type {
		case rpc.RouteType_ROUTE_ADD:
			_, err = resources.Ensure(ctx, lifecycle.ResourceRecord{
				Key: routeKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey},
				Phase: lifecycle.PhaseCreating, Health: lifecycle.HealthUnknown, RecoveryPolicy: lifecycle.Recreate,
				ObjectRef: lifecycle.ObjectRef{Name: tunName, Path: ipNet.String()}, DomainRef: domain,
			})
		case rpc.RouteType_ROUTE_DELETE:
			stored := resources.Snapshot().Resources[routeKey]
			if stored == nil || stored.Phase == lifecycle.PhaseRemoved {
				// Compatibility for routes created before lifecycle persistence.
				client, clientErr := svr.GetClient(true)
				if clientErr != nil {
					return nil, clientErr
				}
				return client.Route(ctx, &rpc.RouteRequest{Cidr: ipNet.String(), Type: req.Type, Dev: tunName})
			}
			err = resources.Delete(ctx, routeKey)
		}
		if err != nil {
			return nil, err
		}
		return &rpc.RouteResponse{}, nil
	}

	_, ipNet, err := net.ParseCIDR(req.Cidr)
	if err != nil {
		return nil, err
	}
	switch req.Type {
	case rpc.RouteType_ROUTE_ADD:
		err = tun.AddRoutes(req.Dev, types.Route{Dst: *ipNet})
	case rpc.RouteType_ROUTE_DELETE:
		err = tun.DeleteRoutes(req.Dev, types.Route{Dst: *ipNet})
	}
	if err != nil {
		return nil, err
	}
	return &rpc.RouteResponse{}, nil
}

func currentRouteDevice(connection handler.Connection, ips map[string]tunIP) (string, error) {
	v4, v6 := resolveTunIP(connection, ips)
	var tunIPs []net.IP
	if v4 != "" {
		tunIPs = append(tunIPs, net.ParseIP(v4))
	}
	if v6 != "" {
		tunIPs = append(tunIPs, net.ParseIP(v6))
	}
	if len(tunIPs) == 0 {
		return "", fmt.Errorf("no TUN IP available")
	}
	device, err := netutil.GetTunDevice(tunIPs...)
	if err != nil {
		return "", err
	}
	return device.Name, nil
}

// recoverRouteResources replays only persisted dynamic routes, after their root
// DataPlane has been restored. Device identity is refreshed from current root
// health because a recreated TUN is not required to retain its old name.
func (svr *Server) recoverRouteResources(ctx context.Context) error {
	resources := svr.resources
	if resources == nil {
		return errors.New("route recovery lifecycle manager is not initialized")
	}
	snapshot := resources.Snapshot()
	var ips map[string]tunIP
	probed := false
	var errs []error
	for _, key := range snapshot.SortedKeys() {
		record := snapshot.Resources[key]
		if key.Kind != lifecycle.KindRoute || record == nil || record.Phase != lifecycle.PhaseActive || record.RecoveryPolicy != lifecycle.Recreate {
			continue
		}
		if record.Owner == nil || record.Owner.Kind != lifecycle.KindConnection {
			errs = append(errs, fmt.Errorf("route %s has no Connection owner", key.String()))
			continue
		}
		connection, _ := svr.registry.find(record.Owner.ID)
		if connection == nil {
			errs = append(errs, fmt.Errorf("route %s owner is unavailable: %w", key.String(), config.ErrConnectionNotFound))
			continue
		}
		if !probed {
			ips = svr.getSudoTunIPs(ctx)
			probed = true
		}
		device, err := currentRouteDevice(connection, ips)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve current device for route %s: %w", key.String(), err))
			continue
		}
		var payload lifecyclestore.RouteRulePayload
		if err = json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
			errs = append(errs, fmt.Errorf("decode route %s: %w", key.String(), err))
			continue
		}
		domain, err := marshalRouteDomain(payload.CIDR, device)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		record.DomainRef = domain
		record.ObjectRef.Name = device
		if _, err = resources.Ensure(ctx, *record); err != nil {
			errs = append(errs, fmt.Errorf("recover route %s: %w", key.String(), err))
		}
	}
	return errors.Join(errs...)
}

func marshalRouteDomain(cidr, device string) (lifecycle.DomainRef, error) {
	raw, err := json.Marshal(lifecyclestore.RouteRulePayload{CIDR: cidr, Device: device})
	if err != nil {
		return lifecycle.DomainRef{}, err
	}
	return lifecycle.DomainRef{Type: "route", Version: 1, Payload: raw}, nil
}

func (svr *Server) applyStoredRoute(ctx context.Context, record *lifecycle.ResourceRecord, routeType rpc.RouteType) error {
	var payload lifecyclestore.RouteRulePayload
	if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
		return fmt.Errorf("decode route %s: %w", record.Key.String(), err)
	}
	if payload.CIDR == "" || payload.Device == "" {
		return fmt.Errorf("route %s has incomplete domain payload", record.Key.String())
	}
	client, err := svr.GetClient(true)
	if err != nil {
		return err
	}
	_, err = client.Route(ctx, &rpc.RouteRequest{Cidr: payload.CIDR, Type: routeType, Dev: payload.Device})
	return err
}
