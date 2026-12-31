package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The people a page is shared with by name, and what each of them has in their list.
func TestPageShareRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		for _, u := range []string{"A", "B", "C"} {
			mkUser(t, st, u, "user"+u, "member")
		}
		mkSpace(t, st, "S1", "S1")
		t0 := time.UnixMilli(1_700_000_000_000)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(store.KeepPage(ctx, q, "S1", "P1", "Plan", t0))
		must(store.PutPageShare(ctx, q, "S1", "P1", "B", false, "A", t0))
		must(store.PutPageShare(ctx, q, "S1", "P1", "C", true, "A", t0.Add(time.Second)))
		l, err := store.ListPageShares(ctx, q, "S1", "P1")
		must(err)
		if len(l) != 2 || l[0].UserID != "C" || !l[0].Edit || l[1].UserID != "B" || l[1].Edit {
			t.Fatalf("%+v", l)
		}
		// Another access keeps the place and the moment.
		must(store.PutPageShare(ctx, q, "S1", "P1", "B", true, "C", t0.Add(time.Hour)))
		if named, edit, err := store.GetPageShare(ctx, q, "S1", "P1", "B"); err != nil || !named || !edit {
			t.Fatal(named, edit, err)
		}
		if l, _ = store.ListPageShares(ctx, q, "S1", "P1"); l[0].UserID != "C" {
			t.Fatalf("%+v", l)
		}
		// A page that was opened by its link too is in the list once, by name, with who shared it.
		sharePage(t, st, "S1", "P1", "L1", t0)
		sharePage(t, st, "S1", "P2", "L2", t0)
		if !note(t, st, "S1", "P1", "B", "L1", t0.Add(time.Minute)) || !note(t, st, "S1", "P2", "B", "L2", t0.Add(time.Minute)) {
			t.Fatal("not noted")
		}
		with, err := store.ListSharedWith(ctx, q, "B", 0, "", "", 10)
		must(err)
		if len(with) != 2 || with[0].PageID != "P2" || with[0].By != "" || with[1].PageID != "P1" || with[1].By == "" {
			t.Fatalf("%+v", with)
		}
		next, err := store.ListSharedWith(ctx, q, "B", with[0].Opened, "S1", "P2", 10)
		must(err)
		if len(next) != 1 || next[0].PageID != "P1" {
			t.Fatalf("the next part: %+v", next)
		}
		must(store.DropPageShare(ctx, q, "S1", "P1", "C"))
		if err := store.DropPageShare(ctx, q, "S1", "P1", "C"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

// An address waits until it is accepted by an account that holds it verified, declined, or ended.
func TestPageInviteRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkUser(t, st, "A", "alice", "member")
		mkUser(t, st, "B", "bob", "member")
		mkSpace(t, st, "S1", "S1")
		t0 := time.UnixMilli(1_700_000_000_000)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(store.KeepPage(ctx, q, "S1", "P1", "Plan", t0))
		sam := store.ShareInvite{ID: "I1", SpaceID: "S1", PageID: "P1", Email: "Sam@Example.test", EmailKey: "sam@example.test", By: "A"}
		if _, fresh, changed, err := store.PutPageInvite(ctx, q, sam, t0); err != nil || !fresh || changed {
			t.Fatal(fresh, err)
		}
		again := sam
		again.ID, again.Edit = "I2", true
		if got, fresh, changed, err := store.PutPageInvite(ctx, q, again, t0.Add(time.Hour)); err != nil || fresh || !changed || got.ID != "I1" || !got.Edit {
			t.Fatalf("%+v %v %v", got, fresh, err)
		}
		if n, err := store.CountPagePeople(ctx, q, "S1", "P1", t0); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		// Mails: not twice in a moment.
		for i, want := range []bool{true, false} {
			if ok, err := store.SendPageInvite(ctx, q, "I1", t0.Add(time.Duration(i)*time.Second)); err != nil || ok != want {
				t.Fatal(i, ok, err)
			}
		}
		// Only for the one who holds the address, verified.
		if _, err := store.InviteFor(ctx, q, "S1", "P1", "B", t0); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		if _, err := store.AddEmail(ctx, q, "B", "sam@example.test", false, "", false, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InviteFor(ctx, q, "S1", "P1", "B", t0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("an address that is not verified: %v", err)
		}
		must(store.SetEmailRowVerified(ctx, q, "B", "sam@example.test", true, ""))
		if i, err := store.InviteFor(ctx, q, "S1", "P1", "B", t0); err != nil || i.ID != "I1" || i.Email != "Sam@Example.test" {
			t.Fatalf("%+v %v", i, err)
		}
		if l, err := store.InvitesFor(ctx, q, "B", t0, 10); err != nil || len(l) != 1 {
			t.Fatal(l, err)
		}
		if _, err := store.InviteFor(ctx, q, "S1", "P1", "B", t0.Add(store.InviteLifetime+2*time.Hour)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("an ended one: %v", err)
		}
		must(store.DropPageInvite(ctx, q, "S1", "P1", "I1"))
		if err := store.DropPageInvite(ctx, q, "S1", "P1", "I1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}
