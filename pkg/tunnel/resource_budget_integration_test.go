package tunnel

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

type resourceTestPeer struct {
	ip          net.IP
	conn        *bufferedTCP
	peer        net.Conn
	gated       *floodWriteConn
	releaseOnce sync.Once
	readerDone  chan struct{}
}

func newResourceTestPeer(t *testing.T, ctx context.Context, hub *Router, ip net.IP, blocked bool) *resourceTestPeer {
	t.Helper()
	raw, peer := net.Pipe()
	fixture := &resourceTestPeer{ip: ip, peer: peer, readerDone: make(chan struct{})}
	if blocked {
		fixture.gated = &floodWriteConn{Conn: raw, entered: make(chan struct{}), release: make(chan struct{})}
		fixture.conn = newBufferedTCP(ctx, fixture.gated, func(conn *bufferedTCP) { hub.RemoveRoutesByConn(context.Background(), conn) })
	} else {
		fixture.conn = newBufferedTCP(ctx, raw, func(conn *bufferedTCP) { hub.RemoveRoutesByConn(context.Background(), conn) })
	}
	if !hub.AddRoute(ctx, ip, fixture.conn) {
		t.Fatal("register resource test peer")
	}
	return fixture
}

func (p *resourceTestPeer) release() {
	if p.gated == nil {
		return
	}
	p.releaseOnce.Do(func() {
		close(p.gated.release)
		go func() { _, _ = io.Copy(io.Discard, p.peer); close(p.readerDone) }()
	})
}

func (p *resourceTestPeer) close() {
	p.release()
	p.conn.Close()
	p.conn.waitRun()
	p.peer.Close()
	if p.gated != nil {
		<-p.readerDone
	}
}

func sendResourcePacket(h *gvisorTCPHandler, ctx context.Context, source, destination *resourceTestPeer) {
	ip := buildIPv4Packet(source.ip, destination.ip, make([]byte, 1500))
	packet := newPacketFromPool(tunReserve + len(ip))
	packet.setIP(ip)
	packet.setType(packetTypeToGvisor)
	if !h.dispatchServerDataPacket(ctx, source.conn, packet, nil, nil, nil) {
		panic("resource fixture connection terminated unexpectedly")
	}
}

func awaitResourceChargeZero(t *testing.T, account *resourceAccount) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for account.outstanding() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := account.outstanding(); got != 0 {
		t.Fatalf("account %q retained %d bytes", net.IP(account.key), got)
	}
}

func setupResourcePathHandler(t *testing.T, cfg resourceBudgetConfig) (context.Context, *Router, *gvisorTCPHandler, *resourceController) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	hub := NewRouter()
	controller := newResourceController(cfg, &hub.peers.drops)
	hub.peers.resources = controller
	handler := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	handler.Start(ctx)
	t.Cleanup(func() {
		cancel()
		handler.Close()
		hub.bridge.stop()
	})
	return ctx, hub, handler, controller
}

func TestResourceBudgetServerPathsIntegration(t *testing.T) {
	t.Run("framed-ingress-direct-route", func(t *testing.T) {
		ctx, hub, handler, controller := setupResourcePathHandler(t, defaultResourceBudgetConfig())
		sourceIP := net.IPv4(198, 18, 40, 1).To4()
		destinationIP := net.IPv4(198, 18, 40, 2).To4()
		destination := newResourceTestPeer(t, ctx, hub, destinationIP, true)
		defer destination.close()
		peer, raw := batchTCPPair(t, false)
		done := make(chan struct{})
		go func() { handler.Handle(ctx, raw); close(done) }()
		sendFramedPacket(peer, packetTypeToGvisor, buildIPv4Packet(sourceIP, destinationIP, make([]byte, 1500)))
		lifetimeAwait(t, destination.gated.entered, "direct-route write")
		account := controller.accountFor(string(sourceIP))
		if got := account.outstanding(); got != smallPacketBufferSize {
			t.Fatalf("ingress charge=%d, want %d", got, smallPacketBufferSize)
		}
		destination.release()
		awaitResourceChargeZero(t, account)
		awaitResourceChargeZero(t, controller.global)
		peer.Close()
		lifetimeAwait(t, done, "framed source cleanup")
	})

	t.Run("gvisor-output", func(t *testing.T) {
		ctx, _, handler, controller := setupResourcePathHandler(t, defaultResourceBudgetConfig())
		sourceIP := net.IPv4(198, 18, 41, 1).To4()
		peer, raw := batchTCPPair(t, false)
		gated := &floodWriteConn{Conn: raw, entered: make(chan struct{}), release: make(chan struct{})}
		done := make(chan struct{})
		go func() { handler.Handle(ctx, gated); close(done) }()
		sendFramedPacket(peer, packetTypeToGvisor, genEchoRequest(t, sourceIP.String(), config.RouterIP.String()))
		lifetimeAwait(t, gated.entered, "gVisor echo write")
		account := controller.accountFor(string(sourceIP))
		if got := account.outstanding(); got != smallPacketBufferSize {
			t.Fatalf("gVisor output charge=%d, want %d", got, smallPacketBufferSize)
		}
		close(gated.release)
		peer.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, reply, err := readDatagram(peer)
		if err != nil || len(reply) == 0 {
			t.Fatalf("read gVisor echo: bytes=%d err=%v", len(reply), err)
		}
		awaitResourceChargeZero(t, account)
		awaitResourceChargeZero(t, controller.global)
		peer.Close()
		lifetimeAwait(t, done, "gVisor source cleanup")
	})

	t.Run("server-tun-origin", func(t *testing.T) {
		ctx, hub, _, controller := setupResourcePathHandler(t, defaultResourceBudgetConfig())
		destinationIP := net.IPv4(198, 18, 42, 2).To4()
		destination := newResourceTestPeer(t, ctx, hub, destinationIP, true)
		defer destination.close()
		osTun, tunEnd := net.Pipe()
		dev := &tunDevice{tun: tunEnd, tunInbound: make(chan *packet, MaxSize), tunOutbound: make(chan *packet, MaxSize), errChan: make(chan error, 1)}
		transport := newServerTransport(dev, hub)
		dev.transport = transport
		deviceCtx, cancelDevice := context.WithCancel(ctx)
		var workers sync.WaitGroup
		workers.Add(2)
		go func() { defer workers.Done(); dev.readFromTun(deviceCtx) }()
		go func() { defer workers.Done(); transport.routeTun(deviceCtx) }()
		sourceIP := net.IPv4(10, 96, 0, 10).To4()
		if _, err := osTun.Write(buildIPv4Packet(sourceIP, destinationIP, make([]byte, 1500))); err != nil {
			t.Fatal(err)
		}
		lifetimeAwait(t, destination.gated.entered, "server-TUN route write")
		account := controller.accountFor(string(destinationIP))
		if got := account.outstanding(); got != uint64(config.LargeBufferSize) {
			t.Fatalf("server-TUN charge=%d, want %d", got, config.LargeBufferSize)
		}
		destination.release()
		awaitResourceChargeZero(t, account)
		cancelDevice()
		osTun.Close()
		tunEnd.Close()
		workers.Wait()
	})

	t.Run("control-outside-business-budget", func(t *testing.T) {
		cfg := resourceBudgetConfig{
			clientHigh: smallPacketBufferSize, clientLow: 0,
			globalHigh: smallPacketBufferSize, globalLow: 0,
			grace: config.KeepAliveTime * 3, enforce: true,
		}
		ctx, _, handler, controller := setupResourcePathHandler(t, cfg)
		sourceIP := net.IPv4(198, 18, 43, 1).To4()
		key := string(sourceIP)
		charged, reason := controller.reserve(ctx, key, smallPacketBufferSize)
		if reason != budgetDropNone {
			t.Fatal(reason)
		}
		if _, reason = controller.reserve(ctx, key, smallPacketBufferSize); reason != budgetDropClient {
			t.Fatalf("client did not enter shedding: %v", reason)
		}
		if _, reason = controller.reserve(ctx, string(net.IPv4(198, 18, 43, 2).To4()), smallPacketBufferSize); reason != budgetDropGlobal {
			t.Fatalf("global did not enter shedding: %v", reason)
		}
		peer, raw := batchTCPPair(t, false)
		done := make(chan struct{})
		go func() { handler.Handle(ctx, raw); close(done) }()
		sendFramedPacket(peer, packetTypeControl, nil)
		sendFramedPacket(peer, packetTypeControl, genEchoRequest(t, sourceIP.String(), config.RouterIP.String()))
		peer.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, reply, err := readDatagram(peer)
		if err != nil || len(reply) == 0 {
			t.Fatalf("control echo failed during business shedding: reply=%d err=%v", len(reply), err)
		}
		if got := controller.global.outstanding(); got != smallPacketBufferSize {
			t.Fatalf("control changed business charge to %d", got)
		}
		controller.refund(charged, smallPacketBufferSize)
		peer.Close()
		lifetimeAwait(t, done, "control cleanup")
	})
}
