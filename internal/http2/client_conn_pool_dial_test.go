package http2

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// A fresh dial uses the same native pool policy as a handed-off connection.
// The embedded configuration supplies the explicit keep-alive choice; the
// remaining transport settings retain their native zero defaults.
type idlePoolDialConfig struct{ idlePoolConfig }

func (idlePoolDialConfig) MaxHeaderListSize() int64             { return 0 }
func (idlePoolDialConfig) MaxResponseHeaderBytes() int64        { return 0 }
func (idlePoolDialConfig) DisableCompression() bool             { return false }
func (idlePoolDialConfig) ExpectContinueTimeout() time.Duration { return 0 }
func (idlePoolDialConfig) ResponseHeaderTimeout() time.Duration { return 0 }
func (idlePoolDialConfig) IdleConnTimeout() time.Duration       { return 0 }
func (idlePoolDialConfig) HTTP2Config() Config                  { return Config{} }

func TestNoKeepAliveFreshDialRetiresConcurrentUnusedAdmission(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	if err := client.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	drained := make(chan struct{})
	go func() {
		io.Copy(io.Discard, peer)
		close(drained)
	}()
	transport := NewTransport(idlePoolDialConfig{idlePoolConfig{disabled: true}})
	pool := transport.connPool.clientConnPool
	unusedSocket := new(idlePoolSocket)
	unused := &ClientConn{t: transport, tconn: unusedSocket,
		streams: make(map[uint32]*clientStream), nextStreamID: 1, maxConcurrentStreams: 100, singleUse: true}
	transport.transportTestHooks = &transportTestHooks{newclientconn: func(cc *ClientConn) {
		cc.tconn = client
		// A concurrent TLS handoff admits an unused connection after this
		// request's cache miss and before its newly dialed session is reserved.
		pool.mu.Lock()
		pool.addConnLocked("fixture:443", unused)
		pool.mu.Unlock()
	}}
	selected, err := pool.getClientConn(&ClientRequest{Context: context.Background()}, "fixture:443", dialOnMiss)
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Close()

	if selected == unused || selected.streamsReserved != 1 || selected.closed {
		t.Fatal("fresh-dial admission lost the selected request's reservation")
	}

	if unusedSocket.closes.Load() != 1 {
		t.Fatalf("fresh-dial admission retained %d unused sockets; want the single unused socket closed", 1-unusedSocket.closes.Load())
	}

	pool.mu.Lock()
	remaining := append([]*ClientConn(nil), pool.conns["fixture:443"]...)
	pool.mu.Unlock()
	usable := 0
	for _, connection := range remaining {
		if connection.CanTakeNewRequest() {
			usable++
			if connection != selected {
				t.Fatal("a closed unused connection remained reusable")
			}
		}
	}
	if usable != 1 {
		t.Fatalf("usable pooled sessions=%d, want the reserved selected session", usable)
	}
	// The real unused session's read loop removes its closed pool entry.
	// This worker-free socket fixture owns that final registry cleanup.
	pool.MarkDead(unused)

	selected.Close()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the selected session leaked its socket writer")
	}
}
