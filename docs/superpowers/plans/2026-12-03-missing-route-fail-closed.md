# Missing-Route InterIP Fail-Closed Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Prevent traffic for an unregistered KubeVPN interIP from entering a source client's promiscuous gVisor stack, and return a rate-limited gateway ICMP unreachable so ping and TCP/SSH fail without impersonating the missing peer.

**Architecture:** Add one service-owned, unexported `missingRouteResponder` to `peerRegistry`. `dispatchServerDataPacket` retains parsing, business-budget admission and source-route registration, handles live direct routes exactly as before, and intercepts every no-route VPN-pool destination except the real gateway. The responder copies the invoking packet into an independent ICMP/ICMPv6 error packet; the dispatcher releases the original before writing the error to the same incoming connection.

**Tech Stack:** Go 1.26+, existing `pkg/tunnel` packet pool and framed connections, `github.com/google/gopacket/layers`, `golang.org/x/time/rate`, existing in-memory inter-client integration harness.

**Approved spec:** `docs/superpowers/specs/2026-12-02-missing-route-fail-closed-design.md`

## Global Constraints

- Missing-route interIP traffic must fail closed for every IP protocol; active unreachable notification is best-effort and rate-limited.
- Never inject missing-route interIP traffic into the source client's server-side gVisor stack.
- IPv4 errors use `config.RouterIP`, ICMP type 3/code 1. IPv6 errors use `config.RouterIP6`, ICMPv6 type 1/code 3. Never use the missing destination as the response source.
- Send errors as `packetTypeToTUN` on the same incoming `net.Conn`; do not re-query the source route, switch connections, or replay partial frames.
- Production initializes one responder per `Router`; all handlers/listeners share its 32 responses/second, burst-32 limiter. No per-destination maps or timers.
- Preserve real gateway registration/heartbeat echo, gateway non-ICMP drop behavior, direct routes, reserved manager-IP guards, cluster traffic, control frames and client-local proxy forwarding.
- Preserve the existing business-budget order. A budget-rejected original does not trigger an error response. Error packets carry no business-budget charge.
- Build/copy the response before releasing the original; release the original before socket I/O. Release every response after its write outcome.
- Construction errors and response-write failures never terminate the data-connection read loop. Use bounded/throttled diagnostics, not per-packet logs.
- No daemon lifecycle, roamgate, Claude Code, CLI, wire-protocol, protobuf or DHCP changes.
- Do not edit generated files or frozen `cmd/` files.
- Tests run without kubeconfig and without the `integration` build tag. Use `plog.G(ctx)` and lowercase wrapped errors in production code.
- CGO is disabled; do not claim race-detector coverage.
- The historical SSH-to-A event is not currently reproducible; tests must prove the no-route path, not claim historical packet-by-packet reconstruction.

## File Map

- **Create `pkg/tunnel/missing_route.go`** — eligibility checks, ICMP/ICMPv6 construction, packet preparation, shared limiter and same-conn write wrapper.
- **Modify `pkg/tunnel/peers.go`** — add the service-owned responder field.
- **Modify `pkg/tunnel/server_runtime.go`** — initialize the responder in `NewRouter`.
- **Modify `pkg/tunnel/server_endpoint.go`** — no-route guard and packet ownership sequence.
- **Modify `pkg/tunnel/inter_client_icmp_e2e_test.go`** — replace the old absent-peer spoofing assertion with IPv4/IPv6 multi-protocol gateway-error assertions.
- **Create `pkg/tunnel/missing_route_integration_test.go`** — offline/reconnect, shared-limiter, write-failure, cancellation and drain coverage.
- **Modify `go.mod`** — make the already-present `golang.org/x/time/rate v0.15.0` dependency direct by removing `// indirect`.
- **Modify `docs/18-gvisor-network-stack.md`** — routing and ownership contract.
- **Modify `docs/48-shared-server-gvisor-stack.md`** — per-client-stack exclusion and fail-closed behavior.

---

### Task 1: Fail Closed and Return Gateway Unreachable

**Files:**
- Create: `pkg/tunnel/missing_route.go`
- Modify: `pkg/tunnel/peers.go`
- Modify: `pkg/tunnel/server_runtime.go`
- Modify: `pkg/tunnel/server_endpoint.go`
- Modify: `pkg/tunnel/inter_client_icmp_e2e_test.go`
- Modify: `go.mod`
- Modify: `docs/18-gvisor-network-stack.md`
- Modify: `docs/48-shared-server-gvisor-stack.md`

**Interfaces:**
- Consumes: `newPacketFromPool`, `packet.setIP`, `packet.setType`, `writeRoutePacket`, `netutil.ParseIPFast`, `datapathDrops.report`, `dataPlaneWarn`, and existing `interClientServer`/`pipeClient` fixtures.
- Produces:
  - `newMissingRouteResponder() *missingRouteResponder`
  - `(*missingRouteResponder).prepare(ctx context.Context, original []byte) (*packet, error)`
  - `(*missingRouteResponder).write(ctx context.Context, conn net.Conn, response *packet) error`
  - `missingRouteUnreachable(original []byte) (raw []byte, eligible bool, err error)`
  - `peerRegistry.missingRoutes *missingRouteResponder`

- [ ] **Step 1: Replace the old absent-peer ping test with failing multi-protocol assertions**

In `pkg/tunnel/inter_client_icmp_e2e_test.go`, replace `TestInterClient_ICMP_ServerAnswersWhenPeerRouteMissing` and add these helpers. Keep all existing imports and add `bytes`, `github.com/google/gopacket`, and `github.com/google/gopacket/layers`.

```go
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
```

The helper name `verifyEchoReplyChecksum` is retained because it already verifies the complete ICMP/ICMPv6 checksum; here it validates an error packet rather than an echo reply.

- [ ] **Step 2: Run the new integration test and prove the old behavior fails**

Run:

```bash
go test ./pkg/tunnel -run '^TestInterClient_MissingPeerReturnsGatewayUnreachable$' -count=1 -v
```

Expected: FAIL in the IPv4 echo phase with a message showing that missing peer `198.18.0.3` was impersonated. Do not modify production code before observing this failure.

- [ ] **Step 3: Implement the bounded responder and protocol construction**

Create `pkg/tunnel/missing_route.go` with this complete implementation:

```go
package tunnel

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"golang.org/x/time/rate"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

const (
	missingRouteResponsesPerSecond = 32
	missingRouteResponseBurst      = 32
	ipv6MinimumMTU                = 1280
)

type missingRouteResponder struct {
	allow func() bool
}

func newMissingRouteResponder() *missingRouteResponder {
	limiter := rate.NewLimiter(rate.Limit(missingRouteResponsesPerSecond), missingRouteResponseBurst)
	return &missingRouteResponder{allow: limiter.Allow}
}

// prepare copies an eligible invoking packet into an independently owned response.
// A nil response with nil error means ineligible, canceled, or rate-limited.
func (r *missingRouteResponder) prepare(ctx context.Context, original []byte) (*packet, error) {
	if r == nil || r.allow == nil || ctx.Err() != nil {
		return nil, nil
	}
	raw, eligible, err := missingRouteUnreachable(original)
	if err != nil {
		return nil, err
	}
	if !eligible || !r.allow() {
		return nil, nil
	}
	response := newPacketFromPool(tunReserve + len(raw))
	response.setType(packetTypeToTUN)
	response.setIP(raw)
	response.src, response.dst, _, err = netutil.ParseIPFast(response.ip())
	if err != nil {
		response.release()
		return nil, fmt.Errorf("parse generated missing-route response: %w", err)
	}
	return response, nil
}

// write borrows response; the caller releases it after checking the outcome.
func (r *missingRouteResponder) write(ctx context.Context, conn net.Conn, response *packet) error {
	if response == nil {
		return nil
	}
	_, err := writeRoutePacket(ctx, conn, response)
	return err
}

func missingRouteUnreachable(original []byte) ([]byte, bool, error) {
	src, _, protocol, err := netutil.ParseIPFast(original)
	if err != nil || !src.IsGlobalUnicast() || src.IsUnspecified() {
		return nil, false, nil
	}
	if netutil.IsIPv4(original) {
		if !config.CIDR.Contains(src) || src.Equal(config.RouterIP) {
			return nil, false, nil
		}
		headerLen := int(original[0]&0x0f) * 4
		if headerLen < 20 || len(original) < headerLen {
			return nil, false, nil
		}
		totalLen := int(binary.BigEndian.Uint16(original[2:4]))
		if totalLen < headerLen || totalLen > len(original) {
			return nil, false, nil
		}
		// Non-first fragments have no complete transport header to quote safely.
		if binary.BigEndian.Uint16(original[6:8])&0x1fff != 0 {
			return nil, false, nil
		}
		switch protocol {
		case 6, 17:
			if totalLen < headerLen+8 {
				return nil, false, nil
			}
		case 1:
			if totalLen < headerLen+8 || original[headerLen] != 8 {
				return nil, false, nil
			}
		default:
			return nil, false, nil
		}
		quoteLen := headerLen + min(8, totalLen-headerLen)
		ip := &layers.IPv4{
			Version: 4, IHL: 5, TTL: 64, SrcIP: config.RouterIP, DstIP: src,
			Protocol: layers.IPProtocolICMPv4, Flags: layers.IPv4DontFragment,
		}
		icmp := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(3, 1)}
		buf := gopacket.NewSerializeBuffer()
		err = gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ip, icmp, gopacket.Payload(original[:quoteLen]))
		if err != nil {
			return nil, false, fmt.Errorf("serialize ipv4 missing-route response: %w", err)
		}
		return buf.Bytes(), true, nil
	}
	if !netutil.IsIPv6(original) || !config.CIDR6.Contains(src) || src.Equal(config.RouterIP6) {
		return nil, false, nil
	}
	totalLen := 40 + int(binary.BigEndian.Uint16(original[4:6]))
	if totalLen < 40 || totalLen > len(original) {
		return nil, false, nil
	}
	// Extension chains are deliberately drop-only in this increment. This avoids
	// mistaking an ICMPv6 error behind an unparsed extension for an echo request.
	switch protocol {
	case 6, 17:
		if totalLen < 48 {
			return nil, false, nil
		}
	case 58:
		if totalLen < 48 || original[40] != 128 {
			return nil, false, nil
		}
	default:
		return nil, false, nil
	}
	quoteLen := min(totalLen, ipv6MinimumMTU-48)
	ip := &layers.IPv6{
		Version: 6, HopLimit: 64, SrcIP: config.RouterIP6, DstIP: src,
		NextHeader: layers.IPProtocolICMPv6,
	}
	icmp := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(1, 3)}
	if err = icmp.SetNetworkLayerForChecksum(ip); err != nil {
		return nil, false, fmt.Errorf("set ipv6 missing-route checksum layer: %w", err)
	}
	payload := make([]byte, 4+quoteLen)
	copy(payload[4:], original[:quoteLen])
	buf := gopacket.NewSerializeBuffer()
	err = gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ip, icmp, gopacket.Payload(payload))
	if err != nil {
		return nil, false, fmt.Errorf("serialize ipv6 missing-route response: %w", err)
	}
	return buf.Bytes(), true, nil
}
```

This intentionally responds only to TCP, UDP and directly identifiable echo requests. Other protocols still fail closed without a response. IPv6 extension chains also remain drop-only rather than risking an ICMP error loop.

- [ ] **Step 4: Initialize one responder per Router**

In `pkg/tunnel/peers.go`, add this field immediately after `resources`:

```go
	resources      *resourceController
	missingRoutes  *missingRouteResponder
```

In `pkg/tunnel/server_runtime.go`, change the `peers` initializer to:

```go
	peers := &peerRegistry{
		table: table, writer: writer, clients: make(map[string]*clientStack),
		missingRoutes: newMissingRouteResponder(),
	}
	peers.resources = newResourceController(defaultResourceBudgetConfig(), &peers.drops)
```

Do not add responder state to `clientStack`, individual handlers, or individual listeners.

- [ ] **Step 5: Wire the no-route guard without changing gateway behavior**

In `pkg/tunnel/server_endpoint.go`, replace the direct-route condition and the old VPN no-route condition with this exact sequence. Keep the existing reserved-IP comment.

```go
	dstKey := string(dst)
	hasRoute := h.table.hasRoute(dstKey)
	// Keep the existing reserved-IP explanation here.
	if !h.table.isReserved(dstKey) && hasRoute {
		token := routeStage.begin()
		usedConn, writeErr := h.writer.writeToRoutePacket(ctx, dstKey, packet)
		routeStage.finish(token, 1, read, writeErr == nil && ctx.Err() == nil)
		if writeErr != nil {
			h.reportRouteDrop(ctx, writeErr, dst)
		} else if plog.IsDebugEnabled(ctx) {
			plog.G(ctx).Debugf("[Gvisor-TCP] Routed %s -> %s via %s", src, dst, usedConn.RemoteAddr())
		}
		packet.release()
		return true
	}
	vpnDestination := config.CIDR.Contains(dst) || config.CIDR6.Contains(dst)
	gateway := dst.Equal(config.RouterIP) || dst.Equal(config.RouterIP6)
	if !hasRoute && vpnDestination && !gateway {
		h.drops.report(ctx, dropRouteMissing, dst)
		response, responseErr := h.missingRoutes.prepare(ctx, ip)
		packet.release()
		if responseErr != nil {
			dataPlaneWarn.Load().Warnf(ctx, "missing-route-response", "Failed to build missing-route response: %v", responseErr)
			return true
		}
		if response != nil {
			writeErr := h.missingRoutes.write(ctx, conn, response)
			if writeErr != nil {
				h.reportRouteDrop(ctx, writeErr, response.dst)
			}
			response.release()
		}
		return true
	}
	// Preserve the historical gateway behavior: non-ICMP traffic to an otherwise
	// unregistered VPN-pool address is silently dropped, while real gateway echo
	// continues to the source client's server-side gVisor stack below.
	if vpnDestination && ipProtocol != 1 && ipProtocol != 58 {
		h.drops.report(ctx, dropRouteMissing, dst)
		packet.release()
		return true
	}
```

Do not duplicate `hasRoute` lookups in the direct and missing-route branches. The existing route writer still handles a route disappearing after this snapshot.

In `go.mod`, change exactly:

```go
	golang.org/x/time v0.15.0 // indirect
```

to:

```go
	golang.org/x/time v0.15.0
```

No `go.sum` change is expected.

- [ ] **Step 6: Run the multi-protocol test and focused regressions**

Run:

```bash
gofmt -w pkg/tunnel/missing_route.go pkg/tunnel/peers.go pkg/tunnel/server_runtime.go pkg/tunnel/server_endpoint.go pkg/tunnel/inter_client_icmp_e2e_test.go
go test ./pkg/tunnel -run '^(TestInterClient_MissingPeerReturnsGatewayUnreachable|TestInterClient_ICMP_EndToEnd)$' -count=1 -v
go test ./pkg/tunnel -run '^(TestRoute|TestDispatch|TestReadFromConn|TestRegistration)' -count=1
```

Expected: PASS. Missing peers produce gateway errors; live peers still produce real echo replies; gateway registration, direct routes and reserved-IP tests remain green.

- [ ] **Step 7: Document the production contract**

In `docs/18-gvisor-network-stack.md`, add this subsection to the Router discussion after route registration/lifetime:

```markdown
### Missing Client Routes Fail Closed

A destination in `config.CIDR`/`config.CIDR6` without a registered client route is never
injected into the source client's server-side gVisor stack. This prevents promiscuous,
spoofing-capable stacks from answering on behalf of released or nonexistent interIPs.
The real VPN gateway remains an exception so registration and application gateway echoes
continue to work; its historical non-ICMP no-route drop behavior is unchanged.

A service-owned `missingRouteResponder`, shared by every listener on a `Router`, can return
an independently allocated `packetTypeToTUN` ICMP host/address unreachable on the incoming
data conn. IPv4 responses source from `RouterIP` (type 3/code 1); IPv6 responses source from
`RouterIP6` (type 1/code 3). TCP, UDP and directly identifiable echo requests are eligible;
ICMP errors, non-first fragments, non-VPN sources and unparsed IPv6 extension chains are
drop-only. A shared 32-response/second, burst-32 token bucket limits notifications. Rate
limiting never changes the requirement to drop the original. Response construction copies
the invoking bytes before the original is released; write failures are not retried on another
connection and never replay a partial frame.
```

In `docs/48-shared-server-gvisor-stack.md`, add this paragraph to the data-plane routing discussion:

```markdown
Per-client server stacks do not terminate arbitrary missing peers. A VPN-pool destination
with no registered route is dropped before `getOrCreateClientStack`; eligible packets receive
a rate-limited gateway-sourced ICMP unreachable through the incoming data conn. Consequently
promiscuous/spoofing mode remains available for legitimate cluster forwarding, but cannot
produce an echo reply or TCP handshake impersonating an offline interIP. Registered
inter-client direct routes and stack retention across reconnects are unchanged.
```

- [ ] **Step 8: Verify and commit the complete behavior change**

Run:

```bash
go build ./...
go vet ./pkg/tunnel
go test ./pkg/tunnel -count=1
git diff --check
```

Expected: every command exits 0. Commit only this task's production, test, dependency and documentation files:

```bash
git add pkg/tunnel/missing_route.go pkg/tunnel/peers.go pkg/tunnel/server_runtime.go \
  pkg/tunnel/server_endpoint.go pkg/tunnel/inter_client_icmp_e2e_test.go go.mod \
  docs/18-gvisor-network-stack.md docs/48-shared-server-gvisor-stack.md
git commit -m "fix: fail closed for missing tunnel peers" \
  -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 2: Prove Reconnect, Shared Rate Limits, and Failure Ownership

**Files:**
- Create: `pkg/tunnel/missing_route_integration_test.go`
- Modify: `pkg/tunnel/inter_client_icmp_e2e_test.go`
- Modify: `pkg/tunnel/missing_route.go` only for a defect demonstrated by these tests

**Interfaces:**
- Consumes: `missingRouteResponder.prepare/write`, `missingRouteUnreachable`, `peerRegistry.missingRoutes`, `newInterClientServer`, `startPipeClientWithOptions`, `buildMissingRouteTCP`, `buildMissingRouteUDP`, `assertGatewayUnreachable`, `newRecordingConn`, `newBufferedTCP`, and existing packet-budget counters.
- Produces: regression coverage for B disconnect/reconnect, shared limiter state, ineligible packets, canceled preparation, failed writes and final drain. No production API is added.

- [ ] **Step 1: Add a condition-based route-absence helper and a disconnect/reconnect story**

In `pkg/tunnel/inter_client_icmp_e2e_test.go`, add `device *tunDevice` to `pipeClient` and set `device: device` in the returned struct. Existing `t.Cleanup(func() { device.Close() })` remains as idempotent final cleanup.

Add this helper and test to `pkg/tunnel/missing_route_integration_test.go`:

```go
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

	a.device.Close()
	reconnected.device.Close()
	cancel()
	if err := server.hub.peers.Close(); err != nil {
		t.Fatal(err)
	}
	if got := server.hub.peers.resources.global.outstanding(); got != 0 {
		t.Fatalf("global outstanding=%d after final drain", got)
	}
}
```

Run:

```bash
gofmt -w pkg/tunnel/inter_client_icmp_e2e_test.go pkg/tunnel/missing_route_integration_test.go
go test ./pkg/tunnel -run '^TestMissingRoutePeerOfflineReconnectIntegration$' -count=1 -v
```

Expected: PASS. If close does not remove B's route, investigate the existing connection cleanup rather than adding a sleep longer than the condition timeout.

- [ ] **Step 2: Add shared-limiter, ineligible-input and failed-write coverage**

Append these tests and helper to `pkg/tunnel/missing_route_integration_test.go`:

```go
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
```

The first test supplements, rather than replaces, Task 1's real tunnel story: it proves two handlers share one limiter and all originals still drop. The second proves a failed raw write does not kill dispatch and a queued buffered response is released during writer shutdown.

- [ ] **Step 3: Add explicit cancellation and construction-boundary checks**

Append this table-driven test to `pkg/tunnel/missing_route_integration_test.go`:

```go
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
```

Run the complete new coverage:

```bash
gofmt -w pkg/tunnel/missing_route_integration_test.go
go test ./pkg/tunnel -run '^(TestMissingRoute|TestInterClient_MissingPeer)' -count=1 -v
```

Expected: PASS. Any production fix exposed here must be limited to `missing_route.go` and committed with these tests.

- [ ] **Step 4: Run the repository verification loop**

Run in order:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
make ut-no-cluster
git diff --check
```

Expected: every command exits 0 without kubeconfig. If the environment's documented raw-socket `TestPing` limitation still fails, report its exact output separately and do not attribute it to this change without comparative evidence. If the documented remote test cluster is available, switch to its context and run `make ut`; otherwise report that real-cluster verification was not run. Do not run or claim `-race` with CGO disabled.

- [ ] **Step 5: Commit the lifecycle acceptance coverage**

```bash
git add pkg/tunnel/inter_client_icmp_e2e_test.go pkg/tunnel/missing_route_integration_test.go
# Include missing_route.go only if a demonstrated test failure required a fix.
git add pkg/tunnel/missing_route.go 2>/dev/null || true
git commit -m "test: cover missing tunnel peer lifecycle" \
  -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

## Real-Environment Acceptance

When both A and B are available:

1. Record both interIPs and verify normal A→B ping/TCP/SSH.
2. Stop B and confirm the server route is removed; a released DHCP lease is supplementary evidence, not a substitute for route removal.
3. From A, ping B's old address and attempt TCP/SSH with a short connect timeout. Ping must not receive B's echo reply; TCP/SSH must fail with host/no-route unreachable or, when notifications are suppressed, timeout.
4. Keep `StrictHostKeyChecking=yes`; never delete `known_hosts` or disable host verification for this test.
5. Reconnect B and verify normal access resumes.
6. Report actual OS output. If two machines or a real cluster are unavailable, state that this acceptance was not executed rather than implying the in-memory tests cover kernel socket behavior.
