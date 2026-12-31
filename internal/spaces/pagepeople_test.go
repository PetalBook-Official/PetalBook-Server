package spaces

import (
	"context"
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// as runs fn with the space opened as its owner.
func (f *shareFx) as(fn func(h *Handle)) {
	f.t.Helper()
	h, err := f.m.Open(ctx, f.owner, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	fn(h)
}

func (f *shareFx) addTo(id string, edit bool, who ...PageAdd) PageAdded {
	f.t.Helper()
	var out PageAdded
	f.as(func(h *Handle) {
		var err error
		if out, err = f.m.AddPagePeople(ctx, f.owner.ID, h, id, "Plan", who, edit, func(settings.PageRule, int) error { return nil }); err != nil {
			f.t.Fatal(err)
		}
	})
	return out
}

func (f *shareFx) edits(u store.User, id string) bool {
	f.t.Helper()
	g, err := f.m.PageAccess(ctx, reads(u), "", f.space, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		f.t.Fatal(err)
	}
	return g.Edit
}

// A name that a move to another organisation takes off a page gives nothing after it, also when the page is
// shared with somebody else then.
func TestAMoveEndsTheRightsByName(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		boss := personIn(t, st, "U-boss", "boss", orgB, "admin")
		dual := personIn(t, st, "U-dual", "dual", orgB, "member")
		otto := addUser(t, st, "U-otto", "otto")
		id := f.newPage("Plan")
		f.addTo(id, true, PageAdd{ID: otto.ID}, PageAdd{ID: dual.ID})
		if !f.edits(otto, id) || !f.edits(dual, id) {
			t.Fatal("no edit before")
		}
		if _, err := f.m.MoveToTenant(ctx, TenantMove{SpaceID: f.space, From: orgA, To: orgB, Owner: boss.ID}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.PageAccess(ctx, reads(otto), "", f.space, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("somebody whose name is gone still comes in: %v", err)
		}
		if !f.edits(dual, id) {
			t.Fatal("one of the new organisation lost the page")
		}
	})
}

// A page that comes back after its deletion is for members, whoever it is shared with then.
func TestAPageThatComesBackHasNoOldNames(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		otto, nina := addUser(t, st, "U-otto", "otto"), addUser(t, st, "U-nina", "nina")
		for name, end := range map[string]func(id string){
			"deleted": func(id string) {
				sp, release, err := f.m.Acquire(ctx, f.space)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				if err := f.m.PagesGone(ctx, f.space, sp, []string{id}); err != nil {
					t.Fatal(err)
				}
			},
			"swept": func(id string) {
				_, _, _, _ = f.m.SharedPage(ctx, PageGrounds{st: store.PageStanding{Kept: true}}, f.space, id) // notes that it is missing
				f.goneSince(31)
				f.sweep()
			},
		} {
			for next, share := range map[string]func(id string){
				"a name": func(id string) { f.addTo(id, false, PageAdd{ID: nina.ID}) },
				"a link": func(id string) { f.openPage(id, settings.StepSignedIn) },
			} {
				id := f.newPage("Plan")
				f.addTo(id, true, PageAdd{ID: otto.ID})
				if !f.edits(otto, id) {
					t.Fatal("no edit before")
				}
				back := f.hide(id)
				end(id)
				back()
				share(id)
				if _, err := f.m.PageAccess(ctx, reads(otto), "", f.space, id); !errors.Is(err, ErrNotFound) {
					t.Errorf("%s, then %s: %v", name, next, err)
				}
				f.hide(id)
			}
		}
	})
}

// An invitation that is taken back or lowered while it is accepted: one of the two came first, and the
// answers and the page say the same.
func TestAnInvitationChangedWhileItIsAccepted(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		vera := addUser(t, st, "U-vera", "vera")
		if err := st.Tx(ctx, func(q store.Q) error { return store.SetEmail(ctx, q, vera.ID, "vera@example.test", true, "mail") }); err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string]func(h *Handle, page, id string) (bool, error){
			"taken back": func(h *Handle, page, id string) (bool, error) {
				_, did, err := f.m.DropPageInvite(ctx, h, page, id)
				return did, err
			},
			"lowered": func(h *Handle, page, id string) (bool, error) { return f.m.SetPageInvite(ctx, h, page, id, false) },
		} {
			id := f.newPage("Plan")
			inv := f.addTo(id, true, PageAdd{Email: "vera@example.test", Key: "vera@example.test"}).Fresh[0]
			f.as(func(h *Handle) {
				var did bool
				done := make(chan error, 1)
				f.m.testHook = func(point string) {
					if point != "invite.read" {
						return
					}
					go func() {
						var err error
						did, err = change(h, id, inv.ID)
						done <- err
					}()
					select { // it waits for the acceptance, or is over before it goes on
					case err := <-done:
						done <- err
					case <-time.After(300 * time.Millisecond):
					}
				}
				_, err := f.m.AcceptPageInvite(ctx, vera.ID, f.space, id)
				f.m.testHook = nil
				if err != nil && !errors.Is(err, ErrNotFound) {
					t.Fatal(name, err)
				}
				if err := <-done; err != nil && !errors.Is(err, ErrNotFound) {
					t.Fatal(name, err)
				}
				if _, edit, err := store.GetPageShare(context.Background(), st.Q(), f.space, id, vera.ID); err != nil || did && edit {
					t.Errorf("%s: the change was answered as done, and the person edits (%v)", name, err)
				}
			})
		}
	})
}
