package assetbucket_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/connections/conntest"
)

func TestGetRange(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c := newClient(t, fake, "pb/")
	data := bytes.Repeat([]byte("attachment "), 5000)
	size := int64(len(data))
	fake.Set("pb/a", data)
	read := func(cx context.Context, key string, size, from, n int64) ([]byte, error) {
		rc, err := c.GetRange(cx, key, size, from, n, 100*time.Millisecond)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	}
	for _, ignored := range []bool{false, true} {
		fake.FailGets(&conntest.FileFaults{IgnoreRange: ignored})
		for _, r := range [][2]int64{{0, -1}, {20_000, -1}, {100, 50}, {size - 5, 100}} {
			got, err := read(ctx, "pb/a", size, r[0], r[1])
			end := size
			if r[1] >= 0 && r[0]+r[1] < size {
				end = r[0] + r[1]
			}
			if err != nil || !bytes.Equal(got, data[r[0]:end]) {
				t.Fatalf("%v (ignored %v): %d bytes, %v", r, ignored, len(got), err)
			}
		}
	}
	if _, err := read(ctx, "pb/none", size, 0, -1); assetbucket.KindOf(err) != assetbucket.KindNotFound {
		t.Fatalf("not found: %v", err)
	}
	if _, err := read(ctx, "pb/a", size+1, 10, -1); assetbucket.KindOf(err) != assetbucket.KindChecksum {
		t.Fatalf("another size: %v", err)
	}
	if _, err := read(ctx, "pb/a", size, size, -1); !errors.Is(err, connections.ErrRangeNotSatisfiable) {
		t.Fatalf("past the end: %v", err)
	}
	fake.FailGets(&conntest.FileFaults{Gzip: true})
	if _, err := read(ctx, "pb/a", size, 0, -1); err == nil {
		t.Fatal("a compressed answer was accepted")
	}
	fake.FailGets(&conntest.FileFaults{Cut: true, CutAfter: 100})
	if _, err := read(ctx, "pb/a", size, 10, -1); err == nil {
		t.Fatal("a cut answer was accepted")
	}
	fake.FailGets(&conntest.FileFaults{Stall: true, StallAfter: 100})
	if _, err := read(ctx, "pb/a", size, 0, -1); err == nil {
		t.Fatal("a stalled answer was accepted")
	}
	select {
	case <-fake.Files().Gone():
	case <-time.After(3 * time.Second):
		t.Fatal("the connection stayed open")
	}
	cx, cancel := context.WithCancel(ctx)
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := read(cx, "pb/a", size, 0, -1); !errors.Is(err, context.Canceled) {
		t.Fatalf("ended: %v", err)
	}
}
