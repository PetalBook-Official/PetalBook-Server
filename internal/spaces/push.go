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
//   - the interval (pullIntervalOf): 30 minutes for a covered space, the
//     flag's for the others and for a hook that has gone silent.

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
	// DefaultPushSilent is how long a hook may have had no good delivery, while
	// the server itself pushed to the space, before it is not trusted.
	DefaultPushSilent = 7 * 24 * time.Hour
	// HookPathPrefix is where the forges post (the hook's id follows).
	HookPathPrefix = "/api/hooks/"

	serverPushNoteEvery = time.Hour
	hookRetryEvery      = 10 * time.Minute
	hookCallTimeout     = 15 * time.Second
	ownPushKept         = 8
)

// The modes and reasons of Updates.
const (
	UpdatesPush = "push"
	UpdatesPoll = "poll"

	ReasonNoPublicURL = "no_public_url"
	ReasonNoPerm      = store.PushNoPermission
	ReasonPlainGit    = "plain_git"
	ReasonAppPushOff  = "app_push_off"
	ReasonHookSilent  = "hook_silent"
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

func (m *Manager) pushSilent() time.Duration {
	if m.opt.PushSilent > 0 {
		return m.opt.PushSilent
	}
	return DefaultPushSilent
}

// hooker is the provider a remote goes through, when it can make hooks.
func (m *Manager) hooker(r *store.Remote) connections.Hooker {
	if r.CredType != CredConnection || r.Via != connections.ViaUser {
		return nil
	}
	prov := r.Provider
	if prov == "" {
		prov = store.ProviderGitHub
	}
	p, ok := m.opt.Connections.Get(prov)
	if !ok {
		return nil
	}
	h, _ := p.(connections.Hooker)
	return h
}

// updatesOf is how a remote is told of pushes, from what is known now. p is
// the space's row of remote_pushes, nil when it has none.
func (m *Manager) updatesOf(ctx context.Context, r *store.Remote, p *store.RemotePush) Updates {
	poll := func(reason string) Updates {
		u := Updates{Mode: UpdatesPoll, Reason: reason}
		if p != nil {
			u.LastDelivery = p.LastDelivery
		}
		return u
	}
	if !m.PushEnabled() {
		return poll(ReasonNoPublicURL)
	}
	if r.CredType != CredConnection {
		return poll(ReasonPlainGit)
	}
	if r.Via == connections.ViaApp {
		if m.opt.AppPush == nil || !m.opt.AppPush(ctx) {
			return poll(ReasonAppPushOff)
		}
		u := Updates{Mode: UpdatesPush, Via: "app"}
		if p != nil {
			u.LastDelivery = p.LastDelivery
		}
		return u
	}
	if m.hooker(r) == nil {
		return poll(ReasonPlainGit)
	}
	switch {
	case p == nil || p.HookID == "":
		// No hook yet, or none could be made: the reason is kept when it is known.
		if p != nil && p.Reason != "" {
			return poll(p.Reason)
		}
		return poll(ReasonNoPerm)
	case m.hookSilent(p):
		return poll(ReasonHookSilent)
	}
	return Updates{Mode: UpdatesPush, Via: "hook", LastDelivery: p.LastDelivery}
}

// hookSilent: the server pushed to the space after the hook's last good
// delivery (or its making), and that was seven days ago or more.
func (m *Manager) hookSilent(p *store.RemotePush) bool {
	base := p.LastDelivery
	if p.Created.After(base) {
		base = p.Created
	}
	return p.ServerPushed.After(base) && m.opt.Now().Sub(base) >= m.pushSilent()
}

// pullIntervalOf is how long after a pull the space is pulled again: the safety
// net's for a space told of pushes, the flag's for every other.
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
	if r.Via == connections.ViaUser && (p == nil || p.HookID == "" && p.Reason == "") {
		m.ensureHook(ctx, r) // a space made another way, or restored
		p, _ = store.GetRemotePush(ctx, q, id)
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
func (m *Manager) AppPush(ctx context.Context, repoID int64, ref, after string) (int, error) {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" || m.single != nil {
		return 0, nil
	}
	ids, err := store.AppFollowers(ctx, m.opt.Store.Q(), repoID, branch)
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
					e.pushed, e.nextPull, ok = true, m.opt.Now(), true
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

// notePush is told (by the space's OnPush) of a push the server made.
func (m *Manager) notePush(id, commit string) {
	now := m.opt.Now()
	m.mu.Lock()
	e := m.open[id]
	if e == nil {
		m.mu.Unlock()
		return
	}
	if len(e.own) >= ownPushKept {
		e.own = append(e.own[:0], e.own[1:]...)
	}
	e.own = append(e.own, commit)
	write := m.PushEnabled() && now.Sub(e.serverNoted) >= serverPushNoteEvery
	if write {
		e.serverNoted = now
	}
	m.mu.Unlock()
	if write {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := store.NoteServerPush(ctx, m.opt.Store.Q(), id, now); err != nil {
			m.log.Warn("could not record a push of the server", "space", id, "error", err)
		}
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

// HookURL is where a forge posts the deliveries of a hook.
func (m *Manager) HookURL(hookID string) string {
	return strings.TrimRight(m.opt.PushURL, "/") + HookPathPrefix + hookID
}

// ensureHook makes the space's hook when the remote can have one and the space
// has none and none was refused. It never fails the caller: a credential that
// may not make hooks is recorded (the space polls, the remote panel says why),
// and a forge that could not be reached is tried again in ten minutes.
func (m *Manager) ensureHook(ctx context.Context, r *store.Remote) {
	if !m.PushEnabled() {
		return
	}
	hk := m.hooker(r)
	if hk == nil || !r.Connected() {
		return
	}
	id := r.SpaceID
	m.mu.Lock()
	if m.hookTried == nil {
		m.hookTried = map[string]time.Time{}
	}
	if t, ok := m.hookTried[id]; ok && m.opt.Now().Sub(t) < hookRetryEvery {
		m.mu.Unlock()
		return
	}
	m.hookTried[id] = m.opt.Now()
	m.mu.Unlock()
	q := m.opt.Store.Q()
	if p, err := store.GetRemotePush(ctx, q, id); err == nil && (p.HookID != "" || p.Reason != "") {
		return
	}
	box, err := m.box()
	if err != nil {
		return
	}
	hookID, secret := randomToken(24), randomHex(32)
	cctx, cancel := context.WithTimeout(ctx, hookCallTimeout)
	defer cancel()
	forgeID, err := hk.CreateHook(cctx, r, connections.HookRequest{URL: m.HookURL(hookID), Secret: secret, Branch: r.Branch})
	row := store.RemotePush{SpaceID: id, Kind: hk.HookKind(), Created: m.opt.Now()}
	switch {
	case errors.Is(err, connections.ErrNoHookPermission):
		row.Reason = store.PushNoPermission
	case err != nil:
		m.log.Info("could not make a webhook for a space's remote; it polls and the hook is tried again later", "space", id, "error", err)
		return
	default:
		sealed, serr := box.Seal(id, "hook-secret", []byte(secret))
		if serr != nil {
			return
		}
		row.HookID, row.ForgeHook, row.SecretEnc = hookID, forgeID, sealed
	}
	if err := store.PutRemotePush(ctx, q, row); err != nil {
		m.log.Warn("could not store a space's webhook", "space", id, "error", err)
		if forgeID != "" {
			_ = hk.DeleteHook(cctx, r, forgeID)
		}
		return
	}
	m.mu.Lock()
	delete(m.hookTried, id)
	m.mu.Unlock()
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
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookCallTimeout)
			if derr := hk.DeleteHook(cctx, old, p.ForgeHook); derr != nil {
				m.log.Info("could not delete a space's webhook at the forge", "space", old.SpaceID, "error", derr)
			}
			cancel()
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
