package http2_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/alvarorichard/enetx-http"
	. "github.com/alvarorichard/enetx-http/internal/http2"
)

func TestHealthCheckPayloadIsFrozenAndPeerPingIsEchoed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		payload := [8]byte{}
		tc := newTestClientConn(t, func(config *http.HTTP2Config) {
			config.SendPingTimeout = time.Second
			config.PingTimeout = time.Second
			config.Fingerprint = &http.HTTP2Fingerprint{HealthCheckPayload: &payload}
		})
		tc.greet()
		payload[0] = 99
		for range 2 {
			time.Sleep(time.Second)
			ping := readFrame[*PingFrame](t, tc)
			if ping.IsAck() || ping.Data != ([8]byte{}) {
				t.Fatalf("automatic PING changed: %+v", ping)
			}

			tc.writePing(true, ping.Data)
		}

		peer := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
		tc.writePing(false, peer)
		ping := readFrame[*PingFrame](t, tc)
		if !ping.IsAck() || ping.Data != peer {
			t.Fatalf("peer PING was not echoed: %+v", ping)
		}
	})
}
