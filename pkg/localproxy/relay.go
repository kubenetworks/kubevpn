package localproxy

import (
	"io"
	"net"
	"sync"
)

var relayCopyBufferSize = 32 * 1024

type readerOnly struct{ io.Reader }

type writerOnly struct{ io.Writer }

func copyRelayBuffer(dst io.Writer, src io.Reader, size int) {
	_, _ = io.CopyBuffer(writerOnly{dst}, readerOnly{src}, make([]byte, size))
}

func relayConns(left, right net.Conn) {
	var wg sync.WaitGroup
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		copyRelayBuffer(dst, src, relayCopyBufferSize)
		if tcp, ok := dst.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}

	wg.Add(2)
	go copyHalf(left, right)
	go copyHalf(right, left)
	wg.Wait()
}
