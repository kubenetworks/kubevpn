package cmds

import (
	"context"
	"fmt"
	"io"
	"time"

	"google.golang.org/grpc"
)

var streamCancelTimeout = 30 * time.Second

func detachedCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

func runRPCStream[Req, Resp any](ctx context.Context, open func(context.Context) (grpc.ClientStream, error), req *Req, out io.Writer) (string, error) {
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stream, err := open(streamCtx)
	if err != nil {
		return "", err
	}
	if err := stream.SendMsg(req); err != nil {
		return "", fmt.Errorf("send daemon request: %w", err)
	}
	return printProgressStream[Resp](ctx, stream, out, cancel)
}
