package spaces

// The old repository's own history says what it lacks (docs/api.md "Another
// attachment repository").

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// byHand clones the repository, lets do change the clone, and commits it: on top
// of the history, or with replace as a history of its own.
func byHand(t *testing.T, remote string, replace bool, do func(dir string)) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "hand")
	runGit(t, t.TempDir(), "clone", "-q", remote, dir)
	if replace {
		runGit(t, dir, "checkout", "-q", "--orphan", "anew")
	}
	do(dir)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "--allow-empty", "-m", "by hand")
	if replace {
		runGit(t, dir, "push", "-q", "-f", "origin", "HEAD:main")
	} else {
		runGit(t, dir, "push", "-q", "origin", "HEAD:main")
	}
}

func removeIn(t *testing.T, rels ...string) func(string) {
	return func(dir string) {
		for _, rel := range rels {
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(inRepo(rel)))); err != nil {
				t.Error(err)
			}
		}
	}
}

// inRepo is the path in the attachment repository of the space's file rel.
func inRepo(rel string) string { return below(rel) }

// refused is the refusal of a move away from a repository that lacks files.
func refused(t *testing.T, err error) AssetsUnreachableError {
	t.Helper()
	var e *AssetsUnreachableError
	if !errors.As(err, &e) {
		t.Fatalf("want attachments_unreachable, got %v", err)
	}
	return *e
}

func (a *assetFixture) refreshOld() {
	a.t.Helper()
	r, _, err := a.m.assetRepo(ctx, a.in.ID)
	if err != nil {
		a.t.Fatal(err)
	}
	if _, _, err := r.Refresh(ctx, true); err != nil {
		a.t.Fatal(err)
	}
}

// A file its owner deleted by a commit is not lacking.
func TestAFileDeletedByACommitByHandIsNotLacking(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		gone := slices.Sorted(maps.Keys(want))[0]
		byHand(t, a.aRemote, false, removeIn(t, gone))
		delete(want, gone)
		other := filterBare(t)
		if _, err := a.across(other, false); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		holds(t, other, want)
		if got := a.missingRels(); len(got) != 0 {
			t.Fatalf("missing %v", got)
		}
	})
}

// A replaced history is seen by whoever reads it first, and what it lacks is listed
// from then on; a move away needs startAgain, however often it was read since.
func TestAReplacedHistoryIsRecordedByWhoeverSeesIt(t *testing.T) {
	t.Parallel()
	for _, seen := range []string{"by the request", "by a refresh in the background", "by an upload"} {
		t.Run(seen, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a, want, _ := acrossFixture(t, st)
				defer a.h.Release()
				rels := slices.Sorted(maps.Keys(want))
				emptied(t, a.aRemote, "branch deleted")
				switch seen {
				case "by a refresh in the background":
					a.refreshOld()
				case "by an upload":
					as, err := a.h.Space.PutAsset(space.Author{}, pageA, "later.txt", []byte("LATER"))
					if err != nil {
						t.Fatal(err)
					}
					want[as.Rel] = "LATER"
				}
				if seen != "by the request" {
					if got := a.missingRels(); !slices.Equal(got, rels) {
						t.Fatalf("missing %v, want %v", got, rels)
					}
				}
				other := filterBare(t)
				_, err := a.across(other, false)
				first := refused(t, err)
				a.refreshOld()
				_, err = a.across(other, false)
				if again := refused(t, err); again != first || first.Files != 0 {
					t.Fatalf("%+v then %+v: every file is in the cache", first, again)
				}
				if got := a.missingRels(); !slices.Equal(got, rels) {
					t.Fatalf("missing %v, want %v", got, rels)
				}
				if _, err := a.across(other, true); err != nil {
					t.Fatal(err)
				}
				a.waitMove(MoveDone)
				holds(t, other, want)
				if got := a.missingRels(); len(got) != 0 {
					t.Fatalf("still missing %v", got)
				}
			})
		})
	}
}

// The same address connected again takes no emptied repository without saying so.
func TestTheSameAddressConnectedAgainAfterItsHistoryWasReplaced(t *testing.T) {
	t.Parallel()
	for _, read := range []bool{false, true} {
		t.Run(map[bool]string{false: "not read since", true: "read since"}[read], func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a, want, _ := acrossFixture(t, st)
				defer a.h.Release()
				rels := slices.Sorted(maps.Keys(want))
				a.m.AssetCache().DropSpace(a.in.ID)
				emptied(t, a.aRemote, "made again")
				if read {
					a.refreshOld()
					if got := a.missingRels(); !slices.Equal(got, rels) {
						t.Fatalf("missing %v, want %v", got, rels)
					}
				}
				req := fileTokenReq(a.aRemote)
				for range 2 {
					_, err := a.m.ConnectAssets(ctx, a.h, req)
					if got := refused(t, err); got.Files != int64(len(rels)) {
						t.Fatalf("%+v", got)
					}
				}
				req.StartAgain = true
				if _, err := a.m.ConnectAssets(ctx, a.h, req); err != nil {
					t.Fatal(err)
				}
				if got := a.missingRels(); !slices.Equal(got, rels) {
					t.Fatalf("missing %v, want %v", got, rels)
				}
				// It has been said: the same again is a new credential and no more.
				req.StartAgain = false
				if _, err := a.m.ConnectAssets(ctx, a.h, req); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// What the old repository can still give wins, with its present content.
func TestNewerContentInTheOldRepositoryDuringAStartAgainMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var hook func()
		a, want, _ := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				if s == "copied-all" && hook != nil {
					hook()
					hook = nil
				}
				return nil
			}
		})
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		kept := rels[0]
		byHand(t, a.aRemote, true, removeIn(t, rels[1:]...))
		hook = func() {
			byHand(t, a.aRemote, false, func(dir string) {
				writeOwn(t, filepath.Join(dir, filepath.FromSlash(inRepo(kept))), "NEWER")
			})
			want[kept] = "NEWER"
		}
		other := filterBare(t)
		if _, err := a.across(other, true); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		holds(t, other, want)
		if got := a.missingRels(); len(got) != 0 {
			t.Fatalf("missing %v", got)
		}
	})
}

// sync asks the same before a repository is made.
func TestSyncAsksForStartAgainOnAReplacedHistory(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, h, a, as := ghFiles(t, st)
		emptied(t, e.f.BareDir("kazuhahub/files"), "branch deleted")
		g := ghSync("files-2")
		_, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g)
		refused(t, err)
		if _, err := os.Stat(e.f.BareDir("kazuhahub/files-2")); err == nil {
			t.Fatal("a repository was made for a refused request")
		}
		g.StartAgain = true
		if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		holds(t, e.f.BareDir("kazuhahub/files-2"), map[string]string{as.Rel: "ONE"})
	})
}

// An upload during the move is part of what the move accounts for, across a stop;
// the move's rows are gone when it has ended.
func TestAStopAfterAnUploadDuringTheMoveAcross(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mu sync.Mutex
		var upload func()
		reached := make(chan struct{})
		a, want, _ := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				mu.Lock()
				defer mu.Unlock()
				if s != "copied-all" || upload == nil {
					return nil
				}
				upload()
				upload = nil
				close(reached)
				return errors.New("crash")
			}
		})
		rows := func(q string) (n int) {
			if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM `+q, a.in.ID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		upload = func() {
			as, err := a.h.Space.PutAsset(space.Author{}, pageA, "during.txt", []byte("DURING"))
			if err != nil {
				t.Error(err)
				return
			}
			want[as.Rel] = "DURING"
		}
		other := filterBare(t)
		if _, err := a.across(other, false); err != nil {
			t.Fatal(err)
		}
		<-reached
		if n := rows(`assets_move_files WHERE space_id = ?`); n != 4 {
			t.Fatalf("the move has %d files", n)
		}
		a.h.Release()
		a.m.Close()
		m2 := a.open(serving)
		h, err := m2.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		b := *a
		b.m, b.h = m2, h
		b.waitMove(MoveDone)
		holds(t, other, want)
		for end := time.Now().Add(20 * time.Second); rows(`assets_moves WHERE space_id = ?`)+rows(`assets_move_files WHERE space_id = ?`) != 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("what the move kept is still there")
			}
		}
	})
}

// The record of what is lacking goes into the recycle bin with the space and comes
// back from it.
func TestWhatIsLackingComesBackFromTheRecycleBin(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		a.m.AssetCache().DropSpace(a.in.ID)
		emptied(t, a.aRemote, "branch deleted")
		a.refreshOld()
		before, err := store.MissingAttachments(ctx, st.Q(), a.in.ID, "", 0)
		if err != nil || len(before) != len(want) || before[0].BlobID == "" {
			t.Fatalf("%+v %v", before, err)
		}
		a.h.Release()
		item, err := a.m.RecycleSpace(ctx, store.AllTenants(), a.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		after, err := store.MissingAttachments(ctx, st.Q(), a.in.ID, "", 0)
		if err != nil || !slices.Equal(after, before) {
			t.Fatalf("%+v, was %+v (%v)", after, before, err)
		}
	})
}
