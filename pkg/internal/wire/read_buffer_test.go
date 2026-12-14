package wire

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestWireReaderPreservesBufferedFrameSequence(t *testing.T) {
	var stream bytes.Buffer
	for _, payload := range [][]byte{[]byte("first"), []byte("second-frame")} {
		var header [2]byte
		binary.BigEndian.PutUint16(header[:], uint16(len(payload)))
		stream.Write(header[:])
		stream.Write(payload)
	}
	reader := newWireReader(&stream)
	for _, expected := range []string{"first", "second-frame"} {
		header := make([]byte, 2)
		if _, err := io.ReadFull(reader, header); err != nil {
			t.Fatal(err)
		}
		payload := make([]byte, int(binary.BigEndian.Uint16(header)))
		if _, err := io.ReadFull(reader, payload); err != nil {
			t.Fatal(err)
		}
		if string(payload) != expected {
			t.Fatalf("payload = %q, expected %q", payload, expected)
		}
	}
}

func TestWireReaderControlUsesDirectConnection(t *testing.T) {
	conn := &bytes.Buffer{}
	if got := newWireReaderSize(conn, 0); got != conn {
		t.Fatalf("direct reader = %T, expected original *bytes.Buffer", got)
	}
}
