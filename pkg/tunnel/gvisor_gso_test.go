package tunnel

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/tunnel/internal/netstack"
)

// TestReadFromEndpoint_DropsOversizedPacket verifies the frame-boundary guard in
// readFromEndpointWriteToRoute: a packet too large to fit the [2 len][1 type][IP] frame is
// dropped (not truncated), and the following normal packet is routed via Router.
func TestReadFromEndpoint_DropsOversizedPacket(t *testing.T) {
	hub := NewRouter()

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	clientIP := net.IPv4(198, 18, 0, 5).To4()
	hub.AddRoute(context.Background(), clientIP, server)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := testTCPHandler(ctx, hub, netstack.NewStack)
	endpoint := channel.New(10, uint32(config.DefaultMTU), tcpip.GetRandMacAddr())
	go h.readFromEndpointWriteToRoute(ctx, endpoint, h.resources.accountFor(string(clientIP)))

	// Oversized: tunReserve + Size() > LargeBufferSize -> must be dropped.
	oversized := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(make([]byte, config.LargeBufferSize)),
	})
	normalIP := buildIPv4Packet(net.ParseIP("10.0.0.1"), clientIP, []byte("hello"))
	normal := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(normalIP),
	})
	normal.NetworkProtocolNumber = header.IPv4ProtocolNumber
	oversized.NetworkProtocolNumber = header.IPv4ProtocolNumber

	var pl stack.PacketBufferList
	pl.PushBack(oversized)
	pl.PushBack(normal)
	if _, err := endpoint.WritePackets(pl); err != nil {
		t.Fatalf("WritePackets: %v", err)
	}

	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	prefix, ip, err := readDatagram(client)
	if err != nil {
		t.Fatalf("readDatagram: %v", err)
	}
	if prefix != packetTypeToTUN {
		t.Errorf("prefix = %d, want %d", prefix, packetTypeToTUN)
	}
	if len(ip) != len(normalIP) {
		t.Errorf("forwarded IP = %d bytes, want the %d-byte normal packet (oversized should have been dropped)", len(ip), len(normalIP))
	}
}

func TestReadFromEndpointWriteToTun_DropsOversizedPacket(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := channel.New(2, uint32(config.DefaultMTU), tcpip.GetRandMacAddr())
	out := make(chan *packet, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		readFromEndpointWriteToTun(ctx, endpoint, out, datagramHeaderLen)
	}()
	defer func() {
		cancel()
		<-done
		endpoint.Close()
		drainPacketChan(out)
	}()

	oversized := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(make([]byte, config.LargeBufferSize)),
	})
	oversized.NetworkProtocolNumber = header.IPv4ProtocolNumber
	normalIP := buildIPv4Packet(net.ParseIP("10.0.0.1"), net.ParseIP("198.18.0.5"), []byte("hello"))
	normal := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(normalIP)})
	normal.NetworkProtocolNumber = header.IPv4ProtocolNumber
	var list stack.PacketBufferList
	list.PushBack(oversized)
	list.PushBack(normal)
	if _, err := endpoint.WritePackets(list); err != nil {
		t.Fatal(err)
	}

	select {
	case p := <-out:
		defer p.release()
		if p.length > 1<<16-1 {
			t.Fatalf("oversized packet escaped into the shared tunnel queue: payload=%d", p.length)
		}
		if !bytes.Equal(p.ip(), normalIP) {
			t.Fatal("the packet following an oversized packet was not forwarded intact")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the normal packet after an oversized packet")
	}
}

func TestCopyPacketToPoolCanonicalBufferLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ipSize  int
		wantPkt bool
	}{
		{name: "maximum canonical packet", ipSize: config.LargeBufferSize - tunReserve, wantPkt: true},
		{name: "one byte over canonical buffer", ipSize: config.LargeBufferSize - tunReserve + 1, wantPkt: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
				Payload: buffer.MakeWithData(make([]byte, tc.ipSize)),
			})
			packet := copyPacketToPool(pkt, packetTypeToTUN, datagramHeaderLen)
			if (packet != nil) != tc.wantPkt {
				t.Fatalf("copyPacketToPool returned packet=%v for IP size %d", packet != nil, tc.ipSize)
			}
			if packet != nil {
				defer packet.release()
				if packet.length != typePrefixLen+tc.ipSize {
					t.Fatalf("packet length=%d, want %d", packet.length, typePrefixLen+tc.ipSize)
				}
			}
		})
	}
}
