package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The welcome pages' copy (Core's docs/api.md, "Welcome pages"): what is copied and where, in one commit; once per
// account; what a template that is gone or too large gives; and the job that retries and marks only after the commit.

const (
	tplA = "01JD3K8Q7Z" // a page of the template, in a folder, with an attachment
	tplB = "01JD3K8Q80" // a page at the top, linking to A
)

var tplPic = []byte("\x89PNG welcome picture")

type welcomeFx struct {
	t     *testing.T
	st    *store.Store
	m     *Manager
	owner store.User
	tpl   string
	rule  atomic.Value // the template the rule answers with
	tries atomic.Int64
}

func newWelcomeFx(t *testing.T, st *store.Store) *welcomeFx {
	t.Helper()
	m := testManager(t, st)
	f := &welcomeFx{t: t, st: st, m: m, owner: addUser(t, st, "OWN", "owner")}
	m.welcomeWait = func(int) time.Duration { return 0 }
	m.SetWelcomeRule(func(_ context.Context, _ string, _ store.Welcome) (string, error) {
		f.tries.Add(1)
		return f.rule.Load().(string), nil
	})
	f.tpl = f.template("Welcome", 0)
	f.rule.Store(f.tpl)
	return f
}

// template makes a shared space with the two pages (A in a folder with a picture, B linking to it) and n more.
func (f *welcomeFx) template(name string, more int) string {
	f.t.Helper()
	info, err := f.m.Create(ctx, f.owner.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	h, err := f.m.Open(ctx, f.owner, info.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	stored := space.AssetName("pic.png", tplPic)
	items := []space.ImportPage{
		{ID: tplA, Folder: "Basics", Meta: page.Meta{{Key: "title", Value: "First steps"}},
			Body:   "Back to [Start](../Start.md \"" + tplB + "\").\n\n![pic](/assets/" + tplA + "/" + stored + ")\n",
			Assets: []space.ImportAsset{{Name: stored, Data: tplPic, Stored: true}}},
		{ID: tplB, Meta: page.Meta{{Key: "title", Value: "Start"}}, Body: "Go to [First steps](Basics/First%20steps.md \"" + tplA + "\").\n"},
	}
	for i := 0; i < more; i++ {
		items = append(items, space.ImportPage{Meta: page.Meta{{Key: "title", Value: "More " + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + itoa(i)}}, Body: "m\n"})
	}
	if _, _, err := h.Space.ImportCommitted(space.Author{Name: "Editor", Email: "e@example.test"}, "", items, "Seed the template"); err != nil {
		f.t.Fatal(err)
	}
	return info.ID
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for ; n > 0; n /= 10 {
		s = string(rune('0'+n%10)) + s
	}
	return s
}

// person makes an account with its personal space, as signing up does.
func (f *welcomeFx) person(id, username string) (store.User, string) {
	f.t.Helper()
	u := addUser(f.t, f.st, id, username)
	stg, err := f.m.Stage("My notes", IdentityOf(u))
	if err != nil {
		f.t.Fatal(err)
	}
	now := time.Now()
	if err := store.InsertSpace(ctx, f.st.Q(), store.DefaultTenantID, stg.ID(), stg.Name(), u.ID, "", now); err != nil {
		f.t.Fatal(err)
	}
	if err := store.AddMember(ctx, f.st.Q(), stg.ID(), u.ID, "owner", now); err != nil {
		f.t.Fatal(err)
	}
	stg.Commit(u.ID)
	return u, stg.ID()
}

// run queues the job for the person and waits until the runner is idle.
func (f *welcomeFx) run(u store.User, lang string) {
	f.t.Helper()
	if err := f.m.EnqueueWelcome(ctx, u.ID, lang); err != nil {
		f.t.Fatal(err)
	}
	f.idle()
}

func (f *welcomeFx) idle() {
	f.t.Helper()
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := f.m.runner().WaitIdle(c); err != nil {
		f.t.Fatal(err)
	}
}

func (f *welcomeFx) until(cond func() bool) {
	f.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	f.t.Fatal("timed out waiting")
}

// settle commits what the personal space has waiting (its start-up files), so that a count of commits
// before the copy is the number the copy adds to.
func (f *welcomeFx) settle(u store.User) {
	f.t.Helper()
	sp, release, err := f.m.OpenPersonal(ctx, u.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	if err := sp.Flush(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *welcomeFx) given(u store.User) bool {
	f.t.Helper()
	w, err := store.GetWelcome(ctx, f.st.Q(), u.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return !w.Given.IsZero()
}

func (f *welcomeFx) rootOf(spaceID string) string {
	f.t.Helper()
	sp, release, err := f.m.Acquire(ctx, spaceID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	return sp.Root()
}

func (f *welcomeFx) pagesOf(u store.User) []string {
	f.t.Helper()
	sp, release, err := f.m.OpenPersonal(ctx, u.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	_ = sp.Flush()
	var out []string
	for _, id := range []string{tplA, tplB} {
		if p, err := sp.Get(id); err == nil {
			out = append(out, p.Path)
		}
	}
	return out
}

// commitCount is how many commits the repository has (0 before the first).
func commitCount(root string) int {
	return len(strings.Fields(runGitQuiet(root, "log", "--format=%h")))
}

func TestWelcomeCopiesPagesFoldersAndAttachmentsInOneCommit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, personal := f.person("P1", "pat")
		f.settle(u)
		root := f.rootOf(personal)
		before := commitCount(root)
		f.run(u, "en")
		if !f.given(u) {
			t.Fatal("welcome_given is not set after the copy")
		}
		if got := f.pagesOf(u); len(got) != 2 || got[0] != "Getting started/Basics/First steps.md" || got[1] != "Getting started/Start.md" {
			t.Fatalf("pages: %q", got)
		}
		// One commit of the service, with a plain message, and none of the template's history.
		after := commitCount(root)
		if after != before+1 {
			t.Fatalf("commits %d -> %d: %s", before, after, runGit(t, root, "log", "--format=%an|%s"))
		}
		if got := runGit(t, root, "log", "-1", "--format=%an <%ae>|%cn|%B"); !strings.HasPrefix(got, "Svc <svc@example.test>|Svc|Add the welcome pages") ||
			strings.Contains(got, "Editor") || strings.Contains(got, "Seed the template") || strings.Contains(strings.ToLower(got), "claude") {
			t.Fatalf("the commit: %q", got)
		}
		if got := runGit(t, root, "log", "--format=%s"); strings.Contains(got, "Seed") {
			t.Fatalf("the template's history was copied: %q", got)
		}
		// The attachment is there at the address the page names, and the pages link to each other.
		stored := space.AssetName("pic.png", tplPic)
		data, err := os.ReadFile(filepath.Join(root, "assets", tplA, stored))
		if err != nil || string(data) != string(tplPic) {
			t.Fatalf("the attachment: %v", err)
		}
		sp, release, _ := f.m.OpenPersonal(ctx, u.ID)
		defer release()
		if links, err := sp.Links(tplB); err != nil || len(links) != 1 || links[0].Target == nil || links[0].Target.ID != tplA {
			t.Fatalf("%+v %v", links, err)
		}
		// The person is no member of the template, and the template is untouched.
		if _, err := f.m.Open(ctx, u, f.tpl); err == nil {
			t.Fatal("the copy made the person a member of the template")
		}
		if n := strings.Count(runGit(t, f.rootOf(f.tpl), "log", "--format=%s"), "\n"); n > 3 {
			t.Fatalf("the template gained commits: %d", n)
		}
	})
}

func TestWelcomeFolderIsNamedByTheLanguage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		zh, _ := f.person("P2", "zhang")
		en, _ := f.person("P3", "evan")
		fr, _ := f.person("P4", "marie")
		f.run(zh, "zh-Hans")
		f.run(en, "en")
		f.run(fr, "")
		if got := f.pagesOf(zh); len(got) != 2 || !strings.HasPrefix(got[0], "开始使用/") {
			t.Fatalf("zh: %q", got)
		}
		if got := f.pagesOf(en); len(got) != 2 || !strings.HasPrefix(got[0], "Getting started/") {
			t.Fatalf("en: %q", got)
		}
		if got := f.pagesOf(fr); len(got) != 2 || !strings.HasPrefix(got[0], "Getting started/") {
			t.Fatalf("no language: %q", got)
		}
	})
}

func TestWelcomeIsGivenOnceAndADeletedCopyNeverComesBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, _ := f.person("P5", "once")
		f.run(u, "en")
		sp, release, err := f.m.OpenPersonal(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{tplA, tplB} {
			if err := sp.Delete(space.Author{}, id); err != nil {
				t.Fatal(err)
			}
		}
		_ = sp.Flush()
		release()
		asked := f.tries.Load()
		// Neither another job nor a sign-in brings it back.
		f.run(u, "en")
		f.m.WelcomeSignedIn(ctx, u.ID, "en")
		time.Sleep(300 * time.Millisecond)
		f.idle()
		if got := f.pagesOf(u); len(got) != 0 {
			t.Fatalf("a deleted copy came back: %q", got)
		}
		if f.tries.Load() != asked {
			t.Fatal("the rule was asked again for an account that was dealt with")
		}
		if due, _ := store.WelcomeDue(ctx, st.Q(), u.ID); due {
			t.Fatal("still due")
		}
	})
}

func TestWelcomeWithNoTemplateOrAMissingOneGivesNothingAndIsMarked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		none, _ := f.person("P6", "none")
		gone, _ := f.person("P7", "gone")
		f.rule.Store("")
		f.run(none, "en")
		f.rule.Store("01JD3K8Q9Z") // no such space
		f.run(gone, "en")
		for _, u := range []store.User{none, gone} {
			if !f.given(u) {
				t.Fatalf("%s: nothing to give must still set welcome_given", u.Username)
			}
			if got := f.pagesOf(u); len(got) != 0 {
				t.Fatalf("%s got %q", u.Username, got)
			}
		}
	})
}

func TestWelcomeSkipsATemplateOverTheCaps(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		big := f.template("Big", WelcomeMaxPages-1) // 2 + 199 = 201 pages
		f.rule.Store(big)
		size, err := f.m.MeasureWelcome(ctx, big)
		if err != nil || !size.TooLarge || size.Pages != WelcomeMaxPages+1 {
			t.Fatalf("%+v %v", size, err)
		}
		u, _ := f.person("P8", "big")
		f.run(u, "en")
		if !f.given(u) || len(f.pagesOf(u)) != 0 {
			t.Fatalf("an over-cap template was copied or the account not marked")
		}
		// The bytes cap, at a small value: counted once for a file two pages name, never for one no page uses.
		f.m.welcomeMaxBytes = int64(len(tplPic)) - 1
		f.rule.Store(f.tpl)
		u2, _ := f.person("P9", "bytes")
		f.run(u2, "en")
		if !f.given(u2) || len(f.pagesOf(u2)) != 0 {
			t.Fatal("a template with too many bytes was copied")
		}
		f.m.welcomeMaxBytes = int64(len(tplPic))
		size, err = f.m.MeasureWelcome(ctx, f.tpl)
		if err != nil || size.TooLarge || size.Pages != 2 || size.Bytes != int64(len(tplPic)) {
			t.Fatalf("%+v %v", size, err)
		}
	})
}

func TestWelcomeMeasureOfAMissingSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		if _, err := f.m.MeasureWelcome(ctx, "01JD3K8Q9Z"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

func TestWelcomeFailureIsRetriedThenMarkedAfterTheCommit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, personal := f.person("P10", "retry")
		f.settle(u)
		root := f.rootOf(personal)
		before := commitCount(root)
		var fails atomic.Int64
		f.m.welcomeFault = func(step string) error {
			if step == "write" && fails.Add(1) <= 2 {
				return errors.New("the disk is full")
			}
			return nil
		}
		f.run(u, "en")
		if fails.Load() != 3 {
			t.Fatalf("the write was tried %d times, want 3 (two failures, one success)", fails.Load())
		}
		if !f.given(u) || len(f.pagesOf(u)) != 2 {
			t.Fatal("not given after the retry worked")
		}
		if after := commitCount(root); after != before+1 {
			t.Fatalf("%d commits became %d", before, after)
		}
	})
}

func TestWelcomeGivesUpAfterThreeTriesAndIsNotMarked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, _ := f.person("P11", "stuck")
		var n atomic.Int64
		f.m.welcomeFault = func(step string) error {
			if step == "write" {
				n.Add(1)
				return errors.New("the personal space is away")
			}
			return nil
		}
		f.run(u, "en")
		if n.Load() != 3 {
			t.Fatalf("%d tries in one job, want 3", n.Load())
		}
		w, _ := store.GetWelcome(ctx, st.Q(), u.ID)
		if !w.Given.IsZero() || w.Tries != 1 {
			t.Fatalf("%+v: a copy that failed must not be marked, and one failed job is counted once", w)
		}
		if due, _ := store.WelcomeDue(ctx, st.Q(), u.ID); !due {
			t.Fatal("one failed job must not end the tries")
		}
		// The next sign-in tries again, and works.
		f.m.welcomeFault = nil
		f.run(u, "en")
		if !f.given(u) || len(f.pagesOf(u)) != 2 {
			t.Fatal("the later job did not give it")
		}
	})
}

func TestWelcomeThatCommittedButWasNotMarkedIsMarkedWithoutCopyingAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, personal := f.person("P12", "mark")
		f.settle(u)
		root := f.rootOf(personal)
		before := commitCount(root)
		var marks atomic.Int64
		f.m.welcomeFault = func(step string) error {
			if step == "mark" && marks.Add(1) == 1 {
				return errors.New("the database went away")
			}
			return nil
		}
		f.run(u, "en")
		if !f.given(u) {
			t.Fatal("not marked after the retry")
		}
		if after := commitCount(root); after != before+1 {
			t.Fatalf("a committed copy was made again: %d commits became %d", before, after)
		}
		if got := f.pagesOf(u); len(got) != 2 {
			t.Fatalf("%q", got)
		}
	})
}

func TestWelcomeSkipsADisabledOrDeletedAccount(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, _ := f.person("P13", "off")
		if _, err := st.Q().Exec(ctx, `UPDATE users SET disabled = 1 WHERE id = ?`, u.ID); err != nil {
			t.Fatal(err)
		}
		f.run(u, "en")
		if f.given(u) || f.tries.Load() != 0 {
			t.Fatal("a disabled account was dealt with")
		}
	})
}

func TestWelcomeSignedInQueuesOnlyForAnAccountThatIsDue(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u, _ := f.person("P14", "first")
		f.m.WelcomeSignedIn(ctx, u.ID, "zh-CN, en;q=0.5")
		f.until(func() bool { return f.given(u) })
		f.idle()
		if got := f.pagesOf(u); len(got) != 2 || !strings.HasPrefix(got[0], "开始使用/") {
			t.Fatalf("%q", got)
		}
		asked := f.tries.Load()
		f.m.WelcomeSignedIn(ctx, u.ID, "en")
		time.Sleep(300 * time.Millisecond) // the sign-in's work is in the background: give it the time a job would need
		f.idle()
		if f.tries.Load() != asked {
			t.Fatal("a second sign-in queued a job")
		}
	})
}
