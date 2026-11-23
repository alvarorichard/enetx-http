package http_test

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
	"github.com/alvarorichard/enetx-http/httptrace"
)

func TestHTTP1LivenessClosesOnlyInactiveActiveConnections(t *testing.T) {
	for _, progress := range []bool{false, true} {
		t.Run(map[bool]string{false: "stalled", true: "receiving"}[progress], func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "start\n")
				w.(http.Flusher).Flush()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-release:
						return
					case <-r.Context().Done():
						return
					case <-ticker.C:
						if progress {
							io.WriteString(w, "next\n")
							w.(http.Flusher).Flush()
						}
					}
				}
			}))
			t.Cleanup(server.Close)
			transport := &http.Transport{TrackConnectionActivity: true}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
			response, err := client.Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			prefix := make([]byte, 6)
			if _, err := io.ReadFull(response.Body, prefix); err != nil {
				t.Fatal(err)
			}

			transport.CloseInactiveHTTP1Connections(t.Context(), 100*time.Millisecond)
			finished := make(chan error, 1)
			go func() { _, err := io.Copy(io.Discard, response.Body); finished <- err }()
			if progress {
				select {
				case err := <-finished:
					t.Fatalf("network progress was ignored: %v", err)
				case <-time.After(180 * time.Millisecond):
				}
				once.Do(func() { close(release) })
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			} else {
				select {
				case err := <-finished:
					if err == nil {
						t.Fatal("inactive connection was not interrupted")
					}
				case <-time.After(time.Second):
					t.Fatal("inactive connection was retained")
				}
			}
		})
	}
}

func TestHTTP1RetirementPreservesActiveExchangeAndCannotBeUndoneByNewRequest(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		if r.URL.Path == "/active" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, "last\n")
	}))
	t.Cleanup(server.Close)
	transport := &http.Transport{TrackConnectionActivity: true}
	defer transport.CloseIdleConnections()
	request := func(path string) (*http.Response, net.Conn) {
		var conn net.Conn
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn },
		})
		req, err := http.NewRequestWithContext(ctx, "GET", server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		return response, conn
	}
	first, old := request("/active")
	defer first.Body.Close()
	transport.RetireHTTP1Connections()
	second, replacement := request("/next")
	io.Copy(io.Discard, second.Body)
	second.Body.Close()
	if old == replacement {
		t.Fatal("retired connection was reused")
	}
	once.Do(func() { close(release) })
	data, err := io.ReadAll(first.Body)
	if err != nil || string(data) != "first\nlast\n" {
		t.Fatalf("active exchange lost: %q, %v", data, err)
	}
	first.Body.Close()
	third, conn := request("/next")
	io.Copy(io.Discard, third.Body)
	third.Body.Close()
	if conn != replacement {
		t.Fatal("old exchange returned a retired connection to the pool")
	}
	ctx, cancel := context.WithCancel(t.Context())
	transport.CloseInactiveHTTP1Connections(ctx, 10*time.Millisecond)
	cancel()
}

func TestHTTP1LivenessCountsWritesDuringReaderFromUpload(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := make([]byte, 1)
		if _, err := io.ReadFull(r.Body, first); err != nil {
			return
		}
		close(started)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		io.WriteString(w, "uploaded")
	}))
	defer server.Close()
	transport := &http.Transport{TrackConnectionActivity: true}
	defer transport.CloseIdleConnections()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	request, err := http.NewRequestWithContext(t.Context(), "POST", server.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = 256 * 512
	uploaded := make(chan error, 1)
	go func() {
		buffer := make([]byte, 512)
		for range 256 {
			if _, err := writer.Write(buffer); err != nil {
				uploaded <- err
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		uploaded <- writer.Close()
	}()
	result := make(chan error, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("upload did not start: %v", err)
	case <-time.After(time.Second):
		t.Fatal("upload did not reach server")
	}
	transport.CloseInactiveHTTP1Connections(t.Context(), 100*time.Millisecond)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("active upload was classified as no traffic: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upload did not finish")
	}
	if err := <-uploaded; err != nil {
		t.Fatal(err)
	}
}

func TestHTTP1RetirementImmediatelyClosesIdlePooledConnections(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "complete") }))
	defer server.Close()
	transport := &http.Transport{TrackConnectionActivity: true}
	defer transport.CloseIdleConnections()
	request := func() net.Conn {
		idle := make(chan error, 1)
		var connection net.Conn
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn:     func(info httptrace.GotConnInfo) { connection = info.Conn },
			PutIdleConn: func(err error) { idle <- err },
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}

		response, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}

		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}

		select {
		case err := <-idle:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("connection was not returned to its pool")
		}

		return connection
	}

	first := request()
	transport.RetireHTTP1Connections()
	if second := request(); first == second {
		t.Fatal("retired idle socket was reused")
	}
}

func TestHTTP1LivenessCancellationPreservesActiveResponse(t *testing.T) {
	finished := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(finished) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-finished:
			io.WriteString(w, "last")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	transport := &http.Transport{TrackConnectionActivity: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	first := make([]byte, len("first"))
	if _, err := io.ReadFull(response.Body, first); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	transport.CloseInactiveHTTP1Connections(ctx, 20*time.Millisecond)
	cancel()
	transport.CloseInactiveHTTP1Connections(ctx, time.Millisecond)
	transport.CloseInactiveHTTP1Connections(t.Context(), 0)
	transport.CloseInactiveHTTP1Connections(t.Context(), -time.Second)
	time.Sleep(40 * time.Millisecond)
	once.Do(func() { close(finished) })
	last, err := io.ReadAll(response.Body)
	if err != nil || string(first)+string(last) != "firstlast" {
		t.Fatalf("canceled/disabled liveness interrupted the exchange: %q %v", last, err)
	}
}

func TestHTTP1MaintenanceDoesNotOwnApplicationClientConn(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "complete") }))
	defer server.Close()
	transport := &http.Transport{TrackConnectionActivity: true}
	defer transport.CloseIdleConnections()
	connection, err := transport.NewClientConn(t.Context(), "http", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	for range 2 {
		transport.RetireHTTP1Connections()
		transport.CloseInactiveHTTP1Connections(t.Context(), time.Millisecond)
		req, err := http.NewRequest(http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}

		response, err := connection.RoundTrip(req)
		if err != nil {
			t.Fatal("pool maintenance closed an application-owned connection", err)
		}

		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(data) != "complete" {
			t.Fatalf("application connection changed: %q %v", data, err)
		}
	}
}
