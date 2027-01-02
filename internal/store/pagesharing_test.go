package store_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func rowsOf(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Q().QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sharePage(t *testing.T, st *store.Store, space, page, link string, now time.Time) {
	t.Helper()
	if err := store.SetPageOpenTo(ctx, st.Q(), space, page, "Title "+page, store.OpenToAnyone, false, now); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertShareLink(ctx, st.Q(), store.ShareLink{ID: link, SpaceID: space, PageID: page, KeyHash: "h" + link, KeySealed: "s" + link}, now); err != nil {
		t.Fatal(err)
	}
}

func note(t *testing.T, st *store.Store, space, page, user, link string, now time.Time) bool {
	t.Helper()
	ok, err := store.NoteOpener(ctx, st.Q(), space, page, user, link, "", now)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestPageSharingRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		for _, u := range []string{"A", "B", "C"} {
			mkUser(t, st, u, "user"+u, "member")
		}
		mkSpace(t, st, "S1", "S1")
		mkSpace(t, st, "S2", "S2")
		t0 := time.UnixMilli(1_700_000_000_000)

		if _, err := store.GetPageStanding(ctx, q, "NONE", "P1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a space that is not there: %v", err)
		}
		if ps, err := store.GetPageStanding(ctx, q, "S1", "P1"); err != nil || ps.OpenTo != "" || ps.LinkID != "" || ps.TenantID == "" {
			t.Fatalf("a page nobody shared: %+v %v", ps, err)
		}
		sharePage(t, st, "S1", "P1", "L1", t0)
		ps, err := store.GetPageStanding(ctx, q, "S1", "P1")
		if err != nil || ps.OpenTo != "anyone" || ps.LinkID != "L1" || ps.KeyHash != "hL1" || ps.Ends != 0 || ps.Title != "Title P1" || ps.TakenDown {
			t.Fatalf("%+v %v", ps, err)
		}
		// A page has one link.
		if err := store.InsertShareLink(ctx, q, store.ShareLink{ID: "L9", SpaceID: "S1", PageID: "P1", KeyHash: "x", KeySealed: "x"}, t0); err == nil {
			t.Fatal("a second link was stored")
		}
		if err := store.SetLinkEnds(ctx, q, "L1", 42); err != nil {
			t.Fatal(err)
		}
		if ps, _ = store.GetPageStanding(ctx, q, "S1", "P1"); ps.Ends != 42 {
			t.Fatalf("%+v", ps)
		}
		if err := store.SetLinkEnds(ctx, q, "L1", 0); err != nil {
			t.Fatal(err)
		}

		// Who opened it, the last first; a block holds for a later link too.
		note(t, st, "S1", "P1", "A", "L1", t0)
		note(t, st, "S1", "P1", "B", "L1", t0.Add(time.Second))
		note(t, st, "S1", "P1", "C", "L1", t0.Add(time.Second))
		var got []string
		at, user := int64(0), ""
		for {
			l, err := store.ListOpeners(ctx, q, "S1", "P1", "L1", "", at, user, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(l) == 0 {
				break
			}
			got = append(got, l[0].Username)
			at, user = l[0].Opened, l[0].UserID
		}
		if fmt.Sprint(got) != "[userC userB userA]" {
			t.Fatal(got)
		}
		if n, err := store.CountOpeners(ctx, q, "S1", "P1", "L1", "", 2); err != nil || n != 2 {
			t.Fatal(n, err)
		}
		if ch, err := store.BlockOpener(ctx, q, "S1", "P1", "B", true); err != nil || !ch {
			t.Fatal(ch, err)
		}
		if ch, err := store.BlockOpener(ctx, q, "S1", "P1", "B", true); err != nil || ch {
			t.Fatal(ch, err)
		}
		if _, err := store.BlockOpener(ctx, q, "S1", "P1", "NOBODY", true); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		if note(t, st, "S1", "P1", "B", "L2", t0) {
			t.Fatal("a blocked person was noted")
		}
		if err := store.DropOpener(ctx, q, "S1", "P1", "B"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("a block was forgotten")
		}
		if l, err := store.ListSharedWith(ctx, q, "B", 0, "", "", 9); err != nil || len(l) != 0 {
			t.Fatal(l, err)
		}
		if l, err := store.ListSharedWith(ctx, q, "A", 0, "", "", 9); err != nil || len(l) != 1 || l[0].Title != "Title P1" {
			t.Fatal(l, err)
		}
		// Ending the sharing keeps the block and nothing else, once swept.
		if err := store.EndPageSharing(ctx, q, "S1", "P1", t0); err != nil {
			t.Fatal(err)
		}
		if l, err := store.ListSharedWith(ctx, q, "A", 0, "", "", 9); err != nil || len(l) != 0 {
			t.Fatal(l, err)
		}
		if err := store.SweepPageSharing(ctx, q, t0); err != nil {
			t.Fatal(err)
		}
		if n := rowsOf(t, st, `SELECT COUNT(*) FROM page_openers`); n != 1 {
			t.Fatal(n)
		}
		if link, blocked, err := store.GetOpener(ctx, q, "S1", "P1", "B"); err != nil || !blocked || link != "L1" {
			t.Fatal(link, blocked, err)
		}
		if _, err := store.BlockOpener(ctx, q, "S1", "P1", "B", false); err != nil {
			t.Fatal(err)
		}
		if err := store.SweepPageSharing(ctx, q, t0); err != nil {
			t.Fatal(err)
		}
		if n := rowsOf(t, st, `SELECT COUNT(*) FROM page_sharing`); n != 0 {
			t.Fatal("a row that says nothing stays")
		}

		// A page that is missing: its sharing goes once it was for long enough, unless it is back.
		sharePage(t, st, "S1", "P2", "L2", t0)
		gone := func(want int) {
			t.Helper()
			if l, err := store.GonePages(ctx, q); err != nil || len(l) != want {
				t.Fatal(l, err)
			}
		}
		gone(0)
		if err := store.NotePage(ctx, q, "S1", "P2", "", true, t0); err != nil {
			t.Fatal(err)
		}
		gone(1)
		if s, err := store.GetPageStanding(ctx, q, "S1", "P2"); err != nil || !s.Kept || !s.Gone {
			t.Fatal(s, err)
		}
		if err := store.EndGonePage(ctx, q, "S1", "P2", t0); err != nil || rowsOf(t, st, `SELECT COUNT(*) FROM share_links`) != 1 {
			t.Fatal(err)
		}
		if err := store.PageIsBack(ctx, q, "S1", "P2"); err != nil {
			t.Fatal(err)
		}
		gone(0)
		if err := store.EndGonePage(ctx, q, "S1", "P2", t0.Add(time.Hour)); err != nil || rowsOf(t, st, `SELECT COUNT(*) FROM share_links`) != 1 {
			t.Fatal(err)
		}
		if err := store.NotePage(ctx, q, "S1", "P2", "", true, t0); err != nil {
			t.Fatal(err)
		}
		if err := store.EndGonePage(ctx, q, "S1", "P2", t0.Add(time.Hour)); err != nil || rowsOf(t, st, `SELECT COUNT(*) FROM share_links`)+rowsOf(t, st, `SELECT COUNT(*) FROM page_sharing`) != 0 {
			t.Fatal(err)
		}

		// The mark that keeps a space on the server is written once a day.
		sharePage(t, st, "S1", "P3", "L3", t0)
		if has, err := store.HasOpenedPages(ctx, q, "S1", t0.Add(-time.Hour)); err != nil || has {
			t.Fatal("never opened", has, err)
		}
		if err := store.UseLink(ctx, q, "L3", t0); err != nil {
			t.Fatal(err)
		}
		if err := store.UseLink(ctx, q, "L3", t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n := rowsOf(t, st, `SELECT used FROM share_links WHERE id = 'L3'`); int64(n) != t0.UnixMilli() {
			t.Fatal(n)
		}
		if has, _ := store.HasOpenedPages(ctx, q, "S1", t0.Add(-time.Hour)); !has {
			t.Fatal("opened")
		}
		if has, _ := store.HasOpenedPages(ctx, q, "S2", t0.Add(-time.Hour)); has {
			t.Fatal("another space")
		}
		if ids, err := store.SharedAmong(ctx, q, "S1", []string{"P1", "P2", "P3", "P4"}); err != nil || fmt.Sprint(ids) != "[P3]" {
			t.Fatal(ids, err)
		}
	})
}
