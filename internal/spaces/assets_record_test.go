package spaces

// What the server knows an attachment repository to hold is kept in the database
// (docs/api.md "Another attachment repository").

import (
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// dropClone takes away the server's clone of the space's attachment repository, as
// a restore from a backup or a lost disk does.
func (a *assetFixture) dropClone() {
	a.t.Helper()
	if r := a.m.forgetAssetRepo(a.in.ID); r != nil {
		r.CloseWait()
	}
	if err := os.RemoveAll(a.m.assetsDir(a.in.ID)); err != nil {
		a.t.Fatal(err)
	}
}

func (a *assetFixture) lackingRows() []string {
	a.t.Helper()
	rows, err := store.MissingAttachments(ctx, a.m.opt.Store.Q(), a.in.ID, "", 0)
	if err != nil {
		a.t.Fatal(err)
	}
	var out []string
	for _, f := range rows {
		out = append(out, "assets/"+f.Path)
	}
	return out
}

// Reading the list changes nothing, however it falls between the recording of a
// loss and the listing it was seen in.
func TestReadingTheMissingListDeletesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		a.refreshOld()
		// Said to be lacking and there: not listed, and left for what changes files.
		if err := store.AddMissingAttachments(ctx, st.Q(), a.in.ID, []store.MissingAttachment{{Path: below(rels[0]), Bytes: 1}}); err != nil {
			t.Fatal(err)
		}
		if got := a.missingRels(); len(got) != 0 {
			t.Fatalf("listed %v", got)
		}
		if got := a.lackingRows(); !slices.Equal(got, rels[:1]) {
			t.Fatalf("a read left %v", got)
		}

		emptied(t, a.aRemote, "branch deleted")
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
					if _, _, err := a.m.MissingAssets(ctx, a.h, "", 100); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
		a.refreshOld()
		close(stop)
		<-done
		if got := a.missingRels(); !slices.Equal(got, rels) {
			t.Fatalf("missing %v, want %v", got, rels)
		}
	})
}

// With no clone, or one made anew, what the repository lost is still seen.
func TestALossIsSeenWithoutTheCloneThatKnewTheFiles(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"branch deleted", "made again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a, want, _ := acrossFixture(t, st)
				defer a.h.Release()
				rels := slices.Sorted(maps.Keys(want))
				a.dropClone()
				emptied(t, a.aRemote, how)
				a.refreshOld()
				if got := a.missingRels(); !slices.Equal(got, rels) {
					t.Fatalf("missing %v, want %v", got, rels)
				}
				other := filterBare(t)
				_, err := a.across(other, false)
				refused(t, err)
				if _, err := a.across(other, true); err != nil {
					t.Fatal(err)
				}
				a.waitMove(MoveDone)
				holds(t, other, want)
			})
		})
	}
}

// The same address again, with no clone: the database says what was there.
func TestTheSameAddressAgainWithNoClone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		a.m.AssetCache().DropSpace(a.in.ID)
		a.dropClone()
		emptied(t, a.aRemote, "made again")
		req := fileTokenReq(a.aRemote)
		_, err := a.m.ConnectAssets(ctx, a.h, req)
		if got := refused(t, err); got.Files != int64(len(rels)) {
			t.Fatalf("%+v", got)
		}
		req.StartAgain = true
		if _, err := a.m.ConnectAssets(ctx, a.h, req); err != nil {
			t.Fatal(err)
		}
		if got := a.missingRels(); !slices.Equal(got, rels) {
			t.Fatalf("missing %v, want %v", got, rels)
		}
	})
}

// A repository emptied while the space is in the recycle bin is seen when it is back.
func TestALossWhileTheSpaceIsInTheRecycleBin(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		rels := slices.Sorted(maps.Keys(want))
		a.h.Release()
		item, err := a.m.RecycleSpace(ctx, store.AllTenants(), a.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		emptied(t, a.aRemote, "branch deleted")
		if _, err := a.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		if a.h, err = a.m.Open(ctx, a.user, a.in.ID); err != nil {
			t.Fatal(err)
		}
		defer a.h.Release()
		a.dropClone()
		a.refreshOld()
		if got := a.missingRels(); !slices.Equal(got, rels) {
			t.Fatalf("missing %v, want %v", got, rels)
		}
		_, err = a.across(filterBare(t), false)
		refused(t, err)
	})
}

// A move that goes on after a stop, its clone gone and the old repository emptied,
// takes nothing for deleted by its owner.
func TestALossWithNoCloneDuringAMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mu sync.Mutex
		var stopped bool
		reached := make(chan struct{})
		a, want, _ := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				mu.Lock()
				defer mu.Unlock()
				if s != "copied-all" || stopped {
					return nil
				}
				stopped = true
				close(reached)
				return errors.New("crash")
			}
		})
		rels := slices.Sorted(maps.Keys(want))
		old, other := a.assetsURL(), filterBare(t)
		if _, err := a.across(other, false); err != nil {
			t.Fatal(err)
		}
		<-reached
		a.h.Release()
		a.m.Close()
		if err := os.RemoveAll(a.m.assetsDir(a.in.ID)); err != nil {
			t.Fatal(err)
		}
		emptied(t, a.aRemote, "branch deleted")
		b := *a
		b.m = a.open(serving)
		h, err := b.m.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		b.h = h
		b.waitMove(MoveFailed)
		if got := b.assetsURL(); got != old {
			t.Fatalf("the space went to %s", got)
		}
		if got := b.missingRels(); !slices.Equal(got, rels) {
			t.Fatalf("missing %v, want %v", got, rels)
		}
	})
}

// A space from before the listing was recorded: the files its pages name are what
// the repository is taken to have held.
func TestASpaceWithNoRecordedListingIsHeldToItsPages(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		a.m.SetDraftRefs(noDrafts)
		rels := slices.Sorted(maps.Keys(want))
		named := rels[0]
		if _, err := a.h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Names"}}, Body: "![n](" + named + ")\n"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `DELETE FROM assets_listing`); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE remotes SET seen_head = ''`); err != nil {
			t.Fatal(err)
		}
		a.dropClone()
		emptied(t, a.aRemote, "branch deleted")
		a.m.refreshAssets(a.in.ID, a.h.Space)
		if got := a.missingRels(); !slices.Equal(got, rels[:1]) {
			t.Fatalf("missing %v, want %v", got, rels[:1])
		}
	})
}

// A removal that was put back hides nothing: history taken back to just after it
// lacks the file.
func TestARemovalThatWasUndoneHidesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := newCleanupFixture(t, st)
		defer c.h.Release()
		by := space.Author{Name: "Bo", Email: "bo@example.test"}
		res, err := c.h.Space.RemoveUnreferencedAttachments(ctx, by, space.CleanupInput{All: true})
		if err != nil || len(res.Removed) != 2 {
			t.Fatalf("%+v %v", res, err)
		}
		if _, err := c.h.Space.RestoreAttachments(ctx, by, []string{c.one}); err != nil {
			t.Fatal(err)
		}
		c.refreshOld()
		runGit(t, c.aRemote, "update-ref", "refs/heads/main", res.Commit)
		c.refreshOld()
		if got := c.missingRels(); !slices.Equal(got, []string{c.one}) {
			t.Fatalf("missing %v, want %v", got, c.one)
		}
		_, err = c.across(filterBare(t), false)
		refused(t, err)
	})
}

// Each loss is asked about once, and what is listed can be put aside.
func TestALossIsAskedAboutOnceAndCanBePutAside(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		a.m.AssetCache().DropSpace(a.in.ID)
		emptied(t, a.aRemote, "branch deleted")
		second := filterBare(t)
		_, err := a.across(second, false)
		refused(t, err)
		if _, err := a.across(second, true); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		if got := a.missingRels(); !slices.Equal(got, rels) {
			t.Fatalf("missing %v, want %v", got, rels)
		}
		third := filterBare(t)
		if _, err := a.across(third, false); err != nil {
			t.Fatalf("told already: %v", err)
		}
		a.waitMove(MoveDone)
		if got := a.missingRels(); !slices.Equal(got, rels) {
			t.Fatalf("missing %v, want %v", got, rels)
		}

		files, _, err := a.m.DismissMissing(ctx, a.h, []string{below(rels[1]), "p/never.png"}, false)
		if err != nil || files != 1 {
			t.Fatal(files, err)
		}
		if got := a.missingRels(); !slices.Equal(got, []string{rels[0], rels[2]}) {
			t.Fatalf("missing %v", got)
		}
		if files, _, err = a.m.DismissMissing(ctx, a.h, nil, true); err != nil || files != 2 {
			t.Fatal(files, err)
		}
		if got := a.lackingRows(); len(got) != 0 {
			t.Fatalf("still %v", got)
		}
	})
}

// A move that gave up on a copy it could not read takes the file for lacking when
// startAgain is asked again.
func TestStartAgainAfterAMoveGaveUpOnAnUnreadableCopy(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mods []func(*Options)
		fails := &fetchFails{}
		mods = []func(*Options){func(o *Options) {
			fails.Runner, o.RemoteRunner, o.ProbeAgain = o.RemoteRunner, fails, 10*time.Millisecond
		}}
		a := newAssetFixture(t, st, mods...)
		a.connectAssets()
		want := a.uploadBeforeMove()
		rels := slices.Sorted(maps.Keys(want))
		a.m.AssetCache().DropSpace(a.in.ID)
		for _, rel := range rels {
			writeOwn(t, a.m.ownPath(a.in.ID, below(rel)), want[rel])
		}
		bad := a.m.ownPath(a.in.ID, below(rels[0]))
		if err := os.Chmod(bad, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(bad, 0o600)
		emptied(t, a.aRemote, "branch deleted")
		a.h.Release()
		clock := &gateClock{}
		a.rm.reopen(clock.options, append(mods, serving)...)
		h, err := a.m.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		a.h = h
		fails.set(a.m.assetsDir(a.in.ID), -1, saysGone)
		other := filterBare(t)
		if _, err := a.across(other, true); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(60 * time.Second)
		var said string
		for said == "" {
			v, err := a.m.AssetsRemote(ctx, a.h)
			if err != nil {
				t.Fatal(err)
			}
			if v.Move.State == MoveFailed {
				said = v.Move.Error
				break
			}
			if v.Move.State == MoveDone || time.Now().After(deadline) {
				t.Fatalf("the move did not give up: %+v", v.Move)
			}
			clock.pass()
			time.Sleep(20 * time.Millisecond)
		}
		if !strings.Contains(said, below(rels[0])) {
			t.Fatal(said)
		}
		if _, err := a.across(other, true); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		delete(want, rels[0])
		holds(t, other, want)
		if got := a.missingRels(); !slices.Equal(got, rels[:1]) {
			t.Fatalf("missing %v, want %v", got, rels[:1])
		}
	})
}

// What an ended move kept goes with the daily pass.
func TestTheDailyPassForgetsWhatEndedMovesKept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, _, _ := acrossFixture(t, st)
		defer a.h.Release()
		if err := store.PutAssetsMove(ctx, st.Q(), a.in.ID, "gone", "sealed", a.clk.Now(), nil); err != nil {
			t.Fatal(err)
		}
		a.m.sweepTombstonesDaily(ctx)
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM assets_moves`).Scan(&n); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	})
}

// A stop between the fetch of a replaced history and the taking of its listing:
// opening the clone again compares.
func TestOpeningAfterAStopComparesTheFetchedHistory(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		a.refreshOld()
		byHand(t, a.aRemote, true, removeIn(t, rels[1:]...))
		if r := a.m.forgetAssetRepo(a.in.ID); r != nil {
			r.CloseWait()
		}
		runGit(t, a.m.assetsDir(a.in.ID), "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main")
		if _, _, err := a.m.assetRepo(ctx, a.in.ID); err != nil {
			t.Fatal(err)
		}
		if got := a.lackingRows(); !slices.Equal(got, rels[1:]) {
			t.Fatalf("missing %v, want %v", got, rels[1:])
		}
	})
}
