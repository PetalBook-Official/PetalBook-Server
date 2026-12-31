package spaces

import (
	"context"
	"errors"
	"sync"
	"testing"

	"petalbook.app/core/engine/gitstore"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Another space stores its row and lets its claim go between the two looks of a
// claim: one of the looks still sees it.
func TestAClaimSeesARepositoryThatIsJustBeingTaken(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		a, ha := f.space("A")
		ha.Release()
		b, hb := f.space("B")
		hb.Release()
		row := store.Remote{SpaceID: a.ID, URL: "https://example.com/r.git", Branch: "main", CredType: CredToken, State: store.RemoteOK, Updated: f.clk.Now()}
		if err := f.m.reserveRepo(a.ID, row.URL); err != nil {
			t.Fatal(err)
		}
		f.m.testHook = func(point string) {
			if point != "repo-looked" {
				return
			}
			f.m.testHook = nil
			if err := store.PutRemote(ctx, st.Q(), row); err != nil {
				t.Error(err)
			}
			f.m.releaseRepos(a.ID)
		}
		row2 := row
		row2.SpaceID = b.ID
		var used *RepoInUseError
		if err := f.m.claimRow(ctx, row2); !errors.As(err, &used) {
			t.Fatalf("%v", err)
		}
	})
}

// A repository a space is being made from is nobody else's meanwhile.
func TestTwoSpacesCannotBeMadeFromOneRepositoryAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *ghEnv
		var second error
		var asked bool
		e = newGHEnv(t, st, func(o *Options) {
			o.SyncHook = func(step string) {
				if step == "connected" && !asked {
					asked = true
					_, second = e.create("B", "kazuhahub", "shared", false)
				}
			}
		})
		e.f.AddRepo("kazuhahub", "shared", true)
		if _, err := e.create("A", "kazuhahub", "shared", false); err != nil {
			t.Fatal(err)
		}
		var used *RepoInUseError
		if !asked || !errors.As(second, &used) || e.rows() != 1 {
			t.Fatalf("%v %v %d rows", asked, second, e.rows())
		}
	})
}

// The space's remote is read again once the lock is there: one that went away
// while the platform was asked takes no attachment repository.
func TestAnAttachmentRepositoryGoesByTheRemoteAsItIsUnderTheLock(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		req := fileTokenReq(a.aRemote)
		remote, err := gitstore.ParseURL(req.URL, a.m.hostPolicy())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.m.Disconnect(ctx, a.h); err != nil {
			t.Fatal(err)
		}
		var required *RequiredError
		if _, err := a.m.connectAssetsWith(ctx, a.h, req, remote, nil, false); !errors.As(err, &required) {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a row was stored: %v", err)
		}
	})
}

// What reaches the old remote with a page is in the new place with it.
func TestAPageAndItsAttachmentThatArriveDuringAMoveStayTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *resumeEnv
		var once sync.Once
		e = newResumeEnv(t, st, true, func(_ context.Context, _, step string) error {
			if step == "before-switch" {
				once.Do(func() {
					push(e.t, e.f.BareDir("kazuhahub/own-assets"), "Late.txt", "late\n")
					e.theirs()
				})
			}
			return nil
		})
		e.runOn()
		j := e.start(ModeTenant)
		got := jobEnded(t, e.m, j.ID)
		if got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if e.has(e.m, "Theirs") && !hasFile(t, e.f.BareDir("kazuhahub/notes-assets"), "Late.txt") {
			t.Fatal("the page arrived and its attachment did not")
		}
	})
}
