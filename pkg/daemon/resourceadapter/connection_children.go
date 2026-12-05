package resourceadapter

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/ptr"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/grpcutil"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// ProxyAttachment owns deletion and observation of one control-plane proxy rule.
// Creation remains with proxy admission, which assembles the attachment before
// publishing its lifecycle record.
type ProxyAttachment struct {
	EnsureFunc  func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error)
	Leave       func(context.Context, *lifecycle.ResourceRecord) error
	ObserveFunc func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error)
}

func (a ProxyAttachment) Ensure(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	if a.EnsureFunc == nil {
		return lifecycle.Observation{}, errors.New("proxy attachment creation requires proxy admission")
	}
	return a.EnsureFunc(ctx, record)
}

func (a ProxyAttachment) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Leave == nil {
		return errors.New("proxy attachment leave hook is required")
	}
	return a.Leave(ctx, record)
}

func (a ProxyAttachment) Observe(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	if a.ObserveFunc == nil {
		return lifecycle.Observation{}, errors.New("proxy attachment observe hook is required")
	}
	return a.ObserveFunc(ctx, record)
}

// ManagedSOCKS owns the daemon-local SOCKS listener for a connection.
type ManagedSOCKS struct {
	Stop        func(context.Context, *lifecycle.ResourceRecord) error
	ObserveFunc func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error)
}

func (ManagedSOCKS) Ensure(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{}, errors.New("managed SOCKS creation requires connection setup")
}

func (a ManagedSOCKS) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Stop == nil {
		return errors.New("managed SOCKS stop hook is required")
	}
	return a.Stop(ctx, record)
}

func (a ManagedSOCKS) Observe(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	if a.ObserveFunc == nil {
		return lifecycle.Observation{}, errors.New("managed SOCKS observe hook is required")
	}
	return a.ObserveFunc(ctx, record)
}

// Route owns one data-plane route. Observation is deliberately read-only and
// reports the last stored reference without reapplying or removing the route.
type Route struct {
	Apply  func(context.Context, *lifecycle.ResourceRecord) error
	Remove func(context.Context, *lifecycle.ResourceRecord) error
}

func (a Route) Ensure(ctx context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	if a.Apply == nil {
		return lifecycle.Observation{}, errors.New("route apply hook is required")
	}
	observation := storedObservation(record)
	observation.Health = lifecycle.HealthHealthy
	return observation, a.Apply(ctx, record)
}

func (a Route) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Remove == nil {
		return errors.New("route remove hook is required")
	}
	return a.Remove(ctx, record)
}

func (Route) Observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return storedObservation(record), nil
}

// RootDataPlane deletes a root-daemon session through the real bidirectional
// Disconnect RPC. Connection setup creates the root session, so this adapter
// never invents one during Ensure or Observe.
type RootDataPlane struct{ Client rpc.DaemonClient }

func (RootDataPlane) Ensure(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{}, errors.New("root data plane creation requires connection setup")
}

func (a RootDataPlane) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Client == nil {
		return errors.New("root data plane daemon client is required")
	}
	stream, err := a.Client.Disconnect(ctx)
	if err != nil {
		return rootDataPlaneDisconnectError("open root disconnect stream", err)
	}
	request := &rpc.DisconnectRequest{ConnectionID: ptr.To(record.Key.ID), All: ptr.To(false)}
	if err = stream.Send(request); err != nil && !errors.Is(err, io.EOF) {
		return rootDataPlaneDisconnectError("send root disconnect request", err)
	}
	if err = grpcutil.PrintGRPCStream[rpc.DisconnectResponse](ctx, stream, io.Discard); err != nil {
		return rootDataPlaneDisconnectError("receive root disconnect response", err)
	}
	return nil
}

func (RootDataPlane) Observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return storedObservation(record), nil
}

func rootDataPlaneDisconnectError(operation string, err error) error {
	if errors.Is(err, config.ErrConnectionNotFound) || status.Code(err) == codes.NotFound {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func storedObservation(record *lifecycle.ResourceRecord) lifecycle.Observation {
	return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}
}

var (
	_ lifecycle.Adapter = ProxyAttachment{}
	_ lifecycle.Adapter = ManagedSOCKS{}
	_ lifecycle.Adapter = Route{}
	_ lifecycle.Adapter = RootDataPlane{}
)
