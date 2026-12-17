package tunnel

import (
	"context"
	"io"
	"net"
	"sort"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func BenchmarkNetstackBufferClusterModes(b *testing.B) {
	benchmarkCrossClientModes(b, "cluster")
}

func BenchmarkNetstackBufferInterClientModes(b *testing.B) {
	benchmarkCrossClientModes(b, "crossclient")
}

func runNetstackBufferMixed(b *testing.B, dstIP string) {
	silenceDataPlaneLogs()
	for _, encrypted := range []bool{false, true} {
		transport := "rawTCP"
		if encrypted {
			transport = "TLS"
		}
		b.Run(transport+"/stats=on", func(b *testing.B) {
			h := newXClientHarnessMode(b, 0, encrypted, true, false)
			defer h.close()
			b.ReportAllocs()
			h.runMixed(b, dstIP)
		})
	}
}

func BenchmarkNetstackBufferClusterMixedModes(b *testing.B) {
	runNetstackBufferMixed(b, xclientCIP)
}

func BenchmarkNetstackBufferInterClientMixedModes(b *testing.B) {
	runNetstackBufferMixed(b, xclientBIP)
}

func runNetstackBufferConnect(b *testing.B, dstIP string) {
	silenceDataPlaneLogs()
	for _, encrypted := range []bool{false, true} {
		transport := "rawTCP"
		if encrypted {
			transport = "TLS"
		}
		b.Run(transport+"/stats=on", func(b *testing.B) {
			h := newXClientHarnessMode(b, 0, encrypted, true, false)
			defer h.close()
			ln := h.listen(b, func(c net.Conn) {
				_, _ = io.Copy(c, c)
			})
			addr := tcpip.FullAddress{
				NIC:  1,
				Addr: tcpip.AddrFromSlice(net.ParseIP(dstIP).To4()),
				Port: uint16(ln.Addr().(*net.TCPAddr).Port),
			}
			ctx, cancel := context.WithTimeout(h.ctx, 60*time.Second)
			defer cancel()
			latencies := make([]time.Duration, b.N)
			payload := make([]byte, 64)
			b.SetBytes(64)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				conn, err := gonet.DialContextTCP(ctx, h.clientA, addr, ipv4.ProtocolNumber)
				if err == nil {
					_, err = conn.Write(payload)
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
			b.ReportMetric(float64(latencies[int(float64(len(latencies)-1)*0.95+0.5)])/float64(time.Microsecond), "request-p95-us")
			b.ReportMetric(float64(latencies[int(float64(len(latencies)-1)*0.99+0.5)])/float64(time.Microsecond), "request-p99-us")
		})
	}
}

func BenchmarkNetstackBufferClusterConnect(b *testing.B) {
	runNetstackBufferConnect(b, xclientCIP)
}

func BenchmarkNetstackBufferInterClientConnect(b *testing.B) {
	runNetstackBufferConnect(b, xclientBIP)
}
