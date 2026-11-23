//go:build !nethttpomithttp2

package http_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alvarorichard/enetx-http"
	"github.com/alvarorichard/enetx-http/http2"
)

func TestHTTP2RetirementSendsZeroProbeThenGoAwayAfterDrain(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	probe, barrier, goAway := make(chan struct{}), make(chan struct{}), make(chan struct{})
	allowAck := make(chan struct{})
	var ackOnce sync.Once
	defer ackOnce.Do(func() { close(allowAck) })
	frames := make(chan *http2.Framer, 1)
	streamIDs := make(chan uint32, 1)
	failures := make(chan error, 1)
	var writeMu sync.Mutex
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			failures <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		preface := make([]byte, len(http2.ClientPreface))
		if _, err = io.ReadFull(conn, preface); err != nil {
			failures <- err
			return
		}
		if string(preface) != http2.ClientPreface {
			failures <- fmt.Errorf("bad preface")
			return
		}
		fr := http2.NewFramer(conn, conn)
		if err = fr.WriteSettings(); err != nil {
			failures <- err
			return
		}
		frames <- fr
		probeSeen := false
		for {
			frame, err := fr.ReadFrame()
			if err != nil {
				failures <- err
				return
			}
			switch f := frame.(type) {
			case *http2.SettingsFrame:
				if !f.IsAck() {
					writeMu.Lock()
					err = fr.WriteSettingsAck()
					writeMu.Unlock()
				}
			case *http2.HeadersFrame:
				streamIDs <- f.StreamID
				writeMu.Lock()
				err = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: f.StreamID, EndHeaders: true, BlockFragment: []byte{0x88}})
				writeMu.Unlock()
			case *http2.PingFrame:
				if f.IsAck() {
					close(barrier)
					continue
				}
				if f.Data != [8]byte{} {
					failures <- fmt.Errorf("probe payload %x", f.Data)
					return
				}
				if probeSeen {
					failures <- fmt.Errorf("duplicate probe for outstanding payload")
					return
				}
				probeSeen = true
				close(probe)
				<-allowAck
				writeMu.Lock()
				err = fr.WritePing(true, f.Data)
				if err == nil {
					err = fr.WritePing(false, [8]byte{1})
				}
				writeMu.Unlock()
			case *http2.GoAwayFrame:
				if f.ErrCode != http2.ErrCodeNo || f.LastStreamID != 0 {
					failures <- fmt.Errorf("GOAWAY %v/%d", f.ErrCode, f.LastStreamID)
					return
				}
				close(goAway)
				return
			}
			if err != nil {
				failures <- err
				return
			}
		}
	}()
	transport := &http2.Transport{AllowHTTP: true, DialTLSContext: func(ctx context.Context, network, address string, _ *tls.Config) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+listener.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	connections := transport.HTTP2Connections()
	if len(connections) != 1 {
		t.Fatalf("connections: %d", len(connections))
	}
	connections[0].Retire(http.HTTP2RetirementOptions{GoAway: true, ProbeContext: ctx, ProbePayload: &[8]byte{}})
	wait := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case err := <-failures:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	wait(probe)
	connections[0].Retire(http.HTTP2RetirementOptions{
		GoAway:       true,
		ProbeContext: ctx,
		ProbePayload: &[8]byte{},
	})
	ackOnce.Do(func() { close(allowAck) })
	wait(barrier)
	select {
	case <-goAway:
		t.Fatal("GOAWAY preceded the active response")
	default:
	}
	fr, id := <-frames, <-streamIDs
	writeMu.Lock()
	err = fr.WriteData(id, true, []byte("ok"))
	writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "ok" {
		t.Fatalf("body %q: %v", body, err)
	}
	wait(goAway)
}
