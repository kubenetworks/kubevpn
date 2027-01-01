package tunnel

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestIntegration_OwnerIdentifiedDataRegistration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newRegServer(ctx, t)
	srv.hub.RequireRouteAuthorization()
	srv.hub.SetRouteAuthorizer(func(ownerID string, _ net.IP, register func() bool) bool {
		if ownerID != "alice" {
			return false
		}
		return register()
	})

	v4 := net.ParseIP(regTestTunIPv4).To4()
	v6 := net.ParseIP(regTestTunIPv6).To16()
	stats := startRegClientWithOwner(ctx, t, srv.port, v4, v6, "alice")
	waitFor(t, 20*time.Second, func() bool {
		return srv.routeConnCount(v4) == ConnPoolSize && srv.routeConnCount(v6) == ConnPoolSize
	}, "owner-identified dual-stack route registration")
	waitFor(t, 20*time.Second, func() bool { return !stats.LastReply().IsZero() }, "heartbeat after identified registration")
}

func TestIntegration_RequiredOwnerRejectsLegacyDataConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newRegServer(ctx, t)
	srv.hub.RequireRouteAuthorization()
	srv.hub.SetRouteAuthorizer(func(_ string, _ net.IP, register func() bool) bool { return register() })

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", srv.port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ip := net.ParseIP(regTestTunIPv4).To4()
	sendFramedPacket(conn, packetTypeToGvisor, genEchoRequest(t, ip.String(), config.RouterIP.String()))
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := readDatagram(conn); err == nil {
		t.Fatal("legacy data connection without an owner identity was accepted")
	}
	if got := srv.routeConnCount(ip); got != 0 {
		t.Fatalf("legacy data connection registered %d routes", got)
	}
}

func TestIntegration_OwnerIdentityFrameValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newRegServer(ctx, t)
	srv.hub.RequireRouteAuthorization()
	srv.hub.SetRouteAuthorizer(func(ownerID string, _ net.IP, register func() bool) bool {
		if ownerID != "alice" {
			return false
		}
		return register()
	})
	ip := net.ParseIP(regTestTunIPv4).To4()
	identity := func(owner string) []byte {
		frame := make([]byte, 1+2+len(owner))
		frame[0] = packetTypeIdentity
		binary.BigEndian.PutUint16(frame[1:3], uint16(len(owner)))
		copy(frame[3:], owner)
		return frame
	}
	valid := identity("alice")
	tests := []struct {
		name   string
		frames [][]byte
		valid  bool
	}{
		{name: "valid", frames: [][]byte{valid}, valid: true},
		{name: "empty", frames: [][]byte{{packetTypeIdentity}}},
		{name: "truncated length", frames: [][]byte{{packetTypeIdentity, 0}}},
		{name: "zero owner", frames: [][]byte{identity("")}},
		{name: "length mismatch", frames: [][]byte{append(identity("alice"), 'x')}},
		{name: "repeated", frames: [][]byte{valid, valid}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", srv.port))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			for _, frame := range tc.frames {
				sendFramedPacket(conn, frame[0], frame[1:])
			}
			sendFramedPacket(conn, packetTypeToGvisor, genEchoRequest(t, ip.String(), config.RouterIP.String()))
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			_, _, readErr := readDatagram(conn)
			if tc.valid && readErr != nil {
				t.Fatalf("valid identity was rejected: %v", readErr)
			}
			if !tc.valid && readErr == nil {
				t.Fatal("malformed identity was accepted")
			}
		})
	}
}

func TestIntegration_TunIPChangeProactivelyReregistersRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newRegServer(ctx, t)
	srv.hub.RequireRouteAuthorization()
	srv.hub.SetRouteAuthorizer(func(ownerID string, _ net.IP, register func() bool) bool {
		return ownerID == "alice" && register()
	})
	oldV4 := net.ParseIP(regTestTunIPv4).To4()
	newV4 := net.ParseIP("198.18.0.6").To4()
	oldV6 := net.ParseIP(regTestTunIPv6).To16()
	newV6 := net.ParseIP("2001:2::6").To16()
	var mu sync.RWMutex
	v4, v6 := oldV4, oldV6
	addrs := func() (net.IP, net.IP, net.IP) {
		mu.RLock()
		defer mu.RUnlock()
		return v4, v6, nil
	}
	stats := startRegClientWithOwner(ctx, t, srv.port, oldV4, oldV6, "alice", addrs)
	waitFor(t, 20*time.Second, func() bool {
		return srv.routeConnCount(oldV4) == 1 && srv.routeConnCount(oldV6) == 1
	}, "initial dual-stack registration")

	// Revoke only IPv4, leaving the same data connection alive for IPv6. No
	// reconnect can accidentally make this test pass without active re-registration.
	srv.hub.RevokeRoutes(ctx, "alice", oldV4)
	mu.Lock()
	v4 = newV4
	mu.Unlock()
	stats.RequestProbe()
	waitFor(t, 2*time.Second, func() bool { return srv.routeConnCount(newV4) == 1 }, "IPv4 hot-update registration")
	if srv.routeConnCount(oldV4) != 0 {
		t.Fatal("old IPv4 route returned after hot update")
	}

	srv.hub.RevokeRoutes(ctx, "alice", oldV6)
	mu.Lock()
	v6 = newV6
	mu.Unlock()
	stats.RequestProbe()
	waitFor(t, 2*time.Second, func() bool { return srv.routeConnCount(newV6) == 1 }, "IPv6 hot-update registration")
	if srv.routeConnCount(oldV6) != 0 {
		t.Fatal("old IPv6 route returned after hot update")
	}

	// A same-IP self-heal must also restore a route revoked by the server, even
	// though the local OS address never changed.
	srv.hub.RevokeRoutes(ctx, "alice", newV4)
	stats.RequestRouteRegistration()
	waitFor(t, 2*time.Second, func() bool { return srv.routeConnCount(newV4) == 1 }, "same-IP route reassertion")
}

func TestIntegration_HotUpdateRegistrationRetriesAfterQueueFull(t *testing.T) {
	ip := net.ParseIP(regTestTunIPv4).To4()
	device := &tunDevice{
		addrsFn:     func() (net.IP, net.IP, net.IP) { return ip, nil, nil },
		tunInbound:  make(chan *packet, 1),
		tunOutbound: make(chan *packet, 1),
	}
	transport := &clientTransport{dev: device, stats: &HeartbeatStats{}}
	blocker := newPacketFromPool(config.LargeBufferSize)
	blocker.length = 1
	device.tunInbound <- blocker
	if transport.registerCurrentRoutes(context.Background()) {
		t.Fatal("registration unexpectedly succeeded with a full data queue")
	}
	<-device.tunInbound
	if !transport.registerCurrentRoutes(context.Background()) {
		t.Fatal("registration did not recover after the data queue drained")
	}
	queued := <-device.tunInbound
	queued.release()
}

func TestIntegration_ControlConnectionDoesNotRequireOwnerIdentity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := NewRouter()
	hub.RequireRouteAuthorization()
	h := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	h.Start(ctx)
	peer := controlReplySession(t, h)
	request := controlReplyRequest(t, net.IPv4(198, 18, 0, 71).To4(), config.RouterIP)
	sendFramedPacket(peer, packetTypeControl, request)
	controlReplyExpect(t, peer, request)
}
