package tokens

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Limits and times of docs/api.md.
const (
	MaxNameRunes = 80
	MaxSpaces    = 100
	MaxLive      = 50
	DefaultDays  = 90
	MaxDays      = 365
	KeepAfterEnd = 90 * 24 * time.Hour
	DefaultTTL   = 30 * time.Second
	touchEvery   = time.Hour
	maxCached    = 10_000
	maxNegative  = 4096
)

// Error is a refusal of a token request, with the status and code of the API.
type Error struct {
	Status     int
	Code       string
	Msg        string
	RetryAfter time.Duration // Status 429 only
	// Feature is the setting a feature_off refusal is about (tokens.access or thirdParty.access).
	Feature string
	// App is the app an app_not_allowed refusal is about: "" for one that is not
	// known and for an API token, nil for every other refusal.
	App *string
	// Tenant and Start say, for a refusal of the organisation's sign-in rule (tenant_sso_required), which
	// organisation and where its single sign-on starts.
	Tenant, Start string
	// Shut is who the token is, for one that would hold if its organisation were not
	// disabled; nil for every other refusal.
	Shut *auth.Principal
	// Of is whose token was refused, and which: set for every token the server issued,
	// nil for one it does not know. Only the ids of its person are there. Copies is then
	// what becomes of the offline copies made with it (store.CopiesKeep and the others);
	// a refusal that ends nothing keeps them.
	Of     *auth.Principal
	Copies string
}

func (e *Error) Error() string { return e.Msg }

// known is a refusal of a token the server issued.
func (e *entry) known(err *Error, copies string) *Error {
	if copies == "" {
		copies = store.CopiesKeep
	}
	err.Of, err.Copies = &auth.Principal{User: store.User{ID: e.userID}, Grant: e.grant}, copies
	return err
}

func refuse(status int, code, msg string) *Error { return &Error{Status: status, Code: code, Msg: msg} }

// Invalid is a request to make a token that cannot be made.
type Invalid struct{ Msg string }

func (e *Invalid) Error() string { return e.Msg }

// ErrLimit: the owner already has MaxLive tokens that are neither revoked nor expired.
var ErrLimit = errors.New("too many tokens")

// Users is where the owner of a token is read from. It is the cache sessions
// use, so a token request costs no query for its owner.
type Users interface {
	CachedUser(ctx context.Context, id string) (*store.User, error)
}

// Config configures a Service.
type Config struct {
	Store *store.Store
	// Users is required by Authenticate; the command line makes tokens without it.
	Users Users
	// TTL is how long a token read from the database is trusted in memory
	// (DefaultTTL when 0): a revocation made by another process takes effect
	// within it.
	TTL     time.Duration
	Limiter *Limiter
	Logger  *slog.Logger
	Now     func() time.Time
}

// Service is safe for concurrent use.
type Service struct {
	cfg     Config
	st      *store.Store
	log     *slog.Logger
	now     func() time.Time
	limiter *Limiter

	mu    sync.Mutex
	gen   uint64 // bumped by every revocation, so a slow lookup cannot put back what was revoked
	byKey map[[32]byte]*entry
	byID  map[string]*entry
	neg   map[[32]byte]time.Time

	set *settings.Service
}

type entry struct {
	key       [32]byte
	id        string
	userID    string
	tenant    string // the tenant the token is bound to
	grant     *auth.Grant
	expires   time.Time // zero: never
	revoked   bool
	reason    string // why it ended
	copies    string // what its end says of the copies made with it
	loaded    time.Time
	persisted time.Time // the last_used the database has
}

// New returns a Service.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	lim := cfg.Limiter
	if lim == nil {
		lim = &Limiter{Now: cfg.Now}
	}
	s := &Service{cfg: cfg, st: cfg.Store, log: cfg.Logger, now: cfg.Now, limiter: lim,
		byKey: map[[32]byte]*entry{}, byID: map[string]*entry{}, neg: map[[32]byte]time.Time{}}
	if cfg.Store != nil {
		s.set = settings.Of(cfg.Store)
	}
	return s
}

// Now is the service's clock.
func (s *Service) Now() time.Time { return s.now() }

// Authenticate resolves the secret of a bearer token to the person it acts for,
// narrowed by a Grant. ip is the client's address, for the limit on failures.
// The errors are *Error (and a database error as itself).
//
// A token in memory costs no query; the owner comes from the user cache, and
// what the owner may do in a space is the caller's to decide from the grant.
func (s *Service) Authenticate(ctx context.Context, secret, ip string) (*auth.Principal, error) {
	key := sha256.Sum256([]byte(secret))
	// A token that is in memory was good a moment ago: what others behind the same address send does not turn it away.
	if blocked, wait := s.limiter.Blocked(ip); blocked && !s.remembers(key) {
		return nil, &Error{Status: http.StatusTooManyRequests, Code: "rate_limited", Msg: "Too many failed tokens from this address; wait before trying again.",
			RetryAfter: time.Duration(wait) * time.Second}
	}
	if !WellFormed(secret) {
		s.limiter.Fail(ip)
		return nil, refuse(http.StatusUnauthorized, "token_invalid", "This is not a token this server issued.")
	}
	now := s.now()
	e, err := s.lookup(ctx, key, now)
	if err != nil {
		return nil, err
	}
	switch {
	case e == nil:
		s.limiter.Fail(ip)
		return nil, refuse(http.StatusUnauthorized, "token_invalid", "This is not a token this server issued.")
	// A token that ended is no failure of the address it comes from: a device that
	// goes on asking would shut out everybody behind the same one.
	case e.revoked && e.reason != store.CredExpired:
		return nil, e.known(refuse(http.StatusUnauthorized, "token_revoked", "This token was revoked."), e.copies)
	case e.revoked, !e.expires.IsZero() && !now.Before(e.expires):
		return nil, e.known(refuse(http.StatusUnauthorized, "token_expired", "This token has expired."), e.copies)
	}
	u, err := s.cfg.Users.CachedUser(ctx, e.userID)
	if errors.Is(err, store.ErrNotFound) { // deleted, and may be restored
		return nil, e.known(refuse(http.StatusUnauthorized, "token_owner_disabled", "The account this token belongs to is disabled."), store.CopiesKeep)
	}
	if err != nil {
		return nil, err
	}
	// A token acts in the tenant it is bound to: its features and its being
	// disabled are that tenant's, not the account's.
	off := s.st != nil && s.st.TenantDisabled(e.tenant)
	if u.Disabled || off { // a disabled tenant shuts what acts in it
		no := e.known(refuse(http.StatusUnauthorized, "token_owner_disabled", "The account this token belongs to is disabled."), store.CopiesKeep)
		if !u.Disabled {
			no.Shut = &auth.Principal{User: *u, Grant: e.grant}
		}
		return nil, no
	}
	g, err := s.Judge(ctx, e.grant, false)
	if err != nil {
		var no *Error
		if errors.As(err, &no) {
			return nil, e.known(no, store.CopiesKeep) // the token holds again when the setting allows it
		}
		return nil, err
	}
	s.touch(ctx, e.key, now)
	if s.st != nil {
		if err := s.st.NoteActive(ctx, u.ID, e.tenant, now); err != nil {
			s.log.Warn("could not record a person's last use", "error", err)
		}
	}
	// No Access: no route outside spaces takes a token, so none is built.
	return &auth.Principal{User: *u, Grant: g}, nil
}

// remembers says whether the token of a hash is in memory, also one that is due to be read again.
func (s *Service) remembers(key [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byKey[key] != nil
}

// lookup finds the entry of a token hash in memory, else reads it once. nil
// means no such token. The entry returned must not be changed.
func (s *Service) lookup(ctx context.Context, key [32]byte, now time.Time) (*entry, error) {
	s.mu.Lock()
	if until, bad := s.neg[key]; bad {
		if now.Before(until) {
			s.mu.Unlock()
			return nil, nil
		}
		delete(s.neg, key)
	}
	if e := s.byKey[key]; e != nil {
		if now.Sub(e.loaded) <= s.cfg.TTL {
			snap := *e
			s.mu.Unlock()
			return &snap, nil
		}
		// It stays until it has been read again (remembers), and is not used before that.
	}
	gen := s.gen
	s.mu.Unlock()

	row, err := store.GetAPITokenByHash(ctx, s.st.Q(), hexOf(key))
	if errors.Is(err, store.ErrNotFound) {
		s.mu.Lock()
		if e := s.byKey[key]; e != nil {
			s.dropLocked(e)
		}
		s.mu.Unlock()
		end, err := store.GetCredentialEnd(ctx, s.st.Q(), hexOf(key))
		if err == nil {
			return &entry{key: key, id: end.Credential, userID: end.UserID, tenant: end.TenantID, grant: auth.NewGrant("token", end.Credential, "", false, nil).BoundTo(end.TenantID),
				revoked: true, reason: end.Reason, copies: end.Copies}, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		s.mu.Lock()
		if len(s.neg) >= maxNegative {
			for k := range s.neg {
				delete(s.neg, k)
				break
			}
		}
		s.neg[key] = now.Add(DefaultTTL)
		s.mu.Unlock()
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(row.Spaces))
	for i, sp := range row.Spaces {
		ids[i] = sp.ID
	}
	e := &entry{key: key, id: row.ID, userID: row.UserID, tenant: row.TenantID, grant: auth.NewGrant("token", row.ID, row.Name, row.Access == Write, ids).BoundTo(row.TenantID).Proved(row.Proof).Of("", row.Created),
		expires: row.Expires, revoked: !row.Revoked.IsZero(), reason: row.EndReason, copies: row.EndCopies, loaded: now, persisted: row.LastUsed}
	s.mu.Lock()
	if s.gen == gen { // nothing was revoked while we read
		if len(s.byKey) >= maxCached && s.byKey[key] == nil {
			for _, old := range s.byKey {
				s.dropLocked(old)
				break
			}
		}
		s.byKey[key] = e
		s.byID[e.id] = e
	}
	snap := *e
	s.mu.Unlock()
	return &snap, nil
}

func (s *Service) dropLocked(e *entry) {
	delete(s.byKey, e.key)
	delete(s.byID, e.id)
}

func hexOf(key [32]byte) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 64)
	for i, c := range key {
		b[2*i], b[2*i+1] = digits[c>>4], digits[c&15]
	}
	return string(b)
}

// touch writes when the token was last used, at most once an hour.
func (s *Service) touch(ctx context.Context, key [32]byte, now time.Time) {
	s.mu.Lock()
	e := s.byKey[key]
	if e == nil || now.Sub(e.persisted) < touchEvery {
		s.mu.Unlock()
		return
	}
	e.persisted = now
	id := e.id
	s.mu.Unlock()
	if err := store.TouchAPIToken(ctx, s.st.Q(), id, now); err != nil {
		s.log.Warn("could not record the use of a token", "error", err)
	}
}

// --- making, listing, revoking ----------------------------------------------

// CreateParams describes a new token.
type CreateParams struct {
	UserID string
	// TenantID is the tenant the token is bound to: the one it acts in (empty
	// only for the single user's own).
	TenantID string
	// Proof is how the session that makes the token has proved itself to the
	// tenant (auth.Service.ProofFor); the zero value for none (the personal
	// home, the command line).
	Proof  store.Proof
	Name   string
	Access string   // "" is read
	Spaces []string // ids
	// ExpiresIn is how long the token lasts; 0 is forever.
	ExpiresIn time.Duration
}

// CleanName trims a token's name and checks it: 1 to MaxNameRunes characters,
// no control characters.
func CleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	if n < 1 || n > MaxNameRunes || !utf8.ValidString(name) {
		return "", &Invalid{fmt.Sprintf("the name must be 1 to %d characters", MaxNameRunes)}
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", &Invalid{"the name must not contain control characters"}
		}
	}
	return name, nil
}

// Create makes a token for a user and returns it with its secret, which is
// not kept anywhere and cannot be shown again. The caller has checked that
// the spaces are ones the user may name. Invalid, ErrLimit.
func (s *Service) Create(ctx context.Context, p CreateParams) (store.APIToken, string, error) {
	name, err := CleanName(p.Name)
	if err != nil {
		return store.APIToken{}, "", err
	}
	access := p.Access
	if access == "" {
		access = Read
	}
	if access != Read && access != Write {
		return store.APIToken{}, "", &Invalid{"access must be read or write"}
	}
	seen := map[string]bool{}
	var spaces []store.TokenSpace
	for _, id := range p.Spaces {
		if id == "" || len(id) > 64 {
			return store.APIToken{}, "", &Invalid{"a space id is not valid"}
		}
		if !seen[id] {
			seen[id] = true
			spaces = append(spaces, store.TokenSpace{ID: id})
		}
	}
	if len(spaces) < 1 || len(spaces) > MaxSpaces {
		return store.APIToken{}, "", &Invalid{fmt.Sprintf("name 1 to %d spaces", MaxSpaces)}
	}
	sort.Slice(spaces, func(i, j int) bool { return spaces[i].ID < spaces[j].ID })
	secret, err := Generate()
	if err != nil {
		return store.APIToken{}, "", err
	}
	if p.TenantID == "" {
		// Only the single user's own tokens (the command line's, in single-user
		// mode) are bound to the default tenant without being told; for anyone
		// else a token with no tenant is a caller's mistake.
		if p.UserID != store.LocalUserID {
			return store.APIToken{}, "", &Invalid{"a token is bound to a tenant"}
		}
		p.TenantID = store.DefaultTenantID
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	t := store.APIToken{ID: store.NewRowID(now), UserID: p.UserID, TenantID: p.TenantID, Proof: p.Proof, Name: name, Prefix: ShownPrefix(secret), Hash: HashSecret(secret),
		Access: access, Created: now, Spaces: spaces}
	if p.ExpiresIn > 0 {
		t.Expires = now.Add(p.ExpiresIn)
	}
	cutoffs, err := s.ageCutoffs(ctx, p.UserID, now)
	if err != nil {
		return store.APIToken{}, "", err
	}
	err = s.st.Tx(ctx, func(q store.Q) error {
		// The owner's row is held to the commit: creations at once are
		// counted one after the other, so the cap holds (PostgreSQL too).
		n, err := store.LockedLiveAPITokenCount(ctx, q, p.UserID, now, cutoffs)
		if err != nil {
			return err
		}
		if n >= MaxLive {
			return ErrLimit
		}
		return store.InsertAPIToken(ctx, q, t)
	})
	if err != nil {
		return store.APIToken{}, "", err
	}
	return t, secret, nil
}

// ageCutoffs is, for each tenant of the user's live tokens that limits how
// old a token may be, the time one must have been made after. A token past the
// limit does not count toward MaxLive.
func (s *Service) ageCutoffs(ctx context.Context, userID string, now time.Time) (map[string]time.Time, error) {
	if s.set == nil {
		return nil, nil
	}
	tenants, err := store.LiveAPITokenTenants(ctx, s.st.Q(), userID, now)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, tenant := range tenants {
		days, err := s.set.MaxDays(ctx, tenant, settings.TokensMaxDays)
		if err != nil {
			return nil, err
		}
		if days > 0 {
			out[tenant] = now.Add(-time.Duration(days) * 24 * time.Hour)
		}
	}
	return out, nil
}

// List returns tokens as store.ListAPITokens does.
func (s *Service) List(ctx context.Context, sc store.Scope, f store.TokenFilter) ([]store.TokenRow, error) {
	return store.ListAPITokens(ctx, s.st.Q(), sc, f)
}

// Revoke ends a token and reports whether it exists.
func (s *Service) Revoke(ctx context.Context, id string) (bool, error) {
	found, _, err := s.revoke(ctx, id)
	return found, err
}

// End ends a token and reports whether it was live until now: the one ending
// that is counted, written down and told of.
func (s *Service) End(ctx context.Context, id string) (bool, error) {
	_, live, err := s.revoke(ctx, id)
	return live, err
}

func (s *Service) revoke(ctx context.Context, id string) (found, live bool, err error) {
	at := s.now()
	err = s.st.Tx(ctx, func(q store.Q) (err error) {
		found, live, err = store.EndLiveAPIToken(ctx, q, id, at)
		return err
	})
	if err != nil || !found {
		return false, false, err
	}
	s.mu.Lock()
	s.gen++
	if e := s.byID[id]; e != nil {
		s.dropLocked(e) // read again, with what its end says
	}
	s.mu.Unlock()
	return true, live, nil
}

// Sweep removes tokens that ended more than KeepAfterEnd ago.
func (s *Service) Sweep(ctx context.Context) error {
	var errs []error
	n, err := store.DeleteOldAPITokens(ctx, s.st.Q(), s.now().Add(-KeepAfterEnd), s.now())
	if err != nil {
		s.log.Warn("could not delete old tokens", "error", err)
		errs = append(errs, err)
	} else if n > 0 {
		s.log.Info("deleted old tokens", "count", n)
	}
	if err := store.SweepOffline(ctx, s.st.Q(), s.now()); err != nil {
		s.log.Warn("could not delete old records of offline copies", "error", err)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Run keeps the table tidy until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	work := periodic.Of(s.st)
	work.Add(periodic.Tokens, time.Hour, 0)
	for {
		_ = work.Run(ctx, periodic.Tokens, func() error { return s.Sweep(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// --- what an administrator switched on --------------------------------------

// TokensOn says whether people of a tenant may use API tokens at all:
// tokens.access in effect for the tenant is not "off". It is one read of the
// settings' cache, so a request costs no query. Tenant "" is the site's own
// value.
func (s *Service) TokensOn(ctx context.Context, tenant string) (bool, error) {
	return s.featureOn(ctx, tenant, settings.TokensAccess)
}

// MCPOn says whether MCP, and with it the authorization server, is on for a
// tenant: thirdParty.access is not "off".
func (s *Service) MCPOn(ctx context.Context, tenant string) (bool, error) {
	return s.featureOn(ctx, tenant, settings.ThirdPartyAccess)
}

// MCPAnywhere says whether MCP can be on for anybody: the site's thirdParty.access is
// not off; or off without being forced, so that a tenant may switch it on for
// itself; or a rule for some tenant (the site's, billing's, its plan's) turns
// it on or lets the tenant do so (settings.MayBeOn). While it is false the
// authorization server and /mcp are not there at all. Warm, it is one read of
// the settings' cache, with no query.
func (s *Service) MCPAnywhere(ctx context.Context) (bool, error) {
	if s.set == nil {
		return true, nil
	}
	return s.set.MayBeOn(ctx, settings.ThirdPartyAccess)
}

func (s *Service) featureOn(ctx context.Context, tenant, key string) (bool, error) {
	if s.set == nil {
		return true, nil
	}
	v, err := s.set.Access(ctx, tenant, key)
	if err != nil {
		return false, err
	}
	return v != settings.MachineOff, nil
}

// Ended tells this process that tokens were revoked in the database by a
// statement of the store's (a membership that ended revokes the person's tokens
// bound to the organisation): the cached entries stop at once, as Revoke's do.
func (s *Service) Ended(ids []string) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	s.gen++
	for _, id := range ids {
		if e := s.byID[id]; e != nil {
			s.dropLocked(e)
		}
	}
	s.mu.Unlock()
}
