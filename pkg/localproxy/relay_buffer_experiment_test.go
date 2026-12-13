package localproxy

import (
	"os"
	"strconv"
	"testing"
)

func setRelayBufferBenchmarkSize(b *testing.B) {
	b.Helper()
	raw := os.Getenv("KUBEVPN_BENCH_RELAY_BUFFER_SIZE")
	kib, err := strconv.Atoi(raw)
	if err != nil {
		b.Fatalf("invalid KUBEVPN_BENCH_RELAY_BUFFER_SIZE %q: %v", raw, err)
	}
	switch kib {
	case 16, 32, 64, 128, 256, 512:
	default:
		b.Fatalf("unsupported relay buffer size %d KiB", kib)
	}
	previous := relayCopyBufferSize
	relayCopyBufferSize = kib * 1024
	b.Cleanup(func() { relayCopyBufferSize = previous })
}

func BenchmarkRelayBufferThroughput(b *testing.B) {
	setRelayBufferBenchmarkSize(b)
	BenchmarkProxyOutThroughput(b)
}

func BenchmarkRelayBufferConnect(b *testing.B) {
	setRelayBufferBenchmarkSize(b)
	BenchmarkProxyOutConnect(b)
}
