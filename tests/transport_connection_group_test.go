package http_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
	"github.com/alvarorichard/enetx-http/httptrace"
)

type connectionGroupBody struct{ reads, closes atomic.Int32 }

func (b *connectionGroupBody) Read([]byte) (int, error) { b.reads.Add(1); return 0, io.EOF }
func (b *connectionGroupBody) Close() error             { b.closes.Add(1); return nil }

func TestConnectionGroupSnapshotLifecycle(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		io.WriteString(w, "ok")
	}))
	defer func() { unlock(); server.Close() }()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkGroup(t, transport, request, false)
	finished := make(chan error, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}

		finished <- err
	}()
	<-entered
	checkGroup(t, transport, request, true)
	other := request.Clone(t.Context())
	other.URL.Host = "other.invalid:80"
	checkGroup(t, transport, other, false)
	unlock()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	checkGroup(t, transport, request, true)
	transport.CloseIdleConnections()
	awaitNoGroup(t, transport, request)
}

func TestConnectionGroupSnapshotPendingDialAndFailure(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()
	marker := errors.New("controlled dial failure")
	var dials atomic.Int32
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		close(started)
		<-release
		return nil, marker
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://origin.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	body := new(connectionGroupBody)
	request.Body = body
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GetConn: func(string) {},
	}))
	finished := make(chan error, 1)
	go func() { _, err := transport.RoundTrip(request); finished <- err }()
	<-started

	for range 4 {
		checkGroup(t, transport, request, true)
	}

	if dials.Load() != 1 {
		t.Fatalf("dial count = %d", dials.Load())
	}
	if body.reads.Load() != 0 {
		t.Fatal("observer read the body")
	}
	unlocked := request.Clone(t.Context())
	unlocked.URL.Host = "other.example"
	checkGroup(t, transport, unlocked, false)
	unlock()
	if err := <-finished; !errors.Is(err, marker) {
		t.Fatalf("dial cause = %v", err)
	}
	awaitNoGroup(t, transport, request)
}

func TestConnectionGroupSnapshotValidationAndProxyOwnership(t *testing.T) {
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://origin.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}

	for _, invalid := range []*http.Request{nil, {}, {URL: &url.URL{}}, {URL: &url.URL{Scheme: "ftp", Host: "example"}}} {
		checkGroup(t, transport, invalid, false)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	checkGroup(t, transport, request.WithContext(ctx), false)
	request.Close = true
	checkGroup(t, transport, request, false)
	request.Close = false
	transport.DisableKeepAlives = true
	checkGroup(t, transport, request, false)
	transport.DisableKeepAlives = false
	transport.MaxIdleConnsPerHost = -1
	checkGroup(t, transport, request, false)
	transport.MaxIdleConnsPerHost = 0
	transport.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("proxy selection failed") }
	checkGroup(t, transport, request, false)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer server.Close()
	proxy, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport = &http.Transport{Proxy: http.ProxyURL(proxy)}
	defer transport.CloseIdleConnections()
	if err := transport.Preconnect(request); err != nil {
		t.Fatal(err)
	}
	probe := request.Clone(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GetConn: func(string) { t.Error("observer dialed") },
		GotConn: func(httptrace.GotConnInfo) { t.Error("observer reserved a connection") },
	}))
	body := new(connectionGroupBody)
	probe.Body = body

	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 32 {
				if !transport.HasConnectionGroup(probe) {
					t.Error("proxy connection group disappeared")
				}
			}
		})
	}
	workers.Wait()
	if body.reads.Load() != 0 {
		t.Fatal("observer read the body")
	}
	if body.closes.Load() != 0 {
		t.Fatal("observer closed the body")
	}
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "other.invalid:8080"})
	checkGroup(t, transport, request, false)
	transport.Proxy = nil
	checkGroup(t, transport, request, false)
}

func checkGroup(t *testing.T, transport *http.Transport, request *http.Request, want bool) {
	t.Helper()
	if got := transport.HasConnectionGroup(request); got != want {
		t.Fatalf("HasConnectionGroup = %t, want %t", got, want)
	}
}

func awaitNoGroup(t *testing.T, transport *http.Transport, request *http.Request) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for transport.HasConnectionGroup(request) {
		if time.Now().After(deadline) {
			t.Fatal("connection group survived cleanup")
		}

		time.Sleep(time.Millisecond)
	}
}
