package http_test

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
)

type cancelLivenessOnCloseConn struct {
	net.Conn
	onClose func()
}

func (c *cancelLivenessOnCloseConn) Close() error {
	err := c.Conn.Close()
	c.onClose()
	return err
}

func TestHTTP1LivenessCancellationDuringClosureLeavesOtherResponsesActive(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstClose, resumeClose, responsesMayFinish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var closeOnce, resumeOnce, finishOnce sync.Once
	var closed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-responsesMayFinish:
			io.WriteString(w, "last")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	transport := &http.Transport{TrackConnectionActivity: true}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := new(net.Dialer).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}

		return &cancelLivenessOnCloseConn{Conn: connection, onClose: func() {
			closed.Add(1)
			closeOnce.Do(func() {
				cancel()
				close(firstClose)
				<-resumeClose
			})
		}}, nil
	}
	defer func() {
		resumeOnce.Do(func() { close(resumeClose) })
		finishOnce.Do(func() { close(responsesMayFinish) })
		transport.CloseIdleConnections()
	}()

	requestContext, stopRequests := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopRequests()
	results := make(chan error, 3)
	for range 3 {
		request, err := http.NewRequestWithContext(requestContext, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}

		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}

		prefix := make([]byte, 5)
		if _, err := io.ReadFull(response.Body, prefix); err != nil || string(prefix) != "first" {
			response.Body.Close()
			t.Fatalf("response did not become active: %q %v", prefix, err)
		}

		go func() {
			_, err := io.Copy(io.Discard, response.Body)
			response.Body.Close()
			results <- err
		}()
	}

	// A caller-supplied connection may cancel maintenance from Close itself.
	// All three requests are active and equally inactive at the snapshot; only
	// the first closure may proceed after that cancellation.
	transport.CloseInactiveHTTP1Connections(ctx, 10*time.Millisecond)
	select {
	case <-firstClose:
	case <-requestContext.Done():
		t.Fatal("liveness check did not close an inactive connection")
	}

	resumeOnce.Do(func() { close(resumeClose) })
	if err := <-results; err == nil {
		t.Fatal("the selected inactive response was not interrupted")
	}

	select {
	case err := <-results:
		t.Fatalf("canceled maintenance interrupted another response: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	if closed.Load() != 1 {
		t.Fatalf("canceled liveness closed %d connections; want one", closed.Load())
	}

	finishOnce.Do(func() { close(responsesMayFinish) })
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal("surviving response was lost", err)
		}
	}
}
