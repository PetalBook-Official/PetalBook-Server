package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func guestText(t *testing.T, st *store.Store, space, page, guest, prev, body string, at time.Time) *store.GuestDraft {
	t.Helper()
	d, err := store.PutGuestDraft(ctx, st.Q(), store.GuestDraft{SpaceID: space, PageID: page, GuestID: guest, LinkID: "L1", BaseRev: "r1", Body: body, Updated: at}, prev, 30*time.Second, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestGuestTextsAreNeverReplacedUnseen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkSpace(t, st, "S1", "S1")
		t0 := time.UnixMilli(1_700_000_000_000)
		a := guestText(t, st, "S1", "P1", "G1", "", "one", t0)
		if !a.Due.Equal(t0.Add(30*time.Second)) || a.Version == "" || !a.Held.IsZero() {
			t.Fatalf("%+v", a)
		}
		for _, prev := range []string{"", "another"} {
			_, err := store.PutGuestDraft(ctx, q, store.GuestDraft{SpaceID: "S1", PageID: "P1", GuestID: "G1", LinkID: "L1", BaseRev: "r1", Body: "two", Updated: t0}, prev, time.Second, time.Second)
			var c *store.GuestDraftConflict
			if !errors.As(err, &c) || c.Current == nil || c.Current.Body != "one" {
				t.Fatalf("prev %q: %v", prev, err)
			}
		}
		// Typing on puts it off, but not past the end.
		b := guestText(t, st, "S1", "P1", "G1", a.Version, "two", t0.Add(20*time.Second))
		if !b.Due.Equal(t0.Add(50*time.Second)) || b.Version == a.Version {
			t.Fatalf("%+v", b)
		}
		c := guestText(t, st, "S1", "P1", "G1", b.Version, "three", t0.Add(119*time.Second))
		if !c.Due.Equal(t0.Add(2 * time.Minute)) {
			t.Fatalf("due %v", c.Due.Sub(t0))
		}
		// What was read before is not what is held or deleted.
		if ok, err := store.HoldGuestDraft(ctx, q, *b, store.GuestHeldConflict, t0); ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := store.DeleteGuestDraft(ctx, q, "S1", "P1", "G1", b.Version); ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := store.DeleteHeldGuestDraft(ctx, q, "S1", "P1", "G1", c.Version); ok || err != nil {
			t.Fatal("a text that is not held was deleted as one", err)
		}
		if ok, err := store.HoldGuestDraft(ctx, q, *c, store.GuestHeldConflict, t0.Add(3*time.Minute)); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := store.DeleteHeldGuestDraft(ctx, q, "S1", "P1", "G1", b.Version); ok || err != nil {
			t.Fatal("another text than the one that was seen was deleted", err)
		}
		if w, err := store.WaitingGuestDrafts(ctx, q, 10); err != nil || len(w) != 0 {
			t.Fatalf("a held text waits to be written: %v %v", w, err)
		}
		held, err := store.HeldGuestDrafts(ctx, q, "S1", "P1", 10)
		if err != nil || len(held) != 1 || held[0].Body != "three" || held[0].Why != store.GuestHeldConflict {
			t.Fatalf("%+v %v", held, err)
		}
		// Its own guest takes it up again: it waits as a new one does.
		at := t0.Add(time.Hour)
		if d := guestText(t, st, "S1", "P1", "G1", c.Version, "four", at); !d.Held.IsZero() || d.Why != "" || !d.Due.Equal(at.Add(30*time.Second)) {
			t.Fatalf("%+v", d)
		}
	})
}

func TestGuestRoomCountsEachOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkSpace(t, st, "S1", "S1")
		mkSpace(t, st, "S2", "S2")
		t0 := time.UnixMilli(1_700_000_000_000)
		if r, err := store.GetGuestRoom(ctx, q, "S1", "P1"); err != nil || r != (store.GuestRoom{PageBytesMax: store.GuestPageBytes}) {
			t.Fatalf("%+v %v", r, err)
		}
		for _, p := range [][3]string{{"S1", "P1", "G1"}, {"S1", "P1", "G2"}, {"S1", "P2", "G3"}, {"S2", "P1", "G4"}} {
			if ok, err := store.HoldGuestDraft(ctx, q, *guestText(t, st, p[0], p[1], p[2], "", "wörd", t0), store.GuestHeldAccess, t0); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		guestText(t, st, "S1", "P1", "G5", "", "x", t0)
		guestText(t, st, "S2", "P9", "G6", "", "x", t0)
		if err := store.NoteGuestWrite(ctx, q, "S1", "P1", "r0", 100, t0); err != nil {
			t.Fatal(err)
		}
		r, err := store.GetGuestRoom(ctx, q, "S1", "P1")
		want := store.GuestRoom{Waiting: 2, Held: 4, HeldInSpace: 3, HeldOfPage: 2, HeldBytes: 20, PageWaiting: 1, SpaceWaiting: 1, PageBytes: 100, PageBytesMax: store.GuestPageBytes}
		if err != nil || r != want {
			t.Fatalf("%+v %v", r, err)
		}
		pages, err := store.HeldGuestPages(ctx, q, "S1", 10)
		if err != nil || len(pages) != 2 || pages[0].PageID != "P1" || pages[0].Count != 2 || pages[0].Bytes != 10 {
			t.Fatalf("%+v %v", pages, err)
		}
		spaces, err := store.HeldGuestSpaces(ctx, q, 10)
		if err != nil || len(spaces) != 2 || spaces[0].SpaceID != "S1" || spaces[0].Count != 3 || spaces[0].MostOfPage != 2 || spaces[0].Bytes != 15 {
			t.Fatalf("%+v %v", spaces, err)
		}
		// A page that guests wrote as much into as they may is listed without a held text too.
		for _, p := range []string{"P2", "P7"} {
			if err := store.NoteGuestWrite(ctx, q, "S1", p, "r0", store.GuestPageBytes, t0); err != nil {
				t.Fatal(err)
			}
		}
		pages, err = store.HeldGuestPages(ctx, q, "S1", 10)
		if err != nil || len(pages) != 3 || pages[0].Written || !pages[1].Written || pages[1].Count != 1 || pages[2].PageID != "P7" || !pages[2].Written || pages[2].Count != 0 || !pages[2].Oldest.IsZero() {
			t.Fatalf("%+v %v", pages, err)
		}
		// Clearing a space takes the held ones that were there, and nothing that waits.
		if n, err := store.DeleteHeldGuestTexts(ctx, q, "S1", t0.Add(-time.Second)); n != 0 || err != nil {
			t.Fatal(n, err)
		}
		if n, err := store.DeleteHeldGuestTexts(ctx, q, "S1", t0); n != 3 || err != nil {
			t.Fatal(n, err)
		}
		if r, _ := store.GetGuestRoom(ctx, q, "S1", "P1"); r.Waiting != 2 || r.Held != 1 {
			t.Fatalf("%+v", r)
		}
	})
}

func TestTheMarkOfAPageStaysUntilSomebodySawIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkSpace(t, st, "S1", "S1")
		t0 := time.UnixMilli(1_700_000_000_000)
		for i, before := range []string{"r1", "r2"} {
			if err := store.NoteGuestWrite(ctx, q, "S1", "P1", before, 10, t0.Add(time.Duration(i)*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		m, err := store.GetGuestMark(ctx, q, "S1", "P1")
		if err != nil || m.Before != "r1" || !m.Since.Equal(t0) || !m.Last.Equal(t0.Add(time.Minute)) {
			t.Fatalf("%+v %v", m, err)
		}
		if err := store.NoteGuestWrite(ctx, q, "S1", "P1", "r3", 10, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.ClearGuestMark(ctx, q, "S1", "P1", m); ok || err != nil {
			t.Fatal("the mark went with a change nobody saw", err)
		}
		m, _ = store.GetGuestMark(ctx, q, "S1", "P1")
		if ok, err := store.ClearGuestMark(ctx, q, "S1", "P1", m); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if m, _ = store.GetGuestMark(ctx, q, "S1", "P1"); m.Before != "" {
			t.Fatalf("%+v", m)
		}
		// The next change begins a new mark, and what was written still counts.
		if err := store.NoteGuestWrite(ctx, q, "S1", "P1", "r9", 10, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if m, _ = store.GetGuestMark(ctx, q, "S1", "P1"); m.Before != "r9" || !m.Since.Equal(t0.Add(2*time.Hour)) {
			t.Fatalf("%+v", m)
		}
		if err := store.AllowMoreGuests(ctx, q, "S1", "P1"); err != nil {
			t.Fatal(err)
		}
		if r, _ := store.GetGuestRoom(ctx, q, "S1", "P1"); r.PageBytes != 40 || r.PageBytesMax != 40+store.GuestPageBytes {
			t.Fatalf("%+v", r)
		}
	})
}

func TestTheLogOfGuests(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkSpace(t, st, "S1", "S1")
		t0 := time.UnixMilli(1_700_000_000_000)
		log := func(tenant, guest, rev string, join bool, at time.Time) bool {
			t.Helper()
			added, err := store.LogGuest(ctx, q, store.GuestLogRow{TenantID: tenant, SpaceID: "S1", PageID: "P1", LinkID: "L1", GuestID: guest, Rev: rev, Bytes: 5, IP: "192.0.2.1"}, join, at)
			if err != nil {
				t.Fatal(err)
			}
			return added
		}
		log("T1", "G1", "", false, t0)
		log("T2", "G2", "", false, t0.Add(time.Second))
		log("T1", "G1", "r1", false, t0.Add(2*time.Second))
		if log("T1", "G1", "r2", true, t0.Add(3*time.Second)) {
			t.Error("a full log grew by a text of a guest who is in it")
		}
		if !log("T1", "G3", "r3", true, t0.Add(4*time.Second)) {
			t.Error("a text was left out of a full log")
		}
		if n, err := store.CountGuestLog(ctx, q); n != 4 || err != nil {
			t.Fatal(n, err)
		}
		all, err := store.ListGuestLog(ctx, q, store.AllTenants(), "", 10)
		if err != nil || len(all) != 4 || all[0].GuestID != "G3" || all[1].Rev != "r2" || all[1].Bytes != 10 || !all[3].At().Equal(t0) {
			t.Fatalf("%+v %v", all, err)
		}
		one, err := store.ListGuestLog(ctx, q, store.InTenant("T1"), all[0].ID, 10)
		if err != nil || len(one) != 2 || one[0].TenantID != "T1" || one[1].TenantID != "T1" {
			t.Fatalf("%+v %v", one, err)
		}

		// The sweep: the log by its days, held texts by theirs, and never one that waits.
		old, now := t0, t0.Add(store.GuestHeldKeep+time.Hour)
		for g, at := range map[string]time.Time{"OLD": old, "NEW": now.Add(-time.Hour)} {
			if ok, err := store.HoldGuestDraft(ctx, q, *guestText(t, st, "S1", "P1", g, "", "x", at), store.GuestHeldConflict, at); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		guestText(t, st, "S1", "P1", "WAITS", "", "x", old)
		if err := store.SweepGuests(ctx, q, t0.Add(2*time.Second), now); err != nil {
			t.Fatal(err)
		}
		if n, _ := store.CountGuestLog(ctx, q); n != 2 {
			t.Errorf("%d rows of the log are left", n)
		}
		for g, want := range map[string]bool{"OLD": false, "NEW": true, "WAITS": true} {
			if _, err := store.GetGuestDraft(ctx, q, "S1", "P1", g); (err == nil) != want {
				t.Errorf("%s: %v", g, err)
			}
		}

		// The log goes with the organisation, and outlives the space.
		if _, err := q.Exec(ctx, `DELETE FROM spaces WHERE id = 'S1'`); err != nil {
			t.Fatal(err)
		}
		if n, _ := store.CountGuestLog(ctx, q); n != 2 {
			t.Errorf("the log went with the space: %d", n)
		}
		if _, err := store.GetGuestDraft(ctx, q, "S1", "P1", "NEW"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a text outlives its space: %v", err)
		}
	})
}

func TestTheLogOfGuestsGoesWithTheOrganisation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		for _, id := range []string{"T000000007", "T000000008"} {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: "t" + id[9:], Name: id, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.LogGuest(ctx, st.Q(), store.GuestLogRow{TenantID: id, SpaceID: "S", PageID: "P", LinkID: "L", GuestID: "G"}, false, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.DeleteTenant(ctx, "T000000007"); err != nil {
			t.Fatal(err)
		}
		left, err := store.ListGuestLog(ctx, st.Q(), store.AllTenants(), "", 10)
		if err != nil || len(left) != 1 || left[0].TenantID != "T000000008" {
			t.Fatalf("%+v %v", left, err)
		}
	})
}

// Nobody with an account is named in what guests leave, so deleting an account has nothing to delete there.
func TestGuestTablesNameNoAccount(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, table := range []string{"guest_pages", "guest_drafts", "guest_log"} {
			rows, err := st.Q().Query(ctx, `SELECT * FROM `+table+` WHERE 1 = 0`)
			if err != nil {
				t.Fatal(err)
			}
			cols, err := rows.Columns()
			rows.Close()
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cols {
				if c == "user_id" || c == "created_by" || c == "email" {
					t.Errorf("%s has %s: delete it in userdelete.go", table, c)
				}
			}
		}
	})
}
