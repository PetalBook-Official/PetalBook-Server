package assetrepo

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A directory left holding the clone of another repository (a crash in the
// middle of a swap) is not read as the repository the row names: its table
// would list the other repository's files under this address.
func TestOpenStartsAfreshWhenTheDirectoryHoldsAnotherRepository(t *testing.T) {
	ctx := context.Background()
	other, named := remoteWith(t, 2), remoteWith(t, 0)
	cache := newCache(t)
	dir := filepath.Join(t.TempDir(), "meta")
	r, err := Open(ctx, Options{Space: "s", Dir: dir, URL: "file://" + other, Cache: cache, AllowUnsafe: true, FetchFresh: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	if n := r.Count(); n != 2 {
		t.Fatalf("the other repository lists %d files", n)
	}
	r.CloseWait()
	r, err = Open(ctx, Options{Space: "s", Dir: dir, URL: "file://" + named, Cache: cache, AllowUnsafe: true, FetchFresh: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if n := r.Count(); n != 0 {
		t.Fatalf("opened under another address, the table lists %d files of the other repository", n)
	}
	if _, _, err := r.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	if n := r.Count(); n != 0 {
		t.Fatalf("after a refresh, the table lists %d files", n)
	}
}
