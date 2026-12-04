package localapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"petalbook.app/server/internal/drafts"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/userstate"
)

// The engine's host: one space, one person, no roles and no accounts. It
// answers every route as the single-user server does (the parity test in
// internal/api holds the two to the same answers), and only those routes.

// The ids and names the single-user server reports for its one person and
// space. The engine reports the same, so a client cannot tell the two apart.
const (
	// LocalUserID is the id of the one person.
	LocalUserID = userstate.LocalUserID
	// LocalSpaceID is the id of the one space.
	LocalSpaceID = userstate.LocalSpaceID
	// DefaultInbox is the folder quick notes go to unless --inbox says another.
	DefaultInbox = userstate.DefaultInbox
	// localTenant is the tenant the single-user server says its person acts
	// in: its default tenant's id, which a session shows as current.
	localTenant = userstate.DefaultTenantID
)

// localPermissions are the permission keys the single-user server's session
// reports for its person, a site administrator in its default tenant (the
// owner kept them for the engine, docs/design/apps.md §5). The engine has no
// roles to derive them from; the parity test holds this list to the server's.
var localPermissions = []string{
	"site.settings.manage", "site.security.manage", "site.signin.manage", "site.mail.manage", "site.tenants.manage",
	"site.connections.manage", "site.daily.manage", "site.status.read", "site.storage.manage", "site.recycle.purge",
	"site.audit.purge", "site.admins.manage", "site.spaces.personal.meta", "site.spaces.personal.content",
	"tenant.settings.read", "tenant.settings.write", "tenant.users.read", "tenant.users.manage", "tenant.users.delete",
	"tenant.invites.manage", "tenant.groups.read", "tenant.groups.manage", "tenant.spaces.create", "tenant.spaces.read",
	"tenant.spaces.manage", "tenant.spaces.takeover", "tenant.spaces.delete", "tenant.data.view", "tenant.users.viewAs",
	"tenant.data.export", "tenant.storage.read", "tenant.recycle.read", "tenant.recycle.restore", "tenant.bulk.run",
	"tenant.usage.read", "tenant.audit.read", "tenant.tokens.read", "tenant.tokens.revoke", "tenant.permissions.read",
	"tenant.github.manage", "tenant.storage.manage", "tenant.domains.manage", "tenant.signin.manage", "tenant.mail.manage",
	"tenant.daily.manage", "tenant.captcha.manage", "tenant.roles.manage",
}

// localSpacePermissions are what the person may do in the space: everything,
// as its owner (the space permissions read, write, members and manage).
var localSpacePermissions = []string{"read", "write", "members", "manage"}

// The request headers of the server's own concepts. The engine has none of
// them, and refuses a request that names one as the single-user server does.
const (
	// ViewAsHeader carries the id of a view as a person (an administrator's
	// read-only view of another person's spaces).
	ViewAsHeader = "PetalBook-View-As"
	// ScopeHeader names the tenant an administration request acts in.
	ScopeHeader = "PetalBook-Scope"
)

// BearerToken is the secret of an "Authorization: Bearer" header, and whether
// the request has one. A header of another scheme is not a token.
func BearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	if !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// LocalOptions configures the engine's API.
type LocalOptions struct {
	// Space is the one space; required. The caller closes it after Close.
	Space *space.Space
	// State keeps the person's own state (internal/localstate); required. The
	// caller closes it after Close.
	State State
	// DraftIdle, DraftMax and DraftTick time the drafts (drafts.Config): a
	// draft is written to its file DraftIdle after its last change, at most
	// DraftMax after its first; due drafts are looked for every DraftTick.
	DraftIdle, DraftMax, DraftTick time.Duration
	// PrefsQuiet is how long the person's first preference write waits for
	// others before they are committed to the space's file
	// (DefaultPrefsQuiet when 0).
	PrefsQuiet time.Duration
	// Inbox is the folder quick notes go to (DefaultInbox when "").
	Inbox   string
	Version string
	// MaxBody, MaxUpload and MaxImport: see Options.
	MaxBody, MaxUpload, MaxImport int64
	// AllowOrigins are origins (scheme://host[:port]) besides the engine's own
	// that may make requests: a development server on another port that
	// proxies to this one.
	AllowOrigins []string
	Logger       *slog.Logger
	// Created is when the person came to be, as the session shows it (the
	// time NewLocal is called when zero).
	Created time.Time
}

// Local is the engine's API: the shared handlers behind the engine's own
// host and middleware.
type Local struct {
	opt     LocalOptions
	h       *Handlers
	drafts  *drafts.Service
	handler http.Handler
}

// localKind is who may call a route of the engine.
type localKind int

const (
	// localPublic needs no one (a visitor of the server may call it); in the
	// engine the person is always there.
	localPublic localKind = iota + 1
	// localPerson is the person's own: their spaces, their notifications.
	localPerson
	// localSpace is a route on the {space} of its path.
	localSpace
)

// localRoute is a route of the engine. token and viewable are what the
// server's route table says of the same route (a token may use it; a view as
// a person reaches it): the engine has neither, and refuses both with the
// server's answers. The parity test holds them to the server's.
type localRoute struct {
	method, pattern string
	kind            localKind
	token, viewable bool
	// upload marks a route whose body is a file (see BodyTypeOf).
	upload bool
	h      func(*Handlers, *Call)
}

// localRoutes are the routes the engine answers; every other path answers 404
// (or 405 for a path it has with another method), as on the single-user
// server for a route it does not have.
var localRoutes = []localRoute{
	{"GET", "/api/meta", localPublic, true, true, false, (*Handlers).Meta},
	{"GET", "/api/session", localPublic, true, true, false, (*Handlers).Session},
	{"GET", "/api/spaces", localPerson, true, true, false, (*Handlers).ListSpaces},
	{"GET", "/api/notifications", localPerson, false, false, false, (*Handlers).ListNotifications},
	{"GET", "/api/notifications/unread", localPerson, false, false, false, (*Handlers).GetUnreadNotifications},
	{"POST", "/api/notifications/read", localPerson, false, false, false, (*Handlers).MarkNotificationsRead},
	{"POST", "/api/notifications/read-all", localPerson, false, false, false, (*Handlers).MarkAllNotificationsRead},
	{"GET", "/api/prefs", localPerson, false, false, false, (*Handlers).GetPrefs},
	{"PATCH", "/api/prefs", localPerson, false, false, false, (*Handlers).PatchPrefs},
	{"GET", "/api/spaces/{space}/pages", localSpace, true, true, false, (*Handlers).ListPages},
	{"GET", "/api/spaces/{space}/pages/groups", localSpace, true, true, false, (*Handlers).GetGroups},
	{"GET", "/api/spaces/{space}/views", localSpace, true, true, false, (*Handlers).GetViews},
	{"GET", "/api/spaces/{space}/pages/{id}", localSpace, true, true, false, (*Handlers).GetPage},
	{"PUT", "/api/spaces/{space}/pages/{id}", localSpace, true, false, false, (*Handlers).SavePage},
	{"DELETE", "/api/spaces/{space}/pages/{id}", localSpace, true, false, false, (*Handlers).DeletePage},
	{"PUT", "/api/spaces/{space}/pages/{id}/draft", localSpace, false, false, false, (*Handlers).PutDraft},
	{"DELETE", "/api/spaces/{space}/pages/{id}/draft", localSpace, false, false, false, (*Handlers).DeleteDraft},
	{"POST", "/api/spaces/{space}/pages/{id}/commit", localSpace, false, false, false, (*Handlers).CommitDraft},
	{"PATCH", "/api/spaces/{space}/pages/{id}/props", localSpace, true, false, false, (*Handlers).PatchProps},
	{"GET", "/api/spaces/{space}/pages/{id}/backlinks", localSpace, true, true, false, (*Handlers).GetBacklinks},
	{"GET", "/api/spaces/{space}/pages/{id}/links", localSpace, true, true, false, (*Handlers).GetLinks},
	{"GET", "/api/spaces/{space}/tree", localSpace, true, true, false, (*Handlers).GetTree},
	{"GET", "/api/spaces/{space}/tenant", localSpace, true, false, false, (*Handlers).GetSpaceTenant},
	{"GET", "/api/spaces/{space}/tags", localSpace, true, true, false, (*Handlers).GetTags},
	{"GET", "/api/spaces/{space}/types", localSpace, true, true, false, (*Handlers).GetTypes},
	{"GET", "/api/spaces/{space}/appearance", localSpace, true, true, false, (*Handlers).GetAppearance},
	{"GET", "/api/spaces/{space}/sources", localSpace, true, false, false, (*Handlers).GetSources},
	{"GET", "/api/spaces/{space}/templates", localSpace, true, false, false, (*Handlers).GetTemplates},
	{"GET", "/api/spaces/{space}/templates/{name}", localSpace, true, false, false, (*Handlers).GetTemplate},
	{"GET", "/api/spaces/{space}/checks", localSpace, true, false, false, (*Handlers).GetChecks},
	{"GET", "/api/spaces/{space}/pages/{id}/history", localSpace, true, true, false, (*Handlers).GetHistory},
	{"GET", "/api/spaces/{space}/pages/{id}/versions/{commit}", localSpace, true, true, false, (*Handlers).GetVersion},
	{"GET", "/api/spaces/{space}/files/{path...}", localSpace, true, true, false, (*Handlers).GetFile},
	{"PUT", "/api/spaces/{space}/views", localSpace, true, false, false, (*Handlers).PutViews},
	{"POST", "/api/spaces/{space}/pages", localSpace, true, false, false, (*Handlers).CreatePage},
	{"POST", "/api/spaces/{space}/pages/{id}/move", localSpace, true, false, false, (*Handlers).MovePage},
	{"POST", "/api/spaces/{space}/folders", localSpace, true, false, false, (*Handlers).CreateFolder},
	{"POST", "/api/spaces/{space}/folders/move", localSpace, true, false, false, (*Handlers).MoveFolder},
	{"DELETE", "/api/spaces/{space}/folders", localSpace, true, false, false, (*Handlers).DeleteFolder},
	{"POST", "/api/spaces/{space}/pages/batch", localSpace, true, false, false, (*Handlers).BatchPages},
	{"POST", "/api/spaces/{space}/folders/pins", localSpace, true, false, false, (*Handlers).PinPage},
	{"PUT", "/api/spaces/{space}/folders/pins", localSpace, true, false, false, (*Handlers).PutPins},
	{"PUT", "/api/spaces/{space}/tags/{tag}", localSpace, true, false, false, (*Handlers).PutTag},
	{"POST", "/api/spaces/{space}/tags/rename", localSpace, true, false, false, (*Handlers).RenameTag},
	{"DELETE", "/api/spaces/{space}/tags", localSpace, true, false, false, (*Handlers).DeleteTag},
	{"PUT", "/api/spaces/{space}/types/{name}", localSpace, false, false, false, (*Handlers).PutType},
	{"DELETE", "/api/spaces/{space}/types/{name}", localSpace, false, false, false, (*Handlers).DeleteType},
	{"POST", "/api/spaces/{space}/types/{name}/rename-field", localSpace, false, false, false, (*Handlers).RenameTypeField},
	{"PUT", "/api/spaces/{space}/folders/style", localSpace, true, false, false, (*Handlers).PutFolderStyle},
	{"PUT", "/api/spaces/{space}/sources/presets", localSpace, false, false, false, (*Handlers).PutSourcePresets},
	{"PUT", "/api/spaces/{space}/folders/type", localSpace, false, false, false, (*Handlers).PutFolderType},
	{"PUT", "/api/spaces/{space}/templates/defaults", localSpace, false, false, false, (*Handlers).PutTemplateDefaults},
	{"PUT", "/api/spaces/{space}/templates/{name}", localSpace, false, false, false, (*Handlers).PutTemplate},
	{"DELETE", "/api/spaces/{space}/templates/{name}", localSpace, false, false, false, (*Handlers).DeleteTemplate},
	{"POST", "/api/spaces/{space}/checks/fix", localSpace, true, false, false, (*Handlers).FixCheck},
	{"GET", "/api/spaces/{space}/daily", localSpace, true, false, false, (*Handlers).GetDaily},
	{"GET", "/api/spaces/{space}/daily/settings", localSpace, true, false, false, (*Handlers).GetDailySettings},
	{"PUT", "/api/spaces/{space}/daily/settings", localSpace, false, false, false, (*Handlers).PutDailySettings},
	{"GET", "/api/spaces/{space}/favorites", localSpace, true, false, false, (*Handlers).GetFavorites},
	{"POST", "/api/spaces/{space}/favorites", localSpace, true, false, false, (*Handlers).AddFavorite},
	{"DELETE", "/api/spaces/{space}/favorites", localSpace, true, false, false, (*Handlers).DeleteFavorite},
	{"PUT", "/api/spaces/{space}/favorites/order", localSpace, true, false, false, (*Handlers).PutFavoritesOrder},
	{"POST", "/api/spaces/{space}/reindex", localSpace, false, false, false, (*Handlers).Reindex},
	{"POST", "/api/spaces/{space}/pages/{id}/assets", localSpace, true, false, true, (*Handlers).PutAsset},
	{"POST", "/api/spaces/{space}/import", localSpace, true, false, true, (*Handlers).ImportMarkdown},
}

// absentRoutes are routes of accounts mode at paths where the engine answers
// other methods (POST /api/spaces, beside GET). The single-user server has
// them in its route table and answers them 404, a route it does not have, not
// 405, a method the path does not take; the engine answers them the same. The
// parity test derives this list from the server's table, so it cannot go
// stale as routes move here.
var absentRoutes = []localRoute{
	{"POST", "/api/spaces", 0, false, false, false, nil},
}

// LocalRoute describes a route of the engine, for tests.
type LocalRoute struct {
	Method, Pattern string
	// Space: a route on {space}. Token and Viewable: see localRoute.
	Space, Token, Viewable, Upload bool
	// Absent: a route of accounts mode the engine answers 404 (absentRoutes).
	Absent bool
}

// LocalRoutes lists the routes the engine answers, and those it answers 404
// where another method of the path is answered.
func LocalRoutes() []LocalRoute {
	var out []LocalRoute
	for _, rt := range localRoutes {
		out = append(out, LocalRoute{Method: rt.method, Pattern: rt.pattern, Space: rt.kind == localSpace, Token: rt.token, Viewable: rt.viewable, Upload: rt.upload})
	}
	for _, rt := range absentRoutes {
		out = append(out, LocalRoute{Method: rt.method, Pattern: rt.pattern, Viewable: rt.viewable, Absent: true})
	}
	return out
}

// NewLocal returns the engine's API on one space, and starts the sweeper of
// its drafts, which Close stops. Drafts stored by an earlier run are timed
// again by DraftIdle and DraftMax.
func NewLocal(ctx context.Context, opt LocalOptions) (*Local, error) {
	return newLocal(ctx, opt, localRoutes)
}

func newLocal(ctx context.Context, opt LocalOptions, routes []localRoute) (*Local, error) {
	if opt.Space == nil {
		panic("localapi: the engine needs its space")
	}
	if opt.State == nil {
		panic("localapi: the engine needs its state")
	}
	if opt.Inbox == "" {
		opt.Inbox = DefaultInbox
	}
	if opt.MaxUpload <= 0 {
		opt.MaxUpload = DefaultMaxUpload
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opt.Created.IsZero() {
		opt.Created = time.Now()
	}
	l := &Local{opt: opt}
	drf, err := drafts.New(ctx, opt.State, localSpaces{l}, drafts.Config{Idle: opt.DraftIdle, Max: opt.DraftMax, Tick: opt.DraftTick}, opt.Logger)
	if err != nil {
		return nil, err
	}
	// A draft the sweeper writes has no request to carry the limit of a file:
	// it is the one the requests have.
	drf.SetFileLimit(func(context.Context, string) int64 { return opt.MaxUpload })
	l.drafts = drf
	l.h = New(Options{Host: localHost{l}, Drafts: drf, State: opt.State, PrefsQuiet: opt.PrefsQuiet, Version: opt.Version, MaxBody: opt.MaxBody, MaxUpload: opt.MaxUpload, MaxImport: opt.MaxImport, Logger: opt.Logger})
	mux := http.NewServeMux()
	uploads := map[string]bool{}
	endpoints := make([]Endpoint, len(routes))
	for i, rt := range routes {
		mux.HandleFunc(rt.method+" "+rt.pattern, l.handle(rt))
		if rt.upload {
			uploads[rt.method+" "+rt.pattern] = true
		}
		endpoints[i] = Endpoint{Method: rt.method, Pattern: rt.pattern}
	}
	for _, rt := range absentRoutes {
		mux.HandleFunc(rt.method+" "+rt.pattern, absent(rt))
	}
	mux.HandleFunc("/", NotFound(endpoints))
	origins, hosts := map[string]bool{}, map[string]bool{}
	for _, o := range opt.AllowOrigins {
		o = NormalizeOrigin(o)
		origins[o] = true
		if h := hostOf(o); h != "" {
			hosts[h] = true
		}
	}
	// The engine listens on a loopback address only, so the Host restriction
	// is always on: it stops a page on another site from reaching it through
	// DNS rebinding.
	l.handler = Wrap(mux, GuardOptions{Log: opt.Logger, RestrictHost: true, Origins: origins, OriginHosts: hosts,
		BodyType: BodyTypeOf(mux, uploads, nil)})
	// The sweeper is background work of the handlers: Close stops it, after
	// the requests and before the space is closed, as the single-user server
	// stops its own. Drafts not yet due stay in the file for the next run.
	l.h.goBg(drf.Run)
	return l, nil
}

// hostOf is the host[:port] of an origin.
func hostOf(origin string) string {
	if u, err := url.Parse(origin); err == nil {
		return u.Host
	}
	return ""
}

// ServeHTTP serves a request.
func (l *Local) ServeHTTP(w http.ResponseWriter, r *http.Request) { l.handler.ServeHTTP(w, r) }

// Close stops the background work of the handlers, the sweeper of the drafts
// with it, and waits for it. Call it after the HTTP server has stopped and
// before the space and the state are closed.
func (l *Local) Close() { l.h.Close() }

// handle is the engine's middleware for a route: the refusals the single-user
// server gives to what the engine does not have (tokens, views as a person,
// administration scopes), then the space of a space route.
func (l *Local) handle(rt localRoute) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A view as a person reads, through the viewable routes only; every
		// other route refuses it before anything else.
		viewing := len(r.Header.Values(ViewAsHeader)) > 0
		if viewing && !rt.viewable {
			WriteError(w, http.StatusForbidden, "view_as_read_only", "A view as a person is read only.")
			return
		}
		if _, ok := BearerToken(r); ok {
			// The engine issues no tokens, so every token is one it does not
			// know. A token is never ignored: that would let a request through
			// that its token does not allow.
			switch {
			case viewing:
				WriteError(w, http.StatusForbidden, "token_scope", "A view as a person is for a browser session, not a token.")
			case !rt.token:
				WriteError(w, http.StatusForbidden, "token_scope", "An API token cannot use this endpoint.")
			default:
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
				WriteError(w, http.StatusUnauthorized, "token_invalid", "This is not a token this server issued.")
			}
			return
		}
		if viewing {
			// There are no views to be in.
			WriteError(w, http.StatusForbidden, "view_as_ended", "This view as a person has ended.")
			return
		}
		if len(r.Header.Values(ScopeHeader)) > 0 {
			// The engine has no administration endpoints.
			WriteError(w, http.StatusBadRequest, "invalid", ScopeHeader+" is for administration endpoints only.")
			return
		}
		c := &Call{W: w, R: r, UserID: LocalUserID}
		if rt.kind == localSpace {
			if r.PathValue("space") != LocalSpaceID {
				WriteError(w, http.StatusNotFound, "not_found", "No such space.")
				return
			}
			c.Space = &Opened{Space: l.opt.Space, ID: LocalSpaceID, Name: l.opt.Space.Name(), Inbox: l.opt.Inbox, CanManage: true}
			// The limit of the code that writes without being handed an
			// author (drafts).
			c.R = r.WithContext(space.ContextWithMaxFile(r.Context(), l.opt.MaxUpload))
		}
		rt.h(l.h, c)
	}
}

// absent answers a route of absentRoutes as the single-user server answers a
// route of accounts mode: a view as a person is refused first, as on every
// route that is not viewable, then the route is not there.
func absent(rt localRoute) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values(ViewAsHeader)) > 0 && !rt.viewable {
			WriteError(w, http.StatusForbidden, "view_as_read_only", "A view as a person is read only.")
			return
		}
		WriteError(w, http.StatusNotFound, "not_found", "No such endpoint.")
	}
}

// localSpaces is the engine's one space as the drafts need it
// (drafts.Spaces): the person may always write in it, as its owner, and is
// credited as the space's own author, as in single-user mode.
type localSpaces struct{ l *Local }

// errNoSpace: a draft names a space the engine does not have.
var errNoSpace = errors.New("no such space")

func (s localSpaces) Acquire(_ context.Context, id string) (*space.Space, func(), error) {
	if id != LocalSpaceID {
		return nil, nil, errNoSpace
	}
	return s.l.opt.Space, func() {}, nil
}

func (localSpaces) MayWrite(context.Context, string, string) (bool, error) { return true, nil }

func (localSpaces) AuthorByID(context.Context, string) (space.Author, error) {
	return space.Author{}, nil
}

// localHost is the engine as the handlers' Host.
type localHost struct{ l *Local }

// Author is the space's own author: the zero Author, as in single-user mode,
// with the one limit on a file.
func (h localHost) Author(*Call) space.Author { return space.Author{MaxFile: h.l.opt.MaxUpload} }

func (h localHost) FileLimit(*Call) int64 { return h.l.opt.MaxUpload }

// Opened: the engine keeps no audit.
func (h localHost) Opened(*Call, Read) {}

// DailyOwn: the space's own daily source always counts.
func (h localHost) DailyOwn(*Call) (bool, error) { return true, nil }

// Daily: the engine has no administrators, so only the space's own source is there.
func (h localHost) Daily(*Call) (Daily, error) { return Daily{Own: true}, nil }

// Problems are those of the one space; it is always the person's to write in.
// A space whose problems cannot be counted has none to show.
func (h localHost) Problems(*Call) ([]space.Problems, int, error) {
	counts, err := h.l.opt.Space.CheckCounts()
	if err != nil {
		return nil, 0, nil
	}
	if p := space.ProblemsOf(LocalSpaceID, h.l.opt.Space.Name(), counts); p != nil {
		return []space.Problems{*p}, 0, nil
	}
	return nil, 0, nil
}

// Personal is the one space, which holds the person's preferences, as in
// single-user mode, with the space's own author.
func (h localHost) Personal(context.Context, string) (*space.Space, func(context.Context) (space.Author, error), func(), error) {
	by := func(context.Context) (space.Author, error) { return space.Author{}, nil }
	return h.l.opt.Space, by, func() {}, nil
}

// PermanentPrefsError: the engine has no policy that can refuse a write for good.
func (h localHost) PermanentPrefsError(error) bool { return false }

// Room is always there: the engine has no quotas.
func (h localHost) Room(*Call, int64) error { return nil }

// Fail: the engine has no error types of its own.
func (h localHost) Fail(http.ResponseWriter, error) bool { return false }

// localSession is the body of GET /api/session in the engine: the
// single-user server's, field for field.
type localSession struct {
	Mode  string    `json:"mode"`
	User  localUser `json:"user"`
	Setup bool      `json:"setup"`
	Hold  *string   `json:"hold"`
	Token *struct{} `json:"token"`
}

type localUser struct {
	ID              string     `json:"id"`
	Username        string     `json:"username"`
	Name            string     `json:"name"`
	Email           string     `json:"email"`
	Role            string     `json:"role"`
	Disabled        bool       `json:"disabled"`
	Created         string     `json:"created"`
	EmailVerified   bool       `json:"emailVerified"`
	PasskeyRequired bool       `json:"passkeyRequired"`
	SiteAdmin       bool       `json:"siteAdmin"`
	Permissions     []string   `json:"permissions"`
	Tenants         []struct{} `json:"tenants"`
	Current         string     `json:"current"`
}

func (h localHost) Session(*Call) (any, error) {
	return localSession{Mode: "single", User: localUser{ID: LocalUserID, Username: "local", Name: "Local user", Role: "admin",
		Created: RFC3339(h.l.opt.Created), SiteAdmin: true, Permissions: localPermissions, Tenants: []struct{}{}, Current: localTenant}}, nil
}

func (h localHost) Spaces(*Call) ([]Space, error) {
	return []Space{{ID: LocalSpaceID, Name: h.l.opt.Space.Name(), Role: "owner", Permissions: localSpacePermissions, Personal: true,
		Sync: "local", Inbox: h.l.opt.Inbox, DirectRole: "owner"}}, nil
}
