package http2_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/http2"
	native "github.com/alvarorichard/enetx-http/internal/http2"
)

type rejectingFacadePool struct {
	address string
	err     error
}

func (p *rejectingFacadePool) GetClientConn(_ *http.Request, address string) (*http2.ClientConn, error) {
	p.address = address
	return nil, p.err
}

func (*rejectingFacadePool) MarkDead(*http2.ClientConn) {}

func TestFacadeCustomPoolKeepsAuthorityAndOwnership(t *testing.T) {
	previous := native.VerboseLogs
	http2.SetVerboseLogs(true)
	defer http2.SetVerboseLogs(previous)

	for _, tc := range []struct{ url, address string }{
		{"https://example.com/", "example.com:443"},
		{"http://example.com/", "example.com:80"},
		{"https://bücher.example:8443/", "xn--bcher-kva.example:8443"},
		{"https://[::1]/", "[::1]:443"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			sentinel := errors.New("custom pool refused the connection")
			pool := &rejectingFacadePool{err: sentinel}
			transport := &http2.Transport{ConnPool: pool, AllowHTTP: true}
			request, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}

			response, err := transport.RoundTrip(request)
			if response != nil || !errors.Is(err, sentinel) || pool.address != tc.address {
				t.Fatalf("custom pool contract changed: address=%q response=%v err=%v", pool.address, response, err)
			}

			if transport.HasHTTP2Connection(request) || transport.HTTP2Connections() != nil {
				t.Fatal("transport claimed ownership of a custom pool")
			}

			if err := transport.Preconnect(request); !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("custom pool preparation did not report unsupported: %v", err)
			}
		})
	}
}

func TestFacadeReadFrameHeaderPreservesFramingAndErrors(t *testing.T) {
	// RFC 9113 section 6.7: PING has an eight-byte payload on stream zero.
	raw := []byte{0, 0, 8, 6, 1, 0, 0, 0, 0}
	header, err := http2.ReadFrameHeader(bytes.NewReader(raw))
	if err != nil || header.Length != 8 || header.Type != http2.FramePing || header.Flags != http2.FlagPingAck || header.StreamID != 0 {
		t.Fatalf("frame header changed: %+v %v", header, err)
	}

	for _, data := range [][]byte{nil, raw[:8]} {
		want := io.ErrUnexpectedEOF
		if len(data) == 0 {
			want = io.EOF
		}

		if _, err := http2.ReadFrameHeader(bytes.NewReader(data)); !errors.Is(err, want) {
			t.Fatalf("truncated header lost reader cause: %v", err)
		}
	}
}

func TestFacadeInvalidPriorityClosesUnpublishedConnection(t *testing.T) {
	for _, stream := range []uint32{0, 2, 0x7fffffff} {
		client, peer := net.Pipe()
		defer client.Close()
		defer peer.Close()
		if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}

		transport := &http2.Transport{PriorityFrames: []http2.PriorityFrame{{StreamID: stream}}}
		connection, err := transport.NewClientConn(client)
		if connection != nil || err == nil || !strings.Contains(err.Error(), "priority stream ID") {
			client.Close()
			peer.Close()
			t.Fatalf("invalid prelude was published: stream=%d connection=%v err=%v", stream, connection, err)
		}

		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			peer.Close()
			t.Fatalf("failed connection retained its underlying socket: %v", err)
		}

		peer.Close()
	}
}
