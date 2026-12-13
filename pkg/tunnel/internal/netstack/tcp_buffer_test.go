package netstack

import "testing"

func TestNetstackCopyPoolUsesFixedSizeAndIndependentBuffers(t *testing.T) {
	first := netstackCopyPool.Get().([]byte)
	defer netstackCopyPool.Put(first)
	second := netstackCopyPool.Get().([]byte)
	defer netstackCopyPool.Put(second)
	if len(first) != netstackCopyBufferSize || len(second) != netstackCopyBufferSize {
		t.Fatalf("buffer lengths = %d, %d, expected %d", len(first), len(second), netstackCopyBufferSize)
	}
	if &first[0] == &second[0] {
		t.Fatal("two in-flight copy directions received the same buffer")
	}
}
