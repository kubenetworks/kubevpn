package localproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xproxy "golang.org/x/net/proxy"
)

const proxyBenchChunkSize = 32 * 1024

var proxyBenchIOTimeout = 30 * time.Second

type proxyBenchConnector struct{ addr string }

func (c proxyBenchConnector) Connect(ctx context.Context, _ string, _ int) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", c.addr)
}

type proxyBenchSink struct {
	addr        string
	listener    net.Listener
	echo        bool
	received    atomic.Int64
	wg          sync.WaitGroup
	closeOnce   sync.Once
	mu          sync.Mutex
	connections map[net.Conn]struct{}
	closed      bool
}

func newProxyBenchSink(tb testing.TB, echo bool) *proxyBenchSink {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &proxyBenchSink{
		addr:        ln.Addr().String(),
		listener:    ln,
		echo:        echo,
		connections: make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.accept()
	tb.Cleanup(s.Close)
	return s
}

func (s *proxyBenchSink) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = true
		_ = s.listener.Close()
		for conn := range s.connections {
			_ = conn.Close()
		}
	})
	s.wg.Wait()
}

func (s *proxyBenchSink) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.connections[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer func() {
				_ = conn.Close()
				s.mu.Lock()
				delete(s.connections, conn)
				s.mu.Unlock()
			}()
			buf := make([]byte, proxyBenchChunkSize)
			for {
				n, readErr := conn.Read(buf)
				if n > 0 {
					s.received.Add(int64(n))
					if s.echo && writeProxyBenchAll(conn, buf[:n]) != nil {
						return
					}
				}
				if readErr != nil {
					return
				}
			}
		}()
	}
}

func TestProxyBenchSinkCleanupClosesAcceptedConnections(t *testing.T) {
	var client net.Conn
	var watchdog *time.Timer
	var watchdogFired atomic.Bool
	t.Cleanup(func() {
		if watchdog != nil {
			watchdog.Stop()
		}
		if client != nil {
			_ = client.Close()
		}
		if watchdogFired.Load() {
			t.Error("sink cleanup required the client watchdog to unblock")
		}
	})

	sink := newProxyBenchSink(t, false)
	conn, err := net.DialTimeout("tcp", sink.addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client = conn
	watchdog = time.AfterFunc(time.Second, func() {
		watchdogFired.Store(true)
		_ = conn.Close()
	})

	if err = writeProxyBenchAll(conn, []byte{1}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for sink.received.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := sink.received.Load(); got != 1 {
		t.Fatalf("sink received %d bytes, expected 1", got)
	}
	// The client remains open. Sink cleanup must close the accepted server side.
}

func startProxyBenchServer(b *testing.B, protocol string, connector Connector) string {
	b.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		switch protocol {
		case "socks5":
			_ = serveSOCKS5(ctx, ln, connector)
		case "http-connect":
			_ = serveHTTPConnect(ctx, ln, connector)
		default:
			panic("unknown benchmark protocol " + protocol)
		}
	}()
	b.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

type proxyBenchDialer struct{}

func (proxyBenchDialer) Dial(network, addr string) (net.Conn, error) {
	conn, err := net.DialTimeout(network, addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if err = conn.SetDeadline(time.Now().Add(proxyBenchIOTimeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func dialProxyBench(protocol, proxyAddr, targetAddr string) (net.Conn, error) {
	var conn net.Conn
	switch protocol {
	case "socks5":
		dialer, err := xproxy.SOCKS5("tcp", proxyAddr, nil, proxyBenchDialer{})
		if err != nil {
			return nil, err
		}
		conn, err = dialer.Dial("tcp", targetAddr)
		if err != nil {
			return nil, err
		}
	case "http-connect":
		var err error
		conn, err = (proxyBenchDialer{}).Dial("tcp", proxyAddr)
		if err != nil {
			return nil, err
		}
		if _, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr, targetAddr); err != nil {
			_ = conn.Close()
			return nil, err
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = conn.Close()
			return nil, fmt.Errorf("CONNECT status %s", resp.Status)
		}
	default:
		return nil, fmt.Errorf("unknown benchmark protocol %s", protocol)
	}
	_ = conn.SetDeadline(time.Now().Add(proxyBenchIOTimeout))
	return conn, nil
}

func TestDialProxyBenchHandshakeTimeout(t *testing.T) {
	originalTimeout := proxyBenchIOTimeout
	proxyBenchIOTimeout = 50 * time.Millisecond
	t.Cleanup(func() { proxyBenchIOTimeout = originalTimeout })

	for _, protocol := range []string{"socks5", "http-connect"} {
		t.Run(protocol, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			accepted := make(chan net.Conn, 1)
			acceptDone := make(chan struct{})
			go func() {
				defer close(acceptDone)
				conn, acceptErr := ln.Accept()
				if acceptErr == nil {
					accepted <- conn
				}
			}()
			t.Cleanup(func() {
				_ = ln.Close()
				<-acceptDone
				select {
				case conn := <-accepted:
					_ = conn.Close()
				default:
				}
			})

			type dialResult struct {
				conn net.Conn
				err  error
			}
			resultCh := make(chan dialResult, 1)
			start := time.Now()
			go func() {
				conn, dialErr := dialProxyBench(protocol, ln.Addr().String(), "example.com:80")
				resultCh <- dialResult{conn: conn, err: dialErr}
			}()

			select {
			case result := <-resultCh:
				if result.conn != nil {
					_ = result.conn.Close()
				}
				if result.err == nil {
					t.Fatal("expected stalled handshake to fail")
				}
				if elapsed := time.Since(start); elapsed >= time.Second {
					t.Fatalf("stalled handshake returned after %s", elapsed)
				}
			case <-time.After(time.Second):
				t.Fatal("stalled handshake did not return within 1s")
			}
		})
	}
}

func writeProxyBenchAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func BenchmarkProxyOutThroughput(b *testing.B) {
	for _, mode := range []string{"host-egress", "cluster-connector"} {
		for _, protocol := range []string{"socks5", "http-connect"} {
			for _, flows := range []int{1, 8} {
				b.Run(fmt.Sprintf("%s/%s/flows=%d", mode, protocol, flows), func(b *testing.B) {
					sink := newProxyBenchSink(b, false)
					var connector Connector
					target := sink.addr
					if mode == "host-egress" {
						connector = NewHostConnector()
					} else {
						connector = proxyBenchConnector{addr: sink.addr}
						target = "service.default.svc.cluster.local:80"
					}
					proxyAddr := startProxyBenchServer(b, protocol, connector)

					conns := make([]net.Conn, flows)
					defer func() {
						for _, conn := range conns {
							if conn != nil {
								_ = conn.Close()
							}
						}
					}()
					for i := range conns {
						conn, err := dialProxyBench(protocol, proxyAddr, target)
						if err != nil {
							b.Fatal(err)
						}
						conns[i] = conn
					}

					chunk := make([]byte, proxyBenchChunkSize)
					var remaining atomic.Int64
					remaining.Store(int64(b.N))
					errCh := make(chan error, flows)
					var writers sync.WaitGroup
					b.SetBytes(proxyBenchChunkSize)
					b.ReportAllocs()
					b.ResetTimer()
					for _, conn := range conns {
						writers.Add(1)
						go func() {
							defer writers.Done()
							for remaining.Add(-1) >= 0 {
								if err := writeProxyBenchAll(conn, chunk); err != nil {
									errCh <- err
									return
								}
							}
						}()
					}
					writers.Wait()
					close(errCh)
					for err := range errCh {
						if err != nil {
							b.Fatal(err)
						}
					}

					expected := int64(b.N) * proxyBenchChunkSize
					deadline := time.Now().Add(30 * time.Second)
					for sink.received.Load() < expected && time.Now().Before(deadline) {
						time.Sleep(time.Millisecond)
					}
					b.StopTimer()
					if got := sink.received.Load(); got != expected {
						b.Fatalf("sink received %d bytes, expected %d", got, expected)
					}
				})
			}
		}
	}
}

func BenchmarkProxyOutConnect(b *testing.B) {
	for _, mode := range []string{"host-egress", "cluster-connector"} {
		for _, protocol := range []string{"socks5", "http-connect"} {
			b.Run(mode+"/"+protocol, func(b *testing.B) {
				sink := newProxyBenchSink(b, true)
				var connector Connector
				target := sink.addr
				if mode == "host-egress" {
					connector = NewHostConnector()
				} else {
					connector = proxyBenchConnector{addr: sink.addr}
					target = "service.default.svc.cluster.local:80"
				}
				proxyAddr := startProxyBenchServer(b, protocol, connector)
				payload := make([]byte, 64)
				latencies := make([]time.Duration, b.N)
				b.SetBytes(64)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					conn, err := dialProxyBench(protocol, proxyAddr, target)
					if err == nil {
						err = writeProxyBenchAll(conn, payload)
					}
					if err == nil {
						_, err = io.ReadFull(conn, payload)
					}
					if conn != nil {
						_ = conn.Close()
					}
					if err != nil {
						b.Fatal(err)
					}
					latencies[i] = time.Since(start)
				}
				b.StopTimer()
				sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
				b.ReportMetric(float64(proxyBenchPercentile(latencies, 0.95))/float64(time.Microsecond), "request-p95-us")
				b.ReportMetric(float64(proxyBenchPercentile(latencies, 0.99))/float64(time.Microsecond), "request-p99-us")
			})
		}
	}
}

func proxyBenchPercentile(values []time.Duration, percentile float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	index := int(float64(len(values)-1)*percentile + 0.5)
	return values[index]
}
