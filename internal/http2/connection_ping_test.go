package http2

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"testing"
	"testing/synctest"
)

// Retirement returns before waiting for ACK, but its probe must already be
// registered. Otherwise a delayed joining goroutine can run after the ACK and
// send a second PING for what was an outstanding payload at the call boundary.
func TestRetirementRegistersProbeBeforeReturning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wire bytes.Buffer
		writer := bufio.NewWriter(&wire)
		cc := &ClientConn{
			t: new(Transport), tconn: new(idlePoolSocket),
			bw: writer, fr: NewFramer(writer, nil),
			streams: map[uint32]*clientStream{1: {}},
			pings:   make(map[[8]byte]chan struct{}), readerDone: make(chan struct{}),
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		payload := [8]byte{}
		cc.Retire(ctx, &payload, false)
		cc.mu.Lock()
		first := cc.pings[payload]
		cc.mu.Unlock()
		if first == nil {
			t.Fatal("retirement returned before registering its probe")
		}

		cc.Retire(ctx, &payload, true)
		cc.mu.Lock()
		joined := cc.pings[payload]
		close(first)
		delete(cc.pings, payload)
		cc.mu.Unlock()
		if joined != first {
			t.Fatal("outstanding payload did not share its acknowledgement")
		}

		synctest.Wait()
		if cc.closed {
			t.Fatal("retirement interrupted the active response")
		}

		// After ACK, an explicit later call can request a new probe. This is
		// outstanding-payload sharing, not a permanent once-only PING policy.
		payload[0] = 1
		cc.Retire(ctx, &payload, false)
		cc.mu.Lock()
		next := cc.pings[payload]
		if next != nil {
			close(next)
			delete(cc.pings, payload)
		}
		cc.mu.Unlock()
		if next == nil {
			t.Fatal("later probe was not registered")
		}

		synctest.Wait()
		framer := NewFramer(nil, bytes.NewReader(wire.Bytes()))
		for _, want := range [][8]byte{{}, {1}} {
			frame, err := framer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}

			ping, ok := frame.(*PingFrame)
			if !ok || ping.IsAck() || ping.Data != want {
				t.Fatalf("frame=%v, want PING %x", frame, want)
			}
		}

		if _, err := framer.ReadFrame(); err != io.EOF {
			t.Fatalf("unexpected duplicate frame: %v", err)
		}
	})
}
