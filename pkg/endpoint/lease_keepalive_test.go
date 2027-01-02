package endpoint

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

type keepaliveClient struct {
	rpc.TunConfigServiceClient
	mu    sync.Mutex
	calls int
	ipv4  string
	ipv6  string
}

func (c *keepaliveClient) GetTunIP(context.Context, *rpc.TunIPRequest, ...grpc.CallOption) (*rpc.TunIPResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return &rpc.TunIPResponse{IPv4: c.ipv4, IPv6: c.ipv6, Version: int64(c.calls)}, nil
}

func (c *keepaliveClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestLeaseKeepaliveRenewsAndStopsOnReplacementIP(t *testing.T) {
	original := leaseHeartbeatInterval
	leaseHeartbeatInterval = 5 * time.Millisecond
	t.Cleanup(func() { leaseHeartbeatInterval = original })

	t.Run("stable lease keeps renewing", func(t *testing.T) {
		client := &keepaliveClient{ipv4: "198.18.0.1/32", ipv6: "2001:2::1/128"}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			keepLeaseAlive(ctx, client, &rpc.TunIPRequest{}, client.ipv4, client.ipv6)
			close(done)
		}()
		for start := time.Now(); client.callCount() < 3 && time.Since(start) < time.Second; time.Sleep(time.Millisecond) {
		}
		cancel()
		<-done
		if client.callCount() < 3 {
			t.Fatalf("lease renewed %d times, want at least 3", client.callCount())
		}
	})

	t.Run("replacement lease stops heartbeat", func(t *testing.T) {
		client := &keepaliveClient{ipv4: "198.18.0.2/32", ipv6: "2001:2::2/128"}
		done := make(chan struct{})
		go func() {
			keepLeaseAlive(context.Background(), client, &rpc.TunIPRequest{}, "198.18.0.1/32", "2001:2::1/128")
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("replacement lease did not stop renewal")
		}
		if got := client.callCount(); got != 1 {
			t.Fatalf("replacement lease was renewed %d times, want exactly 1", got)
		}
	})
}

func TestTunProtocolFactoryRejectsStaticAddressWithoutLease(t *testing.T) {
	node := NewNode("tun", "").WithForward("tcp://127.0.0.1:10801").WithParam("net", "198.18.0.100/32")
	_, _, err := tunProtocolFactory(node, NewRouteHub())
	if err == nil || !strings.Contains(err.Error(), "static TUN address") {
		t.Fatalf("static forwarding error = %v, want missing-lease explanation", err)
	}
}
