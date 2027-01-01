package network

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestIntegration_ChangeTunIPFailureRetriesWithoutAdvancingAddress(t *testing.T) {
	nm := New(Config{})
	nm.device.tunName = "utun-test"
	oldV4 := &net.IPNet{IP: net.ParseIP("198.18.0.1"), Mask: net.CIDRMask(32, 32)}
	oldV6 := &net.IPNet{IP: net.ParseIP("2001:2::1"), Mask: net.CIDRMask(128, 128)}
	newV6 := &net.IPNet{IP: net.ParseIP("2001:2::2"), Mask: net.CIDRMask(128, 128)}
	nm.addresses.localTunIPv4 = oldV4
	nm.addresses.localTunIPv6 = oldV6

	original := changeIPFn
	failIPv6 := true
	changeIPFn = func(_, _, newAddr string) error {
		if failIPv6 && strings.Contains(newAddr, ":") {
			return errors.New("injected IPv6 update failure")
		}
		return nil
	}
	t.Cleanup(func() { changeIPFn = original })

	if err := nm.ChangeTunIP(context.Background(), oldV4, newV6); err == nil {
		t.Fatal("IPv6 update failure was reported as success")
	}
	if !nm.addresses.localTunIPv6.IP.Equal(oldV6.IP) {
		t.Fatal("failed IPv6 update advanced the runtime address")
	}
	failIPv6 = false
	if err := nm.ChangeTunIP(context.Background(), oldV4, newV6); err != nil {
		t.Fatalf("retry after transient IPv6 failure: %v", err)
	}
	if !nm.addresses.localTunIPv6.IP.Equal(newV6.IP) {
		t.Fatal("retry did not apply the replacement IPv6 address")
	}
}
