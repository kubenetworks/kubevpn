package tunnel

import (
	"context"
	"io"
	"net"
	"os"
	"runtime"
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
	if !h.dispatchServerDataPacket(ctx, source.conn, packet, nil, nil, nil, "") {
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
		if stack := handler.getOrCreateClientStack(string(sourceIP)); stack == nil || stack.account != account {
			t.Fatal("client stack did not retain its canonical budget account")
		}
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

func runResourceFloodCycle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	hub := NewRouter()
	cfg := resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 128 * 1024, globalLow: 96 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}
	controller := newResourceController(cfg, &hub.peers.drops)
	hub.peers.resources = controller
	handler := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	handler.Start(ctx)
	flooder := newResourceTestPeer(t, ctx, hub, net.IPv4(198, 18, 10, 1).To4(), false)
	floodSink := newResourceTestPeer(t, ctx, hub, net.IPv4(198, 18, 10, 2).To4(), true)
	normal := newResourceTestPeer(t, ctx, hub, net.IPv4(198, 18, 10, 3).To4(), false)
	normalSink := newResourceTestPeer(t, ctx, hub, net.IPv4(198, 18, 10, 4).To4(), false)
	floodAccount := controller.accountFor(string(flooder.ip))
	defer func() {
		floodSink.close()
		normalSink.close()
		normal.close()
		flooder.close()
		cancel()
		handler.Close()
		hub.bridge.stop()
		for _, account := range []*resourceAccount{floodAccount, controller.global} {
			if got := account.outstanding(); got != 0 {
				t.Errorf("final charge key=%q bytes=%d", account.key, got)
			}
		}
	}()
	for i := 0; i < 20; i++ {
		sendResourcePacket(handler, ctx, flooder, floodSink)
	}
	if got := floodAccount.outstanding(); got != cfg.clientHigh {
		t.Fatalf("flood outstanding=%d, want client high=%d", got, cfg.clientHigh)
	}
	if got := controller.global.outstanding(); got > cfg.globalHigh {
		t.Fatalf("global outstanding=%d exceeds high=%d", got, cfg.globalHigh)
	}
	if controller.global.state.Load()&accountShedding != 0 {
		t.Fatal("one flooder triggered global shedding")
	}
	sendResourcePacket(handler, ctx, normal, normalSink)
	normalSink.peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err := readDatagram(normalSink.peer)
	if err != nil {
		t.Fatalf("normal client blocked by flooder: %v", err)
	}
	floodSink.release()
	awaitResourceChargeZero(t, floodAccount)
	controller.drops.mu.Lock()
	before := controller.drops.counts[dropBudgetClient]
	controller.drops.mu.Unlock()
	sendResourcePacket(handler, ctx, flooder, floodSink)
	controller.drops.mu.Lock()
	after := controller.drops.counts[dropBudgetClient]
	controller.drops.mu.Unlock()
	if after != before {
		t.Fatal("client did not resume admission at low water")
	}
	awaitResourceChargeZero(t, floodAccount)
}

func TestResourceBudgetMultiClientFloodIsolationIntegration(t *testing.T) {
	runResourceFloodCycle(t)
}

func assertResourceControlEcho(t *testing.T, ctx context.Context, handler *gvisorTCPHandler, ip net.IP) {
	t.Helper()
	peer, raw := batchTCPPair(t, false)
	done := make(chan struct{})
	go func() { handler.Handle(ctx, raw); close(done) }()
	sendFramedPacket(peer, packetTypeControl, nil)
	sendFramedPacket(peer, packetTypeControl, genEchoRequest(t, ip.String(), config.RouterIP.String()))
	peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, reply, err := readDatagram(peer)
	if err != nil || len(reply) == 0 {
		t.Fatalf("control echo failed during business shedding: reply=%d err=%v", len(reply), err)
	}
	peer.Close()
	lifetimeAwait(t, done, "control connection cleanup")
}

func TestResourceBudgetAggregateOverloadRecoveryIntegration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hub := NewRouter()
	cfg := resourceBudgetConfig{
		clientHigh: 64 * 1024, clientLow: 32 * 1024,
		globalHigh: 96 * 1024, globalLow: 48 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}
	controller := newResourceController(cfg, &hub.peers.drops)
	hub.peers.resources = controller
	handler := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	handler.Start(ctx)
	sources := make([]*resourceTestPeer, 3)
	sinks := make([]*resourceTestPeer, 3)
	accounts := make([]*resourceAccount, 3)
	for i := 0; i < 3; i++ {
		sources[i] = newResourceTestPeer(t, ctx, hub, net.IPv4(198, 18, 20, byte(2*i+1)).To4(), false)
		sinks[i] = newResourceTestPeer(t, ctx, hub, net.IPv4(198, 18, 20, byte(2*i+2)).To4(), true)
		accounts[i] = controller.accountFor(string(sources[i].ip))
	}
	defer func() {
		for i := 2; i >= 0; i-- {
			sinks[i].close()
			sources[i].close()
		}
		cancel()
		handler.Close()
		hub.bridge.stop()
		if got := controller.global.outstanding(); got != 0 {
			t.Errorf("global final charge=%d", got)
		}
	}()
	for i := 0; i < 3; i++ {
		for packet := 0; packet < 16; packet++ {
			sendResourcePacket(handler, ctx, sources[i], sinks[i])
		}
		if accounts[i].outstanding() > cfg.clientHigh {
			t.Fatalf("client %d exceeded individual high: %d", i, accounts[i].outstanding())
		}
	}
	if got := controller.global.outstanding(); got != cfg.globalHigh {
		t.Fatalf("global outstanding=%d, want high=%d", got, cfg.globalHigh)
	}
	if controller.global.state.Load()&accountShedding == 0 {
		t.Fatal("aggregate overload did not enter global shedding")
	}
	assertResourceControlEcho(t, ctx, handler, sources[0].ip)
	for _, sink := range sinks {
		sink.release()
	}
	awaitResourceChargeZero(t, controller.global)
	controller.drops.mu.Lock()
	before := controller.drops.counts[dropBudgetGlobal]
	controller.drops.mu.Unlock()
	sendResourcePacket(handler, ctx, sources[0], sinks[0])
	controller.drops.mu.Lock()
	after := controller.drops.counts[dropBudgetGlobal]
	controller.drops.mu.Unlock()
	if after != before {
		t.Fatal("global admission did not recover at low water")
	}
	awaitResourceChargeZero(t, controller.global)
}

func TestResourceBudgetReconnectRetainsAccountIntegration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hub := NewRouter()
	cfg := resourceBudgetConfig{
		clientHigh: 16 * 1024, clientLow: 8 * 1024,
		globalHigh: 128 * 1024, globalLow: 96 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}
	controller := newResourceController(cfg, &hub.peers.drops)
	scheduler := &lifetimeScheduler{timers: make(chan *lifetimeTimer, 8)}
	controller.afterFunc = scheduler.after
	hub.peers.resources = controller
	handler := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	handler.Start(ctx)
	ip := net.IPv4(198, 18, 30, 1).To4()
	sinkIP := net.IPv4(198, 18, 30, 2).To4()
	original := newResourceTestPeer(t, ctx, hub, ip, false)
	sink := newResourceTestPeer(t, ctx, hub, sinkIP, true)
	account := controller.accountFor(string(ip))
	defer func() {
		sink.close()
		original.close()
		cancel()
		handler.Close()
		hub.bridge.stop()
		if got := controller.global.outstanding(); got != 0 {
			t.Errorf("global final charge=%d", got)
		}
	}()
	for i := 0; i < 20; i++ {
		sendResourcePacket(handler, ctx, original, sink)
	}
	hub.RemoveRoutesByConn(ctx, original.conn)
	stale := scheduler.next(t)
	reconnect := newResourceTestPeer(t, ctx, hub, ip, false)
	defer reconnect.close()
	if got := controller.accountFor(string(ip)); got != account {
		t.Fatal("same-IP reconnect created a second account")
	}
	if account.state.Load()&accountShedding == 0 || account.outstanding() != cfg.clientHigh {
		t.Fatal("reconnect reset shedding or outstanding bytes")
	}
	stale.fn()
	if current, ok := controller.accounts.Load(string(ip)); !ok || current != account {
		t.Fatal("stale timer removed reconnected account")
	}
	sendResourcePacket(handler, ctx, reconnect, sink)
	if account.outstanding() != cfg.clientHigh {
		t.Fatal("shedding reconnect admitted new business data")
	}
	hub.RemoveRoutesByConn(ctx, reconnect.conn)
	current := scheduler.next(t)
	sink.release()
	awaitResourceChargeZero(t, account)
	if _, ok := controller.accounts.Load(string(ip)); !ok {
		t.Fatal("zero-charge refund bypassed current grace timer")
	}
	current.fn()
	if _, ok := controller.accounts.Load(string(ip)); ok {
		t.Fatal("current grace timer did not reclaim zero-charge account")
	}
}

func TestDefaultResourceBudgetEnforcesMeasuredStaticLimits(t *testing.T) {
	cfg := defaultResourceBudgetConfig()
	if !cfg.enforce {
		t.Fatal("production resource budgets must enforce static limits")
	}
	if cfg.clientHigh != 16<<20 || cfg.clientLow != 12<<20 ||
		cfg.globalHigh != 128<<20 || cfg.globalLow != 96<<20 {
		t.Fatalf("unexpected production budgets: %+v", cfg)
	}
	if cfg.clientHigh >= cfg.globalHigh || cfg.clientLow >= cfg.clientHigh || cfg.globalLow >= cfg.globalHigh {
		t.Fatalf("invalid hysteresis or client/global relationship: %+v", cfg)
	}
}

func TestResourceBudgetMemoryPlateauIntegration(t *testing.T) {
	if os.Getenv(resourceProfileEnable) == "" {
		t.Skip("set KUBEVPN_RESOURCE_PROFILE=1 for repeated resource stress")
	}
	runtime.GC()
	var initial runtime.MemStats
	runtime.ReadMemStats(&initial)
	initialGoroutines := runtime.NumGoroutine()
	previousHeap := initial.HeapInuse
	previousGoroutines := initialGoroutines
	monotonicHeap, monotonicGoroutines := true, true
	for cycle := 0; cycle < 5; cycle++ {
		runResourceFloodCycle(t)
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		goroutines := runtime.NumGoroutine()
		t.Logf("cycle=%d heap_inuse=%d goroutines=%d", cycle+1, stats.HeapInuse, goroutines)
		if cycle > 0 {
			monotonicHeap = monotonicHeap && stats.HeapInuse > previousHeap
			monotonicGoroutines = monotonicGoroutines && goroutines > previousGoroutines
		}
		previousHeap, previousGoroutines = stats.HeapInuse, goroutines
	}
	if monotonicHeap && previousHeap > initial.HeapInuse {
		t.Fatalf("heap increased at every cooldown: initial=%d final=%d", initial.HeapInuse, previousHeap)
	}
	if monotonicGoroutines && previousGoroutines > initialGoroutines {
		t.Fatalf("goroutines increased at every cooldown: initial=%d final=%d", initialGoroutines, previousGoroutines)
	}
}
