package drafts

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func tagged(title string, tags ...any) page.Meta {
	return page.Meta{{Key: "title", Value: title}, {Key: "tags", Value: tags}}
}

// A draft held on the server, and one an open editor is typing into, on a page
// whose tag is renamed: neither is stale, the draft is served with the new tag,
// and what the sweeper writes has the new tag with the draft's own text.
func TestDraftsSurviveATagRename(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		p, err := f.sp.Create(space.Author{}, space.CreateInput{Meta: tagged("甲", "旧", "留"), Body: "x\n"})
		if err != nil {
			t.Fatal(err)
		}
		q, err := f.sp.Create(space.Author{}, space.CreateInput{Meta: tagged("乙", "旧"), Body: "x\n"})
		if err != nil {
			t.Fatal(err)
		}
		put := func(pg *space.Page, rev string, meta page.Meta, body string) *Stored {
			t.Helper()
			s, err := f.svc.Put(ctx, f.sp, spaces.SingleID, store.LocalUserID, pg.ID, f.versions[pg.ID], rev, meta, body)
			if err != nil {
				t.Fatal(err)
			}
			f.versions[pg.ID] = s.Version
			return s
		}
		put(p, p.Rev, tagged("甲", "旧", "留"), "x\n\n草稿里的新段。\n")
		put(q, q.Rev, tagged("乙", "旧"), "x\n\n另一段。\n")

		if _, err := f.sp.ChangeTag(space.Author{}, space.TagChange{From: "旧", To: "新", Pages: 2}); err != nil {
			t.Fatal(err)
		}
		cur, _ := f.sp.Get(p.ID)
		if cur.Rev == p.Rev {
			t.Fatal("the page was not rewritten")
		}

		// Get and GetMany: not stale, based on the file now, the new header.
		d, err := f.svc.Get(ctx, f.sp, spaces.SingleID, p.ID, store.LocalUserID, cur.Rev)
		if err != nil || d == nil || d.Stale || d.BaseRev != cur.Rev || !strings.Contains(d.Body, "草稿里的新段") {
			t.Fatalf("%+v %v", d, err)
		}
		if got := d.Meta.Tags(); !reflect.DeepEqual(got, []string{"新", "留"}) {
			t.Fatalf("the draft still has the old tag: %v", got)
		}
		curQ, _ := f.sp.Get(q.ID)
		many, err := f.svc.GetMany(ctx, f.sp, spaces.SingleID, store.LocalUserID, map[string]string{p.ID: cur.Rev, q.ID: curQ.Rev})
		if err != nil || len(many) != 2 || many[p.ID].Stale || many[q.ID].Stale {
			t.Fatalf("%+v %v", many, err)
		}
		if got := many[q.ID].Meta.Tags(); !reflect.DeepEqual(got, []string{"新"}) {
			t.Fatalf("%v", got)
		}

		// An editor still on the old base keeps typing: not stale.
		if s := put(p, p.Rev, tagged("甲", "旧", "留"), "x\n\n草稿里的新段，又改了。\n"); s.Stale {
			t.Fatalf("%+v", s)
		}

		// The sweeper applies the drafts: the new tag, the draft's text, and a
		// textRev that is not the rev, so an open editor reloads or rebases.
		f.clk.t = f.clk.t.Add(time.Hour)
		if res := f.svc.Sweep(ctx); res.Applied != 2 || res.Held != 0 {
			t.Fatalf("%+v", res)
		}
		got, _ := f.sp.Get(p.ID)
		if tags := got.Meta.Tags(); !reflect.DeepEqual(tags, []string{"新", "留"}) || !strings.Contains(got.Body, "草稿里的新段，又改了。") {
			t.Fatalf("%v %q", tags, got.Body)
		}
		c := f.svc.Committed(spaces.SingleID, p.ID, store.LocalUserID, got.Rev)
		if c == nil || c.Rev != got.Rev || c.TextRev == c.Rev || c.TextRev == "" {
			t.Fatalf("%+v", c)
		}
		gotQ, _ := f.sp.Get(q.ID)
		if tags := gotQ.Meta.Tags(); !reflect.DeepEqual(tags, []string{"新"}) {
			t.Fatalf("%v", tags)
		}
	})
}

// A deleted tag is not written back by a draft either.
func TestADraftDoesNotWriteBackADeletedTag(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFixture(t, st, Config{})
		p, err := f.sp.Create(space.Author{}, space.CreateInput{Meta: tagged("甲", "旧"), Body: "x\n"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Put(ctx, f.sp, spaces.SingleID, store.LocalUserID, p.ID, "", p.Rev, tagged("甲", "旧"), "x\n\n新段。\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.sp.ChangeTag(space.Author{}, space.TagChange{From: "旧", Pages: 1}); err != nil {
			t.Fatal(err)
		}
		f.clk.t = f.clk.t.Add(time.Hour)
		if res := f.svc.Sweep(ctx); res.Applied != 1 {
			t.Fatalf("%+v", res)
		}
		got, _ := f.sp.Get(p.ID)
		if tags := got.Meta.Tags(); len(tags) != 0 || !strings.Contains(got.Body, "新段") {
			t.Fatalf("%v %q", tags, got.Body)
		}
	})
}
