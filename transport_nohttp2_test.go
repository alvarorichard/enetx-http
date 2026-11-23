//go:build nethttpomithttp2

package http

import (
	"errors"
	"testing"
)

func TestOmittedHTTP2HooksReturnUnsupportedWithoutOpeningConnections(t *testing.T) {
	if !omitBundledHTTP2 {
		t.Fatal("the build constraint did not disable bundled HTTP/2")
	}

	transport := new(Transport)
	transport.configureHTTP2(Protocols{})
	if transport.hasHTTP2Connection(connectMethod{}) || transport.http2Connections() != nil {
		t.Fatal("HTTP/2-free transport claimed to own an HTTP/2 pool")
	}

	if conn, err := transport.http2AddConn("https", "example.com:443", nil); conn != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("AddConn did not report unavailable HTTP/2: %v %v", conn, err)
	}

	if conn, roundTripper, err := transport.http2ExternalDial(t.Context(), connectMethod{}); conn != nil || roundTripper != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("HTTP/2 dial did not report unsupported: %v", err)
	}

	if conn, err := transport.http2NewClientConn(nil, nil); conn != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("NewClientConn did not report unavailable HTTP/2: %v %v", conn, err)
	}

	if conn, err := transport.http2NewClientConnFromContext(t.Context()); conn != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("context hook did not report unavailable HTTP/2: %v %v", conn, err)
	}

	server := new(Server)
	server.configureHTTP2()
	server.setHTTP2Config(nil)
	server.serveHTTP2Conn(t.Context(), nil, nil, false, nil, nil)
	pooled := new(http2Transport)
	pooled.CloseIdleConnections()
	if got := pooled.IdleConnStrsForTesting(); got != nil {
		t.Fatalf("disabled engine exposed idle HTTP/2 connections: %v", got)
	}
}

func TestOmittedHTTP2RoundTripperCannotSilentlySendHTTP1(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered != noHTTP2 {
			t.Fatalf("missing HTTP/2 engine failed without its explicit diagnostic: %v", recovered)
		}
	}()
	http2RoundTripper{}.RoundTrip(new(Request))
}
