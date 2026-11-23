//go:build !nethttpomithttp2

package http_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/http2"
	"github.com/alvarorichard/enetx-http/httptest"
	"github.com/alvarorichard/enetx-http/httptrace"
)

func TestHTTP2ConnectionMaintenancePreservesPoolOwnership(t *testing.T) {
	for _, adapter := range []bool{false, true} {
		for _, mode := range []string{"close", "retire", "probe-retire"} {
			retire := mode != "close"
			name := "native/" + mode
			if adapter {
				name = "adapter/" + mode
			}

			t.Run(name, func(t *testing.T) {
				release := make(chan struct{})
				var releaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				defer unblock()

				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/active" {
						io.WriteString(w, "next")
						return
					}

					io.WriteString(w, "first\n")
					w.(http.Flusher).Flush()
					select {
					case <-release:
						io.WriteString(w, "last\n")
					case <-r.Context().Done():
					}
				}))
				server.EnableHTTP2 = true
				server.StartTLS()
				t.Cleanup(server.Close)

				roots := x509.NewCertPool()
				roots.AddCert(server.Certificate())
				transport := &http.Transport{
					ForceAttemptHTTP2: true,
					TLSClientConfig:   &tls.Config{RootCAs: roots},
				}
				defer transport.CloseIdleConnections()

				roundTrip := transport.RoundTrip
				snapshot := transport.HTTP2Connections
				if adapter {
					linked, err := http2.ConfigureTransports(transport)
					if err != nil {
						t.Fatal(err)
					}
					linked.TLSClientConfig = transport.TLSClientConfig
					roundTrip = linked.RoundTrip
					snapshot = linked.HTTP2Connections
				}

				if got := snapshot(); len(got) != 0 {
					t.Fatalf("cold snapshot has %d connections", len(got))
				}

				request := func(path string) (*http.Response, net.Conn) {
					var conn net.Conn
					ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
						GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn },
					})
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := roundTrip(req)
					if err != nil {
						t.Fatal(err)
					}
					if resp.ProtoMajor != 2 || conn == nil {
						t.Fatal("request did not use actual HTTP/2")
					}

					return resp, conn
				}

				first, firstConn := request("/active")
				defer first.Body.Close()
				prefix := make([]byte, len("first\n"))
				if _, err := io.ReadFull(first.Body, prefix); err != nil {
					t.Fatal(err)
				}

				connections := snapshot()
				if len(connections) != 1 {
					t.Fatalf("snapshot contains %d connections, want one", len(connections))
				}

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				err := connections[0].Ping(ctx)
				cancel()
				if err != nil {
					t.Fatal(err)
				}

				if mode == "probe-retire" {
					probe, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					connections[0].Retire(http.HTTP2RetirementOptions{
						ProbeContext: probe,
						ProbePayload: &[8]byte{},
						GoAway:       true,
					})
				} else if retire {
					connections[0].Retire()
					connections[0].Retire()
				} else if err := connections[0].Close(); err != nil {
					t.Fatal(err)
				}

				second, secondConn := request("/next")
				if firstConn == secondConn {
					t.Error("new request reused a maintained connection")
				}
				data, err := io.ReadAll(second.Body)
				second.Body.Close()
				if err != nil || string(data) != "next" {
					t.Fatalf("new connection: %q, %v", data, err)
				}

				unblock()
				data, err = io.ReadAll(first.Body)
				if retire {
					if err != nil || string(data) != "last\n" {
						t.Fatalf("retirement interrupted active body: %q, %v", data, err)
					}
				} else if err == nil {
					t.Fatal("force close did not interrupt active body")
				}

				// A stale handle cannot affect a newly established connection.
				connections[0].Close()
				third, thirdConn := request("/next")
				io.Copy(io.Discard, third.Body)
				third.Body.Close()
				if thirdConn != secondConn {
					t.Error("stale handle closed the replacement")
				}
			})
		}
	}
}
