package store_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A function of this package that reads or writes one of the five tables a
// tenant owns (users, spaces, groups, invites, audit_log; and space_measure, the queue of
// the background measurement, whose rows carry the space's tenant) takes a Scope, or is on the allowlist below with the reason it may look
// across tenants (or needs no scope because the row it works on has already
// been found inside one). The tables of 2.7 that hang off a user or a space
// (github_authorizations, github_installations, github_installation_tenants, github_leftovers, providers, repo_leftovers, remotes) follow the same rule.
// scopeAllowlist is every exported function that touches the five tables
// without a Scope parameter. The comment of each is the reason. A function
// that gains a Scope, or is removed, must leave the list (the test says so), so
// the list cannot grow stale.
var scopeAllowlist = map[string]string{
	"AnnouncementFailures":   "the site's administrators: whom one announcement's mail did not reach, across the site",
	"AnnouncementTargets":    "the site's administrators: the names of the chosen organisations and accounts",
	"AudienceIDs":            "the sender of announcements: the accounts of the audience the site's administrator chose",
	"StillInAudience":        "the sender of announcements: whether one account is still of that audience",
	"GetNewsMail":            "the caller's own, by their id",
	"RecordAnnouncementMail": "the sender of announcements: the failure of one account, by its id",
	"SetNewsMail":            "the caller's own, by their id or by the token of a mail sent to them",
	"GetPushChoice":          "one person's own choice, by their id",
	"ChangePushChoice":       "one person's own choice, by their id",
	"AddSpaceToList":         "one person's own list, under a lock on their row; the manager has checked that the space is open to them",
	"ListOpenSpaces":         "the open spaces of every organisation, kept by the manager, which answers each person only for the organisations they stand in",
	"ListOrgSpaces":          "the open spaces of the one organisation named in its filter, which the caller stands in",
	"SetSpaceOpen":           "a space already opened by the caller, by id",
	"GetPageStanding":        "one page of one space by id; the answer carries the space's tenant, which the manager compares with the person's",
	"ListOpeners":            "the people who opened one page by its link, for those who manage the page's space, which the caller has opened",
	"ListPageShares":         "the people one page is shared with by name, for those who manage the page's space, which the caller has opened",
	"ListSharedWith":         "one person's own rows, by their user id: the pages shared with them, which the manager checks one by one",
	// --- blocks and invitations: a person's own rows, or a space's they opened (blocks.go, spaceinvites.go) ---
	"BlockPerson":      "one person's own block of an account anywhere on the server; it answers the name their own list shows",
	"LockPeopleShared": "locks the rows of people already found, by id, for the transaction that reaches them",
	"PagesSharedBy":    "the pages one person shared with another by name, asked by the one they are shared with",
	"ViewerCannotOwn":  "one space and one person by id, joined on the space's own tenant",
	"CommonSpaces":     "the spaces of the personal home two people are direct members of, asked by one of the two",
	"PersonByUsername": "one account by its whole username, for a page shared with people of anywhere (docs/api.md, People added by name)",
	"PersonToShare":    "one account by its id or whole username, for a page shared with people of anywhere, or one the caller blocked",
	"InviteToSpace":    "INSERT ... SELECT joining the space and the person of the personal home",
	"EmailHolder":      "who holds an invited address, only to notify them after the answer: nobody is told whether there is one",
	"InviteMailHelps":  "whether the mail of an invitation would help, asked after the answer and after everything was counted: nobody is told",
	"GetOpenSpace":     "one space by id; the answer carries its tenant, which the manager compares with the person's",
	// --- editing without an account (guests.go) ---
	"LogGuest":      "the row names its tenant, that of the page's space, which the manager found",
	"CountGuestLog": "how long the log of the whole server is, for its limit: one number",
	"SweepGuests":   "background job: the log of every tenant by its days",
	// --- reports: the handler's scope is ReportViewer (who handles, and which organisation) ---
	"AnyPublicSpace": "whether any space of the server is served publicly, for the site's administrators: one row, no content",
	"ReportPeople":   "the names of the people a report the caller may read already names, by their ids",
	"SendReport":     "locks the reporter's own user row, to count their day; what they report was read as they may see it",
	"SoleSiteAdmin":  "whether the person is the site's only administrator: the administrators of the server, not of a tenant",
	"SoleAdminOrgs":  "one person's own memberships in every organization, by their id: the blockers of deleting their own account",
	// --- where a space keeps its attachments: spaces already opened, being made or purged, by id, or the site's bucket as a whole (attachments.go) ---
	"SpaceAttachments":   "one space by id, already opened or being opened by the manager",
	"SpacesAttachments":  "spaces by id, of a list the caller already has",
	"GetSpaceBucket":     "one space by id, already opened or being opened by the manager",
	"PlaceSpaceBucket":   "one space by id, already opened by those who manage it, or being made",
	"UnplaceSpaceBucket": "one space by id: a move into the bucket that ended before anything was there",
	"MarkBucketUsed":     "one space by id, in the write of its own attachment",
	"MarkBucketMoved":    "one space by id, at the end of its own move",
	"SetBucketMoveJob":   "one space by id, for its own move",
	"LeaveBucket":        "one space by id, at the end of its own move back",
	"SettleDiskBytes":    "one space by id, puts its own counts right from its own rows",
	"LeaveKept":          "one space by id, at the end of its own move into its repository",
	"EnterDisk":          "one space by id, at the end of its own move back from its repository",
	"PendingDiskMoves":   "ids for the server itself, which starts their moves when it starts",
	"BucketHeld":         "whether the site's bucket is in use, for the site's administrators: one row, no content",
	"SiteBucketUse":      "how many spaces and bytes the site's bucket has, for the site's administrators: two numbers",
	// --- to-dos: a person's own rows, bound to their user id; the organisation is only a filter on the spaces they are in ---
	"AddTodo":    "locks the row of the person who owns the to-do and reads theirs by its id; another person's with that id is refused, and nothing of it is told",
	"InsertTodo": "locks and counts the rows of the person who owns the to-do (the user row), and nothing of another's",
	"SaveTodo":   "locks the person's user row and changes the to-do by its id and revision, which is the person's own",
	"ListTodos":  "the rows of one person by their user id; tenant is an optional filter through the spaces' tenant column",
	"DueTodosOf": "the due rows of one person by their user id; tenant is an optional filter, as in ListTodos",
	"TodoPeople": "the delivery data (address, language, state) of the people that have rows due, read by the scheduler for the rows it claims",
	// --- the last days ---
	"ActiveOwnersOf": "the owners of the spaces the telling of a last day read, by their ids, for the scheduler",
	// --- the account data export: a person's own rows, across every organisation they belong to, bound to their user id in each statement ---
	"AccountLinks":        "the linked providers of one person, by the id of the account that asked for its own data",
	"AccountAuditRows":    "the audit rows in which one person is the subject or the actor, in the sign-in and security categories, by the id of the account that asked",
	"AccountExportMadeAt": "the audit row of the person's own account data that was made, by the id of the account that asked",
	// --- SCIM provisioning (5.10): every statement is bound to the tenant of the token, which is the first argument ---
	"ListSCIMGroups":      "bound to the tenant of the token that is its argument; the groups of no other tenant are read",
	"SCIMGroupByName":     "bound to the tenant of the token that is its argument",
	"SetSCIMName":         "writes the account's name only where it is still the one SCIM wrote, of the person the caller found in its tenant",
	"SetSCIMLang":         "writes the account's language only where it is still the one SCIM wrote, of the person the caller found in its tenant",
	"SCIMGroupMembers":    "reads the people of a group the caller found in its own tenant",
	"SCIMMembersOf":       "bound to the tenant of the token that is its argument; an administrator of the server is left out",
	"SCIMSetGroupMembers": "puts in only a person with a membership of the group's own tenant, joined in the statement",
	// --- announcements: the site's, to every account ---
	"AudienceGroups": "counts every account of the server by language, standing and devices, for the site's administrator who writes an announcement; no names",
	// --- the welcome pages (Core's docs/api.md, "Welcome pages"): a person's own row, named by id by the job or the sign-in that
	// found the account, and a space looked up by the id the setting names ---
	"GetWelcome":       "one account's welcome columns, by the id the job or the sign-in was started with",
	"SetWelcomeTenant": "written in the transaction that makes the account, for the id it has just made",
	"MarkWelcomeGiven": "sets one account's mark, once, for the id the job was started with",
	"WelcomeGaveUp":    "counts a failed job against the one account it was started for",
	"GetSpaceBrief":    "reads one space's row by id, for the setting's check (which judges whose it is) and the console's status",
	// --- moving spaces and merging organisations (5.14 part 3): the two tenants are named by the job, which the route
	// let a site administrator or the administrator of both start ---
	"MoveSpaceTenant":   "the space and the two tenants are named by the move, whose route judged who may ask for it; it is stale (not done) unless the space is in the tenant it names",
	"PreviewSpaceMove":  "reads what a move would do for the caller that found the space in its own scope",
	"IsTenantPerson":    "the caller names the tenant and the person, having judged both",
	"TenantSpaceIDs":    "the merge job lists the spaces of the source organisation it was started for",
	"MoveGroupsOf":      "the merge job moves the groups of the source organisation it was started for",
	"EndTenantArrivals": "the merge job ends the invitations and requests of the source organisation it was started for",
	"MergeMembers":      "a site administrator's dry run of a merge counts the two organisations it names",
	"TenantNotCarried":  "a site administrator's dry run of a merge lists what the organisation it names would leave behind",
	"TenantCounted":     "a site administrator's merge counts what the organisation it names would add to the other",
	// --- pictures (3.9): the caller has already found the person in its scope ---
	"NextUserAvatar":  "the caller is the person themself, or has found the person in its scope",
	"ClearUserAvatar": "the caller is the person themself",
	// --- the daily usage: the caller names the tenant it counts for ---
	"ListTenantTotals":   "the daily recount sets the totals of every tenant, the server's own job",
	"PinnedBytes":        "the pin check names the tenant of the space it has already found in the caller's scope",
	"SpaceStoresBytes":   "the quota service asks whether what is put into one space counts; the space is the one the caller has open",
	"SpaceIDsCountedFor": "the quota service reads the spaces one row of the usage table counts (the person and tenant are the row's own) to know which a limit makes read only",
	"PinSpaceWithin":     "the pin names a space the caller has already found in its scope, and that space's tenant",
	"SpaceDiskBytes":     "the pin check reads the size of a space it has already found in the caller's scope",
	"SpaceSizes":         "the list reads the sizes of spaces already in the caller's own list, of which it manages each",
	// --- memberships (3.7): the caller names the tenant, and the row is that pair's ---
	"AddMembership":          "the tenant is named by the caller (an invite, a domain, an administrator), who has found it in its own scope; the person is checked to exist",
	"ListTenantMemberRows":   "the caller names the tenant whose people it lists, within its own scope",
	"RoleHolders":            "the holders of a role the caller has already found in its own tenant, by id",
	"ListOfflineCopies":      "the caller names the organization whose spaces' copies it lists, within its own scope",
	"CopySizes":              "the sizes of spaces by id, which the caller found among those the person reaches",
	"SweepOffline":           "background job: copies and endings of every tenant that nobody asks about any more",
	"RemoteTips":             "where spaces stand, by ids the caller found among those the person reaches",
	"StartAppSession":        "the session of an app's page: the person of its device, by id",
	"SignInAppDevice":        "a sign-in of an app: the person who just signed in, by id",
	"SweepAppDevices":        "background job: ended sign-ins of apps of every person that nobody asks about any more",
	"LoseUserRemotesIn":      "the tenant and the person are named by the caller, who has just taken the person out of it",
	"OtherActiveAdmins":      "counts one tenant's administrators, the tenant named by the caller within its own scope",
	"MembershipMismatches":   "the invariant over every account of every tenant, for tests and the daily check",
	"LinksWithoutMembership": "the invariant over every link of every tenant, for tests",
	// --- the account decides the tenant: a sign-in, a session, a token, a CLI ---
	"GetUserByUsername":          "sign-in by username: usernames are unique on the server, and the account found decides the tenant",
	"FindUsableInvite":           "an invite by the hash of its secret token: the invite decides the tenant",
	"FindUsableInviteByID":       "the invite a right code stands for, by the id kept with the code's secret token",
	"MarkInviteProves":           "the invite just made and mailed by the caller",
	"UseInvite":                  "marks the invite found by its secret token as used",
	"ChangeUsername":             "the person changes their own username",
	"HoldUsername":               "the caller has renamed the person by the administrator's scope",
	"SetUsername":                "the caller has found the person by the administrator's scope (or is the person) before it renames them",
	"FindPeople":                 "a batch names people by username or address and must tell a person of another tenant from nobody; the answer never shows the person, only that they are not in the tenant",
	"HasUsers":                   "whether the server has any account (setup)",
	"CountEnabledAdmins":         "the rule 'keep one administrator' counts site administrators, the server's own",
	"ActiveMember":               "whether one person is in one tenant, both by id, given: the tenant is the question",
	"CountEnabledPasswordAdmins": "the same rule for password sign-in: the server's own",
	"EmergencyReady":             "one person by id, given: whether they can be an emergency account of a tenant (a password and a passkey); the tenant decides who asks",
	"ReadyEmergencyCount":        "one tenant by id, given: how many of its emergency accounts are ready, after a change to one of them",
	"SSOOnlyUncovered":           "a plan's or one tenant's organisations by id, given: for a site administrator's change of rules or the organisation's own console; reads users for readiness only",
	"CountPasskeyRequired":       "a count for the security page, which is the server's own",
	"DeleteOldInvites":           "background job: expired invites of every tenant",
	"DeleteExpiredSessions":      "background job: expired sessions of everyone, by the site's cutoffs and the personal home's (an organisation's lifetimes cap its proof, not the session)",
	"NotifyUserFrom":             "a notification for one person by id: the row carries the person's own tenant, or the tenant of the space it is about, read here",
	"TrimAudit":                  "background job: the audit log of every tenant",
	"AuditDetailsHolding":        "the server's own lookup of the rows it wrote about a space it names by id (whether it told about a tree set aside for it)",
	"CountAuditPurgeUpTo":        "the cap given: the site administrator's purge of the audit log of every tenant (site.audit.purge)",
	"DisabledSpaces":             "the server's set of disabled space ids, which is checked by id",
	"AddFeedbackUpload":          "a person's own screenshot upload, by their id (the caller is the signed-in person): locks the person's row to count what they hold",
	"AddDropItem":                "an item of the drop area, which belongs to the person alone (the caller is the signed-in person): locks the person's row to judge their total and count",
	"WithDropLock":               "runs a step of the signed-in person's own drop area under their lock (the caller names the person), so that what it reads of their expiry holds when it writes",
	"SetDropExpiryDays":          "the signed-in person's own choice of how long their drop area keeps an item: locks the person's row",
	"FeedbackReaders":            "who is told of new feedback: the target the caller names (an organisation's administrators, or the site's), the sender left out",
	"SiteAdminIDs":               "who administers the whole server, to tell them what is left on GitHub when nobody else can be told",
	"SpaceIcons":                 "the server's in-memory table of the spaces' icons, which a list reads for the spaces it has already found in scope",
	"SetSpaceIcon":               "the icon of a space already opened by the caller, by id",
	"PinSpace":                   "the pin of a space the caller reaches (the manager checked it from their list), for the caller themselves",
	"RecordVisits":               "the visits the manager noted for people who opened spaces they reach, written in a batch by id",
	"SpaceIconSmall":             "the small copy of the icon of a space whose membership the caller was found to hold, by id",
	// --- rows reached through a row that was already found in scope --------------
	"LockSpace":               "locks the row of a space already found in scope, by id",
	"LockGroup":               "locks the row of a group already found in scope, by id",
	"LockFavorites":           "locks the row of a person already found in scope, by id",
	"LockedPasskeyCount":      "locks the row of the account registering a passkey (its own ceremony), by id",
	"LockedLiveAPITokenCount": "locks the row of the person making a token for themselves, by id",
	"LockPeople":              "locks the rows of people already found in scope (in the tenant of a group, or the person signing in), by id",
	"NextSpaceToMeasure":      "background job: the queue of the measurement, of every tenant",
	"SpaceOwner":              "a space already opened by the caller",
	"ListMembers":             "members of a space already opened by the caller",
	"GetMember":               "a member of a space already opened by the caller",
	"CountOtherEnabledOwners": "owners of a space already opened by the caller",
	"RenameSpace":             "a space already opened by the caller",
	"SetSpaceInbox":           "a space already opened by the caller",
	"ListUserSpaces":          "the caller's own spaces: memberships are same-tenant by construction",
	"EnsureLocal":             "single-user mode: the built-in user and space, in the default tenant",
	"SetSpaceSize":            "background measurement of a space by id",
	"UpdateProfile":           "the caller's own account, or a user already found in scope",
	"SetPrimaryEmail":         "a user already found in scope; the address is unique on the whole server, so its holder is looked for everywhere",
	"SetEmailRowVerified":     "a user already found in scope",
	"MakePrimaryEmail":        "a user already found in scope (the signed-in person, their own address)",
	"UserEmails":              "a user already found in scope",
	"EmailOwner":              "an address belongs to one account on the whole server (3.6): the lookup is site-wide by design",
	"CountTermsAccepted":      "the people a layer's terms apply to who agreed: the layer (the site, or one organisation) is the scope",
	"TermsAudience":           "the people a layer's terms apply to, for the notice of a change: the layer (the site, or one organisation) is the scope",
	"EmailVerifiedBy":         "a user already found in scope (by the address, in the provider's tenant)",
	"SetPasskeyRequired":      "a user already found in scope",
	"SetUserLang":             "the person's own language, written for the signed-in account",
	"SetUserLangIfEmpty":      "the first sign-in of an account already found fills its language",
	"SetRoleFromIdP":          "a user already found in the tenant of the provider that signed them in",
	"RoleSource":              "a user already found in scope",
	"ListDueOrganizations":    "every organization's: a site administrator's list, across the whole site",
	"OwnedSpacesDirect":       "the spaces one person owns: same-tenant by construction, for a person already found in scope",
	"OwnSpaces":               "the caller's own spaces to move: by the caller, whom the route found signed in",
	"UsersWithRoleSource":     "the people a provider of one tenant gave a role to, read inside the deletion of that provider",
	"OwnedSharedSpaces":       "the spaces one person owns: same-tenant by construction, for a person already found in scope",
	"SetSiteAdmin":            "a user already found in scope",
	"SetDisabled":             "a user already found in scope",
	"UpdateGroup":             "a group already found in scope",
	"DeleteGroup":             "a group already found in scope",
	"GroupSourceOf":           "a group already found in scope",
	"ListGroupSpaces":         "a group already found in scope",
	"GroupSources":            "groups by ids already read in scope",
	"ListSpaceGroups":         "a space already opened by the caller",
	"UserSpaceGroups":         "a space already opened by the caller",
	"ListEffective":           "a space already opened by the caller",
	"SpaceRoleHolders":        "the holders of a space role the caller has already found in its own tenant, by id",
	"SpaceRolePerms":          "a role of the space's own organisation, the join compares the two tenants; the space is already found in scope",
	"GroupSpacePerms":         "a group already found in scope; a role counts only in the space's own organisation (the join compares the tenants)",
	"DropDanglingSpaceRoles":  "a space the restore has just put back, and the roles of its own organisation",
	"ListHeldDrafts":          "background job: held drafts of every tenant",
	"SpaceDrafts":             "a space already found in scope, for its deletion",
	"PageDrafts":              "a space already opened",
	// --- linking statements: the statement itself joins both rows on one tenant ---
	"AddMember":           "INSERT ... SELECT joining the space and the user on tenant_id",
	"AddSpaceGroup":       "INSERT ... SELECT joining the space and the group on tenant_id",
	"AddLocalMembers":     "INSERT ... SELECT joining the group and each person on tenant_id",
	"ApplySynced":         "INSERT ... SELECT joining the group and the person on tenant_id",
	"TransferOwnership":   "INSERT ... SELECT joining the space and the new owner on tenant_id",
	"RestoreSpaceRows":    "INSERT ... SELECT joining the space and each person and group on tenant_id; the item was found in scope by the caller",
	"RecycledView":        "reads the records of an item already found in scope, and a person's name by id",
	"GetUserAny":          "the recycle bin and the audit log name a person who is deleted; the caller found them through an item in scope",
	"PurgeUserData":       "the purge of a person's item, which the caller found in scope; or the server's own job",
	"RestoreUserRows":     "the restore of a person's item, which the caller found in scope",
	"TenantsOf":           "the tenant of each id a bulk job works on, for its queue; the ids were checked in the caller's scope when the job was confirmed",
	"LeaveSpace":          "one person's membership of a space already found, by ids; reads the other owners of that space",
	"BeginUserDeletion":   "the record of a deletion of a person the caller found in scope (GetUser), by id",
	"NoteUserDeletion":    "the record of a deletion of a person the caller found in scope, by id",
	"PendingUserDeletion": "the record of a deletion of a person the caller found in scope (GetUser), by id",
	"HoldAppleDeletions":  "background job: the deletions that wait for a sign-in with one of the site's providers, of every tenant",
	"SureUserDeletion":    "the record of a deletion of a person the caller found in scope (GetUser), by id",
	"ForgetUserDeletion":  "the record of a deletion of a person the caller found in scope, by id",
	"SweepTombstones":     "background job: the rows of purged people that nothing refers to, of every tenant",
	// --- inserts: the tenant is a column of the new row, chosen by the caller ----
	"InsertUser":   "the new row carries its tenant",
	"InsertSpace":  "the new row carries its tenant",
	"InsertGroup":  "the new row carries its tenant",
	"InsertInvite": "the new row carries its tenant",
	"InsertAudit":  "each row carries its tenant, or takes its user's",
	// --- the tenants table and the layers of settings are not a tenant's data -----
	"CountTenantRows": "counts the rows of one tenant to refuse deleting it",
	// --- 2.7: GitHub. A connection is its user's, a remote its space's; the App is
	// the server's own, and each installation has one owner, a person or a tenant ---
	"CountGitHubSpaces":             "the App's own count, shown to site administrators only",
	"CountGitSpaces":                "the count of plain-address remotes, shown to site administrators only",
	"GitHubSpaceCounts":             "the count per installation, shown to the installation's owner (whose installation the caller checked)",
	"SpacesOnGitHubInstallation":    "the spaces on one installation, listed to its owner only (the caller checked the owner); the owner's own spaces sync through it",
	"LoseUserRemotes":               "the remotes a person's own tokens synced, by the person and the provider: called in the transaction that removes the tokens",
	"RepoInUse":                     "is this repository some space's remote: the check of any space that connects one, which asks of the whole table",
	"TargetUseByTenant":             "the remotes at a target counted for each tenant: the confirmation of a site setting, which runs for the whole site",
	"StorageTargetSpaceCounts":      "the count of a tenant's target's spaces, by the ids of targets the caller already found for its tenant",
	"RestoreInstallationAccessLost": "the owner's remotes through one installation (by owner, a tenant), when GitHub lifts its suspension",
	"RebindStorageTargets":          "a tenant's own broken targets and their remotes, by the tenant that claimed the installation again",
	"SpaceOwnership":                "the tenant of a space whose remote is being given a token, by its id, to check the installation is its owner's",
	"CountUserGitHubSpaces":         "the spaces syncing through one person's connection: same-tenant, as connecting checks",
	"GetGitHubApp":                  "the GitHub App of a provider: its record is the config of the GitHub provider row",
	"GetGitHubProviderRow":          "a GitHub provider by id: the registry's rule says who sees it (the site's, or its organisation's own)",
	"ListGitHubProviders":           "the server's GitHub providers, loaded at start; visibility by owner is the registry's rule",
	"CountGitHubProviders":          "how many GitHub providers an owner has, for the limit of making one",
	"InsertGitHubProvider":          "makes a GitHub provider for the owner the caller names (the route, never the client)",
	"PutGitHubApp":                  "the GitHub App set up by a site administrator, on the GitHub provider row",
	"CompareAndSetGitHubApp":        "what a re-check of the GitHub App found, written only to the App it was made with",
	"RemotesLike":                   "the working remotes on one host, to ask the host with one of their credentials: the server's own check",
	"LockProvider":                  "a lock of a provider row by its id, taken by writes that already checked who may make them",
	// --- 3.8: GitLab and Gitea providers. A provider is the server's own (or its
	// tenant's: owner), set up by site administrators; a connection and a reminder are
	// their user's; the account link is unique per provider on the whole server ---
	"ListProviders":           "the sign-in providers of every owner, loaded at start and shown to site administrators; the service keeps a tenant's apart from the site's",
	"GetProvider":             "a sign-in provider by its id, for site administrators",
	"InsertProvider":          "a sign-in provider made by a site administrator",
	"UpdateProvider":          "a sign-in provider changed by a site administrator",
	"DeleteProvider":          "a sign-in provider removed by a site administrator; the accounts linked to it go with it",
	"LockProviderGroups":      "serialises a sign-in's group sync with a change of the provider",
	"SetProviderStatus":       "what a fetch of the provider's discovery document or metadata found",
	"ListConnProviderRows":    "the server's providers, loaded at start and shown to site administrators; visibility by owner is the registry's rule",
	"GetConnProviderRow":      "a provider by its id, for administrators and the provider's own reads",
	"CountConnProviderRows":   "how many providers an owner has, for the limit",
	"InsertConnProviderRow":   "a provider set up by a site administrator",
	"UpdateConnProviderRow":   "a provider changed by a site administrator",
	"SetConnProviderState":    "what a check of a provider's host found, written only to the application it was made with",
	"CountProviderSpaces":     "the provider's own count, shown to site administrators only",
	"CountUserProviderSpaces": "the spaces syncing through one person's connection: same-tenant, as connecting checks",
	"PutRepoLeftover":         "a reminder of the caller's own, by the id of a user already found",
	"ListRepoLeftovers":       "the caller's own reminders, by the id of a user already found",
	"DeleteRepoLeftover":      "the caller's own reminder, by the id of a user already found",
	"RolesHeldBy":             "the roles of one organisation held by a subject, read by the tenant the caller was found in; the join on the roles' tenant is what keeps another organisation's subject out",
	"MemberStanding":          "one person's roles on a space already found: memberships are same-tenant by construction",
	"GetRemote":               "the remote of a space already opened by the caller",
	"AssetRemotesOf":          "the attachment repositories of the spaces the caller names, its own",
	"PutRemote":               "the remote of a space already opened, or one being made in the caller's tenant",
	"UpdateRemoteStatus":      "the remote of an open space, by its id",
	"DeleteRemote":            "the remote of a space already opened by the caller",
	"RemoteStates":            "the server's map of sync states, read by space id",
	"SetAssetsFoundEmpty":     "the attachment repository of a space the server has open, by its id",
	"MarkAssetsUsed":          "the attachment repository of an open space, by its id",
	"MarkAssetsMoved":         "the attachment repository of a space whose move the server runs, by its id",
	"SetAssetsMoveJob":        "the attachment repository of a space already opened by the caller",
	"AssetsListingHead":       "the attachment repository of a space the server syncs or has opened, by its id",
	"AssetRepositories":       "the server's map of spaces with an attachment repository, read by space id",
	// --- 3.1: server storage. The disk, its policy and the cache of clones are the
	// server's own (site administrators only, docs/design/milestones/phase-3-tenants.md, the 3.3 table); a space's
	// records are reached by the id of a space already found ---
	"GetSpaceStorage":      "the storage record of a space already found, by its id",
	"GetSpaceMode":         "the storage mode of a space already found, by its id",
	"StampFirstAttachment": "a space the server writes into, by its id",
	"ListStorageMoves":     "one tenant's spaces, by the tenant id the route already judged (tenant.storage.read in that tenant)",
	"TouchSpaceUsed":       "records the use of a space already opened, by its id",
	"SetSpaceCache":        "the cache state of a space being evicted or restored, by its id (the eviction is the server's)",
	"SetSpaceCacheKept":    "the cache state of an open space, by its id",
	"SetSpacePinned":       "a site administrator keeps a space on the server's disk",
	"SetSpaceExempt":       "a site administrator exempts a space from the site's requirement of a remote",
	"SetRemoteURL":         "the sync of one space follows its repository to the address it was renamed to",
	"StartAtFirstSignIn":   "the sign-in of one person dates the personal space made ahead for them",
	"SetSpaceIndexBytes":   "the size of the index of a space being evicted, by its id",
	"SetRemoteExempt":      "a site administrator exempts a person already found in scope from the site's requirement of a remote",
	"SpacesInCacheState":   "the server's map of cache states, read by space id",
	"PolicyFactsOf":        "GetPolicyFacts of spaces already listed, by their ids",
	"GetPolicyFacts":       "what the site's requirement of a remote looks at in a space already found, by its id",
	"PreviewPolicy":        "what a change of the site's requirement would do across the server, counts for site administrators only",
	"PreviewInHistory":     "a count of the site's preview, which only site administrators ask: every space",
	"DiskAttachmentBytes":  "the server's disk, for the storage budget of the whole site",
	"SumStorage":           "the server's disk, shown to site administrators only",
	"IdleSpaces":           "background job: the eviction and the archive of idle spaces of every tenant from the server's disk",
	"SetSpaceKept":         "a tenant administrator keeps a space already found in their scope from being archived",
	"NoteCloneGone":        "the clone of a space being evicted or archived, by its id",
	"SetSpaceArchived":     "the end of an archive, by the id of a space the server has just archived",
	"ArchivedAt":           "the server's map of archive times, read by space id",
	"NoteRestored":         "the end of a restore, by the id of a space the server has just restored",
	"TopSpacesByBytes":     "the server's disk, shown to site administrators only: the spaces of every tenant that hold the most",
	"TopTenantsByBytes":    "the server's disk, shown to site administrators only: the tenants whose spaces hold the most",
	"SpaceTenants":         "the tenant of each space an in-memory cache names, by id",
	"PinnedSpaceIDs":       "background job: the spaces kept on the server's disk, of every tenant",
	"PrefetchSpaces":       "the prefetch of one person's own spaces: by the ids of the list the manager holds for them, whatever tenant each is in",
	"UserLastActive":       "when one person already found was last active, by id",
	// --- 3.6: the site's storage organisation. Its repositories, targets and the
	// spaces in it are the server's own, reached by the ids the server recorded ---
	"RebindSiteTargets":       "the site's own targets on one GitHub account and the remotes at them, by the account's id (site administrators only)",
	"RestoreTargetAccessLost": "the remotes at a target of the site that is reached again, by the target's id (site administrators only)",
	"SiteRepoPointedTo":       "the last look before the server deletes a repository of the site's organisation: what points to it, by the ids recorded",
	"SiteTargetHolds":         "what still needs a target of the site, by the target's id (site administrators only)",
	"SpaceLocation":           "where a space already found is stored, by its id",
	"SpaceTenantAny":          "the tenant of a space the server records, live or recycled, by its id (the audit of a deletion in the site's organisation)",
	"SpaceKnown":              "whether the server has a space, by an id read from a repository of the site's organisation (the rebuild)",
	"QueueSizeNow":            "puts a space the server just moved or rebuilt first in the queue of the background measurement, by its id",
	"SpaceUsageBytes":         "one number of a space whose move the manager is planning, by its id",
	"PublishBySlug":           "the lookup of a public address by the space's public name, before anyone is known: the name is unique across tenants and the answer carries the tenant",
	"PublishOfSpace":          "the same lookup by the space's id, for the background rendering of its public pages",
	"AutoCleanSpaces":         "background job: the daily cleanup of attachments no page refers to goes through one tenant's spaces at a time, by the tenant id the server lists itself",
	"PersonInTenant":          "whether the administrator who runs a rebuild is in the tenant a repository names, by ids",
	"GrantStandings":          "how the owners of grants the caller already listed within its reach hold the spaces those grants name, by the grants' ids",
}

func TestEveryStoreMethodThatTouchesTenantTablesTakesAScope(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := files["store"]
	if pkg == nil {
		t.Fatal("package store not found")
	}
	var missing, stale []string
	seen := map[string]bool{}
	for name, f := range pkg.Files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() || fn.Body == nil {
				continue
			}
			if fn.Recv != nil {
				continue // methods of Store: tenants.go (the tenants table) and plumbing
			}
			if !touches(fn.Body) {
				continue
			}
			seen[fn.Name.Name] = true
			hasScope := false
			for _, p := range fn.Type.Params.List {
				if id, ok := p.Type.(*ast.Ident); ok && id.Name == "Scope" {
					hasScope = true
				}
			}
			_, allowed := scopeAllowlist[fn.Name.Name]
			switch {
			case hasScope && allowed:
				stale = append(stale, fn.Name.Name+" takes a Scope and is still on the allowlist")
			case !hasScope && !allowed:
				missing = append(missing, fn.Name.Name)
			}
		}
	}
	for name := range scopeAllowlist {
		if !seen[name] && scopeAllowlist[name] != "" {
			stale = append(stale, name+" is on the allowlist but touches none of the tenant tables, or is gone")
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	for _, m := range missing {
		t.Errorf("%s touches users, spaces, groups, invites, audit_log or a GitHub table (providers, repo_leftovers, remotes), space_measure or guest_log and takes no Scope: give it one, or put it on the allowlist with the reason", m)
	}
	for _, s := range stale {
		t.Error(s)
	}
}

// touches reports whether a function body has a string literal (a query) that
// names one of the tenant tables as a table (after FROM, JOIN, INTO, UPDATE), or
// calls lockRow with the name of one: lockRow builds its query from the table
// it is given, so the table is read from the call.
func touches(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "lockRow" && len(call.Args) >= 3 {
				if lit, ok := call.Args[2].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if table, err := strconv.Unquote(lit.Value); err == nil && sqlTable.MatchString("FROM "+table) {
						found = true
					}
				}
			}
			return true
		}
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		if sqlTable.MatchString(s) {
			found = true
		}
		return true
	})
	return found
}

// guest_log is a tenant's, with addresses that only site administrators see;
// space_measure (the queue of the background measurement) is a tenant's too:
// each row carries the space's tenant_id.
// The tables of 2.7 count as well: a GitHub connection is a user's and a remote
// a space's, so a function that reaches them across users needs a reason.
var sqlTable = regexp.MustCompile(`(?is)\b(FROM|JOIN|INTO|UPDATE)\s+(users|spaces|groups|invites|audit_log|github_authorizations|github_installations|github_installation_tenants|github_leftovers|providers|repo_leftovers|remotes|space_measure|guest_log)\b`)

// A function that reads people leaves out the ones in the recycle bin
// (docs/api.md, "Deleting a user": a deleted person is invisible). A query on the
// users table that does not say deleted_at is on this list with the reason.
var deletedAllowlist = map[string]string{
	"StillInAudience":         "its condition is audienceWhere, which leaves out the deleted",
	"recipientDevices":        "its callers' condition (audienceWhere, AnnouncementRecipients) leaves out the deleted",
	"GetNewsMail":             "the caller's own, by their id: a deleted person has no session",
	"spaceGrantsCond":         "the grants that name a space, by their owners' ids: a deleted person's are revoked",
	"where":                   "the condition of the lists of grants, by the owners of grants: a deleted person's are revoked",
	"GetPushChoice":           "the caller's own, by their id: a deleted person has no session",
	"ChangePushChoice":        "the caller's own, by their id: a deleted person has no session",
	"LockPeopleShared":        "locks the rows of people already found, by id: what is written after it asks for the state of each",
	"ReportPeople":            "a report names a person who is in the recycle bin as before; a purged one has no id in it",
	"addUsage":                "finds the tenant a person's usage row is under; a deleted person keeps their row until the purge",
	"MembershipMismatches":    "the invariant covers every account that has a tenant, deleted ones included: their rows stay as they were",
	"LinksWithoutMembership":  "the invariant covers every link of every person, deleted ones included: their rows stay as they were",
	"DeleteExpiredSessions":   "background job: an expired session of a deleted person ends too; the subquery only tells site administrators apart",
	"EndSessionsByMethod":     "ends the sessions that started through a provider when it is deleted, whatever tenant their people are in",
	"GetUserAny":              "names a deleted person on purpose: the recycle bin and the audit log show them",
	"GetUserState":            "reads whether a person is deleted",
	"PlanUserDeletion":        "its first read is GetUser; the other queries are of people who are members of spaces of the person, filtered where it matters",
	"FinishUserDeletion":      "marks the person: it reads and writes a row that is not deleted yet",
	"RestoreUserRows":         "restores a deleted person",
	"PurgeUserData":           "purges a deleted person",
	"HoldAppleDeletions":      "leaves out those whose deletion has begun; the row of one who is deleted already is only put off, or purged by its job",
	"SureUserDeletion":        "the record of a deletion under way, of a person who is not deleted yet",
	"PendingUserDeletion":     "the record of a deletion under way, of a person who is not deleted yet (or who was just marked, in the same transaction)",
	"SweepTombstones":         "the sweep of purged people",
	"RecycledView":            "the name of the author of a draft kept in an item",
	"RecordFolderMove":        "",
	"HasUsers":                "whether the server has any account at all (setup): a deleted person's row counts",
	"UpdateProfile":           "reads the address of the account it was given, by id, to keep who vouched for it",
	"SetPrimaryEmail":         "reads the address of the account it was given, by id, to tell a change of the address from a mark on it",
	"GetPolicyFacts":          "whether an owner of a space is exempt: the owners of a live space are not deleted",
	"PolicyCountsIn":          "the same, counted for the whole server",
	"PreviewPolicy":           "the same, for a policy that is not in force",
	"askedSQL":                "whether an owner of a space is exempt, as a condition: the owners of a live space are not deleted",
	"ListAllSpaces":           "the owner of each space of a page: the owners of a live space are not deleted",
	"queryAdminSpaces":        "the owner of each space of a page: the owners of a live space are not deleted",
	"deadlineCond":            "whether an owner of a space is exempt: the owners of a live space are not deleted",
	"CountDays":               "the spaces past their last day, of the tenant asked about or, for site administrators, of every one",
	"InsertAudit":             "the tenant of the person an audit row is about, by id: the log names deleted people too",
	"ofUser":                  "the condition of a person's tenant, for the lists of tokens and grants (a deleted person's are revoked)",
	"ListMembers":             "the members of a space: a deleted person has none left",
	"GetMember":               "a member of a space: a deleted person has none left",
	"SpaceOwner":              "the owner of a space already opened: a deleted person has none left",
	"CountOtherEnabledOwners": "owners of a space already opened: a deleted person has none left",
	"MemberStanding":          "the roles of a person's memberships: a deleted person has none left",
	"ListUserSpaces":          "the spaces of a person by their own memberships: a deleted person has none left",
	"EmailVerifiedBy":         "the person's own record, by id",
	"SetEmail":                "a person already found",
	"UserQuota":               "a person already found",
	"SetUserQuota":            "a person already found",
	"UserUsageRows":           "the usage rows of people, read to put them right: a deleted person has one until they are purged",
	"RecountUsage":            "puts the usage rows right: it counts the tenant's people without the deleted",
	"CountEnabledAdmins":      "counts enabled administrators: the server's own site administrators, the deleted left out",
	"DisabledSpaces":          "",
	"ListHeldDrafts":          "held drafts of people: a deleted person's are purged with them",
	"PageDrafts":              "the drafts of a page, with the names of their authors",
	"SpaceDrafts":             "the drafts of a space, with the names of their authors",
	"ListAPITokens":           "tokens with their owners' names: a deleted person's are revoked",
	"ListOAuthGrants":         "grants with their owners' names: a deleted person's are revoked",
	"ListUserUsage":           "",
	"GitHubSpaceCounts":       "",
	"RemoteUserState":         "",
}

func TestEveryReadOfPeopleLeavesOutTheDeleted(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := files["store"]
	reads := regexp.MustCompile(`(?is)\bSELECT\b.*\b(FROM|JOIN)\s+users\b`)
	var missing []string
	for name, f := range pkg.Files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			reading, filtered := false, false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				if reads.MatchString(s) {
					reading = true
				}
				if strings.Contains(s, "deleted_at") {
					filtered = true
				}
				return true
			})
			if reading && !filtered {
				if _, ok := deletedAllowlist[fn.Name.Name]; !ok {
					missing = append(missing, fn.Name.Name)
				}
			}
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("%s reads the users table and does not leave out deleted_at: add the condition, or put it on deletedAllowlist with the reason", m)
	}
}

// touches must see a table through a query and through lockRow, and must not
// see one that is not a tenant table: the test above stands on it.
func TestScopeTestSeesTenantTables(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		src  string
		want bool
	}{
		{`SELECT 1 FROM spaces WHERE id = ?`, true},
		{`UPDATE space_measure SET size_at = 1`, true},
		{`INSERT INTO space_measure(space_id) VALUES (1)`, true},
		{`DELETE FROM guest_log WHERE id < 'a'`, true},
		{`SELECT 1 FROM site_records`, false},
	} {
		if got := touchesSrc(t, "_ = `"+c.src+"`"); got != c.want {
			t.Errorf("%s: touches = %v", c.src, got)
		}
	}
	for _, c := range []struct {
		call string
		want bool
	}{
		{`lockRow(ctx, q, "spaces", id)`, true},
		{`lockRow(ctx, q, "groups", id)`, true},
		{`lockRow(ctx, q, "users", id)`, true},
		{`lockRow(ctx, q, "site_records", id)`, false},
		{`other(ctx, q, "spaces", id)`, false},
	} {
		if got := touchesSrc(t, c.call); got != c.want {
			t.Errorf("%s: touches = %v", c.call, got)
		}
	}
}

func touchesSrc(t *testing.T, stmt string) bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package store\nfunc F() {\n"+stmt+"\n}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	return touches(f.Decls[0].(*ast.FuncDecl).Body)
}
