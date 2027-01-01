package spaces

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A repository that was deleted and made again is at the address of the one before. A
// move into it that did not get there is never told as done, and one that did is.
func TestAMoveIntoARepositoryMadeAgainAtTheSameAddress(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"done", "failed", "cancelled", "not put in place"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var e *ghEnv
				var id string
				e = newGHEnv(t, st, func(o *Options) {
					o.ProbeAgain = 10 * time.Millisecond
					o.AssetsHook = func(step string) error {
						switch {
						case how == "cancelled" && step == "started":
							return errors.New("no") // it waits until it is cancelled
						case how == "not put in place" && step == "checked":
							if err := os.RemoveAll(e.m.acrossDir(id)); err != nil {
								t.Error(err)
							}
						}
						return nil
					}
				})
				noCooldown(t, st)
				if how == "failed" {
					e.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return false, nil })
				}
				in, err := e.m.Create(ctx, e.user.ID, "Notes")
				if err != nil {
					t.Fatal(err)
				}
				id = in.ID
				h, err := e.m.Open(ctx, e.user, id)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files); err != nil {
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
				before, err := store.GetRemote(ctx, st.Q(), id, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				e.f.DeleteRepo("kazuhahub/files")
				files.StartAgain = true
				v, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files)
				if err != nil || v.Move == nil || v.Move.Direction != MoveAcross {
					t.Fatalf("%+v %v", v, err)
				}
				j, err := store.LastJobOf(ctx, st.Q(), MoveKind, id)
				if err != nil {
					t.Fatal(err)
				}
				if how == "cancelled" {
					if err := e.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
						t.Fatal(err)
					}
				}
				j = jobEnded(t, e.m, j.ID)
				row, err := store.GetRemote(ctx, st.Q(), id, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				if row.URL != before.URL {
					t.Fatalf("another address: %s, %s", before.URL, row.URL)
				}
				if v, err = e.m.AssetsRemote(ctx, h); err != nil || v.Move == nil {
					t.Fatalf("%+v %v", v, err)
				}
				want, arrived := MoveFailed, false
				if how == "done" {
					want, arrived = MoveDone, true
				}
				if (row.RepoID != before.RepoID) != arrived || v.Move.State != want {
					t.Fatalf("repository %d, before %d; the job ended %s (%s); told as %+v", row.RepoID, before.RepoID, j.State, j.Error, v.Move)
				}
				if got, _, err := readAsset(t, h.Space, as.Rel); err != nil || got != "ONE" {
					t.Fatalf("the attachment: %q %v", got, err)
				}
			})
		})
	}
}

// A move into a repository made again that did not get there can be asked for again,
// also after more was uploaded: what the space holds of its attachments is in that
// repository by then, through the address the old record has. A file that somebody
// else put there still refuses it.
func TestARetryAfterUploadsWentToTheRepositoryMadeAgain(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"failed", "cancelled", "a file of somebody else"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var stop atomic.Bool
				e := newGHEnv(t, st, func(o *Options) {
					o.ProbeAgain = 10 * time.Millisecond
					o.AssetsHook = func(step string) error {
						if how == "cancelled" && step == "started" && stop.Load() {
							return errors.New("no") // it waits until it is cancelled
						}
						return nil
					}
				})
				noCooldown(t, st)
				e.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) {
					return how == "cancelled" || !stop.Load(), nil
				})
				in, err := e.m.Create(ctx, e.user.ID, "Notes")
				if err != nil {
					t.Fatal(err)
				}
				h, err := e.m.Open(ctx, e.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "user", files); err != nil {
					t.Fatal(err)
				}
				p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page"}}})
				if err != nil {
					t.Fatal(err)
				}
				put := func(name, data string) space.Asset {
					t.Helper()
					as, err := h.Space.PutAsset(space.Author{}, p.ID, name, []byte(data))
					if err != nil {
						t.Fatal(err)
					}
					return as
				}
				one := put("one.txt", "ONE")
				before, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				e.f.DeleteRepo("kazuhahub/files")
				files.StartAgain = true
				stop.Store(true)
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "user", files); err != nil {
					t.Fatal(err)
				}
				j, err := store.LastJobOf(ctx, st.Q(), MoveKind, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				if how == "cancelled" {
					if err := e.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
						t.Fatal(err)
					}
				}
				if j = jobEnded(t, e.m, j.ID); j.State == store.JobDone {
					t.Fatalf("the first move ended %s", j.State)
				}
				stop.Store(false)
				two := put("two.txt", "TWO")
				remote := e.f.BareDir("kazuhahub/files")
				if !hasFile(t, remote, below(two.Rel)) {
					t.Fatalf("the upload went elsewhere: %v", remoteFiles(t, remote))
				}
				if how == "a file of somebody else" {
					push(t, remote, "theirs.txt", "THEIRS")
				}
				files.Create = false
				v, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "user", files)
				if how == "a file of somebody else" {
					if !errors.Is(err, ErrAssetsConflict) || !hasFile(t, remote, "theirs.txt") {
						t.Fatalf("%+v %v", v, err)
					}
				} else {
					if err != nil || v.Move == nil || v.Move.Direction != MoveAcross {
						t.Fatalf("%+v %v", v, err)
					}
					(&assetFixture{rm: &rm{t: t, st: st, m: e.m}, in: in, h: h}).waitMove(MoveDone)
					row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
					if err != nil || row.RepoID == before.RepoID {
						t.Fatalf("%+v %v", row, err)
					}
					holds(t, remote, map[string]string{one.Rel: "ONE", two.Rel: "TWO"})
				}
				want := map[string]string{one.Rel: "ONE", two.Rel: "TWO"}
				if how == "a file of somebody else" {
					delete(want, one.Rel) // it went with the repository that was deleted
				}
				for rel, data := range want {
					if got, _, err := readAsset(t, h.Space, rel); err != nil || got != data {
						t.Fatalf("%s: %q %v", rel, got, err)
					}
				}
			})
		})
	}
}

// Connecting the repository made again at the address of the one the attachments came
// back from moves them into it, as connecting any other repository does. A new
// credential for the repository they came back from leaves them on the server.
func TestConnectingTheRepositoryMadeAgainAfterAMoveBack(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"the same repository", "made again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newGHEnv(t, st, onDisk, serving)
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
				a := &assetFixture{rm: &rm{t: t, st: st, m: e.m}, in: in, h: h}
				files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files); err != nil {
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
				if _, _, err := e.m.StartMoveBack(ctx, h, e.user.ID, ""); err != nil {
					t.Fatal(err)
				}
				a.waitMove(MoveDone)
				before, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
				if err != nil || !before.MovedBack() {
					t.Fatalf("%+v %v", before, err)
				}
				if how == "made again" {
					e.f.DeleteRepo("kazuhahub/files")
				} else {
					files.Create = false
				}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files); err != nil {
					t.Fatal(err)
				}
				if how == "made again" {
					a.waitMove(MoveDone)
				}
				row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				mode, err := e.m.AssetsMode(ctx, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				if how == "made again" {
					if mode != "repository" || row.RepoID == before.RepoID || !row.Moved() {
						t.Fatalf("%s %+v", mode, row)
					}
					holds(t, e.f.BareDir("kazuhahub/files"), map[string]string{as.Rel: "ONE"})
				} else if mode != "disk" || !row.MovedBack() {
					t.Fatalf("%s %+v", mode, row)
				}
				if got, _, err := readAsset(t, h.Space, as.Rel); err != nil || got != "ONE" {
					t.Fatalf("the attachment: %q %v", got, err)
				}
			})
		})
	}
}

// A move of several spaces compares the repository as well as its address. Where the
// one the space has took an upload and was then made again, the move stops and says so,
// and leaves the record as it was.
func TestAMoveOfOnesOwnStopsWhereTheRepositoryWasMadeAgain(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"left there", "made again", "renamed"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var fail atomic.Bool
				e := newGHEnv(t, st, func(o *Options) {
					o.ProbeAgain = 10 * time.Millisecond
					o.MoveHook = func(_ context.Context, _, step string) error {
						if step == "own:attachments" && fail.Load() {
							return errors.New("it fails here")
						}
						return nil
					}
				})
				noCooldown(t, st)
				in, err := e.m.Create(ctx, e.user.ID, "Rhine")
				if err != nil {
					t.Fatal(err)
				}
				h, err := e.m.Open(ctx, e.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page"}}})
				if err != nil {
					t.Fatal(err)
				}
				put := func(name, data string) space.Asset {
					t.Helper()
					as, err := h.Space.PutAsset(space.Author{}, p.ID, name, []byte(data))
					if err != nil {
						t.Fatal(err)
					}
					return as
				}
				one := put("one.txt", "ONE")
				move := func() *store.Job {
					t.Helper()
					n, skipped, err := e.m.StartOwnMoves(ctx, e.user.ID, OwnMovesRequest{Spaces: []OwnMoveAsk{{ID: in.ID}}, Notes: true, Assets: true,
						Target: OwnMoveTarget{Provider: "github", Owner: "kazuhahub"}})
					if err != nil || n != 1 {
						t.Fatalf("%d %+v %v", n, skipped, err)
					}
					j, err := store.LastJobOf(ctx, st.Q(), store.JobStorageOwn, in.ID)
					if err != nil {
						t.Fatal(err)
					}
					return jobEnded(t, e.m, j.ID)
				}
				fail.Store(true)
				if j := move(); j.State != store.JobFailed {
					t.Fatalf("%s %s", j.State, j.Error)
				}
				fail.Store(false)
				row := func() *store.Remote {
					r, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
					if err != nil {
						t.Fatal(err)
					}
					return r
				}
				two := put("two.txt", "TWO")
				before := row()
				if !before.HasAssets() || before.Moved() {
					t.Fatalf("%+v", before)
				}
				ref, ok := strings.CutSuffix(before.URL[strings.Index(before.URL, "/kazuhahub/")+1:], ".git")
				if !ok {
					t.Fatal(before.URL)
				}
				_, name, _ := strings.Cut(ref, "/")
				switch what {
				case "made again":
					e.f.DeleteRepo(ref)
					e.f.AddRepo("kazuhahub", name, true)
				case "renamed":
					e.madeAgain(name)
					e.m.AssetCache().DropSpace(in.ID)
				}
				var three space.Asset
				if what == "renamed" {
					three = put("three.txt", "THREE")
				}
				e.clk.Advance(time.Hour)
				j := move()
				got := row()
				if what == "left there" {
					if j.State != store.JobDone || !got.Moved() {
						t.Fatalf("%s %s %+v", j.State, j.Error, got)
					}
					holds(t, e.f.BareDir(ref), map[string]string{one.Rel: "ONE", two.Rel: "TWO"})
					return
				}
				if j.State != store.JobFailed || failCode(j) != codeAttachmentsUnreachable {
					t.Fatalf("%s %q %s", j.State, failCode(j), j.Error)
				}
				if got.RepoID != before.RepoID || got.URL != before.URL || got.Moved() {
					t.Fatalf("the record changed: %+v", got)
				}
				if !strings.HasPrefix(j.Error, "Another repository is at the address") {
					t.Fatal(j.Error)
				}
				if what == "renamed" {
					if got, _, err := readAsset(t, h.Space, three.Rel); err != nil || got != "THREE" {
						t.Fatalf("%q %v", got, err)
					}
				} else {
					if files := remoteFiles(t, e.f.BareDir(ref)); len(files) != 0 {
						t.Fatalf("the new repository has %v", files)
					}
					if got, _, err := readAsset(t, h.Space, one.Rel); err != nil || got != "ONE" {
						t.Fatalf("%q %v", got, err)
					}
				}
				// The way out is the one of any repository that is gone: take another one,
				// knowing what is lacking, and move again.
				files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: strings.TrimPrefix(ref, "kazuhahub/"), Private: true, StartAgain: true}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files); err != nil {
					t.Fatal(err)
				}
				(&assetFixture{rm: &rm{t: t, st: st, m: e.m}, in: in, h: h}).waitMove(MoveDone)
				e.clk.Advance(time.Hour)
				if j := move(); j.State != store.JobDone {
					t.Fatalf("%s %s", j.State, j.Error)
				}
				if what == "renamed" {
					all := map[string]string{one.Rel: "ONE", two.Rel: "TWO", three.Rel: "THREE"}
					kept(t, e, h, all, e.f.BareDir("kazuhahub/older-"+name))
					return
				}
				holds(t, e.f.BareDir(ref), map[string]string{one.Rel: "ONE", two.Rel: "TWO"})
				for rel, data := range map[string]string{one.Rel: "ONE", two.Rel: "TWO"} {
					if got, _, err := readAsset(t, h.Space, rel); err != nil || got != data {
						t.Fatalf("%s: %q %v", rel, got, err)
					}
				}
			})
		})
	}
}

// An upload that lands while the repository made again is being connected is not
// forgotten with what was known of the one before.
func TestAnUploadWhileTheRepositoryMadeAgainIsConnected(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := &fetchFails{}
		e := newGHEnv(t, st, func(o *Options) {
			o.ProbeAgain = 10 * time.Millisecond
			f.Runner, o.RemoteRunner = o.RemoteRunner, f
		})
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
		files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}
		if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "user", files); err != nil {
			t.Fatal(err)
		}
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page"}}})
		if err != nil {
			t.Fatal(err)
		}
		e.f.DeleteRepo("kazuhahub/files")
		e.f.AddRepo("kazuhahub", "files", true)
		var rel string
		var once sync.Once
		f.mu.Lock()
		f.after = func(c gitstore.Cmd) {
			if !strings.HasSuffix(c.Dir, ".new") {
				return
			}
			once.Do(func() {
				as, err := h.Space.PutAsset(space.Author{}, p.ID, "one.txt", []byte("ONE"))
				if err != nil {
					t.Error(err)
				}
				rel = as.Rel
			})
		}
		f.mu.Unlock()
		files.Create = false
		if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "user", files); err != nil {
			t.Fatal(err)
		}
		row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
		if err != nil {
			t.Fatal(err)
		}
		if rel == "" || !row.HasAssets() || row.FoundEmpty {
			t.Fatalf("%q %+v", rel, row)
		}
		if got, _, err := readAsset(t, h.Space, rel); err != nil || got != "ONE" {
			t.Fatalf("%q %v", got, err)
		}
	})
}

// diskSpace is a space whose attachments are on the server's disk, with a page.
func diskSpace(t *testing.T, st *store.Store, mod ...func(*Options)) (*ghEnv, *assetFixture, func(name, data string) space.Asset) {
	t.Helper()
	e := newGHEnv(t, st, append([]func(*Options){onDisk, serving}, mod...)...)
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
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page"}}})
	if err != nil {
		t.Fatal(err)
	}
	put := func(name, data string) space.Asset {
		t.Helper()
		as, err := h.Space.PutAsset(space.Author{}, p.ID, name, []byte(data))
		if err != nil {
			t.Error(err)
		}
		return as
	}
	return e, &assetFixture{rm: &rm{t: t, st: st, m: e.m}, in: in, h: h}, put
}

func (e *ghEnv) madeAgain(name string) {
	e.f.RenameRepo("kazuhahub/"+name, "kazuhahub/older-"+name)
	e.f.AddRepo("kazuhahub", name, true)
}

// removedBefore takes a file out of the space as a cleanup does.
func removedBefore(t *testing.T, h *Handle, rel string) {
	t.Helper()
	who := gitstore.Identity{Name: "Tang", Email: "tang@example.test"}
	if _, err := h.Space.Assets().(interface {
		Remove(context.Context, []string, string, gitstore.Identity, gitstore.Identity) (string, error)
	}).Remove(ctx, []string{strings.TrimPrefix(rel, space.AssetsDir+"/")}, "Remove attachments\n\n"+space.RemovedMarker+": 1", who, who); err != nil {
		t.Fatal(err)
	}
}

// The repository a move goes to may be replaced while the move runs: the space is not
// switched to a repository that is not there any more.
func TestTheRepositoryAMoveGoesToIsReplacedWhileItRuns(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"replaced", "the platform cannot say"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var during func()
				var armed atomic.Bool
				at := "copied"
				if how != "replaced" {
					at = "switching"
				}
				e, a, put := diskSpace(t, st, func(o *Options) {
					o.AssetsHook = func(step string) error {
						if step == at && armed.CompareAndSwap(true, false) {
							during()
						}
						return nil
					}
				})
				files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}
				if _, err := e.m.ConnectAssetsSync(ctx, a.h, e.user.ID, "", files); err != nil {
					t.Fatal(err)
				}
				rel := put("one.txt", "ONE").Rel
				a.waitMove(MoveDone)
				row := func() *store.Remote {
					t.Helper()
					r, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets)
					if err != nil {
						t.Fatal(err)
					}
					return r
				}
				before := row()
				other := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "other", Private: true, Create: true}
				during = func() {
					if how == "replaced" {
						e.f.DeleteRepo("kazuhahub/other")
						e.f.AddRepo("kazuhahub", "other", true)
						return
					}
					e.f.LimitUntil(e.clk.Now().Add(time.Hour))
				}
				armed.Store(true)
				if _, err := e.m.ConnectAssetsSync(ctx, a.h, e.user.ID, "", other); err != nil {
					t.Fatal(err)
				}
				if how == "replaced" {
					a.waitMove(MoveFailed)
					j, err := store.LastJobOf(ctx, st.Q(), MoveKind, a.in.ID)
					if err != nil || failCode(j) != codeSpaceChanged {
						t.Fatalf("%q %v", failCode(j), err)
					}
					if got := row(); got.URL != before.URL || got.RepoID != before.RepoID {
						t.Fatalf("%+v", got)
					}
					if got, _, err := readAsset(t, a.h.Space, rel); err != nil || got != "ONE" {
						t.Fatalf("%q %v", got, err)
					}
					other.Create = false
					if _, err := e.m.ConnectAssetsSync(ctx, a.h, e.user.ID, "", other); err != nil {
						t.Fatal(err)
					}
				} else {
					for end := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
						j, err := store.LastJobOf(ctx, st.Q(), MoveKind, a.in.ID)
						if err != nil || store.JobEnded(j.State) || time.Now().After(end) {
							t.Fatalf("%+v %v", j, err)
						}
						if j.State == store.JobQueued && j.Attempt > 0 {
							break
						}
					}
					if got := row(); got.URL != before.URL || got.RepoID != before.RepoID {
						t.Fatalf("%+v", got)
					}
					e.f.LimitUntil(time.Time{})
					e.clk.Advance(2 * time.Hour)
					e.m.runner().Wake()
				}
				a.waitMove(MoveDone)
				if got := row(); got.RepoID != e.f.RepoByName("kazuhahub/other").ID {
					t.Fatalf("%+v", got)
				}
				if got, _, err := readAsset(t, a.h.Space, rel); err != nil || got != "ONE" {
					t.Fatalf("%q %v", got, err)
				}
			})
		})
	}
}

// kept checks that every file is read with its contents, or is on the list of missing
// ones and still in one of the repositories olds. It answers how many are listed.
func kept(t *testing.T, e *ghEnv, h *Handle, want map[string]string, olds ...string) (listed int) {
	t.Helper()
	items, _, err := e.m.MissingAssets(ctx, h, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	missing := map[string]bool{}
	for _, f := range items {
		missing[space.AssetsDir+"/"+f.Path] = true
	}
	for rel, data := range want {
		got, _, err := readAsset(t, h.Space, rel)
		if err == nil && got == data {
			continue
		}
		in := slices.ContainsFunc(olds, func(old string) bool { return hasFile(t, old, below(rel)) })
		if !missing[rel] && !missing[space.AssetsDir+"/"+below(rel)] || !in {
			t.Fatalf("%s: %q %v; listed as missing: %+v; in an old repository: %v", rel, got, err, items, in)
		}
		listed++
	}
	return listed
}

// filesSpace is a space whose uploads go to the repository files.
type filesSpace struct {
	*ghEnv
	t     *testing.T
	st    *store.Store
	a     *assetFixture
	put   func(name, data string) string
	want  map[string]string
	files SyncCreate
}

// newFilesSpace makes one. With copies, what is uploaded first was on the server's
// disk and moved, so the server still has it.
func newFilesSpace(t *testing.T, st *store.Store, copies bool, mod ...func(*Options)) *filesSpace {
	t.Helper()
	s := &filesSpace{t: t, st: st, want: map[string]string{},
		files: SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}}
	e, a, put := diskSpace(t, st, mod...)
	s.ghEnv, s.a = e, a
	s.put = func(name, data string) string {
		t.Helper()
		rel := put(name, data).Rel
		s.want[rel] = data
		return rel
	}
	if copies {
		s.put("zero.txt", "ZERO")
	}
	if err := s.connect("files", false); err != nil {
		t.Fatal(err)
	}
	s.files.Create = false
	if copies {
		a.waitMove(MoveDone)
	}
	return s
}

func (s *filesSpace) connect(name string, startAgain bool) error {
	req := s.files
	req.Name, req.StartAgain = name, startAgain
	_, err := s.m.ConnectAssetsSync(ctx, s.a.h, s.user.ID, "", req)
	return err
}

func (s *filesSpace) row() store.Remote {
	s.t.Helper()
	r, err := store.GetRemote(ctx, s.st.Q(), s.a.in.ID, store.RoleAssets)
	if err != nil {
		s.t.Fatal(err)
	}
	return *r
}

func (s *filesSpace) read(rel string) {
	s.t.Helper()
	if got, _, err := readAsset(s.t, s.a.h.Space, rel); err != nil || got != s.want[rel] {
		s.t.Fatalf("%s: %q %v", rel, got, err)
	}
}

func (s *filesSpace) forgetCache() { s.m.AssetCache().DropSpace(s.a.in.ID) }

// asks checks that connecting the repository at the address is refused with the
// question, and that nothing changed by it.
func (s *filesSpace) asks() {
	s.t.Helper()
	before := s.row()
	err := s.connect("files", false)
	var gone *AssetsUnreachableError
	if !errors.As(err, &gone) || !gone.Replaced || !strings.Contains(gone.Error(), "renaming") && !strings.Contains(gone.Error(), "Renaming") {
		s.t.Fatalf("%v", err)
	}
	if got := s.row(); got.URL != before.URL || got.RepoID != before.RepoID {
		s.t.Fatalf("the record changed: %+v", got)
	}
}

func (s *filesSpace) startAgain() {
	s.t.Helper()
	if err := s.connect("files", true); err != nil {
		s.t.Fatal(err)
	}
}

func (s *filesSpace) older() string { return s.f.BareDir("kazuhahub/older-files") }

// step waits for a hook to get somewhere, and never for ever.
func step(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Minute):
		t.Fatal("the move did not get there")
	}
}

// The repository the space has was renamed and another one made at its address, which
// took an upload. Connecting it asks first; starting again keeps what is in it, and
// lists what only the earlier one has.
func TestTheRepositoryRenamedAndAnotherMadeAtItsAddress(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"no copies", "copies", "failed", "cancelled", "restart", "upload during the move"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var refuse, armed atomic.Bool
				var opt Options
				var during func()
				reached := make(chan struct{}, 1)
				s := newFilesSpace(t, st, how == "copies", func(o *Options) {
					o.AssetsHook = func(at string) error {
						want := "copied-all"
						if how == "restart" {
							want = "started"
						}
						if at != want || !armed.CompareAndSwap(true, false) {
							return nil
						}
						reached <- struct{}{}
						if during != nil {
							during()
						}
						if how == "restart" {
							return errors.New("crash")
						}
						return nil
					}
					opt = *o
				})
				s.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return !refuse.Load(), nil })
				one := s.put("one.txt", "ONE")
				s.madeAgain("files")
				s.forgetCache()
				two := s.put("two.txt", "TWO")
				s.asks()
				s.read(two)
				release := make(chan struct{})
				switch how {
				case "failed":
					refuse.Store(true)
				case "cancelled":
					during = func() {
						select {
						case <-release:
						case <-time.After(time.Minute):
						}
					}
				case "upload during the move":
					during = func() { s.put("late.txt", "LATE") }
				}
				armed.Store(how != "failed")
				before := s.row()
				s.startAgain()
				unchanged := func() {
					t.Helper()
					if got := s.row(); got.URL != before.URL || got.RepoID != before.RepoID {
						t.Fatalf("the record changed: %+v", got)
					}
					s.read(two)
				}
				switch how {
				case "failed":
					s.a.waitMove(MoveFailed)
					unchanged()
					refuse.Store(false)
					s.startAgain()
				case "cancelled":
					step(t, reached)
					j, err := store.LastJobOf(ctx, st.Q(), MoveKind, s.a.in.ID)
					if err != nil {
						t.Fatal(err)
					}
					if err := s.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
						t.Fatal(err)
					}
					close(release)
					if j = jobEnded(t, s.m, j.ID); j.State == store.JobDone {
						t.Fatal("the cancelled move ended done")
					}
					unchanged()
					s.clk.Advance(time.Hour)
					s.startAgain()
				case "restart":
					step(t, reached)
					s.a.h.Release()
					s.m.Close()
					m, err := NewAccounts(opt)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { m.Close() })
					s.m = m
					s.svc.OnChange(m.ConnectionFixed)
					h, err := m.Open(ctx, s.user, s.a.in.ID)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(h.Release)
					s.a = &assetFixture{rm: &rm{t: t, st: st, m: m}, in: s.a.in, h: h}
				}
				s.a.waitMove(MoveDone)
				if got := s.row(); got.URL != before.URL || got.RepoID == before.RepoID {
					t.Fatalf("%+v", got)
				}
				s.read(two)
				listed := kept(t, s.ghEnv, s.a.h, s.want, s.older())
				// Only one.txt has no copy on the server; with copies, zero.txt has one.
				if listed != 1 {
					t.Fatalf("%d files listed as missing", listed)
				}
				if !hasFile(t, s.older(), below(one)) {
					t.Fatal("the earlier repository was written to")
				}
			})
		})
	}
}

// What the space put into the repository at the address stays there, however it came:
// the question is asked, and starting again removes nothing of it.
func TestAMoveToTheRepositoryAtTheAddressKeepsWhatIsInIt(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"uploaded as the first move ended", "put back after the first move", "removed by a cleanup and uploaded again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var armed atomic.Bool
				var during func()
				hook := func(o *Options) {
					o.AssetsHook = func(at string) error {
						if at == "copied-all" && armed.CompareAndSwap(true, false) {
							during()
						}
						return nil
					}
				}
				var s *filesSpace
				var live string
				switch how {
				case "uploaded as the first move ended":
					e, a, put := diskSpace(t, st, hook)
					s = &filesSpace{ghEnv: e, t: t, st: st, a: a, want: map[string]string{},
						files: SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}}
					s.want[put("one.txt", "ONE").Rel] = "ONE"
					during = func() {
						s.madeAgain("files")
						live = put("late.txt", "LATE").Rel
						s.want[live] = "LATE"
					}
					armed.Store(true)
					if err := s.connect("files", false); err != nil {
						t.Fatal(err)
					}
					a.waitMove(MoveDone)
					s.files.Create = false
				case "put back after the first move":
					e, a, put := diskSpace(t, st)
					s = &filesSpace{ghEnv: e, t: t, st: st, a: a, want: map[string]string{},
						files: SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}}
					s.want[put("one.txt", "ONE").Rel] = "ONE"
					two := put("two.txt", "TWO").Rel
					removedBefore(t, a.h, two)
					if err := s.connect("files", false); err != nil {
						t.Fatal(err)
					}
					a.waitMove(MoveDone)
					s.files.Create = false
					s.madeAgain("files")
					live = put("two.txt", "TWO").Rel
					s.want[live] = "TWO"
				default:
					s = newFilesSpace(t, st, false)
					s.put("one.txt", "ONE")
					two := s.put("two.txt", "TWO")
					removedBefore(t, s.a.h, two)
					s.madeAgain("files")
					s.forgetCache()
					live = s.put("two.txt", "TWO")
				}
				s.asks()
				s.read(live)
				s.startAgain()
				s.a.waitMove(MoveDone)
				s.read(live)
				holds(t, s.f.BareDir("kazuhahub/files"), map[string]string{live: s.want[live]})
				kept(t, s.ghEnv, s.a.h, s.want, s.older())
			})
		})
	}
}

// The repository at the address is replaced once more, with the upload it took: the
// question comes again, and starting again gets the upload back.
func TestTheRepositoryAtTheAddressIsMadeAgainOnceMore(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"no move running", "after a move that stopped"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var armed atomic.Bool
				var during func()
				s := newFilesSpace(t, st, false, func(o *Options) {
					o.AssetsHook = func(at string) error {
						if at == "copied-all" && armed.CompareAndSwap(true, false) {
							during()
						}
						return nil
					}
				})
				s.put("one.txt", "ONE")
				s.madeAgain("files")
				s.forgetCache()
				two := s.put("two.txt", "TWO")
				third := func() {
					s.f.DeleteRepo("kazuhahub/files")
					s.f.AddRepo("kazuhahub", "files", true)
				}
				if how == "no move running" {
					third()
				} else {
					during = third
					armed.Store(true)
					s.startAgain()
					s.a.waitMove(MoveFailed)
					j, err := store.LastJobOf(ctx, st.Q(), MoveKind, s.a.in.ID)
					if err != nil || failCode(j) != codeSpaceChanged {
						t.Fatalf("%q %v", failCode(j), err)
					}
					s.clk.Advance(time.Hour)
				}
				s.asks()
				s.startAgain()
				s.a.waitMove(MoveDone)
				s.read(two)
				kept(t, s.ghEnv, s.a.h, s.want, s.older())
			})
		})
	}
}

// The repository a move goes to is renamed while the move runs: it is still there.
func TestTheRepositoryAMoveGoesToIsRenamedWhileItRuns(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"copied", "checked"} {
		for _, another := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, another one %v", at, another), func(t *testing.T) {
				t.Parallel()
				storetest.Each(t, func(t *testing.T, st *store.Store) {
					var armed atomic.Bool
					var during func()
					s := newFilesSpace(t, st, false, func(o *Options) {
						o.AssetsHook = func(step string) error {
							if step == at && armed.CompareAndSwap(true, false) {
								during()
							}
							return nil
						}
					})
					s.put("one.txt", "ONE")
					during = func() {
						s.f.RenameRepo("kazuhahub/other", "kazuhahub/renamed")
						if another {
							s.f.AddRepo("kazuhahub", "other", true)
						}
					}
					armed.Store(true)
					s.files.Create = true
					if err := s.connect("other", false); err != nil {
						t.Fatal(err)
					}
					var j *store.Job
					var err error
					if j, err = store.LastJobOf(ctx, st.Q(), MoveKind, s.a.in.ID); err != nil {
						t.Fatal(err)
					}
					j = jobEnded(t, s.m, j.ID)
					// As it is after the space has looked at its repository again.
					s.m.refreshAssets(s.a.in.ID, s.a.h.Space)
					s.forgetCache()
					listed := kept(t, s.ghEnv, s.a.h, s.want, s.f.BareDir("kazuhahub/files"), s.f.BareDir("kazuhahub/renamed"))
					t.Logf("ended %s %q; %d listed as missing; row %s", j.State, failCode(j), listed, s.row().URL)
				})
			})
		}
	}
}

// A live file of the repository at the address stays, where the one before had other
// contents at its path.
func TestTheLiveFileStaysWhereTheEarlierRepositoryHadAnotherAtItsPath(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := newFilesSpace(t, st, false)
		one := s.put("one.txt", "ONE")
		s.madeAgain("files")
		s.forgetCache()
		dir := filepath.Join(t.TempDir(), "other")
		runGit(t, t.TempDir(), "clone", "-q", s.f.BareDir("kazuhahub/files"), dir)
		runGit(t, dir, "checkout", "-q", "-B", "main")
		path := filepath.Join(dir, filepath.FromSlash(below(one)))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("OTHER"), 0o644)); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-qm", "Add\n\n"+addedTrailer+": "+s.a.in.ID)
		runGit(t, dir, "push", "-q", "origin", "main")
		s.asks()
		s.startAgain()
		s.a.waitMove(MoveDone)
		s.want[one] = "OTHER"
		s.read(one)
		holds(t, s.f.BareDir("kazuhahub/files"), map[string]string{one: "OTHER"})
	})
}

// Nothing is at the address for a moment while another repository is refused: when the
// space's comes back, it can be connected.
func TestNothingAtTheAddressWhileAnotherRepositoryIsRefused(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"uploads", "removed by a cleanup and uploaded again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := newFilesSpace(t, st, false)
				s.put("one.txt", "ONE")
				two := s.put("two.txt", "TWO")
				if how != "uploads" {
					removedBefore(t, s.a.h, two)
					s.put("two.txt", "TWO")
				}
				s.f.AddRepo("kazuhahub", "third", true)
				push(t, s.f.BareDir("kazuhahub/third"), "theirs.txt", "THEIRS")
				s.f.RenameRepo("kazuhahub/files", "kazuhahub/away")
				if err := s.connect("third", false); err == nil {
					t.Fatal("a repository with files was taken")
				}
				s.f.RenameRepo("kazuhahub/away", "kazuhahub/files")
				s.clk.Advance(time.Hour)
				if err := s.connect("files", false); err != nil {
					t.Fatal(err)
				}
				if j, err := store.LastJobOf(ctx, st.Q(), MoveKind, s.a.in.ID); err == nil {
					if j = jobEnded(t, s.m, j.ID); j.State != store.JobDone {
						t.Fatalf("%s %s", j.State, j.Error)
					}
				}
				s.forgetCache()
				for rel := range s.want {
					s.read(rel)
				}
				holds(t, s.f.BareDir("kazuhahub/files"), s.want)
			})
		})
	}
}

// Renaming the repositories back gets every file back, before starting again and after.
func TestTheRepositoriesRenamedBack(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"before starting again", "after starting again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := newFilesSpace(t, st, false)
				s.put("one.txt", "ONE")
				s.put("two.txt", "TWO")
				s.madeAgain("files")
				s.forgetCache()
				s.asks()
				if how == "after starting again" {
					s.startAgain()
					s.a.waitMove(MoveDone)
					if n := kept(t, s.ghEnv, s.a.h, s.want, s.older()); n != 2 {
						t.Fatalf("%d listed", n)
					}
					s.clk.Advance(time.Hour)
				}
				s.f.RenameRepo("kazuhahub/files", "kazuhahub/second")
				s.f.RenameRepo("kazuhahub/older-files", "kazuhahub/files")
				if how == "after starting again" {
					s.asks()
					s.startAgain()
					s.a.waitMove(MoveDone)
				}
				s.forgetCache()
				for rel := range s.want {
					s.read(rel)
				}
				if items, _, err := s.m.MissingAssets(ctx, s.a.h, "", 10); err != nil || len(items) != 0 {
					t.Fatalf("%+v %v", items, err)
				}
			})
		})
	}
}

// Back to a repository the space once left, after a file was removed meanwhile.
func TestBackToARepositoryTheSpaceLeft(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"removed lately", "removed long ago"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := newFilesSpace(t, st, false)
				one := s.put("one.txt", "ONE")
				two := s.put("two.txt", "TWO")
				s.files.Create = true
				if err := s.connect("other", false); err != nil {
					t.Fatal(err)
				}
				s.a.waitMove(MoveDone)
				s.files.Create = false
				removedBefore(t, s.a.h, two)
				s.clk.Advance(time.Hour)
				if how == "removed long ago" {
					s.clk.Advance(100 * 24 * time.Hour)
				}
				if err := s.connect("files", false); err != nil {
					t.Fatal(err)
				}
				s.a.waitMove(MoveDone)
				s.forgetCache()
				s.read(one)
				_, _, err := readAsset(t, s.a.h.Space, two)
				t.Logf("the removed file: in the repository %v, read: %v", hasFile(t, s.f.BareDir("kazuhahub/files"), below(two)), err)
			})
		})
	}
}
