package httptrace_test

import (
	"context"
	stdtrace "net/http/httptrace"
	"reflect"
	"testing"

	"github.com/alvarorichard/enetx-http/httptrace"
)

func TestNetworkHooksComposeOnceAcrossProtocolLayers(t *testing.T) {
	var calls []string
	trace := func(name string) *httptrace.ClientTrace {
		return &httptrace.ClientTrace{
			DNSStart:     func(httptrace.DNSStartInfo) { calls = append(calls, name+"/dns-start") },
			DNSDone:      func(httptrace.DNSDoneInfo) { calls = append(calls, name+"/dns-done") },
			ConnectStart: func(string, string) { calls = append(calls, name+"/connect-start") },
			ConnectDone:  func(string, string, error) { calls = append(calls, name+"/connect-done") },
		}
	}
	ctx := httptrace.WithClientTrace(t.Context(), trace("first"))
	for range 3 {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {}})
	}

	ctx = httptrace.WithClientTrace(ctx, trace("second"))
	network := stdtrace.ContextClientTrace(ctx)
	network.DNSStart(stdtrace.DNSStartInfo{Host: "example.test"})
	network.DNSDone(stdtrace.DNSDoneInfo{})
	network.ConnectStart("tcp", "127.0.0.1:443")
	network.ConnectDone("tcp", "127.0.0.1:443", nil)
	want := []string{"second/dns-start", "first/dns-start", "second/dns-done", "first/dns-done",
		"second/connect-start", "first/connect-start", "second/connect-done", "first/connect-done"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("network hook sequence=%v, want %v", calls, want)
	}
}

func TestNetworkHookPreservesStandardContextTrace(t *testing.T) {
	var order []string
	ctx := stdtrace.WithClientTrace(context.Background(), &stdtrace.ClientTrace{
		ConnectStart: func(string, string) { order = append(order, "standard") },
	})
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		ConnectStart: func(string, string) { order = append(order, "fork") },
	})
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {}})
	stdtrace.ContextClientTrace(ctx).ConnectStart("tcp", "127.0.0.1:443")
	if !reflect.DeepEqual(order, []string{"fork", "standard"}) {
		t.Fatalf("standard/fork hooks=%v", order)
	}
}
