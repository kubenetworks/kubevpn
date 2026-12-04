package action

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	xproxy "golang.org/x/net/proxy"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func portAccepting(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func waitFor(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cond()
}

// TestManagedSocksProxy_EgressLifecycle binds before start, performs a real
// SOCKS5 handshake and relay, then verifies connection cleanup releases the port.
func TestManagedSocksProxy_EgressLifecycle(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()

	connect := &handler.ConnectOptions{ConnectionID: "socks-test"}
	req := &rpc.ConnectRequest{EnableSocks: true, SocksEgress: true, SocksListen: "127.0.0.1:0"}
	proxy, err := prepareManagedSocksProxy(context.Background(), connect, req)
	if err != nil {
		t.Fatalf("prepare managed SOCKS proxy: %v", err)
	}
	proxy.start(connect)
	addr := connect.GetSocksListenAddr()
	if addr == "" || addr == "127.0.0.1:0" {
		t.Fatalf("SOCKS did not publish its bound address: %q", addr)
	}
	if !connect.GetSocksEgress() {
		t.Fatal("SocksEgress = false, want true")
	}
	if !waitFor(func() bool { return portAccepting(addr) }, 3*time.Second) {
		t.Fatalf("managed SOCKS proxy never started listening on %s", addr)
	}

	dialer, err := xproxy.SOCKS5("tcp", addr, nil, xproxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return dialer.Dial("tcp", backend.Listener.Addr().String())
		},
	}}
	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("request through managed SOCKS proxy: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "ok" {
		t.Fatalf("SOCKS relay body = %q, err=%v", body, err)
	}

	connect.Cleanup(context.Background())
	if !waitFor(func() bool { return !portAccepting(addr) }, 3*time.Second) {
		t.Fatalf("managed SOCKS proxy still listening on %s after Cleanup", addr)
	}
}

func TestManagedSocksProxy_DisabledNoop(t *testing.T) {
	connect := &handler.ConnectOptions{ConnectionID: "no-socks"}
	proxy, err := prepareManagedSocksProxy(context.Background(), connect, &rpc.ConnectRequest{})
	if err != nil || proxy != nil {
		t.Fatalf("disabled SOCKS prepare = %v, %v", proxy, err)
	}
	proxy.start(connect)
	if connect.GetSocksListenAddr() != "" {
		t.Fatalf("expected no SocksListenAddr, got %q", connect.GetSocksListenAddr())
	}
}

type countingDaemonClient struct {
	rpc.DaemonClient
	connectCalls atomic.Int32
}

func (c *countingDaemonClient) Connect(context.Context, ...grpc.CallOption) (rpc.Daemon_ConnectClient, error) {
	c.connectCalls.Add(1)
	return nil, errors.New("root Connect must not be reached")
}

func TestManagedSocksProxy_OccupiedPortFailsBeforeRootConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	connect := &handler.ConnectOptions{ConnectionID: "occupied-socks"}
	req := &rpc.ConnectRequest{EnableSocks: true, SocksEgress: true, SocksListen: listener.Addr().String()}
	rootClient := &countingDaemonClient{}
	svr := &Server{}

	err = svr.forwardConnectToSudo(context.Background(), req, connect, &fakeConnectServer{ctx: context.Background()}, rootClient, nil, nil, nil, "occupied-socks", logrus.New())
	if err == nil {
		t.Fatal("expected synchronous listen failure")
	}
	if rootClient.connectCalls.Load() != 0 {
		t.Fatalf("root Connect called %d times after local bind failure", rootClient.connectCalls.Load())
	}
	if connect.GetSocksListenAddr() != "" {
		t.Fatalf("failed SOCKS bind published address %q", connect.GetSocksListenAddr())
	}
}

func TestManagedSocksProxy_ListenerExitClearsStateAndReconnects(t *testing.T) {
	connect := &handler.ConnectOptions{ConnectionID: "restart-socks"}
	req := &rpc.ConnectRequest{EnableSocks: true, SocksEgress: true, SocksListen: "127.0.0.1:0"}
	proxy, err := prepareManagedSocksProxy(context.Background(), connect, req)
	if err != nil {
		t.Fatal(err)
	}
	proxy.start(connect)
	if err = proxy.listener.Close(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(func() bool { return connect.GetSocksListenAddr() == "" }, 3*time.Second) {
		t.Fatal("listener exit left a stale SOCKS address in status")
	}

	if err = reconcileManagedSocksProxy(context.Background(), connect, req, false); err != nil {
		t.Fatalf("restart SOCKS on explicit reconnect: %v", err)
	}
	addr := connect.GetSocksListenAddr()
	if addr == "" || !waitFor(func() bool { return portAccepting(addr) }, 3*time.Second) {
		t.Fatalf("replacement SOCKS listener is not serving: %q", addr)
	}
	connect.Cleanup(context.Background())
}

func TestFinalReviewManagedSocksEnableOnReuseSurvivesRestart(t *testing.T) {
	svr, control, req := recoveryUserFixture(t, recoveryGRPCClient(t, &recoveryPeer{state: StatusOk}))
	connectionKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: control.ConnectionID}
	dataPlaneKey := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: control.ConnectionID}
	payload, err := json.Marshal(lifecyclestore.ConnectionPayload{
		RequestRaw: control.GetRequestRaw(), ConnectionID: control.ConnectionID, ManagerNamespace: "default", WorkloadNamespace: "default", OwnerID: control.GetOwnerID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = svr.resourceStore.Update(func(state *lifecycle.State) error {
		state.Resources[connectionKey].DomainRef = lifecycle.DomainRef{Type: "connection", Version: 1, Payload: payload}
		state.Resources[connectionKey].RecoveryPolicy = lifecycle.Recreate
		state.Resources[dataPlaneKey] = &lifecycle.ResourceRecord{Key: dataPlaneKey, Scope: lifecycle.ScopeDaemon, Owner: &connectionKey, Phase: lifecycle.PhaseActive, RecoveryPolicy: lifecycle.Recreate}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reconnect := proto.Clone(req).(*rpc.ConnectRequest)
	reconnect.EnableSocks = true
	reconnect.SocksEgress = true
	reconnect.SocksListen = "127.0.0.1:0"
	if err = svr.redirectConnectToSudoDaemon(reconnect, &fakeConnectServer{ctx: context.Background()}, logrus.New()); err != nil {
		t.Fatal(err)
	}
	addr := control.GetSocksListenAddr()
	if addr == "" || !waitFor(func() bool { return portAccepting(addr) }, 3*time.Second) {
		t.Fatalf("reused connection SOCKS listener is not serving: %q", addr)
	}
	state := svr.resourceStore.Snapshot()
	storedConnection := state.Resources[connectionKey]
	var storedPayload lifecyclestore.ConnectionPayload
	if err = json.Unmarshal(storedConnection.DomainRef.Payload, &storedPayload); err != nil {
		t.Fatal(err)
	}
	persistedRequest := &rpc.ConnectRequest{}
	if err = proto.Unmarshal(storedPayload.RequestRaw, persistedRequest); err != nil {
		t.Fatal(err)
	}
	if !persistedRequest.GetEnableSocks() || !persistedRequest.GetSocksEgress() {
		t.Fatalf("stored Connect request lost SOCKS enablement: %+v", persistedRequest)
	}
	socksKey := lifecycle.ResourceKey{Kind: lifecycle.KindManagedSOCKS, ID: control.ConnectionID}
	storedSocks := state.Resources[socksKey]
	if storedSocks == nil || storedSocks.Phase != lifecycle.PhaseActive {
		t.Fatalf("stored ManagedSOCKS = %+v", storedSocks)
	}
	var socksPayload lifecyclestore.SocksPayload
	if err = json.Unmarshal(storedSocks.DomainRef.Payload, &socksPayload); err != nil {
		t.Fatal(err)
	}
	if socksPayload.SocksListenAddr != addr || !socksPayload.SocksEgress {
		t.Fatalf("stored listener config = %+v, want %q", socksPayload, addr)
	}

	control.ReplaceSocksStop(nil)
	restored := &handler.ConnectOptions{ConnectionID: control.ConnectionID, RequestRaw: storedPayload.RequestRaw}
	if err = reconcileManagedSocksProxy(context.Background(), restored, persistedRequest, true); err != nil {
		t.Fatal(err)
	}
	first := restored.GetSocksListenAddr()
	if first == "" || !waitFor(func() bool { return portAccepting(first) }, 3*time.Second) {
		t.Fatalf("SOCKS was not recovered exactly once: %q", first)
	}
	if err = reconcileManagedSocksProxy(context.Background(), restored, persistedRequest, true); err != nil {
		t.Fatal(err)
	}
	if got := restored.GetSocksListenAddr(); got != first {
		t.Fatalf("duplicate recovery moved listener from %q to %q", first, got)
	}
	restored.Cleanup(context.Background())
}

func TestManagedSocksProxy_RestorePortConflictKeepsVPNRecovery(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	connect := &handler.ConnectOptions{ConnectionID: "restore-socks"}
	req := &rpc.ConnectRequest{EnableSocks: true, SocksEgress: true, SocksListen: listener.Addr().String()}

	proxy, err := prepareManagedSocksProxyForConnect(context.Background(), connect, req, true)
	if err != nil || proxy != nil {
		t.Fatalf("restore should continue without SOCKS: proxy=%v, err=%v", proxy, err)
	}
	if connect.GetSocksListenAddr() != "" {
		t.Fatalf("restore published unavailable SOCKS address %q", connect.GetSocksListenAddr())
	}
	if !req.GetEnableSocks() {
		t.Fatal("restore cleared the persisted SOCKS intent")
	}
}
