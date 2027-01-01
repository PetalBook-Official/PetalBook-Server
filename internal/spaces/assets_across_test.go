package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// failing fails the fetches of one directory as a test says.
type fetchFails struct {
	gitstore.Runner
	mu    sync.Mutex
	dir   string
	times int // -1: every time
	err   func() error
	after func(gitstore.Cmd) // told of each fetch that has ended
}

func (f *fetchFails) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	f.mu.Lock()
	fail := f.err != nil && f.times != 0 && strings.HasPrefix(c.Dir, f.dir) && !strings.HasSuffix(c.Dir, ".across") && slices.Contains(c.Args, "fetch")
	if fail && f.times > 0 {
		f.times--
	}
	err := f.err
	f.mu.Unlock()
	if fail {
		e := err()
		var ge *gitstore.GitError
		if errors.As(e, &ge) {
			return "", ge.Stderr, e
		}
		return "", "", e
	}
	out, stderr, rerr := f.Runner.Run(ctx, c)
	f.mu.Lock()
	after := f.after
	f.mu.Unlock()
	if after != nil && slices.Contains(c.Args, "fetch") {
		after(c)
	}
	return out, stderr, rerr
}

func (f *fetchFails) set(dir string, times int, err func() error) {
	f.mu.Lock()
	f.dir, f.times, f.err = dir, times, err
	f.mu.Unlock()
}

func gitSays(stderr string) func() error {
	return func() error {
		return &gitstore.GitError{Sub: "fetch", Stderr: stderr, Err: errors.New("exit status 128")}
	}
}

var (
	saysUnavailable = gitSays("fatal: unable to access 'https://host/a.git/': The requested URL returned error: 503")
	saysUnmet       = gitSays("fatal: Authentication failed for 'https://host/a.git/'")
	saysGone        = gitSays("remote: Repository not found.\nfatal: repository 'https://host/a.git/' not found")
)

// acrossFixture has three attachments in an attachment repository.
func acrossFixture(t *testing.T, st *store.Store, mod ...func(*Options)) (*assetFixture, map[string]string, *fetchFails) {
	t.Helper()
	f := &fetchFails{}
	a := newAssetFixture(t, st, append([]func(*Options){func(o *Options) {
		f.Runner, o.RemoteRunner, o.ProbeAgain = o.RemoteRunner, f, 10*time.Millisecond
	}}, mod...)...)
	a.connectAssets()
	want := a.uploadBeforeMove()
	return a, want, f
}

// holds checks that the remote has every attachment with its contents.
func holds(t *testing.T, remote string, want map[string]string) {
	t.Helper()
	for rel, data := range want {
		below := strings.TrimPrefix(rel, "assets/")
		if !hasFile(t, remote, below) || runGit(t, remote, "rev-parse", "main:"+below) != gitstore.BlobID([]byte(data)) {
			t.Fatalf("%s is not in %s as it was: %v", rel, remote, remoteFiles(t, remote))
		}
	}
}

func (a *assetFixture) assetsURL() string {
	a.t.Helper()
	r, err := store.GetRemote(ctx, a.m.opt.Store.Q(), a.in.ID, store.RoleAssets)
	if err != nil {
		a.t.Fatal(err)
	}
	return r.URL
}

func (a *assetFixture) across(to string, startAgain bool) (*AssetsView, error) {
	req := fileTokenReq(to)
	req.StartAgain = startAgain
	return a.m.ConnectAssets(ctx, a.h, req)
}

func (a *assetFixture) movedAcross(to string) {
	a.t.Helper()
	v, err := a.across(to, false)
	if err != nil {
		var u *space.UnavailableError
		if errors.As(err, &u) {
			a.t.Fatalf("%v: %T %v", err, u.Err, u.Err)
		}
		a.t.Fatal(err)
	}
	if v.Move == nil || v.Move.Direction != MoveAcross {
		a.t.Fatalf("no move across: %+v", v.Move)
	}
	a.waitMove(MoveDone)
}

// A failure that may pass is never taken for a repository that is gone: the answer is
// unavailable, whatever was sent, and nothing changes.
func TestAMomentaryFailureOfTheOldRepositoryIsNeverTakenForGone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, f := acrossFixture(t, st)
		defer a.h.Release()
		a.m.AssetCache().DropSpace(a.in.ID) // gone would now mean files lost
		old, other := a.assetsURL(), filterBare(t)
		for name, fail := range map[string]func() error{
			"503":      saysUnavailable,
			"time-out": func() error { return context.DeadlineExceeded },
			"502":      gitSays("fatal: the requested URL returned error: 502"),
		} {
			f.set(a.m.assetsDir(a.in.ID), -1, fail)
			for _, startAgain := range []bool{false, true} {
				_, err := a.across(other, startAgain)
				var away *space.UnavailableError
				if !errors.As(err, &away) {
					t.Fatalf("%s, startAgain %v: %v", name, startAgain, err)
				}
			}
			if a.assetsURL() != old {
				t.Fatalf("%s: the space changed its repository", name)
			}
		}
		// A credential that is refused once and works a moment later.
		f.set(a.m.assetsDir(a.in.ID), 1, saysUnmet)
		a.movedAcross(other)
		f.set("", 0, nil)
		holds(t, other, want)
	})
}

// The attachments are copied to the new repository, which takes the place of the old
// one; the old one is left as it was.
func TestMovingToAnotherAttachmentRepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		head := runGit(t, a.aRemote, "rev-parse", "main")
		full := filterBare(t)
		push(t, full, "theirs.txt", "THEIRS")
		if _, err := a.across(full, false); !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("into a repository with files: %v", err)
		}
		other := filterBare(t)
		if _, err := a.across(other, true); !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("startAgain while the old one can be read: %v", err)
		}
		a.m.AssetCache().DropSpace(a.in.ID) // one and all are fetched
		a.movedAcross(other)
		holds(t, other, want)
		if runGit(t, a.aRemote, "rev-parse", "main") != head {
			t.Fatal("the old repository was written to")
		}
		if a.assetsURL() == a.aRemote || !strings.Contains(a.assetsURL(), strings.TrimPrefix(other, "file://")) {
			t.Fatalf("the space has %s", a.assetsURL())
		}
		for rel, data := range want {
			if got, _, err := readAsset(t, a.h.Space, rel); err != nil || got != data {
				t.Fatalf("%s: %q %v", rel, got, err)
			}
		}
		as, err := a.h.Space.PutAsset(space.Author{}, pageA, "after.txt", []byte("AFTER"))
		if err != nil {
			t.Fatal(err)
		}
		holds(t, other, map[string]string{as.Rel: "AFTER"})
	})
}

// A move that ends while the answer is put together: the answer never says that it is
// done beside the address the files have left.
func TestTheAddressAndTheMoveAreOfOneMoment(t *testing.T) {
	t.Parallel()
	for _, disconnected := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnected=%v", disconnected), func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var holding, looking atomic.Bool
				held := make(chan struct{})
				goOn := sync.OnceFunc(func() { close(held) })
				a, want, _ := acrossFixture(t, st, func(o *Options) {
					o.AssetsHook = func(step string) error {
						if step == "checked" && holding.Load() {
							<-held
						}
						return nil
					}
				})
				defer a.h.Release()
				defer goOn()
				holding.Store(true)
				a.m.testHook = func(point string) {
					if point != "row-with-move" || !looking.CompareAndSwap(true, false) {
						return
					}
					// The row was read: the move ends now.
					goOn()
					for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
						row, err := store.GetRemote(ctx, a.m.opt.Store.Q(), a.in.ID, store.RoleAssets)
						if err != nil {
							t.Error(err)
							return
						}
						if j := a.m.moveJob(ctx, row); j != nil && store.JobEnded(j.State) {
							break
						}
						if time.Now().After(deadline) {
							t.Error("the move did not end")
							return
						}
					}
					if disconnected {
						if err := store.DeleteRemote(ctx, a.m.opt.Store.Q(), a.in.ID, store.RoleAssets); err != nil {
							t.Error(err)
						}
					}
				}
				other := filterBare(t)
				if _, err := a.across(other, false); err != nil {
					t.Fatal(err)
				}
				looking.Store(true)
				v, err := a.m.AssetsRemote(ctx, a.h)
				if looking.Load() {
					t.Fatal("the answer was put together without a look at the move")
				}
				if disconnected {
					if !errors.Is(err, ErrNoAssets) {
						t.Fatalf("a repository that was disconnected: %+v %v", v, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if v.Move == nil || v.Move.State != MoveDone || !strings.Contains(v.URL, other) {
					t.Fatalf("the address is %s, the move %+v", v.URL, v.Move)
				}
				holds(t, other, want)
			})
		})
	}
}

// Uploads, removals and restores go on while the files are copied, and what was
// removed before can be put back after the move.
func TestChangesWhileAttachmentsAreMovedAcross(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var hook func()
		a, want, _ := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(step string) error {
				if step == "copied-all" && hook != nil {
					hook()
				}
				return nil
			}
		})
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		early, late := rels[0], rels[1]
		remove := func(rel string) {
			if _, err := a.h.Space.Assets().(space.AssetCleaner).Remove(ctx, []string{strings.TrimPrefix(rel, "assets/")},
				"Remove attachments\n\n"+space.RemovedMarker+": 1", gitstore.Identity{Name: "Tang", Email: "tang@example.com"}, gitstore.Identity{Name: "Tang", Email: "tang@example.com"}); err != nil {
				t.Error(err)
			}
		}
		remove(early)
		var during string
		hook = func() {
			hook = nil
			remove(late)
			as, err := a.h.Space.PutAsset(space.Author{}, pageA, "during.txt", []byte("DURING"))
			if err != nil {
				t.Error(err)
				return
			}
			during = as.Rel
		}
		other := filterBare(t)
		a.movedAcross(other)
		want[during] = "DURING"
		for _, rel := range []string{early, late} {
			if hasFile(t, other, strings.TrimPrefix(rel, "assets/")) {
				t.Fatalf("%s was removed", rel)
			}
		}
		rs, err := a.h.Space.Assets().(space.AssetCleaner).Removals(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var back []space.AssetRestore
		for _, r := range rs {
			back = append(back, space.AssetRestore{Rel: r.Rel, Commit: r.Commit, Removal: r.Removal})
		}
		if len(back) != 2 {
			t.Fatalf("what can be put back: %+v", rs)
		}
		id := gitstore.Identity{Name: "Tang", Email: "tang@example.com"}
		if _, err := a.h.Space.Assets().(space.AssetCleaner).Restore(ctx, back, "Put back", id, id); err != nil {
			t.Fatal(err)
		}
		holds(t, other, want)
	})
}

// A stop at every step of a move across leaves a space that reads its files, and the
// move goes on after the restart.
func TestACrashAtEveryStepOfMovingAttachmentsAcrossLosesNone(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"copied", "copied-all", "switching", "checked", "switched"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var mu sync.Mutex
				reached := make(chan struct{})
				armed := true
				a, want, _ := acrossFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						mu.Lock()
						defer mu.Unlock()
						if s != step || !armed {
							return nil
						}
						armed = false
						close(reached)
						return errors.New("crash")
					}
				})
				head := runGit(t, a.aRemote, "rev-parse", "main")
				other := filterBare(t)
				if _, err := a.across(other, false); err != nil {
					t.Fatal(err)
				}
				<-reached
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
				for rel, data := range want {
					if got, _, err := readAsset(t, b.h.Space, rel); err != nil || got != data {
						t.Fatalf("%s: %q %v", rel, got, err)
					}
				}
				if runGit(t, a.aRemote, "rev-parse", "main") != head {
					t.Fatal("the old repository was written to")
				}
			})
		})
	}
}

// A repository that is gone is left only with startAgain: the space takes what the
// server has a copy of, and the others are listed until they are uploaded again.
func TestStartingAgainFromAnAttachmentRepositoryThatIsGone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, f := acrossFixture(t, st)
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		a.m.AssetCache().DropSpace(a.in.ID)
		kept := rels[2]
		if got, _, err := readAsset(t, a.h.Space, kept); err != nil || got != want[kept] { // in the cache again
			t.Fatal(err)
		}
		old, other := a.assetsURL(), filterBare(t)
		f.set(a.m.assetsDir(a.in.ID), -1, saysGone)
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
		f.set("", 0, nil)
		holds(t, other, map[string]string{kept: want[kept]})
		items, next, err := a.m.MissingAssets(ctx, a.h, "", 1)
		if err != nil || len(items) != 1 || "assets/"+items[0].Path != rels[0] || next == "" {
			t.Fatalf("%+v %q %v", items, next, err)
		}
		items, next, err = a.m.MissingAssets(ctx, a.h, next, 1)
		if err != nil || len(items) != 1 || "assets/"+items[0].Path != rels[1] || next != "" {
			t.Fatalf("%+v %q %v", items, next, err)
		}
		if got, _, err := readAsset(t, a.h.Space, kept); err != nil || got != want[kept] {
			t.Fatalf("%q %v", got, err)
		}
		if _, _, err := readAsset(t, a.h.Space, rels[0]); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("a missing one: %v", err)
		}
		// An export has the rest.
		files, _ := exportedWith(t, a.m, st, a.user.ID, store.ExportSource{Space: a.in.ID, SpaceID: a.in.ID, Name: "Notes"}, false)
		if files[kept] != want[kept] || files[rels[0]] != "" {
			t.Fatalf("the export: %v", slices.Sorted(maps.Keys(files)))
		}
		// The same file under its name puts it back where it was.
		for _, rel := range rels[:2] {
			page, name, _ := strings.Cut(strings.TrimPrefix(rel, "assets/"), "/")
			// The name the file was uploaded with: the engine adds the hash.
			name = name[:strings.Index(name, "-")] + path.Ext(name)
			as, err := a.h.Space.PutAsset(space.Author{}, page, name, []byte(want[rel]))
			if err != nil || as.Rel != rel {
				t.Fatalf("%+v %v", as, err)
			}
		}
		if items, _, err := a.m.MissingAssets(ctx, a.h, "", 10); err != nil || len(items) != 0 {
			t.Fatalf("%+v %v", items, err)
		}
		holds(t, other, want)
	})
}

// A repository renamed on its platform is found by its id and is not gone; one
// that was deleted is.
func TestARenamedAttachmentRepositoryIsNotGone(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"renamed", "deleted"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newGHEnv(t, st)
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
				defer h.Release()
				sync := func(repo string) SyncCreate {
					return SyncCreate{Provider: "github", Owner: "kazuhahub", Name: repo, Private: true, Create: true}
				}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", sync("files")); err != nil {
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
				e.m.AssetCache().DropSpace(in.ID)
				if name == "renamed" {
					e.f.RenameRepo("kazuhahub/files", "kazuhahub/pictures")
				} else {
					e.f.DeleteRepo("kazuhahub/files")
				}
				v, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", sync("files-2"))
				if name == "deleted" {
					var gone *AssetsUnreachableError
					if !errors.As(err, &gone) || gone.Files != 1 {
						t.Fatalf("%v %v", gone, err)
					}
					return
				}
				if err != nil || v.Move == nil || v.Move.Direction != MoveAcross {
					t.Fatalf("%+v %v", v, err)
				}
				(&assetFixture{rm: &rm{t: t, st: st, m: e.m}, in: in, h: h}).waitMove(MoveDone)
				if got, _, err := readAsset(t, h.Space, as.Rel); err != nil || got != "ONE" {
					t.Fatalf("%q %v", got, err)
				}
			})
		})
	}
}

// A move across that cannot read the old repository for a moment waits and goes on;
// one that finds it gone ends without a change.
func TestAMoveAcrossWhoseOldRepositoryStopsAnswering(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func() error{"for a moment": saysUnavailable, "gone": saysGone} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var started func()
				a, want, f := acrossFixture(t, st, func(o *Options) {
					o.AssetsHook = func(step string) error {
						if step == "started" && started != nil {
							started()
						}
						return nil
					}
				})
				started = func() { f.set(a.m.assetsDir(a.in.ID), -1, fail) }
				defer a.h.Release()
				// The space's own files were moved in once: that says nothing of this move.
				if err := store.MarkAssetsMoved(ctx, st.Q(), a.in.ID, ""); err != nil {
					t.Fatal(err)
				}
				old, other := a.assetsURL(), filterBare(t)
				if _, err := a.across(other, false); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(20 * time.Second)
				for {
					v, err := a.m.AssetsRemote(ctx, a.h)
					if err != nil {
						t.Fatal(err)
					}
					if name == "gone" && v.Move.State == MoveFailed {
						if v.Move.Code != codeAttachmentsUnreachable {
							t.Fatalf("%+v", v.Move)
						}
						break
					}
					if name != "gone" && !v.Move.NotBefore.IsZero() {
						break
					}
					if v.Move.State == MoveDone || time.Now().After(deadline) {
						t.Fatalf("%+v", v.Move)
					}
					time.Sleep(20 * time.Millisecond)
				}
				f.set("", 0, nil)
				if a.assetsURL() != old {
					t.Fatal("the space changed its repository")
				}
				for rel, data := range want {
					if got, _, err := readAsset(t, a.h.Space, rel); err != nil || got != data {
						t.Fatalf("%s: %q %v", rel, got, err)
					}
				}
				if items, _, err := a.m.MissingAssets(ctx, a.h, "", 10); err != nil || len(items) != 0 {
					t.Fatalf("%+v %v", items, err)
				}
			})
		})
	}
}

// Where the server no longer knows what the repository that is gone held, the list is
// what the pages name: what has a copy goes across, the rest is missing under the
// path the pages write.
func TestStartingAgainWhenWhatTheGoneRepositoryHeldIsNotKnown(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		noCooldown(t, st)
		f := &fetchFails{}
		failing := func(o *Options) {
			f.Runner, o.RemoteRunner, o.ProbeAgain = o.RemoteRunner, f, 10*time.Millisecond
		}
		rm := remoteManager(t, st, failing)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		in, h := rm.connected("Notes", remote)
		a := &assetFixture{rm: rm, in: in, h: h, remote: remote, aRemote: filterBare(t)}
		want := map[string]string{}
		put := func(page, name, data string) string {
			as, err := a.h.Space.PutAsset(space.Author{}, page, name, []byte(data))
			if err != nil {
				t.Fatal(err)
			}
			want[as.Rel] = data
			return as.Rel
		}
		// In the space's own history before it went to the repository.
		was := put(pageA, "Was Here.txt", "WAS")
		a.connectAssets()
		if v, err := a.m.AssetsRemote(ctx, a.h); err != nil {
			t.Fatal(err)
		} else if v.Move != nil {
			a.waitMove(MoveDone)
		}
		cached := put(pageA, "Cached.png", "CACHED")
		linked := put(pageB, "Linked.pdf", "LINKED")
		inHTML := put(pageB, "Shown.gif", "SHOWN")
		named := put(pageB, "Named.txt", "NAMED")
		unnamed := put(pageB, "Unnamed.txt", "UNNAMED")
		drafted := put(pageB, "Drafted.txt", "DRAFTED")
		body := "![c](" + cached + ")\n[w](<" + was + ">)\n[l](" + linked + ")\n<img src=\"" + inHTML + "\">\nSee " + named + " for more.\n\n```\n![x](assets/example/only-in-code.png)\n```\n"
		if _, err := a.h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Files"}}, Body: body}); err != nil {
			t.Fatal(err)
		}
		a.m.AssetCache().DropSpace(a.in.ID)
		for _, rel := range []string{cached, unnamed, drafted} {
			if got, _, err := readAsset(t, a.h.Space, rel); err != nil || got != want[rel] {
				t.Fatal(got, err)
			}
		}
		// The server starts again without its clone, and the repository is gone.
		a.h.Release()
		a.m.Close()
		// No listing of the repository was ever recorded: a space from before there
		// was one.
		for _, forget := range []string{`DELETE FROM assets_listing`, `UPDATE remotes SET seen_head = '' WHERE role = 'assets'`} {
			if _, err := st.Q().Exec(ctx, forget); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.RemoveAll(a.m.assetsDir(a.in.ID)); err != nil {
			t.Fatal(err)
		}
		f.set(a.m.assetsDir(a.in.ID), -1, saysGone)
		m2 := a.open(serving, failing)
		h2, err := m2.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Release()
		a.m, a.h = m2, h2
		m2.SetDraftRefs(func(context.Context, string) ([]string, error) { return []string{drafted}, nil })
		other := filterBare(t)
		_, err = a.across(other, false)
		var gone *AssetsUnreachableError
		if !errors.As(err, &gone) || gone.Files != 3 || gone.Bytes != -1 {
			t.Fatalf("%+v %v", gone, err)
		}
		if _, err := a.across(other, true); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		f.set("", 0, nil)
		has := map[string]string{was: want[was], cached: want[cached], drafted: want[drafted]}
		holds(t, other, has)
		// A file that is only in the cache and that no page names is not known to be there.
		if hasFile(t, other, strings.TrimPrefix(unnamed, "assets/")) {
			t.Fatal("a file no page names went across")
		}
		items, next, err := a.m.MissingAssets(ctx, a.h, "", 10)
		var missing []string
		for _, it := range items {
			missing = append(missing, "assets/"+it.Path)
		}
		wantMissing := []string{linked, inHTML, named}
		slices.Sort(wantMissing)
		if err != nil || next != "" || !slices.Equal(missing, wantMissing) {
			t.Fatalf("missing %v, want %v (%v)", missing, wantMissing, err)
		}
		// The same file under its name puts it back.
		put(pageB, "Linked.pdf", "LINKED")
		holds(t, other, map[string]string{linked: "LINKED"})
		if items, _, err := a.m.MissingAssets(ctx, a.h, "", 10); err != nil || len(items) != 2 {
			t.Fatalf("%+v %v", items, err)
		}
	})
}

// Another space that takes the new repository before the move comes to it keeps it:
// the move ends without a change.
func TestARepositoryTakenBeforeTheAttachmentsMoveToIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var taken func()
		a, want, _ := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(step string) error {
				if step == "started" && taken != nil {
					taken()
					taken = nil
				}
				return nil
			}
		})
		defer a.h.Release()
		theirRemote := filterBare(t)
		seedRemote(t, theirRemote, 1)
		_, theirs := a.connected("Theirs", theirRemote)
		defer theirs.Release()
		old, other := a.assetsURL(), filterBare(t)
		taken = func() {
			// A waiting move has the repository, so asking for it is refused
			// (TestAMoveAcrossUnderWayHasItsNewRepository); a row that names it all
			// the same is still seen by the move.
			row, err := store.GetRemote(ctx, st.Q(), theirs.Info.ID, store.RoleAssets)
			if errors.Is(err, store.ErrNotFound) {
				row, err = &store.Remote{SpaceID: theirs.Info.ID, Role: store.RoleAssets, Branch: "main", CredType: CredToken, State: store.RemoteOK}, nil
			}
			if err == nil {
				row.URL = other
				err = store.PutRemote(ctx, st.Q(), *row)
			}
			if err != nil {
				t.Error(err)
			}
		}
		if _, err := a.across(other, false); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveFailed)
		if a.assetsURL() != old {
			t.Fatal("the space took a repository that is another's")
		}
		if files := remoteFiles(t, other); len(files) != 0 {
			t.Fatalf("written into another space's repository: %v", files)
		}
		for rel, data := range want {
			if got, _, err := readAsset(t, a.h.Space, rel); err != nil || got != data {
				t.Fatalf("%s: %q %v", rel, got, err)
			}
		}
	})
}

// The job asks again whether an organization's attachments go through its own
// installation.
func TestAMoveAcrossAsksAgainWhoseInstallationItIs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, _, _ := acrossFixture(t, st)
		defer a.h.Release()
		tenant := addTenant(t, st, a.user.ID)
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET tenant_id = ? WHERE id = ?`, tenant, a.in.ID); err != nil {
			t.Fatal(err)
		}
		old := a.assetsURL()
		row := store.Remote{URL: filterBare(t), Branch: "main", CredType: CredConnection, Provider: "github", Via: connections.ViaUser, CredUserID: a.user.ID}
		params, err := json.Marshal(assetMoveParams{Direction: MoveAcross, From: old, To: toAcross(row)})
		if err != nil {
			t.Fatal(err)
		}
		err = a.m.doAcross(ctx, a.in.ID, &store.Job{Subject: a.in.ID, Params: params}, &moveProgress{})
		var re *RequiredError
		if !errors.As(err, &re) || re.About != AboutAssets || re.Reason != ReasonNotAccepted {
			t.Fatalf("%v", err)
		}
		if a.assetsURL() != old {
			t.Fatal("the space changed its repository")
		}
	})
}

// What a move across that did not end left of the new repository on the server is
// deleted a day later.
func TestTheTrialCloneOfAFailedMoveAcrossIsSwept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, _, f := acrossFixture(t, st, func(o *Options) {
			o.AssetsHook = func(step string) error {
				if step == "started" {
					return errors.New("no")
				}
				return nil
			}
		})
		defer a.h.Release()
		f.set("", 0, nil)
		dir := a.m.acrossDir(a.in.ID)
		leave := func(age time.Duration) {
			t.Helper()
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			at := a.m.opt.Now().Add(-age)
			if err := os.Chtimes(dir, at, at); err != nil {
				t.Fatal(err)
			}
		}
		sweep := func() bool {
			t.Helper()
			a.m.recycle.mu.Lock()
			a.m.recycle.swept = time.Time{}
			a.m.recycle.mu.Unlock()
			a.m.sweepTombstonesDaily(ctx)
			_, err := os.Stat(dir)
			return err == nil
		}
		leave(23 * time.Hour)
		if !sweep() {
			t.Fatal("deleted before a day had passed")
		}
		leave(25 * time.Hour)
		if sweep() {
			t.Fatal("kept after a day")
		}
		if _, err := os.Stat(a.m.assetsDir(a.in.ID)); err != nil {
			t.Fatalf("the space's own clone: %v", err)
		}
	})
}
