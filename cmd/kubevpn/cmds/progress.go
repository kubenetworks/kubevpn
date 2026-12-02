package cmds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/grpcutil"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/progress"
)

// printSuccess prints a terminal success/teardown line styled as a bold-green
// terminus (plain off a TTY), matching the green check marks of the steps above.
func printSuccess(out io.Writer, msg string) {
	progress.Success(out, msg)
}

// printSlogan prints the connection-success message as a bold-green terminus.
func printSlogan(out io.Writer) {
	printSuccess(out, config.Slogan)
}

// connectionIDer lets printProgressStream capture a connection ID from a
// response type without knowing its concrete type.
type connectionIDer interface {
	GetConnectionID() string
}

// printProgressStream consumes a daemon gRPC stream and renders it as kind-style
// progress. Local cancellation first sends an explicit rpc.Cancel; forceCancel
// is reserved for a bounded send/ack timeout, never ordinary stream completion.
func printProgressStream[T any](ctx context.Context, clientStream grpc.ClientStream, out io.Writer, forceCancel context.CancelFunc) (string, error) {
	if ctx == nil {
		return "", fmt.Errorf("stream context is required")
	}
	if forceCancel == nil {
		return "", fmt.Errorf("stream cancel function is required")
	}
	done := make(chan struct{})
	defer close(done)
	var cancelErr error
	var cancelMu sync.Mutex
	setCancelErr := func(err error) {
		cancelMu.Lock()
		defer cancelMu.Unlock()
		cancelErr = err
	}
	getCancelErr := func() error {
		cancelMu.Lock()
		defer cancelMu.Unlock()
		return cancelErr
	}
	go func() {
		select {
		case <-ctx.Done():
			timer := time.NewTimer(streamCancelTimeout)
			defer timer.Stop()
			sent := make(chan error, 1)
			go func() { sent <- clientStream.SendMsg(&rpc.Cancel{}) }()
			select {
			case err := <-sent:
				if err != nil {
					setCancelErr(fmt.Errorf("send daemon cancel: %w", err))
					forceCancel()
					return
				}
			case <-timer.C:
				setCancelErr(fmt.Errorf("cancel daemon stream: %w", context.DeadlineExceeded))
				forceCancel()
				return
			case <-done:
				return
			}
			select {
			case <-timer.C:
				setCancelErr(fmt.Errorf("cancel daemon stream: %w", context.DeadlineExceeded))
				forceCancel()
			case <-done:
			}
		case <-done:
		}
	}()

	var r *progress.Renderer
	if out != nil {
		r = progress.New(out)
		defer r.Stop()
	}

	var connectionID string
	for {
		t := new(T)
		err := clientStream.RecvMsg(t)
		if errors.Is(err, io.EOF) {
			if cancelErr := getCancelErr(); cancelErr != nil {
				return connectionID, cancelErr
			}
			return connectionID, nil
		}
		if err != nil {
			if cancelErr := getCancelErr(); cancelErr != nil {
				return connectionID, cancelErr
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return connectionID, ctx.Err()
			}
			if errors.Is(ctx.Err(), context.Canceled) && status.Code(err) == codes.Canceled {
				return connectionID, nil
			}
			return connectionID, err
		}
		if c, ok := any(t).(connectionIDer); ok {
			if id := c.GetConnectionID(); id != "" {
				connectionID = id
			}
		}
		if r != nil {
			if p, ok := any(t).(grpcutil.Printable); ok && p.GetMessage() != "" {
				r.Write(p.GetMessage())
			}
		}
	}
}
