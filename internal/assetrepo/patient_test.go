package assetrepo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
)

// A file that needs longer than one command to the remote may take, and longer
// than a reader waits, is had by a Patient caller; one whose own time is over
// says nothing of the remote.
func TestAPatientCallerHasAFileThatTakesLong(t *testing.T) {
	old := space.FetchWait
	space.FetchWait = 100 * time.Millisecond
	t.Cleanup(func() { space.FetchWait = old })
	run := &slowRunner{per: 600 * time.Millisecond}
	r, err := Open(context.Background(), Options{Space: "patient", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remoteWith(t, 2), Cache: newCache(t), Runner: run,
		AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	for try := 0; ; try++ { // a busy machine may take longer for the table
		if _, _, err = r.Refresh(context.Background(), true); err == nil {
			break
		}
		if try == 20 {
			t.Fatal(err)
		}
	}
	rels := relsOf(r)
	ctx := Patient(context.Background())
	short, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	var nc *space.NotCachedError
	if _, _, err := r.Open(short, rels[0]); !errors.As(err, &nc) {
		t.Fatalf("with no time left: %v", err)
	}
	if st := r.Status(); st.State != space.RemoteOK {
		t.Fatalf("the remote reads %s after a caller gave up", st.State)
	}
	f, _, err := r.Open(ctx, rels[0])
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got, err := r.FetchTo(ctx, rels[1:], t.TempDir()); err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
}
