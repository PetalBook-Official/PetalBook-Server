package spaces

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func (f *shareFx) newPage(title string) string {
	f.t.Helper()
	sp, release, err := f.m.Acquire(ctx, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	p, err := sp.Create(space.Author{Name: "Own", Email: "o@example.test"}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: title}}, Body: "words\n"})
	if err != nil {
		f.t.Fatal(err)
	}
	return p.ID
}

// openPage gives the page a step as the space's owner does, and returns its link and key.
func (f *shareFx) openPage(id string, s settings.Step) (link, key string) {
	f.t.Helper()
	h, err := f.m.Open(ctx, f.owner, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	if _, err := f.m.SetPageSharing(ctx, f.owner.ID, h, PageChange{Page: id, Want: PageOpen{Step: s}}); err != nil {
		f.t.Fatal(err)
	}
	sh, err := f.m.PageSharingOf(ctx, h, id, false, true)
	if err != nil {
		f.t.Fatal(err)
	}
	if sh.Link == nil {
		return "", ""
	}
	return sh.Link.ID, sh.LinkKey
}

func reads(u store.User) Reader { return func(string) (string, bool) { return u.ID, true } }

func nobody(string) (string, bool) { return "", false }

// A check that was made before makes no query: for every kind of reader, and for one who may not.
func TestAWarmCheckOfASharedPageRunsNoQuery(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		otto := personIn(t, st, "U-otto", "otto", orgB, "member")
		stranger := personIn(t, st, "U-str", "str", orgB, "member")
		id, shut := f.newPage("Plan"), f.newPage("Shut")
		link, key := f.openPage(id, settings.StepAnyone)
		if _, err := f.m.OpenLink(ctx, reads(otto), link, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		dead, cancel := context.WithCancel(ctx)
		cancel()
		for _, c := range []struct {
			name, pass, page string
			who              Reader
			ok               bool
		}{
			{"a member", "", id, reads(f.owner), true}, {"the organisation", "", id, reads(f.mate), true}, {"by the link", "", id, reads(otto), true},
			{"a guest", link, id, nobody, true}, {"a stranger", "", id, reads(stranger), false}, {"no pass", "", id, nobody, false},
			{"another link's pass", "0000000000", id, nobody, false}, {"a page nobody shared", "", shut, reads(f.mate), false}, {"a guest there", link, shut, nobody, false},
		} {
			want := error(nil)
			if !c.ok {
				want = ErrNotFound
			}
			for i, cx := range []context.Context{ctx, dead} {
				if _, err := f.m.PageAccess(cx, c.who, c.pass, f.space, c.page); !errors.Is(err, want) {
					t.Errorf("%s, round %d: %v", c.name, i, err)
				}
			}
		}
	})
}

// The page load of a member asks nothing about sharing.
func TestAMembersPageLoadAsksNothingOfSharing(t *testing.T) {
	st := storetest.Open(t, "sqlite")
	f := shareFixture(t, st)
	id := f.newPage("Plan")
	f.openPage(id, settings.StepAnyone)
	asked := 0
	f.m.testHook = func(point string) {
		if point == "pages.miss" {
			asked++
		}
	}
	defer func() { f.m.testHook = nil }()
	h, err := f.m.Open(ctx, f.owner, f.space)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if _, err := h.Space.Get(id); err != nil || asked != 0 {
		t.Fatal(err, asked)
	}
}

// A change that comes between a check's read and what it keeps is not lost.
func TestACheckThatCrossesAChangeKeepsNothingOld(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		id := f.newPage("Plan")
		f.openPage(id, settings.StepOrganization)
		var once sync.Once
		f.m.testHook = func(point string) {
			if point == "pages.read" {
				once.Do(func() { f.openPage(id, settings.StepMembers) })
			}
		}
		defer func() { f.m.testHook = nil }()
		_, _ = f.m.PageAccess(ctx, reads(f.mate), "", f.space, id) // may still see what it read
		if _, err := f.m.PageAccess(ctx, reads(f.mate), "", f.space, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a closed page stays open: %v", err)
		}
	})
}

// A link somebody opened lately keeps its space on the server, for a month.
func TestAnOpenedLinkKeepsItsSpaceOnTheServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		id := f.newPage("Plan")
		link, key := f.openPage(id, settings.StepAnyone)
		held := func() bool {
			has, err := f.m.hasPublicPages(ctx, f.space)
			if err != nil {
				t.Fatal(err)
			}
			return has
		}
		if held() {
			t.Fatal("a link nobody opened holds the space")
		}
		if _, err := f.m.OpenLink(ctx, nobody, link, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		if !held() {
			t.Fatal("an opened link does not hold the space")
		}
		if _, err := st.Q().Exec(ctx, `UPDATE share_links SET used = ? WHERE id = ?`, f.m.opt.Now().AddDate(0, 0, -31).UnixMilli(), link); err != nil {
			t.Fatal(err)
		}
		if held() {
			t.Fatal("the space is held for ever")
		}
	})
}

// hide takes the page's file away without the server, and returns what brings it back.
func (f *shareFx) hide(id string) (back func()) {
	f.t.Helper()
	sp, release, err := f.m.Acquire(ctx, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	p, err := sp.Get(id)
	if err != nil {
		f.t.Fatal(err)
	}
	root, _ := f.m.paths(f.space)
	file := filepath.Join(root, filepath.FromSlash(p.Path))
	aside := filepath.Join(f.t.TempDir(), "aside.md")
	move := func(from, to string) {
		f.t.Helper()
		if err := os.Rename(from, to); err != nil {
			f.t.Fatal(err)
		}
		sp, release, err := f.m.Acquire(ctx, f.space)
		if err != nil {
			f.t.Fatal(err)
		}
		defer release()
		if _, err := sp.Reindex(); err != nil {
			f.t.Fatal(err)
		}
	}
	move(file, aside)
	return func() { move(aside, file) }
}

// read reads the page as a person of the organisation does.
func (f *shareFx) read(id string) error {
	g, err := f.m.PageAccess(ctx, reads(f.mate), "", f.space, id)
	if err != nil {
		return err
	}
	_, _, release, err := f.m.SharedPage(ctx, g, f.space, id)
	if err == nil {
		release()
	}
	return err
}

func (f *shareFx) goneAt(id string) (at int64) {
	f.t.Helper()
	if err := f.st.Q().QueryRow(ctx, `SELECT COALESCE(MAX(gone_at), 0) FROM page_sharing WHERE page_id = ?`, id).Scan(&at); err != nil {
		f.t.Fatal(err)
	}
	return at
}

func (f *shareFx) goneSince(days int) {
	f.t.Helper()
	at := f.m.opt.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	if _, err := f.st.Q().Exec(ctx, `UPDATE page_sharing SET gone_at = ? WHERE gone_at IS NOT NULL`, at); err != nil {
		f.t.Fatal(err)
	}
}

func (f *shareFx) sweep() {
	f.t.Helper()
	if err := f.m.sweepPageSharing(ctx); err != nil {
		f.t.Fatal(err)
	}
}

// A page that vanished without a deletion keeps its sharing for thirty days, and no longer.
func TestAPageThatIsMissingKeepsItsSharingForAWhile(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		id := f.newPage("Plan")
		link, _ := f.openPage(id, settings.StepAnyone)
		f.hide(id)
		if err := f.read(id); !errors.Is(err, ErrNotFound) || f.goneAt(id) == 0 {
			t.Fatal(err)
		}
		for _, c := range []struct {
			days int
			want bool
		}{{29, true}, {31, false}} {
			f.goneSince(c.days)
			f.sweep()
			if _, err := store.GetShareLink(ctx, st.Q(), link); (err == nil) != c.want {
				t.Fatalf("after %d days: %v", c.days, err)
			}
		}
	})
}

// One moment in which a page was not found costs nothing once it is read again.
func TestAPageThatIsBackKeepsItsLink(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		id := f.newPage("Plan")
		link, _ := f.openPage(id, settings.StepAnyone)
		for _, again := range []bool{true, false} { // read again, or not before the sweep
			back := f.hide(id)
			if err := f.read(id); !errors.Is(err, ErrNotFound) || f.goneAt(id) == 0 {
				t.Fatal(err)
			}
			back()
			if again {
				if err := f.read(id); err != nil || f.goneAt(id) != 0 {
					t.Fatal("a page that was read is still noted as missing", err)
				}
			}
			f.goneSince(31)
			f.sweep()
			if _, err := store.GetShareLink(ctx, st.Q(), link); err != nil || f.goneAt(id) != 0 {
				t.Fatalf("read again %v: the link of a page that is there: %v", again, err)
			}
		}
	})
}

// Reads of a page that is missing, or that nobody shared, write once at most and leave what is kept of the space.
func TestReadsOfAMissingPageAreCheap(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		id, other, alone := f.newPage("Plan"), f.newPage("Other"), f.newPage("Alone")
		f.openPage(id, settings.StepOrganization)
		f.openPage(other, settings.StepOrganization)
		f.hide(id)
		f.hide(alone)
		for range 2 { // the first notes the title
			if err := f.read(other); err != nil {
				t.Fatal(err)
			}
		}
		missed, wrote := 0, 0
		f.m.testHook = func(point string) {
			switch point {
			case "pages.miss":
				missed++
			case "pages.note":
				wrote++
			}
		}
		defer func() { f.m.testHook = nil }()
		g := PageGrounds{Space: true}
		for range 5 {
			if err := f.read(id); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			if err := f.read(other); err != nil {
				t.Fatal(err)
			}
			if g, _ = f.m.PageAccess(ctx, reads(f.owner), "", f.space, alone); !g.Space {
				t.Fatal(g)
			}
			if _, _, _, err := f.m.SharedPage(ctx, g, f.space, alone); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
		}
		// The missing page: before the note and after it. The page nobody shared: once.
		if wrote != 1 || missed != 3 {
			t.Fatalf("%d writes, %d lookups", wrote, missed)
		}
	})
}

// A deletion ends the sharing of the pages it deleted, not of one that happens to be missing then.
func TestADeletionEndsTheSharingOfItsPagesOnly(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		id, moving, there := f.newPage("Plan"), f.newPage("Moving"), f.newPage("There")
		link, _ := f.openPage(id, settings.StepAnyone)
		moved, _ := f.openPage(moving, settings.StepAnyone)
		kept, _ := f.openPage(there, settings.StepAnyone)
		f.hide(id)
		f.hide(moving)
		sp, release, err := f.m.Acquire(ctx, f.space)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		ids := []string{id, there} // there: its id is still another file's
		for i := range 1200 {
			ids = append(ids, fmt.Sprintf("P%d", i))
		}
		if err := f.m.PagesGone(ctx, f.space, sp, ids); err != nil {
			t.Fatal(err)
		}
		for l, want := range map[string]bool{link: false, moved: true, kept: true} {
			if _, err := store.GetShareLink(ctx, st.Q(), l); (err == nil) != want {
				t.Errorf("%s: %v", l, err)
			}
		}
	})
}

// The two caches stay within their bounds and lose nothing they count.
func TestThePageCacheIsBounded(t *testing.T) {
	c := newPageCache()
	k := pageKey{"S", "P"}
	c.putPage(k, store.PageStanding{Title: "a"}, 0)
	c.putOpener("u", k, opener{pass: "l"}, 0)
	c.putOpener("u", k, opener{pass: "m"}, 0)
	if _, _, ok := c.opener("u", k); !ok || c.openings != 1 {
		t.Fatal(ok, c.openings)
	}
	c.dropSpace("S")
	if _, _, ok := c.opener("u", k); ok {
		t.Fatal("what a person has of a page outlives what is kept of the page")
	}
	if _, _, ok := c.page(k); ok || c.pageLRU.Len() != 0 || len(c.pages) != 0 {
		t.Fatal("a dropped space is still there")
	}
	c.putPage(k, store.PageStanding{}, 0) // read before the drop
	if c.pageLRU.Len() != 0 {
		t.Fatal("an old answer was kept")
	}
	c.putPage(k, store.PageStanding{}, c.gen)
	if _, _, ok := c.opener("u", k); ok {
		t.Fatal("it is back with the page")
	}
	c.dropUser("u")
	if c.openings != 0 || c.userLRU.Len() != 0 {
		t.Fatal(c.openings)
	}
}

// The text people had not saved of a page that is gone: for whom the page let in to its end, while nothing has shut them out of
// the organisation since, with its proof where they had the page through it alone, and as long as the space is where it was.
func TestWhoHasTheDraftOfAPageThatIsGone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := st.Q().Exec(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		otto := personIn(t, st, "U-otto", "otto", store.DefaultTenantID, "member")
		id := f.newPage("Plan")
		link, key := f.openPage(id, settings.StepSignedIn)
		if _, err := f.m.OpenLink(ctx, reads(otto), link, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		for _, u := range []store.User{otto, f.mate, f.owner} {
			exec(`INSERT INTO drafts (space_id, page_id, user_id, base_rev, created, updated, due, meta, body) VALUES (?, ?, ?, '', 1, 1, 1, '{}', 'x')`, f.space, id, u.ID)
		}
		ask := func(who Reader) string {
			t.Helper()
			k, err := f.m.DraftOfGonePage(ctx, who, f.space, id)
			switch {
			case errors.Is(err, ErrNotFound):
				return "no"
			case err != nil:
				t.Fatal(err)
			case k.Tenant != orgA || k.Title:
				t.Fatalf("%+v", k)
			case k.NeedsProof:
				return "with proof"
			}
			return "yes"
		}
		unproved := func(u store.User) Reader { return func(string) (string, bool) { return u.ID, false } }
		want := func(what, outsider, mate string) {
			t.Helper()
			if o, m, own := ask(reads(otto)), ask(unproved(f.mate)), ask(reads(f.owner)); o != outsider || m != mate || own != "no" {
				t.Errorf("%s: %s and %s, want %s and %s; who has the space: %s", what, o, m, outsider, mate, own)
			}
			if got := ask(func(string) (string, bool) { return "", false }); got != "no" {
				t.Errorf("%s: nobody signed in: %s", what, got)
			}
		}
		want("the page is there", "no", "no")
		f.hide(id)
		want("missing, its sharing kept", "yes", "with proof")
		sp, release, err := f.m.Acquire(ctx, f.space)
		if err != nil {
			t.Fatal(err)
		}
		err = f.m.PagesGone(ctx, f.space, sp, []string{id})
		release()
		if err != nil {
			t.Fatal(err)
		}
		want("deleted", "yes", "with proof")

		if err := store.SetMembershipState(ctx, st.Q(), orgA, f.mate.ID, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(f.mate.ID)
		want("suspended", "yes", "no")
		if err := store.SetMembershipState(ctx, st.Q(), orgA, f.mate.ID, store.MemberActive); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(f.mate.ID)

		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{By: f.owner.ID, ByName: "own"})
		if err != nil {
			t.Fatal(err)
		}
		want("the space in the recycle bin", "no", "no")
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		want("restored", "yes", "with proof")

		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: orgB, User: f.owner.ID, Role: "member", Via: "admin", Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error {
			_, err := store.MoveSpaceTenant(ctx, q, store.SpaceMove{Space: f.space, From: orgA, To: orgB, Owner: f.owner.ID, Now: time.Now()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f.m.PageSharingChanged(f.space)
		if _, err := f.m.DraftOfGonePage(ctx, reads(otto), f.space, id); !errors.Is(err, ErrNotFound) {
			t.Error("moved to another organisation, the link gives its text still")
		}
	})
}
