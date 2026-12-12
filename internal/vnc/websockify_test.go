package vnc

import (
	"bytes"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// Trickle reads that land inside one coalesce window must merge into a
// single WebSocket message, with bytes preserved exactly and in order.
func TestPumpCoalescesTrickle(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()

	var msgs atomic.Int32
	var got bytes.Buffer
	done := make(chan struct{})
	go func() {
		pumpConnToWS(server, func(b []byte) error {
			msgs.Add(1)
			got.Write(b)
			return nil
		})
		close(done)
	}()

	// 20 small writes back-to-back: well inside the 5ms window.
	want := bytes.Repeat([]byte("abcdefghij"), 20)
	go func() {
		for i := 0; i < 20; i++ {
			client.Write([]byte("abcdefghij"))
		}
		client.Close()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("pump did not finish")
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("bytes corrupted: got %d bytes, want %d", got.Len(), len(want))
	}
	if n := msgs.Load(); n < 1 || n > 2 {
		t.Fatalf("trickle produced %d messages, want 1-2 after coalescing", n)
	}
}

// Bulk data at/above the coalesce cap flushes promptly at cap-sized
// messages rather than waiting for the window.
func TestPumpFlushesAtCap(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()

	var msgs atomic.Int32
	var sizes []int
	done := make(chan struct{})
	go func() {
		pumpConnToWS(server, func(b []byte) error {
			msgs.Add(1)
			sizes = append(sizes, len(b))
			return nil
		})
		close(done)
	}()

	payload := bytes.Repeat([]byte("x"), coalesceMax+1024)
	go func() {
		// net.Pipe is unbuffered: one goroutine must drain the pump's
		// reads while we write (the pump goroutine does that).
		client.Write(payload)
		client.Close()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("pump did not finish")
	}
	if len(sizes) == 0 {
		t.Fatal("no messages")
	}
	total := 0
	for _, s := range sizes {
		total += s
	}
	if total != len(payload) {
		t.Fatalf("total bytes %d, want %d", total, len(payload))
	}
	if sizes[0] < coalesceMax {
		t.Fatalf("first message %d bytes, want >= cap %d", sizes[0], coalesceMax)
	}
}
