package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/domains"
	"petalbook.app/server/internal/domains/domainstest"
	"petalbook.app/server/internal/forge"
	"petalbook.app/server/internal/forge/forgetest"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/tenanthosts"
	"petalbook.app/server/internal/tokens"
)

// clock is a settable time shared by the services of a fixture.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fastPasswords keeps the tests quick; the real parameters are tested apart.
var fastPasswords = auth.PasswordParams{MemoryKiB: 64, Time: 1, Threads: 1}

type acc struct {
	t      *testing.T
	dir    string
	st     *store.Store
	mgr    *spaces.Manager
	auth   *auth.Service
	drafts *drafts.Service
	tokens *tokens.Service
	oauth  *oauth.Service
	clock  *clock
	h      *api.Handler
	public string
	// apiOpts are the options the handler was made with (see restart).
	apiOpts api.Options
	// With accOpts.github: the fake GitHub and the server's use of it.
	fake  *githubapptest.Fake
	ghsvc *github.Service
	// With accOpts.github: the manager of the GitHub providers an administrator adds,
	// and (accOpts.github2) a second fake GitHub for them to be on.
	ghm   *github.Manager
	fake2 *githubapptest.Fake
	// linkTokens is the one token service of every provider with tokens (as the server has).
	linkTokens *connections.Tokens
	// With accOpts.forges: a fake GitLab and a fake Gitea, and the manager of the
	// providers an administrator sets up.
	gl, gt *forgetest.Fake
	fm     *forge.Manager
	// dns is the DNS the email domains' checks ask; domains the service (its
	// recheck is run by the tests, RecheckDue).
	dns     *domainstest.Fake
	domains *domains.Service
	// hosts is the organisations' hosts (accOpts.hostBase, accOpts.hosts); nil without.
	hosts *tenanthosts.Service
	// noAutoEmergency turns off the emergency account a request that turns an organisation's
	// signin.ssoOnly on is given when it has none (emergency_helpers_test.go).
	noAutoEmergency bool
	// usernames are the ones this test's accounts get.
	usernames *testNames
}

type accOpts struct {
	public string
	// apps are the apps for phones of the server.
	apps apphost.Apps
	// sso, when set, is made the site provider "sso" (OpenID Connect, named
	// "Company SSO", on) before the server starts; ssoOpen opens the site's registration
	// mode, so that its sign-ins make accounts (the default, invite, makes none).
	sso     *fakeIDP
	ssoOpen bool
	httpc   *http.Client
	proxies []string
	mod     func(*auth.Config)
	// maxSpaces is how many spaces one user may own (0: no limit).
	maxSpaces int
	// defaultQuota leaves quota.spacesPerPerson at the registry's default (3);
	// otherwise most tests, which make more spaces than that, lift it to 20.
	defaultQuota bool
	// spaces and draftCfg adjust the manager and the draft service.
	spaces   func(*spaces.Options)
	draftCfg func(*drafts.Config)
	// dailyFetch replaces the fetcher of external daily text (tests talk to a server of their own).
	dailyFetch *dailyfetch.Fetcher
	// github gives the server a GitHub service that talks to a fake GitHub.
	github bool
	// github2 also starts a second fake GitHub (a GitHub Enterprise Server to the
	// server), and ghStrict holds the added providers' addresses to the rule that
	// they are public ones (the server without --remote-unsafe).
	github2, ghStrict bool
	// forges gives the server the means to set up GitLab and Gitea providers,
	// and a fake host of each.
	forges bool
	// oauth turns the authorization server on; cimd fetches client metadata documents.
	oauth bool
	cimd  *http.Client
	// prefsQuiet is how long a first preference write waits before its commit.
	prefsQuiet time.Duration
	// avatars replaces the fetcher of pictures taken from a provider (tests talk to a server of their own).
	avatars *avatar.Fetcher
	// api adjusts the handler's options.
	api func(*api.Options)
	// hostBase gives the server --tenant-host-base (and the service of the
	// organisations' hosts, as the command makes it); hosts gives it that
	// service without a base (organisations may prove hosts of their own).
	hostBase string
	hosts    bool
	// publish is --publish-url.
	publish string
	// realNames makes usernames as the server does; otherwise they are the ones
	// the test asks for (acc.usernames).
	realNames bool
}

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// eachAccounts runs a test in accounts mode on every available database.
func eachAccounts(t *testing.T, o accOpts, fn func(t *testing.T, a *acc)) {
	t.Helper()
	eachAccountsWith(t, o, fn)
}

func eachAccountsWith(t *testing.T, o accOpts, fn func(t *testing.T, a *acc)) {
	t.Helper()
	eachAccountsOwn(t, func(*testing.T) (struct{}, accOpts) { return struct{}{}, o },
		func(t *testing.T, a *acc, _ struct{}) { fn(t, a) })
}

// eachAccountsOwn is eachAccounts for a test that changes its fakes or gates.
// One made outside would reach the PostgreSQL run as the SQLite run left it, so
// setup makes it, and the options that name it, anew for every database.
func eachAccountsOwn[F any](t *testing.T, setup func(t *testing.T) (F, accOpts), fn func(t *testing.T, a *acc, own F)) {
	t.Helper()
	needGit(t)
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		own, o := setup(t)
		fn(t, newAcc(t, st, o), own)
		assertMembershipsMatchAccounts(t, st)
	})
}

// assertMembershipsMatchAccounts is the invariant of 3.7, checked at the end of
// every accounts-mode test: every account whose tenant is not the default one
// has an active membership there (the account's role is that membership's),
// and every link of a person to a space or a group of a tenant, and every role
// they hold in it, has a membership of that tenant behind it (unless the tenant
// is the default, or they administer the server). It reads the database the
// test ended with, so a way of making accounts or links that forgets the
// membership fails the first test that uses it.
func assertMembershipsMatchAccounts(t *testing.T, st *store.Store) {
	t.Helper()
	bad, err := store.MembershipMismatches(context.Background(), st.Q())
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("accounts of a tenant without a matching active membership: %v", bad)
	}
	links, err := store.LinksWithoutMembership(context.Background(), st.Q())
	if err != nil {
		t.Fatal(err)
	}
	if len(links) > 0 {
		t.Errorf("links of people without a membership of the tenant: %v", links)
	}
}

func newAcc(t *testing.T, st *store.Store, o accOpts) *acc {
	t.Helper()
	ctx := context.Background()
	if o.public == "" {
		o.public = "https://notes.example.test"
	}
	clk := &clock{t: time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)}
	// Not t.TempDir(): its name contains the test name, and "#" in a path is not supported.
	base, err := os.MkdirTemp("", "petalbook-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	dir := filepath.Join(base, "data")
	sopt := spaces.Options{Store: st, DataDir: dir, Committer: "PetalBook Test <svc@example.test>", CloseWait: 200 * time.Millisecond,
		CommitIdle: time.Hour, CommitMax: 2 * time.Hour, Now: clk.Now, MaxSpaces: o.maxSpaces,
		AttachmentRetry: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}}
	var fake, fake2 *githubapptest.Fake
	var ghsvc *github.Service
	var ghm *github.Manager
	var reg *connections.Registry
	var linkTokens *connections.Tokens
	var gl, gt *forgetest.Fake
	var fm *forge.Manager
	var box *secret.Box
	if o.github || o.forges {
		box = secret.NewBoxWithKey([32]byte{4, 5, 6})
		reg = connections.NewRegistry(connections.NewGit())
		linkTokens = connections.NewTokens(connections.TokenOptions{Store: st, Secrets: box, Registry: reg, Now: clk.Now})
	}
	if o.github {
		fake = githubapptest.New(t, clk)
		gc, err := githubapp.New(githubapp.Config{API: fake.URL, Web: fake.URL, Now: clk.Now})
		if err != nil {
			t.Fatal(err)
		}
		if ghsvc, err = github.New(github.Options{Store: st, Secrets: box, Client: gc, PublicURL: o.public, Now: clk.Now, SettingsTTL: time.Nanosecond, Tokens: linkTokens}); err != nil {
			t.Fatal(err)
		}
		reg.Add(ghsvc)
		if ghm, err = github.NewManager(ctx, github.ManagerOptions{Store: st, Secrets: box, Registry: reg, First: ghsvc, Tokens: linkTokens, PublicURL: o.public,
			Now: clk.Now, Unsafe: !o.ghStrict, SettingsTTL: time.Nanosecond}); err != nil {
			t.Fatal(err)
		}
		if o.github2 {
			fake2 = githubapptest.New(t, clk)
			fake2.AppHTMLBase = fake2.URL
		}
	}
	if o.forges {
		gl, gt = forgetest.NewGitLab(t, clk), forgetest.NewGitea(t, clk)
		var err error
		if fm, err = forge.NewManager(ctx, forge.Options{Store: st, Secrets: box, Registry: reg, PublicURL: o.public, Now: clk.Now, Unsafe: true, Tokens: linkTokens}); err != nil {
			t.Fatal(err)
		}
	}
	if reg != nil {
		sopt.Secrets, sopt.Connections = box, reg
		sopt.RemotePolicy = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true}
		sopt.PushRetry = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	}
	if o.spaces != nil {
		o.spaces(&sopt)
	}
	var hosts *tenanthosts.Service
	if o.hostBase != "" || o.hosts {
		// The hooks of a space are made for its organisation's host (the service is made below, once the
		// domains are).
		sopt.PushURL = o.public
		sopt.PushURLFor = func(ctx context.Context, id string) string { return hosts.URLForSpace(ctx, id) }
	}
	mgr, err := spaces.NewAccounts(sopt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	// Bare repositories on disk and most fakes do not filter, which the default of storage.partial.unsupported
	// refuses (partial_policy_test.go): a server that follows them allows complete copies.
	if sopt.RemotePolicy.AllowUnsafe {
		if _, err := settings.Of(st).SetSite(ctx, settings.StoragePartialUnsupported, settings.Change{HasValue: true, Value: "allow"}); err != nil {
			t.Fatal(err)
		}
	}
	trusted, err := auth.ParseTrustedProxies(o.proxies)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dns := domainstest.New()
	dom := domains.New(domains.Options{Store: st, Resolver: dns, SiteHost: api.SiteHostOf(o.public), Now: clk.Now, Logger: log})
	if o.hostBase != "" || o.hosts {
		hosts = tenanthosts.New(tenanthosts.Options{Store: st, Domains: dom, Resolver: dns, AppURL: o.public, PublishURL: o.publish, Base: o.hostBase, Now: clk.Now, Logger: log})
		if err := hosts.Load(ctx); err != nil {
			t.Fatal(err)
		}
	}
	cfg := auth.Config{Logger: log, Store: st, Spaces: mgr, PublicURL: o.public, PasskeyOrigins: o.apps.PasskeyOrigins(), AppleAppID: o.apps.AppleAppID(), TrustedProxies: trusted, HTTPClient: o.httpc, RemoteUnsafe: !o.ghStrict,
		Password: fastPasswords, Now: clk.Now, OrgDomains: dom.OfTenant, ManagedDomain: dom.Managed,
		RouteDomain: dom.Route, RoutedProviders: dom.RoutedProviders, JoinDomain: dom.Join, JoiningTenants: dom.JoiningTenants}
	if hosts != nil {
		cfg.URLFor, cfg.ServesHost = hosts.URLFor, hosts.Serves
	}
	names := &testNames{}
	if !o.realNames {
		cfg.MakeUsername = names.make
	}
	if o.sso != nil {
		names.useIDP(o.sso.srv.URL)
	}
	if o.mod != nil {
		o.mod(&cfg)
	}
	svc, err := auth.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if o.sso != nil {
		var in auth.ProviderInput
		body, _ := json.Marshal(o.sso.providerBody("sso", map[string]any{"name": "Company SSO", "enabled": true}))
		if err := json.Unmarshal(body, &in); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CreateProvider(ctx, "", "", in); err != nil {
			t.Fatal(err)
		}
	}
	// The mail queue is delivered (to a fake server of the test; mail stays off
	// until a test enables it).
	mailCtx, stopMail := context.WithCancel(ctx)
	t.Cleanup(stopMail)
	// What a request left to run after its answer ends before the mail and the store.
	t.Cleanup(svc.WaitAfterAnswer)
	if err := svc.RestoreMail(ctx); err != nil {
		t.Fatal(err)
	}
	go svc.RunMail(mailCtx)
	// Nearly every test signs in from one address, many times: the allowance of
	// a minute is lifted here, and the tests of the limits set it back.
	if o.ssoOpen {
		if _, err := settings.Of(st).SetSite(ctx, settings.RegistrationMode, settings.Change{HasValue: true, Value: settings.RegOpen}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := settings.Of(st).SetSite(ctx, settings.SigninPerMinute, settings.Change{HasValue: true, Value: int64(100000)}); err != nil {
		t.Fatal(err)
	}
	if !o.defaultQuota && o.maxSpaces == 0 {
		if _, err := settings.Of(st).SetSite(ctx, settings.QuotaSpacesPerPerson, settings.Change{HasValue: true, Value: int64(20)}); err != nil {
			t.Fatal(err)
		}
	}
	dcfg := drafts.Config{Now: clk.Now}
	if o.draftCfg != nil {
		o.draftCfg(&dcfg)
	}
	drf, err := drafts.New(ctx, st, mgr, dcfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ghsvc != nil {
		ghsvc.OnChange(mgr.ConnectionFixed)
		ghm.SetHostAllowed(mgr.HostAllowed)
		reg.OnChange(func(_, userID string) { mgr.ConnectionFixed(userID) })
	}
	if fm != nil {
		fm.SetHostAllowed(mgr.HostAllowed)
		reg.OnChange(func(_, userID string) { mgr.ConnectionFixed(userID) })
	}
	tok := api.NewTokens(tokens.Config{Store: st, Now: clk.Now, Logger: log}, svc)
	var oa *oauth.Service
	if o.oauth {
		oa, err = oauth.New(ctx, oauth.Config{Store: st, Secrets: mgr.Secrets(), Users: svc, Gates: svc, Apps: svc, Machine: tok, Issuer: o.public, ClientIP: svc.ClientAddr,
			Logger: log, Now: clk.Now, CIMDClient: o.cimd})
		if err != nil {
			t.Fatal(err)
		}
	}
	opts := api.Options{Logger: log, Store: st, Spaces: mgr, Drafts: drf, Auth: svc, Tokens: tok, OAuth: oa, PublicURL: o.public, Apps: o.apps, Version: "test-1", DailyFetch: o.dailyFetch, Connections: reg, Now: clk.Now, PrefsQuiet: o.prefsQuiet,
		Domains: dom, Avatars: o.avatars, Hosts: hosts, PublishURL: o.publish}
	if o.maxSpaces > 0 {
		n := o.maxSpaces // --max-spaces given: the site's quota.spacesPerPerson
		opts.MaxSpaces = &n
	}
	// The free room of the test machine's disk is not the test's to depend on (a test that wants it says so).
	opts.ExportCaps.Free = func() (uint64, bool) { return 0, false }
	if o.api != nil {
		o.api(&opts)
	}
	h := api.New(opts)
	// Registered after the manager's: cleanups run last first, so the handler's
	// background work has ended before the spaces under it are closed.
	t.Cleanup(h.Close)
	return &acc{usernames: names, apiOpts: opts, t: t, dir: dir, st: st, mgr: mgr, auth: svc, drafts: drf, tokens: tok, oauth: oa, clock: clk, h: h, public: o.public, fake: fake, fake2: fake2, ghm: ghm, ghsvc: ghsvc, linkTokens: linkTokens, gl: gl, gt: gt, fm: fm, dns: dns, domains: dom, hosts: hosts}
}

// client is a browser: it keeps cookies and has an address.
type client struct {
	attempt string // the id of the sign-in of an app that the client is of
	a       *acc
	// host is the Host the client addresses (the app's when empty).
	host    string
	cookies map[string]*http.Cookie
	ip      string
	headers map[string]string
	// versions are the draft versions the client knows of, by page URL.
	versions map[string]string
	// keepNumber leaves the request's number in error bodies (see withoutNumber).
	keepNumber bool
}

func (a *acc) newClient(ip string) *client {
	if ip == "" {
		ip = "198.51.100.7"
	}
	return &client{a: a, cookies: map[string]*http.Cookie{}, ip: ip, headers: map[string]string{}, versions: map[string]string{}}
}

// result is one response.
type result struct {
	code int
	body map[string]any
	raw  string
	resp *http.Response
}

// withoutNumber takes the request's number out of an error body, having seen that it is the answer's own: it is
// random, and tests here compare answers byte for byte.
func withoutNumber(t *testing.T, header http.Header, raw string) string {
	t.Helper()
	m := numberField.FindStringSubmatch(raw)
	if m == nil {
		return raw
	}
	if n := header.Get(localapi.RequestNumberHeader); m[1] != n {
		t.Fatalf("the body's number %q, the answer's %q: %s", m[1], n, raw)
	}
	return strings.Replace(raw, m[0], "", 1)
}

var numberField = regexp.MustCompile(`,"request":"([0-9A-HJKMNP-TV-Z]{10})"`)

// do sends a request as it is.
func (c *client) do(method, path string, body any, extra ...string) result {
	c.a.t.Helper()
	c.a.autoEmergency(method, path, body)
	c.a.usernames.noteBody(method, path, body)
	var rdr io.Reader
	switch b := body.(type) {
	case nil:
	case io.Reader:
		rdr = b
	case string:
		rdr = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			c.a.t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Host = strings.TrimPrefix(strings.TrimPrefix(c.a.public, "https://"), "http://")
	if c.host != "" {
		req.Host = c.host
	}
	req.RemoteAddr = c.ip + ":4321"
	if method != "GET" && method != "HEAD" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	for _, ck := range c.cookies {
		req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "" {
			req.Header.Del(extra[i])
		} else {
			req.Header.Set(extra[i], extra[i+1])
		}
	}
	rec := httptest.NewRecorder()
	c.a.h.ServeHTTP(rec, req)
	resp := rec.Result()
	for _, ck := range resp.Cookies() {
		if ck.MaxAge < 0 || ck.Value == "" {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck
		}
	}
	raw := rec.Body.String()
	if !c.keepNumber {
		raw = withoutNumber(c.a.t, resp.Header, raw)
	}
	var out map[string]any
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			c.a.t.Fatalf("%s %s: not JSON: %v\n%s", method, path, err, raw)
		}
	}
	return result{rec.Code, out, raw, resp}
}

func (r result) want(t *testing.T, code int, errCode string) result {
	t.Helper()
	if r.code != code || (errCode != "" && r.body["error"] != errCode) {
		t.Fatalf("want %d %s, got %d %s", code, errCode, r.code, r.raw)
	}
	return r
}

// adds makes username a member of the space (its id or path): in the personal home
// they are invited, and accept.
func (c *client) adds(t *testing.T, space, username, role string) {
	t.Helper()
	space = strings.TrimPrefix(space, "/api/spaces/")
	r := c.do("POST", "/api/spaces/"+space+"/members", map[string]any{"username": username, "role": role})
	if r.code == 201 {
		return
	}
	r.want(t, 202, "")
	l, err := store.ListInvitesOfSpace(context.Background(), c.a.st.Q(), space)
	who := ""
	for _, i := range l {
		if strings.EqualFold(i.User.Username, strings.TrimPrefix(strings.TrimSpace(username), "@")) {
			who = i.User.ID
		}
	}
	if err != nil || who == "" {
		t.Fatalf("the invitations after adding %s: %+v %v", username, l, err)
	}
	if _, made, err := c.a.mgr.AcceptSpaceInvite(context.Background(), who, space); err != nil || !made {
		t.Fatalf("%s accepts: %v %v", username, made, err)
	}
}

func (r result) user() map[string]any {
	u, _ := r.body["user"].(map[string]any)
	return u
}

// setup creates the first administrator through the HTTP API and returns the signed-in client.
func (a *acc) setup(username, password string) *client {
	a.t.Helper()
	c := a.newClient("")
	c.do("POST", "/api/setup", map[string]any{"token": a.auth.SetupToken(), "username": username, "password": password}).want(a.t, 201, "")
	a.clock.Advance(time.Second) // accounts are listed by creation time
	return c
}

// addUser makes an account through the service and signs it in.
func (a *acc) addUser(username, password, role string) *client {
	a.t.Helper()
	if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: username, Role: role, Password: password}); err != nil {
		a.t.Fatal(err)
	}
	c := a.newClient("")
	c.do("POST", "/api/login", map[string]any{"identifier": username, "password": password}).want(a.t, 200, "")
	a.clock.Advance(time.Second)
	return c
}

// personalSpace returns the id of the client's personal space.
func (c *client) personalSpace() string {
	c.a.t.Helper()
	// The personal space is the personal home's (3.7): the list of the current organisation has none.
	r := c.do("GET", "/api/spaces", nil, "X-PetalBook-Tenant", store.DefaultTenantID).want(c.a.t, 200, "")
	l := r.body["spaces"].([]any)
	first := l[0].(map[string]any)
	if first["personal"] != true {
		c.a.t.Fatalf("the first space is not the personal one: %v", l)
	}
	return first["id"].(string)
}

const pw = "correct horse battery"

// reverify makes the client's session fresh again by the password pw, as a person does when an action asks
// them to verify after ten quiet minutes (the step-up).
func (c *client) reverify(t *testing.T) {
	t.Helper()
	c.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// testWriter sends log lines to the test's log, so a 500 explains itself.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// dropMembershipCache makes the manager read a user's spaces again (tests add
// memberships behind its back).
func (a *acc) dropMembershipCache(t *testing.T, username string) {
	t.Helper()
	a.mgr.MembershipChanged(mustUserID(t, a, username))
}

// restart makes a new handler over the same database, spaces and services, as a
// restart of the server does: what it reads at its start it reads again.
func (a *acc) restart(t *testing.T) {
	t.Helper()
	a.h.Close()
	a.h = api.New(a.apiOpts)
	t.Cleanup(a.h.Close)
}

// putSetting writes a site setting: PUT /api/admin/settings/{key}.
func (c *client) putSetting(key string, value any) result {
	c.a.t.Helper()
	if field, ok := strings.CutPrefix(key, "storage.advanced."); ok {
		// A field of the one document storage.advanced, written as the partial document it is.
		doc := map[string]any{}
		m, parts := doc, strings.Split(field, ".")
		for _, p := range parts[:len(parts)-1] {
			sub := map[string]any{}
			m[p] = sub
			m = sub
		}
		m[parts[len(parts)-1]] = value
		return c.do("PUT", "/api/admin/settings/storage.advanced", map[string]any{"value": doc})
	}
	return c.do("PUT", "/api/admin/settings/"+key, map[string]any{"value": value})
}

// siteValue is the value of one site setting in GET /api/admin/settings.
func (c *client) siteValue(key string) any {
	c.a.t.Helper()
	field, inDoc := strings.CutPrefix(key, "storage.advanced.")
	if inDoc {
		key = "storage.advanced"
	}
	r := c.do("GET", "/api/admin/settings", nil).want(c.a.t, 200, "")
	for _, it := range r.body["settings"].([]any) {
		if m := it.(map[string]any); m["key"] == key {
			v := m["site"].(map[string]any)["value"]
			if !inDoc {
				return v
			}
			// The stored document holds the fields set by hand; one not set is nil.
			doc, _ := v.(map[string]any)
			for _, p := range strings.Split(field, ".") {
				if doc == nil {
					return nil
				}
				next, ok := doc[p]
				if !ok {
					return nil
				}
				if sub, isDoc := next.(map[string]any); isDoc {
					doc = sub
					continue
				}
				return next
			}
			return nil
		}
	}
	c.a.t.Fatalf("no site setting %s", key)
	return nil
}

// setSetting writes a site setting through the service, before anyone can
// sign in to do it through the API.
func (a *acc) setSetting(t *testing.T, key string, v any) {
	t.Helper()
	if _, err := settings.Of(a.st).SetSite(t.Context(), key, settings.Change{HasValue: true, Value: v}); err != nil {
		t.Fatal(err)
	}
}

// level puts the site's level of storage.remotes.scope in force as it is stored,
// without the check that a platform is set up: most tests follow plain addresses.
func (a *acc) level(t *testing.T, level string) spaces.Affected {
	t.Helper()
	if err := store.PutLayeredFields(t.Context(), a.st.Q(), store.LayeredRow{Layer: string(settings.Site), Key: settings.StorageRemotesScope,
		Value: `"` + level + `"`, Updated: a.clock.Now()}, true, false); err != nil {
		t.Fatal(err)
	}
	settings.Of(a.st).Invalidate()
	aff, err := a.mgr.StoragePolicyChanged(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return aff
}

// jsonText is v as JSON text, for comparing what a response holds.
func jsonText(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// switchFeature turns a feature (tokens.access, thirdParty.access) off for every
// organisation, which is the value off and a lock, or back to on with nothing
// locked: PUT /api/admin/settings/{key}.
func (c *client) switchFeature(key string, on bool) result {
	c.a.t.Helper()
	lower := any(nil)
	if !on {
		lower = map[string]any{"mode": "lock"}
	}
	var value any = on
	if key == "thirdParty.access" || key == "tokens.access" {
		value = map[bool]string{true: "write", false: "off"}[on]
	}
	return c.do("PUT", "/api/admin/settings/"+key, map[string]any{"value": value, "lower": lower})
}

// siteSettingOf is the value of one site setting (GET /api/admin/settings), read by a caller that may.
func siteSettingOf(t *testing.T, c caller, key string) any {
	t.Helper()
	code, r := c("GET", "/api/admin/settings", nil)
	if code != 200 {
		t.Fatalf("GET /api/admin/settings: %d %v", code, r)
	}
	for _, it := range r["settings"].([]any) {
		if m := it.(map[string]any); m["key"] == key {
			return m["site"].(map[string]any)["value"]
		}
	}
	t.Fatalf("no site setting %s", key)
	return nil
}

// valueOf is the site value in the answer to a write of a setting.
func valueOf(r map[string]any) any { return asMap(r["site"])["value"] }
