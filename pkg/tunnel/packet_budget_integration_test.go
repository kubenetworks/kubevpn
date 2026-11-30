package tunnel

import (
	"context"
	"net"
	"testing"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestPacketBudgetSharedReferenceAndBufferedDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := NewRouter()
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: 64 * 1024, clientLow: 32 * 1024,
		globalHigh: 128 * 1024, globalLow: 96 * 1024,
		grace: config.KeepAliveTime * 3, enforce: true,
	}, nil)
	defer controller.close()
	raw, peer := net.Pipe()
	peerErr := make(chan error, 1)
	go func() { _, _, err := readDatagram(peer); peerErr <- err }()
	defer peer.Close()
	gated := &floodWriteConn{Conn: raw, entered: make(chan struct{}), release: make(chan struct{})}
	writer := newBufferedTCP(ctx, gated, nil)
	ip := net.IPv4(198, 18, 0, 8).To4()
	if !hub.AddRoute(ctx, ip, writer) {
		t.Fatal("route registration failed")
	}
	packet := newPacketFromPool(1500)
	packet.length = 1500
	packet.dst = ip
	if reason := controller.admitPacket(ctx, packet, string(ip)); reason != budgetDropNone {
		t.Fatalf("admission failed: %v", reason)
	}
	if got := len(packet.data); got != smallPacketBufferSize {
		t.Fatalf("buffer class=%d, want %d", got, smallPacketBufferSize)
	}
	packet.acquire()
	if _, err := hub.WriteToRoutePacket(ctx, string(ip), packet); err != nil {
		t.Fatal(err)
	}
	packet.release()
	<-gated.entered
	account := controller.accountFor(string(ip))
	if account.outstanding() != smallPacketBufferSize || controller.global.outstanding() != smallPacketBufferSize {
		t.Fatalf("queued charge client=%d global=%d", account.outstanding(), controller.global.outstanding())
	}
	close(gated.release)
	if err := <-peerErr; err != nil {
		t.Fatalf("read queued frame: %v", err)
	}
	writer.Close()
	writer.waitRun()
	if account.outstanding() != smallPacketBufferSize || controller.global.outstanding() != smallPacketBufferSize {
		t.Fatal("writer drain refunded a charge still owned by a shared reference")
	}
	packet.release()
	if account.outstanding() != 0 || controller.global.outstanding() != 0 {
		t.Fatalf("final shared release charge client=%d global=%d", account.outstanding(), controller.global.outstanding())
	}
}

func TestCopyPacketToPoolBudgetedAdmission(t *testing.T) {
	controller := newResourceController(resourceBudgetConfig{
		clientHigh: smallPacketBufferSize, clientLow: 0,
		globalHigh: 2 * smallPacketBufferSize, globalLow: smallPacketBufferSize,
		grace: config.KeepAliveTime * 3, enforce: true,
	}, nil)
	defer controller.close()
	key := string(net.IPv4(198, 18, 0, 9).To4())
	account := controller.accountFor(key)
	accepted := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(make([]byte, 1500))})
	packet, reason := copyPacketToPoolBudgeted(context.Background(), accepted, packetTypeToTUN, datagramHeaderLen, controller, account)
	if reason != budgetDropNone || packet == nil {
		t.Fatalf("budgeted copy failed: packet=%v reason=%v", packet != nil, reason)
	}
	if account.outstanding() != smallPacketBufferSize || controller.global.outstanding() != smallPacketBufferSize {
		t.Fatalf("copy charge client=%d global=%d", account.outstanding(), controller.global.outstanding())
	}
	packet.release()
	if account.outstanding() != 0 || controller.global.outstanding() != 0 {
		t.Fatal("budgeted copy did not refund on final release")
	}
	rejected := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(make([]byte, 12_000))})
	packet, reason = copyPacketToPoolBudgeted(context.Background(), rejected, packetTypeToTUN, datagramHeaderLen, controller, account)
	if packet != nil || reason != budgetDropClient {
		t.Fatalf("over-budget copy: packet=%v reason=%v", packet != nil, reason)
	}
	if account.outstanding() != 0 || controller.global.outstanding() != 0 {
		t.Fatal("rejected gVisor copy acquired a charge")
	}
}

func TestPacketBufferLengthClasses(t *testing.T) {
	for _, tc := range []struct {
		size int
		want int
	}{
		{size: 0, want: smallPacketBufferSize},
		{size: smallPacketBufferSize - 1, want: smallPacketBufferSize},
		{size: smallPacketBufferSize, want: smallPacketBufferSize},
		{size: smallPacketBufferSize + 1, want: mediumPacketBufferSize},
		{size: mediumPacketBufferSize - 1, want: mediumPacketBufferSize},
		{size: mediumPacketBufferSize, want: mediumPacketBufferSize},
		{size: mediumPacketBufferSize + 1, want: config.LargeBufferSize},
		{size: config.LargeBufferSize - 1, want: config.LargeBufferSize},
		{size: config.LargeBufferSize, want: config.LargeBufferSize},
		{size: config.LargeBufferSize + 1, want: config.LargeBufferSize + 1},
	} {
		if got := packetBufferLength(tc.size); got != tc.want {
			t.Errorf("packetBufferLength(%d)=%d, want %d", tc.size, got, tc.want)
		}
	}
}
