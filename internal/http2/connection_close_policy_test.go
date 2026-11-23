package http2_test

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"

	"github.com/alvarorichard/enetx-http"
	. "github.com/alvarorichard/enetx-http/internal/http2"
)

func TestConnectionClosePolicy(t *testing.T) {
	for _, mode := range []string{"idle", "retirement", "forced", "eof", "protocol", "shutdown", "blocked-write"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int
				var observed ConnectionCloseInfo
				tc := newTestClientConn(t, func(tr *http.Transport) {
					if tr.HTTP2 == nil {
						tr.HTTP2 = new(http.HTTP2Config)
					}

					tr.HTTP2.Fingerprint = &http.HTTP2Fingerprint{ConnectionClosePolicy: func(info ConnectionCloseInfo) ConnectionCloseOptions {
						calls++
						observed = info
						return ConnectionCloseOptions{SendGoAway: true, Code: ErrCodeNo}
					}}
				})
				tc.greet()
				wantLast := uint32(0)
				wantCode := ErrCodeNo
				switch mode {
				case "idle":
					tc.cc.Retire(nil, nil, false)
				case "retirement":
					tc.cc.Retire(nil, nil, true)
				case "forced":
					tc.cc.Close()
				case "eof":
					// Peer half-close: client reads EOF but may still write its
					// final frame, as after a TLS close_notify.
					tc.netconn.rem.setReadError(io.EOF)
				case "protocol":
					if err := tc.fr.WriteRawFrame(FrameData, 0, 0, nil); err != nil {
						t.Fatal(err)
					}

					wantCode = ErrCodeProtocol
				case "shutdown":
					if err := tc.cc.Shutdown(t.Context()); err != nil {
						t.Fatal(err)
					}

					wantLast = 1
				case "blocked-write":
					tc.netconn.SetReadBufferSize(0)
					tc.cc.Retire(nil, nil, false)
				}

				if mode == "blocked-write" {
					tc.netconn.loc.setWriteError(io.ErrClosedPipe)
					synctest.Wait()
				} else {
					tc.wantGoAway(wantLast, wantCode)
				}

				tc.wantClosed()
				if calls != 1 {
					t.Errorf("close policy calls=%d, want 1", calls)
				}

				if mode == "eof" && !errors.Is(observed.Cause, io.EOF) {
					t.Errorf("lost EOF cause: %v", observed.Cause)
				}
			})
		})
	}
}
