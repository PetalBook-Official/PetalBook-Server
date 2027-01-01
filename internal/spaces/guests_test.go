package spaces

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// guestFx is a page that whoever has its link may edit.
type guestFx struct {
	*shareFx
	clock    atomic.Int64 // the connecting of a repository reads it beside the test
	id, link string
}

const guestBody = "first\n\nsecond\n\nthird\n"

func (f *shareFx) setting(key string, v any) {
	f.t.Helper()
	if _, err := settings.Of(f.st).ForceSite(ctx, "test", []settings.KeyValue{{Key: key, Value: v}}); err != nil {
		f.t.Fatal(err)
	}
	f.m.GuestsSettled()
}

func guestFixture(t *testing.T, st *store.Store) *guestFx {
	t.Helper()
	f := &guestFx{shareFx: shareFixture(t, st)}
	f.clock.Store(time.Now().UnixNano())
	f.m.opt.Now = f.now
	f.m.guests = newGuests(f.m.opt.Now)
	f.setting(settings.SharingGuestEdit, true)
	f.id = f.newPage("Plan")
	f.memberSaves("", guestBody)
	f.open(PageOpen{settings.StepAnyone, true})
	return f
}

func (f *guestFx) now() time.Time { return time.Unix(0, f.clock.Load()) }

func (f *guestFx) later(d time.Duration) { f.clock.Add(int64(d)) }

func (f *guestFx) open(o PageOpen) {
	f.t.Helper()
	h := f.handle()
	defer h.Release()
	if _, err := f.m.SetPageSharing(ctx, f.owner.ID, h, PageChange{Page: f.id, Title: "Plan", Want: o}); err != nil {
		f.t.Fatal(err)
	}
	st, err := store.GetPageStanding(ctx, f.st.Q(), f.space, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	f.link = st.LinkID
}

func (f *guestFx) handle() *Handle {
	f.t.Helper()
	h, err := f.m.Open(ctx, f.owner, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *guestFx) page() *space.Page {
	f.t.Helper()
	h := f.handle()
	defer h.Release()
	p, err := h.Space.Get(f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// memberSaves saves the page as its owner, from the rev base ("" for the one it has).
func (f *guestFx) memberSaves(base, body string) *space.Page {
	f.t.Helper()
	h := f.handle()
	defer h.Release()
	p, err := h.Space.Get(f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	if base == "" {
		base = p.Rev
	}
	if p, err = h.Space.Save(f.m.AuthorOf(f.owner), f.id, base, p.Meta, body); err != nil {
		f.t.Fatal(err)
	}
	// A commit, after which the version can be merged from.
	if err := h.Space.Flush(); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *guestFx) put(guest, prev, base, body string) (*StoredGuestText, error) {
	f.t.Helper()
	h := f.handle()
	defer h.Release()
	return f.m.PutGuestText(ctx, h.Space, GuestText{SpaceID: f.space, PageID: f.id, GuestID: guest, LinkID: f.link, Addr: "addr-" + guest, Prev: prev, BaseRev: base, Body: body})
}

func (f *guestFx) mustPut(guest, body string) *StoredGuestText {
	f.t.Helper()
	d, err := f.put(guest, "", f.page().Rev, body)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

// pass lets every text come due and writes what may be written.
func (f *guestFx) pass() {
	f.t.Helper()
	f.later(guestMax + time.Second)
	if err := f.m.SweepGuestTexts(ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *guestFx) draft(guest string) *store.GuestDraft {
	f.t.Helper()
	d, err := store.GetGuestDraft(ctx, f.st.Q(), f.space, f.id, guest)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *guestFx) wantHeld(guest, why, body string) {
	f.t.Helper()
	if d := f.draft(guest); d == nil || d.Held.IsZero() || d.Why != why || d.Body != body {
		f.t.Fatalf("the text of %s is %+v, want it held (%s)", guest, d, why)
	}
}

func eachGuests(t *testing.T, fn func(t *testing.T, f *guestFx)) {
	storetest.Each(t, func(t *testing.T, st *store.Store) { fn(t, guestFixture(t, st)) })
}

// A guest's text goes into the page after a while, as Guest, and leaves a mark of the
// version before and rows in the log.
func TestAGuestsTextIsWrittenIntoThePage(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		was := f.page()
		d := f.mustPut("g1", "first\n\nsecond\n\nTHIRD\n")
		if err := f.m.SweepGuestTexts(ctx); err != nil || f.page().Rev != was.Rev {
			t.Fatalf("written at once (%v)", err)
		}
		f.pass()
		p := f.page()
		if p.Body != "first\n\nsecond\n\nTHIRD\n" || f.draft("g1") != nil {
			t.Fatalf("%q, %+v", p.Body, f.draft("g1"))
		}
		h := f.handle()
		defer h.Release()
		_, done, err := f.m.GuestTextOf(ctx, h.Space, p, f.space, "g1")
		if err != nil || done == nil || done.Version != d.Version || done.Rev != p.Rev {
			t.Fatalf("%+v %v", done, err)
		}
		mark, err := store.GetGuestMark(ctx, f.st.Q(), f.space, f.id)
		if err != nil || mark.Before != was.Rev {
			t.Fatalf("%+v %v", mark, err)
		}
		rows, err := store.ListGuestLog(ctx, f.st.Q(), store.AllTenants(), "", 10)
		if err != nil || len(rows) != 2 || rows[0].Rev != p.Rev || rows[1].Rev != "" || rows[1].IP != "addr-g1" || rows[1].TenantID != orgA {
			t.Fatalf("%+v %v", rows, err)
		}
		if err := h.Space.Flush(); err != nil {
			t.Fatal(err)
		}
		hist, _, err := h.Space.History(ctx, f.id, 1, "")
		if err != nil || len(hist) == 0 || hist[0].Author != "Guest" {
			t.Fatalf("%+v %v", hist, err)
		}
	})
}

// Members and guests change the page at the same time: nobody's text is lost, and the
// passage both changed is kept beside the page.
func TestGuestsAndMembersLoseNothing(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		base := f.page().Rev
		put := func(g, body string) {
			if _, err := f.put(g, "", base, body); err != nil {
				t.Fatal(err)
			}
		}
		put("g1", "first\n\nsecond\n\nTHIRD\n")
		put("g2", "first\n\nguest two\n\nthird\n")
		put("g3", "first\n\nguest three\n\nthird\n")
		f.memberSaves(base, "MEMBER\n\nsecond\n\nthird\n")
		f.pass()
		p := f.page()
		for _, want := range []string{"MEMBER", "THIRD"} {
			if !strings.Contains(p.Body, want) {
				t.Fatalf("%q is lost: %q", want, p.Body)
			}
		}
		two, three := strings.Contains(p.Body, "guest two"), strings.Contains(p.Body, "guest three")
		if two == three {
			t.Fatalf("one of them goes in: %q", p.Body)
		}
		if two {
			f.wantHeld("g3", store.GuestHeldConflict, "first\n\nguest three\n\nthird\n")
		} else {
			f.wantHeld("g2", store.GuestHeldConflict, "first\n\nguest two\n\nthird\n")
		}
		// A member who typed on the old text meanwhile loses nothing to the guests either.
		p = f.memberSaves(base, "first\n\nsecond\n\nthird\n\nfourth\n")
		for _, want := range []string{"MEMBER", "THIRD", "fourth"} {
			if !strings.Contains(p.Body, want) {
				t.Fatalf("%q is lost: %q", want, p.Body)
			}
		}
	})
}

// Whatever takes the page from guests: nothing of theirs is taken or written from then
// on, and what was waiting is held.
func TestWhenGuestsMayNoLongerEdit(t *testing.T) {
	typed := "first\n\nsecond\n\nTYPED\n"
	for name, end := range map[string]func(f *guestFx){
		"read only": func(f *guestFx) { f.open(PageOpen{settings.StepAnyone, false}) },
		"signed in": func(f *guestFx) { f.open(PageOpen{settings.StepSignedIn, true}) },
		"closed":    func(f *guestFx) { f.open(PageOpen{Step: settings.StepMembers}) },
		"renewed": func(f *guestFx) {
			h := f.handle()
			defer h.Release()
			if _, _, err := f.m.RenewPageLink(ctx, f.owner.ID, h, f.id); err != nil {
				f.t.Fatal(err)
			}
		},
		"ended": func(f *guestFx) {
			h := f.handle()
			defer h.Release()
			if _, _, err := f.m.SetPageLinkEnds(ctx, h, f.id, f.now().Add(time.Second).UnixMilli()); err != nil {
				f.t.Fatal(err)
			}
			f.later(2 * time.Second)
		},
		"setting":  func(f *guestFx) { f.setting(settings.SharingGuestEdit, false) },
		"max edit": func(f *guestFx) { f.setting(settings.SharingMaxEdit, settings.SharingOrganization) },
		"max open": func(f *guestFx) { f.setting(settings.SharingMaxOpen, settings.SharingSignedIn) },
		"published": func(f *guestFx) {
			h := f.handle()
			defer h.Release()
			_, err := h.Space.SetPublic(f.m.AuthorOf(f.owner), f.id, true, nil)
			if err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachGuests(t, func(t *testing.T, f *guestFx) {
				link := f.link
				f.mustPut("g1", typed)
				end(f)
				f.link = link
				if _, err := f.put("g2", "", f.page().Rev, typed); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
					t.Fatalf("a text was taken: %v", err)
				}
				f.pass()
				if b := f.page().Body; strings.Contains(b, "TYPED") {
					t.Fatalf("written: %q", b)
				}
				f.wantHeld("g1", store.GuestHeldAccess, typed)
				if f.draft("g2") != nil {
					t.Fatal("stored")
				}
			})
		})
	}
}

func TestTheTextOfAGuestOutlivesThePage(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "first\n")
		h := f.handle()
		if err := h.Space.Delete(f.m.AuthorOf(f.owner), f.id); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PagesGone(ctx, f.space, h.Space, []string{f.id}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.PutGuestText(ctx, h.Space, GuestText{SpaceID: f.space, PageID: f.id, GuestID: "g2", LinkID: f.link, Addr: "a", BaseRev: "x", Body: "y"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%v", err)
		}
		h.Release()
		f.pass()
		f.wantHeld("g1", store.GuestHeldAccess, "first\n")
	})
}

// A repository is connected while a guest's text waits: it is held, and neither the page nor
// the repository ever has it.
func TestATextThatWaitsIsNotWrittenIntoARepository(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "first\n\nsecond\n\nWAITED\n")
		dir := bare(t)
		f.m.opt.RemotePolicy, f.m.opt.RemoteRunner, f.m.opt.ownFiles = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true}, &runner{}, true
		partialPolicy(t, f.st, "allow")
		h := f.handle()
		defer h.Release()
		if _, err := f.m.Connect(ctx, h, fileTokenReq(dir)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.put("g2", "", f.page().Rev, "other\n"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("a text was taken: %v", err)
		}
		f.pass()
		f.wantHeld("g1", store.GuestHeldAccess, "first\n\nsecond\n\nWAITED\n")
		if err := h.Space.Flush(); err != nil {
			t.Fatal(err)
		}
		if out := runGit(t, dir, "log", "--all", "-p"); !strings.Contains(out, "second") || strings.Contains(out, "WAITED") || strings.Contains(out, "Guest") {
			t.Fatalf("the repository: %s", out)
		}
	})
}

// A change of the access waits for a write of a guest that has begun.
func TestAChangeOfTheAccessWaitsForAGuestsWrite(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		l := f.m.guests.lock(f.space)
		l.Lock() // as a write that is under way
		done := make(chan struct{})
		go func() { f.m.PageSharingChanged(f.space); close(done) }()
		select {
		case <-done:
			t.Fatal("the change was answered while a guest's text was being written")
		case <-time.After(50 * time.Millisecond):
		}
		l.Unlock()
		<-done
	})
}

// A text that an earlier process may have written is not written again.
func TestAGuestsTextIsNotWrittenTwice(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		mark := func(d *StoredGuestText) {
			if ok, err := store.DelayGuestDraft(ctx, f.st.Q(), d.GuestDraft, time.UnixMilli(0)); !ok || err != nil {
				t.Fatal(err)
			}
		}
		text := "first\n\nsecond\n\nthird\n\nADDED\n"
		mark(f.mustPut("g1", text))
		base := f.page().Rev
		f.memberSaves(base, text) // it went in
		f.pass()
		if f.draft("g1") != nil {
			t.Fatal("a text that is in the page is still there")
		}
		// That it was a guest is said all the same.
		if mark, err := store.GetGuestMark(ctx, f.st.Q(), f.space, f.id); err != nil || mark.Before != base {
			t.Fatalf("%+v %v", mark, err)
		}
		if l, err := store.ListGuestLog(ctx, f.st.Q(), store.AllTenants(), "", 10); err != nil || len(l) != 2 || l[0].Rev == "" || l[0].TenantID != orgA {
			t.Fatalf("%+v %v", l, err)
		}
		// It went in, and a member took it out again before the server was back.
		mark(f.mustPut("g2", text+"\nMORE\n"))
		f.memberSaves("", guestBody)
		f.pass()
		if b := f.page().Body; b != guestBody {
			t.Fatalf("brought back: %q", b)
		}
		f.wantHeld("g2", store.GuestHeldConflict, text+"\nMORE\n")
	})
}

// The limits put a text off or refuse a new one; none deletes one that is stored.
func TestTheLimitsOfGuestsDeleteNothing(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.setting(settings.SharingGuestWritesPerHour, int64(1))
		for _, g := range []string{"g1", "g2", "g3"} {
			f.mustPut(g, guestBody+"\n"+g+"\n")
			f.pass()
		}
		if b := f.page().Body; !strings.Contains(b, "g2") || strings.Contains(b, "g3") {
			t.Fatalf("two writes are saved up: %q", b)
		}
		if d := f.draft("g3"); d == nil || !d.Held.IsZero() {
			t.Fatalf("the third waits: %+v", d)
		}
		f.later(time.Hour)
		f.pass()
		if f.draft("g3") != nil && f.draft("g3").Held.IsZero() {
			t.Fatal("it waits still")
		}

		for i := range guestHeldOfPage {
			if _, err := f.st.Q().Exec(ctx, `INSERT INTO guest_drafts(space_id, page_id, guest_id, link_id, base_rev, version, created, updated, held, why, due, bytes, body)
				VALUES (?, ?, ?, 'l', 'r', 'v', 1, 1, ?, 'conflict', 1, 1, 'x')`, f.space, f.id, "h"+string(rune('a'+i)), f.now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		var le *GuestLimitError
		if _, err := f.put("g9", "", f.page().Rev, "x\n"); !errors.As(err, &le) || le.Paused != GuestPausedHeld {
			t.Fatalf("%v", err)
		}
		if r, err := store.GetGuestRoom(ctx, f.st.Q(), f.space, f.id); err != nil || r.HeldOfPage < guestHeldOfPage {
			t.Fatalf("%+v %v", r, err)
		}
		var n int
		if err := f.st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE kind = 'guest_limit_reached'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%d rows, %v", n, err)
		}
	})
}

// While nobody edits without an account, a pass asks the database nothing.
func TestNoGuestsNoQueries(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		if err := f.m.SweepGuestTexts(ctx); err != nil { // the one look at the start
			t.Fatal(err)
		}
		// Any query fails from here on.
		over, cancel := context.WithCancel(ctx)
		cancel()
		if err := f.m.SweepGuestTexts(over); err != nil {
			t.Fatalf("it asked the database: %v", err)
		}
		f.m.guests.waiting.Store(true)
		if err := f.m.SweepGuestTexts(over); err == nil {
			t.Fatal("this test sees no query")
		}
	})
}

func TestPlacesOfGuests(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.setting(settings.SharingGuestPerPage, int64(4))
		take := func(g, addr string, answered bool) error {
			pg, err := f.m.PageAccess(ctx, asGuest, f.link, f.space, f.id)
			if err != nil || !pg.GuestEdit {
				t.Fatalf("%+v %v", pg, err)
			}
			return f.m.TakeGuestPlace(ctx, pg, f.space, f.id, g, addr, answered)
		}
		want := func(err, is error) {
			t.Helper()
			if !errors.Is(err, is) {
				t.Fatalf("%v, want %v", err, is)
			}
		}
		want(take("g1", "a", false), nil)
		want(take("g2", "a", false), nil)
		want(take("g3", "a", false), ErrGuestQuestion)
		want(take("g1", "a", false), nil) // theirs already
		f.later(time.Second)
		want(take("g3", "a", true), nil)
		want(take("g4", "a", true), nil)
		var le *GuestLimitError
		if err := take("g5", "a", true); !errors.As(err, &le) || le.Reason != GuestsFullPage {
			t.Fatalf("%v", err)
		}
		// Somebody else does not wait for an address that holds them all.
		want(take("g6", "b", true), nil)
		if n := f.m.GuestsEditing(f.space, f.id); n != 4 {
			t.Fatalf("%d", n)
		}
		f.later(guestPlaceFor)
		want(take("g7", "a", false), nil)
		if n := f.m.GuestsEditing(f.space, f.id); n != 1 {
			t.Fatalf("%d", n)
		}
	})
}

// A member types on while a guest does, and nothing is committed meanwhile but what the guest
// began from: the two are merged.
func TestAGuestBeginsFromAVersionThatCanBeMergedFrom(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		saves := func(body string) {
			h := f.handle()
			defer h.Release()
			p := f.page()
			if _, err := h.Space.Save(f.m.AuthorOf(f.owner), f.id, p.Rev, p.Meta, body); err != nil {
				t.Fatal(err)
			}
		}
		saves("member 0\n\nsecond\n\nthird\n")
		h := f.handle()
		defer h.Release()
		g, err := f.m.PageAccess(ctx, asGuest, f.link, f.space, f.id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.m.TakeGuestPlace(ctx, g, f.space, f.id, "g1", "a", false); err != nil {
			t.Fatal(err)
		}
		// Reading the same version many times costs nothing.
		for range 2 * guestCommits {
			f.m.KeepGuestBase(h.Space, f.space, f.id, f.page().Rev, "g1")
		}
		saves("member 1\n\nsecond\n\nthird\n")
		f.m.KeepGuestBase(h.Space, f.space, f.id, f.page().Rev, "g1")
		base := f.page().Rev
		saves("member 2\n\nsecond\n\nthird\n")
		d, err := f.put("g1", "", base, "member 1\n\nsecond\n\nGUEST 1\n")
		if err != nil || d.Stale {
			t.Fatalf("%+v %v", d, err)
		}
		saves("member 3\n\nsecond\n\nthird\n")
		f.pass()
		if b := f.page().Body; b != "member 3\n\nsecond\n\nGUEST 1\n" {
			t.Fatalf("%q %+v", b, f.draft("g1"))
		}
		// A store from the page as it is keeps that version too.
		if _, err := f.put("g1", "", f.page().Rev, "member 3\n\nsecond\n\nGUEST 2\n"); err != nil {
			t.Fatal(err)
		}
		saves("member 4\n\nsecond\n\nGUEST 1\n")
		saves("member 5\n\nsecond\n\nGUEST 1\n")
		f.pass()
		if b := f.page().Body; b != "member 5\n\nsecond\n\nGUEST 2\n" {
			t.Fatalf("%q %+v", b, f.draft("g1"))
		}
	})
}

// Two guests' texts go in one after the other, and each goes on from what it became.
func TestTwoGuestsTypeOnAfterTheSamePass(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "ONE\n\nsecond\n\nthird\n")
		f.mustPut("g2", "first\n\nsecond\n\nTHREE\n")
		f.pass()
		if b := f.page().Body; b != "ONE\n\nsecond\n\nTHREE\n" {
			t.Fatalf("%q", b)
		}
		for _, g := range []struct{ guest, body string }{{"g1", "ONE more\n\nsecond\n\nthird\n"}, {"g2", "ONE\n\nsecond\n\nTHREE more\n"}} {
			w := f.m.guests.wroteOf(guestKey{f.space, f.id, g.guest}, f.now())
			if w == nil {
				t.Fatal("nothing is known of what was written")
			}
			if d, err := f.put(g.guest, "", w.Rev, g.body); err != nil || d.Stale {
				t.Fatalf("%+v %v", d, err)
			}
		}
		f.pass()
		if b := f.page().Body; b != "ONE more\n\nsecond\n\nTHREE more\n" {
			t.Fatalf("%q %+v %+v", b, f.draft("g1"), f.draft("g2"))
		}
	})
}

// One address does not fill a page with texts that wait.
func TestAnAddressLeavesRoomForOthersTexts(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.setting(settings.SharingGuestPerPage, int64(4))
		store := func(guest, addr string) error {
			h := f.handle()
			defer h.Release()
			_, err := f.m.PutGuestText(ctx, h.Space, GuestText{SpaceID: f.space, PageID: f.id, GuestID: guest, LinkID: f.link, Addr: addr, BaseRev: f.page().Rev, Body: guest + "\n"})
			return err
		}
		for _, g := range []string{"g1", "g2", "g3"} {
			if err := store(g, "a"); err != nil {
				t.Fatal(err)
			}
		}
		var le *GuestLimitError
		if err := store("g4", "a"); !errors.As(err, &le) || le.Reason != GuestsFullPage {
			t.Fatal(err)
		}
		if err := store("g5", "b"); err != nil {
			t.Fatal("somebody else finds no room:", err)
		}
		f.pass()
		if len(f.m.guests.queued) != 0 {
			f.pass()
		}
		if n := len(f.m.guests.queued); n != 0 {
			t.Fatalf("%d addresses are kept of texts that wait no more", n)
		}
	})
}

// Two servers on one database: the one that read a text before the other wrote it does not
// write it too.
func TestATextAnotherServerHasIsLeftToIt(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		d := f.mustPut("g1", "first\n\nsecond\n\nthird\n\nADDED\n").GuestDraft
		if ok, err := store.DelayGuestDraft(ctx, f.st.Q(), d, time.UnixMilli(0)); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := store.DelayGuestDraft(ctx, f.st.Q(), d, time.UnixMilli(0)); ok || err != nil {
			t.Fatal("marked twice", err)
		}
	})
}

// While a space is being connected no text goes in, and one under way is waited for.
func TestConnectingARepositoryWaitsForAGuestsWrite(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "first\n\nsecond\n\nthird\n\nADDED\n")
		l := f.m.guests.lock(f.space)
		l.Lock()
		got := make(chan func())
		go func() { got <- f.m.guests.keepOut(f.space) }()
		select {
		case <-got:
			t.Fatal("it did not wait for the write under way")
		case <-time.After(50 * time.Millisecond):
		}
		l.Unlock()
		undo := <-got
		f.pass()
		if b := f.page().Body; b != guestBody || f.draft("g1") == nil || !f.draft("g1").Held.IsZero() {
			t.Fatalf("written or held while the space is being connected: %q", b)
		}
		var we *GuestWaitError
		if _, err := f.put("g2", "", f.page().Rev, "x\n"); !errors.As(err, &we) {
			t.Fatal(err)
		}
		undo() // the connecting failed
		f.pass()
		if b := f.page().Body; !strings.Contains(b, "ADDED") {
			t.Fatalf("%q", b)
		}
	})
}

// The texts that wait on one page or in one space stop nobody elsewhere.
func TestTextsThatWaitStopTheirOwnPageFirst(t *testing.T) {
	for _, c := range []struct {
		room store.GuestRoom
		full string
	}{
		{store.GuestRoom{PageWaiting: 19, SpaceWaiting: 99, Waiting: 199}, ""},
		{store.GuestRoom{PageWaiting: 20, SpaceWaiting: 100, Waiting: 200}, GuestsFullPage},
		{store.GuestRoom{SpaceWaiting: 60, HeldInSpace: 40, Waiting: 200}, GuestsFullSpace},
		{store.GuestRoom{Waiting: 200}, GuestsFullSite},
	} {
		if full := fullBy(c.room, 20, 200); full != c.full {
			t.Errorf("%+v: %q", c.room, full)
		}
	}
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.setting(settings.SharingGuestPerPage, int64(2))
		f.mustPut("g1", "1\n")
		f.mustPut("g2", "2\n")
		var le *GuestLimitError
		if _, err := f.put("g3", "", f.page().Rev, "3\n"); !errors.As(err, &le) || le.Reason != GuestsFullPage {
			t.Fatal(err)
		}
		f.m.tellFull(ctx, PageGrounds{Tenant: orgA}, f.space, f.id, &GuestLimitError{Reason: GuestsFullSite})
		f.m.tellFull(ctx, PageGrounds{Tenant: orgA}, f.space, f.id, &GuestLimitError{Reason: GuestsFullSite})
		var n int
		if err := f.st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE kind = 'guest_limit_reached' AND tenant_id = ''`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("a full site is logged %d times: %v", n, err)
		}
	})
}

// A space is not disabled while a guest's text is being written into it.
func TestDisablingASpaceWaitsForAGuestsWrite(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		l := f.m.guests.lock(f.space)
		l.Lock()
		done := make(chan error)
		go func() { done <- f.m.SetDisabled(ctx, store.AllTenants(), f.space, true, "site") }()
		select {
		case <-done:
			t.Fatal("it was answered while a guest's text was being written")
		case <-time.After(50 * time.Millisecond):
		}
		l.Unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// A text that waited when its space went to the recycle bin is written when it is back.
func TestATextComesBackWithItsSpace(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "first\n\nsecond\n\nthird\n\nADDED\n")
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		if f.m.guests.waiting.Load() {
			t.Fatal("there is nothing to wait for")
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		f.pass()
		if b := f.page().Body; !strings.Contains(b, "ADDED") {
			if d := f.draft("g1"); d == nil || d.Held.IsZero() {
				t.Fatalf("neither written nor held: %q %+v", b, d)
			}
		}
	})
}

func TestWhereGuestsArePausedIsSaid(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		h        store.HeldGuestTexts
		page, in string
	}{
		{store.HeldGuestTexts{Count: 19, MostOfPage: 19}, "", ""},
		{store.HeldGuestTexts{Count: 20, MostOfPage: 20}, GuestPausedHeld, GuestPausedHeld},
		{store.HeldGuestTexts{Written: true}, GuestPausedSize, GuestPausedSize},
		{store.HeldGuestTexts{Count: 100, MostOfPage: 5}, "", GuestPausedSpace},
		{store.HeldGuestTexts{Count: 120, MostOfPage: 20}, GuestPausedHeld, GuestPausedSpace},
	} {
		if p, in := GuestsPausedOn(c.h), GuestsPausedIn(c.h); p != c.page || in != c.in {
			t.Errorf("%+v: %q, %q", c.h, p, in)
		}
	}
}

// A pass that looks between the note that a text may wait and the row itself must not
// leave the row behind for good.
func TestAPassBesideAStoreForgetsNoText(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		if f.st.Dialect() == store.Postgres {
			t.Skip("the one writer of SQLite holds the insert back")
		}
		base := f.page().Rev
		if err := f.m.SweepGuestTexts(ctx); err != nil {
			t.Fatal(err)
		}
		in, out, done := make(chan struct{}), make(chan struct{}), make(chan error, 2)
		go func() { // any other write of the server, which the insert waits for
			done <- f.st.Tx(ctx, func(store.Q) error { close(in); <-out; return nil })
		}()
		<-in
		go func() {
			_, err := f.put("g1", "", base, "first\n\nsecond\n\nTYPED\n")
			done <- err
		}()
		for i := 0; !f.m.guests.waiting.Load(); i++ {
			if i > 2000 {
				t.Fatal("the store did not begin")
			}
			time.Sleep(time.Millisecond)
		}
		if err := f.m.SweepGuestTexts(ctx); err != nil {
			t.Fatal(err)
		}
		close(out)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		for range 5 {
			f.pass()
		}
		if d := f.draft("g1"); d != nil {
			t.Fatalf("the text is stored, due %v ago, and no pass looks for it: %+v", f.now().Sub(d.Due), d)
		}
	})
}

// A held text that was in the recycle bin with its space can still be looked at when the
// space is back.
func TestAHeldTextOutlivesTheRecycleBin(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "first\n\nsecond\n\nTYPED\n")
		f.open(PageOpen{})
		f.pass()
		f.wantHeld("g1", store.GuestHeldAccess, "first\n\nsecond\n\nTYPED\n")
		f.later(24 * time.Hour)
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		f.later(29*24*time.Hour + time.Hour) // the bin keeps 30 days by default, up to 365 by the setting
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		if f.draft("g1") == nil {
			t.Fatal("not restored")
		}
		if err := f.m.sweepGuests(ctx); err != nil {
			t.Fatal(err)
		}
		if f.draft("g1") == nil {
			t.Fatal("the next daily sweep deleted the text, which somebody could look at for one day")
		}
	})
}

// A text that went in before a crash, and whose guest discards it before the next pass:
// members are told all the same that a guest changed the page.
func TestDiscardingAMarkedTextKeepsTheMark(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		text := "first\n\nsecond\n\nthird\n\nADDED\n"
		d := f.mustPut("g1", text)
		if ok, err := store.DelayGuestDraft(ctx, f.st.Q(), d.GuestDraft, time.UnixMilli(0)); !ok || err != nil {
			t.Fatal(ok, err)
		}
		f.memberSaves(d.BaseRev, text) // stands for the guest's save before the crash
		if err := f.m.DropGuestText(ctx, f.space, f.id, "g1", d.Version); err != nil {
			t.Log("discard:", err)
		}
		f.pass()
		mark, err := store.GetGuestMark(ctx, f.st.Q(), f.space, f.id)
		if err != nil || mark.Before == "" {
			t.Fatalf("a guest's text is in the page and nothing says so: %+v %v", mark, err)
		}
	})
}

// What was written once is not doubled when the guest goes on from the old version.
func TestGoingOnFromTheOldBaseDoublesNothing(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		base := f.page().Rev
		f.mustPut("g1", guestBody+"\nADDED\n")
		f.pass()
		if _, err := f.put("g1", "", base, guestBody+"\nADDED\n\nMORE\n"); err != nil {
			t.Fatal(err)
		}
		f.pass()
		b := f.page().Body
		t.Logf("%q %+v", b, f.draft("g1"))
		if strings.Count(b, "ADDED") != 1 || !strings.Contains(b, "MORE") && f.draft("g1") == nil {
			t.Fatalf("%q", b)
		}
	})
}

// A space that was in the recycle bin when it was asked whether there is anything of guests.
func TestTextsThatComeBackFromTheRecycleBinAreKnown(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.mustPut("g1", "first\n\nsecond\n\nTYPED\n")
		f.open(PageOpen{})
		f.pass()
		f.wantHeld("g1", store.GuestHeldAccess, "first\n\nsecond\n\nTYPED\n")
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		f.setting(settings.SharingGuestEdit, false)
		f.m.guests.known.Store(false) // the server was started again
		if on, err := f.m.GuestsKnown(ctx); on || err != nil {
			t.Fatal(on, err)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		if on, err := f.m.GuestsKnown(ctx); !on || err != nil {
			t.Fatal("nobody is told of the text", on, err)
		}
	})
}

// A text that cannot be merged is held for that, whatever the page lost since.
func TestATextThatConflictsIsHeldForThat(t *testing.T) {
	eachGuests(t, func(t *testing.T, f *guestFx) {
		f.m.SetGuestContent(func(body, had string) bool { return !strings.Contains(body, "first") || strings.Contains(had, "first") })
		d := f.mustPut("g1", "first\n\nTYPED\n\nthird\n")
		f.memberSaves(d.BaseRev, "gone\n\nanother\n\nthird\n")
		f.pass()
		f.wantHeld("g1", store.GuestHeldConflict, "first\n\nTYPED\n\nthird\n")
	})
}
