package spaces

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// guestFx is a page that whoever has its link may edit.
type guestFx struct {
	*shareFx
	now      time.Time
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
	f := &guestFx{shareFx: shareFixture(t, st), now: time.Now()}
	f.m.opt.Now = func() time.Time { return f.now }
	f.m.guests = newGuests(f.m.opt.Now)
	f.setting(settings.SharingGuestEdit, true)
	f.id = f.newPage("Plan")
	f.memberSaves("", guestBody)
	f.open(PageOpen{settings.StepAnyone, true})
	return f
}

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
	f.now = f.now.Add(guestMax + time.Second)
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
			if _, _, err := f.m.SetPageLinkEnds(ctx, h, f.id, f.now.Add(time.Second).UnixMilli()); err != nil {
				f.t.Fatal(err)
			}
			f.now = f.now.Add(2 * time.Second)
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
			if err := store.DelayGuestDraft(ctx, f.st.Q(), d.GuestDraft, time.UnixMilli(0)); err != nil {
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
		f.now = f.now.Add(time.Hour)
		f.pass()
		if f.draft("g3") != nil && f.draft("g3").Held.IsZero() {
			t.Fatal("it waits still")
		}

		for i := range guestHeldOfPage {
			if _, err := f.st.Q().Exec(ctx, `INSERT INTO guest_drafts(space_id, page_id, guest_id, link_id, base_rev, version, created, updated, held, why, due, bytes, body)
				VALUES (?, ?, ?, 'l', 'r', 'v', 1, 1, ?, 'conflict', 1, 1, 'x')`, f.space, f.id, "h"+string(rune('a'+i)), f.now.UnixMilli()); err != nil {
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
		f.now = f.now.Add(time.Second)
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
		f.now = f.now.Add(guestPlaceFor)
		want(take("g7", "a", false), nil)
		if n := f.m.GuestsEditing(f.space, f.id); n != 1 {
			t.Fatalf("%d", n)
		}
	})
}
