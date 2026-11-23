package chunked_test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/alvarorichard/enetx-http/internal"
)

type chunkFailureWriter struct {
	bytes.Buffer
	calls, fail int
	short       bool
	err         error
}

func (w *chunkFailureWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == w.fail {
		if w.short {
			return w.Buffer.Write(p[:len(p)-1])
		}

		return 0, w.err
	}

	return w.Buffer.Write(p)
}

func (w *chunkFailureWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func TestChunkedWriterPreservesFailureAndPayloadCount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fail, want int
		short      bool
	}{
		{"header", 1, 0, false},
		{"body", 2, 0, false},
		{"short-body", 2, 2, true},
		{"terminator", 3, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := errors.New("chunk writer failed")
			writer := &chunkFailureWriter{fail: tc.fail, short: tc.short, err: sentinel}
			n, err := internal.NewChunkedWriter(writer).Write([]byte("abc"))
			wantError := sentinel
			if tc.short {
				wantError = io.ErrShortWrite
			}

			if n != tc.want || !errors.Is(err, wantError) || writer.calls != tc.fail {
				t.Fatalf("failure count/cause changed: n=%d calls=%d err=%v", n, writer.calls, err)
			}
		})
	}
}
