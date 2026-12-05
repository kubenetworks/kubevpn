package resourceadapter

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

type recordingDaemonClient struct {
	rpc.DaemonClient
	disconnectID    string
	disconnectAll   bool
	disconnectCalls int
	sendCalls       int
	recvCalls       int
	openErr         error
	sendErr         error
	recvErr         error
	events          *[]string
}

func (c *recordingDaemonClient) Disconnect(context.Context, ...grpc.CallOption) (rpc.Daemon_DisconnectClient, error) {
	c.disconnectCalls++
	if c.openErr != nil {
		return nil, c.openErr
	}
	return &recordingDisconnectStream{client: c}, nil
}

type recordingDisconnectStream struct {
	rpc.Daemon_DisconnectClient
	client *recordingDaemonClient
}

func (s *recordingDisconnectStream) Send(req *rpc.DisconnectRequest) error {
	s.client.sendCalls++
	s.client.disconnectID = req.GetConnectionID()
	s.client.disconnectAll = req.GetAll()
	if s.client.events != nil {
		*s.client.events = append(*s.client.events, "disconnect-data-plane")
	}
	return s.client.sendErr
}

func (s *recordingDisconnectStream) RecvMsg(any) error {
	s.client.recvCalls++
	if s.client.recvErr != nil {
		return s.client.recvErr
	}
	return io.EOF
}

func (s *recordingDisconnectStream) Recv() (*rpc.DisconnectResponse, error) {
	response := new(rpc.DisconnectResponse)
	if err := s.RecvMsg(response); err != nil {
		return nil, err
	}
	return response, nil
}

func TestDataPlaneAdapterDeletesByConnectionID(t *testing.T) {
	client := &recordingDaemonClient{}
	adapter := RootDataPlane{Client: client}
	record := &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "conn-a"}}

	if err := adapter.Delete(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if client.disconnectID != "conn-a" {
		t.Fatalf("connection ID = %q, want conn-a", client.disconnectID)
	}
	if client.disconnectAll {
		t.Fatal("adapter must disconnect only the requested connection")
	}
	if client.sendCalls != 1 || client.recvCalls != 1 {
		t.Fatalf("stream calls: send=%d recv=%d, want one of each", client.sendCalls, client.recvCalls)
	}
}

func TestDataPlaneAdapterDeletePreservesErrors(t *testing.T) {
	for _, test := range []struct {
		name      string
		configure func(*recordingDaemonClient, error)
	}{
		{name: "open", configure: func(c *recordingDaemonClient, err error) { c.openErr = err }},
		{name: "send", configure: func(c *recordingDaemonClient, err error) { c.sendErr = err }},
		{name: "receive", configure: func(c *recordingDaemonClient, err error) { c.recvErr = err }},
	} {
		t.Run(test.name, func(t *testing.T) {
			sentinel := errors.New("disconnect failed")
			client := &recordingDaemonClient{}
			test.configure(client, sentinel)
			adapter := RootDataPlane{Client: client}
			record := &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "conn-a"}}

			err := adapter.Delete(context.Background(), record)
			if !errors.Is(err, sentinel) {
				t.Fatalf("error = %v, want wrapped sentinel", err)
			}
			if test.name != "receive" && client.recvCalls != 0 {
				t.Fatalf("non-EOF %s error unexpectedly drained receive", test.name)
			}
		})
	}
}

func TestDataPlaneAdapterDeleteTreatsNotFoundAsSuccess(t *testing.T) {
	for _, test := range []struct {
		name  string
		stage string
		err   error
	}{
		{name: "open connection not found", stage: "open", err: config.ErrConnectionNotFound},
		{name: "open gRPC not found", stage: "open", err: status.Error(codes.NotFound, "connection absent")},
		{name: "send connection not found", stage: "send", err: config.ErrConnectionNotFound},
		{name: "send gRPC not found", stage: "send", err: status.Error(codes.NotFound, "connection absent")},
		{name: "receive connection not found", stage: "receive", err: config.ErrConnectionNotFound},
		{name: "receive gRPC not found", stage: "receive", err: status.Error(codes.NotFound, "connection absent")},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &recordingDaemonClient{}
			switch test.stage {
			case "open":
				client.openErr = test.err
			case "send":
				client.sendErr = test.err
			case "receive":
				client.recvErr = test.err
			}
			adapter := RootDataPlane{Client: client}
			record := &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "conn-a"}}
			if err := adapter.Delete(context.Background(), record); err != nil {
				t.Fatalf("NotFound delete returned %v", err)
			}
			wantRecvCalls := 0
			if test.stage == "receive" {
				wantRecvCalls = 1
			}
			if client.recvCalls != wantRecvCalls {
				t.Fatalf("receive calls = %d, want %d", client.recvCalls, wantRecvCalls)
			}
		})
	}
}

func TestDataPlaneAdapterDeleteSendEOFDrainsFinalStatus(t *testing.T) {
	receiveErr := errors.New("definitive receive failure")
	for _, test := range []struct {
		name    string
		recvErr error
		wantErr error
	}{
		{name: "receive EOF"},
		{name: "receive connection not found", recvErr: config.ErrConnectionNotFound},
		{name: "receive gRPC not found", recvErr: status.Error(codes.NotFound, "connection absent")},
		{name: "receive failure", recvErr: receiveErr, wantErr: receiveErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &recordingDaemonClient{sendErr: io.EOF, recvErr: test.recvErr}
			adapter := RootDataPlane{Client: client}
			record := &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "conn-a"}}

			err := adapter.Delete(context.Background(), record)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if client.recvCalls != 1 {
				t.Fatalf("receive calls = %d, want final status drain", client.recvCalls)
			}
		})
	}
}

func TestConnectionChildAdaptersRequireMandatoryHooks(t *testing.T) {
	record := &lifecycle.ResourceRecord{Key: lifecycle.ResourceKey{Kind: lifecycle.KindRoute, ID: "route-a"}}
	for _, test := range []struct {
		name string
		call func() error
	}{
		{name: "proxy delete", call: func() error { return (ProxyAttachment{}).Delete(context.Background(), record) }},
		{name: "proxy observe", call: func() error {
			_, err := (ProxyAttachment{}).Observe(context.Background(), record)
			return err
		}},
		{name: "SOCKS delete", call: func() error { return (ManagedSOCKS{}).Delete(context.Background(), record) }},
		{name: "SOCKS observe", call: func() error {
			_, err := (ManagedSOCKS{}).Observe(context.Background(), record)
			return err
		}},
		{name: "route ensure", call: func() error {
			_, err := (Route{}).Ensure(context.Background(), record)
			return err
		}},
		{name: "route delete", call: func() error { return (Route{}).Delete(context.Background(), record) }},
		{name: "root delete", call: func() error { return (RootDataPlane{}).Delete(context.Background(), record) }},
		{name: "proxy ensure", call: func() error {
			_, err := (ProxyAttachment{}).Ensure(context.Background(), record)
			return err
		}},
		{name: "SOCKS ensure", call: func() error {
			_, err := (ManagedSOCKS{}).Ensure(context.Background(), record)
			return err
		}},
		{name: "root ensure", call: func() error {
			_, err := (RootDataPlane{}).Ensure(context.Background(), record)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.call(); err == nil {
				t.Fatal("missing mandatory operation unexpectedly succeeded")
			}
		})
	}
}

func TestConnectionChildAdaptersObserveWithoutMutation(t *testing.T) {
	record := &lifecycle.ResourceRecord{
		Key:       lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: "proxy-a"},
		ObjectRef: lifecycle.ObjectRef{Namespace: "workloads", Name: "deployments/a"},
		Health:    lifecycle.HealthHealthy,
		Revision:  7,
	}
	leaveCalls, stopCalls, applyCalls, removeCalls := 0, 0, 0, 0
	proxyObservation := lifecycle.Observation{ObjectRef: record.ObjectRef, Health: lifecycle.HealthUnhealthy, Revision: 8}
	proxy := ProxyAttachment{
		Leave: func(context.Context, *lifecycle.ResourceRecord) error { leaveCalls++; return nil },
		ObserveFunc: func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			return proxyObservation, nil
		},
	}
	observation, err := proxy.Observe(context.Background(), record)
	if err != nil || !reflect.DeepEqual(observation, proxyObservation) {
		t.Fatalf("proxy observation = %+v, %v", observation, err)
	}

	managedObservation := lifecycle.Observation{ObjectRef: record.ObjectRef, Health: lifecycle.HealthHealthy, Revision: 9}
	managed := ManagedSOCKS{
		Stop: func(context.Context, *lifecycle.ResourceRecord) error { stopCalls++; return nil },
		ObserveFunc: func(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
			return managedObservation, nil
		},
	}
	observation, err = managed.Observe(context.Background(), record)
	if err != nil || !reflect.DeepEqual(observation, managedObservation) {
		t.Fatalf("SOCKS observation = %+v, %v", observation, err)
	}

	route := Route{
		Apply:  func(context.Context, *lifecycle.ResourceRecord) error { applyCalls++; return nil },
		Remove: func(context.Context, *lifecycle.ResourceRecord) error { removeCalls++; return nil },
	}
	observation, err = route.Observe(context.Background(), record)
	if err != nil || observation.ObjectRef != record.ObjectRef || observation.Health != record.Health || observation.Revision != record.Revision {
		t.Fatalf("route observation = %+v, %v", observation, err)
	}

	client := &recordingDaemonClient{}
	observation, err = (RootDataPlane{Client: client}).Observe(context.Background(), record)
	if err != nil || observation.ObjectRef != record.ObjectRef || observation.Health != record.Health || observation.Revision != record.Revision {
		t.Fatalf("data-plane observation = %+v, %v", observation, err)
	}
	if leaveCalls != 0 || stopCalls != 0 || applyCalls != 0 || removeCalls != 0 || client.disconnectCalls != 0 {
		t.Fatalf("Observe mutated resources: leave=%d stop=%d apply=%d remove=%d disconnect=%d", leaveCalls, stopCalls, applyCalls, removeCalls, client.disconnectCalls)
	}
}

func TestRouteAdapterEnsureAndDelete(t *testing.T) {
	var events []string
	adapter := Route{
		Apply: func(context.Context, *lifecycle.ResourceRecord) error {
			events = append(events, "apply")
			return nil
		},
		Remove: func(context.Context, *lifecycle.ResourceRecord) error {
			events = append(events, "remove")
			return nil
		},
	}
	record := &lifecycle.ResourceRecord{ObjectRef: lifecycle.ObjectRef{Path: "10.0.0.0/24"}}
	observation, err := adapter.Ensure(context.Background(), record)
	if err != nil || observation.Health != lifecycle.HealthHealthy || observation.ObjectRef != record.ObjectRef {
		t.Fatalf("Ensure = %+v, %v", observation, err)
	}
	if err = adapter.Delete(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"apply", "remove"}) {
		t.Fatalf("events = %v", events)
	}
}

type recordingConnectionAdapter struct{ events *[]string }

func (a recordingConnectionAdapter) Ensure(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{}, errors.New("unexpected connection ensure")
}
func (a recordingConnectionAdapter) Delete(context.Context, *lifecycle.ResourceRecord) error {
	*a.events = append(*a.events, "cleanup-connection")
	return nil
}
func (a recordingConnectionAdapter) Observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return storedObservation(record), nil
}

func TestConnectionChildAdaptersDeleteInDependencyOrder(t *testing.T) {
	store := newSyncTestStore()
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "conn-a"}
	proxyKey := lifecycle.ResourceKey{Kind: lifecycle.KindProxyAttachment, ID: "proxy-a"}
	socksKey := lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: "conn-a"}
	routeKey := lifecycle.ResourceKey{Kind: lifecycle.KindRoute, ID: "route-a"}
	if err := store.Update(func(state *lifecycle.State) error {
		state.Resources[connectionKey] = &lifecycle.ResourceRecord{Key: connectionKey, Phase: lifecycle.PhaseActive}
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Owner: &connectionKey, Phase: lifecycle.PhaseActive}
		state.Resources[proxyKey] = &lifecycle.ResourceRecord{Key: proxyKey, Owner: &connectionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey}, Phase: lifecycle.PhaseActive}
		state.Resources[socksKey] = &lifecycle.ResourceRecord{Key: socksKey, Owner: &connectionKey, Requires: []lifecycle.ResourceKey{dataPlaneKey}, Phase: lifecycle.PhaseActive}
		state.Resources[routeKey] = &lifecycle.ResourceRecord{Key: routeKey, Owner: &dataPlaneKey, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var events []string
	client := &recordingDaemonClient{events: &events}
	manager := lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{
		lifecycle.KindConnection: recordingConnectionAdapter{events: &events},
		lifecycle.KindProxyAttachment: ProxyAttachment{Leave: func(context.Context, *lifecycle.ResourceRecord) error {
			events = append(events, "leave-proxy")
			return nil
		}},
		lifecycle.KindManagedSOCKS: ManagedSOCKS{Stop: func(context.Context, *lifecycle.ResourceRecord) error {
			events = append(events, "stop-socks")
			return nil
		}},
		lifecycle.KindRoute: Route{Remove: func(context.Context, *lifecycle.ResourceRecord) error {
			events = append(events, "remove-route")
			return nil
		}},
		lifecycle.KindDataPlane: RootDataPlane{Client: client},
	})

	if err := manager.Delete(context.Background(), connectionKey); err != nil {
		t.Fatal(err)
	}
	want := []string{"stop-socks", "leave-proxy", "remove-route", "disconnect-data-plane", "cleanup-connection"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("delete events = %v, want %v", events, want)
	}
	for _, key := range []lifecycle.ResourceKey{connectionKey, dataPlaneKey, proxyKey, socksKey, routeKey} {
		if record := store.Snapshot().Resources[key]; record == nil || record.Phase != lifecycle.PhaseRemoved {
			t.Fatalf("resource %s was not removed: %+v", key.String(), record)
		}
	}
}
