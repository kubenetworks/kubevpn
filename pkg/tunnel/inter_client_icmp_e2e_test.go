package tunnel

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

// TestInterClient_ICMP_EndToEnd reproduces "client A pings client B's TUN IP" entirely in
// memory (no real TUN, no cluster): two clientTransports connect to one server over real
// localhost TCP, and a net.Pipe stands in for each client's TUN device. It asserts that an
// ICMP echo request A->B produces a *valid* echo reply delivered back to A's TUN — the exact
// path a `ping 198.18.0.3` from 198.18.0.5 exercises, for both IPv4 and IPv6.
//
// Crucially it validates the reply's ICMP checksum: a real OS ping silently drops a reply with
// a bad checksum, so a test that only checks addressing/type would pass while `ping` still
// fails. The only pre-existing inter-client ping test (TestTUN_InterClient_Routing) is behind
// the `tun` build tag AND treats ping failure as a warning, so this scenario has never actually
// been asserted in a runnable test.
func TestInterClient_ICMP_EndToEnd(t *testing.T) {
	cases := []struct {
		name           string
		pinger, pingee string
	}{
		{"ipv4", "198.18.0.5", "198.18.0.3"},
		{"ipv6", "2001:2::5", "2001:2::3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			hub := newInterClientServer(ctx, t)
			serverPort := hub.port

			osA, replyA := startPipeClient(ctx, t, serverPort, tc.pinger)
			osB, replyB := startPipeClient(ctx, t, serverPort, tc.pingee)

			// Register both routes on the server by having each client emit a packet with its own
			// src IP (mirrors the production route-registration echo to the gateway).
			registerRoute(t, osA, tc.pinger)
			registerRoute(t, osB, tc.pingee)
			assertRegistrationEcho(t, replyA, tc.pinger)
			assertRegistrationEcho(t, replyB, tc.pingee)
			waitForRoutes(t, hub.hub, tc.pinger, tc.pingee)

			// A pings B.
			req := genEchoRequest(t, tc.pinger, tc.pingee)
			if _, err := osA.Write(req); err != nil {
				t.Fatalf("write ping into A's TUN: %v", err)
			}

			select {
			case pkt := <-replyA:
				src, dst, _, perr := netutil.ParseIPFast(pkt)
				if perr != nil {
					t.Fatalf("parse reply: %v", perr)
				}
				t.Logf("A received echo reply: SRC=%s DST=%s", src, dst)
				if !src.Equal(net.ParseIP(tc.pingee)) || !dst.Equal(net.ParseIP(tc.pinger)) {
					t.Fatalf("reply addressing = %s->%s, want %s->%s", src, dst, tc.pingee, tc.pinger)
				}
				// A real OS ping validates the ICMP checksum and drops the reply if it is wrong.
				if err := verifyEchoReplyChecksum(pkt); err != nil {
					t.Fatalf("reply has invalid checksum (OS ping would drop it): %v", err)
				}
				t.Logf("✅ inter-client %s ping succeeded with a valid checksum", tc.name)
			case <-time.After(10 * time.Second):
				t.Fatalf("❌ no ICMP echo reply reached pinger %s — inter-client ping broken", tc.pinger)
			}
		})
	}
}

func drainPipePackets(packets <-chan []byte) {
	for {
		select {
		case <-packets:
		default:
			return
		}
	}
}

func buildMissingRouteTCP(t *testing.T, src, dst string) []byte {
	t.Helper()
	srcIP, dstIP := net.ParseIP(src), net.ParseIP(dst)
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if srcIP.To4() != nil {
		ip := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, SrcIP: srcIP, DstIP: dstIP, Protocol: layers.IPProtocolTCP}
		tcp := &layers.TCP{SrcPort: 42345, DstPort: 22, SYN: true, Window: 4096, DataOffset: 5}
		if err := tcp.SetNetworkLayerForChecksum(ip); err != nil {
			t.Fatal(err)
		}
		if err := gopacket.SerializeLayers(buf, opts, ip, tcp); err != nil {
			t.Fatal(err)
		}
		return append([]byte(nil), buf.Bytes()...)
	}
	ip := &layers.IPv6{Version: 6, HopLimit: 64, SrcIP: srcIP, DstIP: dstIP, NextHeader: layers.IPProtocolTCP}
	tcp := &layers.TCP{SrcPort: 42345, DstPort: 22, SYN: true, Window: 4096, DataOffset: 5}
	if err := tcp.SetNetworkLayerForChecksum(ip); err != nil {
		t.Fatal(err)
	}
	if err := gopacket.SerializeLayers(buf, opts, ip, tcp); err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), buf.Bytes()...)
}

func buildMissingRouteUDP(t *testing.T, src, dst string) []byte {
	t.Helper()
	srcIP, dstIP := net.ParseIP(src), net.ParseIP(dst)
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if srcIP.To4() != nil {
		ip := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, SrcIP: srcIP, DstIP: dstIP, Protocol: layers.IPProtocolUDP}
		udp := &layers.UDP{SrcPort: 42345, DstPort: 53}
		if err := udp.SetNetworkLayerForChecksum(ip); err != nil {
			t.Fatal(err)
		}
		if err := gopacket.SerializeLayers(buf, opts, ip, udp, gopacket.Payload([]byte("missing"))); err != nil {
			t.Fatal(err)
		}
		return append([]byte(nil), buf.Bytes()...)
	}
	ip := &layers.IPv6{Version: 6, HopLimit: 64, SrcIP: srcIP, DstIP: dstIP, NextHeader: layers.IPProtocolUDP}
	udp := &layers.UDP{SrcPort: 42345, DstPort: 53}
	if err := udp.SetNetworkLayerForChecksum(ip); err != nil {
		t.Fatal(err)
	}
	if err := gopacket.SerializeLayers(buf, opts, ip, udp, gopacket.Payload([]byte("missing"))); err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), buf.Bytes()...)
}

func assertGatewayUnreachable(t *testing.T, packets <-chan []byte, original []byte, gateway string) {
	t.Helper()
	originalSrc, originalDst, _, err := netutil.ParseIPFast(original)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case response := <-packets:
			src, dst, _, parseErr := netutil.ParseIPFast(response)
			if parseErr != nil {
				t.Fatalf("parse error response: %v", parseErr)
			}
			if src.Equal(originalDst) {
				t.Fatalf("missing peer %s impersonated by response to %s", originalDst, dst)
			}
			if !src.Equal(net.ParseIP(gateway)) || !dst.Equal(originalSrc) {
				continue
			}
			if err = verifyEchoReplyChecksum(response); err != nil {
				t.Fatalf("invalid unreachable checksum: %v", err)
			}
			if netutil.IsIPv4(response) {
				ihl := int(response[0]&0x0f) * 4
				if response[9] != 1 || response[ihl] != 3 || response[ihl+1] != 1 {
					t.Fatalf("not ICMP host unreachable: protocol=%d type=%d code=%d", response[9], response[ihl], response[ihl+1])
				}
				originalIHL := int(original[0]&0x0f) * 4
				quote := original[:originalIHL+min(8, len(original)-originalIHL)]
				if !bytes.Equal(response[ihl+8:], quote) {
					t.Fatal("IPv4 unreachable does not quote the original header and payload")
				}
				return
			}
			if response[6] != 58 || response[40] != 1 || response[41] != 3 {
				t.Fatalf("not ICMPv6 address unreachable: next=%d type=%d code=%d", response[6], response[40], response[41])
			}
			wantQuote := original[:min(len(original), 1232)]
			if !bytes.Equal(response[48:], wantQuote) {
				t.Fatal("ICMPv6 unreachable does not contain the expected invoking packet")
			}
			return
		case <-deadline.C:
			t.Fatalf("no gateway unreachable for %s -> %s", originalSrc, originalDst)
		}
	}
}

func TestInterClient_MissingPeerReturnsGatewayUnreachable(t *testing.T) {
	for _, tc := range []struct {
		name, a, b, gateway string
	}{
		{name: "ipv4", a: "198.18.0.5", b: "198.18.0.3", gateway: config.RouterIP.String()},
		{name: "ipv6", a: "2001:2::5", b: "2001:2::3", gateway: config.RouterIP6.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			server := newInterClientServer(ctx, t)
			a := startPipeClientWithOptions(ctx, t, server.port, tc.a, pipeClientOptions{})
			registerRoute(t, a.os, tc.a)
			assertRegistrationEcho(t, a.replies, tc.a)
			drainPipePackets(a.packets)

			for _, packet := range [][]byte{
				genEchoRequest(t, tc.a, tc.b),
				buildMissingRouteTCP(t, tc.a, tc.b),
				buildMissingRouteUDP(t, tc.a, tc.b),
			} {
				if _, err := a.os.Write(packet); err != nil {
					t.Fatalf("write missing-peer packet: %v", err)
				}
				assertGatewayUnreachable(t, a.packets, packet, tc.gateway)
			}
		})
	}
}

type interClientServer struct {
	hub  *Router
	port int
}

func newInterClientServer(ctx context.Context, t testing.TB) interClientServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("server listener: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	hub := NewRouter()
	handler := GvisorLocalTCPHandler(hub)
	handler.(interface{ Start(context.Context) }).Start(ctx)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handler.Handle(ctx, conn)
		}
	}()
	return interClientServer{hub: hub, port: ln.Addr().(*net.TCPAddr).Port}
}

type pipeClient struct {
	os      net.Conn
	replies <-chan []byte
	packets <-chan []byte
	device  *tunDevice
	cancel  context.CancelFunc
}

type pipeClientOptions struct {
	transporter interface {
		Dial(context.Context, string) (net.Conn, error)
	}
	announce bool
}

// startPipeClient builds a clientTransport whose TUN is a net.Pipe. It returns the "OS side" of
// the pipe (write to it = the OS sending a packet out the TUN; read from it = the OS receiving a
// packet) and a channel of ICMP/ICMPv6 echo replies addressed to this client's TUN IP.
func startPipeClient(ctx context.Context, t testing.TB, serverPort int, tunIP string) (net.Conn, <-chan []byte) {
	t.Helper()
	client := startPipeClientWithOptions(ctx, t, serverPort, tunIP, pipeClientOptions{})
	return client.os, client.replies
}

func startPipeClientWithOptions(ctx context.Context, t testing.TB, serverPort int, tunIP string, opts pipeClientOptions) pipeClient {
	t.Helper()
	clientCtx, clientCancel := context.WithCancel(ctx)
	osSide, tunSide := net.Pipe()
	transporter := opts.transporter
	if transporter == nil {
		transporter = testTCPTransport{}
	}
	forwarder := (testDialer{
		Addr:        fmt.Sprintf("127.0.0.1:%d", serverPort),
		Connector:   testConnector{},
		Transporter: transporter,
		MaxRetries:  3,
	}).config()

	device := &tunDevice{
		tun:         tunSide,
		tunInbound:  make(chan *packet, MaxSize),
		tunOutbound: make(chan *packet, MaxSize),
		errChan:     make(chan error, 1),
	}
	if opts.announce {
		device.addrsFn = func() (net.IP, net.IP, net.IP) {
			ip := net.ParseIP(tunIP)
			if ip.To4() != nil {
				return ip.To4(), nil, nil
			}
			return nil, ip.To16(), nil
		}
	}
	// Non-nil stats matches production correlation. Manually emitted registration
	// pings are application traffic, so their replies must be observed at the TUN.
	device.transport = newClientTransport(device, forwarder, &HeartbeatStats{})
	for _, r := range device.routines() {
		go r.fn(clientCtx)
	}
	t.Cleanup(func() {
		clientCancel()
		device.Close()
	})

	// Drain the OS side continuously. packets retains every delivered IP packet so
	// reconnect tests can detect traffic accidentally routed to the wrong client.
	replies := make(chan []byte, 16)
	packets := make(chan []byte, 64)
	go func() {
		self := net.ParseIP(tunIP)
		buf := make([]byte, config.LargeBufferSize)
		for clientCtx.Err() == nil {
			n, err := osSide.Read(buf)
			if err != nil {
				return
			}
			ipData := append([]byte(nil), buf[:n]...)
			select {
			case packets <- ipData:
			default:
			}
			_, dst, _, perr := netutil.ParseIPFast(ipData)
			if perr != nil || !dst.Equal(self) {
				continue
			}
			if isEchoReply(ipData) {
				select {
				case replies <- ipData:
				default:
				}
			}
		}
	}()
	return pipeClient{os: osSide, replies: replies, packets: packets, device: device, cancel: clientCancel}
}

// registerRoute makes the server learn this client's route by emitting a heartbeat-style ICMP
// echo to the gateway (src = the client's TUN IP), which the server AddRoutes on receipt.
func registerRoute(t testing.TB, os net.Conn, tunIP string) {
	t.Helper()
	ip := net.ParseIP(tunIP)
	var pkt []byte
	var err error
	if ip.To4() != nil {
		pkt, err = netutil.GenICMPPacket(ip.To4(), config.RouterIP.To4())
	} else {
		pkt, err = netutil.GenICMPPacketIPv6(ip.To16(), config.RouterIP6.To16())
	}
	if err != nil {
		t.Fatalf("gen registration packet: %v", err)
	}
	if _, err := os.Write(pkt); err != nil {
		t.Fatalf("write registration packet: %v", err)
	}
}

// These registration pings entered through the OS/TUN rather than the heartbeat
// writer. Verify (do not silently filter) their replies before the peer ping.
func assertRegistrationEcho(t *testing.T, replies <-chan []byte, tunIP string) {
	t.Helper()
	select {
	case packet := <-replies:
		_, dst, _, err := netutil.ParseIPFast(packet)
		if err != nil || !dst.Equal(net.ParseIP(tunIP)) || !isHeartbeatEchoReply(packet) {
			t.Fatalf("invalid application registration echo for %s", tunIP)
		}
		if err := verifyEchoReplyChecksum(packet); err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("application gateway ping was swallowed by heartbeat correlation")
	}
}

// genEchoRequest builds a well-formed ICMP/ICMPv6 echo request (with a proper id/seq body),
// mimicking what a real OS `ping` emits — NOT the kubevpn heartbeat helpers, so a datapath bug
// is not masked by a malformed generator.
func genEchoRequest(t *testing.T, src, dst string) []byte {
	t.Helper()
	srcIP, dstIP := net.ParseIP(src), net.ParseIP(dst)
	const ident, seq = 0x1234, 0x0001
	payload := []byte("pingpong")
	if srcIP.To4() != nil {
		req := buildICMPv4EchoRequest(tcpip.AddrFrom4([4]byte(srcIP.To4())), tcpip.AddrFrom4([4]byte(dstIP.To4())), ident, seq, payload)
		defer req.DecRef()
		return req.Data().AsRange().ToSlice()
	}
	req := buildICMPv6EchoRequest(tcpip.AddrFrom16([16]byte(srcIP.To16())), tcpip.AddrFrom16([16]byte(dstIP.To16())), ident, seq, payload)
	defer req.DecRef()
	return req.Data().AsRange().ToSlice()
}

// isEchoReply reports whether ipData is an ICMPv4 (type 0) or ICMPv6 (type 129) echo reply.
func isEchoReply(ipData []byte) bool {
	if netutil.IsIPv4(ipData) {
		ihl := int(ipData[0]&0x0f) * 4
		return ipData[9] == 1 && len(ipData) > ihl && ipData[ihl] == 0
	}
	if netutil.IsIPv6(ipData) {
		const l = 40
		return ipData[6] == 58 && len(ipData) > l && ipData[l] == 129
	}
	return false
}

// verifyEchoReplyChecksum recomputes the ICMP/ICMPv6 checksum of the reply and compares it to
// the stored value — exactly the validation a receiving OS performs before accepting a ping
// reply. A mismatch means a real `ping` would silently discard the packet.
func verifyEchoReplyChecksum(ipData []byte) error {
	if netutil.IsIPv4(ipData) {
		ihl := int(ipData[0]&0x0f) * 4
		icmp := header.ICMPv4(ipData[ihl:])
		stored := icmp.Checksum()
		icmp.SetChecksum(0)
		want := header.ICMPv4Checksum(icmp, 0)
		icmp.SetChecksum(stored)
		if stored != want {
			return fmt.Errorf("ICMPv4 checksum stored=%#x want=%#x", stored, want)
		}
		return nil
	}
	if netutil.IsIPv6(ipData) {
		const l = 40
		icmp := header.ICMPv6(ipData[l:])
		stored := icmp.Checksum()
		icmp.SetChecksum(0)
		want := header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
			Header: icmp,
			Src:    tcpip.AddrFrom16([16]byte(ipData[8:24])),
			Dst:    tcpip.AddrFrom16([16]byte(ipData[24:40])),
		})
		icmp.SetChecksum(stored)
		if stored != want {
			return fmt.Errorf("ICMPv6 checksum stored=%#x want=%#x", stored, want)
		}
		return nil
	}
	return fmt.Errorf("not an IP packet")
}

func waitForRoutes(t testing.TB, hub *Router, ips ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for _, ip := range ips {
		parsed := net.ParseIP(ip)
		var key string
		if parsed.To4() != nil {
			key = string(parsed.To4())
		} else {
			key = string(parsed.To16())
		}
		for !hub.HasRoute(key) {
			if time.Now().After(deadline) {
				t.Fatalf("route for %s not registered in time", ip)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}
