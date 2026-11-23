package http_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
	"github.com/alvarorichard/enetx-http/httptrace"
)

func TestHTTP1WritePolicyUsesExactSerializedHeaderLength(t *testing.T) {
	for _, total := range []int{1399, 1400, 1401, 20000} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			payload := strings.Repeat("b", 100)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, err := io.ReadAll(r.Body)
				if err != nil || string(got) != payload {
					t.Errorf("body=%q error=%v", got, err)
				}

				io.WriteString(w, "complete")
			}))
			defer server.Close()
			padding := ""
			request := func() *http.Request {
				r, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(payload))
				if err != nil {
					t.Fatal(err)
				}

				r.Header.Set("X-Padding", padding)
				r.Header[http.HeaderOrderKey] = []string{"x-padding", "host", "content-length"}
				r.Header[http.HeaderCaseKey] = []string{"x-padding"}
				return r
			}

			var initial bytes.Buffer
			if err := request().Write(&initial); err != nil {
				t.Fatal(err)
			}

			padding = strings.Repeat("h", total-initial.Len())
			var expected bytes.Buffer
			if err := request().Write(&expected); err != nil {
				t.Fatal(err)
			}

			headerBytes := bytes.Index(expected.Bytes(), []byte("\r\n\r\n")) + 4
			var tap *writePolicyTap
			transport := &http.Transport{DisableCompression: true, WriteBufferSize: 32768}
			transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := new(net.Dialer).DialContext(ctx, network, address)
				tap = &writePolicyTap{Conn: conn}
				return tap, err
			}

			var called atomic.Int32
			transport.HTTP1WritePolicy = func(info http.HTTP1WriteInfo) http.HTTP1WriteOptions {
				called.Add(1)
				if info.HeaderBytes != int64(headerBytes) || !info.InMemory || info.Chunked || info.ContentLength != 100 {
					t.Errorf("incorrect serialized write info: %+v, header bytes=%d", info, headerBytes)
				}

				return http.HTTP1WriteOptions{FlushHeaders: info.HeaderBytes+info.ContentLength > 1400, BodyReadSize: 16384}
			}

			clone := transport.Clone()
			defer clone.CloseIdleConnections()
			resp, err := clone.RoundTrip(request())
			if err != nil {
				t.Fatal(err)
			}

			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if called.Load() != 1 {
				t.Fatalf("write policy calls=%d", called.Load())
			}

			tap.mu.Lock()
			defer tap.mu.Unlock()
			if !bytes.Equal(bytes.Join(tap.writes, nil), expected.Bytes()) {
				t.Fatal("write policy changed serialized fields, metadata handling or body")
			}

			first := total
			if total > 1400 {
				first = headerBytes
			}

			if len(tap.writes[0]) != first {
				t.Errorf("first write=%d, want %d", len(tap.writes[0]), first)
			}
		})
	}
}

func TestHTTP1WritePolicyRetainsBlockingBodyHeaderFlush(t *testing.T) {
	allowed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(allowed)
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != "streamed" {
			t.Errorf("body=%q error=%v", data, err)
		}

		io.WriteString(w, "ok")
	}))
	defer server.Close()
	body := &waitForHeadersBody{allowed: allowed, data: strings.NewReader("streamed")}
	transport := &http.Transport{WriteBufferSize: 32768, HTTP1WritePolicy: func(info http.HTTP1WriteInfo) http.HTTP1WriteOptions {
		if info.InMemory {
			t.Error("custom streaming reader classified as an in-memory body")
		}

		return http.HTTP1WriteOptions{BodyReadSize: 3}
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodPost, server.URL, body)
	if err != nil {
		t.Fatal(err)
	}

	request.ContentLength = 8
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}

	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if body.maximum.Load() > 3 || body.closed.Load() != 1 {
		t.Errorf("body read size=%d closes=%d", body.maximum.Load(), body.closed.Load())
	}
}

func TestHTTP1WritePolicyPreservesExpectContinue(t *testing.T) {
	for _, accept := range []bool{false, true} {
		t.Run(fmt.Sprint(accept), func(t *testing.T) {
			var continued, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !accept {
					w.Header().Set("Connection", "close")
					w.WriteHeader(http.StatusExpectationFailed)
					return
				}

				w.WriteHeader(http.StatusContinue)
				got, err := io.ReadAll(r.Body)
				if err != nil || string(got) != "upload" {
					t.Errorf("body=%q error=%v", got, err)
				}
			}))
			defer server.Close()
			body := &expectPolicyBody{data: strings.NewReader("upload"), continued: &continued, reads: &reads, t: t}
			request, err := http.NewRequest(http.MethodPost, server.URL, body)
			if err != nil {
				t.Fatal(err)
			}

			request.ContentLength = 6
			request.Header.Set("Expect", "100-continue")
			request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
				Got100Continue: func() { continued.Add(1) },
			}))
			transport := &http.Transport{ExpectContinueTimeout: time.Second, HTTP1WritePolicy: func(http.HTTP1WriteInfo) http.HTTP1WriteOptions {
				return http.HTTP1WriteOptions{BodyReadSize: 2}
			}}
			defer transport.CloseIdleConnections()
			response, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(request)
			if err != nil {
				t.Fatal(err)
			}

			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if !accept && reads.Load() != 0 {
				t.Errorf("rejected upload was read %d times", reads.Load())
			}
		})
	}
}

func TestHTTP1WritePolicyDoesNotEscapeToAnotherTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer server.Close()
	var calls atomic.Int32
	first := &http.Transport{
		PrepareHeaders: func(*http.Request, int) {},
		HTTP1WritePolicy: func(http.HTTP1WriteInfo) http.HTTP1WriteOptions {
			calls.Add(1)
			return http.HTTP1WriteOptions{}
		},
	}

	defer first.CloseIdleConnections()
	request, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	response, err := first.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}

	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	second := &http.Transport{}
	defer second.CloseIdleConnections()
	// A caller may legitimately reuse the response request's context. The
	// new transport owns its own policy, including the native nil default.
	next, _ := http.NewRequestWithContext(response.Request.Context(), http.MethodGet, server.URL, nil)
	response, err = second.RoundTrip(next)
	if err != nil {
		t.Fatal(err)
	}

	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if calls.Load() != 1 {
		t.Errorf("first transport's write policy escaped: calls=%d", calls.Load())
	}
}

type expectPolicyBody struct {
	data      *strings.Reader
	continued *atomic.Int32
	reads     *atomic.Int32
	t         *testing.T
}

func (b *expectPolicyBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	if b.continued.Load() == 0 {
		b.t.Error("body read before 100 Continue")
	}

	return b.data.Read(p)
}

func (b *expectPolicyBody) Close() error { return nil }

type writePolicyTap struct {
	net.Conn
	mu     sync.Mutex
	writes [][]byte
}

func (c *writePolicyTap) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.mu.Lock()
	c.writes = append(c.writes, bytes.Clone(p[:n]))
	c.mu.Unlock()
	return n, err
}

type waitForHeadersBody struct {
	allowed <-chan struct{}
	data    *strings.Reader
	maximum atomic.Int32
	closed  atomic.Int32
}

func (b *waitForHeadersBody) Read(p []byte) (int, error) {
	<-b.allowed
	for old := b.maximum.Load(); int32(len(p)) > old; old = b.maximum.Load() {
		if b.maximum.CompareAndSwap(old, int32(len(p))) {
			break
		}
	}

	return b.data.Read(p)
}

func (b *waitForHeadersBody) Close() error { b.closed.Add(1); return nil }
