package tunnel

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

func waitForRouteAbsence(t *testing.T, hub *Router, ip string) {
	t.Helper()
	parsed := net.ParseIP(ip)
	key := string(parsed.To16())
	if parsed.To4() != nil {
		key = string(parsed.To4())
	}
	deadline := time.Now().Add(3 * time.Second)
	for hub.HasRoute(key) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.HasRoute(key) {
		t.Fatalf("route for %s still present after disconnect", ip)
	}
}

func assertLiveTCPSYNACK(t *testing.T, packets <-chan []byte, src, dst string) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case response := <-packets:
			responseSrc, responseDst, protocol, err := netutil.ParseIPFast(response)
			if err != nil || protocol != 6 || !responseSrc.Equal(net.ParseIP(src)) || !responseDst.Equal(net.ParseIP(dst)) {
				continue
			}
			headerLen := 40
			if netutil.IsIPv4(response) {
				headerLen = int(response[0]&0x0f) * 4
			}
			if len(response) < headerLen+20 {
				t.Fatal("short TCP response from live peer")
			}
			flags := response[headerLen+13]
			if flags&0x12 != 0x12 {
				t.Fatalf("live peer TCP flags=%#x, want SYN+ACK", flags)
			}
			return
		case <-timer.C:
			t.Fatalf("no SYN-ACK from live peer %s", src)
		}
	}
}

func TestMissingRoutePeerOfflineReconnectIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server := newInterClientServer(ctx, t)
	a := startPipeClientWithOptions(ctx, t, server.port, "198.18.0.2", pipeClientOptions{})
	registerRoute(t, a.os, "198.18.0.2")
	assertRegistrationEcho(t, a.replies, "198.18.0.2")

	b := startPipeClientWithOptions(ctx, t, server.port, "198.18.0.3", pipeClientOptions{})
	registerRoute(t, b.os, "198.18.0.3")
	assertRegistrationEcho(t, b.replies, "198.18.0.3")
	waitForRoutes(t, server.hub, "198.18.0.2", "198.18.0.3")
	drainPipePackets(a.packets)

	if _, err := a.os.Write(genEchoRequest(t, "198.18.0.2", "198.18.0.3")); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-a.replies:
		src, dst, _, err := netutil.ParseIPFast(response)
		if err != nil || !src.Equal(net.ParseIP("198.18.0.3")) || !dst.Equal(net.ParseIP("198.18.0.2")) {
			t.Fatalf("live peer response src=%s dst=%s err=%v", src, dst, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("live peer did not answer")
	}
	if _, err := a.os.Write(buildMissingRouteTCP(t, "198.18.0.2", "198.18.0.3")); err != nil {
		t.Fatal(err)
	}
	assertLiveTCPSYNACK(t, a.packets, "198.18.0.3", "198.18.0.2")

	b.cancel()
	b.device.Close()
	waitForRouteAbsence(t, server.hub, "198.18.0.3")
	drainPipePackets(a.packets)
	offlinePing := genEchoRequest(t, "198.18.0.2", "198.18.0.3")
	if _, err := a.os.Write(offlinePing); err != nil {
		t.Fatal(err)
	}
	assertGatewayUnreachable(t, a.packets, offlinePing, config.RouterIP.String())
	offlineTCP := buildMissingRouteTCP(t, "198.18.0.2", "198.18.0.3")
	if _, err := a.os.Write(offlineTCP); err != nil {
		t.Fatal(err)
	}
	assertGatewayUnreachable(t, a.packets, offlineTCP, config.RouterIP.String())

	reconnected := startPipeClientWithOptions(ctx, t, server.port, "198.18.0.3", pipeClientOptions{})
	registerRoute(t, reconnected.os, "198.18.0.3")
	assertRegistrationEcho(t, reconnected.replies, "198.18.0.3")
	waitForRoutes(t, server.hub, "198.18.0.3")
	drainPipePackets(a.packets)
	if _, err := a.os.Write(genEchoRequest(t, "198.18.0.2", "198.18.0.3")); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-a.replies:
		src, _, _, err := netutil.ParseIPFast(response)
		if err != nil || !src.Equal(net.ParseIP("198.18.0.3")) {
			t.Fatalf("reconnected peer response src=%s err=%v", src, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconnected peer did not resume answering")
	}
	if _, err := a.os.Write(buildMissingRouteTCP(t, "198.18.0.2", "198.18.0.3")); err != nil {
		t.Fatal(err)
	}
	assertLiveTCPSYNACK(t, a.packets, "198.18.0.3", "198.18.0.2")

	a.cancel()
	a.device.Close()
	reconnected.cancel()
	reconnected.device.Close()
	cancel()
	if err := server.hub.peers.Close(); err != nil {
		t.Fatal(err)
	}
	if got := server.hub.peers.resources.global.outstanding(); got != 0 {
		t.Fatalf("global outstanding=%d after final drain", got)
	}
}

func dispatchMissingRoutePacket(t *testing.T, handler *gvisorTCPHandler, conn net.Conn, src, dst string) {
	t.Helper()
	raw := genEchoRequest(t, src, dst)
	p := newPacketFromPool(tunReserve + len(raw))
	p.setType(packetTypeToGvisor)
	p.setIP(raw)
	if !handler.dispatchServerDataPacket(context.Background(), conn, p, nil, nil, nil) {
		t.Fatal("missing-route response terminated the data connection")
	}
}

func TestMissingRouteResponderSharedLimitAndEligibility(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := NewRouter()
	handlerA := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	handlerB := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	hub.peers.Start(ctx)
	defer hub.peers.Close()

	var calls atomic.Int32
	hub.peers.missingRoutes.allow = func() bool { return calls.Add(1) <= 2 }
	connA := newRecordingConn("127.0.0.1:41001")
	connB := newRecordingConn("127.0.0.1:41002")
	for i := 0; i < 3; i++ {
		dispatchMissingRoutePacket(t, handlerA, connA, "198.18.0.10", "198.18.0.100")
		dispatchMissingRoutePacket(t, handlerB, connB, "198.18.0.11", "198.18.0.101")
	}
	if got := len(connA.written) + len(connB.written); got != 2 {
		t.Fatalf("shared responder wrote %d responses, want 2", got)
	}
	if got := calls.Load(); got != 6 {
		t.Fatalf("limiter calls=%d, want 6", got)
	}
	hub.peers.drops.mu.Lock()
	drops := hub.peers.drops.counts[dropRouteMissing]
	hub.peers.drops.mu.Unlock()
	if drops != 6 {
		t.Fatalf("route_missing=%d, want 6", drops)
	}

	// ICMP errors and non-VPN sources remain drop-only and do not consume tokens.
	before := calls.Load()
	icmpError := genEchoRequest(t, "198.18.0.10", "198.18.0.100")
	icmpError[20] = 3 // ICMPv4 destination unreachable, not an echo request.
	for _, raw := range [][]byte{
		icmpError,
		buildIPv4Packet(net.ParseIP("10.42.0.8"), net.ParseIP("198.18.0.100"), make([]byte, 8)),
	} {
		p := newPacketFromPool(tunReserve + len(raw))
		p.setType(packetTypeToGvisor)
		p.setIP(raw)
		response, err := hub.peers.missingRoutes.prepare(context.Background(), p.ip())
		if err != nil || response != nil {
			t.Fatalf("ineligible response=%v err=%v", response, err)
		}
		p.release()
	}
	if got := calls.Load(); got != before {
		t.Fatalf("ineligible input consumed limiter tokens: before=%d after=%d", before, got)
	}

	// The real gateway retains its historical non-ICMP drop behavior and never
	// consumes the missing-peer response budget.
	gatewayConn := newRecordingConn("127.0.0.1:41004")
	gatewayRaw := buildMissingRouteTCP(t, "198.18.0.14", config.RouterIP.String())
	gatewayPacket := newPacketFromPool(tunReserve + len(gatewayRaw))
	gatewayPacket.setType(packetTypeToGvisor)
	gatewayPacket.setIP(gatewayRaw)
	if !handlerA.dispatchServerDataPacket(context.Background(), gatewayConn, gatewayPacket, nil, nil, nil) {
		t.Fatal("gateway non-ICMP drop terminated the data connection")
	}
	if got := len(gatewayConn.written); got != 0 {
		t.Fatalf("gateway non-ICMP packet produced %d responses", got)
	}
	if got := calls.Load(); got != before {
		t.Fatalf("gateway packet consumed limiter tokens: before=%d after=%d", before, got)
	}
}

func TestMissingRouteResponseWriteFailureAndDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hub := NewRouter()
	handler := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	hub.peers.Start(ctx)

	failed := newRecordingConn("127.0.0.1:41003")
	failed.fail.Store(true)
	dispatchMissingRoutePacket(t, handler, failed, "198.18.0.12", "198.18.0.100")

	raw, peer := net.Pipe()
	writer := newBufferedTCP(ctx, raw, nil)
	dispatchMissingRoutePacket(t, handler, writer, "198.18.0.13", "198.18.0.100")
	_ = writer.Close()
	writer.waitRun()
	_ = peer.Close()

	accounts := []*resourceAccount{
		hub.peers.resources.accountFor(string(net.IPv4(198, 18, 0, 12).To4())),
		hub.peers.resources.accountFor(string(net.IPv4(198, 18, 0, 13).To4())),
	}
	cancel()
	_ = hub.peers.Close()
	for _, account := range accounts {
		if got := account.outstanding(); got != 0 {
			t.Errorf("account %q retained %d bytes", net.IP(account.key), got)
		}
	}
	if got := hub.peers.resources.global.outstanding(); got != 0 {
		t.Fatalf("global outstanding=%d after final drain", got)
	}
}

func TestMissingRoutePrepareCancellationAndShortPackets(t *testing.T) {
	responder := newMissingRouteResponder()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw := genEchoRequest(t, "198.18.0.20", "198.18.0.100")
	response, err := responder.prepare(ctx, raw)
	if err != nil || response != nil {
		t.Fatalf("canceled prepare response=%v err=%v", response, err)
	}

	for _, original := range [][]byte{
		{},
		{0x45, 0, 0, 20},
		{0x60, 0, 0, 0},
	} {
		response, err = responder.prepare(context.Background(), original)
		if err != nil || response != nil {
			t.Fatalf("short packet %x response=%v err=%v", original, response, err)
		}
	}

	fragment := buildMissingRouteTCP(t, "198.18.0.20", "198.18.0.100")
	fragment[7] = 1 // Nonzero IPv4 fragment offset: not a first fragment.
	response, err = responder.prepare(context.Background(), fragment)
	if err != nil || response != nil {
		t.Fatalf("non-first fragment response=%v err=%v", response, err)
	}
	extended := buildMissingRouteTCP(t, "2001:2::20", "2001:2::100")
	extended[6] = 0 // Unparsed hop-by-hop extension chain: drop-only.
	response, err = responder.prepare(context.Background(), extended)
	if err != nil || response != nil {
		t.Fatalf("IPv6 extension response=%v err=%v", response, err)
	}

	large := buildMissingRouteUDP(t, "2001:2::20", "2001:2::100")
	large = append(large, make([]byte, 1400)...)
	// Restore the IPv6 payload length after extending the test packet.
	large[4] = byte((len(large) - 40) >> 8)
	large[5] = byte(len(large) - 40)
	response, err = responder.prepare(context.Background(), large)
	if err != nil || response == nil {
		t.Fatalf("large IPv6 response=%v err=%v", response, err)
	}
	if got := len(response.ip()); got != ipv6MinimumMTU {
		t.Fatalf("IPv6 error length=%d, want %d", got, ipv6MinimumMTU)
	}
	response.release()
}
