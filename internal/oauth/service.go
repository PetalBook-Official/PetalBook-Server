// Package oauth is PetalBook's authorization server for MCP clients ("OAuth for
// MCP clients" in docs/api.md): OAuth 2.1 with PKCE (S256 only), resource
// indicators (RFC 8707), the iss parameter (RFC 9207), client ID metadata
// documents with dynamic registration (RFC 7591) as the fallback, and refresh
// tokens that rotate. Clients are public. It is adapted from Rackbook's server,
// with the clients, grants and the signing key in the state database.
//
// An access token is a short ES256 JWT that only this process checks. A check
// costs no query: the signature is verified once and remembered by the hash of
// the token, and the grant it names is read from a small cache, as API tokens
// are.
package oauth

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// Endpoint paths.
const (
	PathMetadata    = "/.well-known/oauth-authorization-server"
	PathResource    = "/.well-known/oauth-protected-resource"
	PathResourceMCP = "/.well-known/oauth-protected-resource/mcp"
	PathAuthorize   = "/oauth/authorize"
	PathToken       = "/oauth/token"
	PathRegister    = "/oauth/register"
	PathConsent     = "/oauth/consent" // a page of the web app
	ResourcePath    = "/mcp"
	GrantKind       = "oauth" // the Kind of an auth.Grant made from an access token

)

const (
	scopeRead  = "read"
	scopeWrite = "write"
)

// Times and limits of docs/api.md.
const (
	AccessTTL    = 10 * time.Minute
	RefreshGrace = 60 * time.Second
	IdleExpiry   = 90 * 24 * time.Hour
	codeTTL      = 60 * time.Second
	pendingTTL   = 10 * time.Minute
	maxPending   = 1000 // pending authorization requests in all
	// maxPendingPerUser is the pending requests of one person, so that one
	// signed-in account cannot fill the table for everyone.
	maxPendingPerUser = 20
	// cacheTTL is how long a grant read from the database is trusted in memory.
	cacheTTL    = tokens.DefaultTTL
	maxCached   = 10_000
	maxVerified = 10_000
)

// Config configures a Service.
type Config struct {
	Store   *store.Store
	Secrets *secret.Box
	// Users is where the owner of a grant is read from (the cache of sessions).
	Users tokens.Users
	// Machine says whether MCP, and with it the authorization server, is on.
	Machine *tokens.Service
	// Gates judges a grant's recorded proof against its tenant's sign-in rules
	// (auth.Service); nil in single-user mode, where nothing is gated.
	Gates Gates
	// Apps is what the sign-in of PetalBook's apps needs (auth.Service); nil is a server
	// that has none.
	Apps Apps
	// Issuer is the public origin of the server; tokens are bound to
	// Issuer+ResourcePath.
	Issuer string
	// ClientIP names the address of a request, for the limit on registrations
	// and on failed tokens.
	ClientIP func(*http.Request) string
	Logger   *slog.Logger
	Now      func() time.Time
	// CIMDClient fetches client metadata documents; nil is a client that
	// refuses private addresses. Tests replace it.
	CIMDClient *http.Client
}

// Gates is what the authorization server asks of the sign-in rules of an
// organisation: whether a grant made by a session with that proof may act in
// it now (auth.Service.GrantGate).
type Gates interface {
	GrantGate(ctx context.Context, userID, tenant string, proof store.Proof) (auth.Gate, error)
}

// Service is safe for concurrent use.
type Service struct {
	cfg      Config
	st       *store.Store
	log      *slog.Logger
	now      func() time.Time
	issuer   string
	resource string
	key      *signingKey
	genKey   []byte // the MAC key of refresh token generations (genKeyFrom)
	cimd     *cimdFetcher

	regLimit  *tokens.Limiter // new registrations per client address
	failLimit *tokens.Limiter // refused access tokens per client address

	mu        sync.Mutex
	pending   map[string]*pendingAuth // consent requests by id
	pendingOf map[string]int          // the number of them per person
	codes     map[string]*authCode    // by SHA-256 of the code
	used      map[string]*usedCode    // codes exchanged, to end the grant on a replay
	// afterCodeTaken, when set (tests only), is called once an exchange has
	// taken its code, before it checks or stores anything.
	afterCodeTaken func()

	refreshLocks keyedLock // one refresh at a time per grant
	// afterRefreshLock, when set (tests only), is called with the grant id once a
	// refresh holds that grant's lock, before it reads anything.
	afterRefreshLock func(gid string)
	replayMu         sync.Mutex
	replay           map[string]replayEntry // answers to recent refreshes, by hash of the replaced token

	gmu      sync.Mutex
	gen      uint64 // bumped by every revocation, so a slow read cannot put back what was revoked
	grants   map[string]*grantEntry
	gone     map[string]time.Time // grants known to be revoked, for a while
	verified map[[32]byte]verifiedToken

	onGrant atomic.Pointer[func(GrantCreated)]

	// Of the sign-ins of apps (app.go).
	apps         map[string]*appEntry // guarded by gmu
	appRefreshes *ratelimit.Bucket    // per device
	// grantRefreshes is per grant, tokenReads per refresh token (refreshToken.reads).
	grantRefreshes, tokenReads *ratelimit.Bucket
	revokes                    *ratelimit.Bucket // per address
	onAppEnded                 atomic.Pointer[func(AppEnded)]
}

// GrantCreated is what is told of a grant when it is made, at the exchange of
// the code a person approved on the consent page (the grant has no id before
// it). It has no token.
type GrantCreated struct {
	ID         string
	UserID     string // the person who approved
	Tenant     string
	ClientName string
	Scopes     []string
	Spaces     []string // ids
}

// OnGrantCreated sets what is called, in the request that makes a grant, once
// the grant is stored (the audit row of the grant): f must not block.
func (s *Service) OnGrantCreated(f func(GrantCreated)) { s.onGrant.Store(&f) }

// New opens the service: it loads the signing key, making one at the first
// start. Issuer must be an origin (scheme and host).
func New(ctx context.Context, cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Secrets == nil || cfg.Users == nil || cfg.Machine == nil {
		return nil, errors.New("oauth: a store, a secret box, users and the machine access setting are required")
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.Issuer == "" {
		return nil, errors.New("oauth: the authorization server needs the public URL")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.ClientIP == nil {
		cfg.ClientIP = func(r *http.Request) string { return r.RemoteAddr }
	}
	key, err := loadKey(ctx, cfg.Store, cfg.Secrets, cfg.Now())
	if err != nil {
		return nil, err
	}
	s := &Service{cfg: cfg, st: cfg.Store, log: cfg.Logger, now: cfg.Now, issuer: cfg.Issuer, resource: cfg.Issuer + ResourcePath, key: key,
		pending: map[string]*pendingAuth{}, pendingOf: map[string]int{}, codes: map[string]*authCode{}, used: map[string]*usedCode{}, replay: map[string]replayEntry{},
		grants: map[string]*grantEntry{}, gone: map[string]time.Time{}, verified: map[[32]byte]verifiedToken{}, apps: map[string]*appEntry{},
		appRefreshes: ratelimit.NewBucket(maxCached, appRefreshPerMinute, appRefreshPerMinute, cfg.Now), revokes: ratelimit.NewBucket(maxCached, revokePerMinute, revokePerMinute, cfg.Now)}
	s.tokenReads = ratelimit.NewBucket(maxCached, tokenReadsPerMinute, tokenReadsPerMinute, func() time.Time { return s.now() })
	s.grantRefreshes = ratelimit.NewBucket(maxCached, grantRefreshPerMinute, grantRefreshPerMinute, func() time.Time { return s.now() })
	if s.genKey, err = genKeyFrom(key); err != nil {
		return nil, err
	}
	s.cimd = newCIMDFetcher(cfg.CIMDClient, s.now, s.log)
	// Registrations make rows, so a full table of addresses (10,000) gives a
	// new address the shared overflow bucket (about 100 registrations a
	// minute for all such addresses), and each such address is still held to
	// its own 30 in 10 minutes by the table's overflow sketch. Token failures
	// (failLimit) let a new address try and count it in the sketch.
	s.regLimit = &tokens.Limiter{Max: registerPerWindow, Window: registerWindow, Now: s.now, Overflow: true}
	s.failLimit = &tokens.Limiter{Now: s.now}
	return s, nil
}

// Issuer is the issuer identifier ("iss") of the server's tokens.
func (s *Service) Issuer() string { return s.issuer }

// Resource is the URL of /mcp, which access tokens are bound to.
func (s *Service) Resource() string { return s.resource }

// Challenge is the WWW-Authenticate value of a request to /mcp without a token.
func (s *Service) Challenge() string {
	return `Bearer resource_metadata="` + s.issuer + PathResourceMCP + `", scope="read write"`
}

// On says whether the authorization server answers at all: whether MCP can be
// on for anybody (tokens.MCPAnywhere). Whom it serves is each person's own
// features.mcp, their tenant's (see OnFor), at the authorization, the
// exchange of a code and each refresh, as at /mcp.
func (s *Service) On(ctx context.Context) (bool, error) {
	return s.cfg.Machine.MCPAnywhere(ctx)
}

// OnFor says whether MCP is on for a tenant.
func (s *Service) OnFor(ctx context.Context, tenant string) (bool, error) {
	return s.cfg.Machine.MCPOn(ctx, tenant)
}

// onForUser says whether MCP is on for a person: in some tenant a new grant of
// theirs may be bound to (the person chooses it at consent).
func (s *Service) onForUser(ctx context.Context, userID string) (bool, error) {
	_, err := s.cfg.Users.CachedUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil // a person who is gone is refused at the exchange (ownerUsable)
	}
	if err != nil {
		return false, err
	}
	ts, err := s.BindableTenants(ctx, userID)
	if err != nil {
		return false, err
	}
	for _, t := range ts {
		if on, err := s.OnFor(ctx, t); err != nil || on {
			return on, err
		}
	}
	return false, nil
}

// BindableTenants are the tenants a grant of a person may be bound to: their
// personal home and the organisations where their membership is active.
func (s *Service) BindableTenants(ctx context.Context, userID string) ([]string, error) {
	ms, err := store.ListMemberships(ctx, s.cfg.Store.Q(), userID)
	if err != nil {
		return nil, err
	}
	out := []string{store.DefaultTenantID}
	for _, m := range ms {
		if m.State == store.MemberActive && m.TenantID != store.DefaultTenantID {
			out = append(out, m.TenantID)
		}
	}
	return out, nil
}

// Run keeps the tables tidy until ctx ends: grants nobody refreshed for 90 days
// and clients nobody uses.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	work := periodic.Of(s.st)
	work.Add(periodic.Grants, time.Hour, 0)
	for {
		_ = work.Run(ctx, periodic.Grants, func() error { return s.Sweep(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sweep does one round of Run.
func (s *Service) Sweep(ctx context.Context) error {
	var errs []error
	now := s.now()
	if n, err := store.DeleteIdleOAuthGrants(ctx, s.st.Q(), now.Add(-IdleExpiry)); err != nil {
		s.log.Warn("could not delete idle oauth grants", "error", err)
		errs = append(errs, err)
	} else if n > 0 {
		s.log.Info("deleted idle oauth grants", "count", n)
	}
	if _, err := store.PruneOAuthClients(ctx, s.st.Q(), now.Add(-unusedClientTTL), now.Add(-idleClientTTL)); err != nil {
		s.log.Warn("could not delete unused oauth clients", "error", err)
		errs = append(errs, err)
	}
	s.sweepApps(ctx)
	return errors.Join(errs...)
}

// randomToken is n random bytes in base64url.
func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func equalStrings(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Scopes the server knows.
func scopesSupported() []string { return []string{scopeRead, scopeWrite} }

// RefreshPrefix starts every refresh token.
const RefreshPrefix = "pbr_"

// A refresh token is "pbr_<grant id>.<generation>.<tag>.<secret>". The id finds
// the grant; the secret is checked against the stored hash of the live token;
// the generation counts the grant's refreshes, and the tag is the server's MAC
// of the id and the generation. A token whose tag holds and whose generation is
// below the grant's was issued by this server and replaced since, however long
// ago: no list of replaced hashes is kept. A token whose tag does not hold is a
// guess and changes nothing.
type refreshToken struct {
	gid    string
	gen    int64
	tag    string
	secret string
}

func (s *Service) newRefreshToken(gid string, gen int64, secret string) string {
	return RefreshPrefix + gid + "." + strconv.FormatInt(gen, 10) + "." + s.genTag(gid, gen) + "." + secret
}

// genTag is the MAC of a grant id and a generation: 128 bits, base64url.
func (s *Service) genTag(gid string, gen int64) string {
	m := hmac.New(sha256.New, s.genKey)
	m.Write([]byte(gid + "." + strconv.FormatInt(gen, 10)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}

func (s *Service) tagOK(t refreshToken) bool {
	return hmac.Equal([]byte(t.tag), []byte(s.genTag(t.gid, t.gen)))
}

// reads is the key a refresh token is looked up under (tokenReads).
func (t refreshToken) reads() string { return t.gid + "." + strconv.FormatInt(t.gen, 10) }

func splitRefresh(raw string) (t refreshToken, ok bool) {
	raw, ok = strings.CutPrefix(raw, RefreshPrefix)
	if !ok {
		return t, false
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 4 || parts[0] == "" || parts[2] == "" || parts[3] == "" {
		return t, false
	}
	gen, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || gen < 0 || strconv.FormatInt(gen, 10) != parts[1] {
		return t, false
	}
	return refreshToken{gid: parts[0], gen: gen, tag: parts[2], secret: parts[3]}, true
}

// genKeyFrom derives the key of the generation tags from the signing key, so
// that it is as secret as the key that signs access tokens and is the same in
// every process. Nothing else is derived from it.
func genKeyFrom(k *signingKey) ([]byte, error) {
	raw, err := k.priv.Bytes()
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, raw, nil, "petalbook oauth refresh generation", 32)
}
