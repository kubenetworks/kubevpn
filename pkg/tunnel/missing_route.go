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
	ipv6MinimumMTU                 = 1280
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
