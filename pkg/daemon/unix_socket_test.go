package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

func TestHttpOverUnix(t *testing.T) {
	const timeout = 5 * time.Second
	const responseBody = "hello over unix socket\n"

	temp, err := os.CreateTemp("", "kubevpn.socks")
	if err != nil {
		t.Fatal(err)
	}
	// Close the file handle before removing it: Windows refuses to delete a
	// file that still has an open handle (Linux allows unlinking open files).
	if err = temp.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(temp.Name()); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, responseBody); err != nil {
			t.Errorf("write response: %v", err)
		}
	})
	var h2Server http2.Server
	downgradingServer := &http.Server{
		Handler:           h2c.NewHandler(mux, &h2Server),
		ReadHeaderTimeout: timeout,
	}
	if err = http2.ConfigureServer(downgradingServer, &h2Server); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", temp.Name())
	if err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- downgradingServer.Serve(listener)
	}()
	t.Cleanup(func() {
		if err := downgradingServer.Close(); err != nil {
			t.Errorf("close HTTP server: %v", err)
		}
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("serve HTTP: %v", err)
			}
		case <-time.After(timeout):
			t.Error("timed out stopping HTTP server")
		}
		if err := os.Remove(temp.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("remove unix socket: %v", err)
		}
	})

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			return d.DialContext(ctx, "unix", temp.Name())
		},
	}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, Timeout: timeout}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://test/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()
	all, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected HTTP status: got %s, want %s", resp.Status, http.StatusText(http.StatusOK))
	}
	if string(all) != responseBody {
		t.Fatalf("unexpected response body: got %q, want %q", string(all), responseBody)
	}
}

func TestConnectionRefuse(t *testing.T) {
	ctx := context.Background()
	temp, err := os.CreateTemp("", "*.sock")
	if err != nil {
		t.Fatal(err)
	}
	_ = temp.Close()
	_ = os.Remove(temp.Name())

	socketPath := temp.Name()
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("Failed to listen on unix socket %s: %v", socketPath, err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	defer listener.Close()

	// 1) normal
	conn, err := grpc.Dial("unix:"+socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	healthClient := grpc_health_v1.NewHealthClient(conn)
	_, err = healthClient.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err == nil {
		t.Fatal("impossible")
	}
	t.Log(status.Code(err).String())
	t.Log(status.Convert(err).Message())

	// 2) close listener
	_ = conn.Close()
	_ = listener.Close()
	conn, err = grpc.Dial("unix:"+socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	healthClient = grpc_health_v1.NewHealthClient(conn)
	_, err = healthClient.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err == nil {
		t.Fatal("impossible")
	}
	t.Log(status.Code(err).String())
	t.Log(status.Convert(err).Message())

	// 3) remove unix socket file
	err = os.Remove(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	conn, err = grpc.Dial("unix:"+socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	healthClient = grpc_health_v1.NewHealthClient(conn)
	_, err = healthClient.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err == nil {
		t.Fatal("impossible")
	}
	t.Log(status.Code(err).String())
	t.Log(status.Convert(err).Message())
}
