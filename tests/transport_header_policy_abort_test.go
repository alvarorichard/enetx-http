package http_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/http2"
	"github.com/alvarorichard/enetx-http/httptest"
)

type headerPolicyAbortError struct{}

func (*headerPolicyAbortError) Error() string { return "private request preparation aborted" }

// Wrap the verified TLS connection above encryption so assertions inspect the
// actual HTTP bytes, independently of the server's request handler.
type headerPolicyCaptureConn struct {
	*tls.Conn
	mu    sync.Mutex
	bytes []byte
}

func (c *headerPolicyCaptureConn) Write(data []byte) (int, error) {
	c.mu.Lock()
	c.bytes = append(c.bytes, data...)
	c.mu.Unlock()

	return c.Conn.Write(data)
}

func (c *headerPolicyCaptureConn) output() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	return bytes.Clone(c.bytes)
}

func headerPolicyFrames(t *testing.T, wire []byte) []http2.Frame {
	t.Helper()
	if !bytes.HasPrefix(wire, []byte(http2.ClientPreface)) {
		t.Fatalf("missing real HTTP/2 preface: %q", wire)
	}
	framer := http2.NewFramer(nil, bytes.NewReader(wire[len(http2.ClientPreface):]))
	var frames []http2.Frame
	for {
		frame, err := framer.ReadFrame()
		if err == io.EOF {
			return frames
		}

		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, frame)
	}
}

func TestPrepareHeadersDerivedCancellationCauseBeforeTransmission(t *testing.T) {
	for _, mode := range []string{"http1", "http2", "http2-facade"} {
		for _, invalidHeader := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/invalidHeader%t", mode, invalidHeader), func(t *testing.T) {
				protocol := 1
				if mode != "http1" {
					protocol = 2
				}
				var requests atomic.Int32
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					requests.Add(1)
					if request.URL.Path != "/recover" || request.ProtoMajor != protocol || request.Header.Get("X-Prepared") != "recover" {
						t.Errorf("unexpected request escaped preparation: %s protocol%d headers%v", request.URL.Path, request.ProtoMajor, request.Header)
					}
					data, err := io.ReadAll(request.Body)
					if err != nil || string(data) != "recovered" {
						t.Errorf("recovered body=%q err=%v", data, err)
					}
					io.WriteString(w, "ok")
				}))
				server.EnableHTTP2 = protocol == 2
				server.StartTLS()
				defer server.Close()
				root := server.Client().Transport.(*http.Transport).Clone()
				defer root.CloseIdleConnections()
				protocols := new(http.Protocols)
				protocols.SetHTTP1(protocol == 1)
				protocols.SetHTTP2(protocol == 2)
				root.Protocols = protocols
				verified := root.TLSClientConfig.Clone()
				if verified.InsecureSkipVerify || verified.RootCAs == nil {
					t.Fatal("fixture must verify its independent peer certificate")
				}
				verified.NextProtos = []string{"http/1.1"}
				if protocol == 2 {
					verified.NextProtos = []string{"h2"}
				}
				var dialCount atomic.Int32
				captured := make(chan *headerPolicyCaptureConn, 2)
				dial := func(ctx context.Context, network, address string) (net.Conn, error) {
					dialCount.Add(1)
					conn, err := (&tls.Dialer{Config: verified}).DialContext(ctx, network, address)
					if err != nil {
						return nil, err
					}
					capture := &headerPolicyCaptureConn{Conn: conn.(*tls.Conn)}
					captured <- capture

					return capture, nil
				}
				root.DialTLSContext = dial
				var transport http.RoundTripper = root
				if mode == "http2-facade" {
					facade, err := http2.ConfigureTransports(root)
					if err != nil {
						t.Fatal(err)
					}
					facade.DialTLSContext = func(ctx context.Context, network, address string, _ *tls.Config) (net.Conn, error) {
						return dial(ctx, network, address)
					}
					defer facade.CloseIdleConnections()
					transport = facade
				}

				body := &headerPreparationBody{Reader: strings.NewReader("must remain unread")}
				cause := new(headerPolicyAbortError)
				var calls atomic.Int32
				root.PrepareHeaders = func(request *http.Request, actual int) {
					calls.Add(1)
					if actual != protocol {
						t.Errorf("selected protocol%d want%d", actual, protocol)
					}
					if request.URL.Path == "/recover" {
						request.Header.Set("X-Prepared", "recover")

						return
					}
					request.Header["X-Caller"][0] = "private"
					if invalidHeader {
						request.Header.Set("X-Invalid", "bad\r\nInjected: value")
					}
					private, cancel := context.WithCancelCause(request.Context())
					cancel(cause)
					*request = *request.WithContext(private)
				}
				caller, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				request, err := http.NewRequestWithContext(caller, http.MethodPost, server.URL+"/abort", body)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("X-Caller", "original")
				response, err := transport.RoundTrip(request)
				var typed *headerPolicyAbortError
				if response != nil || err != cause || !errors.As(err, &typed) || typed != cause {
					t.Fatalf("private cancellation lost exact preparation cause: response=%v err=%v", response != nil, err)
				}
				if context.Cause(caller) != nil || request.Context().Err() != nil || calls.Load() != 1 || requests.Load() != 0 {
					t.Fatalf("private abort canceled caller, retried or sent request: caller=%v calls=%d requests=%d", context.Cause(caller), calls.Load(), requests.Load())
				}
				if body.reads.Load() != 0 || body.closes.Load() != 1 || request.Header.Get("X-Caller") != "original" || request.Header.Get("X-Invalid") != "" {
					t.Fatalf("private abort changed caller/body ownership: reads%d closes%d headers%v", body.reads.Load(), body.closes.Load(), request.Header)
				}
				var capture *headerPolicyCaptureConn
				select {
				case capture = <-captured:
				case <-caller.Done():
					t.Fatal("no selected connection")
				}
				wire := capture.output()
				if protocol == 1 {
					if len(wire) != 0 {
						t.Fatalf("aborted H1 request wrote %q", wire)
					}
				} else {
					for _, frame := range headerPolicyFrames(t, wire) {
						switch frame.(type) {
						case *http2.SettingsFrame, *http2.WindowUpdateFrame:
						default:
							t.Fatalf("abort allocated a stream or emitted request frame: %T", frame)
						}
					}
				}

				// The selected connection remains reusable. In H2 the first real
				// request must still use stream1, proving preparation preceded
				// stream allocation and didn't consume a concurrency reservation.
				recovery, _ := http.NewRequestWithContext(caller, http.MethodPost, server.URL+"/recover", strings.NewReader("recovered"))
				response, err = transport.RoundTrip(recovery)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil || string(data) != "ok" || requests.Load() != 1 || calls.Load() != 2 || dialCount.Load() != 1 || context.Cause(caller) != nil {
					t.Fatalf("connection recovery failed: data%q err%v requests%d calls%d dials%d caller%v", data, err, requests.Load(), calls.Load(), dialCount.Load(), context.Cause(caller))
				}
				if protocol == 2 {
					var headers int
					for _, frame := range headerPolicyFrames(t, capture.output()) {
						if header, ok := frame.(*http2.HeadersFrame); ok {
							headers++
							if header.StreamID != 1 {
								t.Fatalf("aborted preparation consumed a stream ID: %d", header.StreamID)
							}
						}
					}
					if headers != 1 {
						t.Fatalf("got%d real request HEADERS, want1", headers)
					}
				}
			})
		}
	}
}
