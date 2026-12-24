package spaces

// Push notifications (5.6, docs/api.md "Push notifications"): the forges tell
// the server of each push, an open space pulls at once, and polling is the
// safety net. Nothing here runs without a public https address.
//
// Where the pieces are:
//   - the wake (told): an open space is made due now (opening.pushed, nextPull)
//     and the pull loop is woken; pushes that arrive before the loop looks are
//     one pull, one that arrives while it pulls is one more. A closed or evicted
//     space is only marked (remote_pushes.pushed_at): its next opening pulls as
//     it always does.
//   - a push the server made itself (OnPush, opening.own) pulls nothing.
//   - the hooks of a space's own (ensureHook, dropHook) for the remotes that
//     can have one, and the reason there is none.
//   - the interval (pullIntervalOf): 30 minutes for a space that is told of
//     pushes, the flag's for the others: a hook or coverage nobody has seen work
//     (no good delivery yet) and one that missed commits (a poll found some no
//     delivery had announced) are not trusted.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// The safety net and its limits.
const (
	// DefaultPushSafety is how often a space told of pushes is polled anyway.
	DefaultPushSafety = 30 * time.Minute
	// HookPathPrefix is where the forges post (the hook's id follows).
	HookPathPrefix = "/api/hooks/"

	// hookRetryEvery is how long a forge that could not be reached waits for its
	// next try; refusalRetryEvery how long a refusal (no right to make hooks, the
	// App not installed) stands before it is tried again.
	hookRetryEvery     = 10 * time.Minute
	refusalRetryEvery  = 24 * time.Hour
	hookCallTimeout    = 15 * time.Second
	hookBackgroundWait = 45 * time.Second
	ownPushKept        = 8
)

// The modes and reasons of Updates.
const (
	UpdatesPush = "push"
	UpdatesPoll = "poll"

	ReasonNoPublicURL   = "no_public_url"
	ReasonNoPerm        = store.PushNoPermission
	ReasonPlainGit      = "plain_git"
	ReasonAppPushOff    = "app_push_off"
	ReasonAppNotInstall = store.PushAppNotInstalled
	ReasonHookUnconfirm = "hook_unconfirmed"
	ReasonHookSilent    = "hook_silent"
)

// Updates says how a space learns of changes made on its remote.
type Updates struct {
	Mode         string // UpdatesPush or UpdatesPoll
	Via          string // push: "app" or "hook"
	LastDelivery time.Time
	Reason       string // poll: why
}

// PushEnabled says push notifications are set up: the server has a public https address.
func (m *Manager) PushEnabled() bool {
	return m.single == nil && strings.HasPrefix(m.opt.PushURL, "https://")
}

func (m *Manager) pushSafety() time.Duration {
	if m.opt.PushSafety > 0 {
		return m.opt.PushSafety
	}
	return DefaultPushSafety
}

// hooker is the provider a remote goes through, when it can make hooks of its
// own (GitLab, Gitea).
func (m *Manager) hooker(r *store.Remote) connections.Hooker {
	if r.CredType != CredConnection || r.Via != connections.ViaUser {
		return nil
	}
	p, ok := m.opt.Connections.Get(providerOfRemote(r))
	if !ok {
		return nil
	}
	h, _ := p.(connections.Hooker)
	return h
}

// coverer is the provider whose own push events can cover a remote of a
// person's connection (GitHub: the App's, when it is installed on the repository).
func (m *Manager) coverer(r *store.Remote) connections.PushCoverer {
	if r.CredType != CredConnection || r.Via != connections.ViaUser {
		return nil
	}
	p, ok := m.opt.Connections.Get(providerOfRemote(r))
	if !ok {
		return nil
	}
	c, _ := p.(connections.PushCoverer)
	return c
}

func providerOfRemote(r *store.Remote) string {
	if r.Provider == "" {
		return store.ProviderGitHub
	}
	return r.Provider
}

// updatesOf is how a remote is told of pushes, from what is known now. p is
// the space's row of remote_pushes, nil when it has none. A space counts as told
// of pushes only after a good delivery has been seen for it (a test delivery
// asked of the forge, GitHub's ping, or the first push) and not after a poll
// found commits no delivery had announced.
func (m *Manager) updatesOf(ctx context.Context, r *store.Remote, p *store.RemotePush) Updates {
	poll := func(reason string) Updates {
		u := Updates{Mode: UpdatesPoll, Reason: reason}
		if p != nil {
			u.LastDelivery = p.LastDelivery
		}
		return u
	}
	pushed := func(via string) Updates {
		switch {
		case p == nil || p.LastDelivery.IsZero():
			return poll(ReasonHookUnconfirm)
		case p.Silent:
			return poll(ReasonHookSilent)
		}
		return Updates{Mode: UpdatesPush, Via: via, LastDelivery: p.LastDelivery}
	}
	if !m.PushEnabled() {
		return poll(ReasonNoPublicURL)
	}
	if r.CredType != CredConnection {
		return poll(ReasonPlainGit)
	}
	if m.isGitHub(r) {
		if m.opt.AppPush == nil || !m.opt.AppPush(ctx, providerOfRemote(r)) {
			return poll(ReasonAppPushOff)
		}
		if r.Via != connections.ViaApp {
			// A person's own connection: covered only where the App is installed.
			if m.coverer(r) == nil {
				return poll(ReasonPlainGit)
			}
			if p == nil || p.Kind != store.PushKindApp || p.Reason != "" {
				if p != nil && p.Reason != "" {
					return poll(p.Reason)
				}
				return poll(ReasonAppNotInstall)
			}
		}
		return pushed("app")
	}
	if m.hooker(r) == nil {
		return poll(ReasonPlainGit)
	}
	if p == nil || p.HookID == "" {
		// No hook yet, or none could be made: the reason is kept when it is known.
		if p != nil && p.Reason != "" {
			return poll(p.Reason)
		}
		return poll(ReasonNoPerm)
	}
	return pushed("hook")
}

func (m *Manager) isGitHub(r *store.Remote) bool { return m.githubProvider(providerOfRemote(r)) }

// githubProvider says whether the provider with the id is a GitHub (an App).
func (m *Manager) githubProvider(id string) bool {
	if id == store.ProviderGitHub {
		return true
	}
	p, ok := m.opt.Connections.Get(id)
	return ok && p.Descriptor().Type == "github"
}

// needsCover says the push state of the remote should be made (again) now: a
// hook or coverage nobody has made, a refusal a day old, or a hook made for a
// public address that has changed since.
func (m *Manager) needsCover(ctx context.Context, r *store.Remote, p *store.RemotePush) bool {
	hk, cv := m.hooker(r), m.coverer(r)
	if hk == nil && cv == nil {
		return false
	}
	if p == nil {
		return true
	}
	if hk != nil && p.HookID != "" {
		return p.HookURL != m.HookURL(ctx, r.SpaceID, p.HookID)
	}
	if hk != nil || p.Kind != store.PushKindApp {
		return p.Reason == "" || m.opt.Now().Sub(p.Created) >= refusalRetryEvery
	}
	return p.Reason != "" && m.opt.Now().Sub(p.Created) >= refusalRetryEvery
}

// pullIntervalOf is how long after a pull the space is pulled again: the safety
// net's for a space told of pushes, the flag's for every other. A hook or
// coverage that is missing is made in the background, never in the pull's way.
func (m *Manager) pullIntervalOf(ctx context.Context, id string) time.Duration {
	if !m.PushEnabled() {
		return m.opt.PullInterval
	}
	q := m.opt.Store.Q()
	r, err := store.GetRemote(ctx, q, id, store.RoleContent)
	if err != nil || !r.Connected() {
		return m.opt.PullInterval
	}
	p, err := store.GetRemotePush(ctx, q, id)
	if err != nil {
		p = nil
	}
	if m.needsCover(ctx, r, p) {
		m.ensureAsync(r)
	}
	if m.updatesOf(ctx, r, p).Mode == UpdatesPush {
		return max(m.pushSafety(), m.opt.PullInterval)
	}
	return m.opt.PullInterval
}

// --- being told ---------------------------------------------------------------------

// AppPush is a push event of the GitHub App: the spaces that follow the branch
// of the repository through an installation are told. A repository nobody
// follows costs one indexed lookup. It reports how many spaces it told.
func (m *Manager) AppPush(ctx context.Context, provider string, repoID int64, ref, after string) (int, error) {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" || m.single != nil {
		return 0, nil
	}
	ids, err := store.AppFollowers(ctx, m.opt.Store.Q(), provider, repoID, branch)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		m.told(ctx, id, after)
	}
	return len(ids), nil
}

// HookPush is a good delivery of a space's own hook. A push to another branch
// only counts as a delivery.
func (m *Manager) HookPush(ctx context.Context, id, ref, after string) error {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil {
		return err
	}
	if !r.Connected() {
		return nil
	}
	if ref != "refs/heads/"+r.Branch {
		return store.NoteDelivery(ctx, m.opt.Store.Q(), id, m.opt.Now(), false)
	}
	m.told(ctx, id, after)
	return nil
}

// told: the space's branch moved on the remote. A commit the server pushed
// itself pulls nothing; an open space is made due now; a closed one is marked.
func (m *Manager) told(ctx context.Context, id, after string) {
	own := m.ownPush(id, after)
	pulled := !own && m.wake(id)
	if err := store.NoteDelivery(ctx, m.opt.Store.Q(), id, m.opt.Now(), !own && !pulled); err != nil {
		m.log.Warn("could not record a push notification", "space", id, "error", err)
	}
}

// wake makes an open space with a remote due for its pull now and wakes the
// loop; it reports whether it did. Several wakes before the loop looks are one
// pull.
func (m *Manager) wake(id string) bool {
	m.mu.Lock()
	e := m.open[id]
	ok := false
	if e != nil && e.closing == nil {
		select {
		case <-e.done:
			if e.sp != nil {
				if _, has := e.sp.Remote(); has {
					e.pushed, e.scheduled, e.nextPull, ok = true, false, m.opt.Now(), true
				}
			}
		default:
		}
	}
	m.mu.Unlock()
	if ok {
		m.wakePull()
	}
	return ok
}

// ownPush reports whether the commit is one the server pushed itself.
func (m *Manager) ownPush(id, commit string) bool {
	if commit == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.open[id]; e != nil {
		for _, c := range e.own {
			if c == commit {
				return true
			}
		}
	}
	return false
}

// notePush is told (by the space's OnPush) of a push the server made: a
// delivery of that commit pulls nothing.
func (m *Manager) notePush(id, commit string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.open[id]
	if e == nil {
		return
	}
	if len(e.own) >= ownPushKept {
		e.own = append(e.own[:0], e.own[1:]...)
	}
	e.own = append(e.own, commit)
}

// noteMissed is told that a poll of the space found new commits that no
// delivery had announced: a space that had been told of pushes is not trusted
// until its next good delivery.
func (m *Manager) noteMissed(ctx context.Context, id string) {
	if !m.PushEnabled() {
		return
	}
	if was, err := store.NoteMissed(ctx, m.opt.Store.Q(), id); err != nil {
		m.log.Warn("could not record a missed push notification", "space", id, "error", err)
	} else if was {
		m.log.Info("a poll found commits no push notification had announced; the space polls at the interval until one arrives", "space", id)
	}
}

// --- the hooks of a space's own ------------------------------------------------------

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("spaces: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// randomHex is n random bytes as hex.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("spaces: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// HookURL is where a forge posts the deliveries of a space's hook: on its
// organisation's host when it has one (5.14), else the server's public address.
func (m *Manager) HookURL(ctx context.Context, spaceID, hookID string) string {
	base := m.opt.PushURL
	if m.opt.PushURLFor != nil {
		if u := m.opt.PushURLFor(ctx, spaceID); u != "" {
			base = u
		}
	}
	return strings.TrimRight(base, "/") + HookPathPrefix + hookID
}

// ensureAsync makes the space's hook (or finds out the App covers it) in a step
// of its own with its own timeout, so that a forge that is down delays no pull.
func (m *Manager) ensureAsync(r *store.Remote) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if m.hookTried == nil {
		m.hookTried = map[string]time.Time{}
	}
	if t, ok := m.hookTried[r.SpaceID]; ok && m.opt.Now().Sub(t) < hookRetryEvery {
		m.mu.Unlock()
		return
	}
	m.hookTried[r.SpaceID] = m.opt.Now()
	m.hookWG.Add(1)
	m.mu.Unlock()
	row := *r
	go func() {
		defer m.hookWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), hookBackgroundWait)
		defer cancel()
		m.ensureHook(ctx, &row, false)
	}()
}

// WaitHooks waits for the hooks being made in the background (tests, and Close).
func (m *Manager) WaitHooks() { m.hookWG.Wait() }

// sameRemote: the stored remote is still the one a hook was being made for.
func sameRemote(a, b *store.Remote) bool {
	return a.URL == b.URL && a.Branch == b.Branch && a.Provider == b.Provider && a.Via == b.Via &&
		a.CredUserID == b.CredUserID && a.RepoID == b.RepoID && a.InstallationID == b.InstallationID
}

// ensureHook makes the push state of a remote: a hook at the forge (GitLab,
// Gitea), or the finding that the App covers it (GitHub). A credential that
// may not make hooks is recorded (the space polls and says why, and the refusal
// is tried again after a day); a forge that could not be reached is tried again
// in ten minutes. held says the caller holds the space's remote lock (connecting); otherwise
// the remote is read again under it before anything is stored, so a hook made
// while the remote was replaced or removed does not survive that.
func (m *Manager) ensureHook(ctx context.Context, r *store.Remote, held bool) {
	if !m.PushEnabled() || !r.Connected() {
		return
	}
	q := m.opt.Store.Q()
	p, err := store.GetRemotePush(ctx, q, r.SpaceID)
	if errors.Is(err, store.ErrNotFound) {
		p, err = nil, nil
	}
	if err != nil || !m.needsCover(ctx, r, p) {
		return
	}
	hk, cv := m.hooker(r), m.coverer(r)
	if p != nil && p.HookID != "" && hk != nil {
		m.dropHook(ctx, r) // made for an address that is not the public one now
	}
	row := store.RemotePush{SpaceID: r.SpaceID, Created: m.opt.Now()}
	forgeID := ""
	switch {
	case hk != nil:
		box, err := m.box()
		if err != nil {
			return
		}
		hookID, secret := randomToken(24), randomHex(32)
		url := m.HookURL(ctx, r.SpaceID, hookID)
		cctx, cancel := context.WithTimeout(ctx, hookCallTimeout)
		forgeID, err = hk.CreateHook(cctx, r, connections.HookRequest{URL: url, Secret: secret, Branch: r.Branch})
		cancel()
		row.Kind = hk.HookKind()
		switch {
		case errors.Is(err, connections.ErrNoHookPermission):
			row.Reason = store.PushNoPermission
		case err != nil:
			m.log.Info("could not make a webhook for a space's remote; it polls and the hook is tried again later", "space", r.SpaceID, "error", err)
			return
		default:
			sealed, serr := box.Seal(r.SpaceID, "hook-secret", []byte(secret))
			if serr != nil {
				return
			}
			row.HookID, row.HookURL, row.ForgeHook, row.SecretEnc = hookID, url, forgeID, sealed
		}
	case cv != nil:
		covered, err := cv.PushCovered(ctx, r)
		if err != nil {
			m.log.Info("could not tell whether the push events cover a space's remote; it polls and is looked at again later", "space", r.SpaceID, "error", err)
			return
		}
		row.Kind = store.PushKindApp
		if !covered {
			row.Reason = store.PushAppNotInstalled
		}
	default:
		return
	}
	// The remote's lock is held only to read it again and store what was made, not
	// over the forge's answers (a test delivery that hangs holds up nothing).
	stored, err := func() (bool, error) {
		if !held {
			lk := m.remoteLock(r.SpaceID)
			lk.Lock()
			defer lk.Unlock()
			cur, err := store.GetRemote(ctx, q, r.SpaceID, store.RoleContent)
			if err != nil || !cur.Connected() || !sameRemote(cur, r) {
				return false, nil
			}
		}
		return true, store.PutRemotePush(ctx, q, row)
	}()
	if !stored || err != nil {
		if err != nil {
			m.log.Warn("could not store a space's webhook", "space", r.SpaceID, "error", err)
		}
		if forgeID != "" {
			m.deleteAtForge(ctx, hk, r, forgeID)
		}
		return
	}
	m.mu.Lock()
	delete(m.hookTried, r.SpaceID)
	m.mu.Unlock()
	if forgeID != "" {
		// Ask the forge for a test delivery: the hook is trusted once one arrives.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookCallTimeout)
		if err := hk.TestHook(cctx, r, forgeID); err != nil {
			m.log.Info("could not ask for a test delivery of a space's webhook", "space", r.SpaceID, "error", err)
		}
		cancel()
	}
}

func (m *Manager) deleteAtForge(ctx context.Context, hk connections.Hooker, r *store.Remote, forgeID string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookCallTimeout)
	defer cancel()
	if err := hk.DeleteHook(cctx, r, forgeID); err != nil {
		m.log.Info("could not delete a space's webhook at the forge", "space", r.SpaceID, "error", err)
	}
}

// dropHook deletes the space's hook at the forge (best effort: one that cannot
// be deleted answers 404 from then on and the forge gives up on it) and forgets
// what the space knew of pushes. old is the remote the hook was made on, with
// its credential.
func (m *Manager) dropHook(ctx context.Context, old *store.Remote) {
	if old == nil {
		return
	}
	q := m.opt.Store.Q()
	p, err := store.GetRemotePush(ctx, q, old.SpaceID)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err == nil && p.ForgeHook != "" {
		if hk := m.hooker(old); hk != nil {
			m.deleteAtForge(ctx, hk, old, p.ForgeHook)
		}
	}
	if err := store.DeleteRemotePush(ctx, q, old.SpaceID); err != nil {
		m.log.Warn("could not forget a space's webhook", "space", old.SpaceID, "error", err)
	}
	m.mu.Lock()
	delete(m.hookTried, old.SpaceID)
	m.mu.Unlock()
}

// HookInfo is what a delivery to a hook needs to be checked and used.
type HookInfo struct {
	SpaceID string
	Kind    string
	Secret  []byte
}

// Hook finds the hook a delivery names: one indexed read, and the secret
// opened. store.ErrNotFound for a hook nobody has.
func (m *Manager) Hook(ctx context.Context, hookID string) (*HookInfo, error) {
	if m.single != nil {
		return nil, store.ErrNotFound
	}
	p, err := store.GetRemotePushByHook(ctx, m.opt.Store.Q(), hookID)
	if err != nil {
		return nil, err
	}
	box, err := m.box()
	if err != nil {
		return nil, err
	}
	secret, err := box.Open(p.SpaceID, "hook-secret", p.SecretEnc)
	if err != nil {
		return nil, err
	}
	return &HookInfo{SpaceID: p.SpaceID, Kind: p.Kind, Secret: secret}, nil
}
