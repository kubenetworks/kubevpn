package cmds

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

type streamTestService interface{ Exchange(grpc.ServerStream) error }
type streamTestServiceFunc func(grpc.ServerStream) error

func (f streamTestServiceFunc) Exchange(stream grpc.ServerStream) error { return f(stream) }

type streamTestMode int

const (
	ackCancel streamTestMode = iota
	remoteCancel
	hangAfterCancel
	normalEOF
)

func startStreamTestServer(t *testing.T, mode streamTestMode) (func(context.Context) (grpc.ClientStream, error), <-chan struct{}) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	cancelSeen := make(chan struct{}, 1)
	clientDesc := &grpc.StreamDesc{StreamName: "Exchange", ServerStreams: true, ClientStreams: true}
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.Stream",
		HandlerType: (*streamTestService)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName: "Exchange", ServerStreams: true, ClientStreams: true,
			Handler: func(srv any, stream grpc.ServerStream) error {
				return srv.(streamTestService).Exchange(stream)
			},
		}},
	}, streamTestServiceFunc(func(stream grpc.ServerStream) error {
		var request rpc.ConnectRequest
		if err := stream.RecvMsg(&request); err != nil {
			return err
		}
		switch mode {
		case remoteCancel:
			return status.Error(codes.Canceled, "remote canceled")
		case normalEOF:
			return nil
		}
		var cancel rpc.Cancel
		if err := stream.RecvMsg(&cancel); err != nil {
			return err
		}
		cancelSeen <- struct{}{}
		if mode == hangAfterCancel {
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		return status.Error(codes.Canceled, "local cancel acknowledged")
	}))
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.DialContext(context.Background(), "bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); server.Stop(); _ = listener.Close() })
	return func(ctx context.Context) (grpc.ClientStream, error) {
		return conn.NewStream(ctx, clientDesc, "/test.Stream/Exchange")
	}, cancelSeen
}

func TestRunRPCStream_LocalCancelSendsExplicitMessage(t *testing.T) {
	open, cancelSeen := startStreamTestServer(t, ackCancel)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](ctx, open, &rpc.ConnectRequest{}, io.Discard)
	if err != nil {
		t.Fatalf("local cancel returned %v", err)
	}
	select {
	case <-cancelSeen:
	case <-time.After(time.Second):
		t.Fatal("daemon did not receive explicit rpc.Cancel")
	}
}

func TestRunRPCStream_RemoteCanceledIsError(t *testing.T) {
	open, _ := startStreamTestServer(t, remoteCancel)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](ctx, open, &rpc.ConnectRequest{}, io.Discard)
	if status.Code(err) != codes.Canceled {
		t.Fatalf("remote cancel error = %v", err)
	}
}

func TestRunRPCStream_CancelTimeoutForcesStreamClosed(t *testing.T) {
	open, _ := startStreamTestServer(t, hangAfterCancel)
	previous := streamCancelTimeout
	streamCancelTimeout = 20 * time.Millisecond
	t.Cleanup(func() { streamCancelTimeout = previous })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](ctx, open, &rpc.ConnectRequest{}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancel timeout error = %v", err)
	}
}

func TestRunRPCStream_NormalEOFDoesNotSendCancel(t *testing.T) {
	open, cancelSeen := startStreamTestServer(t, normalEOF)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](ctx, open, &rpc.ConnectRequest{}, io.Discard)
	if err != nil {
		t.Fatalf("normal EOF returned %v", err)
	}
	select {
	case <-cancelSeen:
		t.Fatal("normal EOF unexpectedly sent rpc.Cancel")
	default:
	}
}
