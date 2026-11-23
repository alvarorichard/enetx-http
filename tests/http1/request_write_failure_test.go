package http_test

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptrace"
)

type rejectingRequestWriter struct {
	bytes.Buffer
	reject string
	err    error
}

func (w *rejectingRequestWriter) Write(p []byte) (int, error) {
	if string(p) == w.reject || w.reject != "\r\n" && bytes.HasPrefix(p, []byte(w.reject)) {
		return 0, w.err
	}

	return w.Buffer.Write(p)
}

func (w *rejectingRequestWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func TestRequestWritePropagatesHeaderAndTrailerFailures(t *testing.T) {
	for _, tc := range []struct {
		name, reject string
		chunked      bool
		trailer      bool
	}{
		{name: "host", reject: "Host:"},
		{name: "length-name", reject: "Content-Length:"},
		{name: "length-value", reject: "3\r\n"},
		{name: "encoding", reject: "Transfer-Encoding:", chunked: true},
		{name: "header-end", reject: "\r\n"},
		{name: "trailer", reject: "X-Trailer", chunked: true, trailer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader("abc"))
			if err != nil {
				t.Fatal(err)
			}

			if tc.chunked {
				request.ContentLength = -1
				request.TransferEncoding = []string{"chunked"}
			}

			if tc.trailer {
				request.Trailer = http.Header{"X-Trailer": {"last"}}
			}

			sentinel := errors.New("request writer failed")
			writer := &rejectingRequestWriter{reject: tc.reject, err: sentinel}
			var traced error
			request = request.WithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				WroteRequest: func(info httptrace.WroteRequestInfo) { traced = info.Err },
			}))
			if err := request.Write(writer); !errors.Is(err, sentinel) || !errors.Is(traced, sentinel) {
				t.Fatalf("lost writer failure: returned=%v traced=%v wire=%q", err, traced, writer.String())
			}

			if !tc.trailer && strings.HasSuffix(writer.String(), "abc") {
				t.Fatal("body was written after a header failure")
			}
		})
	}
}

func TestRequestWriteTraceMatchesOrderedWireFields(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		for _, chunked := range []bool{false, true} {
			name := method + "/known"
			if chunked {
				name = method + "/chunked"
			}

			t.Run(name, func(t *testing.T) {
				var body io.Reader
				if method != http.MethodGet && method != http.MethodHead {
					body = strings.NewReader("abc")
				}

				request, err := http.NewRequest(method, "http://example.com/path", body)
				if err != nil {
					t.Fatal(err)
				}

				if chunked && body != nil {
					request.ContentLength = -1
					request.TransferEncoding = []string{"chunked"}
				}

				request.Header = http.Header{
					"X-Second": {"b"}, "X-First": {" a\r\nb ", "c"},
					http.HeaderOrderKey: {"x-first", "x-second"},
					http.HeaderCaseKey:  {"x-first"},
				}
				var traced []string
				request = request.WithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
					WroteHeaderField: func(name string, values []string) {
						for _, value := range values {
							traced = append(traced, name+": "+value)
						}
					},
				}))
				var wire bytes.Buffer
				if err := request.Write(&wire); err != nil {
					t.Fatal(err)
				}

				if got := wireLines(wire.Bytes()); !reflect.DeepEqual(got, traced) {
					t.Fatalf("trace differs from serialized order/case/values:\nwire=%q\ntrace=%q", got, traced)
				}
			})
		}
	}
}

func TestParsePostFormRejectsMissingAndOversizedBodies(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		request, err := http.NewRequest(http.MethodPost, "http://example.com/", nil)
		if err != nil {
			t.Fatal(err)
		}

		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		want := "missing form body"
		if oversized {
			request.Body = io.NopCloser(strings.NewReader(strings.Repeat("x", (10<<20)+1)))
			want = "POST too large"
		}

		if err := request.ParseForm(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("invalid form accepted: oversized=%t err=%v", oversized, err)
		}
	}
}
