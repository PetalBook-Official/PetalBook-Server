package connections_test

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/connections/conntest"
)

func TestVerifyContents(t *testing.T) {
	big := bytes.Repeat([]byte("petal "), 30_000)
	for _, sha256ID := range []bool{false, true} {
		for _, data := range [][]byte{nil, []byte("x"), big} {
			id, size := conntest.BlobID(data, sha256ID), int64(len(data))
			read := func(sent []byte, one bool) ([]byte, error) {
				var src io.Reader = bytes.NewReader(sent)
				if one {
					src = iotest.OneByteReader(src)
				}
				rc, err := connections.VerifyContents(io.NopCloser(src), id, size)
				must(t, err)
				defer rc.Close()
				return io.ReadAll(rc)
			}
			if got, err := read(data, false); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("good, %d bytes: %v", size, err)
			}
			bad := map[string][]byte{"long": append(append([]byte{}, data...), '!')}
			if size > 0 {
				wrong := append([]byte{}, data...)
				wrong[0] ^= 1
				bad["bad"], bad["short"] = wrong, data[:size-1]
			}
			for name, sent := range bad {
				got, err := read(sent, size == 1)
				if !errors.Is(err, connections.ErrContentMismatch) {
					t.Fatalf("%s, %d bytes: %v", name, size, err)
				}
				if int64(len(got)) >= size && size > 0 {
					t.Fatalf("%s, %d bytes: all of %d were given out", name, size, len(got))
				}
			}
		}
	}
	for _, x := range []struct {
		id   string
		size int64
	}{{"abc", 1}, {conntest.BlobID(nil, false), -1}} {
		if _, err := connections.VerifyContents(io.NopCloser(bytes.NewReader(nil)), x.id, x.size); err == nil {
			t.Fatalf("%q %d was accepted", x.id, x.size)
		}
	}
}
