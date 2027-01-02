// Package auth is accounts and sign-in: passwords, sessions, the first-run
// setup, invites, OpenID Connect, and the rules about who may change whom. It
// knows nothing about HTTP routes; the api package asks it questions and maps
// its answers.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/KazuhaHub/authcore/captcha"
	authsaml "github.com/KazuhaHub/authcore/saml"

	"petalbook.app/core/engine/locale"
	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/usage"
)

// negative is a cookie that is no session: until when to answer so without
// asking again, and why it ended ("" when no record says).
type negative struct {
	until  time.Time
	reason string
}

// Session lifetimes of docs/api.md.
const (
	DefaultSessionIdle = 30 * 24 * time.Hour
	DefaultSessionMax  = 90 * 24 * time.Hour
	// touchEvery is the least time between two writes of a session's "last
	// used" to the database.
	touchEvery = time.Hour
	// maxSessionsPerUser bounds the rows signing in repeatedly can leave.
	maxSessionsPerUser = 50

	maxCachedSessions = 10_000
	maxNegative       = 4096
	negativeTTL       = 30 * time.Second
)

// Config configures a Service.
type Config struct {
	Store  *store.Store
	Spaces *spaces.Manager
	// PublicURL is the address people use, e.g. https://notes.example.com. Its
	// scheme decides whether cookies are Secure. May be empty (plain http,
	// loopback or testing) unless a provider is configured.
	PublicURL string
	// PasskeyOrigins are the origins besides PublicURL's that a passkey may be used from:
	// those of the server's own apps (apphost.Apps.PasskeyOrigins).
	PasskeyOrigins []string
	// AppleAppID is the server's app for iOS as TEAMID.bundle.id (apphost.Apps.AppleAppID), ""
	// for none: Sign in with Apple is then taken from the system's own sheet too (apple.go).
	AppleAppID string
	// URLFor is the address (scheme://host, no trailing slash) an organisation
	// is served at: its slug host or a host of its own (5.14). Nil: PublicURL
	// for everyone. Mail links, callbacks and webhooks of an organisation ask
	// it through BaseFor.
	URLFor func(tenant string) string
	// ServesHost says whether a host (name[:port]) is one of the server's: the
	// app's or an organisation's. A notice kept in the database may carry a
	// sign-in page of such a host (and no other address).
	ServesHost     func(host string) bool
	TrustedProxies []netip.Prefix
	Password       PasswordParams // zero: DefaultPasswordParams
	// HashConcurrency is how many password hashes may run at once (0: half of the cores, 1 to 8).
	HashConcurrency int
	SessionIdle     time.Duration
	SessionMax      time.Duration
	// CacheTTL bounds how long a cached session or user is trusted without
	// asking the database again: changes made by another process (the
	// command-line tool) take effect within it. Default 5 minutes.
	CacheTTL time.Duration
	// HTTPClient reaches the identity providers, the SAML metadata, GitHub and
	// the captcha providers; a default client when nil (tests give their own).
	HTTPClient *http.Client
	// GraphBase is the address of Microsoft Graph for an Entra ID issuer's
	// host ("" when the host is not one of Microsoft's): the built-in table of
	// the public and national clouds when nil. Tests point it at a fake.
	GraphBase func(issuerHost string) string
	// RemoteUnsafe is the server's --remote-unsafe: a GitHub Enterprise Server
	// may then be on a private or loopback address (the GitHub App's client
	// is held the same way).
	RemoteUnsafe bool
	// OAuth2RequestTimeout and OAuth2FlowTimeout replace the limits of a custom
	// OAuth 2.0 provider's calls, 10s each and 20s for a callback (tests).
	OAuth2RequestTimeout, OAuth2FlowTimeout time.Duration
	// Secrets seals what is kept in the state database; the space manager's
	// box when nil.
	Secrets *secret.Box
	// CaptchaEndpoint replaces the siteverify address of the third-party captcha (tests).
	CaptchaEndpoint string
	// MakeUsername makes a username from a display name; the package's
	// MakeUsername when nil (tests give their own, to know the names).
	MakeUsername func(name string, try int) string
	// Mail is for tests: the clock, backoff and trusted roots of the mail
	// service. Mail is off until an administrator enables it, whatever this says.
	Mail mail.Options
	// OrgDomains lists the verified email domains of a tenant. Domain
	// verification arrives with 3.6 (d); until it is set no tenant has any, so
	// no tenant-owned sign-in provider can be turned on and none vouches for an
	// address (see orgSignInGate, trustsEmail).
	OrgDomains func(ctx context.Context, tenantID string) []string
	// ManagedDomain is the tenant that holds the domain of an address verified
	// and keeps others from making organisations on it ("" for none): the
	// in-memory map of internal/domains, asked by orgCreationBlocked.
	ManagedDomain func(ctx context.Context, email string) string
	// RouteDomain is where the domain of an address routes its sign-in: the
	// tenant that holds it verified and the provider it is routed to (the
	// in-memory map of internal/domains, asked by Discover).
	RouteDomain func(ctx context.Context, email string) (tenant, provider string, ok bool)
	// RoutedProviders is every provider some verified domain is routed to,
	// while the domain's tenant has features.domains.
	RoutedProviders func(ctx context.Context) []string
	// JoinDomain is how the domain of an address joins a tenant at sign-up
	// (3.6 d5): the tenant that holds it verified, the domain's key and its
	// join mode (store.JoinModeAuto or Request); ok false when it does not
	// (the in-memory map of internal/domains).
	JoinDomain func(ctx context.Context, email string) (tenant, domain, mode string, ok bool)
	// JoiningTenants is every tenant some verified domain joins people to.
	JoiningTenants func(ctx context.Context) []string
	Logger         *slog.Logger
	Now            func() time.Time
}

// Service is safe for concurrent use.
type Service struct {
	// marksOf reads what a person has read of the announcements.
	marksOf atomic.Pointer[MarksLoader]

	// jobs is the runner of the server's jobs (UseJobs).
	jobs atomic.Pointer[jobs.Runner]

	cfg    Config
	st     *store.Store
	log    *slog.Logger
	now    func() time.Time
	hasher *hasher
	// links is for the passwords of shared links: apart, so that they never hold up a sign-in.
	links  *hasher
	secure bool

	// ghGuarded is the client of a GitHub Enterprise Server's sign-in
	// (githubHTTPClient).
	ghGuarded     *http.Client
	ghGuardedOnce sync.Once

	usersExist atomic.Bool
	setupMu    sync.Mutex
	setupToken string // in memory only; "" once a user exists

	// Limits, all in memory and bounded: requests per address per minute, and
	// failures by address, by the username or email address typed and by the pair; the starts of single
	// sign-on have their own allowance.
	perMin                     *ratelimit.Window
	proxyUnnamed               sync.Once         // ClientAddr has warned
	auditIP                    *ratelimit.Window // auditThrottled: one row per address, reason and minute
	failIP, failUser, failPair *ratelimit.Lockout
	// tryPair holds the passwords being tried for a name from an address, and those that were wrong (gatePair).
	tryPair *ratelimit.Lockout
	// trying counts the passwords being tried now, by address and by pair (a key of failIP or tryPair).
	trying struct {
		sync.Mutex
		n map[string]int
	}
	// failTyped counts failed sign-ins by what was typed as failUser does, those with a mailed
	// code too, for the captcha that asks after failures: a wrong code is no reason to lock a password.
	failTyped *ratelimit.Lockout
	starts    *ratelimit.Bucket

	// The security settings in force (see security.go), the audit log, the
	// providers, passkeys and captcha.
	secPtr atomic.Pointer[secState]
	secMu  sync.Mutex
	keysMu sync.Mutex // the captcha's keys
	vault  *secrets.Service
	audit  *auditLog
	provs  *providerSet
	replay *authsaml.MemoryReplayCache
	// refetched is when each SAML provider's metadata was last read again
	// because a signature did not verify (samlkeys.go).
	refetchMu    sync.Mutex
	refetched    map[string]time.Time
	pk           *passkeyState
	capImg       *captcha.ImageGenerator
	capStore     *captcha.MemoryStore
	capTok       atomic.Pointer[tokenChecker]
	capSecretErr atomic.Bool
	// The tenants' own captcha providers (tenantcaptcha.go): kept in memory,
	// read at startup and again for one tenant when it changes.
	tenantCaptchaMu        sync.Mutex
	tenantCaptchaProviders atomic.Pointer[[]string]
	tenantCaptchaCache     struct {
		sync.RWMutex
		m map[string]*tenantCaptcha
	}

	// onNewUser is told whose usage rows a new account reached (its own and its
	// tenant's people), after it is made; nil: nobody is told.
	onNewUser func(ctx context.Context, touched []store.Touched)
	// onSignIn is told that a person signed in (a session was started for them,
	// not one held for a new password); nil: nobody is told.
	onSignIn func(ctx context.Context, userID string)

	// appWatch is told of the devices of apps (WatchApps).
	appWatch atomic.Pointer[AppWatch]

	// adminMu serialises changes that must keep one enabled administrator.
	adminMu sync.Mutex
	// credMu serialises changes that must keep one way to sign in, or the
	// number of addresses within its limit.
	credMu sync.Mutex

	cmu      sync.Mutex
	gen      uint64 // bumped by every eviction, so a slow lookup cannot resurrect what was evicted
	sessions map[string]*cachedSession
	users    map[string]*cachedUser
	negative map[string]negative
	// clientWrote is when each session's client was last written (client.go).
	clientWrote map[string]time.Time

	pending *pendingStore
	// ptests are the results of the administrators' test sign-ins (providertest.go).
	ptests providerTests

	// Mail (see mailcfg.go): the sender, the caps of an hour, and the settings
	// that say whether registration is open (set by the API's constructor).
	mail   *mail.Service
	mailMu sync.Mutex
	// tenantMailMu serializes the changes of tenants' senders; tenantMailOpen is
	// for tests (TrustTenantMailForTests).
	tenantMailMu   sync.Mutex
	tenantMailOpen atomic.Bool
	mailCaps       *ratelimit.Window // messages per typed address, per caller, per account for its own addresses
	heldCaps       *ratelimit.Window // messages that only the holder of an account is sent
	newDevices     *ratelimit.Window // messages about a new device, by account
	placeOf        atomic.Pointer[func(ctx context.Context, ip, lang string) mail.Place]
	testCaps       *ratelimit.Window // test messages
	invitePairs    *ratelimit.Window // invitation mails of one person to one address, a day (invitemail.go)
	inviteRunKey   []byte            // stands in for the server's key where there is none (inviteKey)
	regCaps        *ratelimit.Window // registrations per tenant
	joinCaps       *ratelimit.Window // requests to join by domain, per address and day
	emergencyCaps  *ratelimit.Window // emergency entries begun, per account and hour
	reverifyCaps   *ratelimit.Window // re-verification attempts, per account and per session
	reverifyMail   *ratelimit.Window // codes mailed for it, per account and hour
	reverifyMailMu sync.Mutex        // held over checking reverifyMail, queueing the code and spending it
	reverifyCodes  *reverifyCodes
	// The codes that sign in by mail (emailcode.go): the live codes and sign-up
	// tickets, the wait between two codes of an address, and its wrong codes.
	emailCodes *emailCodes
	// The codes that prove the address of an invitation, and the tokens they gave (invitecode.go).
	inviteCodes *emailCodes
	codeResend  *ratelimit.Window
	codeDaily   *ratelimit.Window
	codeFails   *ratelimit.Window
	// unreadyLast is the account an organisation's administrators were last told had stopped being its ready
	// emergency account, and when (emergency.go: toldJustNow); emergencyLostHook is for tests.
	unreadyMu         sync.Mutex
	unreadyLast       map[string]unreadyMark
	emergencyLostHook atomic.Pointer[func(user string)]
	// setupOpenHook, set by tests (OnSetupOpen), runs in Setup once it has found setup open, before the token is judged.
	setupOpenHook atomic.Pointer[func()]
	// later is the work afterAnswer runs after a request has been answered.
	later laterQueue
	// closing is set when Run stops, so that work that waits to start again does not.
	closing atomic.Bool
	// terms are the notices of changed terms under way (terms.go).
	terms termsNotices
	// mailFault, set by tests (FailMail), refuses a message of a kind as the queue would.
	mailFault atomic.Pointer[func(kind string) error]
	settings  atomic.Pointer[settings.Service]
	// meter counts the tenants' daily usage: the mail of a tenant is counted
	// there and held to rate.mailPerDay (mailDayLimit).
	meter atomic.Pointer[usage.Meter]
	// overDay is the day each tenant's key last wrote quota_exceeded.
	overDay sync.Map
}

type cachedSession struct {
	userID    string
	created   time.Time
	lastUsed  time.Time
	persisted time.Time // the last_used the database has
	held      bool
	holdBy    string // what a held session waits for: "" a passkey, HoldPassword a new password
	// restricted: the session of a disabled account (restricted.go).
	restricted bool
	signIn     bool // of ClientSignIn
	// device and platform are those of the app whose page's session it is (ClientApp).
	device, platform string
	loaded           time.Time
	// The organisation the session last chose and its proofs (3.7), as read
	// with the session. The map is replaced whole, never changed in place: a
	// request holds it without the lock.
	currentTenant string
	proofs        map[string]store.Proof
	// client and clientDay are the session's (client.go); they change in place, under s.cmu.
	client    clientinfo.Client
	clientDay string
}

type cachedUser struct {
	u store.User
	// access is what the person holds outside spaces, built with the entry.
	access authz.Subject
	// terms is what the person agreed to, by layer (version), read when the entry is
	// loaded (store.TermsAcceptedBy); the map is shared and never changed.
	terms map[string]string
	// marks is what the person read of the live announcements
	// (SetAnnouncementMarks); shared and never changed.
	marks map[string]bool
	// marksErr: they could not be read (such a copy is not cached).
	marksErr error
	loaded   time.Time
}

// Principal is who a request is from.
type Principal struct {
	User      store.User
	SessionID string // hash of the session cookie; "" for the built-in user
	// SessionCreated is when the session began (the sign-in).
	SessionCreated time.Time
	// Held: the session may only register a passkey (HeldBy "") or choose a
	// new password (HoldPassword), and sign out.
	Held   bool
	HeldBy string
	// Restricted: the session is of an account a site administrator disabled
	// (restricted.go). It reaches only what the API's allow-list names: its own
	// session, its account data, and signing out.
	Restricted bool
	// SignIn: the session is an app's sign-in on its way (apps.go). It reaches only what
	// finishing that needs.
	SignIn bool
	// Device is the device of the app whose page's session it is (apps.go), and Platform
	// that app's; "" for any other session.
	Device, Platform string
	// Access is what the person holds outside the content of spaces: their
	// permission keys (internal/authz). A grant never widens it, and no route
	// outside a space takes a grant.
	Access authz.Subject
	// CurrentTenant is the organisation the session last chose (3.7), "" when
	// it has not; it is only the fallback of a request that names none, and may
	// no longer be one the person is in (the API checks it).
	CurrentTenant string
	// Proofs are what the session proved, by tenant (3.7): the personal home's
	// is the sign-in, an organisation's a verification made for it since. Read
	// only: the map is shared with the session cache.
	Proofs map[string]store.Proof
	// Grant is set when the request is made with a credential of narrower
	// reach than the person (an API token, later an OAuth access token); nil
	// for a session and for the built-in user.
	Grant *Grant
}

// Grant is what a credential other than a session may do for its owner: the
// owner's own permissions narrowed to some spaces and to read or read and
// write. The owner's current permissions still apply; a grant never adds to
// them. It is immutable once made: callers share it.
type Grant struct {
	// Kind is "token" for an API token.
	Kind string
	ID   string
	Name string
	// Write: the grant reaches write as well as read.
	Write bool
	// Spaces are the ids of the spaces it names, sorted.
	Spaces []string
	// Tenant is the tenant the credential is bound to: what it acts in.
	Tenant string
	// Proof is how the session that made the credential had proved itself to
	// Tenant (see store.APIToken.Proof): what GrantGate judges at a request.
	Proof store.Proof
	// App and Made are of an authorization of a third-party app and of an API token:
	// which app it is ("" for a token and an app that is not known), and when it
	// was approved or made. The settings judge both at each request.
	App  string
	Made time.Time
	set  map[string]struct{}
	// reads are the named spaces the grant only reads in, though it writes in others.
	reads map[string]struct{}
	// Platform is the platform of an app (GrantApp), and all says that the grant names
	// every space its person reaches. floor is that of the app's access token.
	Platform string
	floor    int64
	all      bool
}

// BoundTo sets the tenant the grant acts in, on a grant just made (before it
// is shared), and returns it.
func (g *Grant) BoundTo(tenant string) *Grant {
	g.Tenant = tenant
	return g
}

// Proved sets how the session that made the grant had proved itself to its
// tenant, on a grant just made (before it is shared), and returns it.
func (g *Grant) Proved(p store.Proof) *Grant {
	g.Proof = p
	return g
}

// InTenant reports whether a space of tenant is one the credential may reach: it
// is bound to that tenant. (Single-user mode has no tenants: a credential or a
// space of none reaches all.)
func (g *Grant) InTenant(tenant string) bool {
	return g.Tenant == "" || tenant == "" || g.Tenant == tenant
}

// NewGrant makes a grant; spaces need not be sorted or free of repeats.
func NewGrant(kind, id, name string, write bool, spaceIDs []string) *Grant {
	set := make(map[string]struct{}, len(spaceIDs))
	for _, s := range spaceIDs {
		set[s] = struct{}{}
	}
	ids := make([]string, 0, len(set))
	for s := range set {
		ids = append(ids, s)
	}
	sort.Strings(ids)
	return &Grant{Kind: kind, ID: id, Name: name, Write: write, Spaces: ids, set: set}
}

// Names reports whether the grant names the space.
func (g *Grant) Names(spaceID string) bool { _, ok := g.set[spaceID]; return ok || g.all }

// Without is the grant naming none of ids besides. The grant itself is shared
// and is not changed.
func (g *Grant) Without(ids []string) *Grant {
	out := *g
	out.set = maps.Clone(g.set)
	for _, id := range ids {
		delete(out.set, id)
	}
	out.Spaces = slices.DeleteFunc(slices.Clone(g.Spaces), func(id string) bool { _, ok := out.set[id]; return !ok })
	return &out
}

// Of sets which app a grant just made is, and when it was approved or made
// (before it is shared), and returns it.
func (g *Grant) Of(app string, made time.Time) *Grant {
	g.App, g.Made = app, made
	return g
}

// ReadOnly is the grant without write. The grant itself is shared and is not
// changed.
func (g *Grant) ReadOnly() *Grant {
	if !g.Write {
		return g
	}
	out := *g
	out.Write = false
	return &out
}

// ReadIn is the grant only reading in ids besides. The grant itself is shared
// and is not changed.
func (g *Grant) ReadIn(ids []string) *Grant {
	out := *g
	out.reads = maps.Clone(g.reads)
	if out.reads == nil {
		out.reads = map[string]struct{}{}
	}
	for _, id := range ids {
		out.reads[id] = struct{}{}
	}
	return &out
}

// WritesIn reports whether the grant writes in a space it names.
func (g *Grant) WritesIn(spaceID string) bool {
	_, read := g.reads[spaceID]
	return g.Write && !read
}

// PermsIn is the most the grant gives in a space it names.
func (g *Grant) PermsIn(spaceID string) perm.Set {
	if g.WritesIn(spaceID) {
		return perm.Of(perm.Read, perm.Write)
	}
	return perm.Of(perm.Read)
}

// Access is "read" or "write".
func (g *Grant) Access() string {
	if g.Write {
		return "write"
	}
	return "read"
}

// Perms is the most the grant gives in a space it names.
func (g *Grant) Perms() perm.Set {
	if g.Write {
		return perm.Of(perm.Read, perm.Write)
	}
	return perm.Of(perm.Read)
}

// New returns the service, and while there is no user at all makes the setup
// token (read it with SetupToken).
func New(ctx context.Context, cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Spaces == nil {
		return nil, errors.New("auth: a store and a space manager are required")
	}
	if cfg.MakeUsername == nil {
		cfg.MakeUsername = MakeUsername
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SessionIdle <= 0 {
		cfg.SessionIdle = DefaultSessionIdle
	}
	if cfg.SessionMax <= 0 {
		cfg.SessionMax = DefaultSessionMax
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	h, err := newHasher(cfg.Password, cfg.HashConcurrency)
	if err != nil {
		return nil, err
	}
	s := &Service{
		cfg: cfg, st: cfg.Store, log: cfg.Logger, now: cfg.Now, hasher: h, links: h.apart(linkHashesAtOnce),
		audit: newAuditLog(), provs: newProviderSet(), replay: authsaml.NewMemoryReplayCache(authsaml.DefaultReplayCacheCapacity),
		sessions: map[string]*cachedSession{}, users: map[string]*cachedUser{}, negative: map[string]negative{}, clientWrote: map[string]time.Time{},
		pending: newPendingStore(cfg.Now),
	}
	s.initLimits(cfg.Now)
	s.vault = secrets.Of(cfg.Store, s.rawBox())
	s.settings.Store(settings.Of(cfg.Store))
	// A tenant's custom roles give nothing while it does not have the feature (the subject builder asks this, outside
	// any transaction), and the cached subjects are read again when the settings change.
	cfg.Store.SetRoleGate(func(ctx context.Context, tenant string) bool {
		set := s.settings.Load()
		return set == nil || set.On(ctx, tenant, settings.FeatureCustomRoles)
	})
	s.settings.Load().OnInvalidate(s.settingsChanged)
	s.bindSettings()
	mo := cfg.Mail
	if mo.Now == nil {
		mo.Now = cfg.Now
	}
	if mo.Logger == nil {
		mo.Logger = cfg.Logger
	}
	if mo.Hello == "" {
		mo.Hello = mailHello(s.publicHost())
	}
	s.mail = mail.New(mo)
	s.mail.SetEnded(s.mailEnded)
	s.mail.SetClaim(s.mailClaimed)
	s.initCaptcha()
	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("auth: the public URL must look like https://notes.example.com")
		}
		s.secure = u.Scheme == "https"
	}
	s.sec(ctx) // reads the settings, and builds what depends on them
	if err := s.loadMail(ctx); err != nil {
		return nil, err
	}
	s.mail.SetRouteAllowed(func(tenant string) bool {
		set := s.settings.Load()
		return set == nil || set.On(context.Background(), tenant, settings.MailOwnSender)
	})
	if err := s.loadTenantMail(ctx); err != nil {
		return nil, err
	}
	if err := s.loadTenantCaptcha(ctx); err != nil {
		return nil, err
	}
	if err := s.reloadProviders(ctx); err != nil {
		return nil, err
	}
	if err := s.initPasskeys(ctx); err != nil {
		return nil, err
	}
	exists, err := store.HasUsers(ctx, s.st.Q())
	if err != nil {
		return nil, err
	}
	if exists {
		s.usersExist.Store(true)
	} else {
		s.setupToken = randomToken()
	}
	// A custom role held through a group follows the group's people at once.
	cfg.Spaces.OnMembershipChanged(s.membershipChanged)
	return s, nil
}

// SetupToken is the first-run token, or "" once an account exists. It is kept
// only in memory and is meant to be logged once at start-up.
func (s *Service) SetupToken() string {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.usersExist.Load() {
		return ""
	}
	return s.setupToken
}

// SetupOpen reports whether no account exists yet. Once one does, it stays
// true without asking the database again.
func (s *Service) SetupOpen(ctx context.Context) (bool, error) {
	if s.usersExist.Load() {
		return false, nil
	}
	ok, err := store.HasUsers(ctx, s.st.Q())
	if err != nil {
		return false, err
	}
	if ok {
		s.markUsersExist()
	}
	return !ok, nil
}

// OnNewUser installs what is told whose usage a new account reached (the quotas
// look at the person and at the tenant's people). Call it before serving.
func (s *Service) OnNewUser(fn func(ctx context.Context, touched []store.Touched)) { s.onNewUser = fn }

// OnSignIn installs what is told that a person signed in (the spaces of theirs
// that are not on the server are fetched again for them). Call it before serving.
func (s *Service) OnSignIn(fn func(ctx context.Context, userID string)) { s.onSignIn = fn }

func (s *Service) markUsersExist() {
	s.setupMu.Lock()
	s.usersExist.Store(true)
	s.setupToken = ""
	s.setupMu.Unlock()
}

// ClientAddr is the client address used for rate limits.
//
// A proxy nobody named makes one address of everybody behind it, who then share the limits of one: said once in the log.
func (s *Service) ClientAddr(r *http.Request) string {
	if len(s.cfg.TrustedProxies) == 0 && r.Header.Get("X-Forwarded-For") != "" {
		if peer := parseHost(r.RemoteAddr); peer.IsLoopback() || peer.IsPrivate() {
			s.proxyUnnamed.Do(func() {
				s.log.Warn("requests seem to come through a proxy that --trusted-proxy does not name: everybody behind it shares the limits of one address", "proxy", peer.String())
			})
		}
	}
	return ClientAddr(r, s.cfg.TrustedProxies)
}

// --- cookies -----------------------------------------------------------------

// SessionCookieName is __Host-petalbook_session over https, which a browser
// then refuses to set from another host or path, and petalbook_session over
// plain http (where the prefix is not allowed).
func (s *Service) SessionCookieName() string { return s.cookieName("petalbook_session") }

func (s *Service) cookieName(base string) string {
	if s.secure {
		return "__Host-" + base
	}
	return base
}

func (s *Service) newCookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode}
}

// FlowCookieName is the name of a cookie that ties a short flow (connecting a
// GitHub account) to the browser that started it, with the same prefix rule as
// the session cookie.
func (s *Service) FlowCookieName(base string) string { return s.cookieName(base) }

// FlowCookie carries the binding value of such a flow to the browser for ttl.
func (s *Service) FlowCookie(base, value string, ttl time.Duration) *http.Cookie {
	return s.newCookie(s.cookieName(base), value, int(ttl/time.Second))
}

// ClearFlowCookie tells the browser to drop it.
func (s *Service) ClearFlowCookie(base string) *http.Cookie {
	return s.newCookie(s.cookieName(base), "", -1)
}

// PathCookie is a cookie for one path of the server only, which no other site's
// page can make a browser send.
func (s *Service) PathCookie(name, value, path string, ttl time.Duration) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: path, MaxAge: int(ttl / time.Second), HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteStrictMode}
}

// SessionCookie carries a new session token to the browser, for as long as
// the session may last: the sessions.maxDays of its person's tenant (the
// site's when the session cannot be found).
func (s *Service) SessionCookie(ctx context.Context, token string) *http.Cookie {
	st := s.sec(ctx)
	max := st.max
	if row, _, err := store.LookupSession(ctx, s.st.Q(), hashToken(token)); err == nil {
		if u, _, err := s.cachedEntry(ctx, row.UserID); err == nil {
			if _, m := s.lifetimesOfPerson(ctx, st, u); m > 0 { // the personal home's
				max = m
			}
		}
		switch {
		case restrictedMethod(row.Method):
			max = min(max, RestrictedLifetime)
		case row.Client == ClientApp:
			max = min(max, AppSessionLifetime)
		}
	}
	return s.newCookie(s.SessionCookieName(), token, int(max/time.Second))
}

// ClearSessionCookie tells the browser to drop its session.
func (s *Service) ClearSessionCookie() *http.Cookie {
	return s.newCookie(s.SessionCookieName(), "", -1)
}

// --- helpers -----------------------------------------------------------------

func randomToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("auth: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

func ctEqual(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func retryAfter(d time.Duration) *Error {
	return &Error{Kind: RateLimited, Msg: "Too many attempts; wait a little and try again.", RetryAfter: d}
}

// newID is a page-shaped id, for rows that retry on a taken id (accounts, registrations) or are made rarely
// (tenants, providers).
func (s *Service) newID() string { return page.NewID(s.now()) }

// newRowID is an id that does not meet another made in the same second (store.NewRowID), for rows made in bursts
// whose insert does not retry: invitations of a batch, the mails they send, links of sign-ins, join requests.
func (s *Service) newRowID() string { return store.NewRowID(s.now()) }

// --- validation --------------------------------------------------------------

// NormalizeUsername drops one leading @ (a username is shown with one), folds
// ASCII upper case to lower and checks the form: 2-32 characters of a-z, 0-9,
// '.', '_', '-', starting with a letter or digit.
// Only ASCII is folded: Unicode folding would map some other characters onto
// ASCII letters.
func NormalizeUsername(in string) (string, error) {
	b := []byte(strings.TrimPrefix(strings.TrimSpace(in), "@"))
	if len(b) < 2 || len(b) > 32 {
		return "", errf(Invalid, "A username is 2 to 32 characters.")
	}
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
			c = b[i]
		}
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if !alnum && (i == 0 || (c != '.' && c != '_' && c != '-')) {
			return "", errf(Invalid, "A username uses a-z, 0-9, '.', '_' and '-', and starts with a letter or digit.")
		}
	}
	return string(b), nil
}

func cleanDisplayName(in string) (string, error) {
	n := strings.TrimSpace(in)
	if c := utf8.RuneCountInString(n); c < 1 || c > 100 || !utf8.ValidString(n) {
		return "", errf(Invalid, "A name is 1 to 100 characters.")
	}
	if strings.IndexFunc(n, func(r rune) bool { return r < 0x20 || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 }) >= 0 {
		return "", errf(Invalid, "A name cannot contain control characters.")
	}
	// Others see the name: an address in it would be seen with it.
	if spaces.HoldsAddress(n) {
		return "", errf(Invalid, "Enter a name, not an email address.")
	}
	return n, nil
}

// cleanEmail checks the form of an address: an @ that is neither first nor
// last, at most 254 bytes, no space, control or format character, < or >, no
// dot at the end, and a store.EmailKey (which has no empty label). It lets characters outside ASCII through: whether those
// may be set is the site's (see Service.cleanEmailFor).
func cleanEmail(in string) (string, error) {
	e := strings.TrimSpace(in)
	if e == "" {
		return "", nil
	}
	at := strings.LastIndex(e, "@")
	if len(e) > 254 || at < 1 || at == len(e)-1 || !utf8.ValidString(e) || strings.ContainsFunc(e, func(r rune) bool {
		return r <= 0x20 || r == 0x7f || r == '<' || r == '>' || unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	}) {
		return "", errf(Invalid, "That does not look like an email address.")
	}
	// The key leaves out the root's dot at the end of the domain (so that it
	// is not a second spelling); an address that has one is not stored.
	if _, ok := store.EmailKey(e); !ok || strings.HasSuffix(e, ".") {
		return "", errf(Invalid, "That does not look like an email address.")
	}
	return e, nil
}

// errNotASCII refuses an address outside ASCII while users.emailNonAscii is off.
func errNotASCII() *Error {
	return coded(400, "email_not_ascii", "Addresses with characters outside ASCII are not accepted on this server.")
}

// errEmailTaken is an address another account holds.
func errEmailTaken() *Error {
	return coded(409, "email_taken", "Another account has that email address.")
}

// emailErr turns store.ErrEmailTaken into its answer.
func emailErr(err error) error {
	if errors.Is(err, store.ErrEmailTaken) {
		return errEmailTaken()
	}
	return err
}

// nonASCIIEmail says whether addresses outside ASCII may be set (the site's
// users.emailNonAscii, from the settings cache; off when there is none).
func (s *Service) nonASCIIEmail(ctx context.Context) bool {
	st := s.settings.Load()
	if st == nil {
		return false
	}
	e, err := st.Get(ctx, "", settings.UsersEmailNonASCII)
	if err != nil {
		return false
	}
	on, _ := e.Value.(bool)
	return on
}

// cleanEmailFor is cleanEmail with the site's rule on addresses outside ASCII.
func (s *Service) cleanEmailFor(ctx context.Context, in string) (string, error) {
	e, err := cleanEmail(in)
	if err != nil || e == "" {
		return e, err
	}
	if !store.EmailIsASCII(e) && !s.nonASCIIEmail(ctx) {
		return "", errNotASCII()
	}
	return e, nil
}

// mailable says whether account mail (a link that signs in, a reset) may go
// to a stored address: it has a key, and it is ASCII or the site accepts
// addresses outside ASCII (sending to one needs a relay with SMTPUTF8).
func (s *Service) mailable(ctx context.Context, email string) bool {
	if _, ok := store.EmailKey(email); email == "" || !ok {
		return false
	}
	return store.EmailIsASCII(email) || s.nonASCIIEmail(ctx)
}

func checkRole(r string) error {
	if r != "admin" && r != "member" && r != authz.RoleViewer {
		return errf(Invalid, "Role is admin, member or viewer.")
	}
	return nil
}

// --- creating accounts -------------------------------------------------------

// CreateParams describes an account to make.
type CreateParams struct {
	// Username is the one an administrator or the command line gives, "" for one
	// made from the name (MakeUsername), as everybody who comes in themselves has.
	Username string
	Name     string // defaults to the username
	Email    string
	Role     string // admin, member or viewer
	Password string // "" for an account that signs in through an identity only
	Identity *IdentityParams
	// Lang is the language of the account: what the request says it is (the
	// person signing up, accepting an invitation, signing in with a provider)
	// or an administrator gave; "" for none. It is read as a language
	// (locale.Resolve) and kept as a registry tag.
	Lang     string
	InviteID string   // the invite this account uses up
	Groups   []string // local groups of the tenant the account joins, from the invite
	// Setup makes this the first account: it fails with ErrExists if any
	// account exists, even when two setups run at once. FirstOK is the
	// command-line form: it also records that an account exists, but never refuses.
	Setup, FirstOK bool
	// EmailVerified: the address was proved (a confirmed registration,
	// VerifiedBy "") or a trusted sign-in vouched for it (VerifiedBy
	// store.VerifiedByProvider).
	EmailVerified bool
	VerifiedBy    string
	// TakeUnverified takes a verified address from another account that holds
	// it unverified; that account is told and the move audited. DropTakenEmail
	// makes the account without an address when another account holds it (a
	// sign-in); otherwise that is 409 email_taken.
	TakeUnverified, DropTakenEmail bool
	// TenantID is the tenant the account is made in (the default tenant when
	// empty); SiteAdmin makes an administrator one of the whole server. An
	// invite decides both (see AcceptInvite), and the first account is always a
	// site administrator of the default tenant.
	TenantID  string
	SiteAdmin bool
	// Via is how the account came into its tenant (store.ViaInvite and the
	// others): the membership it is given there says so (store.ViaAdmin when
	// empty; a NewTenant is always ViaCreated). The default tenant, everyone's
	// home, has no memberships.
	Via string
	// PasswordHash is a hash already made (a confirmed registration); it is
	// used instead of Password. RegistrationID is the pending registration the
	// account uses up, and Terms what the person accepted ("" for none).
	PasswordHash   string
	RegistrationID string
	Terms          string
	// JoinRequestID is the pending request to join the tenant that an
	// administrator (JoinDecidedBy) approves by making the account (3.6 d5):
	// its approval is written in the same transaction.
	JoinRequestID, JoinDecidedBy string
	// NewTenant makes the account's tenant in the same transaction, with the
	// account as its administrator (Role must be admin; SiteAdmin and TenantID
	// are ignored). CreateUser fills in the tenant it made.
	NewTenant *NewTenant
	// AfterCreate runs in the transaction that makes the account, after its row,
	// address and space: what must stand or fall with the account (the way an
	// administrator lets the person in) is written here. An error undoes the
	// account. It must touch nothing but q (never the settings: see CreateUser).
	AfterCreate func(ctx context.Context, q store.Q, u store.User) error
}

// NewTenant is the tenant an account makes with itself (an organisation a
// person registers). Slug may be given a numeric suffix when it is taken in the
// meantime; Made is the tenant as it was stored.
type NewTenant struct {
	Name, Slug string
	// PlanSlug is the plan it starts with, "" for none (a plan that does not
	// exist is none).
	PlanSlug string
	// MaxPerPerson is how many the person may have made; the count is read in
	// the transaction.
	MaxPerPerson int
	Made         store.Tenant
}

// errOrgLimit is the refusal of an organisation over the person's cap.
var errOrgLimit = coded(403, "org_limit", "No more organisations can be made.")

// IdentityParams is a linked account to attach: the provider's own id (never
// its issuer), the subject there, and what the provider said of the address.
type IdentityParams struct {
	ProviderID, Subject, Label string
	Email                      string
	EmailTrusted               bool
	// Tokens is store.Link's.
	Tokens string
}

// errInUse is an account another person has linked already.
var errInUse = errf(Conflict, "That account is linked to another person.")

// CreateUser makes an account with its personal space. Everything that must
// stand or fall together (the row, the password, the identity, the invite, the
// space) happens in one transaction, and the repository is made first and
// removed again if the transaction fails, so no half-made account or space is
// ever visible.
func (s *Service) CreateUser(ctx context.Context, p CreateParams) (*store.User, error) {
	username, name := "", ""
	var err error
	if strings.TrimSpace(p.Username) != "" {
		if username, err = NormalizeUsername(p.Username); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(p.Name) != "" {
		if name, err = cleanDisplayName(p.Name); err != nil {
			return nil, err
		}
	}
	email, err := s.cleanEmailFor(ctx, p.Email)
	if err != nil {
		return nil, err
	}
	if err := checkRole(p.Role); err != nil {
		return nil, err
	}
	pwHash := p.PasswordHash
	if p.Password != "" {
		if err := CheckPassword(p.Password); err != nil {
			return nil, err
		}
		if pwHash, err = s.hasher.hash(ctx, p.Password); err != nil {
			return nil, err
		}
	}
	// Cheap refusals before a repository is made.
	if p.Setup {
		if open, err := s.SetupOpen(ctx); err != nil {
			return nil, err
		} else if !open {
			return nil, errf(Exists, "An account already exists.")
		}
	}
	if username != "" {
		if _, err := store.GetUserByUsername(ctx, s.st.Q(), username); err == nil {
			return nil, errf(Exists, "That username is taken.")
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}

	// An account made without saying where (setup, the command line) is in the
	// default tenant, and an administrator of it is one of the server, as every
	// administrator was before tenants. An invite or a provider says where, and
	// whether.
	if p.Setup {
		p.TenantID, p.SiteAdmin = store.DefaultTenantID, true
	}
	if p.TenantID == "" {
		p.TenantID, p.SiteAdmin = store.DefaultTenantID, store.IsAdminRole(p.Role)
	}
	via := p.Via
	if p.NewTenant != nil {
		via = store.ViaCreated
	}
	if via == "" {
		// Code that makes an account in a tenant and says nothing of how: an
		// administrator's act (every way of the product names its own).
		via = store.ViaAdmin
	}
	var planID string
	if nt := p.NewTenant; nt != nil {
		if !store.IsAdminRole(p.Role) {
			return nil, errf(Invalid, "The first account of an organisation is its administrator.")
		}
		nt.Made = store.Tenant{ID: s.newID(), Slug: nt.Slug, Name: nt.Name, Origin: store.OriginSelf, Created: s.now().UTC(), Updated: s.now().UTC()}
		p.TenantID, p.SiteAdmin = nt.Made.ID, false
		if nt.PlanSlug != "" {
			if pl, err := store.GetPlanBySlug(ctx, s.st.Q(), nt.PlanSlug); err == nil {
				planID = pl.ID
			} else if !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		}
	}
	u := store.User{Lang: locale.Resolve(p.Lang), Username: username, Name: name, Email: email, EmailVerified: p.EmailVerified && email != "", Role: p.Role, Created: s.now().UTC(),
		SiteAdmin: store.IsSiteAdminRole(p.Role, p.SiteAdmin)}
	// The space is staged in each attempt below, once the id and the username are
	// chosen: its first commits name the account, and a try that is given up
	// must not leave its names in them.
	var stg *spaces.Staged
	var released *store.Released
	var stamped func()
	var joined []string
	// What the transaction needs of the settings is read before it: a read of
	// them may take a second connection of the pool, and accounts made as many
	// at a time as the pool has connections would each hold one and wait for
	// another. Nothing inside the transaction below may touch the settings.
	var peopleCap *int64
	if !p.Setup && p.NewTenant == nil {
		var err error
		if peopleCap, err = s.PeopleCap(ctx, p.TenantID); err != nil {
			return nil, err
		}
	}
	made := "" // what the username is made from
	if username == "" {
		made = s.usernameSource(ctx, name)
	}
	taken := 0 // the made usernames that met an account
	for attempt := 0; ; attempt++ {
		u.ID = s.newID()
		cand := u
		released, stamped, joined = nil, nil, nil
		if username == "" {
			cand.Username = s.cfg.MakeUsername(made, taken)
		}
		if name == "" {
			cand.Name = cand.Username
		}
		if stg != nil {
			stg.Abort()
		}
		if stg, err = s.cfg.Spaces.Stage("My notes", spaces.IdentityOf(cand)); err != nil {
			return nil, err
		}
		if p.NewTenant != nil {
			p.NewTenant.Made.CreatedBy = cand.ID
		}
		err = s.st.Tx(ctx, func(q store.Q) error {
			switch {
			case p.Setup:
				if err := store.MarkFirstUser(ctx, q, true, s.now()); err != nil {
					return err
				}
			case p.FirstOK:
				if err := store.MarkFirstUser(ctx, q, false, s.now()); err != nil {
					return err
				}
			}
			if p.InviteID != "" {
				if ok, err := store.UseInvite(ctx, q, p.InviteID, cand.ID, s.now()); err != nil {
					return err
				} else if !ok {
					return errf(NotFound, "That invite is not valid.")
				}
			}
			if p.RegistrationID != "" {
				if ok, err := store.DeleteRegistration(ctx, q, p.RegistrationID); err != nil {
					return err
				} else if !ok {
					return errf(NotFound, "That link is not valid, or has expired.")
				}
			}
			if p.JoinRequestID != "" {
				if ok, err := store.DecideJoinRequest(ctx, q, p.TenantID, p.JoinRequestID, store.JoinApproved, p.JoinDecidedBy, cand.ID, s.now()); err != nil {
					return err
				} else if !ok {
					return errJoinDecided()
				}
			}
			// An organisation the account makes: the tenant first (the user row
			// refers to it), within the cap of the person and of the server.
			if nt := p.NewTenant; nt != nil {
				if n, err := store.CountTenantsCreatedBy(ctx, q, cand.ID); err != nil {
					return err
				} else if n >= nt.MaxPerPerson {
					return errOrgLimit
				}
				if err := store.InsertTenant(ctx, q, nt.Made); err != nil {
					return err
				}
				var err error
				if stamped, err = s.settings.Load().StampNewTenant(ctx, q, nt.Made.ID, cand.ID, ""); err != nil {
					return err
				}
				if planID != "" {
					if err := store.SetTenantPlan(ctx, q, nt.Made.ID, planID); err != nil {
						return err
					}
				}
			}
			// The tenant must exist, and take new people: an invite of a disabled
			// tenant is no invite.
			if t, err := store.GetTenant(ctx, q, p.TenantID); errors.Is(err, store.ErrNotFound) || err == nil && t.Disabled {
				return errf(NotFound, "That invite is not valid.")
			} else if err != nil {
				return err
			}
			// The row without its address, then the address by the rules of
			// every address (store.SetPrimaryEmail), in the same transaction.
			// It checks who holds the address in this transaction; another
			// writer that takes it in between meets the unique index, and the
			// call's savepoint keeps this transaction usable for DropTakenEmail.
			row := cand
			row.Email, row.EmailVerified = "", false
			row.Role = "" // the role is the membership's, written below with the way in
			if err := store.InsertUser(ctx, q, row); err != nil {
				return err
			}
			// The organisation the account is made in decides which welcome template it is given.
			if p.TenantID != store.DefaultTenantID {
				if err := store.SetWelcomeTenant(ctx, q, cand.ID, p.TenantID); err != nil {
					return err
				}
			}
			// The cap of the personal home is checked after the row is counted, for
			// a personal account only: the site's settings govern personal
			// accounts, and an organisation is bounded by its own quota.people
			// (owner's ruling of 2026-11-27), so an account an organisation makes
			// is neither counted by this cap nor checked against it. The insert
			// locks the tenant's usage row until the transaction ends, so
			// concurrent accounts count one after the other (READ COMMITTED
			// included). An organisation's cap is AddMembership's, below. The
			// first account is not held to a cap that is no one's yet.
			if !p.Setup && p.NewTenant == nil && p.TenantID == store.DefaultTenantID {
				if err := withinHomePeople(ctx, q, peopleCap, p.FirstOK); err != nil {
					return err
				}
			}
			// The account is in its tenant (3.7), and its role is the membership's.
			// The default tenant is everyone's home and has a row only for a
			// role that is not the one a person has there without one.
			if p.TenantID != store.DefaultTenantID {
				if _, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: p.TenantID, User: cand.ID, Role: cand.Role, Via: via,
					Now: s.now(), PeopleCap: peopleCap}); errors.Is(err, store.ErrPeopleLimit) {
					return errPeopleLimit()
				} else if err != nil {
					return err
				}
			} else if !store.HomeRoleIsImplicit(store.DefaultTenantID, cand.Role, cand.SiteAdmin) {
				if err := store.SetRole(ctx, q, cand.ID, cand.Role); err != nil {
					return err
				}
			}
			if cand.Email != "" {
				r, err := store.SetPrimaryEmail(ctx, q, cand.ID, cand.Email, cand.EmailVerified, p.VerifiedBy,
					store.PrimaryOpts{TakeUnverified: p.TakeUnverified && cand.EmailVerified, Now: cand.Created})
				switch {
				case errors.Is(err, store.ErrEmailTaken) && p.DropTakenEmail:
					cand.Email, cand.EmailVerified = "", false
				case err != nil:
					return emailErr(err)
				}
				released = r
			}
			if pwHash != "" {
				if err := store.SetPasswordHash(ctx, q, cand.ID, pwHash, s.now()); err != nil {
					return err
				}
			}
			if len(p.Groups) > 0 {
				var err error
				if joined, err = s.joinInvitedGroups(ctx, q, cand, p.Groups); err != nil {
					return err
				}
			}
			for _, a := range decodeTerms(p.Terms) {
				a.UserID = cand.ID
				if err := store.PutTermsAcceptance(ctx, q, a); err != nil {
					return err
				}
			}
			if p.Identity != nil {
				if err := store.InsertLink(ctx, q, store.Link{ID: s.newRowID(), ProviderID: p.Identity.ProviderID, UserID: cand.ID, Subject: p.Identity.Subject,
					Email: p.Identity.Email, EmailTrusted: p.Identity.EmailTrusted, SignIn: true, Label: p.Identity.Label, Created: s.now(), LastUsed: s.now(), Tokens: p.Identity.Tokens}); err != nil {
					return err
				}
			}
			// A personal space always lives in the default tenant, whatever
			// organisation the person joins.
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, stg.ID(), stg.Name(), cand.ID, "", store.AttachmentsGit, s.now()); err != nil {
				return err
			}
			if err := store.AddMember(ctx, q, stg.ID(), cand.ID, "owner", s.now()); err != nil {
				return err
			}
			if p.AfterCreate != nil {
				return p.AfterCreate(ctx, q, cand)
			}
			return nil
		})
		if err == nil {
			u = cand
			break
		}
		if errors.Is(err, store.ErrLinkSubjectTaken) {
			err = errInUse
		}
		if on, ok := store.UniqueOn(err); ok {
			switch {
			case p.NewTenant != nil && store.TenantSlugClash(err) && attempt < 20:
				// Someone took the slug since it was checked: a number is added.
				p.NewTenant.Made.Slug = suffixedSlug(p.NewTenant.Slug, attempt)
				continue
			case strings.Contains(on, "username"):
				if taken++; username == "" && taken < maxMadeUsernameTries {
					continue
				}
				err = errf(Exists, "That username is taken.")
			case attempt < 5:
				continue // the generated id was taken: try another
			}
		}
		if errors.Is(err, store.ErrExists) {
			err = errf(Exists, "An account already exists.")
		}
		stg.Abort()
		return nil, err
	}
	stg.Commit(u.ID)
	s.auditInvited(p.TenantID, u, joined)
	if stamped != nil {
		stamped()
	}
	if p.NewTenant != nil {
		if err := s.st.TenantStateReload(ctx); err != nil {
			s.log.Warn("could not reload the tenants", "error", err)
		}
	}
	s.markUsersExist()
	if released != nil {
		s.emailReleased(ctx, *released, u)
	}
	if u.EmailVerified {
		s.addressProved(ctx, u.Email)
	}
	if s.onNewUser != nil {
		touched := []store.Touched{{UserID: u.ID, TenantID: store.DefaultTenantID}}
		if p.TenantID != store.DefaultTenantID {
			touched = append(touched, store.Touched{TenantID: p.TenantID})
		}
		s.onNewUser(context.WithoutCancel(ctx), touched)
	}
	return &u, nil
}

// suffixedSlug is slug with -2, -3, ... added (n counts the tries before).
func suffixedSlug(base string, n int) string {
	suf := "-" + itoa(n+2)
	if len(base)+len(suf) > 32 {
		base = base[:32-len(suf)]
	}
	return base + suf
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for ; n > 0; n /= 10 {
		i--
		b[i] = byte('0' + n%10)
	}
	return string(b[i:])
}

// FindAccount is the account a command names: by an address its account holds
// (verified or not: whoever has the machine is asked for no proof), or by its
// username.
func FindAccount(ctx context.Context, q store.Q, login string) (*store.User, error) {
	var u *store.User
	var err error
	if typedAddress(login) {
		var row *store.EmailRow
		if row, err = store.EmailOwner(ctx, q, strings.TrimSpace(login)); err == nil && !row.UserDeleted {
			u, err = store.GetUser(ctx, q, store.AllTenants(), row.UserID)
		} else if err == nil {
			err = store.ErrNotFound
		}
	} else {
		un, nerr := NormalizeUsername(login)
		if nerr != nil {
			return nil, nerr
		}
		u, err = store.GetUserByUsername(ctx, q, un)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, errf(NotFound, "No user %q.", strings.TrimSpace(login))
	}
	return u, err
}

// SetPassword sets a user's password without asking for the old one and ends
// all their sessions and the sign-ins of their devices, which would make new
// ones: the command-line tool, for when nobody can sign in. login
// is an address or a username (FindAccount); it returns the username of the
// account it found.
func (s *Service) SetPassword(ctx context.Context, login, password string) (string, error) {
	if err := CheckPassword(password); err != nil {
		return "", err
	}
	u, err := FindAccount(ctx, s.st.Q(), login)
	if err != nil {
		return "", err
	}
	hash, err := s.hasher.hash(ctx, password)
	if err != nil {
		return "", err
	}
	var ended []store.AppDevice
	err = s.st.Tx(ctx, func(q store.Q) error {
		if err := store.SetPasswordHash(ctx, q, u.ID, hash, s.now()); err != nil {
			return err
		}
		if err := store.DeleteResetTokens(ctx, q, u.ID); err != nil {
			return err
		}
		if ended, err = store.EndAppDevices(ctx, q, u.ID, nil, "admin", store.AppSignedOut, s.now()); err != nil {
			return err
		}
		return store.DeleteUserSessions(ctx, q, u.ID, "", store.EndPassword, s.now())
	})
	if err != nil {
		return "", err
	}
	s.evictUser(u.ID, "")
	s.devicesEnded(ended)
	return u.Username, nil
}

// Users lists the accounts in the scope, oldest first (administrators only; the API checks).
func (s *Service) Users(ctx context.Context, sc store.Scope) ([]store.User, error) {
	return store.ListUsers(ctx, s.st.Q(), sc)
}

// FindUsers lists the accounts whose username or name contains query (ignoring
// case), oldest first, at most limit of them (limit <= 0: no limit). enabledOnly
// leaves the disabled accounts out before the limit counts.
func (s *Service) FindUsers(ctx context.Context, sc store.Scope, query string, enabledOnly bool, limit int) ([]store.User, error) {
	return store.SearchUsers(ctx, s.st.Q(), s.st.Dialect(), sc, query, enabledOnly, limit)
}
