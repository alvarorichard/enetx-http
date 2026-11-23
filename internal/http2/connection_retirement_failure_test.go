package http2_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alvarorichard/enetx-http"
	. "github.com/alvarorichard/enetx-http/internal/http2"
)

func TestRetirementDeadlineClosesAnUnresponsiveActiveSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connection := newTestClientConn(t)
		connection.greet()
		request, err := http.NewRequest(http.MethodGet, "https://dummy.tld/", nil)
		if err != nil {
			t.Fatal(err)
		}

		roundTrip := connection.roundTrip(request)
		connection.wantFrameType(FrameHeaders)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		payload := [8]byte{1, 2, 3}
		connection.cc.Retire(ctx, &payload, false)
		ping := readFrame[*PingFrame](t, connection)
		if ping.Data != payload || ping.IsAck() {
			t.Fatalf("retirement did not send the selected probe: %v", ping)
		}

		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		// Native request cleanup cancels the outstanding stream before the
		// connection closes. Preserve that frame rather than discarding it.
		reset := readFrame[*RSTStreamFrame](t, connection)
		if reset.StreamID != roundTrip.streamID() || reset.ErrCode != ErrCodeCancel {
			t.Fatalf("unexpected deadline cleanup: %v", reset)
		}

		connection.wantClosed()
		if err := roundTrip.err(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unresponsive active request lost the probe deadline cause: %v", err)
		}
	})
}

func TestInvalidRequestPriorityDoesNotPublishHeaders(t *testing.T) {
	for _, dependency := range []uint32{1, 0x80000000} {
		synctest.Test(t, func(t *testing.T) {
			selected := dependency
			connection := newTestClientConn(t, func(transport *http.Transport) {
				transport.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
					HeaderPriority: func(http.HTTP2PriorityRequest) http.HTTP2PriorityParam {
						return http.HTTP2PriorityParam{StreamDep: selected, Weight: 15}
					},
				}}
			})
			connection.greet()
			request, err := http.NewRequest(http.MethodGet, "https://dummy.tld/", nil)
			if err != nil {
				t.Fatal(err)
			}

			roundTrip := connection.roundTrip(request)
			if err := roundTrip.err(); err == nil || !strings.Contains(err.Error(), "invalid stream dependency") {
				t.Fatalf("invalid priority reached header encoding: dependency=%d err=%v", dependency, err)
			}

			connection.wantIdle()
			// A per-request policy failure occurs before HEADERS. It must not
			// discard the healthy session; a later valid request can reuse it.
			selected = 0
			next := connection.roundTrip(request)
			headers := readFrame[*HeadersFrame](t, connection)
			if headers.Priority.StreamDep != 0 || headers.Priority.Weight != 15 {
				t.Fatalf("replacement request retained the invalid dependency: %v", headers.Priority)
			}

			connection.writeHeaders(HeadersFrameParam{StreamID: headers.StreamID, EndHeaders: true, EndStream: true,
				BlockFragment: connection.makeHeaderBlockFragment(":status", "200")})
			next.wantStatus(200)
		})
	}
}

func TestTrailerPolicyFailurePreservesCauseAndClosesSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connection := newTestClientConn(t, func(transport *http.Transport) {
			transport.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
				HPACK: &http.HTTP2HPACKConfig{Policy: func(name, _ string) http.HTTP2HPACKRepresentation {
					if name == "x-trailer" {
						return http.HTTP2HPACKRepresentation(255)
					}

					return http.HTTP2HPACKDefault
				}},
			}}
		})
		connection.greet()
		request, err := http.NewRequest(http.MethodPost, "https://dummy.tld/", strings.NewReader("abc"))
		if err != nil {
			t.Fatal(err)
		}

		request.Trailer = http.Header{"X-Trailer": {"private"}}
		roundTrip := connection.roundTrip(request)
		if err := roundTrip.err(); err == nil || !strings.Contains(err.Error(), "invalid HPACK representation 255") {
			t.Fatalf("trailer policy failure lost its cause: %v", err)
		}

		headers := readFrame[*HeadersFrame](t, connection)
		if headers.StreamEnded() {
			t.Fatal("request with pending body and trailer ended at HEADERS")
		}

		data := readFrame[*DataFrame](t, connection)
		if string(data.Data()) != "abc" || data.StreamEnded() {
			t.Fatalf("trailer failure changed the already sent body: %q end=%t", data.Data(), data.StreamEnded())
		}

		// Native cleanup can race the connection error's close. It may cancel
		// the active stream and probe it when no peer frame followed HEADERS.
		// It must never send the rejected trailer section.
		resets, pings := 0, 0
		for {
			frame, err := connection.fr.ReadFrame()
			if err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal("trailer encoding error retained the session")
				}

				break
			}

			switch frame := frame.(type) {
			case *RSTStreamFrame:
				resets++
				if resets != 1 || frame.StreamID != headers.StreamID || frame.ErrCode != ErrCodeCancel {
					t.Fatalf("unexpected rejected-trailer reset: %v", frame)
				}
			case *PingFrame:
				pings++
				if resets != 1 || pings != 1 || frame.IsAck() {
					t.Fatalf("unexpected rejected-trailer cancellation probe: %v", frame)
				}
			default:
				t.Fatalf("unexpected frame after rejected trailer: %v", frame)
			}
		}
	})
}
