package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestIntegration_RouteAuthorizationFailsClosedBeforeReady(t *testing.T) {
	hub := NewRouter()
	hub.RequireRouteAuthorization()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	if hub.AddRouteForOwner(context.Background(), net.IPv4(198, 18, 0, 1), conn, "alice") {
		t.Fatal("route was accepted before the lease authorizer was installed")
	}
}

func TestIntegration_SameConnectionCannotHaveTwoOwners(t *testing.T) {
	hub := NewRouter()
	hub.SetRouteAuthorizer(func(_ string, _ net.IP, register func() bool) bool { return register() })
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	ip := net.IPv4(198, 18, 0, 1)
	if !hub.AddRouteForOwner(context.Background(), ip, conn, "alice") {
		t.Fatal("register initial owner")
	}
	if hub.AddRouteForOwner(context.Background(), ip, conn, "bob") {
		t.Fatal("same connection registered a second owner")
	}
}

func TestIntegration_ExistingRouteMemberSkipsLeaseReauthorization(t *testing.T) {
	hub := NewRouter()
	hub.RequireRouteAuthorization()
	var calls atomic.Int32
	hub.SetRouteAuthorizer(func(_ string, _ net.IP, register func() bool) bool {
		calls.Add(1)
		return register()
	})
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	ip := net.IPv4(198, 18, 0, 1)
	for i := 0; i < 10; i++ {
		if !hub.AddRouteForOwner(context.Background(), ip, conn, "alice") {
			t.Fatal("valid route member was rejected")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lease authorizer called %d times for one existing member, want 1", got)
	}
}

func TestIntegration_RevokeRoutesMatchesOwnerAndAddressFamily(t *testing.T) {
	ctx := context.Background()
	hub := NewRouter()
	hub.SetRouteAuthorizer(func(_ string, _ net.IP, register func() bool) bool { return register() })
	alice, alicePeer := net.Pipe()
	defer alice.Close()
	defer alicePeer.Close()
	bob, bobPeer := net.Pipe()
	defer bob.Close()
	defer bobPeer.Close()
	v4 := net.IPv4(198, 18, 0, 1)
	v6 := net.ParseIP("2001:2::1")
	if !hub.AddRouteForOwner(ctx, v4, alice, "alice") || !hub.AddRouteForOwner(ctx, v6, alice, "alice") || !hub.AddRouteForOwner(ctx, v4, bob, "bob") {
		t.Fatal("seed authorized routes")
	}

	hub.RevokeRoutes(ctx, "alice", v4)
	if hub.HasRoute(string(v4.To4())) != true {
		t.Fatal("Bob's IPv4 route was removed with Alice's")
	}
	if !hub.HasRoute(string(v6.To16())) {
		t.Fatal("Alice's IPv6 route was removed during an IPv4-only revocation")
	}

	hub.RevokeRoutes(ctx, "alice", v6)
	if hub.HasRoute(string(v6.To16())) {
		t.Fatal("Alice's IPv6 route survived revocation")
	}
	_ = alicePeer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := alicePeer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("fully revoked connection was not closed: %v", err)
	}
}
