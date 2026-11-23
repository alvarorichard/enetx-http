package http2_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/http2"
	"golang.org/x/net/http2/hpack"
)

type initialPeerObservation struct {
	headers []hpack.HeaderField
	block   []byte
	data    []byte
	sizes   []int
	acks    int
	err     error
}

func initialSettingsPeer(listener net.Listener, observed chan<- initialPeerObservation) {
	var got initialPeerObservation
	defer func() { observed <- got }()
	conn, err := listener.Accept()
	if err != nil {
		got.err = err
		return
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	preface := make([]byte, len(http2.ClientPreface))
	if _, got.err = io.ReadFull(conn, preface); got.err != nil {
		return
	}
	if string(preface) != http2.ClientPreface {
		got.err = errors.New("missing HTTP/2 preface")
		return
	}
	fr := http2.NewFramer(conn, conn)
	fr.SetMaxReadFrameSize(1<<24 - 1)
	var stream uint32
	wireSent := false
	for {
		frame, err := fr.ReadFrame()
		if err == io.EOF {
			return
		}
		if err != nil {
			got.err = err
			return
		}
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if f.IsAck() {
				if !wireSent {
					got.err = errors.New("client acknowledged settings before any wire SETTINGS")
					return
				}
				got.acks++
			}
		case *http2.HeadersFrame:
			stream = f.StreamID
			got.block = append(got.block, f.HeaderBlockFragment()...)
			if !f.HeadersEnded() {
				got.err = errors.New("unexpected fragmented small request header")
				return
			}
			// Before first HEADERS the peer sends nothing. A decoder limited
			// to zero proves the first real HPACK block respected the hook.
			got.headers, got.err = hpack.NewDecoder(0, nil).DecodeFull(got.block)
			if got.err != nil {
				return
			}
			if got.err = fr.WriteSettings(); got.err != nil {
				return
			}
			wireSent = true
			if got.err = fr.WriteSettingsAck(); got.err != nil {
				return
			}
		case *http2.DataFrame:
			got.sizes = append(got.sizes, len(f.Data()))
			got.data = append(got.data, f.Data()...)
			if f.StreamEnded() {
				var encoded bytes.Buffer
				encoder := hpack.NewEncoder(&encoded)
				encoder.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
				encoder.WriteField(hpack.HeaderField{Name: "content-length", Value: "2"})
				if got.err = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: stream, BlockFragment: encoded.Bytes(), EndHeaders: true}); got.err != nil {
					return
				}
				if got.err = fr.WriteData(stream, true, []byte("ok")); got.err != nil {
					return
				}
			}
		}
	}
}

type initialPeerBody struct {
	reader *bytes.Reader
	reads  atomic.Int32
	closes atomic.Int32
}

func (b *initialPeerBody) Read(p []byte) (int, error) { b.reads.Add(1); return b.reader.Read(p) }
func (b *initialPeerBody) Close() error               { b.closes.Add(1); return nil }

func TestInitialPeerSettingsFirstHeadersBodyAndPublicAdapters(t *testing.T) {
	payload := bytes.Repeat([]byte{'x'}, 40960)
	fields := []hpack.HeaderField{
		{Name: ":authority", Value: "settings.example"}, {Name: ":method", Value: "POST"},
		{Name: ":path", Value: "/"}, {Name: ":scheme", Value: "http"},
		{Name: "content-length", Value: "40960"}, {Name: "user-agent", Value: "initial-peer-settings"},
		{Name: "x-repeat", Value: "same"},
	}
	var exact uint32
	for _, field := range fields {
		exact += field.Size()
	}
	for _, native := range []bool{false, true} {
		for _, limit := range []uint32{0, exact - 1, exact, exact + 1} {
			t.Run(fmt.Sprintf("native%t/limit%d", native, limit), func(t *testing.T) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				observed := make(chan initialPeerObservation, 1)
				go initialSettingsPeer(listener, observed)
				var calls atomic.Int32
				initial := func(conn net.Conn) ([]http2.Setting, error) {
					calls.Add(1)
					if conn.RemoteAddr().String() != listener.Addr().String() {
						t.Error("callback did not receive the actual dialed connection")
					}
					return []http2.Setting{{ID: http2.SettingHeaderTableSize, Val: 0},
						{ID: http2.SettingMaxFrameSize, Val: 32768}, {ID: http2.SettingInitialWindowSize, Val: 1<<31 - 1},
						{ID: http2.SettingMaxHeaderListSize, Val: limit}}, nil
				}
				dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
				}
				var transport http.RoundTripper
				var closeIdle func()
				if native {
					protocols := new(http.Protocols)
					protocols.SetUnencryptedHTTP2(true)
					t := &http.Transport{Protocols: protocols, DisableCompression: true, DialContext: dial,
						HTTP2: &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{InitialPeerSettings: initial}}}
					transport, closeIdle = t, t.CloseIdleConnections
				} else {
					t := &http2.Transport{AllowHTTP: true, DisableCompression: true, InitialPeerSettings: initial,
						DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
							return dial(ctx, network, addr)
						}}
					transport, closeIdle = t, t.CloseIdleConnections
				}
				defer closeIdle()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				body := &initialPeerBody{reader: bytes.NewReader(payload)}
				request, _ := http.NewRequestWithContext(ctx, "POST", "http://settings.example/", body)
				request.ContentLength = int64(len(payload))
				request.Header = http.Header{"User-Agent": {"initial-peer-settings"}, "X-Repeat": {"same"}}
				before := request.Header.Clone()
				response, err := transport.RoundTrip(request)
				rejected := limit < exact
				if rejected {
					if err == nil || !strings.Contains(err.Error(), "header list larger") || body.reads.Load() != 0 || body.closes.Load() != 1 {
						t.Fatalf("initial header limit did not reject before body: err=%v reads=%d closes=%d", err, body.reads.Load(), body.closes.Load())
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					data, err := io.ReadAll(response.Body)
					response.Body.Close()
					if err != nil || string(data) != "ok" {
						t.Fatalf("response body=%q err=%v", data, err)
					}
				}
				closeIdle()
				select {
				case got := <-observed:
					if got.err != nil {
						t.Fatal(got.err)
					}
					if rejected {
						if len(got.block) != 0 || len(got.data) != 0 || got.acks != 0 {
							t.Fatal("rejected request wrote HEADERS/body or synthetic ACK")
						}
					} else if len(got.block) == 0 || got.block[0] != 0x20 || !bytes.Equal(got.data, payload) ||
						!reflect.DeepEqual(got.sizes, []int{32768, 8192}) || got.acks != 1 {
						t.Fatalf("initial settings not honored on first real request: HPACK=%x sizes=%v bytes=%d ACKs=%d", got.block, got.sizes, len(got.data), got.acks)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if calls.Load() != 1 || !reflect.DeepEqual(before, request.Header) {
					t.Fatal("connection callback repeated or original request headers changed")
				}
			})
		}
	}
}

func TestInitialPeerSettingsPublicErrorsCloseUnsentBody(t *testing.T) {
	sentinel := errors.New("authenticated peer settings unavailable")
	for _, native := range []bool{false, true} {
		for _, invalid := range []bool{false, true} {
			t.Run(fmt.Sprintf("native%t/invalid%t", native, invalid), func(t *testing.T) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				output := make(chan []byte, 1)
				go func() {
					conn, err := listener.Accept()
					if err != nil {
						output <- nil
						return
					}
					defer conn.Close()
					conn.SetReadDeadline(time.Now().Add(5 * time.Second))
					data, _ := io.ReadAll(conn)
					output <- data
				}()
				var calls atomic.Int32
				initial := func(net.Conn) ([]http2.Setting, error) {
					calls.Add(1)
					if invalid {
						return []http2.Setting{{ID: http2.SettingInitialWindowSize, Val: 1 << 31}}, nil
					}
					return nil, sentinel
				}
				dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
				}
				var transport http.RoundTripper
				if native {
					protocols := new(http.Protocols)
					protocols.SetUnencryptedHTTP2(true)
					t := &http.Transport{Protocols: protocols, DialContext: dial,
						HTTP2: &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{InitialPeerSettings: initial}}}
					defer t.CloseIdleConnections()
					transport = t
				} else {
					t := &http2.Transport{AllowHTTP: true, InitialPeerSettings: initial,
						DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
							return dial(ctx, network, addr)
						}}
					defer t.CloseIdleConnections()
					transport = t
				}
				body := &initialPeerBody{reader: bytes.NewReader([]byte("unread"))}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, "POST", "http://settings.example/", body)
				req.ContentLength = 6
				resp, err := transport.RoundTrip(req)
				want := sentinel
				if invalid {
					want = http2.ConnectionError(http2.ErrCodeFlowControl)
				}
				if resp != nil || !errors.Is(err, want) || body.reads.Load() != 0 || body.closes.Load() != 1 || calls.Load() != 1 {
					t.Fatalf("initialization error ownership: response=%v err=%v reads=%d closes=%d calls=%d", resp != nil, err, body.reads.Load(), body.closes.Load(), calls.Load())
				}
				select {
				case data := <-output:
					if len(data) != 0 {
						t.Fatalf("failed initialization wrote %d HTTP bytes", len(data))
					}
				case <-ctx.Done():
					t.Fatal("failed initialization did not close its connection")
				}
			})
		}
	}
}
