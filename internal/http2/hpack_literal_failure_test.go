package http2

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/net/http2/hpack"
)

func TestHPACKLiteralAdapterRejectsMalformedCodecOutputWithoutChangingPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wire   []byte
		config *HPACKConfig
		want   string
	}{
		{"truncated-name-index", []byte{0x7f}, &HPACKConfig{Huffman: HPACKHuffmanNever}, "invalid HPACK name index"},
		{"unfinished-name-index", []byte{0x7f, 0x80}, &HPACKConfig{Huffman: HPACKHuffmanNever}, "invalid HPACK name index"},
		{"missing-without-index-field", nil, nil, "unexpected HPACK literal"},
		{"indexed-without-index-field", []byte{0x82}, nil, "unexpected HPACK literal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection := new(ClientConn)
			connection.henc = hpack.NewEncoder(&connection.hbuf)
			connection.hbuf.WriteByte(0x82) // A preceding valid :method GET field.
			start := connection.hbuf.Len()
			connection.hbuf.Write(tc.wire)
			before := bytes.Clone(connection.hbuf.Bytes())
			err := connection.finishFingerprintHeader(start,
				hpack.HeaderField{Name: "x-private", Value: "value"}, HPACKWithoutIndexing, tc.config, 0)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("malformed codec output was accepted or failed elsewhere: %v", err)
			}

			if !bytes.Equal(before, connection.hbuf.Bytes()) || connection.fingerprintTable != nil {
				t.Fatal("failed wire adaptation modified preceding fields or table bookkeeping")
			}
		})
	}
}
