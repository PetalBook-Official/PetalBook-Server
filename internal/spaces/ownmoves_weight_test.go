package spaces

import (
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Files come and go while a space is measured; one that is gone by the time it is looked
// at is not counted and fails nothing.
func TestMeasuringASpaceThatIsWrittenTo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			for i := range 200 {
				_ = os.WriteFile(filepath.Join(root, strconv.Itoa(i)), []byte("x"), 0o644)
			}
			for i := range 200 {
				_ = os.Remove(filepath.Join(root, strconv.Itoa(i)))
			}
		}
	}()
	defer func() { stop.Store(true); <-done }()
	for range 500 {
		if _, err := notesWeight(root); err != nil {
			t.Fatal(err)
		}
	}
}

// A move that was cancelled as it was about to wait holds no uploads either.
func TestACancelledMoveOfOnesOwnLetsTheUploadsGo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, _ := f.space("Notes")
		f.m.setMoving(in.ID, MoveCopying)
		ownKind{f.m}.Ended(ctx, &store.Job{ID: "J1", Kind: store.JobStorageOwn, Subject: in.ID, State: store.JobCancelled, MadeBy: f.user.ID,
			Params: []byte(`{}`), Result: []byte(`{"moving":"git"}`)})
		f.m.as.mu.Lock()
		held := f.m.as.moving[in.ID]
		f.m.as.mu.Unlock()
		if held {
			t.Fatal("the uploads are still held")
		}
	})
}
