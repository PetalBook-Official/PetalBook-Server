package api

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// The escape is found however the body arrives.
func TestTextBodyFindsTheEscapeAcrossReads(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]bool{
		`{"a":"x\u0000y"}`: true, `{"a":"\\\u0000"}`: true, `{"a":"\n\u0000"}`: true, `{"a":"\u0001\u0000"}`: true,
		`{"a":"\\u0000"}`: false, `{"a":"\\\\u0000"}`: false, `{"a":"\u0001"}`: false, `{"a":"\u00000"}`: true, `{"a":"u0000"}`: false,
	} {
		for _, one := range []bool{false, true} {
			var in io.Reader = strings.NewReader(body)
			if one {
				in = iotest.OneByteReader(in)
			}
			b := &textBody{ReadCloser: io.NopCloser(in)}
			got, err := io.ReadAll(b)
			if err != nil || string(got) != body || b.nul != want {
				t.Errorf("%s (byte by byte: %v): %v %v", body, one, b.nul, err)
			}
		}
	}
}
