package wire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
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
	reader := newWireReaderSize(&stream, wireReadBufferSize)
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

func TestWireReaderInitializesLazily(t *testing.T) {
	source := &bytes.Buffer{}
	reader := newWireReaderSize(source, 4096)
	lazy, ok := reader.(*lazyWireReader)
	if !ok {
		t.Fatalf("buffered reader = %T, expected *lazyWireReader", reader)
	}
	if lazy.reader != source {
		t.Fatalf("reader initialized during construction with %T", lazy.reader)
	}

	if _, err := reader.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("first read error = %v, expected EOF", err)
	}
	buffered, ok := lazy.reader.(*bufio.Reader)
	if !ok {
		t.Fatalf("first read initialized %T, expected *bufio.Reader", lazy.reader)
	}
	if buffered.Size() != 4096 {
		t.Fatalf("buffer size = %d, expected 4096", buffered.Size())
	}
	if _, err := reader.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("second read error = %v, expected EOF", err)
	}
	if lazy.reader != buffered {
		t.Fatal("second read replaced the buffered reader")
	}
}

func TestWireReaderControlUsesDirectConnection(t *testing.T) {
	conn := &bytes.Buffer{}
	if got := newWireReaderSize(conn, 0); got != conn {
		t.Fatalf("direct reader = %T, expected original *bytes.Buffer", got)
	}
}

type ownerCloseConn struct {
	net.Conn
	close func() error
}

func (c *ownerCloseConn) Close() error {
	return c.close()
}

func TestWireConnViewReadLeavesCloseOnlyOwnerUnbuffered(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	rawOwner, err := NewConn(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}
	owner := rawOwner.(*Conn)
	owner.TakeOwnership()
	defer owner.Close()
	view := NewView(context.Background(), &ownerCloseConn{Conn: owner.Conn, close: owner.Close}, nil)

	ownerReader := owner.reader.(*lazyWireReader)
	viewReader := view.reader.(*lazyWireReader)
	if ownerReader.reader != owner.Conn || viewReader.reader != view.Conn {
		t.Fatal("constructing the owner/view pair initialized a read buffer")
	}

	payload := []byte("frame")
	writeDone := make(chan error, 1)
	go func() {
		buf := make([]byte, HeaderLen+len(payload))
		copy(buf[HeaderLen:], payload)
		writeDone <- WriteDatagram(server, buf, len(payload))
	}()
	got := make([]byte, len(payload))
	if _, err = io.ReadFull(view, got); err != nil {
		t.Fatal(err)
	}
	if err = <-writeDone; err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("payload = %q, expected %q", got, payload)
	}
	if _, ok := viewReader.reader.(*bufio.Reader); !ok {
		t.Fatalf("view read initialized %T, expected *bufio.Reader", viewReader.reader)
	}
	if ownerReader.reader != owner.Conn {
		t.Fatalf("view read also initialized the owner reader with %T", ownerReader.reader)
	}
	if err = owner.Close(); err != nil {
		t.Fatal(err)
	}
	if ownerReader.reader != owner.Conn {
		t.Fatalf("owner close initialized its reader with %T", ownerReader.reader)
	}
}
