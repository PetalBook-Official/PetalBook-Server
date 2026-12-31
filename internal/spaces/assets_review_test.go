package spaces

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// emptied leaves the repository at dir without its files: the branch deleted, or the
// repository made again.
func emptied(t *testing.T, dir, how string) {
	t.Helper()
	if how == "branch deleted" {
		runGit(t, dir, "update-ref", "-d", "refs/heads/main")
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "-q", "--bare", "--initial-branch=main")
	runGit(t, dir, "config", "uploadpack.allowFilter", "true")
	runGit(t, dir, "config", "uploadpack.allowAnySHA1InWant", "true")
}

func (a *assetFixture) missingRels() []string {
	a.t.Helper()
	items, _, err := a.m.MissingAssets(ctx, a.h, "", 100)
	if err != nil {
		a.t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		out = append(out, "assets/"+it.Path)
	}
	return out
}

// An old repository that had files and has none now is not one with no files: it is
// left only with startAgain, and what has no copy is listed.
func TestAnOldRepositoryThatLostItsFilesIsNotTakenForEmpty(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"branch deleted", "made again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a, want, _ := acrossFixture(t, st)
				defer a.h.Release()
				rels := slices.Sorted(maps.Keys(want))
				a.m.AssetCache().DropSpace(a.in.ID)
				kept := rels[0]
				if got, _, err := readAsset(t, a.h.Space, kept); err != nil || got != want[kept] {
					t.Fatal(got, err)
				}
				old, other := a.assetsURL(), filterBare(t)
				emptied(t, a.aRemote, how)
				_, err := a.across(other, false)
				var gone *AssetsUnreachableError
				if !errors.As(err, &gone) || gone.Files != 2 {
					t.Fatalf("%+v %v", gone, err)
				}
				if a.assetsURL() != old {
					t.Fatal("changed without startAgain")
				}
				if _, err := a.across(other, true); err != nil {
					t.Fatal(err)
				}
				a.waitMove(MoveDone)
				holds(t, other, map[string]string{kept: want[kept]})
				if got := a.missingRels(); !slices.Equal(got, rels[1:]) {
					t.Fatalf("missing %v, want %v", got, rels[1:])
				}
			})
		})
	}
}

// An old repository that loses its files during the move ends the move: nothing is
// taken out of the new one and the space stays as it was.
func TestAnOldRepositoryEmptiedDuringTheMoveAcrossLosesNothing(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"started", "copied-all"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var hook func()
				a, want, _ := acrossFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == step && hook != nil {
							hook()
							hook = nil
						}
						return nil
					}
				})
				defer a.h.Release()
				a.m.AssetCache().DropSpace(a.in.ID)
				old, other := a.assetsURL(), filterBare(t)
				hook = func() { emptied(t, a.aRemote, "branch deleted") }
				if _, err := a.across(other, false); err != nil {
					t.Fatal(err)
				}
				if v := a.waitMove(MoveFailed); v.Code != codeAttachmentsUnreachable {
					t.Fatalf("%+v", v)
				}
				if a.assetsURL() != old {
					t.Fatal("the space changed its repository")
				}
				if step == "copied-all" {
					holds(t, other, want)
				}
				// The history was replaced: what it took is listed from when it was seen.
				if got, rels := a.missingRels(), slices.Sorted(maps.Keys(want)); !slices.Equal(got, rels) {
					t.Fatalf("missing %v, want %v", got, rels)
				}
			})
		})
	}
}

// A stop between the exchange of the directories and the write of the row leaves the
// old clone, which alone says what the old repository held: it is put back.
func TestASwapCutShortPutsBackTheOldClone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		dir := a.m.assetsDir(a.in.ID)
		a.m.forgetAssetRepo(a.in.ID)
		if err := os.Rename(dir, dir+".old"); err != nil {
			t.Fatal(err)
		}
		runGit(t, t.TempDir(), "clone", "-q", "file://"+filterBare(t), dir)
		for _, between := range []bool{false, true} {
			if between { // the stop came between the two renames
				a.m.forgetAssetRepo(a.in.ID)
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
			}
			r, _, err := a.m.assetRepo(ctx, a.in.ID)
			if err != nil || r.Count() != len(want) {
				t.Fatalf("between %v: the clone has %d files (%v)", between, r.Count(), err)
			}
			if _, err := os.Stat(dir + ".old"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%v", err)
			}
		}
	})
}

// A copy the server cannot read now is not one it does not have.
func TestACopyThatCannotBeReadIsNotALostOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var hook func()
		a, want, f := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				if s == "started" && hook != nil {
					hook()
					hook = nil
				}
				return nil
			}
		})
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		a.m.AssetCache().DropSpace(a.in.ID)
		own := a.m.ownPath(a.in.ID, strings.TrimPrefix(rels[0], "assets/"))
		writeOwn(t, own, want[rels[0]])
		old, other := a.assetsURL(), filterBare(t)
		f.set(a.m.assetsDir(a.in.ID), -1, saysGone)
		chmod := func(mode os.FileMode) {
			if err := os.Chmod(own, mode); err != nil {
				t.Fatal(err)
			}
		}
		// A place that cannot be asked: here the space's own history.
		config := filepath.Join(a.h.Space.Root(), ".git", "config")
		mode := func(path string, m os.FileMode) {
			if err := os.Chmod(path, m); err != nil {
				t.Fatal(err)
			}
		}
		mode(config, 0)
		_, err := a.across(other, false)
		var gone *AssetsUnreachableError
		if !errors.As(err, &gone) || gone.Files != -1 || gone.Bytes != -1 {
			t.Fatalf("%+v %v", gone, err)
		}
		var away *space.UnavailableError
		if _, err := a.across(other, true); !errors.As(err, &away) {
			t.Fatalf("startAgain: %v", err)
		}
		mode(config, 0o600)
		// The request asks where the copies are and reads none of them: the move reads
		// them, and waits for one it cannot read.
		chmod(0)
		if _, err := a.across(other, false); !errors.As(err, &gone) || gone.Files != int64(len(want)-1) {
			t.Fatalf("%+v %v", gone, err)
		}
		chmod(0o600)
		hook = func() { chmod(0) }
		if _, err := a.across(other, true); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			v, err := a.m.AssetsRemote(ctx, a.h)
			if err != nil {
				t.Fatal(err)
			}
			if !v.Move.NotBefore.IsZero() {
				break
			}
			if v.Move.State == MoveFailed || v.Move.State == MoveDone || time.Now().After(deadline) {
				t.Fatalf("the move did not wait: %+v", v.Move)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if a.assetsURL() != old {
			t.Fatal("the space changed its repository")
		}
		chmod(0o600)
		if said := MoveFailure(&copyUnread{rels[0], errors.New("cause")}).Message; !strings.Contains(said, rels[0]) {
			t.Fatal(said)
		}
	})
}

func writeOwn(t *testing.T, p, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ghFiles is a space whose attachments are in the repository kazuhahub/files, with
// one file that is not in the cache.
func ghFiles(t *testing.T, st *store.Store, mod ...func(*Options)) (*ghEnv, *Handle, *assetFixture, space.Asset) {
	t.Helper()
	e := newGHEnv(t, st, mod...)
	e.m.opt.ProbeAgain = 10 * time.Millisecond
	noCooldown(t, st)
	in, err := e.m.Create(ctx, e.user.ID, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	h, err := e.m.Open(ctx, e.user, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", ghSync("files")); err != nil {
		t.Fatal(err)
	}
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page"}}})
	if err != nil {
		t.Fatal(err)
	}
	as, err := h.Space.PutAsset(space.Author{}, p.ID, "one.txt", []byte("ONE"))
	if err != nil {
		t.Fatal(err)
	}
	return e, h, &assetFixture{rm: &rm{t: t, st: st, m: e.m}, in: in, h: h}, as
}

func ghSync(repo string) SyncCreate {
	return SyncCreate{Provider: "github", Owner: "kazuhahub", Name: repo, Private: true, Create: true}
}

// Another repository under the address of the one the space has is another one: by
// its id. A renamed one is read where it is now and its files go across.
func TestAnotherRepositoryAtTheSameAddressIsMovedTo(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"renamed", "deleted"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e, h, a, as := ghFiles(t, st)
				e.m.AssetCache().DropSpace(a.in.ID)
				if what == "renamed" {
					e.f.RenameRepo("kazuhahub/files", "kazuhahub/pictures")
				} else {
					e.f.DeleteRepo("kazuhahub/files")
				}
				g := ghSync("files")
				v, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g)
				if what == "deleted" {
					var gone *AssetsUnreachableError
					if !errors.As(err, &gone) || gone.Files != 1 {
						t.Fatalf("%+v %v", v, err)
					}
					g.StartAgain = true
					v, err = e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g)
				}
				if err != nil || v.Move == nil || v.Move.Direction != MoveAcross {
					t.Fatalf("%+v %v", v, err)
				}
				a.waitMove(MoveDone)
				if what == "renamed" {
					if got, _, err := readAsset(t, h.Space, as.Rel); err != nil || got != "ONE" {
						t.Fatalf("%q %v", got, err)
					}
					holds(t, e.f.BareDir("kazuhahub/files"), map[string]string{as.Rel: "ONE"})
				} else if got := a.missingRels(); !slices.Equal(got, []string{as.Rel}) {
					t.Fatalf("missing %v", got)
				}
			})
		})
	}
}

// startAgain is carried with a repository to be made, and a refusal makes none.
func TestMakingAnotherAttachmentRepositoryAsksAboutTheOldOneFirst(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, h, a, _ := ghFiles(t, st)
		made := func() bool { _, err := os.Stat(e.f.BareDir("kazuhahub/files-2")); return err == nil }
		g := ghSync("files-2")
		g.StartAgain = true
		if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g); !errors.Is(err, ErrAssetsConflict) || made() {
			t.Fatalf("startAgain while the old one is there: %v, made %v", err, made())
		}
		e.f.DeleteRepo("kazuhahub/files")
		g.StartAgain = false
		var gone *AssetsUnreachableError
		if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g); !errors.As(err, &gone) || made() {
			t.Fatalf("%v, made %v", err, made())
		}
		g.StartAgain = true
		if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", g); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
	})
}

// The old repository renamed while the files are copied is followed, and the move
// goes on.
func TestAnOldRepositoryRenamedDuringTheMoveAcross(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"started", "copied-all"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var hook func()
				e, h, a, as := ghFiles(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == step && hook != nil {
							hook()
							hook = nil
						}
						return nil
					}
				})
				hook = func() { e.f.RenameRepo("kazuhahub/files", "kazuhahub/pictures") }
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", ghSync("files-2")); err != nil {
					t.Fatal(err)
				}
				a.waitMove(MoveDone)
				holds(t, e.f.BareDir("kazuhahub/files-2"), map[string]string{as.Rel: "ONE"})
			})
		})
	}
}

// The credential of the new repository is not in the job's row, and is gone when the
// move has ended, however it ended.
func TestTheCredentialOfAMoveAcrossIsNotInItsJob(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"done", "failed"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var hook func()
				a, _, f := acrossFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == "copied-all" && hook != nil {
							hook()
							hook = nil
						}
						return nil
					}
				})
				defer a.h.Release()
				kept := func() (n int) {
					if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM assets_moves WHERE space_id = ?`, a.in.ID).Scan(&n); err != nil {
						t.Fatal(err)
					}
					return n
				}
				params := func() (s string) {
					if err := st.Q().QueryRow(ctx, `SELECT params FROM jobs WHERE subject = ? AND kind = ? ORDER BY created DESC, id DESC LIMIT 1`, a.in.ID, MoveKind).Scan(&s); err != nil {
						t.Fatal(err)
					}
					return s
				}
				hook = func() {
					if kept() != 1 {
						t.Errorf("%d credentials are kept while the move runs", kept())
					}
					if end == "failed" {
						f.set(a.m.assetsDir(a.in.ID), -1, saysGone)
					}
				}
				if _, err := a.across(filterBare(t), false); err != nil {
					t.Fatal(err)
				}
				if p := params(); strings.Contains(p, "tokenEnc") || strings.Contains(p, "privKeyEnc") {
					t.Fatalf("the job has the credential: %s", p)
				}
				a.waitMove(map[string]string{"done": MoveDone, "failed": MoveFailed}[end])
				deadline := time.Now().Add(10 * time.Second)
				for kept() != 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if kept() != 0 {
					t.Fatal("the credential is still kept")
				}
			})
		})
	}
}

// A waiting or running move across has its new repository to itself, and the sweeper
// leaves its clone.
func TestAMoveAcrossUnderWayHasItsNewRepository(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"started", "copied"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var hook func()
				a, want, _ := acrossFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == step && hook != nil {
							hook()
							hook = nil
						}
						return nil
					}
				})
				defer a.h.Release()
				theirRemote := filterBare(t)
				seedRemote(t, theirRemote, 1)
				_, theirs := a.connected("Theirs", theirRemote)
				defer theirs.Release()
				other := filterBare(t)
				hook = func() {
					var used *RepoInUseError
					if _, err := a.m.ConnectAssets(ctx, theirs, fileTokenReq(other)); !errors.As(err, &used) {
						t.Errorf("another space took the repository: %v", err)
					}
					dir := a.m.acrossDir(a.in.ID)
					at := a.m.opt.Now().Add(-48 * time.Hour)
					if step == "copied" {
						if err := os.Chtimes(dir, at, at); err != nil {
							t.Error(err)
						}
						if err := a.m.sweepAcross(ctx); err != nil {
							t.Error(err)
						}
						if _, err := os.Stat(dir); err != nil {
							t.Errorf("the clone under a running move was deleted: %v", err)
						}
					}
				}
				if _, err := a.across(other, false); err != nil {
					t.Fatal(err)
				}
				a.waitMove(MoveDone)
				holds(t, other, want)
			})
		})
	}
}

// A file the platform refuses for its size is named; one that was removed and is too
// large to go along is left behind, and the move goes on.
func TestAFileTooLargeForTheNewRepository(t *testing.T) {
	t.Parallel()
	refuse := "#!/bin/sh\nwhile read old new ref; do\n  if git ls-tree -r --name-only \"$new\" | grep -q big-; then echo 'File size limit exceeded' >&2; exit 1; fi\ndone\n"
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{false: "there", true: "removed"}[removed], func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a, want, _ := acrossFixture(t, st)
				defer a.h.Release()
				as, err := a.h.Space.PutAsset(space.Author{}, pageA, "big.bin", []byte("BIG"))
				if err != nil {
					t.Fatal(err)
				}
				small, err := a.h.Space.PutAsset(space.Author{}, pageA, "small.bin", []byte("SMALL"))
				if err != nil {
					t.Fatal(err)
				}
				want[small.Rel] = "SMALL"
				cleaner := a.h.Space.Assets().(space.AssetCleaner)
				if removed {
					id := gitstore.Identity{Name: "Tang", Email: "tang@example.com"}
					if _, err := cleaner.Remove(ctx, []string{strings.TrimPrefix(as.Rel, "assets/"), strings.TrimPrefix(small.Rel, "assets/")},
						"Remove attachments\n\n"+space.RemovedMarker+": 2", id, id); err != nil {
						t.Fatal(err)
					}
					delete(want, small.Rel)
				}
				other := filterBare(t)
				if err := os.WriteFile(other+"/hooks/pre-receive", []byte(refuse), 0o755); err != nil {
					t.Fatal(err)
				}
				if _, err := a.across(other, false); err != nil {
					t.Fatal(err)
				}
				if !removed {
					v := a.waitMove(MoveFailed)
					if v.Code != codeAttachmentTooLarge || v.Path != as.Rel && v.Path != strings.TrimPrefix(as.Rel, "assets/") {
						t.Fatalf("%+v", v)
					}
					return
				}
				a.waitMove(MoveDone)
				holds(t, other, want)
				rs, err := a.h.Space.Assets().(space.AssetCleaner).Removals(ctx)
				if err != nil || len(rs) != 1 || "assets/"+rs[0].Rel != small.Rel && rs[0].Rel != strings.TrimPrefix(small.Rel, "assets/") {
					t.Fatalf("what can be put back: %+v %v", rs, err)
				}
			})
		})
	}
}

// The files in the attachment repository a space has are held to the limit of the
// platform of the one it is to move to.
func TestTheFilesOfTheOldRepositoryAreHeldToTheNewOnesLimit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var limit int64
		a, _, _ := acrossFixture(t, st, func(o *Options) {
			o.FileLimit = func(string, string) int64 { return limit }
		})
		defer a.h.Release()
		limit = 4000
		var big *AttachmentsTooLargeError
		if _, err := a.across(filterBare(t), false); !errors.As(err, &big) || big.Count != 1 {
			t.Fatalf("%+v %v", big, err)
		}
	})
}

// An undo of files removed in two places puts all of them back or none, and can
// be asked again.
func TestAnUndoFromTwoPlacesIsAllOrNone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		f.connect()
		f.moved()
		defer f.h.Release()
		if _, started, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); err != nil || !started {
			t.Fatal(started, err)
		}
		f.waitMove(MoveDone)
		who := gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"}
		cleaner := f.h.Space.Assets().(space.AssetCleaner)
		as, err := f.h.Space.PutAsset(space.Author{}, pageB, "disk.txt", []byte("DISK"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cleaner.Remove(ctx, []string{below(as.Rel)}, "Remove", who, who); err != nil {
			t.Fatal(err)
		}
		row := func(state string) {
			if _, err := st.Q().Exec(ctx, `UPDATE attachments SET state = ? WHERE space_id = ? AND path = ?`, state, f.in.ID, below(as.Rel)); err != nil {
				t.Error(err)
			}
		}
		f.m.testHook = func(point string) {
			if point == "disk-files" {
				row("deleting") // its days end while the other one is written
			}
		}
		undo := func() error {
			_, err := cleaner.Restore(ctx, []space.AssetRestore{{Rel: below(f.removed)}, {Rel: below(as.Rel)}}, "Restore", who, who)
			return err
		}
		if err := undo(); err == nil {
			t.Fatal("put back though one of them is gone")
		}
		if _, ok := f.h.Space.Assets().Lookup(below(f.removed)); ok {
			t.Fatal("a part was put back")
		}
		f.m.testHook = nil
		row("removed")
		if err := undo(); err != nil {
			t.Fatal(err)
		}
		for rel, data := range map[string]string{f.removed: f.gone, as.Rel: "DISK"} {
			if body, _, err := readAsset(t, f.h.Space, rel); err != nil || body != data {
				t.Fatalf("%s: %q %v", rel, body, err)
			}
		}
	})
}

// Of several rows with one path the newest says what the file is.
func TestTheNewestRowOfAPathSaysWhatItIs(t *testing.T) {
	t.Parallel()
	rows := map[string][]store.AttachmentCopy{}
	for i, blob := range []string{"a1", "b2", "c3", "d4", "e5", "f6", "07", "18"} {
		rows[blob] = []store.AttachmentCopy{{Attachment: store.Attachment{Path: "p/x.txt", BlobID: blob, Created: time.Unix(int64(i), 0)}}}
	}
	for range 50 {
		if got := newestByPath(rows)["p/x.txt"]; got != "18" {
			t.Fatal(got)
		}
	}
}

// A history that no longer has one of the removed files gives the others.
func TestOneRemovedFileThatIsGoneDoesNotDropTheOthers(t *testing.T) {
	t.Parallel()
	fetch := func(_ context.Context, files []space.AssetRestore, _ string) ([]assetrepo.Fetched, error) {
		var out []assetrepo.Fetched
		for _, f := range files {
			if f.Rel == "b" {
				return nil, space.ErrNotFound
			}
			out = append(out, assetrepo.Fetched{Rel: f.Rel})
		}
		return out, nil
	}
	got, err := eachRemoved(ctx, fetch, []space.AssetRestore{{Rel: "a"}, {Rel: "b"}, {Rel: "c"}}, t.TempDir())
	if err != nil || len(got) != 2 || got[0].Rel != "a" || got[1].Rel != "c" {
		t.Fatalf("%v %v", got, err)
	}
}

// A limit of the platform and a credential that could not be made ready here say
// nothing of the old repository.
func TestWhatDoesNotSayThatARepositoryIsGone(t *testing.T) {
	t.Parallel()
	local := &gitstore.NetError{Kind: gitstore.KindAuth, Msg: "no", Err: fmt.Errorf("%w: no key", gitstore.ErrCredentialUnusable)}
	if refusedRemote(local) {
		t.Fatal("a local failure is taken for a refusal")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, _, f := acrossFixture(t, st)
		defer a.h.Release()
		f.set(a.m.assetsDir(a.in.ID), -1, gitSays("remote: API rate limit exceeded\nfatal: unable to access 'https://host/a.git/': The requested URL returned error: 403"))
		var away *space.UnavailableError
		if _, err := a.across(filterBare(t), false); !errors.As(err, &away) {
			t.Fatal(err)
		}
	})
}

// A stop between the exchange of the directories and the write of the row, of a move
// started again, keeps the file that was rescued and lists the others.
func TestAStartAgainCutShortInItsSwapKeepsWhatItRescued(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mu sync.Mutex
		reached := make(chan struct{})
		armed := true
		var saved []func(*Options)
		a, want, f := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				mu.Lock()
				defer mu.Unlock()
				if s != "checked" || !armed {
					return nil
				}
				armed = false
				close(reached)
				return errors.New("crash")
			}
			saved = append(saved, func(n *Options) { n.AssetsHook, n.RemoteRunner = nil, o.RemoteRunner })
		})
		rels := slices.Sorted(maps.Keys(want))
		a.m.AssetCache().DropSpace(a.in.ID)
		if got, _, err := readAsset(t, a.h.Space, rels[2]); err != nil || got != want[rels[2]] {
			t.Fatal(err)
		}
		f.set(a.m.assetsDir(a.in.ID), -1, saysGone)
		other := filterBare(t)
		if _, err := a.across(other, true); err != nil {
			t.Fatal(err)
		}
		<-reached
		a.h.Release()
		a.m.Close()
		dir := a.m.assetsDir(a.in.ID)
		for _, r := range [][2]string{{dir, dir + ".old"}, {dir + ".across", dir}} {
			if err := os.Rename(r[0], r[1]); err != nil {
				t.Fatal(err)
			}
		}
		m2 := a.open(append([]func(*Options){serving}, saved...)...)
		h, err := m2.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		b := *a
		b.m, b.h = m2, h
		b.waitMove(MoveDone)
		holds(t, other, map[string]string{rels[2]: want[rels[2]]})
		if got := b.missingRels(); !slices.Equal(got, rels[:2]) {
			t.Fatalf("missing %v, want %v", got, rels[:2])
		}
	})
}

// The lists of a person's own moves ask the database as often for many spaces as
// for a few.
func TestOwnMovesListsDoNotAskOncePerSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		count := func(n int) (moves, mine int) {
			u := addUser(t, st, fmt.Sprintf("own%d", n), fmt.Sprintf("u%d", n))
			for i := range n {
				in, err := f.m.Create(ctx, u.ID, fmt.Sprintf("Space %d", i))
				if err != nil {
					t.Fatal(err)
				}
				now := f.clk.Now()
				params := []byte(`{"spaceName":"x","assets":true}`)
				if err := store.InsertJob(ctx, st.Q(), store.Job{ID: store.NewJobID(now), TenantID: store.DefaultTenantID, Kind: store.JobStorageOwn, Subject: in.ID,
					State: store.JobCancelled, MadeBy: u.ID, Params: params, Created: now}); err != nil {
					t.Fatal(err)
				}
				if err := store.PutRemote(ctx, st.Q(), store.Remote{SpaceID: in.ID, Role: store.RoleAssets, URL: "https://h/" + in.ID + ".git", Branch: "main",
					CredType: CredToken, State: store.RemoteOK, Used: store.AssetsUsed, Updated: now}); err != nil {
					t.Fatal(err)
				}
			}
			ask := func(run func() (int, error)) int {
				var mu sync.Mutex
				asked := 0
				st.ObserveQueries(func(string) { mu.Lock(); asked++; mu.Unlock() })
				defer st.ObserveQueries(nil)
				got, err := run()
				if err != nil || got < n {
					t.Fatal(got, err)
				}
				return asked
			}
			moves = ask(func() (int, error) { l, _, err := f.m.OwnMoves(ctx, u.ID); return len(l), err })
			mine = ask(func() (int, error) { l, err := f.m.OwnSpaces(ctx, u.ID); return len(l), err })
			return moves, mine
		}
		moves3, mine3 := count(3)
		moves60, mine60 := count(60)
		if moves60 > moves3+2 || mine60 > mine3+2 {
			t.Fatalf("the moves: %d for 3 spaces, %d for 60; the spaces: %d and %d", moves3, moves60, mine3, mine60)
		}
	})
}
