// Package vnc implements a WebSocket-to-TCP bridge (a Go reimplementation of
// websockify) so a browser running noVNC can talk to a guest VNC server.
package vnc

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// Upgrader negotiates the "binary" subprotocol used by noVNC.
var Upgrader = websocket.Upgrader{
	ReadBufferSize:  32 * 1024,
	WriteBufferSize: 32 * 1024,
	Subprotocols:    []string{"binary"},
	CheckOrigin:     func(*http.Request) bool { return true },
}

// Proxy upgrades the HTTP request to a WebSocket and pipes frames to the raw
// TCP target (host:port of a guest VNC server).
//
// Both failures here are reported to log, because neither is visible to the
// browser: the socket is already upgraded by the time the guest is dialled, so
// a target that refuses to connect looks to noVNC exactly like a desktop that
// is simply slow to paint — it sits on "Connecting…" forever. Without this the
// daemon said nothing at all, and a broken console left no trace anywhere.
func Proxy(w http.ResponseWriter, r *http.Request, target string, log io.Writer) {
	if log == nil {
		log = io.Discard
	}
	ws, err := Upgrader.Upgrade(w, r, nil)
	if err != nil {
		fmt.Fprintf(log, "vnc: %s: websocket upgrade failed: %v\n", target, err)
		return
	}
	defer ws.Close()

	conn, err := Dial(target)
	if err != nil {
		fmt.Fprintf(log, "vnc: %s: could not reach the guest's VNC server: %v\n", target, err)
		return
	}
	defer conn.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpConnToWS(conn, func(b []byte) error {
			return ws.WriteMessage(websocket.BinaryMessage, b)
		})
	}()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if _, err := conn.Write(data); err != nil {
			break
		}
	}
	conn.Close()
	<-done
}

// pumpConnToWS forwards conn -> WebSocket, coalescing trickle reads into
// fewer, larger messages. RFB traffic from a busy desktop arrives as a mix
// of bulk framebuffer updates (fill a read buffer instantly) and small
// damage/keyboard-adjacent packets; one WebSocket frame + flush per tiny
// read costs a syscall pair per packet and, under sustained motion, lets
// stale frames queue ahead of fresh ones. Accumulating up to coalesceMax
// bytes or coalesceWindow of latency bounds the added delay at 5ms while
// cutting message count by an order of magnitude at trickle rates. The
// browser -> guest direction in Proxy is deliberately NOT coalesced:
// input latency matters more than message count there.
const (
	coalesceMax    = 256 * 1024
	coalesceWindow = 5 * time.Millisecond
	pumpReadSize   = 64 * 1024
	pumpQueue      = 32
)

func pumpConnToWS(conn io.Reader, writeMsg func([]byte) error) {
	chunks := make(chan []byte, pumpQueue)
	go func() {
		defer close(chunks)
		buf := make([]byte, pumpReadSize)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case chunks <- cp:
				default:
					// Queue full: the guest is producing faster than the
					// browser drains. Block rather than drop bytes — RFB
					// is a byte stream and dropping corrupts the frame
					// protocol. Backpressure propagates to the guest's
					// socket buffers, which is where it belongs.
					chunks <- cp
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var pending []byte
	var timer *time.Timer
	var timerC <-chan time.Time
	flush := func() bool {
		if len(pending) == 0 {
			return true
		}
		if err := writeMsg(pending); err != nil {
			return false
		}
		pending = pending[:0]
		if timer != nil {
			timer.Stop()
			timerC = nil
		}
		return true
	}
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				flush()
				return
			}
			pending = append(pending, b...)
			if len(pending) >= coalesceMax {
				if !flush() {
					return
				}
			} else if timerC == nil {
				if timer == nil {
					timer = time.NewTimer(coalesceWindow)
				} else {
					timer.Reset(coalesceWindow)
				}
				timerC = timer.C
			}
		case <-timerC:
			timerC = nil
			if !flush() {
				return
			}
		}
	}
}
