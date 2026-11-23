package http2

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/cryptotest"
)

type fingerprintErrorWriter struct{ err error }

func (w fingerprintErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestFingerprintRejectsInvalidWindowAndBufferPolicies(t *testing.T) {
	for _, tc := range []struct {
		name string
		fp   Fingerprint
		want string
	}{
		{"negative-buffer", Fingerprint{WriteBufferSize: -1}, "writer buffer"},
		{"oversized-buffer", Fingerprint{WriteBufferSize: 1<<20 + 1}, "writer buffer"},
		{"invalid-hpack", Fingerprint{HPACK: &HPACKConfig{Huffman: 255}}, "HPACK"},
		{"shrinking-window", Fingerprint{StreamReceiveWindow: 1023}, "must not shrink"},
		{"overflow-window", Fingerprint{StreamReceiveWindow: 1 << 31}, "must not shrink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := &ClientConn{initialStreamRecvWindowSize: 1024}
			err := cc.applyFingerprint(&Config{Fingerprint: &tc.fp})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid policy was accepted or failed elsewhere: %v", err)
			}
		})
	}
}

func TestFingerprintPriorityAndInitialWindowWriteFailures(t *testing.T) {
	sentinel := errors.New("HTTP/2 frame writer failed")
	for _, stream := range []uint32{0, 2, 0x7fffffff} {
		cc := &ClientConn{fr: NewFramer(io.Discard, nil), fingerprint: &Fingerprint{PriorityFrames: []PriorityFrame{{StreamID: stream}}}}
		if err := cc.writeFingerprintPriorities(); err == nil || !strings.Contains(err.Error(), "priority stream ID") || cc.nextStreamID != 0 {
			t.Fatalf("invalid priority reserved a stream: id=%d next=%d err=%v", stream, cc.nextStreamID, err)
		}
	}

	cc := &ClientConn{fr: NewFramer(fingerprintErrorWriter{sentinel}, nil), fingerprint: &Fingerprint{PriorityFrames: []PriorityFrame{{StreamID: 3}}}}
	if err := cc.writeFingerprintPriorities(); !errors.Is(err, sentinel) || cc.nextStreamID != 0 {
		t.Fatalf("failed priority was committed: next=%d err=%v", cc.nextStreamID, err)
	}

	cc = &ClientConn{fr: NewFramer(fingerprintErrorWriter{sentinel}, nil),
		fingerprint: &Fingerprint{StreamReceiveWindow: 4096}, initialStreamRecvWindowSize: 1024}
	if err := cc.writeInitialStreamWindow(1); !errors.Is(err, sentinel) {
		t.Fatalf("initial stream credit lost writer failure: %v", err)
	}
}

func TestHPACKNameIndexRejectsUnfinishedContinuation(t *testing.T) {
	for _, data := range [][]byte{{0x3f}, {0x3f, 0x80}, append([]byte{0x3f}, bytes.Repeat([]byte{0x80}, 9)...)} {
		if _, err := readHPACKIndex(data, 6); err == nil {
			t.Fatalf("invalid HPACK integer accepted: %x", data)
		}
	}
}

func TestPingCancellationAndWriterFailurePreserveCause(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cc := new(ClientConn)
	if err := cc.Ping(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ping attempted I/O: %v", err)
	}

	sentinel := errors.New("PING writer failed")
	writer := bufio.NewWriter(fingerprintErrorWriter{sentinel})
	cc = &ClientConn{bw: writer, fr: NewFramer(writer, nil), pings: make(map[[8]byte]chan struct{}), readerDone: make(chan struct{})}
	if err := cc.Ping(t.Context()); !errors.Is(err, sentinel) {
		t.Fatalf("PING lost write error: %v", err)
	}
}

func TestRandomPingCollisionDoesNotJoinAnUnrelatedProbe(t *testing.T) {
	// The public Go test API reproduces one collision without replacing
	// crypto/rand.Reader or changing production entropy handling.
	cryptotest.SetGlobalRandom(t, 42)
	var occupied [8]byte
	rand.Read(occupied[:])
	cryptotest.SetGlobalRandom(t, 42)

	var wire bytes.Buffer
	writer := bufio.NewWriter(&wire)
	cc := &ClientConn{bw: writer, fr: NewFramer(writer, nil),
		pings: map[[8]byte]chan struct{}{occupied: make(chan struct{})}, readerDone: make(chan struct{})}
	written := make(chan struct{})
	wait, err := cc.startPing(t.Context(), func() { close(written) }, nil)
	if err != nil {
		t.Fatal(err)
	}

	<-written
	frame, err := NewFramer(nil, bytes.NewReader(wire.Bytes())).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}

	ping, ok := frame.(*PingFrame)
	if !ok || ping.Data == occupied || len(cc.pings) != 2 {
		t.Fatalf("random collision reused an unrelated acknowledgement: %v", frame)
	}

	close(cc.pings[ping.Data])
	if err := wait(); err != nil {
		t.Fatal(err)
	}

	select {
	case <-cc.pings[occupied]:
		t.Fatal("new ping consumed the unrelated acknowledgement")
	default:
	}
}

func TestPingFrameWriteFailureAndReaderClosurePreserveCause(t *testing.T) {
	for _, bufferSize := range []int{16, 4096} {
		sentinel := errors.New("PING stream closed")
		writer := bufio.NewWriterSize(fingerprintErrorWriter{sentinel}, bufferSize)
		cc := &ClientConn{bw: writer, fr: NewFramer(writer, nil),
			pings: make(map[[8]byte]chan struct{}), readerDone: make(chan struct{})}
		if err := cc.Ping(t.Context()); !errors.Is(err, sentinel) {
			t.Fatalf("buffer=%d lost PING frame/flush error: %v", bufferSize, err)
		}
	}

	sentinel := errors.New("peer closed while PING was outstanding")
	writer := bufio.NewWriter(io.Discard)
	cc := &ClientConn{bw: writer, fr: NewFramer(writer, nil), readerErr: sentinel,
		pings: make(map[[8]byte]chan struct{}), readerDone: make(chan struct{})}
	written := make(chan struct{})
	wait, err := cc.startPing(t.Context(), func() { close(written) }, nil)
	if err != nil {
		t.Fatal(err)
	}

	<-written
	close(cc.readerDone)
	if err := wait(); !errors.Is(err, sentinel) {
		t.Fatalf("PING lost terminal reader cause: %v", err)
	}
}
