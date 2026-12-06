package spaces

import (
	"bytes"
	"io"
	"runtime"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// patternBody is n bytes made as they are read: the test never holds the file.
type patternBody struct{ left, at int64 }

func (p *patternBody) Read(b []byte) (int, error) {
	if p.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(b)) > p.left {
		b = b[:p.left]
	}
	for i := range b {
		b[i] = byte((p.at + int64(i)) * 13)
	}
	p.at += int64(len(b))
	p.left -= int64(len(b))
	return len(b), nil
}

// A large upload goes to the attachment repository from a stream: it is
// pushed with the bytes it had, is in the cache at once (no fetch to read it
// back), and the memory it took is a fraction of its size.
func TestALargeAttachmentGoesToTheRepositoryWithoutBeingHeldInMemory(t *testing.T) {
	// Not parallel: it counts the bytes the whole process allocates.
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		const size = 32 << 20
		want, _ := io.ReadAll(&patternBody{left: size})
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		as, err := a.h.Space.PutAssetFrom(space.Author{}, pageA, "big.bin", &patternBody{left: size}, 0, nil)
		runtime.ReadMemStats(&after)
		if err != nil || !as.Created || as.Size != size {
			t.Fatalf("%+v %v", as, err)
		}
		if !hasFile(t, a.aRemote, pageA+"/"+as.Name) {
			t.Fatalf("the attachment repository has %v", remoteFiles(t, a.aRemote))
		}
		n := a.r.fetchCount()
		body, etag, err := readAsset(t, a.h.Space, as.Rel)
		if err != nil || !bytes.Equal([]byte(body), want) || etag != gitstore.BlobID(want) {
			t.Fatalf("the file read back: %v (etag %s, want %s, %d bytes of %d)", err, etag, gitstore.BlobID(want), len(body), len(want))
		}
		if a.r.fetchCount() != n {
			t.Error("reading it back asked the remote: it was not cached")
		}
		// Held at once: the test's own copy above (want, and the read back)
		// is outside the measure, which ends before them.
		if grown := after.TotalAlloc - before.TotalAlloc; grown > size/2 {
			t.Errorf("a %d MiB upload allocated %d MiB", size>>20, grown>>20)
		}
	})
}
