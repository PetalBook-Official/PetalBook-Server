// Package api is the HTTP API of docs/api.md. The web app talks to the server
// only through it.
package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/export"
	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/domains"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/ipplaces"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/push"
	"petalbook.app/server/internal/quota"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/storagedue"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tenanthosts"
	"petalbook.app/server/internal/todos"
	"petalbook.app/server/internal/tokens"
)

// SpaceID is the id of the one space of single-user mode.
const SpaceID = spaces.SingleID

// The limits of a request body, an uploaded file and an import (localapi's).
const (
	DefaultMaxBody   = localapi.DefaultMaxBody
	DefaultMaxUpload = localapi.DefaultMaxUpload
	DefaultMaxImport = localapi.DefaultMaxImport
)

// authBodyLimit caps the bodies of the sign-in and account endpoints, which
// anyone can reach.
const authBodyLimit = 64 << 10

// Options configures the handler.
type Options struct {
	// AcceptCrashReports makes crashReports.accept on by default (--accept-crash-reports); an administrator may
	// still switch it off.
	AcceptCrashReports bool
	// Todos is the scheduler of to-do reminders, woken when a write brings a firing forward (nil: none).
	Todos *todos.Scheduler
	// Push sends to closed apps and browsers (accounts mode). The caller runs its Run; one
	// that sends nothing is made when nil.
	Push    *push.Service
	Version string
	// BuildTime is when the binary was built, injected at build time
	// (-X main.buildTime=...); empty when it was not. The admin status then
	// shows it instead of the commit's time.
	BuildTime string
	MaxBody   int64 // bytes; DefaultMaxBody when 0
	// ConnectAnswer is how long PUT …/remote waits for the connection before it
	// answers 202 with its job; DefaultConnectAnswer when 0.
	ConnectAnswer time.Duration
	// BodyTimes are how long a signed-in caller's JSON body may take (localapi.PatientBody).
	BodyTimes localapi.BodyTimes
	// DropRecheck is how often an open drop-area stream asks again whether its session and person are still good
	// (a minute when 0).
	DropRecheck time.Duration
	// DropAlive is how often an open drop-area stream says that it is alive (25 seconds when 0).
	DropAlive time.Duration
	// MaxUpload is the largest file accepted as an upload, in bytes;
	// DefaultMaxUpload when 0.
	MaxUpload int64
	// MaxImport is the largest body of an import, in bytes; DefaultMaxImport when 0.
	MaxImport int64
	// ExportLimits are the limits of streamed exports; zero fields take the
	// defaults (exports.go).
	ExportLimits ExportLimits
	// ExportCaps are the limits of exports made in the background (what a person
	// may have queued, kept and stored, and what all may take); zero fields take
	// the defaults, and Free the disk's free room of the data directory.
	ExportCaps spaces.ExportCaps
	// Store, Spaces and Drafts are required.
	Store  *store.Store
	Spaces *spaces.Manager
	Drafts *drafts.Service
	// Auth is set in accounts mode and nil in single-user mode, where every
	// request acts as the built-in user.
	Auth *auth.Service
	// PublicURL is the address people use in accounts mode; its origin is
	// accepted as the server's own on any listen address.
	PublicURL string
	// Apps are the apps for phones that belong to PublicURL's host.
	Apps apphost.Apps
	// PublishURL, when set, is the address that serves public pages alone (5.11):
	// pages are served on its host, and /p/ on the app's host sends readers there,
	// so the app's cookies are never sent with a public page. Without it they are
	// served on the app's host under /p/.
	PublishURL string
	// Hosts is where each organisation is served (5.14): its slug host under
	// --tenant-host-base and the hosts of its own. The one function that makes
	// an organisation's address (URLFor) is its. Made with no slug hosts and
	// none verified (nothing changes) when nil.
	Hosts *tenanthosts.Service
	// PublishDelay is how long a commit waits for more before the public pages
	// it touches are rendered (400 ms when 0; negative: at once).
	PublishDelay time.Duration
	// PublishMaxPages and PublishMaxBytes lower the limits of a space's publish
	// store (10,000 pages and 200 MiB when 0), for tests.
	PublishMaxPages int
	PublishMaxBytes int64
	// PublishFault, for tests, fails a rendering pass before it begins when it returns an error.
	PublishFault func() error
	// PagesDelay is the quiet time after the last commit that changes what is
	// public before the pages are pushed to GitHub Pages (a minute when 0;
	// negative: at once); PagesBackoff how long a failed push waits for its
	// attempt-th retry (a minute doubling to an hour when nil); PagesMaxBytes
	// the size limit of a pushed site (1 GiB when 0); PagesSweep how often
	// spaces whose target a layer above turned off are looked for (a minute
	// when 0). All but the first are for tests.
	PagesDelay    time.Duration
	PagesBackoff  func(attempt int) time.Duration
	PagesMaxBytes int64
	PagesSweep    time.Duration
	// PagesMaxFile is the largest file pushed (100 MiB when 0) and PagesConcurrent
	// how many pushes run at once on the server (2 when 0); for tests.
	PagesMaxFile int64
	// PagesRecordFault, for tests, fails the write of the record of what a push wrote, at the stage named ("final").
	PagesRecordFault func(stage string) error
	// PagesAssetFault, for tests, is what reading an attachment to be pushed
	// answers instead, when it returns an error.
	PagesAssetFault func(rel string) error
	// PagesReadFault, for tests, is what reading it again, to send it, fails with.
	// PagesFetchBudget is how long one push waits for attachments that are not
	// at hand, all of them together (15 seconds when 0).
	PagesFetchBudget time.Duration
	PagesReadFault   func(rel string) error
	PagesConcurrent  int
	// PagesHTTP is the client that talks to GitHub's API (a default when nil).
	PagesHTTP *http.Client
	// RestrictHost is loopback-only mode: it refuses requests whose Host header
	// is not a loopback name (or the host of an allowed origin), which stops a
	// web page on another site from reaching the server through DNS rebinding,
	// and it makes loopback origins on the request's port the server's own.
	// With it off there is no implicit own origin: browsers need AllowOrigins
	// (or, in accounts mode, the public URL).
	RestrictHost bool
	// AllowOrigins are origins (scheme://host[:port]) besides the server's own
	// that may make requests, for a development server on another port that
	// proxies to this one. Cross-site checks stay on whatever else is set.
	AllowOrigins []string
	Logger       *slog.Logger
	// Tokens is the service of API tokens (NewTokens); made with the defaults
	// when nil. The caller runs its Run.
	Tokens *tokens.Service
	// OAuth is the authorization server for MCP clients; nil when there is none
	// (single-user mode, or no public URL). The caller runs its Run.
	OAuth *oauth.Service
	// DailyFetch gets the daily text from the external interfaces an
	// administrator configured; the one that refuses private addresses when nil.
	DailyFetch *dailyfetch.Fetcher
	// Connections are the server's providers of repositories (accounts mode); the
	// provider "git" is added when it is missing.
	Connections *connections.Registry
	// MaxSpaces is --max-spaces when the flag was given: then it is the site's
	// quota.spacesPerPerson, read only. Nil leaves the stored setting (3).
	MaxSpaces *int
	// Now is the clock (default time.Now), for what has an end: confirmations and
	// views of spaces.
	Now func() time.Time
	// NoMCP switches /mcp off in single-user mode (serve --mcp=false). In
	// accounts mode the administrators' setting decides.
	NoMCP bool
	// PrefsQuiet is how long a person's first preference write waits for others
	// before they are committed together (localapi.DefaultPrefsQuiet when 0).
	PrefsQuiet time.Duration
	// SearchNow, SearchBudget and SearchParallel are the clock, the time and the
	// number of spaces at once of a search of every space (localapi's when
	// zero): for tests.
	SearchNow      func() time.Time
	SearchBudget   time.Duration
	SearchParallel int
	// Domains is the tenants' email domains (accounts mode): the caller gives
	// its map to auth (OrgDomains, ManagedDomain) and runs its recheck (Run).
	// Made here, with the system's resolver and no recheck, when nil.
	Domains *domains.Service
	// Avatars fetches the picture of an account at a provider when a person
	// takes it (avatar.NewFetcher; the one that refuses private addresses when nil).
	Avatars *avatar.Fetcher
	// Places says where addresses are (accounts mode): the caller runs its
	// Run. Nil: no database and no online details.
	Places *ipplaces.Service
	// RemoteUnsafe lets the addresses of the places of addresses be http and
	// private ones when they are saved (--remote-unsafe).
	RemoteUnsafe bool
}

type server struct {
	// invitations counts the work that follows invitations of addresses, after
	// their answer.
	invitations sync.WaitGroup
	// builtinWelcomeMu makes the built-in welcome call one at a time, the setting's read, write and audit row with it.
	builtinWelcomeMu sync.Mutex
	// levelMu makes writes of the level that asks for repositories and of the modes a
	// space may be in one at a time, their checks included (beforeStorageRule).
	levelMu sync.Mutex
	// accountDeletionHook: a test's step between a due deletion's check and the deletion (accountdeletion.go).
	accountDeletionHook atomic.Pointer[func()]
	opt                 Options
	log                 *slog.Logger
	auth                *auth.Service
	spaces              *spaces.Manager
	drafts              *drafts.Service
	tokens              *tokens.Service
	// scim is what the SCIM endpoints keep in memory (scim.go); nil in single-user mode.
	scim  *scimState
	oauth *oauth.Service
	// settings are the layered settings (site, tenant; see internal/settings).
	settings *settings.Service
	// domains is the tenants' email domains.
	domains *domains.Service
	// tdaily is the tenants' own daily text interfaces (tenantdaily.go).
	tdaily tenantDaily
	// tchecks limits the checks of a tenant's storage target by hand (storagetarget.go).
	tchecks targetChecks
	// ownStorage is which tenants have a storage target in use, from memory
	// (storagetarget.go): what settings.AssetsInput.OwnStorage is made from.
	ownStorage ownStorage
	// featureFault, set by tests only, fails a route gate's read of a feature.
	featureFault func(tenant, feature string) error
	// alloc is the sum of the tenants' storage totals, a minute old at most (pressure.go).
	alloc allocCache
	// places is where addresses are (nil: none), and detailsGate how often a
	// person may ask the online provider.
	places      *ipplaces.Service
	detailsGate *ratelimit.Bucket
	// vault is the secrets of the site and of tenants.
	vault *secrets.Service
	// push is nil in single-user mode.
	push *push.Service
	// quota knows which limits apply and notices crossings (accounts mode).
	quota *quota.Service
	// localAccess is what the built-in user of single-user mode holds.
	localAccess authz.Subject
	single      bool
	started     time.Time
	local       store.User // the built-in user of single-user mode
	origins     map[string]bool
	// shared are the handlers the server shares with the engine (Core's client/localapi),
	// run with serverHost.
	shared *localapi.Handlers
	// sharedPages is what reading a page by its sharing needs (sharedpage.go), sharing the locks of changing it.
	sharedPages *sharedPages
	guestGate   *guestGate // storing what people without an account type (guests.go)
	sharing     sharingLocks
	// identity marks every answer under /api/, writes makes a write once however often it is sent (unanswered.go).
	identity *localapi.Identity
	writes   *localapi.Writes
	pingGate *ratelimit.Bucket
	// confirms are the tokens of the confirmations; views the views of spaces
	// that administrators opened (see confirm.go and adminview.go).
	confirms *confirmStore
	views    *viewTable
	// viewsAs are the views as a person that administrators opened (viewas.go).
	viewsAs *viewAsTable
	// announced holds the live announcements (announcements.go); nil in single-user mode.
	announced *announce.Live
	// census counts whom an announcement would reach, and tryouts are the drafts administrators show to themselves.
	census  *announce.Census
	tryouts announce.Tryouts
	// drops is what the drop area keeps in memory: its live streams and the uploads running (drop.go).
	drops *dropState
	// consoles throttles the record of entering a tenant's scope (scope.go).
	consoles *onceAnHour
	// activities keeps the optional audit rows of reads and downloads to one an
	// hour for each person and thing (activity.go).
	activities *onceAnHour
	// sessionViews keeps the record of an administrator looking at a person's sessions to one an hour
	// (usersessions.go).
	sessionViews *onceAnHour
	// exportSlots counts the exports being sent; exportLimits are what one may
	// hold and how many are sent at once (exports.go).
	exportSlots  exportSlots
	planSlots    exportSlots
	exportLimits ExportLimits
	// jobs runs the background jobs (internal/jobs; the bulk jobs, see
	// bulk.go).
	jobs *jobs.Runner
	// limits holds the per-minute allowances of tenants and the meter of their
	// daily usage (accounts mode; limits.go).
	limits *tenantLimits
	// siteAgg keeps the sums the site's home reads over every tenant's usage row.
	siteAgg siteFacts
	// searches is what the search of every space keeps (search.go).
	searches searchState
	// peopleGate limits the people search per person, batchGate the rows of
	// batches per person (see batch.go).
	peopleGate, batchGate *ratelimit.Bucket
	// openGate limits the list of the spaces open to an organisation per person (sharing.go).
	openGate *ratelimit.Bucket
	// nameGate limits the check of a public name per person (public.go).
	nameGate *ratelimit.Bucket
	// avatarGate limits the changes of pictures and logos per person (avatars.go).
	avatarGate *ratelimit.Bucket
	// crashGate limits the crash reports of one address, crashDay those of everybody (crashreports.go).
	crashGate, crashDay *ratelimit.Window
	// todoWrites limits the changes of to-dos per person (todos.go).
	todoWrites *ratelimit.Bucket
	// hookGate limits the deliveries of the webhooks of spaces' remotes per address (hooks.go).
	hookGate, hookAddrGate *ratelimit.Bucket
	// appleWarned is when an address was last said to be over a limit of Apple's events (appleevents.go).
	appleWarned *ratelimit.Bucket
	// hookPool and appPool bound the bodies of the hooks and of the App's push
	// events read at once (hooks.go).
	hookPool, appPool chan struct{}
	// device is what the routes of devices with offline copies keep in memory (device.go).
	device  *deviceState
	copies  *copyLimits  // what the routes about copies keep in memory (copies.go)
	signIns *appAttempts // the sign-ins that apps began (appsignin.go)
	// credGate holds each API token and OAuth grant to limits.credentialPerMinute (limits.go).
	credGate *ratelimit.Bucket
	// costs are the allowances of a person for the routes that cost the most (costly.go).
	costs costGates
	// Background work (the bulk jobs) is started with goBg: it runs with bgCtx,
	// which Close cancels, and Close waits for it on bg.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgMu     sync.Mutex // guards bgClosed and the Adds to bg
	bgClosed bool       // Close has begun: no background work starts any more
	bg       sync.WaitGroup
	names    sync.WaitGroup // the reports of names under way (names.go), for tests
	// pub is the public pages (public.go); nil in single-user mode.
	pub *pubsite.Service
	// hosts is the organisations' hosts (tenanthosts.go); nil in single-user mode.
	hosts *tenanthosts.Service
	// tlsGate limits the proxy's ask for a certificate, per address.
	tlsGate, tlsNameGate *ratelimit.Bucket
	// now is the clock of what has an end (confirmations, views).
	now func() time.Time
	// due tells of the last days for repositories.
	due *storagedue.Teller
	// originHosts are the hosts of the allowed origins: a request addressed to
	// one of them (through a reverse proxy, say) passes the Host restriction.
	originHosts map[string]bool
}

// Handler is the API: the handler of every endpoint, and the work it runs in
// the background (the bulk jobs), which Close stops and waits for.
type Handler struct {
	h http.Handler
	s *server
	// mux names the route of a request (requestlog.go).
	mux *http.ServeMux
}

// ServeHTTP serves a request. A request for a space whose index is still being
// rebuilt answers restoring after a short wait (spaces.WithRestoringAnswer);
// work started in the background does not carry the mark and waits.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A request to an organisation's host is that organisation's: its tenant is
	// in the context (hostTenantOf), a disabled organisation's host is a 404.
	h.s.identity.Mark(w, r)
	if apiPath(r.URL.Path) {
		var done func()
		w, r, done = h.traced(w, r)
		defer done()
	}
	r, ok := h.s.hostRoute(w, r)
	if !ok {
		return
	}
	// A reader of public pages has no session and gets no cookie: its requests
	// go no further than the public pages' own handler (pubsite).
	if h.ServesPublic(r) {
		h.s.pub.ServeHTTP(w, r)
		return
	}
	h.h.ServeHTTP(w, r.WithContext(spaces.WithRestoringAnswer(r.Context())))
}

// Close stops the background work the handler started and waits for it to
// end. Call it after the HTTP server has stopped and before the spaces, the
// services and the database under it are closed; it may be called again.
func (h *Handler) Close() { h.s.close() }

// CloseStreams ends the open drop-area streams and refuses new ones. The server calls it as its shutdown begins: a
// stream is a request that never ends by itself, so http.Server.Shutdown would wait for it to the end of its grace.
func (h *Handler) CloseStreams() { h.s.drops.hub.close() }

// goBg runs f in the background, tracked: Close cancels its context and waits
// for it, so nothing runs on after the handler is closed (into spaces and a
// database that are closed next). It reports false, without running f, when
// Close has begun.
func (s *server) goBg(f func(ctx context.Context)) bool {
	s.bgMu.Lock()
	if s.bgClosed {
		s.bgMu.Unlock()
		return false
	}
	s.bg.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bg.Done()
		f(s.bgCtx)
	}()
	return true
}

func (s *server) close() {
	s.drops.hub.close() // the open streams end, so the server can stop
	s.writes.Close()    // before all that a write works on
	if s.pub != nil {
		s.pub.Close()
	}
	s.settings.Close()
	// The shared handlers commit the preferences written and not committed yet.
	s.shared.Close()
	s.bgMu.Lock()
	s.bgClosed = true
	s.bgMu.Unlock()
	s.bgCancel()
	s.jobs.Close() // stops the running jobs and waits for them
	s.bg.Wait()
	if s.pub != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s.pub.CloseTraffic(ctx); err != nil {
			s.log.Warn("could not write what the public sites sent when closing", "error", err)
		}
		cancel()
	}
	// What was counted since the meter's own last flush (it ran when the
	// background work was told to stop): the server has stopped answering by now,
	// and the database is still open.
	if s.limits != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s.limits.meter.Flush(ctx, s.opt.Store); err != nil {
			s.log.Warn("could not write the tenants' daily usage when closing", "error", err)
		}
		cancel()
	}
}

// New returns the handler for every endpoint.
func New(opt Options) *Handler {
	if opt.MaxBody <= 0 {
		opt.MaxBody = DefaultMaxBody
	}
	if opt.MaxUpload <= 0 {
		opt.MaxUpload = DefaultMaxUpload
	}
	if opt.MaxImport <= 0 {
		opt.MaxImport = DefaultMaxImport
	}
	if opt.Version == "" {
		opt.Version = "dev"
	}
	if opt.Tokens == nil {
		opt.Tokens = NewTokens(tokens.Config{Store: opt.Store, Logger: opt.Logger}, opt.Auth)
	}
	if opt.Avatars == nil {
		opt.Avatars = avatar.NewFetcher(false)
	}
	if opt.DailyFetch == nil {
		opt.DailyFetch = dailyfetch.New(NewDailyBacking(opt.Store))
	}
	// The spaces that synced with a person's tokens lose access when the tokens
	// go (a disconnection, an expiry): they show it at once. (The token services
	// keep the registry they were made with.)
	wireLoss := func() {
		if opt.Connections == nil || opt.Spaces == nil {
			return
		}
		opt.Connections.OnAccessLost(opt.Spaces.AccessLost)
		opt.Connections.SetRequire(func() string {
			return opt.Spaces.Storage().LostRequire()
		})
	}
	wireLoss()
	if _, ok := opt.Connections.Get(connections.GitID); !ok {
		ps := opt.Connections.List()
		opt.Connections = connections.NewRegistry(append(ps, connections.NewGit())...)
	}
	wireLoss()
	if opt.Spaces != nil {
		caps := opt.ExportCaps
		if caps.Free == nil {
			dir := opt.Spaces.DataDir()
			caps.Free = func() (uint64, bool) { return diskFree(dir) }
		}
		opt.Spaces.SetExportCaps(caps)
		// The requirement of a remote as the settings now make it (a rule on
		// storage.mode written before this server started, say) begins its grace
		// period now, not when the rule was written.
		if err := opt.Spaces.SettlePolicy(context.Background()); err != nil && opt.Logger != nil {
			opt.Logger.Error("could not settle when the remote requirement took its form", "error", err)
		}
	}
	// The GitHub row is both a sign-in provider and where repositories are
	// connected: sign-in reads it again when the App changes, and connecting
	// repositories with another account never takes a person's last way in.
	if gh, ok := opt.Connections.Get(github.ProviderID); ok && opt.Auth != nil {
		if svc, ok := gh.(*github.Service); ok {
			au := opt.Auth
			svc.SetProvidersChanged(func(ctx context.Context) {
				if err := au.ReloadProviders(ctx); err != nil && opt.Logger != nil {
					opt.Logger.Error("could not read the sign-in providers again", "error", err)
				}
			})
			svc.SetSigninGuard(au.SigninLinkRemovable)
			// The spaces that lose GitHub access when an installation is
			// disconnected show it at once.
			if opt.Spaces != nil {
				svc.OnAccessLost(opt.Spaces.AccessLost)
			}
		}
	}
	s := &server{opt: opt, log: opt.Logger, settings: settings.Of(opt.Store), auth: opt.Auth, spaces: opt.Spaces, drafts: opt.Drafts, tokens: opt.Tokens, oauth: opt.OAuth, single: opt.Auth == nil, started: time.Now(),
		origins: map[string]bool{}, originHosts: map[string]bool{},
		confirms: newConfirmStore(), views: newViewTable(), viewsAs: newViewAsTable(), drops: newDropState(), consoles: newOnceAnHour(maxConsoleAudit), sessionViews: newOnceAnHour(maxActivityAudit), activities: newOnceAnHour(maxActivityAudit), now: opt.Now, exportLimits: opt.ExportLimits.withDefaults()}
	if s.now == nil {
		s.now = time.Now
	}
	s.searches.now, s.searches.budget, s.searches.parallel = opt.SearchNow, opt.SearchBudget, opt.SearchParallel
	now := func() time.Time { return s.now() }
	s.due = &storagedue.Teller{Store: opt.Store, Spaces: opt.Spaces, Auth: opt.Auth, Log: opt.Logger, Now: now}
	if s.due.Log == nil {
		s.due.Log = slog.Default()
	}
	s.shared = localapi.New(localapi.Options{Host: serverHost{s}, Drafts: opt.Drafts, State: serverState{opt.Store}, PrefsQuiet: opt.PrefsQuiet, Now: s.now, Version: opt.Version, MaxBody: opt.MaxBody, MaxUpload: opt.MaxUpload, MaxImport: opt.MaxImport, Logger: opt.Logger, LongWrite: pubsite.Paced})
	s.initAnnouncements()
	if opt.Spaces != nil {
		// The daily cleanup of the drop area tells the streams of the people whose items it deleted.
		opt.Spaces.SetDropSwept(s.drops.hub.resyncUsers)
	}
	if opt.Spaces != nil && opt.Drafts != nil {
		// What the drafts name is not unreferenced (attachments no page refers to).
		opt.Spaces.SetDraftRefs(opt.Drafts.AssetRefs)
	}
	s.places = opt.Places
	if opt.Auth != nil {
		opt.Auth.UsePlaces(opt.Places.ForMail)
	}
	s.detailsGate = ratelimit.NewBucket(maxGateKeys, detailsPerMinute, detailsPerMinute, now)
	s.peopleGate = ratelimit.NewBucket(maxGateKeys, peoplePerMinute, peoplePerWindow, now)
	s.openGate = ratelimit.NewBucket(maxGateKeys, openPerMinute, openPerWindow, now)
	s.nameGate = ratelimit.NewBucket(maxGateKeys, namePerMinute, namePerWindow, now)
	s.batchGate = ratelimit.NewBucket(maxGateKeys, batchRowsPerMinute, batchRowsPerWindow, now)
	s.avatarGate = ratelimit.NewBucket(maxGateKeys, avatarPerMinute, avatarPerWindow, now)
	s.todoWrites = ratelimit.NewBucket(maxGateKeys, todoWritesPerMinute, todoWritesPerMinute, now)
	s.costs = newCostGates(now)
	s.credGate = ratelimit.NewBucket(maxCredentialKeys, 1, 1, now).OnFull(ratelimit.Overflow)
	s.pingGate = ratelimit.NewBucket(maxGateKeys, pingPerMinute, pingPerMinute, now).OnFull(ratelimit.Overflow)
	s.device = newDeviceState(now)
	s.copies = newCopyLimits(now)
	s.signIns = newAppAttempts(now)
	s.sharedPages, s.guestGate = newSharedPages(opt, now), newGuestGate(now)
	if opt.Spaces != nil {
		opt.Spaces.SetGuestContent(func(body, had string) bool { return !addsFarPicture(body, had) })
	}
	if !s.single && opt.Spaces != nil && opt.Drafts != nil {
		opt.Drafts.SetGuard(s.guardDraft)
	}
	s.identity = localapi.NewIdentity()
	s.writes = localapi.NewWrites(localapi.WriteLimits{}, now)
	s.hookGate = ratelimit.NewBucket(maxGateKeys, hookPerMinute, hookPerMinute, now).OnFull(ratelimit.Overflow)
	s.hookAddrGate = ratelimit.NewBucket(maxGateKeys, hookAddrPerMinute, hookAddrPerMinute, now).OnFull(ratelimit.Overflow)
	s.appleWarned = ratelimit.NewBucket(maxGateKeys, 1, 1, now).OnFull(ratelimit.Overflow)
	s.tlsGate = ratelimit.NewBucket(4, tlsAskAll, tlsAskAll, now).OnFull(ratelimit.Overflow)
	s.tlsNameGate = ratelimit.NewBucket(maxGateKeys, tlsAskPerName, tlsAskPerName, now).OnFull(ratelimit.Overflow)
	s.hookPool, s.appPool = make(chan struct{}, hookReaders), make(chan struct{}, appReaders)
	if opt.OAuth != nil && opt.Auth != nil {
		// The audit row of a grant: its id exists only when the client exchanges the code the person approved.
		opt.OAuth.OnGrantCreated(func(g oauth.GrantCreated) {
			opt.Auth.Audit(auth.AuditEvent{Kind: "grant_created", Actor: g.UserID, User: g.UserID, Tenant: g.Tenant,
				Detail: map[string]any{"grant": g.ID, "client": g.ClientName, "scopes": g.Scopes, "spaces": g.Spaces}})
		})
		opt.OAuth.OnAppEnded(appEnded(opt.Auth))
		opt.Auth.WatchApps(watchApps(opt.Auth, opt.OAuth))
	}
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	allow := append([]string(nil), opt.AllowOrigins...)
	if !s.single && opt.PublicURL != "" {
		allow = append(allow, OriginOf(opt.PublicURL))
	}
	for _, o := range allow {
		s.origins[NormalizeOrigin(o)] = true
		if u, err := url.Parse(NormalizeOrigin(o)); err == nil && u.Host != "" {
			s.originHosts[u.Host] = true
		}
	}
	if s.single {
		s.local = store.User{ID: store.LocalUserID, Username: "local", Name: "Local user", Role: "admin", SiteAdmin: true, Created: time.Now().UTC()}
		if u, err := store.GetUser(context.Background(), opt.Store.Q(), store.AllTenants(), store.LocalUserID); err == nil {
			s.local = *u
		}
		s.localAccess = auth.AccessOf(s.local)
	}
	s.settings.SetClock(s.now)
	// Billing does not switch off a feature a tenant uses (capabilities.go).
	s.settings.UseGuard(s.billingGuard)
	s.domains = opt.Domains
	if s.domains == nil {
		s.domains = domains.New(domains.Options{Store: opt.Store, Settings: s.settings, SiteHost: SiteHostOf(opt.PublicURL), Now: now, Logger: s.log})
	}
	s.bindStorageTargets()
	if !s.single {
		if err := s.domains.Load(context.Background()); err != nil {
			s.log.Error("could not read the verified email domains", "error", err)
		}
		s.hosts = opt.Hosts
		if s.hosts == nil {
			s.hosts = tenanthosts.New(tenanthosts.Options{Store: opt.Store, Domains: s.domains, AppURL: opt.PublicURL, PublishURL: opt.PublishURL, Now: now, Logger: s.log})
		}
		if err := s.hosts.Load(context.Background()); err != nil {
			s.log.Error("could not read the verified hosts of the organisations", "error", err)
		}
		// A sign-in provider's callback is on its organisation's host: made again when the hosts change.
		s.hosts.SetOnChange(func(ctx context.Context) {
			if err := s.auth.ReloadProviders(ctx); err != nil {
				s.log.Error("could not read the sign-in providers again", "error", err)
			}
		})
	}
	s.vault = secrets.Of(opt.Store, boxOf(opt))
	if !s.single && opt.Auth != nil {
		if s.push = opt.Push; s.push == nil {
			s.push = push.New(push.Config{Store: opt.Store, Box: boxOf(opt), People: opt.Auth, Spaces: opt.Spaces, Log: s.log})
		}
		if s.announced != nil {
			s.push.SetAnnouncements(s.announced.Items)
		}
	}
	s.settings.SetDefault(settings.FilesMaxBytes, opt.MaxUpload)
	if opt.AcceptCrashReports {
		s.settings.SetDefault(settings.CrashReportsAccept, true)
	}
	s.crashGate = ratelimit.NewWindow(maxGateKeys, time.Hour, ratelimit.EvictFree, now)
	s.crashDay = ratelimit.NewWindow(maxGateKeys, 24*time.Hour, ratelimit.KeepLive, now)
	s.bindRecycle()
	s.bindDraftFileLimit()
	s.jobs = jobs.New(jobs.Options{Store: opt.Store, Logger: s.log, Now: now, WriteFault: jobWriteFault,
		MaxRunning: func() int { return s.jobLimit("", settings.JobsMaxRunning, 2) },
		PerTenant:  func(tenant string) int { return s.jobLimit(tenant, settings.JobsPerTenant, 1) }})
	s.jobs.Register(bulkKindName, bulkKind{s})
	s.jobs.Register(store.JobAuditPurge, auditPurgeKind{s})
	s.jobs.Register(store.JobTenantMove, tenantMoveKind{s: s})
	s.jobs.Register(store.JobTenantMerge, tenantMoveKind{s: s, merge: true})
	s.jobs.Register(accountDeleteKind, accountDeleteJob{s})
	if s.auth != nil {
		s.auth.UseJobs(s.jobs)
	}
	if opt.Spaces != nil && opt.Store != nil {
		// The exports, the actions of the recycle bin and the moves of
		// attachments run on the same runner.
		opt.Spaces.UseJobs(s.jobs)
		opt.Spaces.SetRecycleEnded(s.purgeEnded)
		if !s.single {
			opt.Spaces.SetMoverCheck(s.mayStillMove)
		}
		// The daily cleanup of attachments no page refers to asks what the layers above a tenant's spaces decide.
		opt.Spaces.SetAutoCleanRule(s.autoCleanRule)
	}
	s.jobs.Start()
	if !s.single && s.auth != nil && opt.Spaces != nil && opt.Store != nil {
		// The deletions of accounts that are due (accountdeletion.go): at the start, then hourly.
		s.goBg(s.runAccountDeletions)
	}
	s.startPublic()
	s.bindDailySettings()
	s.bindWelcome()
	if s.auth != nil && opt.Spaces != nil && opt.Store != nil {
		// The critical band of the storage pressure alerts the site's administrators by mail.
		opt.Spaces.SetSiteAlert(func(ctx context.Context, a spaces.StorageAlert) {
			if a.Waits {
				s.auth.AlertSiteAdminsWaits(ctx, int(a.RestoreShare*100+0.5), int(a.P95+0.5))
				return
			}
			s.auth.AlertSiteAdmins(ctx, int(a.Pressure*100+0.5))
		})
		// A person who signs in (or opens the app, see getSession) has their evicted
		// and archived spaces queued for a restore, in the background.
		if !s.single {
			s.spaces.SetWelcomeRule(s.welcomeTemplateFor)
			s.spaces.SetWelcomeDefaultLanguage(s.auth.DefaultLanguageErr)
			s.auth.OnSignIn(func(ctx context.Context, userID string) {
				s.spaces.PrefetchFor(ctx, userID, nil)
				// The welcome pages: a job, queued in the background, for an account that has not had them.
				s.spaces.WelcomeSignedIn(ctx, userID, auth.SignInLanguage(ctx))
			})
		}
	}
	if s.auth != nil {
		s.auth.UseSettings(s.settings)
		s.bindQuota()
		s.startUsage()
		// The starts and ends of the windows of rules are audited, and the
		// quotas looked at again, by one timer (reads are right without it).
		s.settings.Watch(s.bgCtx, s.ruleBoundaries)
	}
	if s.spaces != nil && !s.single {
		s.bindAssetsPolicy()
		s.bindTargetSpaces()
	}
	mux := http.NewServeMux()
	uploads := map[string]bool{}
	// served are the routes this mode answers, for the 405 of a path that has
	// other methods: single-user mode answers none of accountsOnly.
	var served []localapi.Endpoint
	for _, rt := range routeTable {
		mux.HandleFunc(rt.method+" "+rt.pattern, s.handle(rt))
		if rt.upload {
			uploads[rt.method+" "+rt.pattern] = true
		}
		if !rt.accountsOnly || !s.single {
			served = append(served, localapi.Endpoint{Method: rt.method, Pattern: rt.pattern})
		}
	}
	s.mountOAuth(mux)
	s.mountMCP(mux)
	s.mountSCIM(mux)
	mux.HandleFunc("/", localapi.NotFound(served))
	// The body of a request that changes something must be JSON, or, on an
	// upload route, a file: asked of the mux, so the route table decides.
	bodyType := localapi.BodyTypeOf(mux, uploads, formRoute)
	guard := s.guard(bodyType)
	return &Handler{h: localapi.Wrap(textOnly(mux, uploads, guard.CrossSiteExempt), guard), s: s, mux: mux}
}

// guard is what localapi.Wrap checks every request against: the server's own
// exceptions come from its identity providers, its connections and its
// authorization server.
func (s *server) guard(bodyType func(*http.Request) string) localapi.GuardOptions {
	return localapi.GuardOptions{Log: s.log, RestrictHost: s.opt.RestrictHost, Origins: s.origins, OriginHosts: s.originHosts, BodyType: bodyType,
		// The identity provider's redirect is a cross-site navigation by
		// nature. It changes nothing unless its state matches a sign-in this
		// browser started, so the cross-site rules do not apply to it.
		// The endpoints of the authorization server are called, or the browser is
		// sent to them, by other sites by design (see oauthCrossSite), and so are
		// the sign-in endpoints an identity provider sends the browser to, and
		// A platform's return from connecting an account for repos (connectionReturn).
		CrossSiteExempt: func(r *http.Request) bool {
			return fromIdentityProvider(r) || connectionReturn(r) || oauthCrossSite(r) || handoffArrival(r)
		},
		OwnHost: s.ownHost, OwnOrigin: s.ownOrigin,
		// The token endpoint takes a form, as RFC 6749 says; it checks the type itself.
		RawBody: func(r *http.Request) bool {
			return oauthForm(r) || isAppleEvent(r) || avatarUpload(r) || spaceIconUpload(r) || isSCIMPath(r)
		},
		// A refusal of a request for /oauth/* is in the OAuth error shape.
		Refuse: func(w http.ResponseWriter, r *http.Request, status int, msg string) bool {
			if isSCIMPath(r) {
				scimRefuse(w, status, msg)
				return true
			}
			if status == http.StatusUnsupportedMediaType && r.URL.Path == oauth.PathRegister {
				oauthRefuse(w, r, http.StatusBadRequest, "invalid_client_metadata", "send the client metadata with Content-Type: application/json")
				return true
			}
			return oauthRefuse(w, r, status, "invalid_request", msg)
		},
	}
}

// fromIdentityProvider is true for the requests an identity provider's site
// sends the browser to, or the provider itself makes: the redirects of
// OpenID Connect and GitHub, the form posted to a SAML ACS or by form_post, and the metadata.
// None changes anything unless it matches a sign-in this browser started, or Apple signed it.
func fromIdentityProvider(r *http.Request) bool {
	p := r.URL.Path
	if isAppleEvent(r) {
		return true
	}
	switch r.Method {
	case http.MethodGet:
		if rest, ok := strings.CutPrefix(p, "/api/auth/"); ok {
			parts := strings.Split(rest, "/")
			if len(parts) == 3 && parts[1] != "" && (parts[0] == "oidc" || parts[0] == "github" || parts[0] == "oauth2") && parts[2] == "callback" {
				return true
			}
			if len(parts) == 3 && parts[0] == "saml" && parts[1] != "" && (parts[2] == "metadata" || parts[2] == "slo") {
				return true
			}
		}
	case http.MethodPost:
		if rest, ok := strings.CutPrefix(p, "/api/auth/saml/"); ok {
			parts := strings.Split(rest, "/")
			return len(parts) == 2 && parts[0] != "" && (parts[1] == "acs" || parts[1] == "slo")
		}
		// An OpenID Connect provider's answer posted by form_post (Apple's).
		if rest, ok := strings.CutPrefix(p, "/api/auth/oidc/"); ok {
			parts := strings.Split(rest, "/")
			return len(parts) == 2 && parts[0] != "" && parts[1] == "callback"
		}
	}
	return false
}

// --- JSON -------------------------------------------------------------------

// readJSON decodes the request body into v (localapi.ReadJSON), at most
// --max-body bytes.
func (s *server) readJSON(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	return s.readJSONMax(w, r, v, optional, s.opt.MaxBody)
}

func (s *server) readJSONMax(w http.ResponseWriter, r *http.Request, v any, optional bool, max int64) bool {
	r, body := textOf(r)
	if !localapi.ReadJSON(w, r, v, optional, max) {
		return false
	}
	if body.nul {
		writeError(w, http.StatusBadRequest, "invalid", "The request body holds a NUL character.")
		return false
	}
	return true
}

// --- errors -----------------------------------------------------------------

// restoringBody is the answer of a space that is being restored: the error body
// and the seconds the restore is estimated to need (eta).
type restoringBody struct {
	errorBody
	ETA int `json:"eta"`
}

// fail answers err: the server's own error types here, the rest as the
// handlers of localapi answer them (localapi.Fail).
func (s *server) fail(w http.ResponseWriter, err error) {
	if !s.failServer(w, err) {
		log := s.log
		if ofLeaving(w, err) {
			log = slog.New(slog.DiscardHandler)
		}
		localapi.Fail(w, err, log)
	}
}

// attachmentsStayBody is the answer to a request that would leave attachments on the server.
type attachmentsStayBody struct {
	errorBody
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// attachmentsTooLargeBody is the answer when a platform would not take some attachments.
type attachmentsTooLargeBody struct {
	errorBody
	Limit int64                 `json:"limit"`
	Count int                   `json:"count"`
	Files []spaces.TooLargeFile `json:"files"`
}

// failServer answers err when it is one of the server's own error types, and
// reports whether it did. Its cases keep the order they had in the one switch
// fail was before localapi.Fail took the engine's errors (see there).
func (s *server) failServer(w http.ResponseWriter, err error) bool {
	var (
		ae  *auth.Error
		te  *tokens.Error
		qe  *spaces.QuotaError
		nrs *spaces.NotRestorable
		hre *heirRequiredError
	)
	var ghe *connections.Error
	var req *spaces.RequiredError
	var pue *spaces.PartialUnsupportedError
	var tgte *spaces.TargetError
	var riu *spaces.RepoInUseError
	var hie *spaces.HistoryIncompleteError
	var rle *spaces.RateLimitedError
	var cde *spaces.CooldownError
	var full *spaces.SpaceFullError
	var bfe *store.BlocksFullError
	var ife *spaces.InvitesFullError
	var setErr *settings.Error
	var secErr *secrets.Error
	var rst *spaces.RestoringError
	var rf *spaces.RestoreFailed
	var efe *exportForbiddenError
	var ale *spaces.AccountExportLimitError
	var lle *linkLimitError
	var lpe *linkPagesError
	var word *moderation.Refused
	var stay *spaces.AttachmentsStayError
	var notHere *spaces.AttachmentsNotAllowedError
	var gone *spaces.AssetsUnreachableError
	var big *spaces.AttachmentsTooLargeError
	switch {
	case errors.As(err, &big):
		writeJSON(w, http.StatusConflict, attachmentsTooLargeBody{errorBody{Error: "attachments_too_large", Message: big.Error()}, big.Limit, big.Count, big.Files})
	case errors.As(err, &gone):
		body := map[string]any{"error": gone.Code(), "message": gone.Error(), "files": nil, "bytes": nil}
		if gone.Files >= 0 {
			body["files"] = gone.Files
		}
		if gone.Bytes >= 0 {
			body["bytes"] = gone.Bytes
		}
		if gone.Replaced {
			body["replaced"] = true
		}
		writeJSON(w, http.StatusConflict, body)
	case errors.As(err, &notHere):
		body := map[string]any{"error": notHere.Code(), "message": notHere.Error(), "spaces": notHere.Spaces}
		writeJSON(w, http.StatusConflict, attachmentsPlan(body, notHere.TenantAttachments))
	case errors.As(err, &stay):
		writeJSON(w, http.StatusConflict, attachmentsStayBody{errorBody{Error: "attachments_stay", Message: "The space has attachments on the server, and they would stay there: send the request again with \"attachments\": \"stay\" to go on."}, stay.Files, stay.Bytes})
	case errors.As(err, &word):
		writeRefused(w, word)
	case errors.As(err, &lle):
		w.Header().Set("Retry-After", retrySeconds(lle.wait))
		writeError(w, http.StatusTooManyRequests, "link_limit", "This page takes no more changes from you for now; try again later.")
	case errors.As(err, &lpe):
		writeJSON(w, http.StatusConflict, errorBody{Error: "link_pages_limit", Message: lpe.Error(), Current: map[string]int{"max": lpe.most}})
	case errors.Is(err, export.ErrReference):
		writeError(w, http.StatusConflict, "share_reference", "The text refers to something that is not in this page.")
	case errors.As(err, &efe):
		msg := "Your organization does not allow downloading exports from this space."
		if efe.managersOnly {
			msg = "Only those who manage this space may download exports from it."
		}
		writeError(w, http.StatusForbidden, "export_forbidden", msg)
	case errors.Is(err, store.ErrProviderGone):
		// A write that names a provider deleted meanwhile: look again and retry.
		writeError(w, http.StatusConflict, "conflict", "The GitHub provider was removed while this was being saved: look again and retry.")
	case errors.As(err, &cde):
		w.Header().Set("Retry-After", retrySeconds(cde.Until.Sub(s.now())))
		writeJSON(w, http.StatusConflict, struct {
			errorBody
			RetryAt time.Time `json:"retryAt"`
		}{errorBody{Error: "move_cooldown", Message: cde.Error()}, retryAt(cde.Until)})
	case errors.Is(err, store.ErrSiteDecision):
		writeError(w, http.StatusConflict, "site_decision", "The site's administrators decided this: only they change it.")
	case errors.Is(err, store.ErrOutranked):
		writeJSON(w, http.StatusForbidden, errorBody{Error: "forbidden", Message: "You do not hold everything that would be given, or everything that person holds, in this organization.", Reason: "outranked"})
	case errors.Is(err, store.ErrRoleLimit):
		writeError(w, http.StatusConflict, "role_limit", "That is as many roles as an organization, or a person, may have.")
	case errors.Is(err, store.ErrRoleExists):
		writeError(w, http.StatusConflict, "role_exists", "A role of that name exists in this organization.")
	case errors.Is(err, store.ErrInvalidRole):
		writeError(w, http.StatusBadRequest, "invalid_role", strings.TrimPrefix(err.Error(), store.ErrInvalidRole.Error()+": "))
	case errors.As(err, &hre):
		s.failHeir(w, hre)
	case errors.Is(err, spaces.ErrExportsFull):
		writeError(w, http.StatusInsufficientStorage, "exports_full", "The exports already take the room they may; delete some, or wait for them to expire.")
	case errors.Is(err, spaces.ErrNoStorage):
		writeError(w, http.StatusInsufficientStorage, "insufficient_storage", "The server has no room for another export right now. Try again later.")
	case errors.Is(err, spaces.ErrAttachmentsFull):
		writeError(w, http.StatusInsufficientStorage, "insufficient_storage", "The server has no room for more attachments right now. Try again later.")
	case errors.Is(err, spaces.ErrExportPending):
		writeError(w, http.StatusConflict, "export_pending", "You already have exports being made: wait for one to finish.")
	case errors.As(err, &ale):
		w.Header().Set("Retry-After", strconv.Itoa(max(int((ale.RetryAfter+time.Second-1)/time.Second), 1)))
		msg := "You asked for your account data lately: you can ask for it once in 24 hours."
		switch ale.Reason {
		case "pending":
			msg = "Your account data is being made: wait for it to be ready."
		case "ready":
			msg = "Your account data is ready: download it, or delete it to ask for new data (once in 24 hours)."
		}
		writeError(w, http.StatusTooManyRequests, "account_export_limit", msg)
	case errors.Is(err, spaces.ErrExportQueueFull):
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Many exports are waiting on the server. Try again in a while.")
	case errors.Is(err, spaces.ErrExportLimit):
		writeError(w, http.StatusConflict, "export_limit", "You keep as many exports as you may: delete one first.")
	case errors.Is(err, spaces.ErrOwnerRequired):
		writeError(w, http.StatusConflict, "owner_required", "Nobody who owned the space can be put back: name an owner.")
	case errors.Is(err, store.ErrPeopleLimit):
		writeError(w, http.StatusConflict, "people_limit", "This organization has reached the number of people it may have.")
	case errors.Is(err, spaces.ErrBusyItem):
		writeError(w, http.StatusConflict, "busy", "The item is being moved, restored or purged right now.")
	case errors.Is(err, store.ErrJobLocked):
		writeError(w, http.StatusConflict, "busy", "Another job is already working on this: wait for it to end.")
	case errors.Is(err, spaces.ErrRestoreConflict):
		writeError(w, http.StatusConflict, "conflict", "A space with that id exists.")
	case errors.Is(err, spaces.ErrNeedsPerson):
		writeError(w, http.StatusConflict, "conflict", "A personal space is restored with its person: restore the person.")
	case errors.As(err, &nrs):
		writeError(w, http.StatusConflict, "conflict", nrs.Error())
	case errors.Is(err, spaces.ErrNoConnect):
		writeError(w, http.StatusNotFound, "no_connect", "This space has not been connected to a repository by a job.")
	case errors.Is(err, spaces.ErrCredentialNeeded):
		writeError(w, http.StatusConflict, "credential_needed", "The credential of that connection is no longer kept: connect again and enter it.")
	case errors.As(err, &hie):
		writeJSON(w, http.StatusConflict, errorBody{Error: "history_incomplete", Message: hie.Error(), StartAgain: hie.StartAgain})
	case errors.As(err, &riu):
		writeError(w, http.StatusConflict, "repo_in_use", riu.Error())
	case errors.Is(err, spaces.ErrTargetBound):
		writeError(w, http.StatusConflict, "conflict", err.Error()+": connect the same repository again, or ask for a new space elsewhere.")
	case errors.As(err, &tgte):
		reason := tgte.Reason
		var cause *connections.Error
		if errors.As(tgte.Err, &cause) {
			reason = cause.Code
		}
		writeJSON(w, http.StatusBadGateway, errorBody{Error: "storage_target_error", Message: tgte.Error(), Reason: reason})
	case errors.As(err, &rle):
		secs := int((rle.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		writeError(w, http.StatusTooManyRequests, "rate_limited", rle.Msg)
	case errors.As(err, &ghe):
		s.failConnection(w, ghe)
	case errors.As(err, &req) && forOutsider(w):
		refusedOutsider(w)
	case errors.As(err, &req):
		body := errorBody{Error: "remote_required", Message: req.Msg, Require: req.Require, Reason: req.Reason}
		if !req.Deadline.IsZero() {
			body.Deadline = rfc3339(req.Deadline)
		}
		writeJSON(w, http.StatusConflict, struct {
			errorBody
			// About is "assets" when the refusal is about the attachments alone.
			About string `json:"about,omitempty"`
		}{body, req.About})
	case errors.As(err, &pue):
		writeJSON(w, http.StatusConflict, errorBody{Error: "partial_unsupported", Message: pue.Error(), Provider: pue.Provider, Host: pue.Host})
	case errors.Is(err, spaces.ErrNoSiteStorage):
		writeError(w, http.StatusConflict, "no_site_storage", "The site has no storage organization to make a space in: pick another storage mode.")
	case errors.Is(err, spaces.ErrNoStorageTarget):
		writeError(w, http.StatusConflict, "no_storage_target", "This organization has no storage target to make a space at: ask its administrators to set one up, or pick another storage mode.")
	case errors.As(err, &full):
		writeError(w, http.StatusInsufficientStorage, "space_full", full.Error())
	case errors.As(err, &rst):
		// How long a client waits before it asks again: a few seconds, and a quarter of what a long restore is
		// estimated to need (at most half a minute).
		retry := 5
		if rst.ETA > 20 {
			retry = min(rst.ETA/4, 30)
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeJSON(w, http.StatusServiceUnavailable, restoringBody{errorBody{Error: "restoring", Message: rst.Error(), Phase: rst.Phase, Request: localapi.RequestNumber(w)}, max(rst.ETA, 1)})
	case errors.Is(err, spaces.ErrArchiveNeedsRemote):
		writeError(w, http.StatusConflict, "archive_needs_remote", "This space does not follow a remote repository, so it is the only copy of its pages and cannot be archived.")
	case errors.As(err, &rf):
		if rf.RetryAfter > 0 {
			// A restore failed a moment ago and is not tried again before this.
			w.Header().Set("Retry-After", strconv.Itoa(int((rf.RetryAfter+time.Second-1)/time.Second)))
		}
		writeJSON(w, http.StatusServiceUnavailable, errorBody{Error: "unavailable", Message: rf.Msg, ErrorCode: rf.Code})
	case errors.Is(err, spaces.ErrMoveBusy):
		writeError(w, http.StatusConflict, "busy", strings.TrimPrefix(err.Error(), spaces.ErrMoveBusy.Error()+": "))
	case errors.Is(err, spaces.ErrConnectConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, spaces.ErrMoveConflict):
		writeError(w, http.StatusConflict, "conflict", strings.TrimPrefix(err.Error(), spaces.ErrMoveConflict.Error()+": "))
	case errors.Is(err, spaces.ErrAssetsConflict):
		writeError(w, http.StatusConflict, "conflict", strings.TrimPrefix(err.Error(), spaces.ErrAssetsConflict.Error()+": "))
	case errors.Is(err, spaces.ErrNotEvictable):
		writeError(w, http.StatusConflict, "conflict", strings.TrimPrefix(err.Error(), spaces.ErrNotEvictable.Error()+": "))
	case errors.Is(err, spaces.ErrConflictFlag):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.As(err, &setErr):
		// A rule of the layered settings that the request goes against.
		status := http.StatusBadRequest
		if setErr.Code == settings.CodeLocked || setErr.Code == settings.CodeRestricted {
			status = http.StatusConflict
		}
		writeError(w, status, setErr.Code, setErr.Msg)
	case errors.As(err, &secErr):
		status := http.StatusBadRequest
		if secErr.Code == "not_found" {
			status = http.StatusNotFound
		}
		writeError(w, status, secErr.Code, secErr.Msg)
	case errors.As(err, &te):
		s.failToken(w, te)
	case errors.As(err, &ae):
		s.failAuth(w, ae)
	case errors.Is(err, spaces.ErrNoAssets):
		writeError(w, http.StatusNotFound, "not_found", "This space has no attachment repository.")
	case errors.Is(err, spaces.ErrConnected):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.As(err, &qe):
		// 403 for the number of spaces; 507 for bytes or pages, with whose they are.
		status, withScope := qe.Refusal()
		body := errorBody{Error: "quota_exceeded", Message: strings.TrimPrefix(qe.Error(), spaces.ErrLimit.Error()+": "),
			Quota: qe.Quota, Limit: &qe.Limit, Used: &qe.Used}
		if withScope {
			body.Scope = qe.Scope()
		}
		if qe.Quiet {
			body = errorBody{Error: body.Error, Message: body.Message}
		}
		writeJSON(w, status, body)
	case errors.Is(err, spaces.ErrLimit):
		writeError(w, http.StatusForbidden, "forbidden", strings.TrimPrefix(err.Error(), spaces.ErrLimit.Error()+": "))
	case s.failGroup(w, err):
	case errors.Is(err, spaces.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "No such space.")
	case errors.Is(err, spaces.ErrDisabled):
		writeError(w, http.StatusForbidden, "space_disabled", "This space has been disabled by an administrator.")
	case errors.Is(err, spaces.ErrBusy):
		msg := "The space is in use right now; try again in a moment."
		if why := spaces.BusyMessage(err); why != "" {
			msg = "The space is not evicted: " + why + "."
		}
		writeJSON(w, http.StatusConflict, errorBody{Error: "busy", Message: msg, Reason: spaces.BusyMessage(err)})
	case errors.Is(err, spaces.ErrPersonalSpace), errors.Is(err, store.ErrMovePersonal):
		writeError(w, http.StatusConflict, "personal_space", "A personal space belongs to one person and cannot be transferred, moved or deleted.")
	case errors.Is(err, store.ErrMoveOwnerRequired):
		writeError(w, http.StatusBadRequest, "invalid", "No owner of the space would be left in the target: name one with owner, a member of the target.")
	case errors.Is(err, store.ErrMoveOwnerNotMember):
		writeError(w, http.StatusBadRequest, "invalid", "The owner is not a member of the target.")
	case errors.Is(err, spaces.ErrMoveSameTenant), errors.Is(err, store.ErrMoveStale):
		writeError(w, http.StatusConflict, "conflict", "The space is not where the move started from, or is in the target already.")
	case errors.Is(err, spaces.ErrUserDisabled):
		writeError(w, http.StatusConflict, "user_disabled", "That user is disabled and cannot own a space.")
	case errors.Is(err, store.ErrViewerOwner):
		writeError(w, http.StatusConflict, "viewer_cannot_own", "A viewer cannot own a space: they read what is shared with them. Make them a member first, or choose someone else.")
	case errors.Is(err, spaces.ErrForbidden):
		writeError(w, http.StatusForbidden, "no_permission", "Your role in this space does not allow that.")
	case errors.Is(err, spaces.ErrTakeover):
		writeError(w, http.StatusForbidden, "takeover_required", "Only a member of the space may change its owners, give an administrator a role in it, or change its remote; an administrator takes the space over first.")
	case errors.Is(err, spaces.ErrUserNotFound):
		writeError(w, http.StatusNotFound, "user_not_found", "There is no such user.")
	case errors.Is(err, spaces.ErrNotMember):
		writeError(w, http.StatusNotFound, "not_found", "That user is not a member of this space.")
	case errors.Is(err, spaces.ErrIsMember):
		writeError(w, http.StatusConflict, "already_member", "That person is a member of this space already.")
	case errors.Is(err, spaces.ErrAlreadyInvited):
		writeError(w, http.StatusConflict, "already_invited", "There is an open invitation to this space already.")
	case errors.Is(err, spaces.ErrAddressCannotOwn):
		writeError(w, http.StatusConflict, "address_cannot_own", "An address cannot be invited as an owner; they can become one after they join.")
	case errors.Is(err, spaces.ErrBlockedPerson):
		writeError(w, http.StatusConflict, "blocked_person", "You blocked this person. Unblock them first.")
	case errors.As(err, &bfe):
		writeLimit(w, http.StatusConflict, "blocks_full", "You have blocked as many people as you can.", bfe.Limit)
	case errors.As(err, &ife):
		writeLimit(w, http.StatusConflict, "invites_full", "This space has as many open invitations as it may. Withdraw some first.", ife.Limit)
	case errors.Is(err, spaces.ErrAlreadyMember):
		writeError(w, http.StatusConflict, "exists", "That user is a member of this space already.")
	case errors.Is(err, spaces.ErrPersonal):
		writeError(w, http.StatusConflict, "personal_space", "A personal space belongs to one person and cannot be shared.")
	case errors.Is(err, spaces.ErrNoOrganization):
		writeError(w, http.StatusConflict, "no_organization", "This space belongs to no organization, so it cannot be open to one.")
	case errors.Is(err, spaces.ErrSharingForced):
		writeError(w, http.StatusConflict, "setting_locked", "Who can open this space is set by an administrator.")
	case errors.Is(err, spaces.ErrSharingRestricted):
		writeError(w, http.StatusConflict, "setting_restricted", "An administrator does not allow this access.")
	case errors.Is(err, spaces.ErrListLimit):
		writeJSON(w, http.StatusConflict, errorBody{Error: "list_limit", Message: "You have added as many spaces as you may; remove one from your list first.", Current: map[string]int{"max": spaces.MaxAdded}})
	case errors.Is(err, spaces.ErrLastOwner):
		writeError(w, http.StatusConflict, "last_owner", "A space needs at least one owner; make someone else an owner first.")
	case errors.Is(err, spaces.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid", strings.TrimPrefix(err.Error(), spaces.ErrInvalid.Error()+": "))
	default:
		return false
	}
	return true
}

func (s *server) failConnection(w http.ResponseWriter, e *connections.Error) {
	body := errorBody{Error: e.Code, Message: e.Msg, Provider: e.Provider}
	if e.Repo != nil {
		body.Repo = &repoRefResp{ID: e.Repo.ID, FullName: e.Repo.FullName, HTMLURL: e.Repo.HTMLURL}
	}
	if e.AssetsRepo != nil {
		body.AssetsRepo = &repoRefResp{ID: e.AssetsRepo.ID, FullName: e.AssetsRepo.FullName, HTMLURL: e.AssetsRepo.HTMLURL}
	}
	if len(e.Missing) > 0 {
		body.Missing = e.Missing
		if e.Code == connections.CodeMissingPermission {
			body.Permission = e.Missing[0]
		}
	}
	body.InstallURL = e.InstallURL
	if e.Counts != nil {
		c, sp := e.Counts["connections"], e.Counts["spaces"]
		body.Connections, body.Spaces = &c, &sp
	}
	body.Reason = e.Reason
	if e.Code == connections.CodeRateLimited {
		secs := int((e.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
	}
	if e.Status >= 500 && e.Code == connections.CodeInternal {
		s.log.Error("a space made with a repository on a provider could not be recorded", "error", e.Err)
	}
	writeJSON(w, e.Status, body)
}

func (s *server) failAuth(w http.ResponseWriter, e *auth.Error) {
	switch e.Kind {
	case auth.Coded:
		if e.Status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(max(int((e.RetryAfter+time.Second-1)/time.Second), 1)))
		}
		body := errorBody{Error: e.Code, Message: e.Msg, Accounts: e.Accounts, Via: e.Via, Owned: e.Spaces, Reason: e.Reason}
		if e.Organization != nil {
			body.Organization = e.Organization
		}
		if e.SSO != nil {
			body.SSO = e.SSO
		}
		if !e.NextAt.IsZero() {
			writeJSON(w, e.Status, struct {
				errorBody
				NextAt string `json:"nextAt"`
			}{body, rfc3339(e.NextAt)})
			return
		}
		writeJSON(w, e.Status, body)
	case auth.Invalid:
		writeError(w, http.StatusBadRequest, "invalid", e.Msg)
	case auth.Unauthenticated:
		// Reason is there only when the cookie was a session that ended.
		writeJSON(w, http.StatusUnauthorized, errorBody{Error: "unauthenticated", Message: e.Msg, Reason: e.Reason})
	case auth.Forbidden:
		writeError(w, http.StatusForbidden, "forbidden", e.Msg)
	case auth.NotFound:
		writeError(w, http.StatusNotFound, "not_found", e.Msg)
	case auth.Conflict:
		writeError(w, http.StatusConflict, "conflict", e.Msg)
	case auth.Exists:
		writeError(w, http.StatusConflict, "exists", e.Msg)
	case auth.RateLimited:
		secs := int((e.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		writeError(w, http.StatusTooManyRequests, "rate_limited", e.Msg)
	default:
		writeError(w, http.StatusInternalServerError, "internal", e.Msg)
	}
}

// --- resources --------------------------------------------------------------

// DiskFree is the room left on the disk of dir; false where it cannot be said.
func DiskFree(dir string) (uint64, bool) { return diskFree(dir) }

// boxOf is the server's box of sealed secrets: the space manager's (nil in
// single-user mode, which has no secrets to keep).
func boxOf(opt Options) *secret.Box {
	if opt.Spaces == nil {
		return nil
	}
	return opt.Spaces.Secrets()
}
