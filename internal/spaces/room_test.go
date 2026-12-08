package spaces

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// writeFiles puts n files of size bytes each in dir (made if needed).
func writeFiles(t *testing.T, dir string, n, size int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size)
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d-%d", time.Now().UnixNano(), i)), buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// An upload into a space near the limit used to walk the whole space each time,
// one walk at a time for the whole server: on a space of 50,000 files that is
// about half a second per upload, and eight uploads at once took 4.5 s for the
// last of them. A walk is now shared by the uploads that wait for it and reused,
// with the bytes accepted since, for roomFresh; the bytes stay counted.
func TestUploadsNearTheLimitShareOneMeasurement(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	// No background measurement: the walks counted are the uploads'.
	f := remoteManager(t, st, func(o *Options) { o.SizeEvery = -1 })
	in, h := f.space("Notes")
	defer h.Release()
	root, _ := f.m.paths(in.ID)
	writeFiles(t, filepath.Join(root, "files"), 200, 10_000) // 2 MB
	size, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	limit := size + 200_000 // within 10 %: every upload is near the limit
	if _, _, err := setStorage(f.m, ctx, func(s *StorageSettings) error { s.LocalSpaces.MaxBytes = &limit; return nil }); err != nil {
		t.Fatal(err)
	}
	walks := f.m.walks.Load()
	// Eight at once, then ten one after the other: one walk between them.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = f.m.CheckRoom(ctx, h, 1000) }()
	}
	wg.Wait()
	for i := 0; i < 10; i++ {
		if err := f.m.CheckRoom(ctx, h, 1000); err != nil {
			t.Fatal(err)
		}
	}
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := f.m.walks.Load() - walks; n > 1 {
		t.Fatalf("18 uploads near the limit walked the space %d times; want at most 1", n)
	}

	// The bytes accepted are counted: what would take the space over the limit,
	// counting them, is measured again, and refused when the files are there.
	writeFiles(t, filepath.Join(root, "files"), 18, 1000)
	var full *SpaceFullError
	if err := f.m.CheckRoom(ctx, h, 190_000); !errors.As(err, &full) {
		t.Fatalf("an upload over the limit with what was accepted: %v", err)
	}
	// It was measured again, so the room left is what is on disk.
	if full.Size < size+18_000 {
		t.Fatalf("the size refused with is %d, want at least %d", full.Size, size+18_000)
	}
	// A refusal right after a measurement does not walk again.
	walks = f.m.walks.Load()
	for i := 0; i < 5; i++ {
		if err := f.m.CheckRoom(ctx, h, 190_000); !errors.As(err, &full) {
			t.Fatalf("%v", err)
		}
	}
	if n := f.m.walks.Load() - walks; n != 0 {
		t.Fatalf("refusals right after a measurement walked %d times", n)
	}
	// After roomFresh the space is measured again.
	f.clk.Advance(roomFresh + time.Second)
	walks = f.m.walks.Load()
	if err := f.m.CheckRoom(ctx, h, 1000); err != nil {
		t.Fatal(err)
	}
	if n := f.m.walks.Load() - walks; n != 1 {
		t.Fatalf("an upload after the measurement went stale walked %d times, want 1", n)
	}
	// Removing files (attachments removed: QueueSize) forgets the measurement,
	// so the next upload sees the room they left.
	if err := os.RemoveAll(filepath.Join(root, "files")); err != nil {
		t.Fatal(err)
	}
	if err := f.m.QueueSize(ctx, in.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.m.CheckRoom(ctx, h, 190_000); err != nil {
		t.Fatalf("after the files were removed: %v", err)
	}
}
