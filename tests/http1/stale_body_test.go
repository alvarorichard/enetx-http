package http_test

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
	"github.com/alvarorichard/enetx-http/httptrace"
)

type unusedRetryBody struct {
	io.Reader
	closed atomic.Bool
	closes atomic.Int32
}

func (b *unusedRetryBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, errors.New("unused body was closed before retry")
	}

	return b.Reader.Read(p)
}

func (b *unusedRetryBody) Close() error {
	b.closed.Store(true)
	b.closes.Add(1)
	return nil
}

func TestStaleConnectionRetainsUnreadBodyForSafeRetry(t *testing.T) {
	connections := make(chan net.Conn, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections <- conn
		}
	}
	server.Start()
	defer server.Close()
	transport := &http.Transport{DialContext: (&net.Dialer{}).DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	warm, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	io.Copy(io.Discard, warm.Body)
	warm.Body.Close()
	peer := <-connections
	body := &unusedRetryBody{Reader: strings.NewReader("payload")}
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Reused {
			peer.Close()
			// Let the idle read/write loops observe the failed socket before
			// this request is queued. Its application reader remains untouched.
			time.Sleep(20 * time.Millisecond)
		}
	}})
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL, body)
	if err != nil {
		t.Fatal(err)
	}

	req.ContentLength = 7
	req.GetBody = func() (io.ReadCloser, error) {
		return nil, errors.New("unread body must not need reopening")
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer response.Body.Close()
	got, err := io.ReadAll(response.Body)
	if err != nil || string(got) != "payload" {
		t.Fatalf("body=%q, error=%v", got, err)
	}

	if n := body.closes.Load(); n != 1 {
		t.Fatalf("body closes=%d, want 1", n)
	}
}
