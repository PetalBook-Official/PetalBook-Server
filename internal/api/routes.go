package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// access is who may call a route. There is no zero value on purpose: a route
// added without saying so does not register.
type access struct {
	kind kind
	// need is what a space route asks of the caller's permissions in the space.
	need perm.Perm
	// orSelf waives need for a caller acting on themselves: when the {user} of
	// the path is the caller, being a member is enough (anyone may leave).
	orSelf bool
	// memberOnly: a space route that an administrator who is not a member of
	// the space never reaches, whatever keys they hold (its remote: pointing
	// it elsewhere is taking the space over, which is its own audited
	// endpoint, POST /api/admin/spaces/{space}/takeover).
	memberOnly bool
	// membership: the route is about the caller's own place in the space, not
	// about its content (pinning it): it is judged by the membership alone, as
	// leaving is, so it works for a space that is switched off or whose files are
	// not on the disk, opens nothing, restores nothing, and is not a visit. A
	// token is never admitted to it.
	membership bool
	// key is what a route outside spaces asks of the caller (kindKey).
	key authz.Key
	// orKeys are further keys any one of which admits the caller in place of
	// key (needsAny): the handler narrows what each one shows.
	orKeys []authz.Key
	// feature is the tenant feature the route belongs to (a boolean setting,
	// features.*): handle answers 403 feature_off before the handler when the
	// caller's tenant does not have it. alwaysOn says the route belongs to no
	// feature; one of the two is stated for every route (see on and always),
	// so a new route cannot forget to choose.
	feature  string
	also     string
	alwaysOn bool
	// device: the route takes a credential from the Authorization header and nothing
	// else (forDevices, device.go).
	device bool
	// ended: it takes a credential of the server's that has ended or is refused as well (alsoEnded, copies.go).
	ended bool
	// body: the body is read before the space is opened (bodyFirst, device.go).
	body bool
	// link: the route is open to somebody who has the space by its link only
	// (byLink; Core's docs/api.md, "A whole space by its link"). For everybody a
	// route does not say this of, there is no such space. linkNeed is what it asks
	// of them beside need.
	link     bool
	linkNeed perm.Perm
}

// byLink is the access of a space route that also lets in who has the space by its
// link only, as far as the link's permissions go. A route that changes something
// has a cost for them in linkCosts (spacelink.go).
func (a access) byLink() access {
	if a.kind != kindSpace {
		panic("api: only a route of a space is open by its link")
	}
	if a.device {
		panic("api: a device keeps a copy, which no end of a link takes back")
	}
	a.link = true
	return a
}

// byLinkTo is byLink for a route that asks more of them than of the space's people.
func (a access) byLinkTo(need perm.Perm) access {
	a = a.byLink()
	a.linkNeed = need
	return a
}

// on is the access of a route that belongs to a feature: while the caller's
// tenant does not have it, the route answers 403 feature_off. It is stated
// once: a route that asks a key whose own feature is checked with the key.
func (a access) on(feature string) access {
	if a.feature != "" || a.alwaysOn || a.kind == kindPublic || feature == "" {
		panic("api: a route belongs to one feature, and a public one to none (" + feature + ")")
	}
	a.feature = feature
	return a
}

// and adds a second feature to a route whose key has one: the route answers
// 403 feature_off while the caller's tenant lacks either (the key's is checked
// with the key, as a site-wide holder of it is not bound by it).
func (a access) and(feature string) access {
	if a.kind != kindKey || a.feature == "" || a.also != "" || !strings.HasPrefix(feature, "features.") || feature == a.feature {
		panic("api: and adds a second feature to a route whose key has one (" + feature + ")")
	}
	a.also = feature
	return a
}

// always is the access of a route that belongs to no feature: switching
// nothing off closes it (signing in, one's own account, reading what one has,
// the administration of the settings themselves).
func (a access) always() access {
	if a.feature != "" || a.alwaysOn {
		panic("api: a route belongs to one feature, or to none")
	}
	a.alwaysOn = true
	return a
}

type kind int

const (
	kindPublic kind = iota + 1
	kindSignedIn
	kindKey
	kindSpace
)

var (
	// public needs no session.
	public = access{kind: kindPublic}
	// signedIn needs a session.
	signedIn = access{kind: kindSignedIn}
)

// needs is a route outside spaces that asks for a permission key: a site key
// of the server's own things, or a tenant key, which is checked in the
// caller's own tenant (what the route shows and changes is that tenant's, see
// adminScope; a site administrator holds every tenant key in every tenant).
func needs(k authz.Key) access {
	if k.Scope() == authz.ScopeSpace {
		panic("api: a space key is asked by inSpace, not needs")
	}
	return access{kind: kindKey, key: k, feature: k.Feature()}
}

// needsAny is needs for a route that any one of the keys admits (the jobs,
// which each kind's own key lets a person follow): the handler narrows the
// answer to what the keys the caller holds show. The keys are of one scope and
// one feature, so the route's feature and capacity do not depend on which.
func needsAny(k authz.Key, more ...authz.Key) access {
	a := needs(k)
	for _, m := range more {
		if m.Scope() != k.Scope() || m.Feature() != k.Feature() {
			panic("api: the keys of needsAny are of one scope and one feature (" + m.Name() + ")")
		}
	}
	a.orKeys = more
	return a
}

// needsOneOf is needsAny for keys of different features, for a route that belongs to none: any one of the keys admits the
// caller (each with its own feature, which allow checks), and the handler narrows what each shows (the approvals).
func needsOneOf(k authz.Key, more ...authz.Key) access {
	a := needs(k)
	a.feature, a.alwaysOn, a.orKeys = "", true, more
	return a
}

// orSite adds a site key that admits the caller too, for a route a site role
// may follow (the jobs: a role that holds only site.audit.purge follows its
// purge). The key must be of no feature; the handler narrows what it shows.
func (a access) orSite(k authz.Key) access {
	if k.Scope() != authz.ScopeSite || k.Feature() != a.feature {
		panic("api: orSite takes a site key of the route's feature (" + k.Name() + ")")
	}
	a.orKeys = append(slices.Clone(a.orKeys), k)
	return a
}

// keys are every key that admits the caller to a kindKey route.
func (a access) keys() []authz.Key {
	return append([]authz.Key{a.key}, a.orKeys...)
}

// inSpaceMembers is inSpace for a member of the space only (see memberOnly).
func inSpaceMembers(need perm.Perm) access {
	a := inSpace(need)
	a.memberOnly = true
	return a
}

// inSpaceMembership is inSpace for a route about the caller's own membership
// (see membership).
func inSpaceMembership(need perm.Perm) access {
	a := inSpace(need)
	a.membership = true
	return a
}

// inSpaceOrSelf is inSpace, except that the caller may do it to themselves.
func inSpaceOrSelf(need perm.Perm) access {
	a := inSpace(need)
	a.orSelf = true
	return a
}

// inSpace is a route on the {space} of the path: the caller must hold need in it.
// Someone who may not even see the space (not a member, and not an
// administrator) is told it does not exist; a member without the permission
// is refused with 403, the space being theirs to see.
func inSpace(need perm.Perm) access {
	if need == 0 {
		panic("api: a space route must ask for a permission")
	}
	return access{kind: kindSpace, need: need}
}

// call is a request after the middleware has decided it may proceed. Handlers
// read who is asking and which space from here, and never decide either.
type call struct {
	// quotaChecked: the quota's room for the upload was judged already (withinQuota).
	quotaChecked bool
	// deleted are the pages the request deleted (localapi.Call.Deleted).
	deleted []string
	w       http.ResponseWriter
	r       *http.Request
	// p is the signed-in user; nil only on public routes, where it is also nil
	// for a visitor who is not signed in.
	p *auth.Principal
	// sp is the space of {space} on member routes.
	sp *spaces.Handle
	// sent is the body of a route that asks for it before the space (bodyFirst).
	sent *sentChange
	// ended is why the session of the request's cookie ended, on a public
	// route reached with such a cookie ("" otherwise).
	ended string
	// scope is the tenant the request acts in and the capacity it acts with
	// (scope.go); p is narrowed to it when the scope header named a tenant.
	scope actingScope
	// viewAs is set on a request made in a view as a person (viewas.go): p is
	// then the person, and this the view and the administrator's keys.
	viewAs *viewAsCall
	// self is who the request is really from: the principal of its session or
	// credential, before a scope narrowed p or a view replaced it. Its proofs
	// are what open an organisation (proofs.go).
	self *auth.Principal
	// started is the cookie value of the session this request began (a sign-in).
	started string
	// signIn is the sign-in of an app that the request is a part of (appsignin.go).
	signIn *appAttempt
	// entered is the tenant of the request's space once its gate was asked and found open.
	entered string
	// emergencyIn is the organisation the request was let into by an emergency proof ("" otherwise), and
	// emergencyTold that its administrators were told of what the request did under it (emergencyEnded).
	emergencyIn   string
	emergencyTold bool
	// emergencyOK is set for a route an emergency proof reaches (emergencyRoutes): for it, and no other, a
	// gate closed with auth.GateEmergency lets the request in.
	emergencyOK bool
	// termsFree is set for a route a person who has not agreed to changed terms may still use (termsFree).
	termsFree bool
	// due is, on a route of guestRoutes, the refusal of the session that was left out of the request for not being
	// full (nil otherwise).
	due func()
	// pageEdit is set when the page, and not their role in the space, lets the caller change it (sharededit.go).
	pageEdit *spaces.PageGrounds
	// notify: the change of a setting asked to tell the people it concerns (a new legal.version, terms.go).
	notify bool
}

func (c *call) user() store.User { return c.p.User }

// author is who a change by the caller is credited to in the space's history
// (see spaces.Manager.AuthorOf); a change made with an API token says so.
func (s *server) author(c *call) space.Author {
	a := s.spaces.AuthorOf(c.user())
	if c.p.Grant != nil {
		a.Via = space.ViaToken
	}
	a.MaxFile = s.fileLimit(c)
	return a
}

type route struct {
	method, pattern string
	access          access
	// accountsOnly routes answer 404 in single-user mode.
	accountsOnly bool
	// optionalUser makes a public route look for a session without requiring one.
	optionalUser bool
	// upload marks the one kind of route whose body is a file, not JSON: it
	// must be sent as application/octet-stream (see wrap).
	upload bool
	h      func(*server, *call)
}

// routeTable is every endpoint. The access of each is stated here and enforced
// in handle, in one place.
var routeTable = []route{
	{"GET", "/api/meta", public.always(), false, true, false, (*server).meta},
	{"GET", "/api/session", public.always(), false, true, false, (*server).getSession},
	{"GET", "/api/ping", public.always(), false, false, false, (*server).ping},

	{"POST", "/api/setup", public.always(), true, false, false, (*server).setup},
	{"POST", "/api/login", public.always(), true, false, false, (*server).login},
	{"POST", "/api/logout", public.always(), true, false, false, (*server).logout},
	{"POST", "/api/invites/check", public.always(), true, false, false, (*server).checkInvite},
	{"POST", "/api/invites/code/begin", public.always(), true, false, false, (*server).inviteCodeBegin},
	{"POST", "/api/invites/code/finish", public.always(), true, false, false, (*server).inviteCodeFinish},
	{"POST", "/api/invites/accept", public.always(), true, false, false, (*server).acceptInvite},

	{"PUT", "/api/session/tenant", signedIn.always(), true, false, false, (*server).putSessionTenant},
	{"GET", "/api/account", signedIn.always(), true, false, false, (*server).getAccount},
	{"PATCH", "/api/account", signedIn.always(), true, false, false, (*server).patchAccount},
	{"POST", "/api/account/password", signedIn.always(), true, false, false, (*server).changePassword},
	{"PUT", "/api/account/avatar", signedIn.always(), true, false, false, (*server).putAccountAvatar},
	{"DELETE", "/api/account/avatar", signedIn.always(), true, false, false, (*server).deleteAccountAvatar},
	{"GET", "/api/avatars/users/{id}", signedIn.always(), true, false, false, (*server).getUserAvatar},
	{"GET", "/api/avatars/tenants/{id}", signedIn.always(), true, false, false, (*server).getTenantLogo},
	{"GET", "/api/avatars/spaces/{id}", signedIn.always(), false, false, false, (*server).getSpaceAvatar},
	{"GET", "/api/account/usage", signedIn.always(), true, false, false, (*server).accountUsage},
	{"GET", "/api/account/storage/spaces", signedIn.always(), true, false, false, (*server).accountOwnSpaces},
	{"POST", "/api/account/storage/moves", signedIn.always(), true, false, false, (*server).startOwnMoves},
	{"GET", "/api/account/storage/moves", signedIn.always(), true, false, false, (*server).ownMoves},
	{"DELETE", "/api/account/storage/moves/{space}", signedIn.always(), true, false, false, (*server).cancelOwnMove},
	{"GET", "/api/account/usage/spaces", signedIn.always(), true, false, false, (*server).accountUsageSpaces},
	// The person's own sign-ins (their devices).
	{"GET", "/api/account/sessions", signedIn.always(), true, false, false, (*server).mySessions},
	{"DELETE", "/api/account/sessions", signedIn.always(), true, false, false, (*server).endMyOtherSessions},
	{"DELETE", "/api/account/sessions/{id}", signedIn.always(), true, false, false, (*server).endMySession},
	{"GET", "/api/account/tokens", signedIn.always(), true, false, false, (*server).listMyTokens},
	{"POST", "/api/account/tokens", signedIn.on(settings.TokensAccess), true, false, false, (*server).createToken},
	{"DELETE", "/api/account/tokens/{id}", signedIn.always(), true, false, false, (*server).revokeMyToken},
	{"GET", "/api/account/grants", signedIn.always(), true, false, false, (*server).listMyGrants},
	{"DELETE", "/api/account/grants", signedIn.always(), true, false, false, (*server).endMyGrants},
	{"PATCH", "/api/account/grants/{id}", signedIn.always(), true, false, false, (*server).patchMyGrant},
	{"DELETE", "/api/account/grants/{id}", signedIn.always(), true, false, false, (*server).revokeMyGrant},
	// Whom the person blocked, and the spaces they are invited to.
	{"GET", "/api/account/blocks", signedIn.always(), true, false, false, (*server).listBlocks},
	{"POST", "/api/account/blocks", signedIn.always(), true, false, false, (*server).blockByText},
	{"PUT", "/api/account/blocks/{user}", signedIn.always(), true, false, false, (*server).putBlock},
	{"DELETE", "/api/account/blocks/{user}", signedIn.always(), true, false, false, (*server).deleteBlock},
	{"GET", "/api/account/space-invites", signedIn.always(), true, false, false, (*server).mySpaceInvites},
	{"POST", "/api/account/space-invites/{space}", signedIn.always(), true, false, false, (*server).acceptSpaceInvite},
	{"DELETE", "/api/account/space-invites/{space}", signedIn.always(), true, false, false, (*server).declineSpaceInvite},
	{"POST", "/api/account/invites/accept", signedIn.always(), true, false, false, (*server).acceptInviteAsAccount},
	{"GET", "/api/account/joinable", signedIn.always(), true, false, false, (*server).joinable},
	{"POST", "/api/join-requests", signedIn.always(), true, false, false, (*server).requestJoin},
	{"POST", "/api/tenants", signedIn.always(), true, false, false, (*server).createOrganisation},
	{"POST", "/api/account/terms", signedIn.always(), true, false, false, (*server).acceptTerms},
	{"DELETE", "/api/account/join-requests/{id}", signedIn.always(), true, false, false, (*server).withdrawJoin},
	{"GET", "/api/account/tenants/{tenant}/leave", signedIn.always(), true, false, false, (*server).leavePlan},
	{"DELETE", "/api/account/tenants/{tenant}", signedIn.always(), true, false, false, (*server).leaveTenant},
	// The grant is bound to an organisation the person chooses; the handlers say of each what may be approved there, and refuse with feature_off when third-party apps can be on for nobody.
	{"GET", "/api/oauth/consent", signedIn.always(), true, false, false, (*server).oauthConsentInfo},
	{"POST", "/api/oauth/consent", signedIn.always(), true, false, false, (*server).oauthConsentDecide},

	{"GET", "/api/groups", signedIn.always(), true, false, false, (*server).findGroups},
	// A group's own administrators (key group.members.manage on the group, asked in the handlers).
	{"GET", "/api/groups/{group}", signedIn.always(), true, false, false, (*server).groupAdminGet},
	{"GET", "/api/groups/{group}/members", signedIn.always(), true, false, false, (*server).groupAdminMembers},
	{"POST", "/api/groups/{group}/members", signedIn.always(), true, false, false, (*server).groupAdminAddMembers},
	{"PATCH", "/api/groups/{group}/members/{user}", signedIn.always(), true, false, false, (*server).groupAdminPatchMember},
	{"DELETE", "/api/groups/{group}/members/{user}", signedIn.always(), true, false, false, (*server).groupAdminRemoveMember},
	{"GET", "/api/groups/{group}/spaces", signedIn.always(), true, false, false, (*server).groupAdminSpaces},
	{"GET", "/api/people", signedIn.always(), true, false, false, (*server).findPeople},
	{"GET", "/api/settings", signedIn.always(), true, false, false, (*server).mySettings},

	{"GET", "/api/users", needs(authz.TenantUsersRead).always(), true, false, false, (*server).listUsers},
	{"GET", "/api/users/{id}", needs(authz.TenantUsersRead).always(), true, false, false, (*server).getUser},
	{"POST", "/api/admin/users", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminCreateUser},
	{"PATCH", "/api/users/{id}", needs(authz.TenantUsersManage).always(), true, false, false, (*server).patchUser},
	{"POST", "/api/users/{id}/password", needs(authz.TenantUsersManage).always(), true, false, false, (*server).setTemporaryPassword},
	{"GET", "/api/users/{id}/memberships", needs(authz.TenantUsersRead).always(), true, false, false, (*server).userMemberships},
	// The sessions and connected accounts of a person are for administrators of the whole server (a tenant's administrator is answered 404).
	{"GET", "/api/users/{id}/sessions", needs(authz.TenantUsersRead).always(), true, false, false, (*server).userSessions},
	{"DELETE", "/api/users/{id}/sessions", needs(authz.TenantUsersManage).always(), true, false, false, (*server).endUserSessions},
	{"DELETE", "/api/users/{id}/sessions/{session}", needs(authz.TenantUsersManage).always(), true, false, false, (*server).endUserSession},
	{"DELETE", "/api/users/{id}", needs(authz.TenantUsersDelete).always(), true, false, false, (*server).adminDeleteUser},
	{"POST", "/api/invites", needs(authz.TenantInvitesManage).always(), true, false, false, (*server).createInvite},
	{"POST", "/api/admin/members/batch", needs(authz.TenantInvitesManage).always(), true, false, false, (*server).adminAddMembersBatch},
	// An organisation's administrators manage memberships (role, state, removal), never accounts.
	{"GET", "/api/admin/tenants/{tenant}/members", needs(authz.TenantUsersRead).always(), true, false, false, (*server).adminListMembers},
	{"PATCH", "/api/admin/tenants/{tenant}/members/{id}", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminPatchMember},
	{"DELETE", "/api/admin/tenants/{tenant}/members/{id}", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminRemoveMember},
	// The flag of an emergency account is a property of the membership, set by the organisation's administrators.
	{"PUT", "/api/admin/tenants/{tenant}/members/{id}/emergency", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminSetEmergency},
	{"GET", "/api/admin/tenants/{tenant}/members/{id}/removal", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminRemovalPlan},
	{"GET", "/api/invites", needs(authz.TenantInvitesManage).always(), true, false, false, (*server).listInvites},
	{"DELETE", "/api/invites/{id}", needs(authz.TenantInvitesManage).always(), true, false, false, (*server).deleteInvite},

	{"GET", "/api/admin/usage", needs(authz.TenantUsageRead).always(), true, false, false, (*server).adminUsage},
	{"GET", "/api/admin/spaces", needs(authz.TenantSpacesRead).always(), true, false, false, (*server).adminListSpaces},
	{"GET", "/api/admin/spaces/{space}", needs(authz.TenantSpacesRead).always(), true, false, false, (*server).adminGetSpace},
	{"POST", "/api/admin/spaces/{space}/size", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminResizeSpace},
	{"PUT", "/api/admin/spaces/{space}/storage", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminPutSpaceStorage},
	{"POST", "/api/admin/spaces/{space}/evict", needs(authz.SiteStorageManage).always(), true, false, false, (*server).adminEvictSpace},
	// Archiving and restoring a space (3.5): a tenant's administrators reach their tenant's spaces
	// (tenant.spaces.manage, as the pin and the exemption of a space), a site administrator any.
	{"POST", "/api/admin/spaces/{space}/archive", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminArchiveSpace},
	{"POST", "/api/admin/spaces/{space}/restore", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminRestoreSpace},
	// The server's own pressure (budget, used, band, the disk): site administrators only.
	{"GET", "/api/admin/storage/pressure", needs(authz.SiteStorageManage).always(), true, false, false, (*server).adminStoragePressure},
	{"GET", "/api/admin/storage", needs(authz.TenantStorageRead).always(), true, false, false, (*server).adminGetStorage},
	{"PUT", "/api/admin/storage/rules", needs(authz.SiteStorageManage).always(), true, false, false, (*server).adminPutStorageRules},
	{"PUT", "/api/admin/storage/extension", needs(authz.SiteStorageManage).always(), true, false, false, (*server).adminPutStorageExtension},
	{"GET", "/api/admin/storage/organizations", needs(authz.SiteStorageManage).always(), true, false, false, (*server).adminListStorageOrganizations},
	{"GET", "/api/admin/storage/people", needs(authz.TenantStorageRead).always(), true, false, false, (*server).adminListPeople},
	{"GET", "/api/admin/storage/people/{user}", needs(authz.TenantStorageRead).always(), true, false, false, (*server).adminGetPerson},
	{"POST", "/api/admin/spaces/{space}/transfer", needs(authz.TenantSpacesTakeover).always(), true, false, false, (*server).adminTransferSpace},
	{"POST", "/api/admin/spaces/{space}/takeover", needs(authz.TenantSpacesTakeover).always(), true, false, false, (*server).adminTakeOverSpace},
	{"GET", "/api/admin/publishing/traffic", needs(authz.TenantSpacesRead).always(), true, false, false, (*server).adminPublishingTraffic},
	{"GET", "/api/admin/publishing/traffic/{space}", needs(authz.TenantSpacesRead).always(), true, false, false, (*server).adminSpaceTraffic},
	// Use by platform and version: the site's, never an organisation's console.
	{"GET", "/api/admin/usage/clients", needs(authz.SiteStatusRead).always(), true, false, false, (*server).adminClientUsage},
	{"GET", "/api/admin/usage/versions", needs(authz.SiteStatusRead).always(), true, false, false, (*server).adminVersionUsage},
	{"POST", "/api/admin/spaces/{space}/publishing/takedown", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminTakedown},
	{"DELETE", "/api/admin/spaces/{space}/publishing/takedown", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminLiftTakedown},
	{"POST", "/api/admin/spaces/{space}/disable", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminDisableSpace},
	{"POST", "/api/admin/spaces/{space}/enable", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminEnableSpace},
	{"DELETE", "/api/admin/spaces/{space}", needs(authz.TenantSpacesDelete).always(), true, false, false, (*server).adminDeleteSpace},
	{"GET", "/api/admin/spaces/{space}/deletion", needs(authz.TenantSpacesDelete).always(), true, false, false, (*server).adminSpaceDeletion},
	{"POST", "/api/admin/users/{id}/view-as", needs(authz.TenantUsersViewAs), true, false, false, (*server).adminStartViewAs},
	{"GET", "/api/admin/users/{id}/view-as", needs(authz.TenantUsersViewAs), true, false, false, (*server).adminViewAsState},
	{"DELETE", "/api/admin/users/{id}/view-as", needs(authz.TenantUsersViewAs), true, false, false, (*server).adminEndViewAs},
	// The safeguards of views and exports (5.14, part 4): either key admits, and the handlers ask the key of the
	// request's kind in the organisation it belongs to.
	{"GET", "/api/admin/approvals", needsOneOf(authz.TenantUsersViewAs, authz.TenantDataExport), true, false, false, (*server).listApprovals},
	{"GET", "/api/admin/approvals/{id}", needsOneOf(authz.TenantUsersViewAs, authz.TenantDataExport), true, false, false, (*server).getApproval},
	{"POST", "/api/admin/approvals/{id}", needsOneOf(authz.TenantUsersViewAs, authz.TenantDataExport), true, false, false, (*server).decideApproval},
	{"GET", "/api/me/view-requests", signedIn.always(), true, false, false, (*server).listViewRequests},
	{"POST", "/api/me/view-requests/{id}", signedIn.always(), true, false, false, (*server).answerViewRequest},
	{"POST", "/api/admin/spaces/{space}/view", needs(authz.TenantDataView), true, false, false, (*server).adminOpenView},
	{"DELETE", "/api/admin/spaces/{space}/view", needs(authz.TenantDataView), true, false, false, (*server).adminEndView},
	{"GET", "/api/admin/recycle", needs(authz.TenantRecycleRead).always(), true, false, false, (*server).adminListRecycle},
	{"POST", "/api/admin/recycle/{item}/restore", needs(authz.TenantRecycleRestore).always(), true, false, false, (*server).adminRestoreItem},
	{"DELETE", "/api/admin/recycle/{item}", needs(authz.SiteRecyclePurge).always(), true, false, false, (*server).adminPurgeItem},
	{"POST", "/api/admin/confirm", needs(authz.TenantBulkRun).always(), true, false, false, (*server).adminConfirm},
	{"POST", "/api/admin/bulk", needs(authz.TenantBulkRun).always(), true, false, false, (*server).adminBulk},
	// The jobs: each kind's key lets a person follow that kind (jobKeyOf).
	{"GET", "/api/admin/jobs", needsAny(authz.TenantBulkRun, authz.TenantDataExport, authz.TenantRecycleRead).orSite(authz.SiteAuditPurge).always(), true, false, false, (*server).adminListJobs},
	{"GET", "/api/admin/jobs/{id}", needsAny(authz.TenantBulkRun, authz.TenantDataExport, authz.TenantRecycleRead).orSite(authz.SiteAuditPurge).always(), true, false, false, (*server).adminGetJob},
	{"GET", "/api/admin/users/{user}/deletion", needs(authz.TenantUsersDelete).always(), true, false, false, (*server).adminUserDeletion},
	{"POST", "/api/admin/exports", needs(authz.TenantDataExport).always(), true, false, false, (*server).adminCreateExport},
	{"GET", "/api/admin/exports", needs(authz.TenantDataExport).always(), true, false, false, (*server).adminListExports},
	{"DELETE", "/api/admin/exports/{id}", needs(authz.TenantDataExport).always(), true, false, false, (*server).adminDeleteExport},
	{"GET", "/api/admin/exports/{id}/download", needs(authz.TenantDataExport).always(), true, false, false, (*server).adminDownloadExport},
	{"GET", "/api/admin/daily", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminGetDaily},
	{"GET", "/api/admin/daily/lines", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminGetDailyLines},
	{"POST", "/api/admin/daily/lines/preview", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminPreviewDailyLines},
	{"PUT", "/api/admin/daily/lines", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminPutDailyLines},
	{"DELETE", "/api/admin/daily/lines", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminDeleteDailyLines},
	{"PUT", "/api/admin/daily/apis/{id}", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminPutDailyAPI},
	{"DELETE", "/api/admin/daily/apis/{id}", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminDeleteDailyAPI},
	{"PUT", "/api/admin/daily/providers/{id}", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminPutDailyProvider},
	{"POST", "/api/admin/daily/try", needs(authz.SiteDailyManage).always(), true, false, false, (*server).adminTryDailyAPI},
	{"GET", "/api/admin/status", needs(authz.SiteStatusRead).always(), true, false, false, (*server).adminStatus},
	{"GET", "/api/admin/status/work", needs(authz.SiteStatusRead).always(), true, false, false, (*server).adminStatusWork},
	// The administration's home: one answer shaped by the keys the caller holds (dashboard.go). Any tenant key
	// of a list it summarises admits; each block asks its own. A site key admits no one: the site's blocks are
	// shown only in the site's scope, which is a site administrator's (who holds the tenant keys too), so a
	// person whose role holds only site keys would get an empty home, and is refused instead. A person who
	// holds only a key bound to a feature (the audit, the domains) is refused too. The console offers the home
	// to exactly these keys (web adminNav.tsx, HOME_KEYS).
	{"GET", "/api/admin/dashboard", needsAny(authz.TenantSettingsRead, authz.TenantUsersRead, authz.TenantUsersManage, authz.TenantSpacesRead, authz.TenantStorageRead,
		authz.TenantUsageRead, authz.TenantTokensRead, authz.TenantBulkRun, authz.TenantDataExport, authz.TenantRecycleRead).always(), true, false, false, (*server).adminDashboard},
	{"GET", "/api/admin/groups", needs(authz.TenantGroupsRead).always(), true, false, false, (*server).adminListGroups},
	{"POST", "/api/admin/groups", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminCreateGroup},
	{"GET", "/api/admin/groups/{group}", needs(authz.TenantGroupsRead).always(), true, false, false, (*server).adminGetGroup},
	{"PATCH", "/api/admin/groups/{group}", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminPatchGroup},
	{"DELETE", "/api/admin/groups/{group}", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminDeleteGroup},
	{"GET", "/api/admin/groups/{group}/members", needs(authz.TenantGroupsRead).always(), true, false, false, (*server).adminGroupMembers},
	{"POST", "/api/admin/groups/{group}/members", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminAddGroupMembers},
	{"POST", "/api/admin/groups/{group}/members/batch", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminAddGroupMembersBatch},
	{"PATCH", "/api/admin/groups/{group}/members/{user}", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminPatchGroupMember},
	{"DELETE", "/api/admin/groups/{group}/members/{user}", needs(authz.TenantGroupsManage).always(), true, false, false, (*server).adminRemoveGroupMember},
	{"GET", "/api/admin/groups/{group}/spaces", needs(authz.TenantGroupsRead).always(), true, false, false, (*server).adminGroupSpaces},
	{"GET", "/api/admin/audit", needs(authz.TenantAuditRead), true, false, false, (*server).adminAudit},
	{"GET", "/api/admin/guests", needs(authz.TenantAuditRead), true, false, false, (*server).adminGuestLog},
	{"GET", "/api/admin/guests/held", needs(authz.SiteStorageManage).always(), true, false, false, (*server).adminHeldGuests},
	{"DELETE", "/api/admin/guests/held", needs(authz.SiteRecyclePurge).always(), true, false, false, (*server).adminDeleteHeldGuests},
	{"GET", "/api/admin/audit/kinds", needs(authz.TenantAuditRead), true, false, false, (*server).adminAuditKinds},
	{"GET", "/api/admin/audit/download", needs(authz.TenantAuditRead).and(settings.FeatureAuditDownload), true, false, false, (*server).adminAuditDownload},
	{"POST", "/api/admin/audit/purge", needs(authz.SiteAuditPurge).always(), true, false, false, (*server).adminAuditPurge},
	{"POST", "/api/admin/audit/{id}/ip-details", needs(authz.TenantAuditRead), true, false, false, (*server).adminIPDetails},
	{"GET", "/api/admin/ip-places", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminIPPlaces},
	{"PUT", "/api/admin/ip-places", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminPutIPPlaces},
	{"POST", "/api/admin/ip-places/test", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminTestIPPlaces},
	{"POST", "/api/admin/ip-places/update", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminUpdateIPPlaces},
	{"GET", "/api/admin/scopes", signedIn.always(), true, false, false, (*server).adminScopes},
	{"GET", "/api/admin/tenants", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminListTenants},
	{"POST", "/api/admin/tenants", needs(authz.SiteTenantsManage).on(settings.FeatureTenancy), true, false, false, (*server).adminCreateTenant},
	{"GET", "/api/admin/tenants/{tenant}", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminGetTenant},
	{"GET", "/api/admin/tenants/{tenant}/usage/export", needs(authz.TenantUsageRead).always(), true, false, false, (*server).adminUsageExport},
	{"GET", "/api/admin/tenants/{tenant}/overview", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminTenantOverview},
	{"PATCH", "/api/admin/tenants/{tenant}", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminPatchTenant},
	{"DELETE", "/api/admin/tenants/{tenant}", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminDeleteTenant},
	{"PUT", "/api/admin/tenants/{tenant}/logo", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).putTenantLogo},
	{"DELETE", "/api/admin/tenants/{tenant}/logo", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).deleteTenantLogo},
	{"PUT", "/api/admin/tenants/{tenant}/plan", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminPutTenantPlan},
	{"GET", "/api/admin/plans", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminListPlans},
	{"POST", "/api/admin/plans", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminCreatePlan},
	{"GET", "/api/admin/plans/{slug}", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminGetPlan},
	{"PATCH", "/api/admin/plans/{slug}", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminPatchPlan},
	{"DELETE", "/api/admin/plans/{slug}", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminDeletePlan},
	{"GET", "/api/admin/tenants/{tenant}/settings", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminGetTenantSettings},
	{"PUT", "/api/admin/tenants/{tenant}/settings/{key}", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminPutTenantSetting},
	{"GET", "/api/admin/settings", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminGetSettings},
	{"PUT", "/api/admin/settings/{key}", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminPutSetting},
	{"GET", "/api/admin/links", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminGetLinks},
	{"PUT", "/api/admin/links", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminPutLinks},
	{"GET", "/api/admin/moderation/words", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminGetWords},
	{"PATCH", "/api/admin/moderation/words", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminPatchWords},
	{"GET", "/api/admin/tenants/{tenant}/moderation/words", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminGetTenantWords},
	{"PATCH", "/api/admin/tenants/{tenant}/moderation/words", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminPatchTenantWords},
	{"GET", "/api/admin/secrets", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminListSecrets},
	{"PUT", "/api/admin/secrets/{name}", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminPutSecret},
	{"DELETE", "/api/admin/secrets/{name}", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminDeleteSecret},
	// The tenant's email domains (3.6 d2): its administrators', and the site's.
	{"GET", "/api/admin/tenants/{tenant}/domains", needs(authz.TenantDomainsManage), true, false, false, (*server).adminListDomains},
	{"POST", "/api/admin/tenants/{tenant}/domains", needs(authz.TenantDomainsManage), true, false, false, (*server).adminClaimDomain},
	{"POST", "/api/admin/tenants/{tenant}/domains/{domain}/verify", needs(authz.TenantDomainsManage), true, false, false, (*server).adminVerifyDomain},
	{"POST", "/api/admin/tenants/{tenant}/domains/{domain}/code", needs(authz.TenantDomainsManage), true, false, false, (*server).adminDomainCode},
	{"PATCH", "/api/admin/tenants/{tenant}/domains/{domain}", needs(authz.TenantDomainsManage), true, false, false, (*server).adminPatchDomain},
	{"DELETE", "/api/admin/tenants/{tenant}/domains/{domain}", needs(authz.TenantDomainsManage), true, false, false, (*server).adminDeleteDomain},
	{"GET", "/api/admin/domains", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminSiteDomains},
	{"POST", "/api/admin/domains/{domain}/assign", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminAssignDomain},
	// Requests to join a tenant by email domain (3.6 d5): its administrators list, approve and deny them.
	{"GET", "/api/admin/terms", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminTerms},
	{"GET", "/api/admin/tenants/{tenant}/join-requests", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminListJoinRequests},
	{"POST", "/api/admin/tenants/{tenant}/join-requests/{id}/approve", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminApproveJoinRequest},
	{"POST", "/api/admin/tenants/{tenant}/join-requests/{id}/deny", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminDenyJoinRequest},
	{"GET", "/api/admin/tenants/{tenant}/secrets", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminListTenantSecrets},
	{"PUT", "/api/admin/tenants/{tenant}/secrets/{name}", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminPutTenantSecret},
	{"DELETE", "/api/admin/tenants/{tenant}/secrets/{name}", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminDeleteTenantSecret},
	{"GET", "/api/admin/tokens", needs(authz.TenantTokensRead).always(), true, false, false, (*server).adminListTokens},
	{"DELETE", "/api/admin/tokens/{id}", needs(authz.TenantTokensRevoke).always(), true, false, false, (*server).adminRevokeToken},
	{"GET", "/api/admin/grants", needs(authz.TenantTokensRead).always(), true, false, false, (*server).adminListGrants},
	{"GET", "/api/admin/third-party/apps", needs(authz.TenantTokensRead).always(), true, false, false, (*server).adminListApps},
	{"POST", "/api/admin/third-party/disconnect", needs(authz.TenantTokensRevoke).always(), true, false, false, (*server).adminDisconnect},
	{"GET", "/api/admin/third-party/policy", needs(authz.TenantTokensRead).always(), true, false, false, (*server).adminThirdPartyPolicy},
	{"POST", "/api/admin/tokens/revoke", needs(authz.TenantTokensRevoke).always(), true, false, false, (*server).adminRevokeTokens},
	{"GET", "/api/admin/permissions", needs(authz.TenantPermissionsRead).always(), true, false, false, (*server).adminPermissions},
	{"DELETE", "/api/admin/grants/{id}", needs(authz.TenantTokensRevoke).always(), true, false, false, (*server).adminRevokeGrant},

	{"GET", "/api/spaces", signedIn.always(), false, false, false, shared((*localapi.Handlers).ListSpaces)},
	{"GET", "/api/search", signedIn.always(), false, false, false, (*server).searchEverywhere},
	// A space open to its organisation (sharing.go; Core's docs/api.md, "Sharing").
	{"GET", "/api/spaces/open", signedIn.always(), true, false, false, (*server).listOpenSpaces},
	{"GET", "/api/spaces/{space}", inSpace(perm.Read).byLink().always(), true, false, false, (*server).getSpace},
	// Third-party apps in a space, for those who manage it.
	{"GET", "/api/spaces/{space}/third-party", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).getSpaceThirdParty},
	{"PUT", "/api/spaces/{space}/third-party/access", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).putSpaceThirdParty},
	{"GET", "/api/spaces/{space}/third-party/grants", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).listSpaceGrants},
	{"DELETE", "/api/spaces/{space}/third-party/grants", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).removeSpaceFromGrants},
	{"DELETE", "/api/spaces/{space}/third-party/grants/{id}", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).removeSpaceFromGrant},
	{"GET", "/api/spaces/{space}/sharing", inSpace(perm.Read).always(), true, false, false, (*server).getSharing},
	{"PUT", "/api/spaces/{space}/sharing", inSpace(perm.Members).always(), true, false, false, (*server).putSharing},
	{"PATCH", "/api/spaces/{space}/sharing/link", inSpace(perm.Manage).always(), true, false, false, (*server).patchPageLink},
	{"POST", "/api/spaces/{space}/sharing/link/renew", inSpace(perm.Manage).always(), true, false, false, (*server).renewPageLink},
	{"GET", "/api/spaces/{space}/sharing/opened", inSpace(perm.Manage).always(), true, false, false, (*server).listPageOpened},
	{"PUT", "/api/spaces/{space}/sharing/blocked/{user}", inSpace(perm.Manage).always(), true, false, false, (*server).blockPageOpener},
	{"DELETE", "/api/spaces/{space}/sharing/blocked/{user}", inSpace(perm.Manage).always(), true, false, false, (*server).unblockPageOpener},
	// One page open to more than its space, and its link (pagesharing.go; "Sharing one page, and links"). The
	// steps by a link and the link itself need manage, which the change of the page's sharing checks itself.
	{"GET", "/api/spaces/{space}/pages/{id}/sharing", inSpace(perm.Read).always(), true, false, false, (*server).getPageSharing},
	{"PUT", "/api/spaces/{space}/pages/{id}/sharing", inSpace(perm.Members).always(), true, false, false, (*server).putPageSharing},
	{"PATCH", "/api/spaces/{space}/pages/{id}/sharing/link", inSpace(perm.Manage).always(), true, false, false, (*server).patchPageLink},
	{"POST", "/api/spaces/{space}/pages/{id}/sharing/link/renew", inSpace(perm.Manage).always(), true, false, false, (*server).renewPageLink},
	{"GET", "/api/spaces/{space}/pages/{id}/sharing/opened", inSpace(perm.Manage).always(), true, false, false, (*server).listPageOpened},
	// What people without an account wrote into a page, or typed and could not be written (guests.go).
	{"GET", "/api/spaces/{space}/guests", inSpace(perm.Write).always(), true, false, false, (*server).getSpaceGuests},
	{"GET", "/api/spaces/{space}/pages/{id}/guests", inSpace(perm.Write).always(), true, false, false, (*server).getPageGuests},
	{"POST", "/api/spaces/{space}/pages/{id}/guests/checked", inSpace(perm.Write).always(), true, false, false, (*server).checkPageGuests},
	{"POST", "/api/spaces/{space}/pages/{id}/guests/more", inSpace(perm.Write).always(), true, false, false, (*server).allowMoreGuests},
	{"DELETE", "/api/spaces/{space}/pages/{id}/guests/held/{guest}", inSpace(perm.Write).always(), true, false, false, (*server).deleteHeldGuestText},
	// People by name, and the addresses that were invited (pagepeople.go).
	{"GET", "/api/spaces/{space}/pages/{id}/sharing/find", inSpace(perm.Members).always(), true, false, false, (*server).findPagePeople},
	{"POST", "/api/spaces/{space}/pages/{id}/sharing/people", inSpace(perm.Members).always(), true, false, false, (*server).addPagePeople},
	{"PATCH", "/api/spaces/{space}/pages/{id}/sharing/people/{user}", inSpace(perm.Members).always(), true, false, false, (*server).patchPagePerson},
	{"DELETE", "/api/spaces/{space}/pages/{id}/sharing/people/{user}", inSpace(perm.Members).always(), true, false, false, (*server).deletePagePerson},
	{"PATCH", "/api/spaces/{space}/pages/{id}/sharing/invited/{invitation}", inSpace(perm.Members).always(), true, false, false, (*server).patchPageInvite},
	{"DELETE", "/api/spaces/{space}/pages/{id}/sharing/invited/{invitation}", inSpace(perm.Members).always(), true, false, false, (*server).deletePageInvite},
	{"POST", "/api/spaces/{space}/pages/{id}/sharing/invited/{invitation}/resend", inSpace(perm.Members).always(), true, false, false, (*server).resendPageInvite},
	{"PUT", "/api/spaces/{space}/pages/{id}/sharing/blocked/{user}", inSpace(perm.Manage).always(), true, false, false, (*server).blockPageOpener},
	{"DELETE", "/api/spaces/{space}/pages/{id}/sharing/blocked/{user}", inSpace(perm.Manage).always(), true, false, false, (*server).unblockPageOpener},
	// The page as those read it who have it and not the space (sharedpage.go): the only content of a space that is
	// given outside it. A new route here goes into guestRoutes or needs a session, and into the table of its test.
	{"POST", "/api/links/{link}/open", public.always(), true, true, false, (*server).openPageLink},
	{"GET", "/api/shared", signedIn.always(), true, false, false, (*server).listShared},
	{"GET", "/api/shared/{space}/{id}", public.always(), true, true, false, (*server).getSharedPage},
	{"GET", "/api/shared/{space}/{id}/state", public.always(), true, true, false, (*server).getSharedPageState},
	{"GET", "/api/shared/{space}/{id}/files/{path...}", public.always(), true, true, false, (*server).getSharedFile},
	// Changing it (sharededit.go): asked again by each what the page lets them do.
	{"PUT", "/api/shared/{space}/{id}", public.always(), true, true, false, (*server).putSharedPage},
	{"PUT", "/api/shared/{space}/{id}/draft", public.always(), true, true, false, (*server).putSharedDraft},
	{"DELETE", "/api/shared/{space}/{id}/draft", public.always(), true, true, false, (*server).deleteSharedDraft},
	{"POST", "/api/shared/{space}/{id}/commit", public.always(), true, true, false, (*server).commitSharedDraft},
	{"PUT", "/api/shared/{space}/{id}/lock", public.always(), true, true, false, (*server).lockSharedPage},
	{"POST", "/api/shared/{space}/{id}/assets", public.always(), true, true, true, (*server).postSharedAsset},
	{"POST", "/api/shared/{space}/{id}/guest", public.always(), true, true, false, (*server).enterAsGuest},
	{"POST", "/api/shared/{space}/{id}/accept", signedIn.always(), true, false, false, (*server).acceptPageInvite},
	{"DELETE", "/api/shared/{space}/{id}/accept", signedIn.always(), true, false, false, (*server).declinePageInvite},
	{"DELETE", "/api/shared/{space}/me", signedIn.always(), true, false, false, (*server).leaveSharedSpace},
	{"DELETE", "/api/shared/{space}/{id}/me", signedIn.always(), true, false, false, (*server).leaveSharedPage},
	{"PUT", "/api/spaces/{space}/added", inSpaceMembership(perm.Read).byLink().always(), true, false, false, (*server).addToList},
	{"DELETE", "/api/spaces/{space}/added", inSpaceMembership(perm.Read).byLink().always(), true, false, false, (*server).removeFromList},
	{"POST", "/api/spaces", needs(authz.TenantSpacesCreate).always(), true, false, false, unlessCritical("create_space", (*server).createSpace)},
	{"PATCH", "/api/spaces/{space}", inSpace(perm.Manage).always(), true, false, false, (*server).renameSpace},
	{"PUT", "/api/spaces/{space}/pin", inSpaceMembership(perm.Read).byLink().always(), false, false, false, (*server).pinSpace},
	{"DELETE", "/api/spaces/{space}/pin", inSpaceMembership(perm.Read).byLink().always(), false, false, false, (*server).unpinSpace},
	{"PUT", "/api/spaces/{space}/icon", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutSpaceIcon)},
	{"DELETE", "/api/spaces/{space}/icon", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).DeleteSpaceIcon)},

	{"GET", "/api/spaces/{space}/pages", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).ListPages)},
	{"GET", "/api/spaces/{space}/pages/groups", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetGroups)},
	{"GET", "/api/spaces/{space}/views", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetViews)},
	{"PUT", "/api/spaces/{space}/views", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).PutViews)},
	{"POST", "/api/spaces/{space}/pages", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).CreatePage)},
	{"GET", "/api/spaces/{space}/pages/{id}", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetPage)},
	{"PUT", "/api/spaces/{space}/pages/{id}", inSpace(perm.Write).byLink().always(), false, false, false, pageEditing(shared((*localapi.Handlers).SavePage))},
	{"DELETE", "/api/spaces/{space}/pages/{id}", inSpace(perm.Write).byLink().always(), false, false, false, freesRoom(shared((*localapi.Handlers).DeletePage))},
	{"PUT", "/api/spaces/{space}/pages/{id}/draft", inSpace(perm.Write).byLink().always(), false, false, false, pageEditing(shared((*localapi.Handlers).PutDraft))},
	{"DELETE", "/api/spaces/{space}/pages/{id}/draft", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).DeleteDraft)},
	{"POST", "/api/spaces/{space}/pages/{id}/commit", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).CommitDraft)},
	{"PATCH", "/api/spaces/{space}/pages/{id}/props", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).PatchProps)},
	{"GET", "/api/spaces/{space}/pages/{id}/backlinks", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetBacklinks)},
	{"GET", "/api/spaces/{space}/pages/{id}/links", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetLinks)},
	{"GET", "/api/spaces/{space}/pages/{id}/headings", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetHeadings)},
	{"POST", "/api/spaces/{space}/pages/{id}/move", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).MovePage)},
	{"GET", "/api/spaces/{space}/tree", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetTree)},
	{"GET", "/api/spaces/{space}/tenant", inSpace(perm.Read).always(), false, false, false, (*server).getSpaceTenant},
	{"POST", "/api/spaces/{space}/folders", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).CreateFolder)},
	{"POST", "/api/spaces/{space}/folders/move", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).MoveFolder)},
	{"DELETE", "/api/spaces/{space}/folders", inSpace(perm.Write).byLink().always(), false, false, false, freesRoom(shared((*localapi.Handlers).DeleteFolder))},
	{"POST", "/api/spaces/{space}/folders/pins", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).PinPage)},
	{"PUT", "/api/spaces/{space}/folders/pins", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).PutPins)},
	{"POST", "/api/spaces/{space}/pages/batch", inSpace(perm.Write).byLink().always(), false, false, false, freesRoom(shared((*localapi.Handlers).BatchPages))},
	{"GET", "/api/spaces/{space}/tags", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetTags)},
	{"PUT", "/api/spaces/{space}/tags/{tag}", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).PutTag)},
	{"POST", "/api/spaces/{space}/tags/rename", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).RenameTag)},
	{"DELETE", "/api/spaces/{space}/tags", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).DeleteTag)},
	{"GET", "/api/spaces/{space}/types", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetTypes)},
	{"PUT", "/api/spaces/{space}/types/{name}", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutType)},
	{"DELETE", "/api/spaces/{space}/types/{name}", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).DeleteType)},
	{"GET", "/api/spaces/{space}/appearance", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetAppearance)},
	{"PUT", "/api/spaces/{space}/folders/style", inSpace(perm.Write).byLink().always(), false, false, false, shared((*localapi.Handlers).PutFolderStyle)},
	{"GET", "/api/spaces/{space}/sources", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetSources)},
	{"PUT", "/api/spaces/{space}/sources/presets", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutSourcePresets)},
	{"POST", "/api/spaces/{space}/types/{name}/rename-field", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).RenameTypeField)},
	{"PUT", "/api/spaces/{space}/folders/type", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutFolderType)},
	{"GET", "/api/spaces/{space}/templates", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetTemplates)},
	{"PUT", "/api/spaces/{space}/templates/defaults", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutTemplateDefaults)},
	{"GET", "/api/spaces/{space}/templates/{name}", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetTemplate)},
	{"PUT", "/api/spaces/{space}/templates/{name}", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutTemplate)},
	{"DELETE", "/api/spaces/{space}/templates/{name}", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).DeleteTemplate)},
	{"GET", "/api/notifications", signedIn.always(), false, false, false, shared((*localapi.Handlers).ListNotifications)},
	{"GET", "/api/notifications/unread", signedIn.always(), false, false, false, shared((*localapi.Handlers).GetUnreadNotifications)},
	{"POST", "/api/notifications/read", signedIn.always(), false, false, false, noticesRead(shared((*localapi.Handlers).MarkNotificationsRead))},
	{"POST", "/api/notifications/read-all", signedIn.always(), false, false, false, noticesRead(shared((*localapi.Handlers).MarkAllNotificationsRead))},
	{"GET", "/api/prefs", signedIn.always(), false, false, false, shared((*localapi.Handlers).GetPrefs)},
	{"PATCH", "/api/prefs", signedIn.always(), false, false, false, shared((*localapi.Handlers).PatchPrefs)},

	{"GET", "/api/spaces/{space}/checks", inSpace(perm.Read).always(), false, false, false, shared((*localapi.Handlers).GetChecks)},
	{"POST", "/api/spaces/{space}/checks/fix", inSpace(perm.Write).always(), false, false, false, shared((*localapi.Handlers).FixCheck)},
	{"GET", "/api/spaces/{space}/daily", inSpace(perm.Read).always(), false, false, false, shared((*localapi.Handlers).GetDaily)},
	{"GET", "/api/spaces/{space}/daily/settings", inSpace(perm.Read).always(), false, false, false, shared((*localapi.Handlers).GetDailySettings)},
	{"PUT", "/api/spaces/{space}/daily/settings", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutDailySettings)},
	{"GET", "/api/spaces/{space}/daily/prefs", inSpace(perm.Read).always(), true, false, false, (*server).getDailyPrefs},
	{"PUT", "/api/spaces/{space}/daily/prefs", inSpace(perm.Manage).always(), true, false, false, (*server).putDailyPrefs},
	{"GET", "/api/spaces/{space}/favorites", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).GetFavorites)},
	{"POST", "/api/spaces/{space}/favorites", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).AddFavorite)},
	{"DELETE", "/api/spaces/{space}/favorites", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).DeleteFavorite)},
	{"PUT", "/api/spaces/{space}/favorites/order", inSpace(perm.Read).byLink().always(), false, false, false, shared((*localapi.Handlers).PutFavoritesOrder)},
	{"POST", "/api/spaces/{space}/reindex", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).Reindex)},
	// Attachments no page refers to: those who manage the space remove them after looking, and put them back.
	{"POST", "/api/spaces/{space}/attachments/cleanup", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).CleanupAttachments)},
	{"GET", "/api/spaces/{space}/attachments/removed", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).GetRemovedAttachments)},
	{"POST", "/api/spaces/{space}/attachments/restore", inSpace(perm.Manage).always(), false, false, false, restoresAttachments(shared((*localapi.Handlers).RestoreAttachments))},
	// The space's own values of the automatic cleanup of those files: anyone who reads the space sees them, those who manage it change them.
	{"GET", "/api/spaces/{space}/attachments/auto-cleanup", inSpace(perm.Read).always(), false, false, false, shared((*localapi.Handlers).GetAutoCleanup)},
	// Public pages (5.11): making a page public is its own call, by those who manage the space (publish.page);
	// whoever reads the space sees how it is published.
	{"PUT", "/api/spaces/{space}/pages/{id}/publish", inSpace(perm.Manage).always(), true, false, false, (*server).putPagePublish},
	{"GET", "/api/spaces/{space}/publishing", inSpace(perm.Read).always(), true, false, false, (*server).getPublishing},
	{"GET", "/api/spaces/{space}/publishing/name", inSpace(perm.Manage).always(), true, false, false, (*server).getPublishingName},
	{"PUT", "/api/spaces/{space}/publishing", inSpace(perm.Manage).always(), true, false, false, (*server).putPublishing},
	{"GET", "/api/spaces/{space}/publishing/traffic", inSpace(perm.Manage).always(), true, false, false, (*server).spaceTraffic},
	{"POST", "/api/spaces/{space}/publishing/github-pages/publish", inSpace(perm.Manage).always(), true, false, false, (*server).postGithubPagesPublish},
	{"PUT", "/api/spaces/{space}/attachments/auto-cleanup", inSpace(perm.Manage).always(), false, false, false, shared((*localapi.Handlers).PutAutoCleanup)},

	{"POST", "/api/spaces/{space}/pages/{id}/assets", inSpace(perm.Write).byLink().always(), false, false, true, ofType(unlessCritical("upload_attachment", withinQuota(addsAttachments(shared((*localapi.Handlers).PutAsset)))))},
	{"GET", "/api/spaces/{space}/files/{path...}", inSpace(perm.Read).byLink().always(), false, false, false, (*server).getFile},
	// Exports (Core's docs/api.md, "Exports and downloads"): whoever reads the space, unless exports.members says otherwise
	// (the host decides). Not viewable: a view as a person never takes a file out.
	{"GET", "/api/spaces/{space}/export/plan", inSpace(perm.Read).always(), false, false, false, shared((*localapi.Handlers).PlanExport)},
	{"GET", "/api/spaces/{space}/export", inSpace(perm.Read).always(), false, false, false, shared((*localapi.Handlers).GetExport)},
	// A person's export of a space made in the background, and their list of them (Core's docs/api.md, "Large exports as
	// jobs"). A token neither asks for nor downloads one: a file is for a person with a session.
	{"POST", "/api/spaces/{space}/exports", inSpace(perm.Read).always(), true, false, false, (*server).postSpaceExport},
	{"POST", "/api/account/export", signedIn.always(), true, false, false, (*server).postAccountExport},
	// A person's deletion of their own account (accountdeletion.go): the preview, and the request (a fresh session).
	{"GET", "/api/account/deletion", signedIn.always(), true, false, false, (*server).getAccountDeletion},
	{"POST", "/api/account/deletion", signedIn.always(), true, false, false, (*server).postAccountDeletion},
	{"GET", "/api/exports", signedIn.always(), true, false, false, (*server).listMyExports},
	{"GET", "/api/exports/{id}", signedIn.always(), true, false, false, (*server).getMyExport},
	{"GET", "/api/exports/{id}/download", signedIn.always(), true, false, false, (*server).downloadMyExport},
	{"DELETE", "/api/exports/{id}", signedIn.always(), true, false, false, (*server).deleteMyExport},
	{"POST", "/api/spaces/{space}/import", inSpace(perm.Write).always(), false, false, true, unlessCriticalZip(withinQuota(importsAttachments(shared((*localapi.Handlers).ImportMarkdown))))},

	{"GET", "/api/spaces/{space}/pages/{id}/history", inSpace(perm.Read).byLinkTo(perm.Write).always(), false, false, false, shared((*localapi.Handlers).GetHistory)},
	{"GET", "/api/spaces/{space}/pages/{id}/versions/{commit}", inSpace(perm.Read).byLinkTo(perm.Write).always(), false, false, false, shared((*localapi.Handlers).GetVersion)},

	{"GET", "/api/spaces/{space}/members", inSpace(perm.Read).always(), true, false, false, (*server).listMembers},
	{"GET", "/api/spaces/{space}/members/effective", inSpace(perm.Read).always(), true, false, false, (*server).effectiveMembers},
	{"GET", "/api/spaces/{space}/roles", inSpace(perm.Members).always(), true, false, false, (*server).listSpaceRoles},
	{"POST", "/api/spaces/{space}/groups", inSpace(perm.Members).always(), true, false, false, (*server).addSpaceGroup},
	{"PATCH", "/api/spaces/{space}/groups/{group}", inSpace(perm.Members).always(), true, false, false, (*server).patchSpaceGroup},
	{"DELETE", "/api/spaces/{space}/groups/{group}", inSpace(perm.Members).always(), true, false, false, (*server).deleteSpaceGroup},
	{"POST", "/api/spaces/{space}/members", inSpace(perm.Members).always(), true, false, false, (*server).addMember},
	{"POST", "/api/spaces/{space}/members/batch", inSpace(perm.Members).always(), true, false, false, (*server).addMembersBatch},
	{"GET", "/api/spaces/{space}/people", inSpace(perm.Members).always(), true, false, false, (*server).findSpacePeople},
	{"PATCH", "/api/spaces/{space}/members/{user}", inSpace(perm.Members).always(), true, false, false, (*server).patchMember},
	{"DELETE", "/api/spaces/{space}/members/{user}", inSpaceOrSelf(perm.Members).always(), true, false, false, (*server).removeMember},
	{"DELETE", "/api/spaces/{space}/invited/{id}", inSpace(perm.Members).always(), true, false, false, (*server).withdrawAddress},
	{"POST", "/api/spaces/{space}/invited/{id}/resend", inSpace(perm.Members).always(), true, false, false, (*server).resendAddress},

	{"GET", "/api/spaces/{space}/remote", inSpace(perm.Manage).always(), true, false, false, (*server).getRemote},
	{"POST", "/api/spaces/{space}/remote/key", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).remoteKey},
	{"PUT", "/api/spaces/{space}/remote", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).putRemote},
	{"DELETE", "/api/spaces/{space}/remote", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).deleteRemote},
	{"GET", "/api/spaces/{space}/remote/job", inSpace(perm.Read).always(), true, false, false, (*server).getConnectJob},
	{"POST", "/api/spaces/{space}/remote/job/retry", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).retryConnectJob},
	{"POST", "/api/spaces/{space}/remote/sync", inSpace(perm.Manage).always(), true, false, false, (*server).syncRemote},
	{"POST", "/api/spaces/{space}/remote/accept", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).acceptRemote},
	{"GET", "/api/spaces/{space}/remote/assets", inSpace(perm.Manage).always(), true, false, false, (*server).getAssetsRemote},
	{"PUT", "/api/spaces/{space}/remote/assets", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).putAssetsRemote},
	{"DELETE", "/api/spaces/{space}/remote/assets", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).deleteAssetsRemote},
	{"GET", "/api/spaces/{space}/assets/missing", inSpace(perm.Manage).always(), true, false, false, (*server).getMissingAssets},
	{"DELETE", "/api/spaces/{space}/assets/missing", inSpace(perm.Manage).always(), true, false, false, (*server).dismissMissingAssets},
	{"POST", "/api/spaces/{space}/remote/assets/move", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).moveAssets},
	{"POST", "/api/spaces/{space}/remote/assets/move-back", inSpaceMembers(perm.Manage).always(), true, false, false, (*server).moveAssetsBack},
}

// RouteInfo describes a route for tests and tooling.
type RouteInfo struct {
	Method, Pattern string
	Public          bool // no session needed
	// Key is the permission key a route outside spaces asks for ("" for none).
	Key string
	// OrKeys are further keys any one of which admits the caller instead of Key.
	OrKeys []string
	// Feature is the feature the route belongs to ("" for none); AlwaysOn says
	// it was stated that it belongs to none.
	Feature  string
	AlwaysOn bool
	// AlsoFeature is the second feature of a route that needs two (access.and).
	AlsoFeature string
	// RestrictedOK: a restricted session (the disabled account's) may use it (restrictedAllowed).
	RestrictedOK bool      `json:",omitempty"`
	Admin        bool      // it asks for a tenant key that only administrators hold
	SiteAdmin    bool      // it asks for a site key
	Space        bool      // a route on {space}
	Perm         perm.Perm // what a space route asks of the caller in the space
	OrSelf       bool      // the permission is waived for the caller's own {user}
	// MemberOnly: an administrator who is not a member never reaches it.
	MemberOnly   bool
	AccountsOnly bool
	Upload       bool // the body is a file, sent as application/octet-stream
	// Form: the body is a form an identity provider posts (a SAML ACS, an
	// OpenID Connect form_post), sent as application/x-www-form-urlencoded.
	Form bool
	// Viewable: a view as a person reaches it (viewableRoutes).
	Viewable bool
	// ProofFree: a session uses it whatever the organisation the request names asks of it (proofFree). A public
	// route is not gated either.
	ProofFree bool
	// Emergency: an emergency proof reaches it (emergencyRoutes).
	Emergency bool
	// Session: the route reads the request's session (every route but a public one that does not look for it).
	Session bool
	// StepUp: the route asks for a fresh session (stepup.go): "always", or the condition the handler asks it under.
	StepUp string
	// OverQuota: for a route of a space that is not a read, how it is treated while the space is read only over a
	// quota (readonly.go): "refused" or "allowed"; "" for a read.
	OverQuota string
	// Device: it takes a token and no session (forDevices).
	Device bool `json:",omitempty"`
}

// Routes lists every endpoint with its access.
func Routes() []RouteInfo {
	out := make([]RouteInfo, len(routeTable))
	for i, r := range routeTable {
		a := r.access
		out[i] = RouteInfo{Method: r.method, Pattern: r.pattern, Feature: a.feature, AlsoFeature: a.also, AlwaysOn: a.alwaysOn, Public: a.kind == kindPublic, Space: a.kind == kindSpace, Perm: a.need, OrSelf: a.orSelf,
			MemberOnly: a.memberOnly, AccountsOnly: r.accountsOnly, Upload: r.upload, Form: formRoute(r.method + " " + r.pattern), Viewable: viewableRoutes[r.method+" "+r.pattern], ProofFree: proofFree[r.method+" "+r.pattern], Emergency: emergencyRoutes[r.method+" "+r.pattern], RestrictedOK: restrictedAllowed[r.method+" "+r.pattern],
			Session: a.kind != kindPublic && !a.device || r.optionalUser, Device: a.device}
		if a.kind == kindSpace {
			out[i].OverQuota = overQuotaClass(r.method, r.pattern)
		}
		if highRiskRoutes[r.method+" "+r.pattern] {
			out[i].StepUp = "always"
		} else if when, ok := highRiskInHandler[r.method+" "+r.pattern]; ok {
			out[i].StepUp = when
		}
		if a.kind == kindKey {
			out[i].Key = a.key.Name()
			for _, k := range a.orKeys {
				out[i].OrKeys = append(out[i].OrKeys, k.Name())
			}
			out[i].SiteAdmin = a.key.Scope() == authz.ScopeSite
			member, _ := authz.RoleSet(authz.RoleMember)
			out[i].Admin = a.key.Scope() == authz.ScopeTenant && !member.Has(a.key)
		}
	}
	return out
}

// handle wraps a route with the access decision: who is asking, whether they
// may, and which space. This is the only place any of that is decided.
func (s *server) handle(rt route) http.HandlerFunc {
	if rt.access.kind == 0 {
		panic("api: route " + rt.method + " " + rt.pattern + " has no access level")
	}
	if rt.access.feature == "" && !rt.access.alwaysOn {
		panic("api: route " + rt.method + " " + rt.pattern + " does not say which feature it belongs to (on) or that it belongs to none (always)")
	}
	viewable := viewableRoutes[rt.method+" "+rt.pattern]
	forOld := oldAppRoutes[rt.method+" "+rt.pattern]
	return func(w http.ResponseWriter, r *http.Request) {
		// An app that is too old is told so before anything of the request counts (appversion.go).
		if !forOld && s.tooOld(w, r) {
			return
		}
		// A view as a person reads, through the viewable routes only; every
		// other route refuses it before anything else (viewas.go).
		// Every WebAuthn ceremony happens on the app's host, where the passkeys were made (5.14).
		if passkeyCeremony[rt.pattern] && rt.method == http.MethodPost && hostTenantOf(r.Context()) != "" {
			s.passkeyAppHost(w)
			return
		}
		if ofSharedPages(rt.pattern) {
			sharedHeaders(w.Header())
		}
		viewing := viewAsRequested(r)
		if viewing && !viewable {
			writeError(w, http.StatusForbidden, "view_as_read_only", "A view as a person is read only.")
			return
		}
		if rt.accountsOnly && s.single {
			writeError(w, http.StatusNotFound, "not_found", "No such endpoint.")
			return
		}
		if rt.access.kind == kindPublic {
			// A public route is where a session starts: it keeps the browser's name for the administrator's list of sessions.
			r = r.WithContext(auth.WithUserAgent(r.Context(), r.UserAgent()))
		}
		// The language of the request is what the welcome pages are named in,
		// also for the request that lifts the hold of a session (a new
		// password, a first passkey), which is not a public route.
		r = r.WithContext(auth.WithSignInLanguage(r.Context(), r.Header.Get("Accept-Language")))
		// So it is with the browser and the address, which the mail about a new device is about.
		r = r.WithContext(auth.WithSignInRequest(r.Context(), r))
		c := &call{w: w, r: r, emergencyOK: emergencyRoutes[rt.method+" "+rt.pattern]}
		if !s.ofAppSignIn(c, rt) {
			return
		}
		r = c.r
		if secret, ok := bearerToken(r); ok {
			if viewing {
				writeError(w, http.StatusForbidden, "token_scope", "A view as a person is for a browser session, not a token.")
				return
			}
			// A request with a token is judged by the token alone: never by a
			// cookie sent with it, and never falling back to one.
			ofApp := s.oauth != nil && oauth.LooksLikeAccessToken(secret)
			if ofApp && !appReaches(rt) {
				// The access tokens of the authorization server are for /mcp, and those of an app for its own routes.
				writeError(w, http.StatusForbidden, "token_scope", "An OAuth access token cannot use this endpoint.")
				return
			}
			if !tokenAllowed(rt) && !ofApp {
				writeError(w, http.StatusForbidden, "token_scope", "An API token cannot use this endpoint.")
				return
			}
			p, err := s.credential(r, rt, secret)
			if rt.access.ended {
				// What a credential the server knows may ask also when it has ended: it is no request of its person's.
				if c.p = knownCredential(p, err); c.p != nil {
					rt.h(s, c)
					return
				}
			}
			if err != nil {
				s.failCredential(w, r, rt, err)
				return
			}
			if p.Grant != nil && !p.Grant.Write && tokenChanges(r) {
				writeError(w, http.StatusForbidden, "token_scope", "This token is read only.")
				return
			}
			if !s.meterCredential(w, p) || !isApp(p) && !s.meterRequest(w, boundTenant(p), false) {
				return
			}
			c.p = p
			c.r = r.WithContext(space.ContextWithVia(r.Context(), space.ViaToken))
			// The api category: the call is recorded when it is over, if its
			// person's tenant has it on.
			var done func()
			if w, done = s.apiCalls(w, c, rt.pattern, boundTenant(p)); done != nil {
				c.w = w
				defer done()
			}
		} else if rt.access.device {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthenticated", "Send a token in the Authorization header.")
			return
		} else if rt.access.kind != kindPublic || rt.optionalUser {
			p, err := s.principal(r)
			switch {
			case err == nil:
				c.p = p
			case rt.access.kind == kindPublic:
				// A visitor without a session is fine here; a broken database is not.
				var ae *auth.Error
				if !errors.As(err, &ae) {
					s.fail(w, err)
					return
				}
				c.ended = ae.Reason
			default:
				s.fail(w, err)
				return
			}
		}
		// A shared page is read as by nobody signed in with a session that is not full (sharedpage.go).
		if guestRoutes[rt.method+" "+rt.pattern] {
			s.guestInstead(c)
		}
		// The session of an app's sign-in is refused by the accounts on every route but those of signInReaches,
		// and what lifts a hold is only for one that is held.
		if c.p != nil && c.p.SignIn && !c.p.Held && !signInAlways[rt.method+" "+rt.pattern] {
			s.fail(w, auth.ErrSignInUnfinished())
			return
		}
		if c.p != nil && c.p.Held && !heldAllowed(c.p.HeldBy, rt.method+" "+rt.pattern) && !(c.p.SignIn && signInAlways[rt.method+" "+rt.pattern]) {
			if c.p.HeldBy == auth.HoldPassword {
				writeError(w, http.StatusForbidden, "password_change_required", "Choose a new password to continue.")
				return
			}
			writeError(w, http.StatusForbidden, "passkey_required", "Register a passkey to continue.")
			return
		}
		// The session of a disabled account reaches the routes of restrictedAllowed and no other: one list, here,
		// so that a route added later is refused to it until it is put there (restricted.go).
		if c.p != nil && c.p.Restricted && !restrictedAllowed[rt.method+" "+rt.pattern] {
			refuseRestricted(w)
			return
		}
		// A session made by an organisation's single sign-on by the domain rule is for that organisation only
		// (3.7): it does not reach the account itself. What acts in a tenant is judged by the gate below.
		if c.p != nil && auth.ScopedTo(c.p) != "" && !scopedRouteAllowed(rt) && !guestRoutes[rt.method+" "+rt.pattern] {
			e := auth.Gate{Code: auth.GateScoped}.Error()
			writeError(w, e.Status, e.Code, e.Msg)
			return
		}
		c.self = c.p
		if !s.pageOfApp(c, rt, viewing) {
			return
		}
		if viewing && (c.p != nil || rt.access.kind != kindPublic) && !s.enterViewAs(c) {
			return
		}
		if !s.enterScope(c, rt) {
			return
		}
		// A person who has not agreed to the terms in force in the context they act in goes no further (terms.go):
		// the site's terms in every context, an organisation's in its own. The ones that are checked by entering
		// the organisation (below) are not asked twice; a space asks its own organisation when it is entered.
		c.termsFree = termsFree[rt.method+" "+rt.pattern]
		if rt.access.kind != kindPublic && (proofFree[rt.method+" "+rt.pattern] || rt.access.kind == kindSpace) {
			t := c.scope.tenant
			if rt.access.kind == kindSpace || proofFree[rt.method+" "+rt.pattern] {
				// The site's terms now. A space's organisation's are asked when the space is entered; a route that is
				// free of every organisation's proof acts in none of them (it is how a person moves to a context
				// whose terms are met), so what it names or has as current is not asked here.
				t = ""
			}
			if !s.termsGate(c, t) {
				return
			}
		}
		// An organisation is entered only by a session that proved itself to it (3.7): the one the request acts
		// in, and the one its path names. A space route is judged by the space's tenant, below. It comes before
		// the route's key and feature, so that nothing of the organisation is told without its proof.
		// (A restricted session proves no organisation: what an organisation asks of it is left out of its
		// account data as for any session that did not prove it, and is not asked here.)
		gated := rt.access.kind != kindPublic && !proofFree[rt.method+" "+rt.pattern] && !(c.p != nil && c.p.Restricted)
		if gated && rt.access.kind != kindSpace && !s.enter(c, c.scope.tenant) {
			return
		}
		if t := r.PathValue("tenant"); gated && t != "" && t != c.scope.tenant && !s.enter(c, t) {
			return
		}
		if rt.access.kind == kindKey {
			// A route outside spaces acts in the acting tenant: the caller's
			// own, or the one the scope header names.
			// Any one of the route's keys admits; the refusal names the first.
			var err error
			for i, k := range rt.access.keys() {
				e := s.allow(c, k, c.tenant())
				if e == nil {
					err = nil
					break
				}
				if i == 0 {
					err = e
				}
			}
			if err != nil {
				s.refuse(w, err)
				return
			}
		}
		if !s.deviceMayAsk(c, rt) {
			return
		}
		// The route's feature comes before the space is opened: an evicted space is not restored for a request that
		// is refused anyway, and the answer is the same for every space. A route that names a space acts on the
		// space's tenant, whatever organisation the caller says they are in: for a space the caller is a member of
		// that is its tenant (their cached list: no query); for any other the request's own, so nothing is told
		// about a space they cannot see, and the space's tenant is asked again once it is open.
		if rt.access.kind == kindSpace && !s.single && c.p != nil {
			if t, ok := s.spaces.TenantOfMember(c.r.Context(), c.p.User.ID, c.r.PathValue("space")); ok {
				c.scope.tenant = t
				// Before the space is opened or restored: the organisation's proof.
				if !s.enter(c, t) {
					return
				}
				c.entered = t
				// An app's sign-in is bound to no organisation: what it asks counts for the space's.
				if isApp(c.p) && !s.meterRequest(w, t, false) {
					return
				}
			}
		}
		if !s.featureGate(c, rt) {
			return
		}
		if !s.costGate(c, rt) {
			return
		}
		s.consoleOpened(c)
		if rt.access.kind != kindPublic {
			times := s.opt.BodyTimes
			if rt.access.device {
				times = s.deviceTimes()
			}
			localapi.PatientBody(w, c.r, times)
		}
		if rt.access.body {
			done, ok := s.changeArrives(c, rt)
			if !ok {
				return
			}
			defer done()
		}
		if rt.access.kind == kindSpace {
			if !s.openSpace(c, rt) {
				return
			}
			defer c.sp.Release()
			if !s.single && c.p != nil && c.scope.tenant != c.sp.Info.TenantID {
				c.scope.tenant = c.sp.Info.TenantID
				if !s.featureGate(c, rt) {
					return
				}
			}
			s.withFileLimit(c)
			// While the space is read only over a quota, the writes into it are refused here, in
			// one place, before any work (readonly.go).
			if !s.readOnlyGate(c, rt) {
				return
			}
		}
		if !s.askAgainAfterBody(c, rt) {
			return
		}
		// A high-risk route asks the session to be fresh (stepup.go), after it was found allowed to use the route.
		if !s.highRiskGate(c, rt) {
			return
		}
		s.noteActiveIn(c)
		s.once(c, rt, func() {
			if !s.linkGate(c, rt) {
				return
			}
			rt.h(s, c)
			s.touchPublic(c, rt)
			s.countRouteEdit(c, rt)
			s.emergencyEnded(c)
		})
	}
}

// noteActiveIn counts the person of a session as active in the tenant the
// request acts in, now that it is known (the session's own note, at sign-in
// time, knows no tenant; a token or a grant is noted by its service, in the
// tenant it is bound to). A view as another person counts no one. It is a lookup
// in memory but once a day for each person and tenant (Store.NoteActive).
func (s *server) noteActiveIn(c *call) {
	// (A view is known by its person: in a scope of the console the principal is a narrowed copy of the caller's
	// own, and a member working there does count.)
	if s.single || c.p == nil || c.p.Grant != nil || c.p.Restricted || c.p.SessionID == "" || c.self == nil || c.self.User.ID != c.p.User.ID {
		return
	}
	if c.sp != nil && c.sp.Info.LinkOnly {
		return // a guest of the organisation, not one of its people
	}
	if err := s.opt.Store.NoteActive(c.r.Context(), c.p.User.ID, c.tenant(), s.now()); err != nil {
		s.log.Warn("could not record a person's use of an organisation", "error", err)
	}
}

// indexOnlyRoutes are the routes whose answer comes from the index alone, so
// an evicted space (see "Eviction") answers them without being restored: lists,
// the tree, tags, links and backlinks, the problems of the pages. A listing
// that asks for bodies (body=1) reads files and is not one of them.
var indexOnlyRoutes = map[string]bool{
	"GET /api/spaces/{space}/pages":                true,
	"GET /api/spaces/{space}/pages/groups":         true,
	"GET /api/spaces/{space}/tree":                 true,
	"GET /api/spaces/{space}/tenant":               true,
	"GET /api/spaces/{space}/tags":                 true,
	"GET /api/spaces/{space}/sources":              true,
	"GET /api/spaces/{space}/pages/{id}/backlinks": true,
	"GET /api/spaces/{space}/pages/{id}/links":     true,
	"GET /api/spaces/{space}/pages/{id}/headings":  true,
	"GET /api/spaces/{space}/checks":               true,
	// Who a page is open to, and who opened it: rows of the state database.
	"GET /api/spaces/{space}/pages/{id}/sharing":        true,
	"GET /api/spaces/{space}/pages/{id}/sharing/opened": true,
	"GET /api/spaces/{space}/guests":                    true,
	"GET /api/spaces/{space}/pages/{id}/guests":         true,
	// The people search of a space's dialog of members reads no content.
	"GET /api/spaces/{space}/people": true,
}

// infoOnlyRoutes are the space routes that say what the space is, from the
// database and what is kept in memory: the space itself is not opened (c.sp.Space
// is nil), so an evicted or archived one stays so, and none is a visit.
var infoOnlyRoutes = map[string]bool{
	"GET /api/spaces/{space}":         true,
	"GET /api/spaces/{space}/sharing": true,
}

// indexOnly says whether this request can be answered by the index of an
// evicted space.
func indexOnly(rt route, r *http.Request) bool {
	if !indexOnlyRoutes[rt.method+" "+rt.pattern] {
		return false
	}
	if r.URL.Query().Get("body") != "" && r.URL.Query().Get("body") != "0" {
		return false
	}
	return true
}

// openSpace opens the {space} of a space route for the caller and checks that
// they hold the permission the route asks, leaving the handle in c.sp (the
// caller releases it). It answers the refusal and returns false otherwise.
func (s *server) openSpace(c *call, rt route) bool {
	w, r := c.w, c.r
	need := rt.access.need
	spaceID := r.PathValue("space")
	infoOnly := infoOnlyRoutes[rt.method+" "+rt.pattern]
	if g := c.p.Grant; g != nil {
		// A token reaches only the spaces it names, and never more than its
		// owner has there now: the owner's own membership decides, not the
		// administrator's way into spaces they are not a member of.
		if !g.Names(spaceID) {
			writeError(w, http.StatusForbidden, "token_scope", "This token does not name this space.")
			return false
		}
		if need == perm.Write && !g.Write {
			writeError(w, http.StatusForbidden, "token_scope", "This token is read only.")
			return false
		}
		var h *spaces.Handle
		var err error
		if infoOnly {
			h, err = s.spaces.OpenMemberInfo(r.Context(), c.p.User, spaceID)
		} else if indexOnly(rt, r) {
			h, err = s.spaces.OpenMemberIndex(r.Context(), c.p.User, spaceID)
		} else {
			h, err = s.spaces.OpenMember(r.Context(), c.p.User, spaceID)
		}
		if err != nil {
			s.fail(w, err)
			return false
		}
		if !g.InTenant(h.Info.TenantID) {
			// A space of another tenant is out of reach whatever the token names, and whatever the
			// owner is there: as for a space that does not exist.
			h.Release()
			writeError(w, http.StatusNotFound, "not_found", "No such space.")
			return false
		}
		h.Info.Perms &= g.Perms()
		c.sp = h
		if !h.Info.Perms.Has(need) {
			h.Release()
			c.sp = nil
			writeError(w, http.StatusForbidden, "no_permission", "Your role in this space does not allow that; it needs the "+need.String()+" permission.")
			return false
		}
		return true
	}
	ctx := r.Context()
	if rt.access.link && s.countsLink(c) {
		ctx = spaces.WithLink(ctx)
	}
	self := (rt.access.orSelf && r.PathValue("user") == c.p.User.ID) || rt.access.membership
	var h *spaces.Handle
	var err error
	if self {
		// Acting on one's own membership (leaving, pinning) needs no open space.
		h, err = s.spaces.OpenMembership(ctx, c.p.User, spaceID)
		if errors.Is(err, spaces.ErrNotFound) && rt.method == http.MethodPut && rt.pattern == "/api/spaces/{space}/added" &&
			s.spaces.AdminManages(ctx, c.p.User, c.p.Access, spaceID) {
			// An administrator sees the space they manage: it is theirs to know of, not to add.
			writeError(w, http.StatusForbidden, "no_permission", "The space is not open to you, so it cannot be added to your list.")
			return false
		}
	}
	if !self || (errors.Is(err, spaces.ErrNotFound) && !rt.access.membership) {
		// A space reached otherwise than as its member (an administrator's way in) is its tenant's too: the
		// organisation's proof comes before anything is said of the space, and before it is opened or restored.
		admit := func(tenant string) bool {
			if s.single || tenant == c.entered {
				return true
			}
			if !s.enter(c, tenant) {
				return false
			}
			c.entered = tenant
			return true
		}
		if infoOnly {
			h, err = s.spaces.OpenInfoAs(ctx, c.p.User, c.p.Access, spaceID, admit)
		} else if indexOnly(rt, r) {
			h, err = s.spaces.OpenIndexAs(ctx, c.p.User, c.p.Access, spaceID, admit)
		} else {
			h, err = s.spaces.OpenAs(ctx, c.p.User, c.p.Access, spaceID, admit)
		}
	}
	if errors.Is(err, spaces.ErrRefused) {
		return false // answered by the gate
	}
	if err != nil {
		s.fail(w, err)
		return false
	}
	c.sp = h
	if !s.single && !h.Info.LinkOnly && h.Info.TenantID != c.entered && !s.enter(c, h.Info.TenantID) {
		// The way in as a member (leaving a space): no space was opened.
		h.Release()
		c.sp = nil
		return false
	}
	if h.Info.ViaAdmin && rt.access.memberOnly {
		h.Release()
		c.sp = nil
		writeError(w, http.StatusForbidden, "takeover_required", "Only a member of the space may do that; an administrator takes the space over first.")
		return false
	}
	if c.viewAs != nil && !s.openViewAsSpace(c, h) {
		h.Release()
		c.sp = nil
		return false
	}
	// What a space gives everyone in its organisation is no view: an administrator who has it reads as they do.
	// So it is with its link.
	adminOnly := h.Info.ViaAdmin && !h.Info.ViaOrg && !h.Info.ViaLink
	if adminOnly {
		h.Info.Perms, h.Info.Viewing = s.withView(c, rt, h.Info.Perms, spaceID)
	}
	if self {
		need = perm.Read
	}
	if h.Info.LinkOnly && rt.access.linkNeed != 0 && !h.Info.Perms.Has(rt.access.linkNeed) {
		need = rt.access.linkNeed
	}
	if !h.Info.Perms.Has(need) && !s.pageLetsEdit(c, rt) {
		h.Release()
		c.sp = nil
		writeError(w, http.StatusForbidden, "no_permission", "Your role in this space does not allow that; it needs the "+need.String()+" permission.")
		return false
	}
	// Opening a space is a visit of the person who opened it (prefs.go): a note in memory, written later in
	// a batch. Not a visit: an administrator's way in, a view as another person, a route about the membership.
	if !self && !adminOnly && c.viewAs == nil && !infoOnly {
		s.spaces.NoteVisit(c.p.User.ID, spaceID)
	}
	if h.Info.LinkOnly {
		asOutsider(c)
	}
	return true
}

// principal is who a request is from: the built-in user in single-user mode,
// else the owner of the session cookie.
func (s *server) principal(r *http.Request) (*auth.Principal, error) {
	if s.single {
		return &auth.Principal{User: s.local, Access: s.localAccess}, nil
	}
	ck, err := r.Cookie(s.auth.SessionCookieName())
	if err != nil {
		return nil, &auth.Error{Kind: auth.Unauthenticated, Msg: "Sign in to continue."}
	}
	p, err := s.auth.Authenticate(r.Context(), ck.Value)
	if err == nil {
		scopeToHost(r.Context(), p)
	}
	return p, err
}

// scopeToHost makes a session used on an organisation's host a session for that
// organisation only (5.14): it acts in it and nowhere else, whatever the session
// holds, exactly as a session made by the organisation's own single sign-on by
// the domain rule does (auth.ScopedTo). The stored session is not changed.
func scopeToHost(ctx context.Context, p *auth.Principal) {
	t := hostTenantOf(ctx)
	if t == "" || p == nil || p.Grant != nil {
		return
	}
	p.Proofs = onlyIn(p.Proofs, t)
}

// onlyIn is the proofs with the sign-in marked as for one organisation only.
func onlyIn(proofs map[string]store.Proof, tenant string) map[string]store.Proof {
	out := make(map[string]store.Proof, len(proofs)+1)
	for k, v := range proofs {
		out[k] = v
	}
	home := out[store.DefaultTenantID]
	home.Only = tenant
	out[store.DefaultTenantID] = home
	return out
}

// pageID returns the {id} of the request, answering 404 for anything that
// cannot be a page id.
func (s *server) pageID(c *call) (string, bool) {
	id := c.r.PathValue("id")
	if !page.ValidID(id) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such page.")
		return "", false
	}
	return id, true
}
