package spaces

import (
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// usedInOrder has the spaces last used an hour apart, the first one longest ago.
func usedInOrder(t *testing.T, f *rm, ids ...string) {
	t.Helper()
	for i, id := range ids {
		at := f.clk.Now().Add(-time.Duration(1000-i) * time.Hour)
		if _, err := f.st.Q().Exec(ctx, `UPDATE spaces SET last_used = ? WHERE id = ?`, at.UnixMilli(), id); err != nil {
			t.Fatal(err)
		}
	}
}

// A round looks at so many spaces and no more. The ones it has to leave do not
// take the place of the others in the next round, and have their turn again.
func TestClonesThatStayDoNotKeepTheOthersFromBeingEvicted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var looked atomic.Int64
		f := remoteManager(t, st, func(o *Options) {
			o.EvictHook = func(step string) error {
				if step == "held" {
					looked.Add(1)
				}
				return nil
			}
		})
		f.m.ev.batch = 2
		var ids, files []string
		for i := range 5 {
			remote := seededRemote(t)
			push(t, remote, ".gitignore", "*.ign\n")
			in, h := f.connected(fmt.Sprintf("Notes %d", i), remote)
			h.Release()
			ids = append(ids, in.ID)
			if i < 3 { // more than one round looks at
				files = append(files, put(t, f.root(in.ID), "only-here.ign", "ONLY HERE"))
			}
		}
		f.idle(400 * 24 * time.Hour)
		usedInOrder(t, f, ids...)
		rounds := func(n int) {
			t.Helper()
			for range n {
				looked.Store(0)
				if err := f.m.EvictRound(ctx); err != nil {
					t.Fatal(err)
				}
				if n := looked.Load(); n > 2 {
					t.Fatalf("a round looked at %d", n)
				}
			}
		}
		rounds(3)
		for i, id := range ids {
			if exists(f.root(id)) != (i < 3) {
				t.Fatalf("space %d: on the server %v", i, exists(f.root(id)))
			}
		}
		for _, p := range files {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
		rounds(3)
		for i, id := range ids {
			if exists(f.root(id)) {
				t.Fatalf("space %d did not have its turn again", i)
			}
		}
	})
}

// The rounds begin again without an empty one in between, also when the last
// spaces were just as many as a round looks at.
func TestEveryRoundLooksAtSpacesThatStay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var looked atomic.Int64
		f := remoteManager(t, st, func(o *Options) {
			o.EvictHook = func(step string) error {
				if step == "held" {
					looked.Add(1)
				}
				return nil
			}
		})
		f.m.ev.batch = 1
		for i := range 2 {
			remote := seededRemote(t)
			push(t, remote, ".gitignore", "*.ign\n")
			in, h := f.connected(fmt.Sprintf("Notes %d", i), remote)
			h.Release()
			put(t, f.root(in.ID), "only-here.ign", "ONLY HERE")
		}
		f.idle(400 * 24 * time.Hour)
		for i := range int64(5) {
			if err := f.m.EvictRound(ctx); err != nil {
				t.Fatal(err)
			}
			if n := looked.Load(); n != i+1 {
				t.Fatalf("%d looked at after %d rounds", n, i+1)
			}
		}
	})
}

// A round that is stopped before it is through begins there again.
func TestARoundThatWasStoppedIsRepeated(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.m.ev.batch = 1
		var ids []string
		for i := range 2 {
			in, h := f.connected(fmt.Sprintf("Notes %d", i), seededRemote(t))
			h.Release()
			ids = append(ids, in.ID)
		}
		f.idle(400 * 24 * time.Hour)
		usedInOrder(t, f, ids...)
		_, _, err := f.m.candidates(ctx, stepEvict, f.m.Band(), f.m.Storage().Advanced) // and nothing more
		if err != nil {
			t.Fatal(err)
		}
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if exists(f.root(ids[0])) || !exists(f.root(ids[1])) {
			t.Fatalf("the first is there: %v, the second: %v", exists(f.root(ids[0])), exists(f.root(ids[1])))
		}
	})
}

// A space whose index is too small to be archived is asked for each time too.
func TestSpacesNotWorthArchivingDoNotKeepTheOthersFromIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		small := f.evictedFor("Small", 100, seededRemote(t))
		large := f.evictedFor("Large", 400, seededRemote(t))
		usedInOrder(t, f, small.ID, large.ID)
		f.idle(400 * 24 * time.Hour)
		holding(t, f, small.ID, 0, 1)
		holding(t, f, large.ID, 0, gib)
		f.m.ev.batch = 1
		for range 2 {
			if err := f.m.ArchiveRound(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if s, l := cacheOf(t, st, small.ID), cacheOf(t, st, large.ID); s != store.CacheEvicted || l != store.CacheArchived {
			t.Fatalf("the small one is %s, the large one %s", s, l)
		}
	})
}
