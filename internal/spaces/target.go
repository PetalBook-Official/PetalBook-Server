package spaces

// Spaces made at the tenant's storage target (3.6, docs/api.md "Storage
// modes"): the repository (and its attachment repository) is made in the
// organisation's GitHub account through the organisation's installation, named
// from the space, and every repository made is on a list until a space has it,
// so none is forgotten.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// targetTopics are the topics of the repositories made at a target: with the
// description and .petalbook/space.yml they say what a repository is, whatever
// becomes of the server's data.
var targetTopics = []string{"petalbook"}

// madeSweepAfter is how long a repository stays "made" before it is no longer
// the business of a request in progress.
const madeSweepAfter = 10 * time.Minute

// TargetError is a failure to make a space's repository at the tenant's target
// (502 storage_target_error): Err is what the platform or the check said.
type TargetError struct {
	Reason string
	Err    error
}

func (e *TargetError) Error() string {
	if e.Err == nil {
		return "the storage target could not make the repository: " + e.Reason
	}
	return "the storage target could not make the repository: " + e.Err.Error()
}

func (e *TargetError) Unwrap() error { return e.Err }

// RateLimitedError is a creation or call the organisation's cap does not allow
// now (429 rate_limited), with how long to wait.
type RateLimitedError struct {
	Msg        string
	RetryAfter time.Duration
	// Never says that no wait helps: the cap itself is too small.
	Never bool
}

func (e *RateLimitedError) Error() string { return e.Msg }

// atTarget is a creation at a target: the target, the plan that names where and
// with whose token the repository is made, and how the repository is named.
type atTarget struct {
	t    store.StorageTarget
	plan *connections.Plan
	// site is a target of the site's organisation (mode "site"): named after the
	// owner (the tenant's slug, or a person's username in the default tenant) and
	// the space, described as the contract says, and deleted from when a space is
	// purged. ownerSlug and ownerID name the owner.
	site               bool
	ownerSlug, ownerID string
}

func (a *atTarget) nameOf(spaceName, spaceID string) string {
	if a.site {
		return siteRepoName(a.ownerSlug, a.ownerID, spaceName, spaceID)
	}
	return targetRepoName(spaceName, spaceID, a.t.Prefix)
}

// alts are the names tried, in turn, when the name is taken: the name with the
// last 6 characters of the space's id; at the site, the space's id alone after
// that.
func (a *atTarget) alts(name, spaceID string) []string {
	out := []string{suffixed(name, spaceID)}
	if a.site {
		if id := slugOf(spaceID); id != "" && id != out[0] && id != name {
			out = append(out, id)
		}
	}
	return out
}

// assetsAlts are the names tried for the attachment repository when its name
// (the content repository's with -assets) is taken.
func (a *atTarget) assetsAlts(name, spaceID string) []string {
	alts := a.alts(name, spaceID)
	for i := range alts {
		alts[i] += "-assets"
	}
	return alts
}

func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func (a *atTarget) describe(spaceName, spaceID, tenantID string) string {
	if a.site {
		return fmt.Sprintf("PetalBook space \"%s\" (%s, tenant %s)", clip(oneLine(spaceName), 200), spaceID, tenantID)
	}
	return fmt.Sprintf("PetalBook space %s (%s, tenant %s)", clip(oneLine(spaceName), 200), spaceID, tenantID)
}

func (a *atTarget) describeAssets(spaceName, spaceID, tenantID string) string {
	if a.site {
		return fmt.Sprintf("PetalBook attachments of space \"%s\" (%s, tenant %s)", clip(oneLine(spaceName), 200), spaceID, tenantID)
	}
	return fmt.Sprintf("PetalBook attachments of space %s (%s, tenant %s)", clip(oneLine(spaceName), 200), spaceID, tenantID)
}

// --- the caps ---------------------------------------------------------------------

// SetTargetOutbound installs the tenant's share of outgoing requests
// (rate.outboundPerMinute): it is asked once for each call to the platform that
// making a space at a target takes, with the tenant, and says whether the
// tenant has one left. Call it before serving.
func (m *Manager) SetTargetOutbound(f func(ctx context.Context, tenant string) bool) {
	m.tgate.outbound = f
}

func (m *Manager) takeOutbound(ctx context.Context, tenant string) error {
	if f := m.tgate.outbound; f != nil && !f(ctx, tenant) {
		return &RateLimitedError{Msg: "This organization has used its share of outgoing requests for now: try again in a minute.", RetryAfter: time.Minute}
	}
	return nil
}

// targetGate is takeOutbound for a creation at a target; a creation that is not
// at one makes no call that is the tenant's.
func (m *Manager) targetGate(ctx context.Context, tgt *atTarget, tenant string) error {
	if tgt == nil {
		return nil
	}
	return m.takeOutbound(ctx, tenant)
}

// burstOfCreates is the most repositories made at once on one installation.
const burstOfCreates = 20

// burstOf is the most that can be there to take at once at a cap, and
// reserveOf what moves, which wait, leave of it for people, who do not.
func burstOf(perHour int) int { return max(min(burstOfCreates, perHour), 0) }

func reserveOf(perHour int) int { return min(5, burstOf(perHour)/4) }

// defaultCreatesPerHour is the setting's default, for a server without settings.
const defaultCreatesPerHour = 100

type createTokens struct {
	tokens float64
	at     time.Time
}

// createBucket is the hourly cap on the repositories made at storage targets: a
// bucket of up to burstOfCreates, refilled at the setting's rate, one for each
// installation, as that is what the platform limits. Its rate is read at each
// take, so a change of the setting (or a rule for one tenant) applies at once.
// held is until when the platform said to make nothing more. It is in memory:
// a restart gives back up to one burst.
type createBucket struct {
	mu   sync.Mutex
	by   map[string]*createTokens
	held map[string]time.Time
}

func (b *createBucket) hold(key string, until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held = map[string]time.Time{}
	}
	if until.After(b.held[key]) {
		b.held[key] = until
	}
}

// wait is how long until a move may make one repository (0: now) at the cap
// perHour; heldOnly says to ask only what the platform said.
func (b *createBucket) wait(key string, heldOnly bool, perHour int, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	wait := max(b.held[key].Sub(now), 0)
	if e := b.by[key]; e != nil && !heldOnly && perHour > 0 {
		have := min(float64(burstOf(perHour)), e.tokens+max(now.Sub(e.at).Hours(), 0)*float64(perHour))
		if need := float64(1 + reserveOf(perHour)); have < need {
			wait = max(wait, time.Duration((need-have)/float64(perHour)*float64(time.Hour)))
		}
	}
	return wait
}

// take spends n, and only while keep would be left.
func (b *createBucket) take(key string, perHour, n, keep int, now time.Time) (time.Duration, bool) {
	if perHour <= 0 {
		return time.Hour, false
	}
	burst := float64(min(burstOfCreates, perHour))
	want := float64(n)
	if want > burst {
		return time.Hour, false // it never fits: the caller asks for what the burst holds
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if wait := b.held[key].Sub(now); wait > 0 {
		return wait, false
	}
	if b.by == nil {
		b.by = map[string]*createTokens{}
	}
	e := b.by[key]
	if e == nil {
		if len(b.by) > 10_000 {
			for k, v := range b.by {
				if v.tokens >= burst {
					delete(b.by, k)
				}
			}
		}
		e = &createTokens{tokens: burst, at: now}
		b.by[key] = e
	}
	if el := now.Sub(e.at); el > 0 {
		e.tokens = min(burst, e.tokens+el.Hours()*float64(perHour))
	}
	e.at, e.tokens = now, min(e.tokens, burst)
	if need := want + float64(keep); e.tokens < need {
		return time.Duration((need - e.tokens) / float64(perHour) * float64(time.Hour)), false
	}
	e.tokens -= want
	return 0, true
}

// refund gives back tokens for repositories that were never made.
func (b *createBucket) refund(key string, perHour, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e := b.by[key]; e != nil {
		e.tokens = min(float64(min(burstOfCreates, perHour)), e.tokens+float64(n))
	}
}

// createKey is what the cap is counted by: the installation the repositories
// are made on. A platform without installations is counted by the target.
func createKey(t *store.StorageTarget) string {
	if t.InstallationID == 0 {
		return t.ProviderID + ":" + t.ID
	}
	return t.ProviderID + ":" + strconv.FormatInt(t.InstallationID, 10)
}

// createsPerHour is the cap of the target: the organisation's value, and for
// the site's own installation, which organisations share, the site's.
func (m *Manager) createsPerHour(ctx context.Context, tgt *atTarget, tenant string) (int, error) {
	m.initStorage(ctx)
	if m.st.set == nil {
		return defaultCreatesPerHour, nil
	}
	var value any
	if tgt.t.Owner == store.SiteOwner {
		site, _, err := m.st.set.Site(ctx)
		if err != nil {
			return 0, err
		}
		if e := site[settings.StorageTargetCreatesPerHour]; e != nil {
			value = e.Value
		}
	} else {
		e, err := m.st.set.Get(ctx, tenant, settings.StorageTargetCreatesPerHour)
		if err != nil {
			return 0, err
		}
		value = e.Value
	}
	if v, ok := value.(int64); ok {
		return int(min(v, 1<<30)), nil
	}
	return defaultCreatesPerHour, nil
}

// holdCreates makes nothing more on the target's installation for d: the
// platform said so. It waits a minute at least when the platform named no time.
func (m *Manager) holdCreates(tgt *atTarget, d time.Duration) {
	m.tgate.creates.hold(createKey(&tgt.t), m.opt.Now().Add(max(d, time.Minute)))
}

// refundCreates gives back what was reserved for repositories that were not
// made (the platform failed before the repository, or the attachment repository
// was given up).
func (m *Manager) refundCreates(ctx context.Context, tgt *atTarget, tenant string, n int) {
	if n <= 0 {
		return
	}
	perHour, err := m.createsPerHour(ctx, tgt, tenant)
	if err != nil {
		perHour = defaultCreatesPerHour
	}
	m.tgate.creates.refund(createKey(&tgt.t), perHour, n)
}

// takeCreates spends n repositories of the installation's hourly cap, all or
// none. A cap whose burst cannot hold all n gives optional ones up: it returns
// how many it took (1, when the attachment repository was optional), else
// refuses.
func (m *Manager) takeCreates(ctx context.Context, tgt *atTarget, tenant string, n int, optional bool) (int, error) {
	perHour, err := m.createsPerHour(ctx, tgt, tenant)
	if err != nil {
		return 0, err
	}
	if burst := min(burstOfCreates, perHour); n > burst {
		if !optional || burst < 1 {
			return 0, &RateLimitedError{Msg: "This organization's hourly cap on repositories is too small for a space with its attachment repository.", RetryAfter: time.Hour, Never: true}
		}
		n = burst
	}
	return n, m.spendCreates(tgt, perHour, n, 0)
}

// takeForMove spends one repository for a move, which leaves the reserve.
func (m *Manager) takeForMove(ctx context.Context, tgt *atTarget, tenant string) error {
	perHour, err := m.createsPerHour(ctx, tgt, tenant)
	if err != nil {
		return err
	}
	if burstOf(perHour) < 1 {
		return &RateLimitedError{Msg: "This organization's hourly cap on repositories is too small to make one.", RetryAfter: time.Hour, Never: true}
	}
	return m.spendCreates(tgt, perHour, 1, reserveOf(perHour))
}

func (m *Manager) spendCreates(tgt *atTarget, perHour, n, keep int) error {
	if wait, ok := m.tgate.creates.take(createKey(&tgt.t), perHour, n, keep, m.opt.Now()); !ok {
		return &RateLimitedError{Msg: "This organization has made as many repositories as it may for now: try again later.", RetryAfter: max(wait, time.Second)}
	}
	return nil
}

// targetGates is what the caps of a creation at a target need.
type targetGates struct {
	outbound func(ctx context.Context, tenant string) bool
	creates  createBucket
}

// --- making the repository ---------------------------------------------------------

// makeTargetRepo makes one repository at the target and writes it on the list
// of what was made at once. A taken name is tried again with each of alts in
// turn; the repository's own name says which was made.
func (m *Manager) makeTargetRepo(ctx context.Context, gh connections.Provider, tgt *atTarget, tenant string, spec connections.NewRepoSpec, alts []string, spaceID, role string) (*connections.Repo, error) {
	var repo *connections.Repo
	var err error
	for attempt := 0; ; attempt++ {
		if err = m.takeOutbound(ctx, tenant); err != nil {
			return nil, err
		}
		if !gh.ValidRepoName(spec.Name) {
			return nil, &TargetError{Reason: "invalid_name", Err: errors.New("the repository name " + spec.Name + " is not one the platform keeps")}
		}
		repo, err = gh.CreateRepo(ctx, tgt.plan, spec)
		var ce *connections.Error
		if errors.As(err, &ce) && ce.Code == connections.CodeRateLimited {
			m.holdCreates(tgt, ce.RetryAfter)
		}
		if err != nil && attempt < len(alts) && alts[attempt] != "" && errors.As(err, &ce) && ce.Code == connections.CodeNameTaken {
			spec.Name = alts[attempt]
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	// It exists now: on the list before anything else can fail.
	rec := store.TargetRepo{TargetID: tgt.t.ID, RepoID: repo.ID, FullName: repo.FullName, Role: role, SpaceID: "", State: store.TargetRepoMade, Created: m.opt.Now()}
	if perr := store.PutTargetRepo(ctx, m.opt.Store.Q(), rec); perr != nil {
		m.dropMadeRepo(ctx, gh, tgt, tenant, repo)
		return nil, perr
	}
	return repo, nil
}

// dropMadeRepo is the clean-up of a repository this request made at the target:
// it is deleted only while it is still empty, and its record goes with it; any
// other (a commit was pushed, the platform refused, the tenant's share of calls
// is spent) is kept, and listed to the tenant as left. Never another
// repository: nothing here names one that was not just made.
func (m *Manager) dropMadeRepo(ctx context.Context, gh connections.Provider, tgt *atTarget, tenant string, repo *connections.Repo) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	q := m.opt.Store.Q()
	if rm, ok := gh.(connections.RepoRemover); ok && m.takeOutbound(ctx, tenant) == nil {
		deleted, err := rm.DeleteEmptyRepo(ctx, tgt.plan, repo)
		switch {
		case err == nil && deleted:
			if ferr := store.ForgetTargetRepo(ctx, q, tgt.t.ID, repo.ID); ferr != nil {
				m.log.Warn("could not forget a repository deleted after a failed space", "repo", repo.FullName, "error", ferr)
			}
			return
		case err != nil:
			m.log.Warn("could not delete the repository a failed space made", "repo", repo.FullName, "error", err)
		}
	}
	if err := store.LeaveTargetRepo(ctx, q, tgt.t.ID, repo.ID); err != nil {
		m.log.Warn("could not list a repository left by a failed space", "repo", repo.FullName, "error", err)
	}
}

// targetSweepEvery is how often the repositories left "made" are looked at while
// the server runs.
const targetSweepEvery = 5 * time.Minute

// sweepTargetReposEvery sweeps until the manager is closed.
func (m *Manager) sweepTargetReposEvery(every time.Duration) {
	if m.opt.TargetSweepEvery > 0 {
		every = m.opt.TargetSweepEvery
	}
	ctx := m.closedCtx()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := m.SweepTargetRepos(ctx); err != nil && ctx.Err() == nil {
				m.log.Warn("could not sweep the repositories made at storage targets", "error", err)
			}
		}
	}
}

// SweepTargetRepos lists as left the repositories that were made at a target
// more than ten minutes ago and that no space has (the request that made them
// ended without finishing). Nothing is deleted: the server deletes only what
// the request that made it finds empty.
func (m *Manager) SweepTargetRepos(ctx context.Context) (int, error) {
	if m.single != nil {
		return 0, nil
	}
	return m.sweepMadeBefore(ctx, m.opt.Now().Add(-madeSweepAfter))
}

// sweepMadeBefore leaves alone what a move that has not ended made: it is used
// when the move goes on.
func (m *Manager) sweepMadeBefore(ctx context.Context, before time.Time) (int, error) {
	q := m.opt.Store.Q()
	active, err := store.ActiveJobs(ctx, q)
	if err != nil {
		return 0, err
	}
	var keep []int64
	for _, j := range active {
		var cp moveCheckpoint
		if j.Kind != StorageMoveKind || json.Unmarshal(j.Result, &cp) != nil {
			continue
		}
		for _, ref := range []*moveRepoRef{cp.Repo, cp.Assets} {
			if ref != nil {
				keep = append(keep, ref.ID)
			}
		}
	}
	return store.SweepTargetRepos(ctx, q, before, keep...)
}

// --- the creation -----------------------------------------------------------------

// CreateAtTarget makes a space of the user's tenant together with its
// repository at the tenant's storage target, in the order of docs/api.md: the
// repository, its attachment repository when storage.assets says, the
// credential, the first connection, and the one transaction that records it all.
// The space is never visible unless every step worked, and a repository that
// the request made and a failure left empty is deleted again.
func (m *Manager) CreateAtTarget(ctx context.Context, userID, name, inbox string) (Info, error) {
	if m.single != nil {
		return Info{}, ErrNotFound
	}
	if inbox == "" {
		inbox = store.DefaultInbox
	}
	inbox, err := ValidInbox(inbox)
	if err != nil {
		return Info{}, err
	}
	if _, err := ValidName(name); err != nil {
		return Info{}, err
	}
	tenantID, mode, err := m.resolveForMode(ctx, userID, ModeTenant, false)
	if err != nil {
		return Info{}, err
	}
	if mode != ModeTenant {
		return Info{}, fmt.Errorf("%w: storage.mode is tenant", ErrInvalid)
	}
	return m.createAtTarget(ctx, userID, tenantID, name, inbox)
}

// createAtTarget is CreateAtTarget for a mode that is settled.
func (m *Manager) createAtTarget(ctx context.Context, userID, tenantID, name, inbox string) (Info, error) {
	t, err := store.InUseStorageTarget(ctx, m.opt.Store.Q(), tenantID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && t.State == store.TargetBroken) {
		return Info{}, ErrNoStorageTarget
	}
	if err != nil {
		return Info{}, err
	}
	if !m.githubProvider(t.ProviderID) {
		return Info{}, &TargetError{Reason: "unsupported_provider", Err: errors.New("this server cannot make repositories at a " + t.ProviderID + " target")}
	}
	gh, err := m.provider(t.ProviderID)
	if err != nil {
		return Info{}, &TargetError{Reason: connections.CodeNotConfigured, Err: err}
	}
	if err := m.CheckNewSpace(ctx, userID, CredConnection, t.ProviderID); err != nil {
		return Info{}, err
	}
	if err := m.hostAllowed(gh); err != nil {
		return Info{}, err
	}
	tgt := &atTarget{t: *t, plan: &connections.Plan{Owner: t.Namespace, Org: t.Namespace, Via: connections.ViaApp, UserID: userID, InstallationID: t.InstallationID}}
	g := SyncCreate{Provider: t.ProviderID, Owner: t.Namespace, Private: true, Create: true, Mode: ModeTenant, Assets: &SyncAssets{Default: true}}
	in, err := m.createWithRepo(ctx, repoCreate{userID: userID, name: name, inbox: inbox, g: g, gh: gh, assetsName: "-", tgt: tgt})
	return in, targetFailure(err)
}

// targetFailure is what a creation at a target answers for a failure of the
// platform: 502 storage_target_error with the reason, except the platform's own
// wait (429), which stays one. What is not the platform's (a limit, a policy)
// is as it was.
func targetFailure(err error) error {
	var ce *connections.Error
	if err == nil || !errors.As(err, &ce) || ce.Status == http.StatusTooManyRequests {
		return err
	}
	return &TargetError{Reason: ce.Code, Err: ce}
}
