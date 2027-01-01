package leases

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// TestIntegration_WatchDoesNotDeliverStaleEventDirectly deletes the allocation
// in the same critical section that queues a stale event. The send callback must
// never observe that event after the delete.
func TestIntegration_WatchDoesNotDeliverStaleEventDirectly(t *testing.T) {
	for i := 0; i < 50; i++ {
		env := newTestEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		delivered := make(chan *Event, 1)
		watchDone := make(chan error, 1)
		go func() {
			watchDone <- env.server.Watch(ctx, "alice", func(event *Event) error {
				delivered <- event
				return nil
			})
		}()
		for wait := 0; wait < 50 && env.server.WatcherCount("alice") == 0; wait++ {
			time.Sleep(time.Millisecond)
		}
		env.server.mu.Lock()
		env.server.notifyWatchers("alice", &Event{IPv4: resp.IPv4, IPv6: resp.IPv6, Version: resp.Version})
		delete(env.server.allocs, "alice")
		env.server.failWatchersLocked("alice")
		env.server.mu.Unlock()
		select {
		case event := <-delivered:
			cancel()
			t.Fatalf("stale event delivered after allocation deletion: %+v", event)
		case err := <-watchDone:
			if !errors.Is(err, ErrAllocationNotFound) {
				cancel()
				t.Fatalf("Watch returned %v, want ErrAllocationNotFound", err)
			}
		case <-time.After(time.Second):
			cancel()
			t.Fatal("Watch did not terminate after allocation deletion")
		}
		cancel()
	}
}
func TestIntegration_WatchRequiresAndTracksLiveAllocation(t *testing.T) {
	t.Run("missing allocation", func(t *testing.T) {
		env := newTestEnv(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		stream, err := env.client.WatchTunIP(ctx, &Request{OwnerID: "missing"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); !errors.Is(err, ErrAllocationNotFound) {
			t.Fatalf("Watch without allocation returned %v, want ErrAllocationNotFound", err)
		}
	})

	t.Run("lease reaped", func(t *testing.T) {
		env := newTestEnv(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"}); err != nil {
			t.Fatal(err)
		}
		stream, err := env.client.WatchTunIP(ctx, &Request{OwnerID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		env.server.mu.Lock()
		env.server.allocs["alice"].LastRenew = time.Now().Add(-2 * LeaseDuration)
		env.server.mu.Unlock()
		env.server.reapExpiredLeases(ctx)
		if _, err := stream.Recv(); !errors.Is(err, ErrAllocationNotFound) {
			t.Fatalf("Watch after reap returned %v, want ErrAllocationNotFound", err)
		}
	})

	t.Run("allocation rollback", func(t *testing.T) {
		env := newTestEnv(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		oldIP := parseV4(t, resp)
		stream, err := env.client.WatchTunIP(ctx, &Request{OwnerID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		env.server.clientset.(*fake.Clientset).PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("injected allocation persistence failure")
		})
		if _, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice", ExcludeIPs: []net.IP{oldIP}}); err == nil {
			t.Fatal("expected persistence failure")
		}
		if _, err := stream.Recv(); !errors.Is(err, ErrAllocationNotFound) {
			t.Fatalf("Watch after rollback returned %v, want ErrAllocationNotFound", err)
		}
	})
}
