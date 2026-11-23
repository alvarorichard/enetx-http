package http2

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type peerSettingsTransportConfig struct {
	idlePoolDialConfig
	conf Config
}

func (c peerSettingsTransportConfig) HTTP2Config() Config { return c.conf }

// This net.Conn models buffered socket writes and a separately driven peer.
// Every state transition is reached through real connection initialization or
// incoming HTTP/2 frames, without changing private protocol state in a test.
type peerSettingsConn struct {
	input  *io.PipeReader
	peer   *io.PipeWriter
	writes chan []byte
	closed atomic.Bool
	once   sync.Once
}

func newPeerSettingsConn(t *testing.T) *peerSettingsConn {
	t.Helper()
	r, w := io.Pipe()
	c := &peerSettingsConn{input: r, peer: w, writes: make(chan []byte, 16)}
	t.Cleanup(func() { c.Close() })
	return c
}

func (c *peerSettingsConn) Read(p []byte) (int, error) { return c.input.Read(p) }

func (c *peerSettingsConn) Write(p []byte) (int, error) {
	c.writes <- slices.Clone(p)
	return len(p), nil
}

func (c *peerSettingsConn) Close() error {
	c.once.Do(func() {
		c.closed.Store(true)
		c.input.Close()
		c.peer.Close()
	})
	return nil
}

func (*peerSettingsConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (*peerSettingsConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (*peerSettingsConn) SetDeadline(time.Time) error      { return nil }
func (*peerSettingsConn) SetReadDeadline(time.Time) error  { return nil }
func (*peerSettingsConn) SetWriteDeadline(time.Time) error { return nil }

func (c *peerSettingsConn) output(t *testing.T) []byte {
	t.Helper()
	select {
	case data := <-c.writes:
		return data
	case <-time.After(5 * time.Second):
		t.Fatal("no expected client write")
		return nil
	}
}

func (c *peerSettingsConn) settings(t *testing.T, settings ...Setting) {
	t.Helper()
	var wire bytes.Buffer
	if err := NewFramer(&wire, nil).WriteSettings(settings...); err != nil {
		t.Fatal(err)
	}
	if _, err := c.peer.Write(wire.Bytes()); err != nil {
		t.Fatal(err)
	}
	frame, err := NewFramer(nil, bytes.NewReader(c.output(t))).ReadFrame()
	if ack, ok := frame.(*SettingsFrame); err != nil || !ok || !ack.IsAck() {
		t.Fatalf("wire SETTINGS did not receive exactly its ACK: %T %v", frame, err)
	}
}

func TestInitialPeerSettingsStateAndWireOwnership(t *testing.T) {
	conn := newPeerSettingsConn(t)
	settings := []Setting{
		{SettingHeaderTableSize, 0}, {SettingMaxFrameSize, 32768},
		{SettingMaxConcurrentStreams, 2}, {SettingMaxHeaderListSize, 0},
		{SettingInitialWindowSize, 0}, {SettingEnableConnectProtocol, 1},
		{SettingEnablePush, 0}, {SettingID(60000), 42},
	}
	var calls atomic.Int32
	fp := &Fingerprint{InitialPeerSettings: func(got net.Conn) ([]Setting, error) {
		if got != conn {
			t.Error("initializer did not receive the actual selected connection")
		}
		calls.Add(1)
		return settings, nil
	}}
	transport := NewTransport(peerSettingsTransportConfig{conf: Config{Fingerprint: fp}})
	cc, err := transport.newClientConn(conn, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	initial := conn.output(t)
	if !bytes.HasPrefix(initial, []byte(clientPreface)) {
		t.Fatal("client preface was lost")
	}
	fr := NewFramer(nil, bytes.NewReader(initial[len(clientPreface):]))
	for {
		frame, err := fr.ReadFrame()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if settings, ok := frame.(*SettingsFrame); ok && settings.IsAck() {
			t.Fatal("initial peer settings produced a synthetic ACK")
		}
	}
	cc.mu.Lock()
	if cc.seenSettings || !cc.wantSettingsAck || cc.maxConcurrentStreams != 2 ||
		cc.maxFrameSize != 32768 || cc.peerMaxHeaderListSize != 0 || cc.flow.initial != 0 ||
		cc.peerMaxHeaderTableSize != 0 || !cc.extendedConnectAllowed {
		t.Errorf("initial settings did not apply independently of wire state")
	}
	cc.mu.Unlock()
	select {
	case <-cc.seenSettingsChan:
		t.Fatal("initial peer settings signaled wire SETTINGS received")
	default:
	}
	settings[2].Val = 9 // The callback's result is no longer retained by the engine.
	fp.InitialPeerSettings = nil
	conn.settings(t) // Omission must not replace the explicit initial stream limit.
	cc.mu.Lock()
	if cc.maxConcurrentStreams != 2 || !cc.seenSettings || cc.peerMaxHeaderListSize != 0 {
		t.Error("the first omitted wire setting reset initial state")
	}
	cc.mu.Unlock()
	select {
	case <-cc.seenSettingsChan:
	default:
		t.Fatal("actual wire SETTINGS did not signal receipt")
	}
	conn.settings(t, Setting{SettingHeaderTableSize, 128}, Setting{SettingMaxFrameSize, 65536},
		Setting{SettingInitialWindowSize, math.MaxInt32}, Setting{SettingMaxConcurrentStreams, 3},
		Setting{SettingMaxHeaderListSize, 1000}, Setting{SettingEnableConnectProtocol, 0})
	cc.mu.Lock()
	if cc.maxConcurrentStreams != 3 || cc.maxFrameSize != 65536 || cc.peerMaxHeaderListSize != 1000 ||
		cc.flow.initial != math.MaxInt32 || cc.peerMaxHeaderTableSize != 128 || !cc.extendedConnectAllowed {
		t.Error("later wire settings failed to update or changed first-frame-only CONNECT capability")
	}
	cc.mu.Unlock()
	if calls.Load() != 1 {
		t.Fatalf("initializer ran %d times", calls.Load())
	}
}

func TestInitialPeerSettingsFirstWireConnectAndNativeDefaults(t *testing.T) {
	for _, fp := range []*Fingerprint{nil, {},
		{InitialPeerSettings: func(net.Conn) ([]Setting, error) { return nil, nil }},
		{InitialPeerSettings: func(net.Conn) ([]Setting, error) {
			return []Setting{{SettingEnableConnectProtocol, 1}, {SettingInitialWindowSize, math.MaxInt32}}, nil
		}},
	} {
		conn := newPeerSettingsConn(t)
		transport := NewTransport(peerSettingsTransportConfig{conf: Config{Fingerprint: fp}})
		cc, err := transport.newClientConn(conn, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cc.Close() })
		conn.output(t)
		conn.settings(t, Setting{SettingEnableConnectProtocol, 0})
		cc.mu.Lock()
		if cc.maxConcurrentStreams != defaultMaxConcurrentStreams || cc.extendedConnectAllowed {
			t.Error("native first-wire defaults changed")
		}
		cc.mu.Unlock()
		conn.settings(t, Setting{SettingEnableConnectProtocol, 1}, Setting{SettingInitialWindowSize, 0})
		cc.mu.Lock()
		if cc.extendedConnectAllowed || cc.flow.initial != 0 {
			t.Error("later CONNECT or zero-window update did not retain native behavior")
		}
		cc.mu.Unlock()
	}
}

func TestInitialPeerSettingsDuplicatesFollowWireOrder(t *testing.T) {
	conn := newPeerSettingsConn(t)
	fp := &Fingerprint{InitialPeerSettings: func(net.Conn) ([]Setting, error) {
		return []Setting{{SettingMaxConcurrentStreams, 0}, {SettingMaxConcurrentStreams, 2},
			{SettingHeaderTableSize, 128}, {SettingHeaderTableSize, 0}}, nil
	}}
	cc, err := NewTransport(peerSettingsTransportConfig{conf: Config{Fingerprint: fp}}).newClientConn(conn, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	conn.output(t)
	conn.settings(t)
	cc.mu.Lock()
	if cc.maxConcurrentStreams != 2 || cc.peerMaxHeaderTableSize != 0 {
		t.Error("ordered initial duplicate settings did not use the last value")
	}
	cc.mu.Unlock()
}

func TestInitialPeerSettingsRejectBeforeAnyOutput(t *testing.T) {
	sentinel := errors.New("peer settings unavailable")
	for _, tc := range []struct {
		name     string
		settings []Setting
		err      error
		want     error
	}{
		{name: "callback", err: sentinel, want: sentinel},
		{name: "frame-low", settings: []Setting{{SettingMaxFrameSize, 16383}}, want: ConnectionError(ErrCodeProtocol)},
		{name: "frame-high", settings: []Setting{{SettingMaxFrameSize, 1 << 24}}, want: ConnectionError(ErrCodeProtocol)},
		{name: "window-high", settings: []Setting{{SettingInitialWindowSize, 1 << 31}}, want: ConnectionError(ErrCodeFlowControl)},
		{name: "push-invalid", settings: []Setting{{SettingEnablePush, 2}}, want: ConnectionError(ErrCodeProtocol)},
		{name: "connect-invalid", settings: []Setting{{SettingEnableConnectProtocol, 2}}, want: ConnectionError(ErrCodeProtocol)},
		{name: "late-invalid", settings: []Setting{{SettingInitialWindowSize, 0}, {SettingEnablePush, 2}}, want: ConnectionError(ErrCodeProtocol)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newPeerSettingsConn(t)
			fp := &Fingerprint{InitialPeerSettings: func(net.Conn) ([]Setting, error) { return tc.settings, tc.err }}
			transport := NewTransport(peerSettingsTransportConfig{conf: Config{Fingerprint: fp}})
			cc, err := transport.newClientConn(conn, false, nil)
			if cc != nil || !errors.Is(err, tc.want) || !conn.closed.Load() {
				t.Fatalf("initialization did not close/fail with expected cause: cc=%v err=%v closed=%t", cc != nil, err, conn.closed.Load())
			}
			select {
			case <-conn.writes:
				t.Fatal("invalid initial settings emitted HTTP/2 bytes")
			default:
			}
		})
	}
}

func TestInitialPeerSettingsConcurrentConnectionsStayIndependent(t *testing.T) {
	const count = 12
	connections := make([]*peerSettingsConn, count)
	indices := make(map[net.Conn]uint32, count)
	calls := make([]atomic.Int32, count)
	for i := range connections {
		connections[i] = newPeerSettingsConn(t)
		indices[connections[i]] = uint32(i)
	}
	fp := &Fingerprint{InitialPeerSettings: func(conn net.Conn) ([]Setting, error) {
		i, ok := indices[conn]
		if !ok {
			return nil, errors.New("unknown selected connection")
		}
		calls[i].Add(1)
		return []Setting{{SettingMaxConcurrentStreams, i}, {SettingInitialWindowSize, i}}, nil
	}}
	transport := NewTransport(peerSettingsTransportConfig{conf: Config{Fingerprint: fp}})
	var group sync.WaitGroup
	for i, conn := range connections {
		group.Go(func() {
			cc, err := transport.newClientConn(conn, false, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer cc.Close()
			conn.output(t)
			conn.settings(t)
			cc.mu.Lock()
			if cc.maxConcurrentStreams != uint32(i) || cc.flow.initial != int32(i) {
				t.Errorf("connection %d inherited another connection's settings", i)
			}
			cc.mu.Unlock()
		})
	}
	group.Wait()
	for i := range calls {
		if calls[i].Load() != 1 {
			t.Errorf("connection %d invoked initialization %d times", i, calls[i].Load())
		}
	}
}
