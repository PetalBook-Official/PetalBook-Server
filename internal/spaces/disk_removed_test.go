package spaces

import (
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A file uploaded to the repository itself is taken out of it too when the space removes
// it during a later move, after it came back to the disk and was given the same repository.
func TestARemovalDuringAMoveTakesOutWhatAnUploadPutThere(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		rel := f.add("own.png", "OWN")
		f.tip = runGit(t, f.aRemote, "rev-parse", "main")
		f.start()
		f.back()
		if err := f.m.DisconnectAssets(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		f.once("copied-all", func() error {
			// A file that somebody else puts there, which the space never had.
			push(t, f.aRemote, "foreign/theirs.txt", "THEIRS")
			_, err := f.backend().Remove(ctx, []string{below(rel)}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{})
			return err
		})
		if _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.aRemote)); err != nil {
			t.Fatal(err)
		}
		delete(f.want, rel)
		if j := f.job(ended); j.State != store.JobDone {
			t.Fatalf("the move ended %s: %q %+v", j.State, j.Error, j.Failed)
		}
		if hasFile(t, f.aRemote, below(rel)) {
			t.Fatal("the removed file is in the repository still")
		}
		if !hasFile(t, f.aRemote, "foreign/theirs.txt") {
			t.Fatal("somebody else's file was deleted")
		}
		if _, _, err := readAsset(t, f.h.Space, rel); err == nil {
			t.Fatal("the removed file is back")
		}
		f.readsAll()
	})
}
