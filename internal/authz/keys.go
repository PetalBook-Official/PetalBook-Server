package authz

import "petalbook.app/server/internal/perm"

// The keys. Each route outside a space names one of these in the route table
// (internal/api); the table in docs/api.md and the PermissionKey union of the
// web app list the same names (a test of internal/api compares them).
//
// No key of the site or a tenant grants reading or writing a space's content:
// that goes only through the space keys, which a person holds as a member of
// the space (or, for reading, in an administrator's audited view).
var (
	// The site's own.
	SiteSettingsManage     = Register("site.settings.manage", ScopeSite, "", "Read and change the site's settings")
	SiteSecurityManage     = Register("site.security.manage", ScopeSite, "", "Read and change the sign-in security of the site")
	SiteSigninManage       = Register("site.signin.manage", ScopeSite, "", "Add, change and remove sign-in providers")
	SiteMailManage         = Register("site.mail.manage", ScopeSite, "", "Read and change the mail settings, and send a test message")
	SiteTenantsManage      = Register("site.tenants.manage", ScopeSite, "", "List, create and delete tenants; change a tenant's slug, state and quota, and give a person more than their tenant allows")
	SiteConnectionsManage  = Register("site.connections.manage", ScopeSite, "", "Set up the providers people connect to")
	SiteDailyManage        = Register("site.daily.manage", ScopeSite, "", "Set up the daily text: its interfaces, providers and lines")
	SiteStatusRead         = Register("site.status.read", ScopeSite, "", "Read the server's status")
	SiteStorageManage      = Register("site.storage.manage", ScopeSite, "", "Change the server's storage budget and a space's storage, evict and pin spaces, see the disk, and exempt a person from the site's requirement of a remote")
	SiteRecyclePurge       = Register("site.recycle.purge", ScopeSite, "", "Purge an item of the recycle bin for good")
	SiteAuditPurge         = Register("site.audit.purge", ScopeSite, "", "Purge rows of the audit log by hand, whatever the retention settings say")
	SiteAdminsManage       = Register("site.admins.manage", ScopeSite, "", "Change administrators of the whole server (their accounts, passwords, passkeys, sessions and tokens), delete them, and make or end one")
	SiteSpacesPersonalMeta = Register("site.spaces.personal.meta", ScopeSite, "", "See people's personal spaces in the administration (in lists, the recycle bin and a person's page, with their size), restore them with their person, and manage one without being its member; not their content")
	// The content of people's personal spaces is the built-in site
	// administrator's alone: no custom role holds it.
	SiteSpacesPersonalContent = BuiltInOnly(Register("site.spaces.personal.content", ScopeSite, "", "Open an audited view of a person's personal space and export it; held by the built-in site administrator only"))
	// The feedback people send to the site's administrators (item 7): read, closed and answered by whoever holds it.
	SiteFeedbackRead = Register("site.feedback.read", ScopeSite, "", "Read the feedback sent to the site's administrators, close it and answer it; read the crash reports, mark them solved and delete them")
	// The reports sent to the site's administrators (Core's docs/api.md, "Reports and content rules").
	SiteReportsManage = Register("site.reports.manage", ScopeSite, "", "Read the reports sent to the site's administrators and close them")

	// A tenant's.
	TenantSettingsRead    = Register("tenant.settings.read", ScopeTenant, "", "Read the tenant and its settings")
	TenantSettingsWrite   = Register("tenant.settings.write", ScopeTenant, "", "Change the tenant and its settings")
	TenantUsersRead       = Register("tenant.users.read", ScopeTenant, "", "List people and read their accounts, memberships, sessions, identities and passkeys")
	TenantUsersManage     = Register("tenant.users.manage", ScopeTenant, "", "Change people's accounts, end their sessions, remove identities and passkeys, send password resets")
	TenantUsersDelete     = Register("tenant.users.delete", ScopeTenant, "", "Delete people")
	TenantInvitesManage   = Register("tenant.invites.manage", ScopeTenant, "", "Create, list and withdraw invitations")
	TenantGroupsRead      = Register("tenant.groups.read", ScopeTenant, "", "List groups, their members and their spaces")
	TenantGroupsManage    = Register("tenant.groups.manage", ScopeTenant, "", "Create, change and delete groups and their members")
	TenantSpacesCreate    = Register("tenant.spaces.create", ScopeTenant, "", "Create spaces")
	TenantSpacesRead      = Register("tenant.spaces.read", ScopeTenant, "", "List the tenant's spaces")
	TenantSpacesManage    = Register("tenant.spaces.manage", ScopeTenant, "", "Manage a space without being its member: its settings and members, but not its owners or its remote; measure, disable and enable it")
	TenantSpacesTakeover  = Register("tenant.spaces.takeover", ScopeTenant, "", "Take over a space (become its owner) or transfer it; audited, and its owners are told")
	TenantSpacesDelete    = Register("tenant.spaces.delete", ScopeTenant, "", "Delete spaces")
	TenantDataView        = Register("tenant.data.view", ScopeTenant, "features.adminView", "Open an audited, read-only view of a space")
	TenantUsersViewAs     = Register("tenant.users.viewAs", ScopeTenant, "features.adminView", "View the app as a person sees it: read only, for an hour, audited; never personal spaces, drafts or the person's account")
	TenantDataExport      = Register("tenant.data.export", ScopeTenant, "", "Export spaces and download the exports")
	TenantStorageRead     = Register("tenant.storage.read", ScopeTenant, "", "Read the storage used by the tenant and its people")
	TenantRecycleRead     = Register("tenant.recycle.read", ScopeTenant, "", "List the recycle bin")
	TenantRecycleRestore  = Register("tenant.recycle.restore", ScopeTenant, "", "Restore an item of the recycle bin")
	TenantBulkRun         = Register("tenant.bulk.run", ScopeTenant, "", "Confirm and run bulk actions, and follow their jobs")
	TenantUsageRead       = Register("tenant.usage.read", ScopeTenant, "", "Read the usage of the tenant")
	TenantAuditRead       = Register("tenant.audit.read", ScopeTenant, "features.tenantAudit", "Read the audit log")
	TenantTokensRead      = Register("tenant.tokens.read", ScopeTenant, "", "List people's API tokens and app authorizations")
	TenantTokensRevoke    = Register("tenant.tokens.revoke", ScopeTenant, "", "Revoke people's API tokens and app authorizations")
	TenantPermissionsRead = Register("tenant.permissions.read", ScopeTenant, "", "List the permission keys")
	TenantGitHubManage    = Register("tenant.github.manage", ScopeTenant, "", "Install the site's GitHub App on the organisation's GitHub account, and see, change or disconnect the organisation's installations")
	TenantStorageManage   = Register("tenant.storage.manage", ScopeTenant, "", "See, set, check and remove the organisation's storage target: the GitHub organisation its spaces' repositories are made in")
	TenantDomainsManage   = BuiltInOnly(Register("tenant.domains.manage", ScopeTenant, "features.domains", "Claim the organisation's email domains, verify them by DNS, keep others from making organisations on them, and remove them; held by the built-in administrator only"))
	TenantSigninManage    = BuiltInOnly(Register("tenant.signin.manage", ScopeTenant, "features.ownSso", "Add, change, test and remove the organisation's own single sign-on providers (OpenID Connect and SAML), and route its verified domains to them; held by the built-in administrator only"))

	TenantMailManage    = BuiltInOnly(Register("tenant.mail.manage", ScopeTenant, "mail.ownSender", "See, change and remove the organisation's own mail sender (SMTP), and send a test message through it; held by the built-in administrator only"))
	TenantDailyManage   = Register("tenant.daily.manage", ScopeTenant, "features.ownDaily", "See, switch on, write, try and remove the organisation's own daily text interfaces (the built-in ones and its own, with their keys)")
	TenantCaptchaManage = Register("tenant.captcha.manage", ScopeTenant, "features.ownCaptcha", "See, set, try and remove the organisation's own captcha provider (Turnstile, reCAPTCHA, hCaptcha or the built-in image) and its keys")
	// Making, changing, deleting and giving the organisation's custom roles. Built-in only: no custom role may hold
	// it, so nobody widens the role they hold (docs/design/custom-roles.md, 2.2).
	TenantRolesManage = BuiltInOnly(Register("tenant.roles.manage", ScopeTenant, "features.customRoles", "Make, change, delete and give the organisation's custom roles and the custom roles of its spaces; held by the built-in administrator only"))
	// The feedback people send to the organisation's administrators (item 7).
	TenantFeedbackRead = Register("tenant.feedback.read", ScopeTenant, "", "Read the feedback sent to the organisation, close it and answer it")
	// The reports sent to the organisation's administrators.
	TenantReportsManage = Register("tenant.reports.manage", ScopeTenant, "", "Read the reports sent to the organisation's administrators and close them")

	// Built-in only among the tenant's: tenant.roles.manage (nobody widens the
	// role they hold), and the three that decide who signs in and as whom:
	// tenant.signin.manage (a provider answers for an identity, and maps
	// groups to roles), tenant.mail.manage (the sender carries the links and
	// codes) and tenant.domains.manage (whose addresses are the
	// organisation's own).

	// A group's: held by the group's administrators (a member marked admin), on that group only. No role holds
	// it, and it is asked in the handlers of /api/groups/{group}, not in the route table.
	GroupMembersManage = Register("group.members.manage", ScopeGroup, "", "Add and remove the people of a group one administers, and see the spaces it is a member of; held by a group's administrators on that group only, by no role")

	// A space's: the four permissions of internal/perm, under their key names.
	// The API keeps their short names (read, write, members, manage).
	SpaceRead          = Register("space.read", ScopeSpace, "", "See pages, history, attachments and search")
	SpaceWrite         = Register("space.write", ScopeSpace, "", "Create, change, move and delete pages and folders")
	SpaceMembersManage = Register("space.members.manage", ScopeSpace, "", "Add, change and remove the members of the space")
	SpaceManage        = Register("space.manage", ScopeSpace, "", "Rename the space; its inbox, remote, sync, types and templates")

	// What the site tells everyone (Core's docs/api.md, "Announcements"): the built-in site administrator's alone,
	// for it reaches every account.
	SiteAnnouncementsManage = BuiltInOnly(Register("site.announcements.manage", ScopeSite, "", "Write, send and withdraw the site's announcements to everyone; held by the built-in site administrator only"))
)

// SpaceKey is the key of a space permission.
func SpaceKey(p perm.Perm) Key {
	switch p {
	case perm.Read:
		return SpaceRead
	case perm.Write:
		return SpaceWrite
	case perm.Members:
		return SpaceMembersManage
	case perm.Manage:
		return SpaceManage
	}
	panic("authz: no key for space permission " + p.String())
}

// SpacePerms is the set of space permissions the key names give: the four keys of a space, by name. A name that
// is not one of them (a tenant key, one that does not exist) gives nothing. It is how a space role's stored keys
// become the byte the access cache holds.
func SpacePerms(names []string) perm.Set {
	var s perm.Set
	for _, n := range names {
		switch n {
		case "space.read":
			s |= perm.Of(perm.Read)
		case "space.write":
			s |= perm.Of(perm.Write)
		case "space.members.manage":
			s |= perm.Of(perm.Members)
		case "space.manage":
			s |= perm.Of(perm.Manage)
		}
	}
	return s
}

// SpaceKeyNames lists the keys of a set of space permissions, in the order of the permissions.
func SpaceKeyNames(s perm.Set) []string {
	out := []string{}
	for _, p := range []perm.Perm{perm.Read, perm.Write, perm.Members, perm.Manage} {
		if s.Has(p) {
			out = append(out, SpaceKey(p).Name())
		}
	}
	return out
}
