package xds

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	cache "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"k8s.io/client-go/kubernetes/fake"
)

// TestRunServer_StopReportsContextCanceled pins the shutdown contract of
// runServer: when the context is canceled, the gRPC Serve loop is stopped via
// context.AfterFunc and Serve returns nil (or ErrServerStopped if Stop wins the
// race with Serve). Run's select loop must be able to report context.Canceled —
// and callers like TestIntegration_RunServesAggregateHealthAndDHCP assert exactly
// that — so runServer must translate the transport's nil/stop error into
// ctx.Err() instead of letting a nil win the errChan/ctx.Done select race.
func TestRunServer_StopReportsContextCanceled(t *testing.T) {
	clientset := fake.NewSimpleClientset(trafficManagerObjects()...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tunConfig, err := NewTunConfigServer(ctx, clientset, "kubevpn")
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	snapshotCache := cache.NewSnapshotCache(false, cache.IDHash{}, nil)
	server := serverv3.NewServer(ctx, snapshotCache, nil)

	errCh := make(chan error, 1)
	go func() {
		errCh <- runServer(ctx, server, tunConfig, port, nil, nil)
	}()

	// Cancel immediately: whether grpcServer.Stop() fires before or after Serve
	// starts, runServer must report the cancellation, never nil.
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runServer returned %v after cancel, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServer did not return after cancel")
	}
}
