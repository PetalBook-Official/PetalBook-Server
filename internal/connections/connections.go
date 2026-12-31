// Package connections is the one interface the server has to the platforms
// that hold its spaces' repositories (docs/api.md, "Connections"). A provider
// describes itself, connects a person (start, callback, renewal, disconnect),
// lists the places it may create repositories in and the repositories it
// reaches, creates a repository, gives Git a credential, and checks its own
// configuration. GitHub (internal/github) is the first implementation; plain
// Git by address is the provider "git" here, which has no connection.
//
// The package holds the shapes that cross between the providers and what uses
// them (the API and the spaces): the interface, the registry, the data a
// provider hands on, and the errors, with the generic codes.
package connections

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// Codes of the errors of a connection (docs/api.md, "Connections", "Error
// codes"). They do not carry the platform's name; the error's Provider does.
const (
	CodeNotConfigured   = "provider_not_configured"
	CodeNotConnected    = "not_connected"
	CodeOwnerNotAllowed = "owner_not_allowed"
	CodeNameTaken       = "name_taken"
	// CodeRefused: the platform refused a person (the message says what it said).
	CodeRefused = "provider_refused"
	// CodeMissingPermission: the App, or its installation, lacks a permission
	// (the answer names them); a refusal of the platform to a person is CodeRefused.
	CodeMissingPermission = "app_missing_permission"
	// CodeAppNotInstalled: the App is not installed where the person wants a
	// repository (their own account, or an organisation the App was removed from).
	CodeAppNotInstalled  = "app_not_installed"
	CodePublicURLNeeded  = "public_url_needed"
	CodeRepoNotInInstall = "repo_not_in_installation"
	CodePushFailed       = "push_failed"
	CodeKeyInvalid       = "key_invalid"
	CodeAppRejected      = "app_rejected"
	CodeClientRejected   = "client_rejected"
	CodeInUse            = "provider_in_use"
	// CodeHostMismatch: the GitHub App is on another host than the GitHub
	// sign-in provider people linked their accounts on.
	CodeHostMismatch  = "provider_host_mismatch"
	CodeProviderError = "provider_error"
	CodeInvalid       = "invalid"
	CodeForbidden     = "forbidden"
	CodeNotFound      = "not_found"
	CodeRateLimited   = "rate_limited"
	CodeUnavailable   = "unavailable"
	CodeInternal      = "internal"

	// The codes a space's remote shows (errorCode) when its credential stops working.
	CodeConnectionExpired = "connection_expired"
	CodeConnectionMissing = "connection_missing"
	CodeInstallationGone  = "installation_gone"
	// CodeAccessLost: the space's owner (its organisation, or the person) no
	// longer has the installation it synced through connected on this server,
	// or the credential is not one of the owner's own (store.AccessLost).
	CodeAccessLost = store.AccessLost

	// CodeInstallationTaken: the installation is connected to another owner on
	// this server (a person or an organisation).
	CodeInstallationTaken = "installation_taken"
	// CodeNotInstaller: the person is not the GitHub user who installed the
	// organisation's installation (as GitHub's signed webhook said), or no
	// webhook said who did.
	CodeNotInstaller = "not_installer"
)

// SpaceScope is whose a space is, for the credentials it may sync with: a
// person's (Personal: a space of the default tenant, or someone's personal
// space) syncs only through that person's own link or installation; an
// organisation's (a space of TenantID) only through the organisation's own
// installation, never through a member's personal token.
type SpaceScope struct {
	TenantID string
	Personal bool
}

// ScopeOfSpace is the scope of a space of a tenant; personalOf says it is
// someone's personal space.
func ScopeOfSpace(tenantID string, personalOf bool) SpaceScope {
	return SpaceScope{TenantID: tenantID, Personal: personalOf || tenantID == store.DefaultTenantID}
}

// Scoped is a provider that tells the spaces of a person from those of an
// organisation (GitHub): the spaces use these in place of PlanCreate and
// ResolveExistingIn when a provider has them.
type Scoped interface {
	PlanCreateFor(ctx context.Context, sc SpaceScope, userID, owner string) (*Plan, error)
	ResolveExistingFor(ctx context.Context, sc SpaceScope, userID, owner, name, via string) (*Cred, *Repo, error)
}

// InstallHooks are what the caller of an installation's start or callback
// lends the provider: Allow says whether the signed-in person may connect an
// installation for that owner now (the feature is on, and for an
// organisation they hold its key there), asked at the start and again on the
// callback; Claimed is told an installation was connected (for the audit).
// Without hooks nothing is allowed.
type InstallHooks struct {
	Allow   func(ctx context.Context, o store.InstallOwner) error
	Claimed func(ctx context.Context, o store.InstallOwner, id int64, account string)
	// NewInstalls (GitHub's webhook) says whether a new installation's event is
	// taken now: refused while the site has GitHub connections off. An
	// uninstall is always taken. nil: refused.
	NewInstalls func(ctx context.Context) error
	// Recheck (GitHub's webhook) says whether the person who made a pending
	// claim may still claim for its owner when the event completes it. nil:
	// refused.
	Recheck func(ctx context.Context, o store.InstallOwner, userID string) error
}

type installHooksKey struct{}

// WithInstallHooks lends the hooks to the calls made with the context.
func WithInstallHooks(ctx context.Context, h InstallHooks) context.Context {
	return context.WithValue(ctx, installHooksKey{}, h)
}

// InstallHooksOf is what the context was lent; Allow is nil without any.
func InstallHooksOf(ctx context.Context) InstallHooks {
	h, _ := ctx.Value(installHooksKey{}).(InstallHooks)
	return h
}

// Via says whose token acts for a space or creates a repository.
const (
	ViaApp  = "app"
	ViaUser = "user"
)

// The provider that is a plain Git address.
const GitID = "git"

// CallbackPrefix and CallbackSuffix make the path a platform sends a person
// back to after they authorised a link (CallbackPath): the route, the address
// each provider gives the platform and what the administration shows all come
// from them.
const (
	CallbackPrefix = "/api/account/links/"
	CallbackSuffix = "/callback"
)

// CallbackPath is the path a platform sends a person back to for provider id.
func CallbackPath(id string) string { return CallbackPrefix + id + CallbackSuffix }

// RepoRef names a repository in an error answer.
type RepoRef struct {
	ID       int64
	FullName string
	HTMLURL  string
}

// Error is a refusal with the code, status and message the API answers with.
type Error struct {
	// Provider is the id of the provider the error is about.
	Provider string
	Code     string
	Status   int
	Msg      string
	Repo     *RepoRef
	// AssetsRepo is the attachment repository that was made with the space's
	// (milestone 3.1) when a later step failed.
	AssetsRepo *RepoRef
	// Missing names the permissions the App or its installation lacks.
	Missing []string
	// InstallURL is where the App is installed (CodeAppNotInstalled).
	InstallURL string
	// Counts says how much uses a provider that cannot be removed
	// (CodeInUse): "connections" and "spaces".
	Counts map[string]int
	// Reason says what is wrong with a configuration (CodeInvalid of an
	// administrator's request): a short name a client can show its own words for.
	Reason     string
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Err }

// Errorf makes an Error of a provider.
func Errorf(provider string, status int, code, format string, a ...any) *Error {
	return &Error{Provider: provider, Code: code, Status: status, Msg: fmt.Sprintf(format, a...)}
}

// Capabilities are what a client may offer for a provider; it shows options by
// capability, never by the platform's name.
type Capabilities struct {
	CreateRepo     bool
	Installations  bool
	ConnectAccount bool
	StorageTarget  bool
	// PartialSync is "yes", "no" or "unknown" (not yet detected).
	PartialSync string
}

// Descriptor is how a provider describes itself.
type Descriptor struct {
	ID, Type, Host, Name string
	// Owner is "site", or "tenant" for a provider a tenant owns, whose id is
	// TenantID (a provider of the site has none). Only people of that tenant
	// see or use a tenant's provider.
	Owner        string
	TenantID     string
	Capabilities Capabilities
}

// App is the App a provider has, when it has one and it is set up.
type App struct {
	Name, Slug, HTMLURL, InstallURL string
}

// Connection is what a person sees of their connection.
type Connection struct {
	Login          string
	AccountID      string
	State          string // "ok" or "expired"
	Connected      time.Time
	RefreshExpires time.Time
	Spaces         int
	Admin          bool
}

// Leftover is a reminder of an empty repository a failed attempt to make a
// space left on the platform.
type Leftover struct {
	RepoID    int64
	FullName  string
	HTMLURL   string
	SpaceName string
	Created   time.Time
}

// Info is what any signed-in user may know about a provider on this server.
type Info struct {
	Configured        bool
	App               *App
	UserAuthorization bool
	Connection        *Connection
	Leftovers         []Leftover // the caller's reminders, newest first
}

// StartRequest begins connecting a person.
type StartRequest struct {
	Return string
	// Install sends the person to the App's installation page, which authorises
	// them as well; false goes to the authorisation page alone.
	Install bool
}

// Start is where to send the browser, and the value of the cookie that ties
// the attempt to that browser.
type Start struct {
	URL, Binding string
}

// Owner is an account a repository can be created in.
type Owner struct {
	Login          string
	Type           string // "User" or "Organization"
	Via            string // "user": the caller's own token creates the repository; "app": the installation's
	InstallationID int64  // 0 when not known (the caller's own account)
	// NeedsInstall: the caller's own account, where the App is not installed;
	// the platform lets no repository be made there until it is.
	NeedsInstall bool
}

// RepoItem is a repository a space can be connected to.
type RepoItem struct {
	ID            int64
	FullName      string
	Private       bool
	DefaultBranch string
	HTMLURL       string
	CanPush       bool
}

// RepoQuery says which repositories are listed: those of an installation, or
// the caller's own (Mine).
type RepoQuery struct {
	Installation int64
	Mine         bool
	Cursor       string
	// Q narrows the list to repositories whose name contains it; a provider
	// that cannot search ignores it.
	Q string
}

// Repo is a repository as a provider hands it on.
type Repo struct {
	ID       int64
	Owner    string
	Name     string
	FullName string
	HTMLURL  string
	Private  bool
}

// Ref is the repository as an error answer names it.
func (r *Repo) Ref() *RepoRef { return &RepoRef{ID: r.ID, FullName: r.FullName, HTMLURL: r.HTMLURL} }

// NewRepoSpec is what a repository is created with.
type NewRepoSpec struct {
	Name        string
	Private     bool
	Description string
}

// RepoReuser is a provider that can say whether a repository made in a try
// that failed is still there and empty, to be used again: the repository repo
// names (by name and id) when it is in the plan's account, private as asked and
// has no commit; nil, with no error, when not.
type RepoReuser interface {
	EmptyRepo(ctx context.Context, p *Plan, repo *Repo, private bool) (*Repo, error)
}

// RepoAdopter is a provider that can say which repository a creation made whose answer
// was lost, or that was stopped before it was written down: the one at the name in the
// plan's account when it is private as asked, was made at or after since and has no
// commit; nil, with no error, when there is none such.
type RepoAdopter interface {
	MadeSince(ctx context.Context, p *Plan, name string, private bool, since time.Time) (*Repo, error)
}

// Removal is what became of an empty repository the server wanted deleted.
type Removal int

const (
	// RemovalNotAllowed: the plan's credential may not delete repositories.
	RemovalNotAllowed Removal = iota
	// RemovalNotEmpty: it has a commit, and is kept.
	RemovalNotEmpty
	// RemovalDone: it is gone.
	RemovalDone
)

// RepoRemover is a provider that can delete the empty repository a failed try
// made, by the plan's credential: only the one the id names, only in the plan's
// account and only while it has no commit.
type RepoRemover interface {
	DeleteEmptyRepo(ctx context.Context, p *Plan, repo *Repo) (Removal, error)
}

// RepoLook is a repository of the plan's organisation as it is now.
type RepoLook struct {
	// Administration says whether the installation may delete repositories now.
	Administration bool
	// Gone: there is no such repository in the organisation. Unsure is set with
	// it when the installation reaches only chosen repositories, so that one
	// taken out of the choice looks the same.
	Gone, Unsure bool
	// Repo, OwnerID, Branch (the default one) and Description are of a
	// repository that is there, whoever's it is.
	Repo                *Repo
	OwnerID             int64
	Branch, Description string
}

// RepoLooker is a provider that can say what became of a repository, by its id.
type RepoLooker interface {
	LookRepo(ctx context.Context, p *Plan, id int64) (*RepoLook, error)
}

// RepoFinder is a provider that says which repository is at a name now, with a
// plan's token: a job that goes on later checks that it is still the one it
// made.
type RepoFinder interface {
	FindRepo(ctx context.Context, p *Plan, fullName string) (*Repo, error)
}

// RepoLocator is a provider that says where the repository a space follows is
// now, by the id the platform gave it and with the space's own credential.
type RepoLocator interface {
	LocateRepo(ctx context.Context, r *store.Remote) (*Repo, error)
}

// ErrNoHookPermission: the credential may not make or delete webhooks on the
// repository (no administration right, a token without the scope, a forge
// that does not let a person's token do it).
var ErrNoHookPermission = errors.New("the credential may not manage webhooks on the repository")

// HookRequest is a webhook for a repository's pushes: where the forge posts,
// the secret it signs with (or sends), and the branch it is about (a forge that
// cannot filter by branch ignores it).
type HookRequest struct {
	URL, Secret, Branch string
}

// Hooker is a provider that can put a webhook on a repository with the
// credential of a space's remote (5.6, "Push notifications"): GitLab and
// Gitea. GitHub cannot, for a person's token has only the App's permissions. CreateHook
// returns the forge's id of the hook; a credential that may not make one
// answers ErrNoHookPermission. DeleteHook is best effort: a hook that is gone
// is not an error.
type Hooker interface {
	// HookKind is "gitlab" or "gitea": which signature its deliveries carry.
	HookKind() string
	CreateHook(ctx context.Context, r *store.Remote, h HookRequest) (id string, err error)
	DeleteHook(ctx context.Context, r *store.Remote, id string) error
	// TestHook asks the forge to send a test delivery of the hook, so that the
	// server sees it work; best effort.
	TestHook(ctx context.Context, r *store.Remote, id string) error
}

// PushCoverer is a provider whose own push events can cover a remote that has
// no hook of its own (GitHub: the App's, for a repository it is installed on).
// A remote it does not cover is polled.
type PushCoverer interface {
	PushCovered(ctx context.Context, r *store.Remote) (bool, error)
}

// Plan says where a repository will be created and with whose token.
type Plan struct {
	Owner          string // as the platform spells it
	Org            string // "" for the caller's own account
	Via            string // the token that creates it: "user" or "app"
	UserID         string
	InstallationID int64 // where the App is installed on the account, if known
	// Ref is what the provider needs to find the place again when it creates the
	// repository (GitLab's id of a group's namespace).
	Ref string
}

// Cred is how a space syncs with its repository.
type Cred struct {
	Provider       string
	Via            string
	InstallationID int64 // via "app"
	UserID         string
	RepoID         int64
}

// Revoker is a provider that can be told a link is gone with its row (a
// sign-in was unlinked, its tokens with it): it forgets the link's cached
// tokens and asks the platform to revoke the grant, best effort, after the row
// is gone.
type Revoker interface {
	RevokeRemoved(ctx context.Context, l *store.RepoLink)
}

// Provider is the platform's side of a connection. Every method but
// Descriptor, Host-like reads and the parsers may reach the platform.
type Provider interface {
	Descriptor() Descriptor
	// Info is the provider's state and the caller's connection and reminders.
	Info(ctx context.Context, userID string) (*Info, error)

	// StartConnect begins connecting a person; CompleteConnect finishes it from
	// the platform's redirect and never fails: every outcome is a path to
	// redirect to (userID is the user of the browser's session, "" without
	// one; clearBinding says the attempt is over).
	StartConnect(ctx context.Context, userID string, req StartRequest) (*Start, error)
	CompleteConnect(ctx context.Context, binding, userID string, q url.Values) (redirect string, clearBinding bool)
	Disconnect(ctx context.Context, userID string) error
	DismissLeftover(ctx context.Context, userID string, repoID int64) error

	// Owners lists the accounts the caller can create a repository in, and
	// Repos the repositories they can connect a space to, a page at a time.
	Owners(ctx context.Context, userID, cursor string) ([]Owner, string, error)
	Repos(ctx context.Context, userID string, q RepoQuery) ([]RepoItem, string, error)

	// For spaces: reading an address of this platform, the address of a
	// repository, and what a repository may be called.
	ParseRepoURL(raw string) (owner, name string, ok bool)
	RepoURL(owner, name string) string
	ValidRepoName(name string) bool
	// PlanCreate decides, without creating anything, whose token creates a
	// repository for owner; CreateRepo creates it; ChooseCredential picks and
	// checks how a space syncs with it; ResolveExistingIn does so for a
	// repository that exists (via "" lets the provider choose), for a space of
	// the given tenant.
	PlanCreate(ctx context.Context, userID, owner string) (*Plan, error)
	CreateRepo(ctx context.Context, p *Plan, n NewRepoSpec) (*Repo, error)
	ChooseCredential(ctx context.Context, p *Plan, repo *Repo) (*Cred, error)
	ResolveExistingIn(ctx context.Context, tenantID, userID, owner, name, via string) (*Cred, *Repo, error)
	RecordLeftover(ctx context.Context, userID string, repo *Repo, spaceName string) error
	// GitToken is the token Git is given for a space's remote. Every error is a
	// *gitstore.CredentialError. staging is a space still being made: it has no
	// member yet, so that is not asked.
	GitToken(ctx context.Context, r *store.Remote, staging bool) (string, error)

	// Check reads the provider's configuration from the platform again.
	Check(ctx context.Context) error
	// OnChange registers what is told when something that spaces wait on is
	// fixed: a user connected (userID), or the provider was saved (userID "").
	OnChange(f func(userID string))
}

// Registry holds the server's providers in memory, by id. Providers that an
// administrator sets up at run time (GitLab, Gitea) come and go, so it is safe
// for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	byID     map[string]Provider
	list     []Provider
	creators map[string]Creator // by type
	changed  func(provider, userID string)
	lost     func(spaceIDs []string)
	require  func() string
}

// NewRegistry returns a registry of the providers. Ids must be distinct.
func NewRegistry(ps ...Provider) *Registry {
	r := &Registry{byID: map[string]Provider{}}
	for _, p := range ps {
		id := p.Descriptor().ID
		if _, dup := r.byID[id]; dup {
			panic("connections: two providers with the id " + id)
		}
		r.byID[id] = p
		r.list = append(r.list, p)
	}
	r.sort()
	return r
}

func (r *Registry) sort() {
	sort.SliceStable(r.list, func(i, j int) bool { return less(r.list[i].Descriptor(), r.list[j].Descriptor()) })
}

// Add puts a provider in the registry; false when its id is taken.
func (r *Registry) Add(p Provider) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := p.Descriptor().ID
	if _, dup := r.byID[id]; dup {
		return false
	}
	r.byID[id] = p
	r.list = append(r.list, p)
	r.sort()
	if f := r.changed; f != nil {
		p.OnChange(func(userID string) { f(id, userID) })
	}
	return true
}

// Remove takes the provider with the id out of the registry.
func (r *Registry) Remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byID[id]; !ok {
		return
	}
	delete(r.byID, id)
	out := r.list[:0:0]
	for _, p := range r.list {
		if p.Descriptor().ID != id {
			out = append(out, p)
		}
	}
	r.list = out
}

// SetCreator says what makes the GitLab and Gitea hosts an administrator sets up.
func (r *Registry) SetCreator(c Creator) {
	r.SetCreatorFor("gitlab", c)
	r.SetCreatorFor("gitea", c)
}

// SetCreatorFor says what makes the providers of a type that an administrator
// sets up at run time.
func (r *Registry) SetCreatorFor(typ string, c Creator) {
	r.mu.Lock()
	if r.creators == nil {
		r.creators = map[string]Creator{}
	}
	r.creators[typ] = c
	r.mu.Unlock()
}

// Creator is what the registry has to make a GitLab or Gitea host, or nil.
func (r *Registry) Creator() Creator { return r.CreatorFor("gitlab") }

// CreatorFor is what the registry has to make a provider of a type, or nil.
func (r *Registry) CreatorFor(typ string) Creator {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.creators[typ]
}

// typeRank orders the types: GitHub, GitLab, Gitea, the rest by name, git last.
func typeRank(t string) int {
	switch t {
	case "github":
		return 0
	case "gitlab":
		return 1
	case "gitea":
		return 2
	case GitID:
		return 4
	}
	return 3
}

func less(a, b Descriptor) bool {
	if ra, rb := typeRank(a.Type), typeRank(b.Type); ra != rb {
		return ra < rb
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.ID < b.ID
}

// Get returns the provider with the id.
func (r *Registry) Get(id string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.byID[id]
	return p, ok
}

// GetFor returns the provider with the id when the tenant may see it: a
// provider of the site is everyone's, a tenant's own is its people's only (a
// provider of another tenant is as good as not there).
func (r *Registry) GetFor(id, tenantID string) (Provider, bool) {
	p, ok := r.Get(id)
	if !ok || !VisibleTo(p.Descriptor(), tenantID) {
		return nil, false
	}
	return p, true
}

// VisibleTo says whether people of the tenant may see and use the provider.
func VisibleTo(d Descriptor, tenantID string) bool {
	return d.TenantID == "" || d.TenantID == tenantID
}

// List returns the providers in their stable order.
func (r *Registry) List() []Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Provider(nil), r.list...)
}

// ListFor returns the providers the tenant's people may see, in their stable order.
func (r *Registry) ListFor(tenantID string) []Provider {
	var out []Provider
	for _, p := range r.List() {
		if VisibleTo(p.Descriptor(), tenantID) {
			out = append(out, p)
		}
	}
	return out
}

// OnChange registers f on every provider, those that are there now and those
// added later; f is told which provider changed.
func (r *Registry) OnChange(f func(provider, userID string)) {
	r.mu.Lock()
	r.changed = f
	r.mu.Unlock()
	for _, p := range r.List() {
		id := p.Descriptor().ID
		p.OnChange(func(userID string) { f(id, userID) })
	}
}

// OnAccessLost registers what is told the spaces that lost access because the
// person whose tokens they synced with lost them (disconnected, expired).
func (r *Registry) OnAccessLost(f func(spaceIDs []string)) {
	r.mu.Lock()
	r.lost = f
	r.mu.Unlock()
}

// SetRequire registers where the site's storage requirement of a remote is read
// from ("", "any" or a provider's id): a loss of access starts a new grace only
// for a remote the requirement accepts.
func (r *Registry) SetRequire(f func() string) {
	r.mu.Lock()
	r.require = f
	r.mu.Unlock()
}

// Require is the site's requirement of a remote now ("" when none is set).
func (r *Registry) Require() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	f := r.require
	r.mu.RUnlock()
	if f == nil {
		return ""
	}
	return f()
}

// AccessLost tells what OnAccessLost registered (nothing, on a nil registry or
// with no spaces).
func (r *Registry) AccessLost(spaceIDs []string) {
	if r == nil || len(spaceIDs) == 0 {
		return
	}
	r.mu.RLock()
	f := r.lost
	r.mu.RUnlock()
	if f != nil {
		f(spaceIDs)
	}
}

// Optional parts of a provider, found by type assertion: what only some types
// of provider have.

// Rechecker is a provider that remembers an answer about a person ("the App is
// not installed on your account") for a while; RecheckPerson drops what it remembers
// about the person, so the next read asks the platform again.
type Rechecker interface {
	RecheckPerson(ctx context.Context, userID string)
}

// Administered is a provider an administrator sets up. The values are what the
// API shows as they are (JSON).
type Administered interface {
	AdminView(ctx context.Context) (any, error)
	// AdminSave takes the body of the PUT; it answers the new view.
	AdminSave(ctx context.Context, body []byte) (any, error)
	// AdminCheck reads the configuration from the platform again.
	AdminCheck(ctx context.Context) (any, error)
	AdminDelete(ctx context.Context) error
	// AdminCounts is how many people are connected and spaces sync through it.
	AdminCounts(ctx context.Context) (connections, spaces int, err error)
}

// Readiness is whether people can be asked to connect repositories through a
// provider, from what its last check found: nothing is asked of the platform.
type Readiness struct {
	State   string   // ReadyYes, ReadyAttention or ReadyOff
	Reason  string   // why it needs attention (Reason…)
	Missing []string // the permissions that lack, with ReasonPermission
}

const (
	ReadyYes       = "ready"
	ReadyAttention = "attention" // set up, and something stands in the way
	ReadyOff       = "off"       // not set up

	ReasonPermission = "missing_permission"
	ReasonNotPublic  = "not_public" // people cannot install the App on their own account
	ReasonNoHook     = "no_webhook_secret"
	ReasonCheck      = "check_failed"
	ReasonNoFilter   = "no_filter" // the host cannot send contents on demand
)

// Readier is a provider that says whether it is ready for people's own
// repositories.
type Readier interface {
	Ready(ctx context.Context) (Readiness, error)
}

// ManifestRequest asks to make the provider's App on the platform in one click.
type ManifestRequest struct {
	Organization, Name string
}

// ManifestStart is what the browser needs to send the administrator to the
// platform: it posts Manifest (as the form field "manifest") to URL.
type ManifestStart struct {
	URL      string
	Manifest any
	// Binding is the value of the cookie that ties the attempt to this browser.
	Binding string
}

// ManifestMaker is a provider whose App can be made in one click (GitHub).
type ManifestMaker interface {
	StartManifest(ctx context.Context, userID string, req ManifestRequest) (*ManifestStart, error)
	CompleteManifest(ctx context.Context, binding, userID string, q url.Values) (redirect string, clearBinding bool)
	// RetryManifest saves an App the platform made but the server could not
	// save at the time.
	RetryManifest(ctx context.Context, userID string) (any, error)
}

// Creator makes the providers an administrator sets up at run time (GitLab and
// Gitea hosts). The body is the request's JSON; the answer is what the
// administrator sees of the new provider.
type Creator interface {
	CreateProvider(ctx context.Context, actorID string, body []byte) (Provider, any, error)
}

// GitUser is a provider that wants Git to be given a user name other than the
// default one with its token (GitLab's is "oauth2").
type GitUser interface {
	GitUsername() string
}

// GitUsernameForType is the user name Git is given with a token of a kind of
// provider, for when the provider itself is not loaded (a server that has not
// read its providers yet): GitLab and Gitea want "oauth2", GitHub
// "x-access-token". "" for a type this server does not know.
func GitUsernameForType(typ string) string {
	switch typ {
	case "gitlab", "gitea":
		return "oauth2"
	case "github":
		return "x-access-token"
	}
	return ""
}

// Connected is a provider that can say, cheaply, who a user is on the platform.
type Connected interface {
	Login(ctx context.Context, userID string) string
}

// Searcher is a provider whose lists of owners can be narrowed by a search text.
type Searcher interface {
	OwnersQ(ctx context.Context, userID, cursor, q string) ([]Owner, string, error)
}

type actorKey struct{}

// WithActor says who an administrative change is made by.
func WithActor(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, actorKey{}, userID)
}

// ActorOf is who an administrative change is made by, "" when not said.
func ActorOf(ctx context.Context) string {
	s, _ := ctx.Value(actorKey{}).(string)
	return s
}
