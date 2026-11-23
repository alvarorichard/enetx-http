package http2_test

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/alvarorichard/enetx-http"
	. "github.com/alvarorichard/enetx-http/internal/http2"
)

func TestRequestBodyPolicyFrames(t *testing.T) {
	for _, test := range []struct {
		name    string
		options *RequestBodyOptions
		want    []int
	}{
		{"native", nil, []int{65536}},
		{"fixed", &RequestBodyOptions{ReadBufferSize: 16375, MaxDataFrameSize: 16375}, []int{16375, 16375, 16375, 16375, 36}},
		{"default-first-cycle", &RequestBodyOptions{ReadBufferSize: 32768, ReadCycleSize: 32016, HeaderBytes: 531, MaxDataFrameSize: 16000}, []int{16000, 15485, 752, 16000, 15264, 1504, 531}},
		{"buffer-and-cycle", &RequestBodyOptions{ReadBufferSize: 32768, ReadCycleSize: 32016, InitialReadSize: 2048, HeaderBytes: 531, MaxDataFrameSize: 16000}, []int{1517, 16000, 14720, 1296, 16000, 15472, 531}},
		{"header-over-first-cycle", &RequestBodyOptions{ReadBufferSize: 32768, ReadCycleSize: 32016, InitialReadSize: 2048, HeaderBytes: 40000, MaxDataFrameSize: 16000}, []int{16000, 9536, 544, 16000, 16000, 16, 208, 7232}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var observed RequestBodyInfo
				var policy func(RequestBodyInfo) RequestBodyOptions
				if test.options != nil {
					policy = func(info RequestBodyInfo) RequestBodyOptions {
						observed = info
						return *test.options
					}
				}

				tc := newTestClientConn(t, func(tr *http.Transport) {
					tr.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
						WriteBufferSize: 32768, RequestBodyPolicy: policy,
					}}
				})
				tc.greet(Setting{ID: SettingMaxFrameSize, Val: 1 << 20}, Setting{ID: SettingInitialWindowSize, Val: 1 << 20})
				tc.writeWindowUpdate(0, 1<<20)
				// WINDOW_UPDATE has no acknowledgement. Its following PING echo
				// establishes sufficient credit before this unstalled-read oracle.
				barrier := [8]byte{1, 2, 3}
				tc.writePing(false, barrier)
				ping := readFrame[*PingFrame](t, tc)
				if !ping.IsAck() || ping.Data != barrier {
					t.Fatal("missing receive-credit processing barrier")
				}

				payload := strings.Repeat("x", 65536)
				req, _ := http.NewRequest("POST", "https://dummy.tld/upload", strings.NewReader(payload))
				rt := tc.roundTrip(req)
				tc.wantFrameType(FrameHeaders)
				var got []int
				var body bytes.Buffer
				for {
					f := readFrame[*DataFrame](t, tc)
					got = append(got, len(f.Data()))
					body.Write(f.Data())
					if f.StreamEnded() {
						break
					}
				}

				if !slices.Equal(got, test.want) || body.String() != payload {
					t.Fatalf("DATA=%v, want %v; body bytes=%d", got, test.want, body.Len())
				}

				if policy != nil {
					if observed.ContentLength != 65536 {
						t.Errorf("request metadata: %+v", observed)
					}

					fields := make(map[string]string)
					for _, field := range observed.Fields {
						fields[field.Name] = field.Value
					}

					if fields[":path"] != "/upload" || fields[":authority"] != "dummy.tld" ||
						fields["content-length"] != "65536" || fields["user-agent"] == "" {
						t.Errorf("effective defaults missing: %v", fields)
					}
				}

				tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
					BlockFragment: tc.makeHeaderBlockFragment(":status", "200")})
				rt.wantStatus(200)
			})
		})
	}
}

func TestRequestBodyPolicyStreamingAndFlowControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newTestClientConn(t, func(tr *http.Transport) {
			tr.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
				RequestBodyPolicy: func(RequestBodyInfo) RequestBodyOptions {
					return RequestBodyOptions{ReadBufferSize: 32768, MaxDataFrameSize: 16000}
				},
			}}
		})
		tc.greet(Setting{ID: SettingInitialWindowSize, Val: 3})
		body := tc.newRequestBody()
		req, _ := http.NewRequest("POST", "https://dummy.tld/", body)
		rt := tc.roundTrip(req)
		tc.wantFrameType(FrameHeaders)
		body.writeBytes(5)
		tc.wantData(wantData{streamID: rt.streamID(), size: 3})
		tc.wantIdle() // Neither filling 32 KiB nor exceeding server credit is allowed.
		tc.writeWindowUpdate(rt.streamID(), 2)
		tc.wantData(wantData{streamID: rt.streamID(), size: 2})
		body.closeWithError(io.EOF)
		tc.wantData(wantData{streamID: rt.streamID(), endStream: true})
		tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
			BlockFragment: tc.makeHeaderBlockFragment(":status", "200")})
		rt.wantStatus(200)
	})
}

func TestRequestBodyPolicyRejectsInvalidOptions(t *testing.T) {
	for _, options := range []RequestBodyOptions{
		{ReadBufferSize: -1}, {MaxDataFrameSize: 1<<20 + 1},
		{MaxReadSize: -1}, {MaxReadSize: 1<<20 + 1},
		{ReadCycleSize: 12}, {HeaderBytes: -1}, {ReadBufferSize: 10, InitialReadSize: 5},
	} {
		synctest.Test(t, func(t *testing.T) {
			tc := newTestClientConn(t, func(tr *http.Transport) {
				tr.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
					RequestBodyPolicy: func(RequestBodyInfo) RequestBodyOptions { return options },
				}}
			})
			tc.greet()
			req, _ := http.NewRequest("POST", "https://dummy.tld/", strings.NewReader("body"))
			rt := tc.roundTrip(req)
			if err := rt.err(); err == nil {
				t.Fatal("invalid upload options accepted")
			}

			tc.wantClosed()
		})
	}
}

func TestRequestBodyPolicyRestartsCycleAfterFlowBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newTestClientConn(t, func(tr *http.Transport) {
			tr.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
				RequestBodyPolicy: func(RequestBodyInfo) RequestBodyOptions {
					return RequestBodyOptions{
						ReadBufferSize: 32768, ReadCycleSize: 10, InitialReadSize: 5,
						ResetCycleOnFlowBlock: true,
					}
				},
			}}
		})
		tc.greet(Setting{ID: SettingInitialWindowSize, Val: 3})
		req, _ := http.NewRequest("POST", "https://dummy.tld/", strings.NewReader(strings.Repeat("x", 16)))
		rt := tc.roundTrip(req)
		tc.wantFrameType(FrameHeaders)
		tc.wantData(wantData{streamID: rt.streamID(), size: 3})
		tc.wantIdle()
		tc.writeWindowUpdate(rt.streamID(), 13)
		tc.wantData(wantData{streamID: rt.streamID(), size: 10})
		tc.wantData(wantData{streamID: rt.streamID(), size: 3, endStream: true})
		tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
			BlockFragment: tc.makeHeaderBlockFragment(":status", "200")})
		rt.wantStatus(200)
	})
}

func TestRequestBodyPolicyFreshReadBudget(t *testing.T) {
	for _, test := range []struct {
		name    string
		options RequestBodyOptions
		want    []int
	}{
		{"per-read", RequestBodyOptions{MaxReadSize: 8}, []int{8, 4}},
		{"buffer-boundary", RequestBodyOptions{ReadBufferSize: 8}, []int{5, 7}},
		{"combined", RequestBodyOptions{ReadBufferSize: 16, MaxReadSize: 8}, []int{8, 4}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc := newTestClientConn(t, func(tr *http.Transport) {
					tr.HTTP2 = &http.HTTP2Config{Fingerprint: &http.HTTP2Fingerprint{
						RequestBodyPolicy: func(RequestBodyInfo) RequestBodyOptions { return test.options },
					}}
				})
				tc.greet()
				body := tc.newRequestBody()
				req, _ := http.NewRequest("POST", "https://dummy.tld/", body)
				rt := tc.roundTrip(req)
				tc.wantFrameType(FrameHeaders)
				body.writeBytes(3)
				tc.wantData(wantData{streamID: rt.streamID(), size: 3})
				tc.wantIdle()
				body.writeBytes(12)
				for _, size := range test.want {
					tc.wantData(wantData{streamID: rt.streamID(), size: size})
				}

				body.closeWithError(io.EOF)
				tc.wantData(wantData{streamID: rt.streamID(), endStream: true})
				tc.writeHeaders(HeadersFrameParam{StreamID: rt.streamID(), EndHeaders: true, EndStream: true,
					BlockFragment: tc.makeHeaderBlockFragment(":status", "200")})
				rt.wantStatus(200)
			})
		})
	}
}
