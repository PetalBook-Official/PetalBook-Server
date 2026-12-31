package spaces

// What was saved when the server was killed: the directory as it was at that
// moment, with nothing of what an orderly stop still does.

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// killedAt keeps the data directory as it is now, and returns what puts it back
// once the manager is closed.
func killedAt(t *testing.T, dir string) (back func()) {
	t.Helper()
	kept := dir + "-killed"
	if err := os.CopyFS(kept, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := errors.Join(os.RemoveAll(dir), os.Rename(kept, dir)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWhatIsSavedDuringAMoveToTheServerOutlivesAKill(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *resumeEnv
		var back func()
		late := make(chan error, 1)
		reached := make(chan struct{})
		var on atomic.Bool
		on.Store(true)
		e = newResumeEnv(t, st, true, func(c context.Context, id, step string) error {
			if step != "attachments-back" || !on.CompareAndSwap(true, false) {
				return nil
			}
			h, err := e.m.Open(ctx, e.user, id)
			if err != nil {
				t.Error(err)
				return err
			}
			p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "During"}}})
			if err != nil {
				t.Error(err)
				return err
			}
			// Attachments wait at the switch, so one added now is not said to be saved.
			go func() {
				_, err := h.Space.PutAsset(space.Author{}, p.ID, "late.png", []byte("LATE"))
				late <- err
			}()
			select {
			case err := <-late:
				t.Errorf("an attachment did not wait for the switch: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			back = killedAt(t, e.dir)
			h.Release()
			close(reached)
			<-c.Done()
			return ErrMoveCrash
		})
		j := e.start(ModeServer)
		<-reached
		if err := e.m.Close(); err != nil {
			t.Fatal(err)
		}
		back()
		m := e.again()
		if got := jobEnded(t, m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		e.pages++
		e.whole(m)
		h, err := m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if got := titles(t, h.Space); !slices.Contains(got, "During") {
			t.Fatalf("the page that was saved is lost: %v", got)
		}
	})
}

// Between the engine's disconnection and the record of it the space is local
// and its row is not: a start in between keeps what was saved, and goes on with
// the remote the row names.
func TestWhatIsSavedWhileASpaceIsDisconnectedOutlivesAKill(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		old := bare(t)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(old)); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, h.Space, "Before")
		if err := h.Space.Disconnect(); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, h.Space, "During")
		back := killedAt(t, f.dir)
		h.Release()
		f.m.Close()
		back()
		f.reopen(nil)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if err := h.Space.Pull(ctx, true); err != nil {
			t.Fatal(err)
		}
		if got := titles(t, h.Space); !slices.Contains(got, "During") || !slices.Contains(got, "Before") {
			t.Fatalf("a page that was saved is lost: %v", got)
		}
		if got := files(t, old); !slices.Contains(got, "During.md") {
			t.Fatalf("the remote it follows did not get the page: %v", got)
		}
	})
}

// A run after a kill in the switch knows of the space's head only what the old
// remote was last recorded to have, and finds more in the new repository.
func TestASwitchCutByAKillKnowsItsOwnCommits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		reached := make(chan struct{})
		var armed atomic.Bool
		var h *Handle
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(c context.Context, _, step string) error {
				if step == "connect:switched" && armed.CompareAndSwap(true, false) {
					close(reached)
					<-c.Done()
					return ErrMoveCrash
				}
				return nil
			}
		})
		var in Info
		in, h = f.space("Notes")
		old, next := bare(t), bare(t)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(old)); err != nil {
			t.Fatal(err)
		}
		recorded := runGit(t, old, "rev-parse", "main")
		mustWrite(t, h.Space, "Before")
		armed.Store(true)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		<-reached
		h.Release()
		f.m.Close()
		if _, err := st.Q().Exec(ctx, `UPDATE remotes SET last_good = ? WHERE space_id = ?`, recorded, in.ID); err != nil {
			t.Fatal(err)
		}
		// Away, so that no pull puts the record right before the run looks.
		if err := os.Rename(old, old+"-away"); err != nil {
			t.Fatal(err)
		}
		f.reopen(nil)
		if j := f.connectJob(in.ID, ended); j.State != store.JobDone {
			t.Fatalf("%s %q %q", j.State, failCode(j), j.Error)
		}
		followsURL(t, f, in.ID, next)
	})
}
