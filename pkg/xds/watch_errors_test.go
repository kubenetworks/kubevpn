package xds

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

func TestIntegration_WatchWithoutLeaseReturnsNotFound(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stream, err := env.client.WatchTunIP(ctx, &rpc.TunIPRequest{OwnerID: "missing", Namespace: "test-ns"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.NotFound {
		t.Fatalf("WatchTunIP without lease returned %v, want NotFound", err)
	}
}
