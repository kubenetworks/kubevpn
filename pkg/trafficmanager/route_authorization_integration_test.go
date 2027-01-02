package trafficmanager

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	framing "github.com/wencaiwulue/kubevpn/v2/pkg/internal/wire"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

func TestIntegration_ManagerRejectsLegacyDataRoute(t *testing.T) {
	opts := newIntegrationOptions(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("manager did not stop")
		}
	}()

	healthConn := dialGRPC(t, opts.XDSPort)
	defer healthConn.Close()
	waitHealthServing(t, healthConn)
	lease, err := rpc.NewTunConfigServiceClient(healthConn).GetTunIP(ctx, &rpc.TunIPRequest{OwnerID: "integration", Namespace: "kubevpn"})
	if err != nil {
		t.Fatal(err)
	}
	assigned, _, err := net.ParseCIDR(lease.IPv4)
	if err != nil {
		t.Fatal(err)
	}
	request, err := netutil.GenICMPPacket(assigned, config.RouterIP)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := net.Dial("tcp", strings.TrimPrefix(opts.VPNListeners[0], "gtcp://"))
	if err != nil {
		t.Fatal(err)
	}
	framed, err := framing.NewConn(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer framed.Close()
	if _, err := framed.Write(append([]byte{1}, request...)); err != nil {
		t.Fatal(err)
	}
	_ = framed.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := framed.Read(make([]byte, config.LargeBufferSize)); err == nil {
		t.Fatal("legacy data connection without OwnerID was accepted by the traffic manager")
	}
}
