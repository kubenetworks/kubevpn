package xds

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/tunnel"
)

func TestIntegration_RunServesAggregateHealthAndDHCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	objects := append(trafficManagerObjects(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}})
	clientset := fake.NewSimpleClientset(objects...)
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	router := tunnel.NewRouter()
	router.RequireRouteAuthorization()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, RunOptions{
			Clientset: clientset, Namespace: "kubevpn", Port: port, Router: router,
			Health: healthServer,
			Ready: func() {
				healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
			},
		})
	}()
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	conn, err := grpc.DialContext(dialCtx, fmt.Sprintf("127.0.0.1:%d", port),
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	healthResponse, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil || healthResponse.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health response=%v err=%v", healthResponse, err)
	}
	ip, err := rpc.NewTunConfigServiceClient(conn).GetTunIP(ctx, &rpc.TunIPRequest{OwnerID: "runtime", Namespace: "kubevpn"})
	if err != nil || ip.IPv4 == "" {
		t.Fatalf("DHCP response=%v err=%v", ip, err)
	}
	assigned, _, err := net.ParseCIDR(ip.IPv4)
	if err != nil {
		t.Fatal(err)
	}
	alice, alicePeer := net.Pipe()
	defer alice.Close()
	defer alicePeer.Close()
	if !router.AddRouteForOwner(ctx, assigned, alice, "runtime") {
		t.Fatal("xDS did not install the lease route authorizer")
	}
	if router.AddRouteForOwner(ctx, assigned, alice, "another-owner") {
		t.Fatal("another owner was authorized for runtime's leased IP")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("xDS runtime did not stop")
	}
}
