package http2

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
)

type idlePoolConfig struct {
	TransportConfig
	disabled bool
}

func (c idlePoolConfig) DisableKeepAlives() bool { return c.disabled }

type idlePoolSocket struct {
	net.Conn
	closes atomic.Int32
}

func (c *idlePoolSocket) Close() error { c.closes.Add(1); return nil }

// A TLS dial can add a connection just before its request chooses a different
// pooled session. With no idle timeout, an unused single-use socket otherwise
// outlives every completed request when keep-alives are disabled.
func TestNoKeepAliveAdmissionRetiresUnusedConnections(t *testing.T) {
	for _, mode := range []string{"retain", "unused", "reserved", "active"} {
		t.Run(mode, func(t *testing.T) {
			pool := &clientConnPool{}
			transport := &Transport{
				t1:       idlePoolConfig{disabled: mode != "retain"},
				connPool: noDialClientConnPool{pool},
			}
			pool.t = transport
			makeConn := func() (*ClientConn, *idlePoolSocket) {
				socket := new(idlePoolSocket)
				return &ClientConn{
					t: transport, tconn: socket, streams: make(map[uint32]*clientStream),
					nextStreamID: 1, maxConcurrentStreams: 100, singleUse: true,
				}, socket
			}
			selected, selectedSocket := makeConn()
			other, otherSocket := makeConn()
			switch mode {
			case "reserved":
				other.streamsReserved = 1
			case "active":
				other.streams[1] = new(clientStream)
				other.nextStreamID = 3
			}

			pool.conns = map[string][]*ClientConn{"fixture:443": {selected, other}}
			conn, err := pool.getClientConn(&ClientRequest{Context: context.Background()}, "fixture:443", noDialOnMiss)
			if err != nil || conn != selected {
				t.Fatalf("admission: conn=%p, error=%v", conn, err)
			}

			if selectedSocket.closes.Load() != 0 || selected.streamsReserved != 1 {
				t.Fatal("selected request lost its connection reservation")
			}

			wantClosed := int32(0)
			if mode == "unused" {
				wantClosed = 1
			}

			if got := otherSocket.closes.Load(); got != wantClosed {
				t.Fatalf("other socket closes=%d, want %d", got, wantClosed)
			}
		})
	}
}
