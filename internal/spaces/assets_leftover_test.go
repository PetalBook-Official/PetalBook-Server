package spaces

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// leave puts a file below assets/ that only this server has.
func leave(t *testing.T, root string) string {
	t.Helper()
	p := filepath.Join(root, space.AssetsDir, pageB, "only-here.txt")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("ONLY HERE"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// The space's .gitignore has /assets/ once its attachments were moved out, so
// that Git says nothing of a file left there: the clone is not let go with it,
// whatever the record of the move says.
func TestACloneWithAnAttachmentOnlyItHasIsNotEvicted(t *testing.T) {
	t.Parallel()
	eachLandedEnd(t, func(t *testing.T, f *retryMove) {
		root := f.root(f.in.ID)
		p := leave(t, root)
		kept := func(when string) {
			t.Helper()
			if b, err := os.ReadFile(p); err != nil || string(b) != "ONLY HERE" {
				t.Fatalf("%s: %q %v", when, b, err)
			}
		}
		f.h.Release()
		f.idle(400 * 24 * time.Hour)
		err := f.m.Evict(ctx, f.in.ID, EvictOptions{})
		kept("after an eviction")
		mustBusy(t, err, root, "assets/")
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		kept("after a round")
		f.open()
		kept("opened again")
		f.restart()
		kept("after a restart")
		f.h.Release()
		f.idle(400 * 24 * time.Hour)
		mustBusy(t, f.m.Evict(ctx, f.in.ID, EvictOptions{}), root, "assets/")
		// Without it the clone may go, and what was moved is read all the same.
		if err := os.RemoveAll(filepath.Join(root, space.AssetsDir)); err != nil {
			t.Fatal(err)
		}
		if err := f.m.Evict(ctx, f.in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
		f.open()
		f.settled()
	})
}

// movedOut is a space of its own whose attachments were moved to its attachment
// repository, with the record of the move left as a lost answer leaves it.
func movedOut(t *testing.T, st *store.Store, hook func(context.Context, string, string) error) *resumeEnv {
	t.Helper()
	e := newResumeEnv(t, st, true, hook)
	noCooldown(t, st)
	e.runOn()
	push(t, e.f.BareDir("kazuhahub/own"), e.old(), "OLD")
	h, err := e.m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if err := h.Space.Pull(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, started, err := e.m.StartMove(ctx, h, e.user.ID, ""); err != nil || !started {
		t.Fatalf("%v %v", started, err)
	}
	j, err := store.LastJobOf(ctx, st.Q(), MoveKind, e.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := jobEnded(t, st, j.ID); got.State != store.JobDone {
		t.Fatalf("%s %q", got.State, got.Error)
	}
	// As the runner has it too, which is what the state of a move is read from.
	eventuallyIn(t, waitLong, "the move does not end", func() bool {
		j, err := e.m.runner().Get(ctx, store.AllTenants(), j.ID)
		return err == nil && store.JobEnded(j.State)
	})
	for _, q := range []string{`UPDATE remotes SET used = 1 WHERE role = 'assets' AND space_id = ?`, `UPDATE jobs SET state = 'failed' WHERE kind = '` + MoveKind + `' AND subject = ?`} {
		if _, err := st.Q().Exec(ctx, q, e.in.ID); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// page is the page with the attachments, old the one that was in the space.
func (e *resumeEnv) page() string { return strings.Split(e.asset, "/")[1] }

func (e *resumeEnv) old() string {
	return space.AssetsDir + "/" + e.page() + "/" + space.AssetName("old.txt", []byte("OLD"))
}

func (e *resumeEnv) readsAll(want map[string]string) {
	e.t.Helper()
	h, err := e.m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer h.Release()
	for rel, data := range want {
		if body, _, err := readAsset(e.t, h.Space, rel); err != nil || body != data {
			e.t.Errorf("%s reads %q %v", rel, body, err)
		}
	}
}

// lateKnown are the ways in which a storage move finds a move of attachments
// that landed without being recorded.
var lateKnown = map[string]func(e *resumeEnv){
	"in the clone": func(*resumeEnv) {},
	"only at the remote": func(e *resumeEnv) {
		root := e.m.paths2(e.in.ID)
		runGit(e.t, root, "reset", "-q", "--hard", "HEAD~1")
		runGit(e.t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
		if gitCmd(e.t, root, "ls-files", "assets") == "" {
			e.t.Fatal("the clone is not behind the switch")
		}
	},
	"with its job pruned": func(e *resumeEnv) { e.exec(`DELETE FROM jobs WHERE kind = '` + MoveKind + `'`) },
}

func (e *resumeEnv) exec(q string) {
	e.t.Helper()
	if _, err := e.st.Q().Exec(ctx, q); err != nil {
		e.t.Fatal(err)
	}
}

func eachLateKnown(t *testing.T, f func(t *testing.T, e *resumeEnv)) {
	t.Parallel()
	for name, before := range lateKnown {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := movedOut(t, st, nil)
				before(e)
				f(t, e)
			})
		})
	}
}

func TestAMoveToAnotherPlaceKnowsThatTheAttachmentsWereMovedOut(t *testing.T) {
	eachLateKnown(t, func(t *testing.T, e *resumeEnv) {
		j := e.start(ModeTenant)
		if got := jobEnded(t, e.st, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		row, err := store.GetRemote(ctx, e.st.Q(), e.in.ID, store.RoleAssets)
		if err != nil || !row.Moved() {
			t.Errorf("recorded as %+v at the new place (%v)", row, err)
		}
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if v, err := e.m.AssetsRemote(ctx, h); err != nil || v.Move == nil || v.Move.State != MoveDone {
			t.Errorf("shown as %+v %v", v, err)
		}
		e.readsAll(map[string]string{e.asset: "PNG", e.old(): "OLD"})
	})
}

func TestASpaceWhoseAttachmentsWereMovedOutIsNotMovedToTheServer(t *testing.T) {
	eachLateKnown(t, func(t *testing.T, e *resumeEnv) {
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeServer, By: e.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		if got := jobEnded(t, e.st, j.ID); got.State == store.JobDone || !strings.Contains(got.Error, "move them back into the space first") {
			t.Errorf("the move to the server is %s %q", got.State, got.Error)
		}
		e.readsAll(map[string]string{e.asset: "PNG", e.old(): "OLD"})
	})
}

// The job that tells is left behind with the old place, or replaced by the one
// of a move back: a move that could not record what it tells does not go on.
func TestAMoveThatCannotRecordThatTheAttachmentsWereMovedOutStops(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := movedOut(t, st, nil)
		if strings.HasSuffix(t.Name(), "postgres") {
			e.exec(`ALTER TABLE remotes ADD CONSTRAINT refused CHECK (used <> 2)`)
		} else {
			e.exec(`CREATE TRIGGER refused BEFORE UPDATE ON remotes WHEN NEW.used = 2 BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		}
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, started, err := e.m.StartMoveBack(ctx, h, e.user.ID, "")
		h.Release()
		if err == nil || started {
			t.Errorf("a move back started: %v %v", started, err)
		}
		was := mustRemote(t, st, e.in.ID).URL
		j := e.start(ModeTenant)
		if got := jobEnded(t, st, j.ID); got.State == store.JobDone {
			t.Errorf("the move is done")
		}
		if now := mustRemote(t, st, e.in.ID).URL; now != was {
			t.Errorf("the space follows %s", now)
		}
		row, err := store.GetRemote(ctx, st.Q(), e.in.ID, store.RoleAssets)
		if err != nil || row.JobID == "" {
			t.Errorf("the job is forgotten: %+v %v", row, err)
		}
		e.readsAll(map[string]string{e.asset: "PNG", e.old(): "OLD"})
	})
}

// While the attachments are copied for the last time, what is uploaded goes into
// the space.
func TestAnUploadDuringAMoveToAnotherPlaceIsNotLeftBehind(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *resumeEnv
		var rel string
		e = movedOut(t, st, func(_ context.Context, id, step string) error {
			if step != "before-switch" || rel != "" {
				return nil
			}
			h, err := e.m.Open(ctx, e.user, id)
			if err != nil {
				return err
			}
			defer h.Release()
			as, err := h.Space.PutAsset(space.Author{}, e.page(), "during.txt", []byte("DURING"))
			rel = as.Rel
			return err
		})
		j := e.start(ModeTenant)
		if got := jobEnded(t, st, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if rel == "" {
			t.Fatal("nothing was uploaded")
		}
		e.readsAll(map[string]string{rel: "DURING", e.asset: "PNG", e.old(): "OLD"})
		// It is in the new repository of the space, so the clone may go.
		if !hasFile(t, e.f.BareDir(repoOf(mustRemote(t, st, e.in.ID).URL)), rel) {
			t.Fatalf("%s is not in the new repository", rel)
		}
		if err := e.m.Evict(ctx, e.in.ID, EvictOptions{AdminRequest: true}); err != nil {
			t.Fatal(err)
		}
		e.readsAll(map[string]string{rel: "DURING", e.asset: "PNG", e.old(): "OLD"})
	})
}

// repoOf is owner/name of a repository's address.
func repoOf(url string) string {
	parts := strings.Split(strings.TrimSuffix(url, ".git"), "/")
	return strings.Join(parts[len(parts)-2:], "/")
}

// The same for a space that never moved its attachments, whose .gitignore has
// such files.
func TestACloneWithAnIgnoredAttachmentIsNotEvicted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.uploadBeforeMove()
		push(t, a.remote, ".gitignore", "*.txt\n")
		if err := a.h.Space.Pull(ctx, true); err != nil {
			t.Fatal(err)
		}
		a.h.Release()
		root := a.root(a.in.ID)
		p := leave(t, root)
		a.idle(400 * 24 * time.Hour)
		mustBusy(t, a.m.Evict(ctx, a.in.ID, EvictOptions{}), root, "assets/")
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		// Half of an upload that a stop cut short is not a file of the space.
		if err := os.WriteFile(filepath.Join(filepath.Dir(p), "."+strings.TrimPrefix(gitstore.TempMark, ".")+"0123abcd"), []byte("HAL"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.m.Evict(ctx, a.in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
	})
}
