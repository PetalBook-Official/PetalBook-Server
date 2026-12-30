package spaces_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// These tests are the drafts sweeper's, run against the server's accounts: who
// may still write, and who a draft is credited to. They live here because the
// drafts package is shared with the engine and may not import the server.

var ctx = context.Background()

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// The drafts package's own limits, by its names for them, so that a change
// there changes these tests with it: how many due drafts one sweep takes, and
// how long a draft whose author may no longer write is put off.
const (
	batch       = drafts.SweepBatch
	deniedRetry = drafts.DeniedRetry
)

func gitLog(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "log", "--format=%an|%s").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// sharedFixture is a shared space of accounts mode with an owner and an editor
// who has typed a draft that is due.
type sharedFixture struct {
	t      *testing.T
	st     *store.Store
	mgr    *spaces.Manager
	svc    *drafts.Service
	clk    *clock
	owner  store.User
	editor store.User
	space  string
	page   string
}

func newShared(t *testing.T, st *store.Store, mod ...func(*spaces.Options)) *sharedFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir, err := os.MkdirTemp("", "petalbook-drafts-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	opt := spaces.Options{Store: st, DataDir: filepath.Join(dir, "data"), Committer: "Svc <svc@example.test>", CloseWait: 200 * time.Millisecond, CommitIdle: time.Hour, CommitMax: time.Hour}
	for _, f := range mod {
		f(&opt)
	}
	mgr, err := spaces.NewAccounts(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	clk := &clock{t: time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)}
	svc, err := drafts.New(ctx, st, mgr, drafts.Config{Now: clk.now}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetDraftRefs(svc.AssetRefs)
	f := &sharedFixture{t: t, st: st, mgr: mgr, svc: svc, clk: clk}
	f.owner = f.user("U1", "owner")
	f.editor = f.user("U2", "editor")
	info, err := mgr.Create(ctx, f.owner.ID, "Team")
	if err != nil {
		t.Fatal(err)
	}
	f.space = info.ID
	h := f.open(f.owner)
	defer h.Release()
	if _, err := mgr.AddMember(ctx, h, "", f.editor.Username, perm.Editor); err != nil {
		t.Fatal(err)
	}
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "P"}}, Body: "base\n"})
	if err != nil {
		t.Fatal(err)
	}
	f.page = p.ID
	// The editor's draft, due once the clock has moved on.
	eh := f.open(f.editor)
	defer eh.Release()
	if _, err := svc.Put(ctx, eh.Space, f.space, f.editor.ID, p.ID, "", p.Rev, page.Meta{{Key: "title", Value: "P"}}, "typed by the editor\n"); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(drafts.DefaultMax + time.Second)
	return f
}

func (f *sharedFixture) user(id, name string) store.User {
	u := store.User{ID: id, Username: name, Name: name, Role: "member", Created: time.Now()}
	if err := store.InsertUser(ctx, f.st.Q(), u); err != nil {
		f.t.Fatal(err)
	}
	return u
}

func (f *sharedFixture) open(u store.User) *spaces.Handle {
	f.t.Helper()
	h, err := f.mgr.Open(ctx, u, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *sharedFixture) body() string {
	f.t.Helper()
	h := f.open(f.owner)
	defer h.Release()
	p, err := h.Space.Get(f.page)
	if err != nil {
		f.t.Fatal(err)
	}
	return p.Body
}

func (f *sharedFixture) setRole(role string) {
	f.t.Helper()
	h := f.open(f.owner)
	defer h.Release()
	if _, err := f.mgr.SetMemberRole(ctx, h, "", f.editor.ID, role); err != nil {
		f.t.Fatal(err)
	}
}

func TestSweeperDoesNotApplyADraftOfARemovedMember(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st)
		h := f.open(f.owner)
		if err := f.mgr.RemoveMember(ctx, f.owner, h, f.editor.ID); err != nil {
			t.Fatal(err)
		}
		h.Release()
		r := f.svc.Sweep(ctx)
		if r.Applied != 0 || f.body() != "base\n" {
			t.Fatalf("a removed member's draft was applied: %+v %q", r, f.body())
		}
		// Kept, for "petalbook draft list" and "export", not deleted.
		if _, _, err := store.PageDrafts(ctx, st.Q(), f.space, f.page); err != nil {
			t.Fatal(err)
		}
		ds, _, _ := store.PageDrafts(ctx, st.Q(), f.space, f.page)
		if len(ds) != 1 {
			t.Fatalf("%d drafts kept", len(ds))
		}
		// And not tried again at once: the next sweep finds nothing due.
		if due, _ := store.DueDrafts(ctx, st.Q(), f.clk.t, 10); len(due) != 0 {
			t.Fatalf("the sweeper would spin on it: %d due", len(due))
		}
	})
}

func TestSweeperDoesNotApplyADraftOfAViewerUntilPromotedAgain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st)
		f.setRole(perm.Viewer)
		if r := f.svc.Sweep(ctx); r.Applied != 0 || f.body() != "base\n" {
			t.Fatalf("a viewer's draft was applied: %+v %q", r, f.body())
		}
		f.setRole(perm.Editor)
		f.clk.t = f.clk.t.Add(deniedRetry + time.Second)
		if r := f.svc.Sweep(ctx); r.Applied != 1 || f.body() != "typed by the editor\n" {
			t.Fatalf("the draft was not applied after the role came back: %+v %q", r, f.body())
		}
	})
}

func TestSweeperDoesNotApplyADraftOfADisabledUser(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st)
		if err := store.SetDisabled(ctx, st.Q(), f.editor.ID, true); err != nil {
			t.Fatal(err)
		}
		if r := f.svc.Sweep(ctx); r.Applied != 0 || f.body() != "base\n" {
			t.Fatalf("a disabled user's draft was applied: %+v %q", r, f.body())
		}
	})
}

// A change to the user (here: disabled) reaches the sweeper at once, not after
// the minute the user is cached for.
func TestSweeperSeesAUserChangeOnTheNextSweep(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st)
		if ok, err := f.mgr.MayWrite(ctx, f.editor.ID, f.space, ""); err != nil || !ok { // fills the cache
			t.Fatal(ok, err)
		}
		if err := store.SetDisabled(ctx, st.Q(), f.editor.ID, true); err != nil {
			t.Fatal(err)
		}
		f.editor.Disabled = true
		f.mgr.UserChanged(ctx, f.editor)
		if r := f.svc.Sweep(ctx); r.Applied != 0 || r.Denied != 1 || f.body() != "base\n" {
			t.Fatalf("%+v %q", r, f.body())
		}
	})
}

// Many refused drafts, older than the one that can be applied, do not hold it
// back: a sweep goes on to further batches while they fill the window.
func TestRefusedDraftsDoNotStarveOthers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st)
		n := 3 * batch
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("X%03d", i)
			f.user(id, "gone"+id)
			if _, err := st.Q().Exec(ctx, `INSERT INTO drafts(space_id, page_id, user_id, version, base_rev, meta, body, created, updated, held, due)
				SELECT space_id, page_id, ?, 'v', base_rev, meta, body, created, updated, 0, due - 1000 FROM drafts WHERE user_id = ?`, id, f.editor.ID); err != nil {
				t.Fatal(err)
			}
		}
		r := f.svc.Sweep(ctx)
		if r.Denied != n || r.Applied != 1 || f.body() != "typed by the editor\n" {
			t.Fatalf("%+v %q", r, f.body())
		}
	})
}

// The sweeper writes a draft as the person whose draft it is, not as the
// space's owner and not as whoever else is in the space.
func TestSweeperWritesADraftAsItsUser(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is not installed")
		}
		ann := store.User{ID: "u-ann", Username: "ann", Name: "Ann Lee", Email: "ann@example.test", Role: "member", Created: time.Now()}
		bo := store.User{ID: "u-bo", Username: "bo", Name: "Bo Chen", Email: "bo@example.test", Role: "member", Created: time.Now()}
		for _, u := range []store.User{ann, bo} {
			if err := store.InsertUser(ctx, st.Q(), u); err != nil {
				t.Fatal(err)
			}
		}
		mgr, err := spaces.NewAccounts(spaces.Options{Store: st, DataDir: filepath.Join(t.TempDir(), "data"), Committer: "Svc <svc@example.test>", CloseWait: 200 * time.Millisecond, CommitIdle: time.Hour, CommitMax: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { mgr.Close() })
		info, err := mgr.Create(ctx, ann.ID, "Team")
		if err != nil {
			t.Fatal(err)
		}
		h, err := mgr.Open(ctx, ann, info.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		sp := h.Space
		if _, err := mgr.AddMember(ctx, h, "", bo.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		clk := &clock{t: time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)}
		svc, err := drafts.New(ctx, st, mgr, drafts.Config{Now: clk.now}, nil)
		if err != nil {
			t.Fatal(err)
		}
		mk := func(title string) *space.Page {
			p, err := sp.Create(mgr.AuthorOf(ann), space.CreateInput{Meta: page.Meta{{Key: "title", Value: title}}, Body: "x\n"})
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		pa, pb := mk("ForAnn"), mk("ForBo")
		if err := sp.Flush(); err != nil {
			t.Fatal(err)
		}
		put := func(u store.User, p *space.Page, body string) {
			if _, err := svc.Put(ctx, sp, info.ID, u.ID, p.ID, "", p.Rev, page.Meta{{Key: "title", Value: p.Meta.String("title")}}, body); err != nil {
				t.Fatal(err)
			}
		}
		put(ann, pa, "ann writes\n")
		put(bo, pb, "bo writes\n")
		clk.t = clk.t.Add(3 * time.Minute)
		if res := svc.Sweep(ctx); res.Applied != 2 {
			t.Fatalf("%+v", res)
		}
		if err := sp.Flush(); err != nil {
			t.Fatal(err)
		}
		log := gitLog(t, sp.Root())
		if !strings.HasPrefix(log, "Bo Chen|Edit ForBo\nAnn Lee|Edit ForAnn\n") && !strings.HasPrefix(log, "Ann Lee|Edit ForAnn\nBo Chen|Edit ForBo\n") {
			t.Fatalf("%s", log)
		}
	})
}

// In single-user mode a draft is written as the space's own author, as before.
func TestSweeperInSingleModeUsesTheSpacesAuthor(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is not installed")
		}
		sp, err := space.Open(space.Options{Root: filepath.Join(t.TempDir(), "s"), CommitIdle: time.Hour, CommitMax: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sp.Close() })
		mgr, err := spaces.NewSingle(ctx, st, sp, nil)
		if err != nil {
			t.Fatal(err)
		}
		clk := &clock{t: time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)}
		svc, err := drafts.New(ctx, st, mgr, drafts.Config{Now: clk.now}, nil)
		if err != nil {
			t.Fatal(err)
		}
		p, err := sp.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Solo"}}, Body: "one\n"})
		if err != nil {
			t.Fatal(err)
		}
		sp.Flush()
		if _, err := svc.Put(ctx, sp, spaces.SingleID, store.LocalUserID, p.ID, "", p.Rev, page.Meta{{Key: "title", Value: "Solo"}}, "two\n"); err != nil {
			t.Fatal(err)
		}
		clk.t = clk.t.Add(3 * time.Minute)
		if res := svc.Sweep(ctx); res.Applied != 1 {
			t.Fatalf("%+v", res)
		}
		sp.Flush()
		if log := gitLog(t, sp.Root()); !strings.HasPrefix(log, "PetalBook|Edit Solo\n") {
			t.Fatalf("%s", log)
		}
	})
}
