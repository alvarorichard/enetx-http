package http2_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/alvarorichard/enetx-http"
	. "github.com/alvarorichard/enetx-http/internal/http2"
)

type initialSettingsBody struct {
	reader *bytes.Reader
	reads  atomic.Int32
	closes atomic.Int32
}

func (b *initialSettingsBody) Read(p []byte) (int, error) { b.reads.Add(1); return b.reader.Read(p) }
func (b *initialSettingsBody) Close() error               { b.closes.Add(1); return nil }

func TestInitialPeerSettingsConcurrencyCancellationResetAndReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		tc := newTestClientConn(t, func(conf *http.HTTP2Config) {
			conf.StrictMaxConcurrentRequests = true
			conf.Fingerprint = &http.HTTP2Fingerprint{InitialPeerSettings: func(net.Conn) ([]Setting, error) {
				calls.Add(1)
				return []Setting{{SettingMaxConcurrentStreams, 1}}, nil
			}}
		})
		tc.wantFrameType(FrameSettings)
		tc.wantFrameType(FrameWindowUpdate)
		req1 := Must(http.NewRequest("GET", "https://dummy.tld/", nil))
		rt1 := tc.roundTrip(req1)
		tc.wantFrameType(FrameHeaders) // No wire SETTINGS have arrived yet.
		tc.wantIdle()                  // Initial settings never generate an ACK.
		tc.writeSettings()             // An omitted limit must preserve the initial 1.
		tc.wantSettingsAck()
		tc.writeSettingsAck()
		tc.writeHeaders(HeadersFrameParam{StreamID: rt1.streamID(), EndHeaders: true,
			BlockFragment: tc.makeHeaderBlockFragment(":status", "200")})
		rt1.wantStatus(200)

		body := &initialSettingsBody{reader: bytes.NewReader([]byte("unread"))}
		req2 := Must(http.NewRequest("POST", "https://dummy.tld/", body))
		req2.ContentLength = 6
		rt2 := tc.roundTrip(req2)
		tc.wantIdle()
		if rt2.done() || body.reads.Load() != 0 {
			t.Fatal("second request escaped the inherited concurrency limit")
		}
		rt2.cancel()
		if !errors.Is(rt2.err(), context.Canceled) || body.reads.Load() != 0 || body.closes.Load() != 1 {
			t.Fatalf("queued cancellation failed ownership: err=%v reads=%d closes=%d", rt2.err(), body.reads.Load(), body.closes.Load())
		}
		tc.wantIdle() // A request without a stream must not send RST_STREAM.

		rt3 := tc.roundTrip(Must(http.NewRequest("GET", "https://dummy.tld/", nil)))
		tc.wantIdle()
		tc.writeData(rt1.streamID(), true, nil)
		rt1.wantBody(nil)
		tc.wantFrameType(FrameHeaders)
		tc.writeRSTStream(rt3.streamID(), ErrCodeCancel)
		if err := rt3.err(); err == nil {
			t.Fatal("peer reset did not fail the active request")
		}

		rt4 := tc.roundTrip(Must(http.NewRequest("GET", "https://dummy.tld/", nil)))
		tc.wantFrameType(FrameHeaders)
		tc.writeHeaders(HeadersFrameParam{StreamID: rt4.streamID(), EndHeaders: true, EndStream: true,
			BlockFragment: tc.makeHeaderBlockFragment(":status", "204")})
		rt4.wantStatus(204)
		rt4.wantBody(nil)
		if calls.Load() != 1 || !tc.cc.CanTakeNewRequest() {
			t.Fatal("initializer repeated or reset prevented reuse")
		}
	})
}

func TestInitialPeerSettingsZeroConcurrencyAndFlowUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newTestClientConn(t, func(conf *http.HTTP2Config) {
			conf.StrictMaxConcurrentRequests = true
			conf.Fingerprint = &http.HTTP2Fingerprint{InitialPeerSettings: func(net.Conn) ([]Setting, error) {
				return []Setting{{SettingMaxConcurrentStreams, 0}, {SettingInitialWindowSize, 0}}, nil
			}}
		})
		tc.greet()
		body := &initialSettingsBody{reader: bytes.NewReader([]byte("unread"))}
		req := Must(http.NewRequest("POST", "https://dummy.tld/", body))
		req.ContentLength = 6
		queued := tc.roundTrip(req)
		tc.wantIdle()
		if queued.done() || body.reads.Load() != 0 {
			t.Fatal("zero initial concurrency did not block the first request")
		}
		queued.cancel()
		if !errors.Is(queued.err(), context.Canceled) || body.closes.Load() != 1 {
			t.Fatal("canceling a zero-concurrency request failed to close its body")
		}

		rt := tc.roundTrip(Must(http.NewRequest("POST", "https://dummy.tld/", strings.NewReader("hello"))))
		tc.wantIdle()
		tc.writeSettings(Setting{SettingMaxConcurrentStreams, 1})
		tc.wantSettingsAck()
		tc.wantFrameType(FrameHeaders)
		tc.wantIdle() // Initial zero stream window still prevents DATA.
		tc.writeSettings(Setting{SettingInitialWindowSize, 1<<31 - 1})
		tc.wantSettingsAck()
		tc.wantData(wantData{streamID: rt.streamID(), endStream: true, size: 5, multiple: true})
		tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
			BlockFragment: tc.makeHeaderBlockFragment(":status", "204")})
		rt.wantStatus(204)
		rt.wantBody(nil)
	})
}

func TestInitialPeerSettingsInvalidWireWindowStillTerminates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newTestClientConn(t, func(conf *http.HTTP2Config) {
			conf.Fingerprint = &http.HTTP2Fingerprint{InitialPeerSettings: func(net.Conn) ([]Setting, error) {
				return []Setting{{SettingInitialWindowSize, 1<<31 - 1}}, nil
			}}
		})
		tc.greet()
		rt := tc.roundTrip(Must(http.NewRequest("GET", "https://dummy.tld/", nil)))
		tc.wantFrameType(FrameHeaders)
		tc.writeSettings(Setting{SettingInitialWindowSize, 1 << 31})
		tc.wantClosed() // No ACK is sent for the invalid wire SETTINGS.
		if !errors.Is(rt.err(), ConnectionError(ErrCodeFlowControl)) {
			t.Fatalf("invalid wire window lost its flow-control error: %v", rt.err())
		}
	})
}

func TestInitialPeerSettingsExtendedConnectWaitsForWire(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "rejected"
		if enabled {
			name = "accepted"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc := newTestClientConn(t, func(conf *http.HTTP2Config) {
					conf.Fingerprint = &http.HTTP2Fingerprint{InitialPeerSettings: func(net.Conn) ([]Setting, error) {
						return []Setting{{SettingEnableConnectProtocol, 1}}, nil
					}}
				})
				tc.wantFrameType(FrameSettings)
				tc.wantFrameType(FrameWindowUpdate)
				req := Must(http.NewRequest("CONNECT", "https://dummy.tld/", nil))
				req.Header.Set(":protocol", "websocket")
				rt := tc.roundTrip(req)
				tc.wantIdle()
				if rt.done() {
					t.Fatal("initial input released extended CONNECT before wire SETTINGS")
				}
				var val uint32
				if enabled {
					val = 1
				}
				tc.writeSettings(Setting{SettingEnableConnectProtocol, val})
				tc.wantSettingsAck()
				if !enabled {
					if err := rt.err(); err == nil || !strings.Contains(err.Error(), "not supported") {
						t.Fatalf("wire rejection did not override initial CONNECT: %v", err)
					}
					tc.wantIdle()
					return
				}
				tc.wantFrameType(FrameHeaders)
				tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
					BlockFragment: tc.makeHeaderBlockFragment(":status", "200")})
				rt.wantStatus(200)
				if _, err := io.ReadAll(rt.response().Body); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestInitialPeerSettingsWireZeroHeaderLimitAndEmptyTrailers(t *testing.T) {
	for _, trailerValue := range []string{"", "nonempty"} {
		t.Run("trailer="+trailerValue, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc := newTestClientConn(t)
				tc.greet()
				body := tc.newRequestBody()
				req := Must(http.NewRequest("POST", "https://dummy.tld/", body))
				req.Trailer = http.Header{"X-Later": nil}
				rt := tc.roundTrip(req)
				tc.wantFrameType(FrameHeaders)
				tc.writeSettings(Setting{SettingMaxHeaderListSize, 0})
				tc.wantSettingsAck()
				if trailerValue != "" {
					req.Trailer.Set("X-Later", trailerValue)
				}
				body.closeWithError(io.EOF)
				if trailerValue != "" {
					tc.wantRSTStream(rt.streamID(), ErrCodeCancel)
					pf := readFrame[*PingFrame](t, tc)
					tc.writePing(true, pf.Data)
					if !errors.Is(rt.err(), ErrRequestHeaderListSize) {
						t.Fatalf("nonempty trailers escaped the zero limit: %v", rt.err())
					}
				} else {
					tc.wantData(wantData{streamID: rt.streamID(), endStream: true, size: 0})
					tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
						BlockFragment: tc.makeHeaderBlockFragment(":status", "204")})
					rt.wantStatus(204)
					rt.wantBody(nil)
				}

				tracked := &initialSettingsBody{reader: bytes.NewReader([]byte("unread"))}
				next := Must(http.NewRequest("POST", "https://dummy.tld/", tracked))
				next.ContentLength = 6
				rejected := tc.roundTrip(next)
				if !errors.Is(rejected.err(), ErrRequestHeaderListSize) || tracked.reads.Load() != 0 || tracked.closes.Load() != 1 {
					t.Fatalf("wire zero did not reject before output/body: err=%v reads=%d closes=%d", rejected.err(), tracked.reads.Load(), tracked.closes.Load())
				}
				tc.wantIdle()
				if !tc.cc.CanTakeNewRequest() {
					t.Fatal("local header rejection retired an otherwise reusable connection")
				}
				tc.writeSettings(Setting{SettingMaxHeaderListSize, 4096})
				tc.wantSettingsAck()
				recovered := tc.roundTrip(Must(http.NewRequest("GET", "https://dummy.tld/", nil)))
				tc.wantFrameType(FrameHeaders)
				tc.writeHeaders(HeadersFrameParam{StreamID: recovered.streamID(), EndHeaders: true, EndStream: true,
					BlockFragment: tc.makeHeaderBlockFragment(":status", "204")})
				recovered.wantStatus(204)
				recovered.wantBody(nil)
			})
		})
	}
}
