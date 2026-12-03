package drafts

import (
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// swept stores a draft of p with body, lets the sweeper apply it, and
// returns the version it had and the page as the file has it now.
func (f *fixture) swept(p *space.Page, body string) (string, *space.Page) {
	f.t.Helper()
	f.put(p, p.Rev, body)
	v := f.versions[p.ID]
	f.clk.t = f.clk.t.Add(time.Hour)
	if res := f.svc.Sweep(ctx); res.Applied != 1 {
		f.t.Fatalf("%+v", res)
	}
	cur, err := f.sp.Get(p.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return v, cur
}

func TestASweptDraftIsReportedAsCommittedToItsWriter(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		p := f.page("T", "one\n")
		meta := page.Meta{{Key: "title", Value: "T"}}
		v, cur := f.swept(p, "two\n")
		want := Committed{Version: v, Rev: cur.Rev, TextRev: cur.Rev}
		check := func(what string, err error) {
			t.Helper()
			var c *Conflict
			if !errors.As(err, &c) || c.Draft != nil || c.Committed == nil || *c.Committed != want {
				t.Fatalf("%s: %v %+v", what, err, c)
			}
		}
		_, err := f.svc.Put(ctx, f.sp, spaces.SingleID, store.LocalUserID, p.ID, v, cur.Rev, meta, "three\n")
		check("put", err)
		_, err = f.svc.Commit(ctx, f.sp, spaces.SingleID, store.LocalUserID, p.ID, v)
		check("commit", err)
		check("delete", f.svc.Delete(ctx, f.sp, spaces.SingleID, p.ID, store.LocalUserID, v, ""))
		check("delete at the rev", f.svc.Delete(ctx, f.sp, spaces.SingleID, p.ID, store.LocalUserID, v, cur.Rev))
		// The page read.
		if got := f.svc.Committed(spaces.SingleID, p.ID, store.LocalUserID, cur.Rev); got == nil || *got != want {
			t.Fatalf("%+v", got)
		}
		// A draft stored again is the answer of its own: the record is spent.
		if _, err := f.svc.Put(ctx, f.sp, spaces.SingleID, store.LocalUserID, p.ID, "", cur.Rev, meta, "three\n"); err != nil {
			t.Fatal(err)
		}
		if got := f.svc.Committed(spaces.SingleID, p.ID, store.LocalUserID, cur.Rev); got != nil {
			t.Fatalf("%+v", got)
		}
	})
}

func TestTheCommittedRecordCarriesTextRevWhenTheSweepRewroteLinks(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		tg := f.page("目标", "x\n")
		ref := f.page("引用", "见[目标](目标.md)。\n")
		if _, err := f.sp.Save(space.Author{}, tg.ID, tg.Rev, page.Meta{{Key: "title", Value: "新名"}}, "x\n"); err != nil {
			t.Fatal(err)
		}
		// The draft is based on the file before the rename rewrote its link.
		v, cur := f.swept(ref, "见[目标](目标.md)。\n\n草稿里的新段。\n")
		if !strings.Contains(cur.Body, "新名.md") {
			t.Fatalf("%q", cur.Body)
		}
		got := f.svc.Committed(spaces.SingleID, ref.ID, store.LocalUserID, cur.Rev)
		if got == nil || got.Version != v || got.Rev != cur.Rev || got.TextRev == "" || got.TextRev == cur.Rev {
			t.Fatalf("%+v (file %s)", got, cur.Rev)
		}
	})
}

func TestTheCommittedRecordIsLeftOutOnceTheFileMovedOn(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		p := f.page("T", "one\n")
		meta := page.Meta{{Key: "title", Value: "T"}}
		v, cur := f.swept(p, "two\n")
		moved, err := f.sp.Save(space.Author{}, p.ID, cur.Rev, meta, "someone else\n")
		if err != nil {
			t.Fatal(err)
		}
		var c *Conflict
		_, err = f.svc.Put(ctx, f.sp, spaces.SingleID, store.LocalUserID, p.ID, v, moved.Rev, meta, "three\n")
		if !errors.As(err, &c) || c.Draft != nil || c.Committed != nil || c.Current.Rev != moved.Rev {
			t.Fatalf("%v %+v", err, c)
		}
		if got := f.svc.Committed(spaces.SingleID, p.ID, store.LocalUserID, moved.Rev); got != nil {
			t.Fatalf("%+v", got)
		}
	})
}

func TestTheCommittedRecordIsOnlyForTheDraftsOwnUser(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		p := f.page("T", "one\n")
		v, cur := f.swept(p, "two\n")
		if got := f.svc.Committed(spaces.SingleID, p.ID, "another-user", cur.Rev); got != nil {
			t.Fatalf("%+v", got)
		}
		var c *Conflict
		err := f.svc.Delete(ctx, f.sp, spaces.SingleID, p.ID, "another-user", v, "")
		if !errors.As(err, &c) || c.Committed != nil {
			t.Fatalf("%v %+v", err, c)
		}
	})
}

func TestANewStoreForgetsTheCommittedRecord(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		p := f.page("T", "one\n")
		_, cur := f.swept(p, "two\n")
		if f.svc.Committed(spaces.SingleID, p.ID, store.LocalUserID, cur.Rev) == nil {
			t.Fatal("no record")
		}
		again, err := New(ctx, st, f.mgr, Config{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := again.Committed(spaces.SingleID, p.ID, store.LocalUserID, cur.Rev); got != nil {
			t.Fatalf("%+v", got)
		}
	})
}

func TestTheCommittedRecordsAreBounded(t *testing.T) {
	a := newApplied(3, time.Hour)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		a.set(string(rune('a'+i)), Committed{Version: "v", Rev: "r"}, now)
	}
	if n := a.size(); n > 3 {
		t.Fatalf("%d records", n)
	}
	if _, ok := a.get("j", "r", now); !ok {
		t.Fatal("the newest was dropped")
	}
	if _, ok := a.get("j", "r", now.Add(2*time.Hour)); ok {
		t.Fatal("an expired record was given")
	}
}
