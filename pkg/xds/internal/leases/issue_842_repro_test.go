package leases

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/tunnel"
)

// Reproduces https://github.com/kubenetworks/kubevpn/issues/842 with the real
// lease manager, DHCP bitmap, ConfigMap persistence and tunnel route table.
func TestIntegration_LeaseReapDoesNotLetOldOwnerStealReusedIP(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	router := tunnel.NewRouter()
	router.RequireRouteAuthorization()
	router.SetRouteAuthorizer(env.server.AuthorizeRoute)
	env.server.SetRouteRevoker(router.RevokeRoutes)

	aliceResp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice-issue-842"})
	if err != nil {
		t.Fatal(err)
	}
	aliceIP := parseV4(t, aliceResp)
	aliceOld, aliceOldPeer := net.Pipe()
	defer aliceOld.Close()
	defer aliceOldPeer.Close()
	if !router.AddRouteForOwner(ctx, aliceIP, aliceOld, "alice-issue-842") {
		t.Fatal("register Alice's initial data connection")
	}

	// Alice's lease is reclaimed. Her route must be revoked before the bitmap bit
	// becomes available to another owner.
	env.server.mu.Lock()
	env.server.allocs["alice-issue-842"].LastRenew = time.Now().Add(-2 * LeaseDuration)
	env.server.mu.Unlock()
	env.server.reapExpiredLeases(ctx)
	if router.HasRoute(string(aliceIP.To4())) {
		t.Fatal("Alice's expired route is still registered")
	}

	bobResp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "bob-issue-842"})
	if err != nil {
		t.Fatal(err)
	}
	bobIP := parseV4(t, bobResp)
	if !bobIP.Equal(aliceIP) {
		t.Fatalf("test setup: Bob got %s, want reused IP %s", bobIP, aliceIP)
	}
	bob, bobPeer := net.Pipe()
	defer bob.Close()
	defer bobPeer.Close()
	if !router.AddRouteForOwner(ctx, bobIP, bob, "bob-issue-842") {
		t.Fatal("register Bob's data connection")
	}
	if router.AddRouteForOwner(ctx, aliceIP, aliceOld, "alice-issue-842") {
		t.Fatal("Alice re-registered a route owned by Bob")
	}
	aliceReconnect, aliceReconnectPeer := net.Pipe()
	defer aliceReconnect.Close()
	defer aliceReconnectPeer.Close()
	if router.AddRouteForOwner(ctx, aliceIP, aliceReconnect, "alice-issue-842") {
		t.Fatal("Alice's reconnected data connection stole Bob's route")
	}

	readDone := make(chan error, 1)
	frameLen := int64(4) // WriteToRoute writes the raw payload without a datagram header
	go func() { _, err := io.CopyN(io.Discard, bobPeer, frameLen); readDone <- err }()
	used, err := router.WriteToRoute(string(bobIP.To4()), []byte{1, 2, 3, 4})
	if err != nil {
		t.Fatal(err)
	}
	if used != bob {
		t.Fatalf("reply for Bob's leased IP %s went to the wrong connection", bobIP)
	}
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
}
