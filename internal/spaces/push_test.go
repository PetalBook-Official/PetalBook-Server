package spaces

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/connections/conntest"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// hookForge is a provider that can make webhooks, in memory.
type hookForge struct {
	*conntest.Fake
	mu      sync.Mutex
	hooks   map[string]connections.HookRequest // by the forge's id
	next    int
	noPerm  bool
	broken  bool
	creates int
	deletes []string
	tests   int
	// block, when set, is waited on inside CreateHook; entered is told it arrived.
	block   chan struct{}
	entered chan struct{}
	// testBlock, when set, is waited on inside TestHook; testEntered is told it arrived.
	testBlock   chan struct{}
	testEntered chan struct{}
}

func newHookForge(id string) *hookForge {
	return &hookForge{Fake: conntest.NewFake(id), hooks: map[string]connections.HookRequest{}}
}

func (h *hookForge) HookKind() string { return "gitlab" }

func (h *hookForge) TestHook(context.Context, *store.Remote, string) error {
	h.mu.Lock()
	h.tests++
	block, entered := h.testBlock, h.testEntered
	h.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if block != nil {
		<-block
	}
	return nil
}

func (h *hookForge) CreateHook(_ context.Context, _ *store.Remote, req connections.HookRequest) (string, error) {
	h.mu.Lock()
	block, entered := h.block, h.entered
	h.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if block != nil {
		<-block
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.creates++
	if h.broken {
		return "", errors.New("the forge is down")
	}
	if h.noPerm {
		return "", connections.ErrNoHookPermission
	}
	h.next++
	id := string(rune('0' + h.next))
	h.hooks[id] = req
	return id, nil
}

func (h *hookForge) DeleteHook(_ context.Context, _ *store.Remote, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deletes = append(h.deletes, id)
	delete(h.hooks, id)
	return nil
}

func (h *hookForge) count() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.hooks), h.creates
}

// coverForge is the provider GitHub is: it makes no hooks, and says whether the
// App's push events cover a repository.
type coverForge struct {
	*conntest.Fake
	mu      sync.Mutex
	covered bool
	err     error
	asked   int
}

func (c *coverForge) PushCovered(context.Context, *store.Remote) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	return c.covered, c.err
}

func (c *coverForge) set(covered bool, err error) {
	c.mu.Lock()
	c.covered, c.err = covered, err
	c.mu.Unlock()
}
func (c *coverForge) count() int { c.mu.Lock(); defer c.mu.Unlock(); return c.asked }

const pushURL = "https://notes.example.test"

// pushWorld is a manager that has a public address, a provider that makes
// hooks, and one space that follows a bare repository.
type pushWorld struct {
	*rm
	forge *hookForge
	gh    *coverForge
	in    Info
	h     *Handle
	bare  string
}

// newPushWorld opens the manager; follow says what the space's remote is made
// into after connecting: "" leaves it a plain token remote, "hook" a
// connection of a person through the forge, "app" one through GitHub's App.
func newPushWorld(t *testing.T, st *store.Store, follow string, mod ...func(*Options)) *pushWorld {
	t.Helper()
	forge := newHookForge("forge")
	gh := &coverForge{Fake: conntest.NewFake("github"), covered: true}
	reg := connections.NewRegistry(forge, gh)
	w := &pushWorld{forge: forge, gh: gh}
	w.rm = remoteManager(t, st, append([]func(*Options){func(o *Options) {
		o.Connections, o.PushURL, o.IdleAfter = reg, pushURL, 10*time.Minute
		o.AppPush = func(context.Context, string) bool { return true }
	}}, mod...)...)
	w.in, w.h = w.space("P")
	w.bare = bare(t)
	if _, err := w.m.Connect(ctx, w.h, tokenReq(w.bare)); err != nil {
		t.Fatal(err)
	}
	switch follow {
	case "hook":
		w.rewrite(t, `cred_type = 'connection', provider = 'forge', via = 'user', cred_user_id = 'U1', repo_id = 5`)
	case "app":
		w.rewrite(t, `cred_type = 'connection', provider = 'github', via = 'app', installation_id = 9, repo_id = 77`)
	case "ghuser":
		w.rewrite(t, `cred_type = 'connection', provider = 'github', via = 'user', cred_user_id = 'U1', repo_id = 77`)
	}
	return w
}

// rewrite changes the stored credential of the space's remote; the open space
// keeps the credential it was opened with.
func (w *pushWorld) rewrite(t *testing.T, set string) {
	t.Helper()
	if _, err := w.st.Q().Exec(ctx, `UPDATE remotes SET `+set+` WHERE space_id = ? AND role = 'content'`, w.in.ID); err != nil {
		t.Fatal(err)
	}
}

func (w *pushWorld) opening() *opening {
	w.m.mu.Lock()
	defer w.m.mu.Unlock()
	return w.m.open[w.in.ID]
}

func (w *pushWorld) push(row string) *store.RemotePush {
	w.t.Helper()
	p, err := store.GetRemotePush(ctx, w.st.Q(), w.in.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}

func (w *pushWorld) remoteRow() *store.Remote {
	w.t.Helper()
	r, err := store.GetRemote(ctx, w.st.Q(), w.in.ID, store.RoleContent)
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

// confirm plays the first good delivery of the space.
func (w *pushWorld) confirm() {
	w.t.Helper()
	if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/other", "x"); err != nil {
		w.t.Fatal(err)
	}
}

// made makes the hook (or the finding of coverage) the way a pull asks for it,
// and waits for it.
func (w *pushWorld) made() {
	w.t.Helper()
	w.m.pullIntervalOf(ctx, w.in.ID)
	w.m.WaitHooks()
}

// A burst of pushes is one pull of an open space; one that comes while the pull
// runs is one more, never lost.
func TestAPushWakesAnOpenSpaceOnceForABurst(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "")
		n := w.r.fetchCount()
		w.m.pullDue(ctx) // the first pull, which opening asks for
		first := w.r.fetchCount() - n
		n = w.r.fetchCount()
		for i := 0; i < 10; i++ {
			if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", "other"+string(rune('a'+i))); err != nil {
				t.Fatal(err)
			}
		}
		w.m.pullDue(ctx)
		if got := w.r.fetchCount() - n; got != 1 {
			t.Fatalf("a burst of ten pushes pulled %d times (the first pull took %d)", got, first)
		}
		n = w.r.fetchCount()
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n {
			t.Fatal("pulled again with nothing new")
		}
		// A push after that is a pull of its own.
		if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", "later"); err != nil {
			t.Fatal(err)
		}
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n+1 {
			t.Fatalf("%d", w.r.fetchCount()-n)
		}
		if p := w.push(""); p == nil || p.LastDelivery.IsZero() || !p.PushedAt.IsZero() {
			t.Fatalf("an open space is pulled, not marked: %+v", p)
		}
	})
}

// A space that is closed is not opened for a push: it is marked, and its next
// opening pulls as it always does.
func TestAPushOnlyMarksAClosedSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "")
		w.h.Release()
		w.clk.Advance(15 * time.Minute)
		w.m.Trim()
		if w.m.OpenCount() != 0 {
			t.Fatalf("%d open", w.m.OpenCount())
		}
		n := w.r.fetchCount()
		if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", "elsewhere"); err != nil {
			t.Fatal(err)
		}
		w.m.pullDue(ctx)
		if w.m.OpenCount() != 0 || w.r.fetchCount() != n {
			t.Fatalf("the space was opened or pulled: %d open, %d fetches", w.m.OpenCount(), w.r.fetchCount()-n)
		}
		p := w.push("")
		if p == nil || p.PushedAt.IsZero() || !p.PushedAt.Equal(w.clk.Now()) {
			t.Fatalf("not marked: %+v", p)
		}
		h2, err := w.m.Open(ctx, w.user, w.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Release()
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n+1 {
			t.Fatalf("the next opening did not pull: %d", w.r.fetchCount()-n)
		}
	})
}

// A push of a commit the server made itself pulls nothing; one of another
// branch is only a delivery.
func TestAPushTheServerMadeItselfOrToAnotherBranchPullsNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "")
		w.m.pullDue(ctx)
		if _, err := w.h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Tang"}}, Body: "v1\n"}); err != nil {
			t.Fatal(err)
		}
		tip := runGit(t, w.bare, "rev-parse", "main")
		n := w.r.fetchCount()
		if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", tip); err != nil {
			t.Fatal(err)
		}
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n {
			t.Fatalf("the server's own push pulled %d times", w.r.fetchCount()-n)
		}
		if p := w.push(""); p == nil || p.LastDelivery.IsZero() {
			t.Fatalf("the delivery was not noted: %+v", p)
		}
		if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/other", "x"); err != nil {
			t.Fatal(err)
		}
		if err := w.m.HookPush(ctx, w.in.ID, "refs/tags/v1", "x"); err != nil {
			t.Fatal(err)
		}
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n {
			t.Fatalf("another branch pulled %d times", w.r.fetchCount()-n)
		}
	})
}

// The App's push for a repository no space follows costs one lookup and
// answers nobody; for one that is followed, the spaces on that branch only.
func TestTheAppsPushWakesTheSpacesOfThatBranchOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "app")
		w.m.pullDue(ctx)
		n := w.r.fetchCount()
		if got, err := w.m.AppPush(ctx, "github", 123456, "refs/heads/main", "x"); err != nil || got != 0 {
			t.Fatalf("%d %v", got, err)
		}
		if got, err := w.m.AppPush(ctx, "github", 77, "refs/heads/other", "x"); err != nil || got != 0 {
			t.Fatalf("another branch: %d %v", got, err)
		}
		if got, err := w.m.AppPush(ctx, "github", 77, "refs/tags/v1", "x"); err != nil || got != 0 {
			t.Fatalf("a tag: %d %v", got, err)
		}
		w.m.pullDue(ctx)
		if p := w.push(""); w.r.fetchCount() != n || (p != nil && !p.LastDelivery.IsZero()) {
			t.Fatalf("something was done for pushes nobody follows: %d fetches, %+v", w.r.fetchCount()-n, p)
		}
		if got, err := w.m.AppPush(ctx, "github", 77, "refs/heads/main", "x"); err != nil || got != 1 {
			t.Fatalf("%d %v", got, err)
		}
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n+1 {
			t.Fatalf("%d", w.r.fetchCount()-n)
		}
	})
}

// A push that arrives while a pull runs is not lost: exactly one more pull
// follows it, however many such pushes there were.
func TestAPushArrivingDuringAPullQueuesExactlyOneMorePull(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "")
		w.clk.Advance(2 * time.Minute)
		hold, entered := make(chan struct{}), make(chan struct{}, 4)
		w.r.mu.Lock()
		w.r.hold, w.r.entered = hold, entered
		w.r.mu.Unlock()
		n := w.r.fetchCount()
		done := make(chan struct{})
		go func() { w.m.pullDue(ctx); close(done) }()
		<-entered // the pull is under way
		for i := 0; i < 5; i++ {
			if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", "during"+string(rune('a'+i))); err != nil {
				t.Fatal(err)
			}
		}
		close(hold)
		<-done
		w.r.mu.Lock()
		w.r.hold, w.r.entered = nil, nil
		w.r.mu.Unlock()
		if got := w.r.fetchCount() - n; got != 1 {
			t.Fatalf("%d fetches in the first round", got)
		}
		w.m.pullDue(ctx)
		if got := w.r.fetchCount() - n; got != 2 {
			t.Fatalf("five pushes during a pull queued %d more pulls, want exactly 1", got-1)
		}
		w.m.pullDue(ctx)
		if got := w.r.fetchCount() - n; got != 2 {
			t.Fatalf("a third pull: %d", got)
		}
	})
}

// A hook is made in the background when a pull finds the space has none, with a
// secret of its own kept sealed, and the forge is asked for a test delivery. Until a good
// delivery has been seen the space is not trusted: it polls at the interval and says so.
func TestAHookIsMadeAndTrustedOnlyAfterADeliveryIsSeen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		if n, c := w.forge.count(); n != 0 || c != 0 {
			t.Fatal("a hook before anything asked for one")
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
			t.Fatalf("a hook nobody has seen work: %v", iv)
		}
		w.m.WaitHooks()
		if n, c := w.forge.count(); n != 1 || c != 1 || w.forge.tests != 1 {
			t.Fatalf("%d hooks, %d tries, %d test deliveries asked", n, c, w.forge.tests)
		}
		p := w.push("")
		if p == nil || p.HookID == "" || p.Kind != "gitlab" || p.ForgeHook != "1" || p.SecretEnc == "" || p.Reason != "" || p.HookURL != pushURL+HookPathPrefix+p.HookID {
			t.Fatalf("%+v", p)
		}
		req := w.forge.hooks["1"]
		if req.URL != p.HookURL || req.Branch != "main" || len(req.Secret) != 64 || strings.Contains(p.SecretEnc, req.Secret) {
			t.Fatalf("%+v / %+v", req, p)
		}
		info, err := w.m.Hook(ctx, p.HookID)
		if err != nil || info.SpaceID != w.in.ID || info.Kind != "gitlab" || string(info.Secret) != req.Secret {
			t.Fatalf("%+v %v", info, err)
		}
		if _, err := w.m.Hook(ctx, "nobody"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		// Unconfirmed: the interval, and the reason.
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
			t.Fatalf("%v", iv)
		}
		if u := w.m.updatesOf(ctx, w.remoteRow(), w.push("")); u.Mode != UpdatesPoll || u.Reason != ReasonHookUnconfirm {
			t.Fatalf("%+v", u)
		}
		// The test delivery arrives: trusted, and polled every 30 minutes.
		w.confirm()
		u := w.m.updatesOf(ctx, w.remoteRow(), w.push(""))
		if u.Mode != UpdatesPush || u.Via != "hook" || u.LastDelivery.IsZero() {
			t.Fatalf("%+v", u)
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
			t.Fatalf("%v", iv)
		}
		// Not made again.
		w.made()
		if _, c := w.forge.count(); c != 1 {
			t.Fatalf("%d tries", c)
		}
	})
}

// A poll the interval asked for that finds commits no delivery announced marks
// the space silent: it polls at the interval, and says so, until the next good delivery.
func TestAPollThatFindsACommitNoDeliveryAnnouncedMakesTheSpaceSilent(t *testing.T) {
	t.Parallel()
	for _, follow := range []string{"hook", "app"} {
		t.Run(follow, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) { silentCase(t, st, follow) })
		})
	}
}

func silentCase(t *testing.T, st *store.Store, follow string) {
	{
		{
			w := newPushWorld(t, st, follow)
			w.made()
			if follow == "app" {
				if n, err := w.m.AppPush(ctx, "github", 77, "refs/heads/main", "x"); err != nil || n != 1 {
					t.Fatalf("%d %v", n, err)
				}
			} else {
				w.confirm()
			}
			w.clk.Advance(2 * time.Minute)
			w.m.pullDue(ctx) // the first pull; nothing new
			if u := w.m.updatesOf(ctx, w.remoteRow(), w.push("")); u.Mode != UpdatesPush {
				t.Fatalf("%s: %+v", follow, u)
			}
			next := func() time.Duration {
				e := w.opening()
				w.m.mu.Lock()
				defer w.m.mu.Unlock()
				return e.nextPull.Sub(w.clk.Now())
			}
			if d := next(); d < 24*time.Minute || d > 36*time.Minute {
				t.Fatalf("%s: next pull in %v", follow, d)
			}
			// Somebody pushes and the forge says nothing.
			push(t, w.bare, "Quiet.md", pageFile("01Q", "Quiet", "x\n"))
			w.clk.Advance(40 * time.Minute)
			w.m.pullDue(ctx)
			u := w.m.updatesOf(ctx, w.remoteRow(), w.push(""))
			if u.Mode != UpdatesPoll || u.Reason != ReasonHookSilent {
				t.Fatalf("%s: %+v", follow, u)
			}
			if d := next(); d < 48*time.Second || d > 72*time.Second {
				t.Fatalf("%s: a silent space is next pulled in %v", follow, d)
			}
			// A good delivery trusts it again.
			if follow == "app" {
				w.m.AppPush(ctx, "github", 77, "refs/heads/main", "y")
			} else {
				w.confirm()
			}
			if u := w.m.updatesOf(ctx, w.remoteRow(), w.push("")); u.Mode != UpdatesPush {
				t.Fatalf("%s: after a delivery: %+v", follow, u)
			}
			if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
				t.Fatalf("%s: %v", follow, iv)
			}
		}
	}
}

// A commit a pull finds because it was asked for (the space was opened, a push
// was announced) is no sign of a missed delivery.
func TestAPullThatWasNotScheduledNeverMakesASpaceSilent(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.made()
		w.confirm()
		push(t, w.bare, "Told.md", pageFile("01T", "Told", "x\n"))
		if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", "told"); err != nil {
			t.Fatal(err)
		}
		w.m.pullDue(ctx)
		if u := w.m.updatesOf(ctx, w.remoteRow(), w.push("")); u.Mode != UpdatesPush {
			t.Fatalf("%+v", u)
		}
	})
}

// A hook that could not be made for lack of right leaves the space polling and
// says why; a forge that could not be reached is asked again soon, a refusal after a day.
func TestWithoutPermissionForAHookTheSpacePollsAndIsAskedAgainADayLater(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.forge.broken = true
		w.made()
		if p := w.push(""); p != nil && (p.HookID != "" || p.Reason != "") {
			t.Fatal("a failure of the forge was taken for a refusal")
		}
		if _, c := w.forge.count(); c != 1 {
			t.Fatalf("%d", c)
		}
		w.made()
		if _, c := w.forge.count(); c != 1 {
			t.Fatal("tried again at once")
		}
		w.clk.Advance(11 * time.Minute)
		w.forge.broken, w.forge.noPerm = false, true
		w.made()
		p := w.push("")
		if p == nil || p.HookID != "" || p.Reason != store.PushNoPermission {
			t.Fatalf("%+v", p)
		}
		if u := w.m.updatesOf(ctx, w.remoteRow(), p); u.Mode != UpdatesPoll || u.Reason != ReasonNoPerm {
			t.Fatalf("%+v", u)
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
			t.Fatalf("%v", iv)
		}
		// Within the day it is not asked again.
		w.clk.Advance(23 * time.Hour)
		w.made()
		if _, c := w.forge.count(); c != 2 {
			t.Fatalf("asked %d times within a day", c)
		}
		// A day on it is, and the reason goes when the hook is made.
		w.clk.Advance(2 * time.Hour)
		w.forge.mu.Lock()
		w.forge.noPerm = false
		w.forge.mu.Unlock()
		w.made()
		p = w.push("")
		if n, c := w.forge.count(); c != 3 || n != 1 || p == nil || p.HookID == "" || p.Reason != "" {
			t.Fatalf("%d hooks, %d tries, %+v", n, c, p)
		}
	})
}

// A hook made for a public address that has changed since is made again, and
// the old one is deleted at the forge.
func TestAHookMadeForAnOlderPublicAddressIsMadeAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.made()
		w.confirm()
		old := w.push("")
		w.m.opt.PushURL = "https://other.example.test"
		w.made()
		now := w.push("")
		n, c := w.forge.count()
		if now == nil || now.HookID == old.HookID || now.HookURL != "https://other.example.test"+HookPathPrefix+now.HookID || n != 1 || c != 2 || len(w.forge.deletes) != 1 || w.forge.deletes[0] != old.ForgeHook {
			t.Fatalf("%d hooks, %d tries, deleted %v, %+v", n, c, w.forge.deletes, now)
		}
		// The new hook is a new one: unconfirmed until its own delivery.
		if u := w.m.updatesOf(ctx, w.remoteRow(), now); u.Mode != UpdatesPoll || u.Reason != ReasonHookUnconfirm {
			t.Fatalf("%+v", u)
		}
	})
}

// Coverage by the App: a space through an installation, or through a person's
// own connection to a repository the App is installed on, is trusted once a
// push of its repository has been announced; one where the App is not installed polls and says so.
func TestAGitHubSpaceIsCoveredOnlyWhereTheAppIsInstalledAndAfterAPushIsSeen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "app")
		view := func() Updates { return w.m.updatesOf(ctx, w.remoteRow(), w.push("")) }
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonHookUnconfirm {
			t.Fatalf("an installation nobody has heard from: %+v", u)
		}
		if _, err := w.m.AppPush(ctx, "github", 77, "refs/heads/main", "x"); err != nil {
			t.Fatal(err)
		}
		if u := view(); u.Mode != UpdatesPush || u.Via != "app" {
			t.Fatalf("%+v", u)
		}
		w.m.opt.AppPush = func(context.Context, string) bool { return false }
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonAppPushOff {
			t.Fatalf("%+v", u)
		}
		w.m.opt.AppPush = func(context.Context, string) bool { return true }

		// A person's own connection.
		w.rewrite(t, `via = 'user', cred_user_id = 'U1', installation_id = 0`)
		if err := store.DeleteRemotePush(ctx, w.st.Q(), w.in.ID); err != nil {
			t.Fatal(err)
		}
		w.gh.set(false, nil)
		w.made()
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonAppNotInstall {
			t.Fatalf("the App is not installed there: %+v", u)
		}
		if w.gh.count() != 1 || w.forge.creates != 0 {
			t.Fatal("GitHub makes no hooks, and the App was asked once")
		}
		// Within the day it is not asked again; a day on it is, and installed now.
		w.made()
		if w.gh.count() != 1 {
			t.Fatal("asked again at once")
		}
		w.clk.Advance(25 * time.Hour)
		w.gh.set(true, nil)
		w.made()
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonHookUnconfirm {
			t.Fatalf("installed, no push seen yet: %+v", u)
		}
		if _, err := w.m.AppPush(ctx, "github", 77, "refs/heads/main", "y"); err != nil {
			t.Fatal(err)
		}
		if u := view(); u.Mode != UpdatesPush || u.Via != "app" {
			t.Fatalf("%+v", u)
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
			t.Fatalf("%v", iv)
		}
	})
}

// Making a hook is a step of its own: a forge that is down delays no pull.
func TestAHookIsMadeInTheBackgroundAndNeverInThePullsWay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.forge.block, w.forge.entered = make(chan struct{}), make(chan struct{}, 1)
		w.clk.Advance(2 * time.Minute)
		n := w.r.fetchCount()
		done := make(chan struct{})
		go func() { w.m.pullDue(ctx); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the pull waited for the forge")
		}
		if w.r.fetchCount() != n+1 {
			t.Fatalf("%d fetches", w.r.fetchCount()-n)
		}
		<-w.forge.entered // the hook is being made, in the background
		close(w.forge.block)
		w.m.WaitHooks()
		if n, _ := w.forge.count(); n != 1 || w.push("") == nil || w.push("").HookID == "" {
			t.Fatalf("%d hooks", n)
		}
	})
}

// A hook being made while the remote is removed or replaced does not survive
// that: it is deleted at the forge and no row is kept.
func TestAHookMadeWhileTheRemoteIsRemovedDoesNotSurvive(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.forge.block, w.forge.entered = make(chan struct{}), make(chan struct{}, 1)
		w.m.pullIntervalOf(ctx, w.in.ID) // starts the hook
		<-w.forge.entered
		if err := w.m.Disconnect(ctx, w.h); err != nil {
			t.Fatal(err)
		}
		close(w.forge.block)
		w.m.WaitHooks()
		if n, _ := w.forge.count(); n != 0 || len(w.forge.deletes) != 1 || w.push("") != nil {
			t.Fatalf("%d hooks left, deleted %v, row %+v", n, w.forge.deletes, w.push(""))
		}
	})
}

// Removing the remote, replacing it, and deleting the space delete the hook at
// the forge, best effort.
func TestTheHookGoesWithTheRemoteReplacedRemovedOrTheSpaceDeleted(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, w *pushWorld){
		"replaced": func(t *testing.T, w *pushWorld) {
			if _, err := w.m.Connect(ctx, w.h, tokenReq(w.bare)); err != nil {
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, w *pushWorld) {
			if err := w.m.Disconnect(ctx, w.h); err != nil {
				t.Fatal(err)
			}
		},
		"space deleted": func(t *testing.T, w *pushWorld) {
			w.h.Release()
			if _, err := w.m.RecycleSpace(ctx, store.AllTenants(), w.in.ID, RecycleOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, act := range cases {
		t.Run(name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				w := newPushWorld(t, st, "hook")
				w.made()
				if n, _ := w.forge.count(); n != 1 {
					t.Fatalf("%d hooks made", n)
				}
				act(t, w)
				if n, _ := w.forge.count(); n != 0 || len(w.forge.deletes) != 1 {
					t.Fatalf("%d hooks left, deleted %v", n, w.forge.deletes)
				}
				if p := w.push(""); p != nil && p.HookID != "" {
					t.Fatalf("%+v", p)
				}
			})
		})
	}
}

// Without a public https address nothing is set up: every space polls, and no
// hook is made.
func TestWithoutAPublicHTTPSAddressNothingChanges(t *testing.T) {
	t.Parallel()
	for _, url := range []string{"", "http://notes.example.test"} {
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			w := newPushWorld(t, st, "hook", func(o *Options) { o.PushURL = url })
			if w.m.PushEnabled() {
				t.Fatal("enabled")
			}
			if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
				t.Fatalf("%v", iv)
			}
			w.m.WaitHooks()
			if _, creates := w.forge.count(); creates != 0 || w.push("") != nil {
				t.Fatal("a hook was made")
			}
			if u := w.m.updatesOf(ctx, w.remoteRow(), nil); u.Mode != UpdatesPoll || u.Reason != ReasonNoPublicURL {
				t.Fatalf("%+v", u)
			}
		})
	}
}

// How each kind of remote says it learns of changes.
func TestUpdatesSaysHowASpaceLearnsOfChanges(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "")
		view := func() Updates {
			v, err := w.m.Remote(ctx, w.h)
			if err != nil {
				t.Fatal(err)
			}
			return v.Updates
		}
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonPlainGit {
			t.Fatalf("a plain remote: %+v", u)
		}
		w.rewrite(t, `cred_type = 'connection', provider = 'github', via = 'app', installation_id = 9, repo_id = 77`)
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonHookUnconfirm {
			t.Fatalf("the App, no push seen: %+v", u)
		}
		w.m.opt.AppPush = func(context.Context, string) bool { return false }
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonAppPushOff {
			t.Fatalf("the App without push: %+v", u)
		}
		w.rewrite(t, `cred_type = 'connection', provider = 'forge', via = 'user', cred_user_id = 'U1', repo_id = 5`)
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonNoPerm {
			t.Fatalf("no hook yet: %+v", u)
		}
		w.made()
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonHookUnconfirm {
			t.Fatalf("a hook, no delivery: %+v", u)
		}
		w.confirm()
		if u := view(); u.Mode != UpdatesPush || u.Via != "hook" || u.LastDelivery.IsZero() {
			t.Fatalf("a hook: %+v", u)
		}
	})
}

// Making a hook holds the remote's lock only to read it again and store the
// hook: a test delivery that hangs at the forge does not hold up connecting,
// replacing or removing the remote.
func TestATestDeliveryThatHangsDoesNotBlockConnectingOrDisconnecting(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.forge.testBlock, w.forge.testEntered = make(chan struct{}), make(chan struct{}, 1)
		defer func() {
			select {
			case <-w.forge.testBlock:
			default:
				close(w.forge.testBlock)
			}
		}()
		w.m.pullIntervalOf(ctx, w.in.ID) // the hook is made in the background
		select {
		case <-w.forge.testEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("the test delivery was never asked for")
		}
		done := make(chan error, 1)
		go func() { _, err := w.m.Connect(ctx, w.h, tokenReq(w.bare)); done <- err }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("connecting waited for a test delivery that hangs")
		}
		close(w.forge.testBlock)
		w.m.WaitHooks()
	})
}
