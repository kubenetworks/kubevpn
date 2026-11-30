package tunnel

import (
	"context"
	"encoding/binary"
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
	p := newPacketFromPool(tunReserve + 1)
	p.length = typePrefixLen + 1
	p.setType(packetTypeToGvisor)
	p.data[tunReserve] = marker
	p.dst = append(net.IP(nil), dst...)
	return p
}

func (e *dispatchIntegrationEnv) send(dst net.IP, marker byte) error {
	p := newDispatchTestPacket(dst, marker)
	select {
	case e.dev.tunInbound <- p:
		return nil
	case <-e.ctx.Done():
		p.release()
		return e.ctx.Err()
	}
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

func readDispatchTestFrame(conn net.Conn) (byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return 0, fmt.Errorf("read datagram header: %w", err)
	}
	n := int(binary.BigEndian.Uint16(header[:]))
	if n != typePrefixLen+1 {
		return 0, fmt.Errorf("unexpected datagram payload length %d", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return 0, fmt.Errorf("read datagram payload: %w", err)
	}
	if payload[0] != packetTypeToGvisor {
		return 0, fmt.Errorf("unexpected packet type %d", payload[0])
	}
	return payload[1], nil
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
