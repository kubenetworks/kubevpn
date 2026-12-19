package daemon

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

const recoveryServiceName = "kubevpn.recovery"

var (
	recoveryWaitTimeout  = 60 * time.Second
	recoveryPollInterval = 50 * time.Millisecond
)

// startRecoveryHealth publishes readiness only after the complete recovery
// attempt returns. Serving means replay finished, not that every connection is healthy.
func startRecoveryHealth(server *health.Server, restore func()) {
	server.SetServingStatus(recoveryServiceName, grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	go func() {
		defer server.SetServingStatus(recoveryServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
		restore()
	}()
}

// WaitForRecovery waits for the user daemon's replay to finish.
func WaitForRecovery(ctx context.Context) error {
	return waitForRecovery(ctx, config.GetSockPath(false))
}

func waitForRecovery(ctx context.Context, sockPath string) error {
	waitCtx, cancel := context.WithTimeout(ctx, recoveryWaitTimeout)
	defer cancel()
	conn, err := grpc.NewClient("unix:"+sockPath, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy())
	if err != nil {
		return fmt.Errorf("create recovery health client: %w", err)
	}
	defer conn.Close()
	client := grpc_health_v1.NewHealthClient(conn)
	ticker := time.NewTicker(recoveryPollInterval)
	defer ticker.Stop()
	for {
		response, checkErr := client.Check(waitCtx, &grpc_health_v1.HealthCheckRequest{Service: recoveryServiceName})
		if checkErr == nil && response.Status == grpc_health_v1.HealthCheckResponse_SERVING {
			return nil
		}
		if waitCtx.Err() != nil {
			return fmt.Errorf("wait for daemon recovery: %w", waitCtx.Err())
		}
		if checkErr != nil && status.Code(checkErr) != codes.Unavailable && status.Code(checkErr) != codes.NotFound && status.Code(checkErr) != codes.Canceled && status.Code(checkErr) != codes.DeadlineExceeded {
			return fmt.Errorf("check daemon recovery health: %w", checkErr)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("wait for daemon recovery: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}
