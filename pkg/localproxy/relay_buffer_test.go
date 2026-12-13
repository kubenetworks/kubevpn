package localproxy

import (
	"bytes"
	"io"
	"testing"
)

type relayFastPathReader struct {
	data    []byte
	maxRead int
}

func (r *relayFastPathReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	r.maxRead = max(r.maxRead, len(p))
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *relayFastPathReader) WriteTo(io.Writer) (int64, error) {
	panic("WriterTo bypassed the explicit buffer")
}

type relayFastPathWriter struct {
	bytes.Buffer
}

func (w *relayFastPathWriter) ReadFrom(io.Reader) (int64, error) {
	panic("ReaderFrom bypassed the explicit buffer")
}

func TestCopyRelayBufferUsesRequestedSizeAndSuppressesFastPaths(t *testing.T) {
	src := &relayFastPathReader{data: bytes.Repeat([]byte{0x5a}, 100)}
	dst := &relayFastPathWriter{}
	copyRelayBuffer(dst, src, 16)
	if src.maxRead != 16 {
		t.Fatalf("maximum read size = %d, expected 16", src.maxRead)
	}
	if !bytes.Equal(dst.Bytes(), bytes.Repeat([]byte{0x5a}, 100)) {
		t.Fatal("relayed payload differs from source")
	}
}
