package tunnel

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type dispatchIntegrationEnv struct {
	ctx       context.Context
	cancel    context.CancelFunc
	hub       *Router
	dev       *tunDevice
	transport *serverTransport
	routeDone chan struct{}
	closers   []io.Closer
	producers sync.WaitGroup
}

func newDispatchIntegrationEnv(t *testing.T) *dispatchIntegrationEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dev := &tunDevice{tunInbound: make(chan *packet, MaxSize)}
	e := &dispatchIntegrationEnv{
		ctx:       ctx,
		cancel:    cancel,
		hub:       NewRouter(),
		dev:       dev,
		routeDone: make(chan struct{}),
	}
	e.transport = newServerTransport(dev, e.hub)
	go func() {
		defer close(e.routeDone)
		e.transport.routeTun(ctx)
	}()
	t.Cleanup(func() { e.close(t) })
	return e
}

func (e *dispatchIntegrationEnv) close(t *testing.T) {
	e.cancel()
	for _, closer := range e.closers {
		_ = closer.Close()
	}
	e.producers.Wait()
	select {
	case <-e.routeDone:
	case <-time.After(3 * time.Second):
		t.Errorf("routeTun did not stop and join its dispatchers")
	}
}

func (e *dispatchIntegrationEnv) addClient(t *testing.T, ip net.IP) (*bufferedTCP, net.Conn) {
	t.Helper()
	server, peer := net.Pipe()
	conn := newBufferedTCP(e.ctx, server, func(c *bufferedTCP) {
		e.hub.RemoveRoutesByConn(context.WithoutCancel(e.ctx), c)
	})
	e.closers = append(e.closers, peer, conn)
	if !e.hub.AddRoute(e.ctx, ip, conn) {
		t.Fatalf("register client route for %s", ip)
	}
	return conn, peer
}

func newDispatchTestPacket(dst net.IP, marker byte) *packet {
	return newDispatchTestPacketSize(dst, marker, 1)
}

func newDispatchTestPacketSize(dst net.IP, marker byte, size int) *packet {
	p := newPacketFromPool(tunReserve + size)
	p.length = typePrefixLen + size
	p.setType(packetTypeToGvisor)
	for i := 0; i < size; i++ {
		p.data[tunReserve+i] = marker
	}
	p.dst = append(net.IP(nil), dst...)
	return p
}

func (e *dispatchIntegrationEnv) sendPacket(p *packet) error {
	select {
	case e.dev.tunInbound <- p:
		return nil
	case <-e.ctx.Done():
		p.release()
		return e.ctx.Err()
	}
}

func (e *dispatchIntegrationEnv) send(dst net.IP, marker byte) error {
	return e.sendPacket(newDispatchTestPacket(dst, marker))
}

func (e *dispatchIntegrationEnv) startSaturation(dst net.IP) <-chan error {
	result := make(chan error, 1)
	e.producers.Add(1)
	go func() {
		defer e.producers.Done()
		defer close(result)
		// Exceed the socket queue, dispatcher queue, and shared tunInbound queue.
		// On the old implementation the producer remains blocked behind the slow peer.
		for i := 0; i < 2*MaxSize+32+16; i++ {
			if err := e.send(dst, byte(i)); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	return result
}

func readDispatchTestPayload(conn net.Conn) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return nil, fmt.Errorf("read datagram header: %w", err)
	}
	n := int(binary.BigEndian.Uint16(header[:]))
	if n < typePrefixLen {
		return nil, fmt.Errorf("invalid datagram payload length %d", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return nil, fmt.Errorf("read datagram payload: %w", err)
	}
	if payload[0] != packetTypeToGvisor {
		return nil, fmt.Errorf("unexpected packet type %d", payload[0])
	}
	return payload[typePrefixLen:], nil
}

func readDispatchTestFrame(conn net.Conn) (byte, error) {
	payload, err := readDispatchTestPayload(conn)
	if err != nil {
		return 0, err
	}
	if len(payload) != 1 {
		return 0, fmt.Errorf("unexpected datagram payload length %d", len(payload))
	}
	return payload[0], nil
}

func readDispatchTestMarker(t *testing.T, conn net.Conn) byte {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	marker, err := readDispatchTestFrame(conn)
	if err != nil {
		t.Fatalf("read routed frame: %v", err)
	}
	return marker
}

func TestIntegration_ServerTUNSlowClientDoesNotBlockPeer(t *testing.T) {
	e := newDispatchIntegrationEnv(t)
	aIP := net.IPv4(198, 18, 0, 11).To4()
	bIP := net.IPv4(198, 18, 0, 12).To4()
	_, aPeer := e.addClient(t, aIP)
	_, bPeer := e.addClient(t, bIP)

	// Establish both routes before stopping B's reader.
	if err := e.send(aIP, 0x10); err != nil {
		t.Fatalf("prime A: %v", err)
	}
	if got := readDispatchTestMarker(t, aPeer); got != 0x10 {
		t.Fatalf("A prime marker = %#x", got)
	}
	if err := e.send(bIP, 0x20); err != nil {
		t.Fatalf("prime B: %v", err)
	}
	if got := readDispatchTestMarker(t, bPeer); got != 0x20 {
		t.Fatalf("B prime marker = %#x", got)
	}

	// B's next socket write blocks because bPeer is no longer read.
	producer := e.startSaturation(bIP)
	select {
	case err := <-producer:
		if err != nil {
			t.Fatalf("saturate B: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow-client producer is still blocked at shared routeTun")
	}

	// A must continue through the same routeTun while B remains wedged.
	for _, marker := range []byte{0x41, 0x42, 0x43} {
		if err := e.send(aIP, marker); err != nil {
			t.Fatalf("send isolated A packet: %v", err)
		}
		if got := readDispatchTestMarker(t, aPeer); got != marker {
			t.Fatalf("A marker = %#x, want %#x", got, marker)
		}
	}
}

func dispatcherDropCount(dev *tunDevice, reason int) uint64 {
	dev.drops.mu.Lock()
	defer dev.drops.mu.Unlock()
	return dev.drops.counts[reason]
}

func TestClientDispatcherFullQueueAndCancelDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ip := net.IPv4(198, 18, 0, 21).To4()
	d := newClientDispatcher(ctx, string(ip), nil, &datapathDrops{})
	first := newDispatchTestPacket(ip, 0x51)
	second := newDispatchTestPacket(ip, 0x52)
	queued := make([]*packet, 0, clientDispatchQueueSize)

	for i := 0; i < clientDispatchQueueSize; i++ {
		p := newDispatchTestPacket(ip, byte(i))
		if err := d.enqueue(p); err != nil {
			t.Fatalf("enqueue packet %d: %v", i, err)
		}
		// Retain the caller reference until after final drain so the test can
		// safely verify that the dispatcher released its own reference.
		queued = append(queued, p)
		if got := p.refs.Load(); got != 1 {
			t.Fatalf("queued packet %d has %d extra references", i, got)
		}
	}
	if err := d.enqueue(first); !errors.Is(err, errClientDispatchQueueFull) {
		t.Fatalf("full queue error = %v", err)
	}
	if got := first.refs.Load(); got != 0 {
		t.Fatalf("rejected packet acquired %d extra references", got)
	}
	if err := d.enqueue(second); !errors.Is(err, errClientDispatchQueueFull) {
		t.Fatalf("second full queue error = %v", err)
	}

	// Start the worker only after cancellation so no writer is needed and the
	// queued packets must take the final-drain path.
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.run()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher final drain did not finish")
	}
	for i, p := range queued {
		if got := p.refs.Load(); got != 0 {
			t.Fatalf("drained packet %d retained %d dispatcher references", i, got)
		}
		p.release()
	}
	first.release()
	second.release()
}

func TestRouteWriterDispatchFromTUNNoRoute(t *testing.T) {
	hub := NewRouter()
	dev := &tunDevice{}
	ip := net.IPv4(198, 18, 0, 22).To4()
	p := newDispatchTestPacket(ip, 0x61)
	err := hub.writer.dispatchFromTUN(context.Background(), string(ip), p, &dev.drops)
	if !errors.Is(err, errNoRoute) {
		t.Fatalf("no-route dispatch error = %v", err)
	}
	if got := p.refs.Load(); got != 0 {
		t.Fatalf("no-route packet acquired %d extra references", got)
	}
	hub.mu.Lock()
	routeCount := len(hub.routes)
	hub.mu.Unlock()
	if routeCount != 0 {
		t.Fatalf("no-route dispatch created %d routes", routeCount)
	}
	p.release()
}

func TestIntegration_ServerTUNDispatcherReconnect(t *testing.T) {
	e := newDispatchIntegrationEnv(t)
	ip := net.IPv4(198, 18, 0, 23).To4()
	oldConn, oldPeer := e.addClient(t, ip)
	producer := e.startSaturation(ip)
	select {
	case err := <-producer:
		if err != nil {
			t.Fatalf("saturate old client: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old client saturation remained blocked")
	}
	if got := dispatcherDropCount(e.dev, dropDispatchQueueFull); got == 0 {
		t.Fatal("expected queue-full drops attributed to the overloaded destination")
	}

	// Remove and immediately replace the route without waiting for the old worker.
	e.hub.RemoveRoutesByConn(context.WithoutCancel(e.ctx), oldConn)
	_ = oldConn.Close()
	_ = oldPeer.Close()
	_, newPeer := e.addClient(t, ip)
	// Packets already queued before removal may legitimately be delivered on the
	// replacement route. Identify the new packet by its distinct payload length.
	want := []byte{0x7e, 0x7e, 0x7e, 0x7e}
	deadline := time.Now().Add(3 * time.Second)
	found := false
	for time.Now().Before(deadline) && !found {
		if err := e.sendPacket(newDispatchTestPacketSize(ip, 0x7e, len(want))); err != nil {
			t.Fatalf("send after same-IP reconnect: %v", err)
		}
		if err := newPeer.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
			t.Fatalf("set replacement read deadline: %v", err)
		}
		for time.Now().Before(deadline) && !found {
			payload, err := readDispatchTestPayload(newPeer)
			if err != nil {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() {
					break
				}
				t.Fatalf("read replacement route: %v", err)
			}
			if bytes.Equal(payload, want) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("replacement route did not receive the new packet")
	}
	if !e.hub.HasRoute(string(ip)) {
		t.Fatal("old dispatcher removed the replacement route")
	}
}

func TestIntegration_ServerTUNDispatcherShutdownWithQueuedClients(t *testing.T) {
	e := newDispatchIntegrationEnv(t)
	aIP := net.IPv4(198, 18, 0, 24).To4()
	bIP := net.IPv4(198, 18, 0, 25).To4()
	_, _ = e.addClient(t, aIP)
	_, _ = e.addClient(t, bIP)
	aProducer := e.startSaturation(aIP)
	bProducer := e.startSaturation(bIP)
	for _, producer := range []<-chan error{aProducer, bProducer} {
		select {
		case err := <-producer:
			if err != nil {
				t.Fatalf("saturate client before shutdown: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("client saturation remained blocked before shutdown")
		}
	}

	e.cancel()
	select {
	case <-e.routeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("routeTun did not join multiple blocked dispatchers")
	}
	e.producers.Wait()
}
