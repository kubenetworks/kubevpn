package tunnel

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	framing "github.com/wencaiwulue/kubevpn/v2/pkg/internal/wire"
)

type plainFramedConn struct{ net.Conn }

func TestPacketReaderUsesWireSizeClasses(t *testing.T) {
	for _, tc := range []struct {
		name        string
		payloadSize int
		wantBuffer  int
		fallback    bool
	}{
		{name: "empty", payloadSize: 0, wantBuffer: testSmallBufferSize},
		{name: "mtu", payloadSize: 1500, wantBuffer: testSmallBufferSize},
		{name: "medium", payloadSize: 12000, wantBuffer: testMediumBufferSize},
		{name: "large", payloadSize: 65000, wantBuffer: config.LargeBufferSize},
		{name: "maximum wire payload", payloadSize: 1<<16 - 1, wantBuffer: config.LargeBufferSize + 1},
		{name: "ordinary conn fallback", payloadSize: 1500, wantBuffer: config.LargeBufferSize, fallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			raw, peer := net.Pipe()
			framed, _ := framing.NewConn(ctx, raw)
			defer framed.Close()
			defer peer.Close()
			var conn net.Conn = framed
			if tc.fallback {
				conn = plainFramedConn{Conn: framed}
			}
			payload := bytes.Repeat([]byte{0x5a}, tc.payloadSize)
			frame := make([]byte, framing.HeaderLen+len(payload))
			binary.BigEndian.PutUint16(frame, uint16(len(payload)))
			copy(frame[framing.HeaderLen:], payload)
			go func() { _, _ = peer.Write(frame) }()

			packet, err := (&packetReader{conn: conn}).read()
			if err != nil {
				t.Fatal(err)
			}
			defer packet.release()
			if len(packet.data) != tc.wantBuffer {
				t.Fatalf("buffer=%d, want %d", len(packet.data), tc.wantBuffer)
			}
			if packet.length != len(payload) || !bytes.Equal(packet.data[datagramHeaderLen:datagramHeaderLen+packet.length], payload) {
				t.Fatal("sized read changed payload or packet length")
			}
		})
	}
}

func BenchmarkPacketReaderReadMTU(b *testing.B) {
	for _, sized := range []bool{false, true} {
		name := "legacy"
		if sized {
			name = "sized"
		}
		b.Run(name, func(b *testing.B) {
			raw, peer := batchTCPPair(b, false)
			framed, _ := framing.NewConn(context.Background(), raw)
			var conn net.Conn = framed
			if !sized {
				conn = plainFramedConn{Conn: framed}
			}
			payload := bytes.Repeat([]byte{0x5a}, 1500)
			frame := make([]byte, framing.HeaderLen+len(payload))
			binary.BigEndian.PutUint16(frame, uint16(len(payload)))
			copy(frame[framing.HeaderLen:], payload)
			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				for {
					if _, err := peer.Write(frame); err != nil {
						return
					}
				}
			}()
			defer func() {
				_ = framed.Close()
				_ = peer.Close()
				<-writerDone
			}()
			reader := &packetReader{conn: conn}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				packet, err := reader.read()
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(len(packet.data)), "buffer_B")
				packet.release()
			}
		})
	}
}

func TestClientPacketReaderCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name  string
		empty bool
		kind  byte
	}{
		{name: "empty-datagram-then-tun", empty: true, kind: packetTypeToTUN},
		{name: "reserved-kind-falls-back-to-tun", kind: 0x7f},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			client, peer := net.Pipe()
			framed, _ := framing.NewConn(ctx, client)
			outbound := make(chan *packet, 1)
			slot := &connSlot{tunOutbound: outbound, stats: &HeartbeatStats{}}
			errs := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				(&connAttempt{connSlot: slot}).readGeneration(ctx, framed, errs, 0)
				close(done)
			}()
			defer func() {
				cancel()
				_ = framed.Close()
				_ = peer.Close()
				<-done
			}()
			if tc.empty {
				if _, err := peer.Write([]byte{0, 0}); err != nil {
					t.Fatal(err)
				}
			}
			ip := buildMinimalIPv4Packet()
			sendFramedPacket(peer, tc.kind, ip)
			select {
			case packet := <-outbound:
				if packet.kind() != tc.kind || !bytes.Equal(packet.ip(), ip) {
					t.Fatal("client fallback changed packet kind or IP payload")
				}
				packet.release()
			case err := <-errs:
				t.Fatalf("reader stopped after compatibility frame: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("reader did not forward packet after compatibility frame")
			}
		})
	}
}

func packetReaderServerSession(t *testing.T, h *gvisorTCPHandler) net.Conn {
	t.Helper()
	peer, raw := batchTCPPair(t, false)
	done := make(chan struct{})
	go func() { h.Handle(context.Background(), raw); close(done) }()
	t.Cleanup(func() {
		_ = peer.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("server handler did not stop")
		}
	})
	return peer
}

func TestServerDataConn_EmptyDatagramDoesNotEndStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := GvisorLocalTCPHandler(NewRouter()).(*gvisorTCPHandler)
	h.Start(ctx)
	peer := packetReaderServerSession(t, h)
	if _, err := peer.Write([]byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	request := controlReplyRequest(t, net.IPv4(198, 18, 0, 74).To4(), config.RouterIP)
	sendFramedPacket(peer, packetTypeToGvisor, request)
	controlReplyExpect(t, peer, request)
}

func TestControlConn_FirstHeartbeatUsesLegacyDeclaration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := NewRouter()
	h := GvisorLocalTCPHandler(hub).(*gvisorTCPHandler)
	h.Start(ctx)
	peer := packetReaderServerSession(t, h)
	ip := net.IPv4(198, 18, 0, 75).To4()
	request := controlReplyRequest(t, ip, config.RouterIP)
	// Released clients could place a heartbeat in the first control datagram.
	// It is consumed as the role declaration; the next heartbeat is answered.
	sendFramedPacket(peer, packetTypeControl, request)
	sendFramedPacket(peer, packetTypeControl, request)
	controlReplyExpect(t, peer, request)
	if hub.HasRoute(string(ip)) {
		t.Fatal("control connection was registered as a data route")
	}
}
