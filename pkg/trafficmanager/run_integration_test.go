package trafficmanager

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

func TestIntegration_ManagerServesAllComponents(t *testing.T) {
	opts := newIntegrationOptions(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	select {
	case err := <-done:
		t.Fatalf("Run exited before health check: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	healthConn := dialGRPC(t, opts.XDSPort)
	defer healthConn.Close()
	waitHealthServing(t, healthConn)
	response, err := rpc.NewTunConfigServiceClient(healthConn).GetTunIP(ctx, &rpc.TunIPRequest{OwnerID: "integration", Namespace: "kubevpn"})
	if err != nil || response.IPv4 == "" {
		t.Fatalf("DHCP response=%v err=%v", response, err)
	}
	assertDNSAnswer(t, opts.DNSAddress, "example.test.", "10.0.0.8")
	assertTCPConnect(t, opts.VPNListeners[0])
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not stop")
	}
}

func newIntegrationOptions(t *testing.T) Options {
	t.Helper()
	setManagerTestTLSEnv(t)
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}},
	)
	upstream := startDNSUpstream(t)
	return Options{
		Clientset: clientset, Namespace: "kubevpn", Logger: plog.L,
		VPNListeners: []string{fmt.Sprintf("gtcp://127.0.0.1:%d", freeTCPPort(t))},
		XDSPort: freeTCPPort(t), DNSNetwork: "udp", DNSAddress: freeUDPAddress(t), DNSConfig: upstream,
		ShutdownTimeout: 2 * time.Second,
	}
}

func setManagerTestTLSEnv(t *testing.T) {
	t.Helper()
	crt, key, host, err := netutil.GenTLSCert(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.TLSCertKey, string(crt))
	t.Setenv(config.TLSPrivateKeyKey, string(key))
	t.Setenv(config.TLSServerName, string(host))
}

func freeTCPPort(t *testing.T) uint {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func freeUDPAddress(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := conn.LocalAddr().String()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func startDNSUpstream(t *testing.T) *miekgdns.ClientConfig {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &miekgdns.Server{PacketConn: conn, Handler: miekgdns.HandlerFunc(func(w miekgdns.ResponseWriter, r *miekgdns.Msg) {
		m := new(miekgdns.Msg)
		m.SetReply(r)
		rr, _ := miekgdns.NewRR("example.test. 30 IN A 10.0.0.8")
		m.Answer = []miekgdns.RR{rr}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	host, port, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	return &miekgdns.ClientConfig{Servers: []string{host}, Port: port}
}

func dialGRPC(t *testing.T, port uint) *grpc.ClientConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, fmt.Sprintf("127.0.0.1:%d", port), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func waitHealthServing(t *testing.T, conn *grpc.ClientConn) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		response, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{})
		if err == nil && response.Status == healthpb.HealthCheckResponse_SERVING {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("aggregate health did not become SERVING")
}

func assertDNSAnswer(t *testing.T, address, name, wantIP string) {
	t.Helper()
	query := new(miekgdns.Msg)
	query.SetQuestion(name, miekgdns.TypeA)
	response, _, err := (&miekgdns.Client{Net: "udp", Timeout: time.Second}).Exchange(query, address)
	if err != nil {
		t.Fatalf("DNS exchange: %v", err)
	}
	if response == nil || len(response.Answer) != 1 {
		t.Fatalf("DNS response=%v", response)
	}
	if response.Answer[0].(*miekgdns.A).A.String() != wantIP {
		t.Fatalf("unexpected DNS answer: %v", response.Answer[0])
	}
}

func assertTCPConnect(t *testing.T, listenerURI string) {
	t.Helper()
	address := strings.TrimPrefix(listenerURI, "gtcp://")
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}
