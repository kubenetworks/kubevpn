package trafficmanager

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

func TestSupervise_FirstFailureCancelsAllAndPreservesCause(t *testing.T) {
	sentinel := errors.New("dns exploded")
	healthServer := health.NewServer()
	h := newHealth(healthServer)
	h.Ready(VPN)
	h.Ready(XDS)
	h.Ready(DNS)
	stopped := make(chan struct{})
	err := supervise(context.Background(), log.NewEntry(plog.L), []componentRunner{
		{name: VPN, run: func(ctx context.Context) error { <-ctx.Done(); close(stopped); return ctx.Err() }},
		{name: DNS, run: func(ctx context.Context) error { return sentinel }},
		{name: XDS, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
	}, h, time.Second)
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "dns server") {
		t.Fatalf("supervise error = %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("sibling component was not canceled")
	}
	status, err := healthServer.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || status.Status != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("health = %v, %v", status, err)
	}
}

func TestHealthRequiresEveryComponent(t *testing.T) {
	server := health.NewServer()
	h := newHealth(server)
	h.Ready(VPN)
	h.Ready(XDS)
	status, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || status.Status != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("early health = %v, %v", status, err)
	}
	h.Ready(DNS)
	status, err = server.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || status.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("ready health = %v, %v", status, err)
	}
}

func TestSuperviseParentCancellationIsNormal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := supervise(ctx, log.NewEntry(plog.L), []componentRunner{
		{name: VPN, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		{name: XDS, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		{name: DNS, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
	}, newHealth(nil), time.Second)
	if err != nil {
		t.Fatalf("normal cancellation returned %v", err)
	}
}

func TestSuperviseTimeoutStartsAtShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- supervise(ctx, log.NewEntry(plog.L), []componentRunner{
			{name: DNS, run: func(context.Context) error { close(started); <-release; return nil }},
		}, newHealth(nil), 40*time.Millisecond)
	}()
	<-started
	time.Sleep(60 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("running component timed out before shutdown: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		close(release)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown timeout = %v", err)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("shutdown did not time out")
	}
}
