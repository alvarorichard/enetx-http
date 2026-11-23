package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/httptest"
)

type blockedUploadBody struct {
	*io.PipeReader
	closes atomic.Int32
}

func (b *blockedUploadBody) Close() error {
	b.closes.Add(1)
	return b.PipeReader.Close()
}

// A socket close does not release a reader waiting for its next application
// portion. Error handling must close that body before waiting for writeLoop.
func TestStreamingBodyUnblocksOnTransportFailure(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "peer-close"} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/known=%t", mode, known), func(t *testing.T) {
				prefix := make(chan struct{}, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body := make([]byte, 5)
					if _, err := io.ReadFull(r.Body, body); err != nil {
						t.Error(err)
						return
					}

					prefix <- struct{}{}
					if mode == "peer-close" {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}

						conn.Close()
						return
					}

					io.Copy(io.Discard, r.Body)
				}))
				defer server.Close()
				transport := &http.Transport{}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport}
				if mode == "timeout" {
					client.Timeout = time.Second
				}

				reader, writer := io.Pipe()
				defer writer.Close()
				defer reader.Close()
				body := &blockedUploadBody{PipeReader: reader}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, "POST", server.URL, body)
				if err != nil {
					t.Fatal(err)
				}

				if known {
					req.ContentLength = 10
				}

				done := make(chan error, 1)
				go func() {
					response, err := client.Do(req)
					if response != nil {
						response.Body.Close()
					}

					done <- err
				}()
				if _, err := writer.Write([]byte("first")); err != nil {
					t.Fatal(err)
				}

				select {
				case <-prefix:
				case <-time.After(3 * time.Second):
					t.Fatal("prefix was not delivered before EOF")
				}

				if mode == "cancel" {
					cancel()
				}

				select {
				case err := <-done:
					if err == nil {
						t.Fatal("incomplete upload succeeded")
					}

					if mode == "cancel" && !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}

					if mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("transport waited for a blocked body without closing it")
				}

				if got := body.closes.Load(); got != 1 {
					t.Fatalf("body closes=%d, want 1", got)
				}
			})
		}
	}
}
