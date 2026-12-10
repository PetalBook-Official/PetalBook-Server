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
}

func newHookForge(id string) *hookForge {
	return &hookForge{Fake: conntest.NewFake(id), hooks: map[string]connections.HookRequest{}}
}

func (h *hookForge) HookKind() string { return "gitlab" }

func (h *hookForge) CreateHook(_ context.Context, _ *store.Remote, req connections.HookRequest) (string, error) {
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

const pushURL = "https://notes.example.test"

// pushWorld is a manager that has a public address, a provider that makes
// hooks, and one space that follows a bare repository.
type pushWorld struct {
	*rm
	forge *hookForge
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
	reg := connections.NewRegistry(forge)
	w := &pushWorld{forge: forge}
	w.rm = remoteManager(t, st, append([]func(*Options){func(o *Options) {
		o.Connections, o.PushURL, o.IdleAfter = reg, pushURL, 10*time.Minute
		o.AppPush = func(context.Context) bool { return true }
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
		if got, err := w.m.AppPush(ctx, 123456, "refs/heads/main", "x"); err != nil || got != 0 {
			t.Fatalf("%d %v", got, err)
		}
		if got, err := w.m.AppPush(ctx, 77, "refs/heads/other", "x"); err != nil || got != 0 {
			t.Fatalf("another branch: %d %v", got, err)
		}
		if got, err := w.m.AppPush(ctx, 77, "refs/tags/v1", "x"); err != nil || got != 0 {
			t.Fatalf("a tag: %d %v", got, err)
		}
		w.m.pullDue(ctx)
		if p := w.push(""); w.r.fetchCount() != n || (p != nil && !p.LastDelivery.IsZero()) {
			t.Fatalf("something was done for pushes nobody follows: %d fetches, %+v", w.r.fetchCount()-n, p)
		}
		if got, err := w.m.AppPush(ctx, 77, "refs/heads/main", "x"); err != nil || got != 1 {
			t.Fatalf("%d %v", got, err)
		}
		w.m.pullDue(ctx)
		if w.r.fetchCount() != n+1 {
			t.Fatalf("%d", w.r.fetchCount()-n)
		}
	})
}

// A hook is made when a space starts following a remote that can have one, with
// a secret of its own kept sealed; the space is polled every 30 minutes instead
// of every interval; and the hook goes at the forge when the remote is replaced
// or removed.
func TestAHookIsMadeForASpaceAndDeletedWithItsRemote(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		r := w.remoteRow()
		if n, _ := w.forge.count(); n != 0 {
			t.Fatal("a hook before anything asked for one")
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
			t.Fatalf("a covered space is polled every %v", iv)
		}
		n, creates := w.forge.count()
		if n != 1 || creates != 1 {
			t.Fatalf("%d hooks, %d tries", n, creates)
		}
		p := w.push("")
		if p == nil || p.HookID == "" || p.Kind != "gitlab" || p.ForgeHook != "1" || p.SecretEnc == "" || p.Reason != "" {
			t.Fatalf("%+v", p)
		}
		req := w.forge.hooks["1"]
		if req.URL != pushURL+HookPathPrefix+p.HookID || req.Branch != "main" || len(req.Secret) != 64 || strings.Contains(p.SecretEnc, req.Secret) {
			t.Fatalf("%+v / %+v", req, p)
		}
		info, err := w.m.Hook(ctx, p.HookID)
		if err != nil || info.SpaceID != w.in.ID || info.Kind != "gitlab" || string(info.Secret) != req.Secret {
			t.Fatalf("%+v %v", info, err)
		}
		if _, err := w.m.Hook(ctx, "nobody"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		// Not made again.
		w.m.ensureHook(ctx, r)
		if _, creates := w.forge.count(); creates != 1 {
			t.Fatalf("%d tries", creates)
		}
		// Replacing the remote deletes the hook at the forge, and the space has
		// the new remote's (a plain token one: none).
		if _, err := w.m.Connect(ctx, w.h, tokenReq(w.bare)); err != nil {
			t.Fatal(err)
		}
		if n, _ := w.forge.count(); n != 0 || len(w.forge.deletes) != 1 {
			t.Fatalf("%d hooks left, deleted %v", n, w.forge.deletes)
		}
		if p := w.push(""); p != nil && p.HookID != "" {
			t.Fatalf("%+v", p)
		}
	})
}

// Removing the remote deletes the hook, best effort.
func TestDisconnectingDeletesTheHookAtTheForge(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.m.pullIntervalOf(ctx, w.in.ID)
		if n, _ := w.forge.count(); n != 1 {
			t.Fatalf("%d hooks", n)
		}
		if err := w.m.Disconnect(ctx, w.h); err != nil {
			t.Fatal(err)
		}
		if n, _ := w.forge.count(); n != 0 || len(w.forge.deletes) != 1 || w.push("") != nil {
			t.Fatalf("%d hooks, deleted %v, row %+v", n, w.forge.deletes, w.push(""))
		}
	})
}

// A credential that may not make hooks leaves the space polling, says why, and
// is not asked again; a forge that could not be reached is asked again later.
func TestWithoutPermissionForAHookTheSpacePollsAndSaysWhy(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.forge.broken = true
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
			t.Fatalf("%v", iv)
		}
		if p := w.push(""); p != nil && (p.HookID != "" || p.Reason != "") {
			t.Fatal("a failure of the forge was taken for a refusal")
		}
		if _, creates := w.forge.count(); creates != 1 {
			t.Fatalf("%d", creates)
		}
		w.m.pullIntervalOf(ctx, w.in.ID)
		if _, creates := w.forge.count(); creates != 1 {
			t.Fatal("tried again at once")
		}
		w.clk.Advance(11 * time.Minute)
		w.forge.broken, w.forge.noPerm = false, true
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
			t.Fatalf("%v", iv)
		}
		p := w.push("")
		if p == nil || p.HookID != "" || p.Reason != store.PushNoPermission {
			t.Fatalf("%+v", p)
		}
		if u := w.m.updatesOf(ctx, w.remoteRow(), p); u.Mode != UpdatesPoll || u.Reason != ReasonNoPerm {
			t.Fatalf("%+v", u)
		}
		w.clk.Advance(time.Hour)
		w.m.pullIntervalOf(ctx, w.in.ID)
		if _, creates := w.forge.count(); creates != 2 {
			t.Fatalf("asked %d times", creates)
		}
	})
}

// A hook that has had no good delivery for seven days while the server pushed
// to the space is not trusted until a delivery arrives.
func TestASilentHookFallsBackToTheIntervalUntilADeliveryArrives(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
			t.Fatalf("%v", iv)
		}
		// Seven quiet days in which the server pushed nothing prove nothing.
		w.clk.Advance(8 * 24 * time.Hour)
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
			t.Fatalf("a quiet hook with nothing pushed: %v", iv)
		}
		// The server pushes after those quiet days: a delivery should follow; until
		// one does the hook is not trusted.
		w.m.notePush(w.in.ID, "c1")
		u := w.m.updatesOf(ctx, w.remoteRow(), w.push(""))
		if u.Mode != UpdatesPoll || u.Reason != ReasonHookSilent {
			t.Fatalf("%+v", u)
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != time.Minute {
			t.Fatalf("%v", iv)
		}
		// A good delivery trusts it again.
		if err := w.m.HookPush(ctx, w.in.ID, "refs/heads/main", "elsewhere"); err != nil {
			t.Fatal(err)
		}
		u = w.m.updatesOf(ctx, w.remoteRow(), w.push(""))
		if u.Mode != UpdatesPush || u.LastDelivery.IsZero() || w.clk.Now().Sub(u.LastDelivery) != 0 {
			t.Fatalf("%+v", u)
		}
		if iv := w.m.pullIntervalOf(ctx, w.in.ID); iv != DefaultPushSafety {
			t.Fatalf("%v", iv)
		}
		// The server pushes three days later, and then no delivery comes for a
		// week: trusted just under seven days after the delivery, not after.
		w.clk.Advance(3 * 24 * time.Hour)
		w.m.notePush(w.in.ID, "c2")
		w.clk.Advance(4*24*time.Hour - time.Minute)
		if u := w.m.updatesOf(ctx, w.remoteRow(), w.push("")); u.Mode != UpdatesPush {
			t.Fatalf("%+v", u)
		}
		w.clk.Advance(2 * time.Minute)
		if u := w.m.updatesOf(ctx, w.remoteRow(), w.push("")); u.Mode != UpdatesPoll || u.Reason != ReasonHookSilent {
			t.Fatalf("%+v", u)
		}
	})
}

// A space told of pushes is next pulled about 30 minutes after a pull, not
// after the interval; a space that is not is as it was.
func TestACoveredSpaceIsPulledEveryThirtyMinutes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "app")
		w.clk.Advance(2 * time.Minute)
		w.m.pullDue(ctx)
		next := func() time.Duration {
			e := w.opening()
			w.m.mu.Lock()
			defer w.m.mu.Unlock()
			return e.nextPull.Sub(w.clk.Now())
		}
		if d := next(); d < 24*time.Minute || d > 36*time.Minute {
			t.Fatalf("next pull in %v", d)
		}
		// The App stops sending pushes: back to the interval.
		w.m.opt.AppPush = func(context.Context) bool { return false }
		w.clk.Advance(40 * time.Minute)
		w.m.pullDue(ctx)
		if d := next(); d < 48*time.Second || d > 72*time.Second {
			t.Fatalf("next pull in %v", d)
		}
	})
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
		if u := view(); u.Mode != UpdatesPush || u.Via != "app" {
			t.Fatalf("the App: %+v", u)
		}
		w.m.opt.AppPush = func(context.Context) bool { return false }
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonAppPushOff {
			t.Fatalf("the App without push: %+v", u)
		}
		w.rewrite(t, `cred_type = 'connection', provider = 'forge', via = 'user', cred_user_id = 'U1', repo_id = 5`)
		if u := view(); u.Mode != UpdatesPoll || u.Reason != ReasonNoPerm {
			t.Fatalf("no hook yet: %+v", u)
		}
		w.m.pullIntervalOf(ctx, w.in.ID)
		if u := view(); u.Mode != UpdatesPush || u.Via != "hook" || !u.LastDelivery.IsZero() {
			t.Fatalf("a hook: %+v", u)
		}
	})
}
