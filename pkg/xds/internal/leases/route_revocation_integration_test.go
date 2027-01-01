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

	"github.com/wencaiwulue/kubevpn/v2/pkg/tunnel"
)

func newRoutedLeaseEnv(t *testing.T) (*testEnv, *tunnel.Router) {
	t.Helper()
	env := newTestEnv(t)
	router := tunnel.NewRouter()
	router.RequireRouteAuthorization()
	router.SetRouteAuthorizer(env.server.AuthorizeRoute)
	env.server.SetRouteRevoker(router.RevokeRoutes)
	return env, router
}

func leaseRouteKey(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return string(v4)
	}
	return string(ip.To16())
}

func parseLeaseIPNet(t *testing.T, value string) *net.IPNet {
	t.Helper()
	ip, ipNet, err := net.ParseCIDR(value)
	if err != nil {
		t.Fatal(err)
	}
	ipNet.IP = ip
	return ipNet
}

func TestIntegration_ReallocationAndRollbackRevokeOldRoutes(t *testing.T) {
	t.Run("ExcludeIPs reallocation", func(t *testing.T) {
		env, router := newRoutedLeaseEnv(t)
		ctx := context.Background()
		resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		oldV4, oldV6 := parseV4(t, resp), parseLeaseIPNet(t, resp.IPv6).IP
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		if !router.AddRouteForOwner(ctx, oldV4, conn, "alice") || !router.AddRouteForOwner(ctx, oldV6, conn, "alice") {
			t.Fatal("seed old routes")
		}
		newResp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice", ExcludeIPs: []net.IP{oldV4}})
		if err != nil {
			t.Fatal(err)
		}
		if router.HasRoute(leaseRouteKey(oldV4)) || router.HasRoute(leaseRouteKey(oldV6)) {
			t.Fatal("old dual-stack routes survived reallocation")
		}
		newV4, newV6 := parseV4(t, newResp), parseLeaseIPNet(t, newResp.IPv6).IP
		newConn, newPeer := net.Pipe()
		defer newConn.Close()
		defer newPeer.Close()
		if !router.AddRouteForOwner(ctx, newV4, newConn, "alice") || !router.AddRouteForOwner(ctx, newV6, newConn, "alice") {
			t.Fatal("new dual-stack routes were not authorized")
		}
	})

	t.Run("persistence rollback", func(t *testing.T) {
		env, router := newRoutedLeaseEnv(t)
		ctx := context.Background()
		resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		oldIP := parseV4(t, resp)
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		if !router.AddRouteForOwner(ctx, oldIP, conn, "alice") {
			t.Fatal("seed old route")
		}
		env.server.clientset.(*fake.Clientset).PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("injected allocation persistence failure")
		})
		if _, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice", ExcludeIPs: []net.IP{oldIP}}); err == nil {
			t.Fatal("expected persistence failure")
		}
		if router.HasRoute(leaseRouteKey(oldIP)) {
			t.Fatal("old route survived rollback")
		}
		if router.AddRouteForOwner(ctx, oldIP, conn, "alice") {
			t.Fatal("rolled-back owner re-registered its old route")
		}
	})
}

func TestIntegration_HotUpdateRevokesOnlyReplacedFamily(t *testing.T) {
	env, router := newRoutedLeaseEnv(t)
	ctx := context.Background()
	resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	oldV4 := parseV4(t, resp)
	env.server.mu.RLock()
	oldV6 := env.server.allocs["alice"].IPv6
	newV6 := &net.IPNet{IP: net.ParseIP("2001:2::2"), Mask: net.CIDRMask(128, 128)}
	env.server.mu.RUnlock()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	if !router.AddRouteForOwner(ctx, oldV4, conn, "alice") || !router.AddRouteForOwner(ctx, oldV6.IP, conn, "alice") {
		t.Fatal("seed dual-stack routes")
	}
	candidate := &net.IPNet{IP: net.ParseIP("198.18.0.2"), Mask: net.CIDRMask(32, 32)}
	env.server.mu.Lock()
	_, err = env.server.commitFamilyLocked(ctx, "alice", false, candidate, nil, "", false)
	env.server.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if router.HasRoute(leaseRouteKey(oldV4)) {
		t.Fatal("old IPv4 route survived commit")
	}
	if !router.HasRoute(leaseRouteKey(oldV6.IP)) {
		t.Fatal("unchanged IPv6 route was revoked")
	}
	if !router.AddRouteForOwner(ctx, candidate.IP, conn, "alice") {
		t.Fatal("committed IPv4 route was not authorized")
	}

	notifyV4 := &net.IPNet{IP: net.ParseIP("198.18.0.9"), Mask: net.CIDRMask(32, 32)}
	env.server.NotifyIPChange("alice", notifyV4, newV6)
	newConn, newPeer := net.Pipe()
	defer newConn.Close()
	defer newPeer.Close()
	if router.HasRoute(leaseRouteKey(candidate.IP)) {
		t.Fatal("NotifyIPChange left the previous IPv4 route")
	}
	if router.HasRoute(leaseRouteKey(oldV6.IP)) {
		t.Fatal("NotifyIPChange changed the wrong IPv6 route")
	}
	if !router.AddRouteForOwner(ctx, newV6.IP, newConn, "alice") || !router.AddRouteForOwner(ctx, notifyV4.IP, newConn, "alice") {
		t.Fatal("NotifyIPChange did not authorize the replacement routes")
	}
}

func TestIntegration_RevokedConnectionCannotRejoinAfterReacquire(t *testing.T) {
	env, router := newRoutedLeaseEnv(t)
	ctx := context.Background()
	resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	ip := parseV4(t, resp)
	oldConn, oldPeer := net.Pipe()
	defer oldConn.Close()
	defer oldPeer.Close()
	if !router.AddRouteForOwner(ctx, ip, oldConn, "alice") {
		t.Fatal("seed route")
	}
	env.server.mu.Lock()
	env.server.allocs["alice"].LastRenew = time.Now().Add(-2 * LeaseDuration)
	env.server.mu.Unlock()
	env.server.reapExpiredLeases(ctx)
	if _, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"}); err != nil {
		t.Fatal(err)
	}
	if router.AddRouteForOwner(ctx, ip, oldConn, "alice") {
		t.Fatal("revoked connection rejoined after the owner reacquired its lease")
	}
	newConn, newPeer := net.Pipe()
	defer newConn.Close()
	defer newPeer.Close()
	if !router.AddRouteForOwner(ctx, ip, newConn, "alice") {
		t.Fatal("fresh connection was not authorized after reacquire")
	}
}

func TestIntegration_RegisterAndReapAreAtomic(t *testing.T) {
	env, router := newRoutedLeaseEnv(t)
	ctx := context.Background()
	resp, err := env.client.GetTunIP(ctx, &Request{OwnerID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	ip := parseV4(t, resp)
	registerStarted := make(chan struct{})
	allowRegister := make(chan struct{})
	router.SetRouteAuthorizer(func(ownerID string, ip net.IP, register func() bool) bool {
		return env.server.AuthorizeRoute(ownerID, ip, func() bool {
			close(registerStarted)
			<-allowRegister
			return register()
		})
	})
	env.server.mu.Lock()
	env.server.allocs["alice"].LastRenew = time.Now().Add(-2 * LeaseDuration)
	env.server.mu.Unlock()

	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	registered := make(chan bool, 1)
	go func() { registered <- router.AddRouteForOwner(ctx, ip, conn, "alice") }()
	<-registerStarted
	reaped := make(chan struct{})
	go func() {
		env.server.reapExpiredLeases(ctx)
		close(reaped)
	}()
	close(allowRegister)
	if !<-registered {
		t.Fatal("registration under a live read lock was rejected")
	}
	<-reaped
	if router.HasRoute(leaseRouteKey(ip)) {
		t.Fatal("reaper did not revoke a concurrently registered route")
	}
}
