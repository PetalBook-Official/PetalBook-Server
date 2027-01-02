package settings

import (
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/engine/filetypes"
	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

// Keys of the settings.
const (
	// RegistrationMode is who may make an account: open, invite or closed. The
	// site's value governs the people who belong to no organisation (the default
	// tenant); an organisation has its own, which the site's does not bound.
	RegistrationMode    = "registration.mode"
	RegistrationDomains = "registration.domains"
	RegistrationPerHour = "registration.perHour"
	// RegistrationApproval holds every new membership that someone starts themselves
	// (a registration, a single sign-on that would join, a domain's automatic join,
	// an account joining by domain) as a request its administrators decide.
	RegistrationApproval = "registration.approval"
	// GroupsAdminsAppoint lets a group's administrators mark and unmark the group's administrators.
	// Off, only the organisation's administrators do.
	GroupsAdminsAppoint = "groups.adminsAppoint"
	LegalTermsURL       = "legal.termsUrl"
	LegalPrivacyURL     = "legal.privacyUrl"
	// LegalVersion names the version of a layer's terms: when it changes, everyone
	// the layer applies to agrees again. At most MaxLegalVersion characters.
	LegalVersion = "legal.version"
	// LegalContact is where people reach whoever runs the layer: an email address
	// or an https page, "" for none.
	LegalContact = "legal.contact"

	// AdminViewAsNotify is whether the person is told that an administrator views
	// the app as them: "none", "after" (told when the view starts) or "before"
	// (asked first). AdminViewAsApproval is whether a view as a person, and an
	// administrator's export of a person's data, needs a second administrator's
	// approval. Site and tenant.
	AdminViewAsNotify   = "admin.viewAs.notify"
	AdminViewAsApproval = "admin.viewAs.approval"
	DailyOwn            = "daily.own"
	DailyAPI            = "daily.api"
	DailyDefault        = "daily.default"

	// AttachmentsTypes is which types of files may be attached: the list
	// filetypes.Normalize accepts.
	AttachmentsTypes = "attachments.types"
	// AttachmentsAutoCleanup is whether the server removes, once a day, the
	// attachments of a space that no page refers to, and AttachmentsAutoCleanupDays
	// how old a file must be (since it came into the space) before it goes: site,
	// tenant and space, off and 30 days by default. A layer sets the default for
	// the ones below or locks it. The space layer is the space's own row
	// (store.GetAutoClean), read by internal/spaces' daily pass.
	AttachmentsAutoCleanup     = "attachments.autoCleanup"
	AttachmentsAutoCleanupDays = "attachments.autoCleanupDays"

	// PublishingSite is whether a space's public pages may be served by this
	// server, and PublishingGithubPages whether they may be pushed to GitHub
	// Pages (Core's docs/api.md, "Public pages"): site, tenant and space,
	// off by default. A layer sets the default for the ones below or locks it. The
	// space layer is the publish section of the space's space.yml (its copy in
	// the state database is store.GetPublish).
	PublishingSite        = "publishing.site"
	PublishingGithubPages = "publishing.githubPages"

	// SharingMaxOpen is the widest step a page may be opened to (a space goes to
	// signedIn at most), SharingMaxEdit who may be given
	// more than reading (in a space and on a page), and SharingSpaceDefault what a space of an organisation is open to
	// when it is made (Core's docs/api.md, "Sharing"). See sharing.go.
	SharingMaxOpen      = "sharing.maxOpen"
	SharingMaxEdit      = "sharing.maxEdit"
	SharingSpaceDefault = "sharing.spaceDefault"
	// SharingNewPeoplePerHour is how many new people and addresses one person may
	// share pages with in an hour, SharingPeoplePerPage how many a page has at most,
	// and PeopleShowEmails whether the people of an organisation see each other's
	// addresses.
	SharingNewPeoplePerHour = "sharing.newPeoplePerHour"
	SharingPeoplePerPage    = "sharing.peoplePerPage"
	PeopleShowEmails        = "people.showEmails"
	// SharingGuestEdit is whether a page may be opened to anyone to edit, without an
	// account (Core's docs/api.md, "Editing without signing in"): off, and on only where the site and
	// the organisation both allow it. The others are its limits: the guests who edit a page
	// at once, the writes into a space's pages in an hour, the guests and waiting texts of
	// the whole site, and the days the log of guests is kept.
	SharingGuestEdit          = "sharing.guestEdit"
	SharingGuestPerPage       = "sharing.guest.perPage"
	SharingGuestWritesPerHour = "sharing.guest.writesPerHour"
	SharingGuestEditors       = "sharing.guest.editors"
	SharingGuestLogDays       = "sharing.guest.logDays"
	// PeopleHomeSearch is whom the people search of the personal home lists: all, or
	// only those one shares a space with. A whole username or address finds its person
	// either way.
	PeopleHomeSearch = "people.homeSearch"
	PeopleAll        = "all"
	PeopleKnown      = "known"

	SharingAnyone           = "anyone"
	SharingSignedIn         = "signedIn"
	SharingOrganization     = "organization"
	SharingMembers          = "members"
	SharingOrganizationRead = "organizationRead"
	SharingOrganizationEdit = "organizationEdit"

	// FilesMaxBytes is the largest file a write may create or replace:
	// site and tenant. The site's value is --max-upload and its lower rule
	// restricts a tenant to at most that (see Service.SetFileCeiling).
	FilesMaxBytes = "files.maxBytes"

	// RecycleDays is how long an item stays in the recycle bin; ExportsDays
	// and ExportsMaxBytes how long an export is kept and how much room all of them
	// may take. Site only: they use the server's disk. ExportsDays may be forced
	// for one tenant (an export's expiry is set for the tenant that made it);
	// RecycleDays and ExportsMaxBytes are server-wide.
	RecycleDays     = "recycle.days"
	ExportsDays     = "exports.days"
	ExportsMaxBytes = "exports.maxBytes"
	// The limits of exports made in the background, read when one is asked for.
	// ExportsQueueMax is how many wait on the whole server and ExportsDiskShare the
	// percent of the disk's free room (counted with what exports already take) they
	// may use together: site only, they are the server's. The three per person
	// (ExportsActivePerPerson queued or running, ExportsKeptPerPerson ready,
	// ExportsBytesPerPerson the size of those and of the ones being written) are
	// the site's and may be set for one tenant, as ExportsDays. A tenant
	// administrator's console archive is not counted against a person's: the active
	// and kept values also cap the archives of all the tenant's administrators
	// together. The site administrator's archives are held by the server-wide ones only.
	ExportsQueueMax        = "exports.queueMax"
	ExportsDiskShare       = "exports.diskShare"
	ExportsActivePerPerson = "exports.activePerPerson"
	ExportsKeptPerPerson   = "exports.keptPerPerson"
	ExportsBytesPerPerson  = "exports.bytesPerPerson"
	// ExportsMembers is who may download an export of a space (Core's docs/api.md,
	// "Exports and downloads"): the people who can read it (ExportReaders), only
	// those who manage it (ExportManagers), or nobody (ExportOff). Each value is
	// stricter than the one before; a tenant may only tighten the site's. Site and
	// tenant layers only: what the organization allows applies to every space in it.
	ExportsMembers = "exports.members"
	// DropMaxBytes is how much one person's drop area may hold in all, and
	// DropMaxFileBytes the largest file in it. Site only: the drop area belongs to
	// the person and uses the server's disk, so no organisation has a say.
	DropMaxBytes     = "drop.maxBytes"
	DropMaxFileBytes = "drop.maxFileBytes"
	// JobsMaxRunning is how many bulk actions, exports and moves run at once on
	// the server; JobsPerTenant how many for one organisation. Site only (no
	// tenant layer, as quota.*): a site rule for one tenant, or its plan, may
	// raise or cap its own. Read at each dispatch of the jobs runner.
	JobsMaxRunning = "jobs.maxRunning"
	JobsPerTenant  = "jobs.perTenant"
	// UsersEmailNonASCII is whether an address with characters outside ASCII
	// (an internationalised address: a Unicode local part, an IDN domain) may
	// be set. Site only: addresses are unique on the whole server. Off,
	// such an address is refused (400 email_not_ascii); on, it is compared in
	// store.EmailKey form. Mail to one needs a relay with SMTPUTF8.
	UsersEmailNonASCII = "users.emailNonAscii"
	// AccountsMultipleEmails is whether a person may have more than one address
	// on their account: add one (it counts once its link is followed),
	// make a verified one primary, remove one that is not. On by default; the
	// site allows, restricts or locks it and a tenant decides inside. Off,
	// the extra addresses are kept but neither shown nor used to sign
	// in. A feature: the routes that add, verify, make primary and remove
	// another address belong to it.
	AccountsMultipleEmails = "accounts.multipleEmails"
	// AccountsDisabledData is whether an account a site administrator disabled
	// may still sign in, with the proof a sign-in always needs, to download its
	// own account data and to sign out, and nothing else (a restricted session).
	// On by default; a site administrator turns it off, for example when the
	// account was disabled because it was compromised. Site only: a disabled
	// account is the server's, not an organisation's. Turned off, the restricted
	// sessions end at their next request.
	AccountsDisabledData = "accounts.disabledData"

	// StorageAssets is where the attachments of a new space go: "space" (its own
	// repository), "repository" (<name>-assets on a provider) or "bucket" (the
	// site's S3-compatible bucket, available only while the site has one). Site
	// and tenant; the space's owner chooses inside what is left (see AssetsRule).
	StorageAssets = "storage.assets"
	// StorageAssetsOwnExempt is whether a tenant that stores on its own target is
	// left out of the site's StorageAssets default and lock. Site only; a site
	// administrator may force it for one tenant.
	StorageAssetsOwnExempt = "storage.assets.ownStorageExempt"
	// The requirement of an attachment repository: whether it has a level and days
	// of its own (site and tenant), that level (as StorageRemotesScope) and the
	// site's days. Read only while separate is on.
	StorageAssetsSeparate  = "storage.assets.separate"
	StorageAssetsScope     = "storage.assets.scope"
	StorageAssetsGraceDays = "storage.assets.graceDays"

	// The features: whole things a tenant may or may not have. A site
	// administrator turns one off for one tenant with a rule (value false,
	// locked), or a plan does; a feature is on unless a rule says otherwise
	// (MailOwnSender: off unless).
	FeatureOwnSSO        = "features.ownSso"
	FeatureDomains       = "features.domains"
	FeatureIdPAdmins     = "features.idpAdmins"
	FeatureAdminView     = "features.adminView"
	FeatureAuditDownload = "features.auditDownload"
	// FeatureTenantAudit is whether a tenant's administrators read the
	// tenant's audit log (the tenant console's audit tab and its routes). On
	// unless a rule says otherwise; a tenant made after the site's
	// TenantsNewAuditDefault was set gets a locked rule from it (StampNewTenant),
	// and a site administrator changes it for one tenant by hand. The rows are
	// written either way; the site audit is not bound by it.
	FeatureTenantAudit    = "features.tenantAudit"
	MailOwnSender         = "mail.ownSender"
	FeatureOwnCaptcha     = "features.ownCaptcha"
	FeatureOwnConnections = "features.ownConnections"
	FeatureOwnDaily       = "features.ownDaily"
	// FeatureGitHubConnect is whether people and organisations may install the
	// site's GitHub App on their own GitHub account and sync with it: a site
	// switch, turned off for one tenant by a rule.
	FeatureGitHubConnect = "features.githubConnect"
	// FeatureOwnGitHub is whether an organisation adds its own GitHub provider
	// (an App on its own GitHub Enterprise Server). Off by default: the site
	// turns it on, for all or by a rule for one tenant.
	FeatureOwnGitHub = "features.ownGithub"
	// FeatureCustomRoles is whether an organisation makes its own roles
	// (tenant.roles.manage). Off, the roles it made stay stored and give
	// nothing; on again, they give what they gave.
	FeatureCustomRoles = "features.customRoles"
	// FeatureSCIM is whether an organisation's identity provider may provision
	// its people and groups through /scim/v2/. Off until an
	// organisation, or the site for it, turns it on.
	FeatureSCIM = "features.scim"
	// FeatureFeedback is whether people may send feedback from inside the app, to
	// their organisation's administrators or the site's (item 7). On unless an
	// organisation, or the site for it, turns it off; what was sent stays readable.
	FeatureFeedback = "features.feedback"
	// FeatureOffline is whether devices may take in what changed in an
	// organisation's spaces, to keep copies of them. Off, what they wrote before
	// is still accepted (POST /api/app/spaces/{space}/apply).
	FeatureOffline = "features.offline"
	// The apps people sign in to (native sign-in). AppsAccess is whether they may, AppsPlatforms on which
	// platforms: at the site for signing in at all, in an organisation for entering it from an app. A sign-in
	// ends after AppsIdleDays without use, and AppsMaxDays after it was made (null: never for that); an
	// organisation's say how long the sign-in proves the person to it.
	AppsAccess    = "apps.access"
	AppsPlatforms = "apps.platforms"
	AppsIdleDays  = "apps.idleDays"
	AppsMaxDays   = "apps.maxDays"
	// AppsMinVersion and a platform is the lowest version of that app the server talks to ("": any).
	AppsMinVersion = "apps.minVersion."
	// FeedbackPublicURL is the address of the project's public discussion site,
	// which the feedback dialog offers for ideas and votes ("" for none).
	FeedbackPublicURL = "feedback.publicUrl"
	// ModerationRespondHours is the time in which reports are to be closed: shown to
	// who reports, and what makes a report overdue. ModerationKeepDays is how long a
	// closed report is kept.
	ModerationRespondHours = "moderation.respondHours"
	ModerationKeepDays     = "moderation.keepDays"
	// ModerationFilter is what the word filter does with public text and names: off, flag or refuse. ModerationWords
	// are the words an administrator added, a document {refuse, flag, allow} with routes of its own (words.go); an
	// organisation's are added to the site's.
	ModerationFilter = "moderation.filter"
	ModerationWords  = "moderation.words"

	// WelcomeSpace is the space whose pages are copied into each new person's personal space (Core's docs/api.md,
	// "Welcome pages"): a space id, "" for none. Site and tenant; a lock of the site's forces it everywhere. The
	// check that the space exists and fits is the server's (internal/api/welcome.go).
	WelcomeSpace = "welcome.space"

	// StorageMode is where a tenant's new spaces may sync: on the server's
	// storage, on a target of the person's own, or on a target of the tenant's.
	StorageMode = "storage.mode"
	// StoragePinnedBytes is what the tenant's administrators may pin.
	StoragePinnedBytes = "storage.pinnedBytes"
	// StorageMoveCooldownHours is how long after a move of a space the next one
	// of the same kind waits (0: not at all).
	StorageMoveCooldownHours = "storage.moveCooldownHours"
	// StorageTargetCreatesPerHour is how many repositories a tenant's spaces
	// may make at its storage target in an hour (a burst of 20 at most): the
	// site's value, which a rule for one tenant may replace.
	StorageTargetCreatesPerHour = "storage.target.createsPerHour"

	// What a tenant may use in all: set for a tenant by a site rule or its
	// plan, never by the tenant (no tenant layer); null is no limit.
	// QuotaPeople is refused when an account would be made over it (see
	// auth.Service.CreateUser).
	QuotaPeople = "quota.people"
	QuotaSpaces = "quota.spaces"
	QuotaBytes  = "quota.bytes"
	QuotaPages  = "quota.pages"

	// What a tenant may ask of the server: requests per minute with a token and
	// with MCP, mail a day, outgoing calls a minute. null is no limit (for the
	// outgoing calls, the site's own outbound.tenantPerMinute).
	RateAPIPerMinute      = "rate.apiPerMinute"
	RateMCPPerMinute      = "rate.mcpPerMinute"
	RateMailPerDay        = "rate.mailPerDay"
	RateOutboundPerMinute = "rate.outboundPerMinute"

	// What third-party apps and API tokens may do (access.go): nothing, reading, or
	// writing. thirdParty.access governs /mcp and has a space layer too; tokens.access
	// governs what an API token does.
	ThirdPartyAccess = "thirdParty.access"
	TokensAccess     = "tokens.access"
	// Which apps may be connected, a document; and how many days an app's grant
	// and an API token last (null: no limit).
	ThirdPartyApps    = "thirdParty.apps"
	ThirdPartyMaxDays = "thirdParty.maxDays"
	TokensMaxDays     = "tokens.maxDays"
	// LimitsCredentialPerMinute is how many requests one API token or one OAuth
	// grant may make a minute, on top of the tenant's rate.* limits: the
	// site's value is the default, a tenant may lower it for its own credentials.
	LimitsCredentialPerMinute = "limits.credentialPerMinute"
	// FeatureTenancy is whether tenants besides the default one may exist.
	FeatureTenancy = "features.tenancy"
	// FeaturePasskeys is whether passkeys may be used to sign in.
	FeaturePasskeys = "features.passkeys"

	// TenantsNewAuditDefault is the value of FeatureTenantAudit a tenant is
	// made with (off by default). Site level only: it is read once, when the
	// tenant is made, and a later change touches no tenant that exists.
	TenantsNewAuditDefault = "tenants.newAuditDefault"

	// Organisations people create themselves (docs/design/3-6-c.md, 2): the
	// switch, how many one person may make, an optional cap per hour for the
	// whole server, and the plan a new one starts with (a plan's slug, "" for
	// none). Site level only: the tenant does not exist yet, and making one takes
	// the server's resources.
	FeatureOrgCreation   = "features.orgCreation"
	OrgCreationPerPerson = "orgCreation.perPerson"
	OrgCreationPerHour   = "orgCreation.perHour"
	OrgCreationPlan      = "orgCreation.plan"
	orgCreationWhy       = "a tenant does not exist yet; creating one takes the site's resources"

	// DomainsChecksPerMinute is how many checks of a claimed email domain's
	// DNS record people may ask for in a minute on the whole server ("Check
	// now"; each tenant has its own hour and each domain its own minute too).
	DomainsChecksPerMinute = "domains.checksPerMinute"

	// DomainsJoinRole is the role a person gets who joins an organisation by
	// the domain of their address, automatically or when an administrator
	// approves the request: one of store.JoinRoles, never an
	// administrator's.
	DomainsJoinRole = "domains.joinRole"

	// SigninSocial is which of the site's social sign-in providers the people
	// of a tenant may use: their slugs, or ["*"] for every one. Site
	// and tenant: the site's value is the default, and its lower rule (or a
	// lock in a rule for one tenant) says whether a tenant prunes it. It is
	// read after a sign-in has found its account: an identity of a provider
	// the account's tenant does not allow is refused (sso_error=not_allowed).
	SigninSocial = "signin.social"

	// The sign-in policy, the same for every tenant: the sign-in page comes
	// before any tenant is known.
	SigninMode               = "signin.mode" // dual, sso_first, sso_redirect or local_only
	SigninSSOOnly            = "signin.ssoOnly"
	SigninEmailCode          = "signin.emailCode"    // sign-in (and sign-up) by a code mailed to the address
	SigninEmailFirst         = "signin.emailFirst"   // the sign-in page asks for the address first, then decides the next step
	SigninPasskeyRoles       = "signin.passkeyRoles" // the roles that must hold a passkey: admin, member
	SigninLockoutEnabled     = "signin.lockout.enabled"
	SigninLockoutMinutes     = "signin.lockout.minutes"
	SigninLockoutScope       = "signin.lockout.scope" // ip_account, ip or account
	SigninPerMinute          = "signin.perMinute"
	SigninMaxFailures        = "signin.maxFailures" // of what was typed, and of it with the address
	SigninMaxAddressFailures = "signin.maxAddressFailures"
	SigninWindowMinutes      = "signin.windowMinutes"
	SessionsIdleDays         = "sessions.idleDays"
	SessionsMaxDays          = "sessions.maxDays"
	CaptchaProvider          = "captcha.provider" // image, turnstile, recaptcha or hcaptcha
	CaptchaContexts          = "captcha.contexts" // {login, invite, setup, forgot, register: {on, when, failures}}

	// The server's storage policy: the requirement of a remote, the limit
	// on spaces that have none, the hosts a remote may be on, and the cache of
	// clones and attachments on the server's own disk.
	StorageRemotesRequire   = "storage.remotes.require" // "" (none), "any" or a provider's id
	StorageRemotesScope     = "storage.remotes.scope"   // new or all
	StorageRemotesGraceDays = "storage.remotes.graceDays"
	StorageLocalMaxBytes    = "storage.localSpaces.maxBytes"
	StorageHosts            = "storage.hosts"

	// The storage pressure controller: the site's storage budget and its
	// advanced section (the evict and archive days and prefetch also have a
	// tenant layer, below, as keys of their own). A limit that is null is
	// "the default": for the bands and the days, the preset's; for the others,
	// the built-in one. They replace cache.evictAfterDays, cache.minIdleHours,
	// cache.clonesBytes, cache.minFreeBytes and cache.assetsBytes.
	StorageSiteBudget = "storage.siteBudget"
	// StorageAdvanced is one document of the fields set by hand; the StorageAdv*
	// names are the paths of its fields (a dot goes into an object).
	StorageAdvanced                = "storage.advanced"
	StorageAdvPreset               = "preset"
	StorageAdvMode                 = "mode"
	StorageAdvBandElevated         = "bands.elevated"
	StorageAdvBandHigh             = "bands.high"
	StorageAdvBandCritical         = "bands.critical"
	StorageAdvHysteresis           = "hysteresis"
	StorageAdvReserveBytes         = "reserveBytes"
	StorageAdvAttachmentCacheBytes = "attachmentCacheBytes"
	StorageAdvAttachmentCacheMode  = "attachmentCacheMode"
	StorageAdvAttachmentCacheMax   = "attachmentCacheMaxFileBytes"
	StorageAdvAttachmentCacheDays  = "attachmentCacheDays"
	StorageAdvEvictDays            = "evictDays"
	StorageAdvEvictDaysElevated    = "evictDaysElevated"
	StorageAdvArchiveDays          = "archiveDays"
	StorageAdvArchiveDaysHigh      = "archiveDaysHigh"
	StorageAdvProtectHours         = "protectHours"
	StorageAdvMinArchiveBytes      = "minArchiveBytes"
	StorageAdvPrefetchEnabled      = "prefetch.enabled"
	StorageAdvPrefetchActiveDays   = "prefetch.activeDays"
	StorageAdvPrefetchConcurrency  = "prefetch.concurrency"

	// The fields of the advanced section that have a tenant layer, as keys of
	// their own (the site's value of each is the document's field of that name).
	// prefetch.* is read by the prefetch (internal/spaces/prefetch.go): each
	// tenant's own values decide for its spaces.
	StorageEvictDays          = "storage.advanced.evictDays"
	StorageEvictDaysElevated  = "storage.advanced.evictDaysElevated"
	StorageArchiveDays        = "storage.advanced.archiveDays"
	StorageArchiveDaysHigh    = "storage.advanced.archiveDaysHigh"
	StoragePrefetchEnabled    = "storage.advanced.prefetch.enabled"
	StoragePrefetchActiveDays = "storage.advanced.prefetch.activeDays"

	// The switches of what a tenant may borrow from the site: its SMTP
	// when the tenant has no sender of its own (MailUseSite), the daily text's
	// external interfaces and their allowance (DailyUseSiteAPIs), and the
	// connections the site configured, such as its GitHub App
	// (ConnectionsUseSiteApps). Site and tenant; on by default, as the site's
	// are what is used today. MailUseSite is read (internal/auth/tenantmail.go);
	// the other two are reserved: nothing reads them yet.
	MailUseSite            = "mail.useSite"
	DailyUseSiteAPIs       = "daily.useSiteApis"
	ConnectionsUseSiteApps = "connections.useSiteApps"

	// StoragePartialUnsupported is what happens when a space is connected to a
	// remote that cannot sync partially: "refuse" (the default) answers 409
	// partial_unsupported, "allow" clones it in full. Site and tenant; refuse
	// is the stricter.
	StoragePartialUnsupported = "storage.partial.unsupported"

	// The outgoing calls made for tenants' own configuration (docs/api.md,
	// "Outgoing requests made for a tenant"): the cap on every tenant together,
	// and the share of it one tenant has when its rate.outboundPerMinute rule
	// says none. Site only.
	OutboundPerMinute       = "outbound.perMinute"
	OutboundTenantPerMinute = "outbound.tenantPerMinute"

	// DailyLanguages are the languages the daily text's settings pages have a
	// tab for, besides all languages.
	DailyLanguages = "daily.languages"

	// LanguageDefault is the default language: a tag of the language registry.
	// It is the language of an account made with none and the last resort of
	// a text looked for by language (docs/api.md, "Languages").
	LanguageDefault = "language.default"

	// UsageOverview is whether use by platform and version is counted (store/clientusage.go).
	UsageOverview = "usage.overview"

	// AnnouncementsMailPerHour is the most e-mails of announcements sent in an
	// hour, spread evenly; AnnouncementsNewsDefault whether people who never
	// chose get product news by e-mail. Site only.
	AnnouncementsMailPerHour = "announcements.mailPerHour"
	AnnouncementsNewsDefault = "announcements.newsDefault"

	QuotaSpacesPerPerson = "quota.spacesPerPerson"
	QuotaBytesPerPerson  = "quota.bytesPerPerson"
	QuotaPagesPerPerson  = "quota.pagesPerPerson"
)

// The values of AdminViewAsNotify, loosest first.
const (
	ViewAsNone   = "none"
	ViewAsAfter  = "after"
	ViewAsBefore = "before"
)

// The values of ExportsMembers, loosest first.
const (
	ExportReaders  = "readers"
	ExportManagers = "managers"
	ExportOff      = "off"
)

// The values of RegistrationMode, loosest first. open: any way of making an
// account works. invite: only a holder of an invite link makes one (an
// organisation's own email-domain join keeps working: its administrators chose
// it). closed: nothing makes an account, invite links included.
const (
	RegOpen   = "open"
	RegInvite = "invite"
	RegClosed = "closed"
)

// baseDefinitions are most of the settings that exist, in the order the pages
// show them (Definitions adds the audit log's, see registry_audit.go).
//
// The storage policy is server-wide for now: the requirement of a remote is
// worked out by queries over every space (store.RemotePolicy), so a tenant's
// own tightening of it is later work. The GitHub App's credentials and the
// captcha's keys are not settings (records and secrets). The person layer of
// the quota.* limits is an administrator's override on the user (users.quota),
// read by internal/quota, not something a person sets for themselves.
func baseDefinitions() []*Def {
	return []*Def{
		{Key: RegistrationMode, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: RegInvite, TenantDefault: RegInvite, Choices: []string{RegOpen, RegInvite, RegClosed}, Lower: Lower{Mode: Allow}, Strict: StrictOrder},
		{Key: RegistrationDomains, Kind: List, Layers: []Layer{Site, Tenant}, Default: []string{}, Lower: Lower{Mode: Allow}, Check: checkDomains},
		{Key: RegistrationPerHour, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(50), Min: 1, Max: 10000,
			Lower: Lower{Mode: Restrict, Max: i64(50)}, Strict: StrictLower},
		{Key: RegistrationApproval, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Allow}, Strict: StrictHigher},
		{Key: GroupsAdminsAppoint, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Allow}},
		{Key: LegalTermsURL, Kind: Text, Layers: []Layer{Site, Tenant}, Default: "", Lower: Lower{Mode: Allow}, Check: checkHTTPS},
		{Key: LegalPrivacyURL, Kind: Text, Layers: []Layer{Site, Tenant}, Default: "", Lower: Lower{Mode: Allow}, Check: checkHTTPS},
		{Key: LegalVersion, Kind: Text, Layers: []Layer{Site, Tenant}, Default: "", Lower: Lower{Mode: Allow}, Check: checkLegalVersion},
		{Key: LegalContact, Kind: Text, Layers: []Layer{Site, Tenant}, Default: "", Lower: Lower{Mode: Allow}, Check: checkContact},
		// The safeguards of administrators' views of people: a tenant may
		// only tighten the site's notice, and the site decides whether it may turn the
		// approval off.
		{Key: AdminViewAsNotify, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: ViewAsNone, Choices: []string{ViewAsNone, ViewAsAfter, ViewAsBefore}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: AdminViewAsApproval, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Allow}, Strict: StrictHigher},
		// What a space may do with the daily text.
		{Key: DailyOwn, Kind: Bool, Layers: []Layer{Site, Tenant, Space}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: DailyAPI, Kind: Bool, Layers: []Layer{Site, Tenant, Space}, Default: true, Lower: Lower{Mode: Allow}},
		// The automatic cleanup of attachments no page refers to (Core's docs/api.md,
		// "Attachments no page refers to"): the days are never fewer than 7, the
		// least old a file may be to be listed at all.
		// Publishing (Core's docs/api.md, "Public pages"): both off at the site means nothing is offered below.
		{Key: PublishingSite, Kind: Bool, Layers: []Layer{Site, Tenant, Space}, Default: false, Lower: Lower{Mode: Allow}},
		{Key: PublishingGithubPages, Kind: Bool, Layers: []Layer{Site, Tenant, Space}, Default: false, Lower: Lower{Mode: Allow}},
		// Sharing: what a space may be open to (limits) and what a new space gets (Core's docs/api.md, "Sharing").
		{Key: SharingMaxOpen, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: SharingAnyone, Choices: []string{SharingAnyone, SharingSignedIn, SharingOrganization, SharingMembers}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: SharingMaxEdit, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: SharingSignedIn, Choices: []string{SharingSignedIn, SharingOrganization, SharingMembers}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: SharingSpaceDefault, Kind: Choice, Layers: []Layer{Site, Tenant, Space}, Default: SharingMembers, Choices: []string{SharingOrganizationEdit, SharingOrganizationRead, SharingMembers}, Lower: Lower{Mode: Allow}, Strict: StrictOrder},
		{Key: SharingNewPeoplePerHour, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(50), Min: 1, Max: 1000, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SharingPeoplePerPage, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(100), Min: 1, Max: 1000, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SharingGuestEdit, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SharingGuestPerPage, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(20), Min: 1, Max: 100, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SharingGuestWritesPerHour, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(60), Min: 1, Max: 1000, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SharingGuestEditors, Kind: Limit, Layers: []Layer{Site}, Default: int64(200), Min: 1, Max: 200, Lower: Lower{Mode: Allow},
			ServerWide: "the guests who edit at once share the one server"},
		{Key: SharingGuestLogDays, Kind: Limit, Layers: []Layer{Site}, Default: int64(30), Min: 1, Max: 180, Lower: Lower{Mode: Allow},
			ServerWide: "one sweep deletes the log of the whole server"},
		{Key: PeopleShowEmails, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: PeopleHomeSearch, Kind: Choice, Layers: []Layer{Site}, Default: PeopleKnown, Choices: []string{PeopleAll, PeopleKnown}, Lower: Lower{Mode: Allow}, Strict: StrictOrder,
			ServerWide: "the personal home is the site’s own"},
		// Which types may be attached (docs/api.md, "Which types may be
		// attached"): ["*"], or extensions, among which "@shown" stands for
		// what a page can show. Only what is added is judged.
		{Key: AttachmentsTypes, Kind: List, Layers: []Layer{Site, Tenant}, Default: []string{filetypes.AtShown}, Lower: Lower{Mode: Allow}, Check: checkTypes, Strict: StrictSubset, Expand: filetypes.Expand},
		{Key: AttachmentsAutoCleanup, Kind: Bool, Layers: []Layer{Site, Tenant, Space}, Default: false, Lower: Lower{Mode: Allow}},
		{Key: AttachmentsAutoCleanupDays, Kind: Limit, Layers: []Layer{Site, Tenant, Space}, Default: int64(30), Min: 7, Max: 365, Lower: Lower{Mode: Allow}},
		// The default of the daily text: the shape of /api/admin/daily's default;
		// the tenant's comes between the space's and the site's. Validated by
		// the daily text's code (see Service.Bind, Check).
		{Key: DailyDefault, Kind: Doc, Layers: []Layer{Site, Tenant}, Default: nil, Lower: Lower{Mode: Allow}},
		// The size of one file. The server's --max-upload is the default
		// (SetDefault); a layer below may only be lower until the site says else.
		{Key: FilesMaxBytes, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(10 << 20), Min: 1, Max: 256 << 20,
			Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		// Attachments are separate by default. The space layer is the owner's
		// request when the space is made, read by AssetsRule, not a stored
		// setting. A site administrator may also lock the value for one tenant.
		{Key: StorageAssets, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "repository", Choices: []string{"space", "repository", "bucket"}, Lower: Lower{Mode: Allow}},
		{Key: StorageAssetsOwnExempt, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		// The same for every tenant: one purge job keeps every tenant's items on
		// the server's disk for the same number of days.
		{Key: RecycleDays, Kind: Limit, Layers: []Layer{Site}, Default: int64(30), Min: 1, Max: 365, Lower: Lower{Mode: Allow},
			ServerWide: "one purge job keeps every tenant's recycled items on the server's disk"},
		// How long one export is kept is set when it is made, for the tenant that
		// asked: a site administrator may force it for one tenant. The room of all
		// exports together is the server's disk.
		{Key: ExportsMembers, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: ExportReaders, Choices: []string{ExportReaders, ExportManagers, ExportOff}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: ExportsDays, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(7), Min: 1, Max: 365, Lower: Lower{Mode: Allow}},
		{Key: ExportsMaxBytes, Kind: Limit, Layers: []Layer{Site}, Default: int64(20 << 30), Min: 1 << 20, Max: 1 << 50, Lower: Lower{Mode: Allow},
			ServerWide: "the room all exports take together on the server's disk"},
		{Key: ExportsQueueMax, Kind: Limit, Layers: []Layer{Site}, Default: int64(50), Min: 1, Max: 10000, Lower: Lower{Mode: Allow},
			ServerWide: "the exports waiting for the server's one low-priority lane are the server's"},
		{Key: ExportsDiskShare, Kind: Limit, Layers: []Layer{Site}, Default: int64(10), Min: 1, Max: 50, Lower: Lower{Mode: Allow},
			ServerWide: "the share of the server's disk that exports may take together"},
		{Key: ExportsActivePerPerson, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(2), Min: 1, Max: 100, Lower: Lower{Mode: Allow}},
		{Key: ExportsKeptPerPerson, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(5), Min: 1, Max: 1000, Lower: Lower{Mode: Allow}},
		{Key: ExportsBytesPerPerson, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(2 << 30), Min: 1 << 20, Max: 1 << 50, Lower: Lower{Mode: Allow}},
		{Key: DropMaxBytes, Kind: Limit, Layers: []Layer{Site}, Default: int64(1 << 30), Min: 1, Max: 1 << 50, Lower: Lower{Mode: Allow},
			ServerWide: "the drop area belongs to the person, not to an organisation, and keeps its files on the server's disk"},
		{Key: DropMaxFileBytes, Kind: Limit, Layers: []Layer{Site}, Default: int64(100 << 20), Min: 1, Max: 1 << 40, Lower: Lower{Mode: Allow},
			ServerWide: "the drop area belongs to the person, not to an organisation, and keeps its files on the server's disk"},
		// Whether the site counts how many people and devices use which platform and version (counts only).
		{Key: UsageOverview, Kind: Bool, Layers: []Layer{Site}, Default: true, Lower: Lower{Mode: Allow},
			ServerWide: "the counts are of the whole server's clients, for the site's administrators"},
		{Key: TodosEmail, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: JobsMaxRunning, Kind: Limit, Layers: []Layer{Site}, Default: int64(2), Min: 1, Max: 64, Lower: Lower{Mode: Allow},
			ServerWide: "the jobs run on the server's own cores and disk"},
		{Key: JobsPerTenant, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(1), Min: 1, Max: 64, Lower: Lower{Mode: Allow}},
		{Key: UsersEmailNonASCII, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow},
			ServerWide: "addresses are unique on the whole server"},
		{Key: AccountsMultipleEmails, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: AccountsDisabledData, Kind: Bool, Layers: []Layer{Site}, Default: true, Lower: Lower{Mode: Allow},
			ServerWide: "an account is disabled by the site's administrator, not by an organisation"},
		// What one person may use. Over the number of spaces no more are made (0 is no
		// limit, as --max-spaces 0 was); over bytes or pages their spaces are read
		// only. null is no limit.
		{Key: QuotaSpacesPerPerson, Kind: Limit, Layers: []Layer{Site, Tenant, Person}, Default: int64(3), Min: 0, Max: 10000, Lower: Lower{Mode: Allow}},
		{Key: QuotaBytesPerPerson, Kind: Limit, Layers: []Layer{Site, Tenant, Person}, Default: nil, Min: 1, Max: 1 << 50, Nullable: true, Lower: Lower{Mode: Allow}},
		{Key: QuotaPagesPerPerson, Kind: Limit, Layers: []Layer{Site, Tenant, Person}, Default: nil, Min: 1, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},

		// Machine access, and whether tenants exist at all.
		{Key: ThirdPartyAccess, Kind: Choice, Layers: []Layer{Site, Tenant, Space}, Default: MachineWrite, Choices: accessChoices(), Lower: Lower{Mode: Tighten}, Strict: StrictOrder, Outward: true},
		{Key: TokensAccess, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: MachineWrite, Choices: accessChoices(), Lower: Lower{Mode: Tighten}, Strict: StrictOrder, Outward: true},
		{Key: ThirdPartyApps, Kind: Doc, Layers: []Layer{Site, Tenant}, Default: ThirdPartyAppsDoc{Mode: AppsAny}.doc(), Lower: Lower{Mode: Allow}, Check: checkThirdPartyApps},
		{Key: ThirdPartyMaxDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: nil, Min: 1, Max: 3650, Nullable: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: TokensMaxDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: nil, Min: 1, Max: 3650, Nullable: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: FeatureSCIM, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Allow}},
		{Key: FeatureFeedback, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureOffline, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeedbackPublicURL, Kind: Text, Layers: []Layer{Site}, Default: "", Lower: Lower{Mode: Allow}, Check: checkHTTPS,
			ServerWide: "the project's discussion site is the server's"},
		{Key: ModerationRespondHours, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(72), Min: 1, Max: 720, Lower: Lower{Mode: Allow}},
		{Key: ModerationKeepDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(180), Min: 30, Max: 3650, Lower: Lower{Mode: Allow}},
		{Key: ModerationFilter, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "refuse", Choices: []string{"off", "flag", "refuse"}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: ModerationWords, Kind: Doc, Layers: []Layer{Site, Tenant}, Default: Words{}.doc(), Lower: Lower{Mode: Allow}, OwnRoute: "/api/admin/moderation/words"},
		{Key: WelcomeSpace, Kind: Text, Layers: []Layer{Site, Tenant}, Default: "", Lower: Lower{Mode: Allow}},
		{Key: FeatureTenancy, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow},
			ServerWide: "whether tenants besides the default one exist is the server's"},
		{Key: FeaturePasskeys, Kind: Bool, Layers: []Layer{Site}, Default: true, Lower: Lower{Mode: Allow},
			ServerWide: signinWhy},

		// What a new tenant starts with.
		{Key: TenantsNewAuditDefault, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow},
			ServerWide: "it is the value a tenant is made with; the tenant does not exist yet"},

		// Organisations people create themselves: off until the site allows it.
		{Key: FeatureOrgCreation, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow}, ServerWide: orgCreationWhy},
		{Key: OrgCreationPerPerson, Kind: Limit, Layers: []Layer{Site}, Default: int64(3), Min: 0, Max: 100, Lower: Lower{Mode: Allow}, ServerWide: orgCreationWhy},
		{Key: OrgCreationPerHour, Kind: Limit, Layers: []Layer{Site}, Default: nil, Min: 1, Max: 100000, Nullable: true, Lower: Lower{Mode: Allow}, ServerWide: orgCreationWhy},
		{Key: OrgCreationPlan, Kind: Text, Layers: []Layer{Site}, Default: "", Lower: Lower{Mode: Allow}, ServerWide: orgCreationWhy},

		// The checks of claimed email domains people ask for.
		{Key: DomainsChecksPerMinute, Kind: Limit, Layers: []Layer{Site}, Default: int64(60), Min: 1, Max: 100000, Lower: Lower{Mode: Allow},
			ServerWide: "the server's own resolver asks DNS for every tenant"},

		// The role of a person who joins by email domain; the organisation chooses.
		{Key: DomainsJoinRole, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: store.DefaultJoinRole, Choices: slices.Clone(store.JoinRoles), Lower: Lower{Mode: Allow}},

		// The social providers a tenant's people may use.
		{Key: SigninSocial, Kind: List, Layers: []Layer{Site, Tenant}, Default: []string{"*"}, Lower: Lower{Mode: Allow}, Check: checkSocial, Strict: StrictSubset},

		// The sign-in policy.
		// The mode of the sign-in page has no order of strictness (local_only is
		// not more or less strict than sso_redirect, only different), so it is
		// allowed, restricted or locked, never tightened. It shapes the page; the
		// site's ssoOnly is enforced whatever a tenant chooses.
		{Key: SigninMode, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "dual", Choices: []string{"dual", "sso_first", "sso_redirect", "local_only"}, Lower: Lower{Mode: Allow}},
		// An organisation may require its own single sign-on of its people; it
		// never lifts the site's.
		{Key: SigninSSOOnly, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Tighten}, Strict: StrictHigher},
		// Sign-in by a mailed code: off is stricter. An organisation may turn it
		// off for its own page, never on where the site has it off.
		{Key: SigninEmailCode, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SigninEmailFirst, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		// More roles holding a passkey is stricter. An organisation may add to the
		// site's roles, never drop one.
		{Key: SigninPasskeyRoles, Kind: List, Layers: []Layer{Site, Tenant}, Default: []string{}, Lower: Lower{Mode: Tighten}, Strict: StrictSuperset},
		{Key: SigninLockoutEnabled, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow}, ServerWide: signinWhy, Strict: StrictHigher},
		{Key: SigninLockoutMinutes, Kind: Limit, Layers: []Layer{Site}, Default: int64(15), Min: 1, Max: 10080, Lower: Lower{Mode: Allow}, ServerWide: signinWhy, Strict: StrictHigher},
		{Key: SigninLockoutScope, Kind: Choice, Layers: []Layer{Site}, Default: "ip_account", Choices: []string{"ip_account", "ip", "account"}, Lower: Lower{Mode: Allow}, ServerWide: signinWhy},
		{Key: SigninPerMinute, Kind: Limit, Layers: []Layer{Site}, Default: int64(60), Min: 1, Max: 100000, Lower: Lower{Mode: Allow}, ServerWide: signinWhy, Strict: StrictLower},
		{Key: SigninMaxFailures, Kind: Limit, Layers: []Layer{Site}, Default: int64(10), Min: 1, Max: 100000, Lower: Lower{Mode: Allow}, ServerWide: signinWhy, Strict: StrictLower},
		// Many people may share one address, so it has room for more of them than one name has.
		{Key: SigninMaxAddressFailures, Kind: Limit, Layers: []Layer{Site}, Default: int64(50), Min: 1, Max: 100000, Lower: Lower{Mode: Allow}, ServerWide: signinWhy, Strict: StrictLower},
		{Key: SigninWindowMinutes, Kind: Limit, Layers: []Layer{Site}, Default: int64(15), Min: 1, Max: 10080, Lower: Lower{Mode: Allow}, ServerWide: signinWhy},
		// The server's flags are the defaults (SetDefault). An organisation may
		// shorten the lifetimes of its own people, never lengthen them.
		{Key: SessionsIdleDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(30), Min: 1, Max: 365, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: SessionsMaxDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(90), Min: 1, Max: 3650, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: AppsAccess, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "allow", Choices: []string{"allow", AppsRefuse}, Lower: Lower{Mode: Allow}, Strict: StrictOrder},
		{Key: AppsPlatforms, Kind: List, Layers: []Layer{Site, Tenant}, Default: []string{"*"}, Lower: Lower{Mode: Allow}, Check: checkPlatforms, Strict: StrictSubset},
		{Key: AppsIdleDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(90), Min: 1, Max: 90, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: AppsMaxDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: nil, Min: 1, Max: 3650, Nullable: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: AppsMinVersion + "desktop", Kind: Text, Layers: []Layer{Site}, Default: "", Lower: Lower{Mode: Allow}, Check: checkAppVersion, ServerWide: appVersionWhy},
		{Key: AppsMinVersion + "ios", Kind: Text, Layers: []Layer{Site}, Default: "", Lower: Lower{Mode: Allow}, Check: checkAppVersion, ServerWide: appVersionWhy},
		{Key: AppsMinVersion + "android", Kind: Text, Layers: []Layer{Site}, Default: "", Lower: Lower{Mode: Allow}, Check: checkAppVersion, ServerWide: appVersionWhy},
		{Key: CaptchaProvider, Kind: Choice, Layers: []Layer{Site}, Default: "image", Choices: []string{"image", "turnstile", "recaptcha", "hcaptcha"}, Lower: Lower{Mode: Allow}, ServerWide: signinWhy},
		// Validated and made whole by internal/auth (see its BindSettings).
		// A tenant holds the forms the request is scoped to a tenant for (login,
		// forgot, register); a form on, or asking sooner, is stricter.
		{Key: CaptchaContexts, Kind: Doc, Layers: []Layer{Site, Tenant}, Default: captchaContextsDefault(), Lower: Lower{Mode: Tighten}, Strict: StrictDoc, LooserDoc: captchaLooser},

		// The storage policy.
		{Key: StorageRemotesRequire, Kind: Text, Layers: []Layer{Site}, Default: "any", Lower: Lower{Mode: Allow}, ServerWide: storageWhy},
		// An organization asks for a repository of every space from the start, or not at all:
		// the last days of the other levels are the site's.
		{Key: StorageRemotesScope, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "suggest", Choices: []string{"off", "suggest", "new", "all"}, OwnChoices: []string{"all"}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: StorageRemotesGraceDays, Kind: Limit, Layers: []Layer{Site}, Default: int64(30), Min: 0, Max: 365, Lower: Lower{Mode: Allow}, ServerWide: storageWhy, Strict: StrictLower},
		// Attachments follow the notes unless separate: each layer first works out its own
		// level for them, and the stricter of the site's and the organization's holds.
		{Key: StorageAssetsSeparate, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: false, Lower: Lower{Mode: Allow}, Strict: StrictHigher},
		{Key: StorageAssetsScope, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "suggest", Choices: []string{"off", "suggest", "new", "all"}, OwnChoices: []string{"all"}, Lower: Lower{Mode: Tighten}, Strict: StrictOrder},
		{Key: StorageAssetsGraceDays, Kind: Limit, Layers: []Layer{Site}, Default: int64(30), Min: 0, Max: 365, Lower: Lower{Mode: Allow}, ServerWide: storageWhy, Strict: StrictLower},
		{Key: StorageLocalMaxBytes, Kind: Limit, Layers: []Layer{Site}, Default: nil, Min: 1 << 20, Max: 1 << 50, Nullable: true, Lower: Lower{Mode: Allow}, ServerWide: storageWhy, Strict: StrictLower},
		{Key: StorageHosts, Kind: List, Layers: []Layer{Site}, Default: []string{}, Lower: Lower{Mode: Allow}, ServerWide: "the hosts a remote may be on are the server's network policy", Strict: StrictSubset},

		// The storage pressure controller (see the constants). Every one of them
		// takes null for "the default".
		{Key: StorageSiteBudget, Kind: Limit, Layers: []Layer{Site}, Default: nil, Min: 1 << 30, Max: 1 << 50, Nullable: true, Lower: Lower{Mode: Allow}, ServerWide: cacheWhy},
		// The advanced section is one document: the fields set by hand. A write
		// carries only what changes and is merged into it (a null resets a field to
		// its default); internal/spaces validates and merges it.
		{Key: StorageAdvanced, Kind: Doc, Layers: []Layer{Site}, Default: map[string]any{}, Lower: Lower{Mode: Allow}, ServerWide: cacheWhy},
		// The fields of that document a tenant may tighten (fewer days, prefetch
		// off or for fewer people): one key each, as `PUT /api/admin/tenants/{tenant}/settings/…`
		// names them. The site's value of each is the document's field (a binding
		// of internal/spaces reads and writes it there), so there is one value at
		// the site and no second one to disagree with it. archiveDays and
		// prefetch.activeDays hold null for "never by time" and "everyone", the
		// loosest of all, which no tenant value is looser than.
		{Key: StorageEvictDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(30), Min: 1, Max: 365, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: StorageEvictDaysElevated, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(14), Min: 1, Max: 365, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: StorageArchiveDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(180), Min: 1, Max: 3650, Nullable: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: StorageArchiveDaysHigh, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(90), Min: 1, Max: 3650, Nullable: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: StoragePrefetchEnabled, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},
		{Key: StoragePrefetchActiveDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: nil, Min: 1, Max: 365, Nullable: true, Lower: Lower{Mode: Tighten}, Strict: StrictLower},

		// The languages of the daily text's settings pages (canonical BCP 47 tags,
		// checked by the daily text's code).
		{Key: DailyLanguages, Kind: List, Layers: []Layer{Site}, Default: []string{"zh-CN", "en-US"}, Lower: Lower{Mode: Allow},
			ServerWide: "the pages of the daily text's settings are the server's"},

		// The default language: one tag of the registry; a language has no order,
		// so a tenant may only be allowed or locked (see Lower).
		{Key: LanguageDefault, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: locale.Default, Choices: languageTags(), Lower: Lower{Mode: Allow}},

		// What a tenant may borrow from the site, and the partial-sync policy (reserved).
		{Key: MailUseSite, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: DailyUseSiteAPIs, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: ConnectionsUseSiteApps, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: true, Lower: Lower{Mode: Allow}},
		{Key: StoragePartialUnsupported, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "refuse", Choices: []string{"allow", "refuse"}, Lower: Lower{Mode: Allow}, Strict: StrictOrder},

		// The e-mail of the site's announcements (internal/announce).
		{Key: AnnouncementsMailPerHour, Kind: Limit, Layers: []Layer{Site}, Default: int64(2000), Min: 60, Max: 20000, Lower: Lower{Mode: Allow},
			ServerWide: "one sender and its reputation serve the whole server"},
		{Key: AnnouncementsNewsDefault, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow},
			ServerWide: "product news are the site's own"},

		// The outgoing calls made for tenants' configuration (reserved).
		{Key: OutboundPerMinute, Kind: Limit, Layers: []Layer{Site}, Default: int64(600), Min: 1, Max: 1 << 30, Lower: Lower{Mode: Allow},
			ServerWide: "the cap counts the requests made for every tenant's configuration together"},
		{Key: OutboundTenantPerMinute, Kind: Limit, Layers: []Layer{Site}, Default: int64(120), Min: 1, Max: 1 << 30, Lower: Lower{Mode: Allow},
			ServerWide: "it is each tenant's share of the server's outbound cap"},

		// The features: site-wide on, off for one tenant by a rule.
		{Key: FeatureOwnSSO, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureDomains, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureIdPAdmins, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: false, Lower: Lower{Mode: Allow}},
		{Key: FeatureAdminView, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureAuditDownload, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureTenantAudit, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: MailOwnSender, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: false, Lower: Lower{Mode: Allow}},
		{Key: FeatureOwnCaptcha, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureOwnConnections, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureOwnDaily, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureGitHubConnect, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},
		{Key: FeatureOwnGitHub, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: false, Lower: Lower{Mode: Allow}},
		{Key: FeatureCustomRoles, Kind: Bool, Layers: []Layer{Site}, ForTenant: true, Default: true, Lower: Lower{Mode: Allow}},

		// Where new spaces may sync; restrict is the modes allowed.
		{Key: StorageMode, Kind: Choice, Layers: []Layer{Site, Tenant}, Default: "server", Choices: []string{"server", "own", "tenant", "site"}, Lower: Lower{Mode: Allow}},
		{Key: StorageMoveCooldownHours, Kind: Limit, Layers: []Layer{Site}, Default: int64(24), Min: 0, Max: 720, Lower: Lower{Mode: Allow},
			ServerWide: "how often spaces move is for the site's administrators, who bear what a move costs the platform"},
		{Key: StorageTargetCreatesPerHour, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(100), Min: 0, Max: 100000, Lower: Lower{Mode: Allow}},
		{Key: StoragePinnedBytes, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: int64(0), Min: 0, Max: 1 << 50, Lower: Lower{Mode: Allow}},

		// The tenant's totals: the site's, for each tenant by a rule (manual,
		// billing or the plan's). No tenant layer: a tenant's own value would rank
		// above the rule's, and its administrators could raise their own totals.
		{Key: QuotaPeople, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},
		{Key: QuotaSpaces, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},
		{Key: QuotaBytes, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 50, Nullable: true, Lower: Lower{Mode: Allow}},
		{Key: QuotaPages, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},

		// What a tenant may ask of the server.
		{Key: RateAPIPerMinute, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},
		{Key: RateMCPPerMinute, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},
		// What one credential may ask: its own allowance, site then tenant. A
		// tenant may only lower it (the site's value, 600 until it is changed, is
		// its ceiling).
		{Key: LimitsCredentialPerMinute, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(600), Min: 1, Max: 1_000_000,
			Lower: Lower{Mode: Restrict, Max: i64(600)}, Strict: StrictLower},
		{Key: RateMailPerDay, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},
		{Key: RateOutboundPerMinute, Kind: Limit, Layers: []Layer{Site}, ForTenant: true, Default: nil, Min: 0, Max: 1 << 40, Nullable: true, Lower: Lower{Mode: Allow}},
	}
}

func i64(n int64) *int64 { return &n }

// captchaContextsDefault is every context off, asking after 3 failures.
func captchaContextsDefault() map[string]any {
	out := map[string]any{}
	for _, c := range []string{"login", "invite", "setup", "forgot", "register"} {
		out[c] = map[string]any{"on": false, "when": "after_failures", "failures": float64(3)}
	}
	return out
}

// Why the groups of server-wide settings are server-wide.
const (
	signinWhy  = "the sign-in page comes before any tenant is known"
	storageWhy = "the server's storage policy is worked out over every space at once"
	cacheWhy   = "the cache is the server's own disk"
)

// checkContact accepts an email address or an https page, "" for none.
func checkContact(v any) (any, error) {
	s := strings.TrimSpace(v.(string))
	if s == "" || strings.HasPrefix(s, "https://") {
		return checkHTTPS(s)
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s || len(s) > 254 {
		return nil, bad("an email address, an https address, or \"\"")
	}
	return s, nil
}

func checkHTTPS(v any) (any, error) {
	s := strings.TrimSpace(v.(string))
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(s) > 500 || u.User != nil {
		return nil, bad("an https address, or \"\"")
	}
	return s, nil
}

// MaxLegalVersion is the longest legal.version.
const MaxLegalVersion = 40

// checkLegalVersion is a version of a layer's terms: 0 to MaxLegalVersion
// characters, no control characters; surrounding spaces are dropped.
func checkLegalVersion(v any) (any, error) {
	s := strings.TrimSpace(v.(string))
	if utf8.RuneCountInString(s) > MaxLegalVersion {
		return nil, bad("at most 40 characters")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return nil, bad("no control characters")
		}
	}
	return s, nil
}

// AppsRefuse is the value of AppsAccess that lets no app in, and AppPlatforms the platforms there are apps for.
const AppsRefuse = "refuse"

var AppPlatforms = []string{"desktop", "ios", "android"}

func checkPlatforms(v any) (any, error) {
	in := v.([]string)
	if slices.Contains(in, "*") {
		return []string{"*"}, nil
	}
	out := []string{}
	for _, p := range in {
		if !slices.Contains(AppPlatforms, p) {
			return nil, bad("%q is not a platform (desktop, ios or android)", p)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

const appVersionWhy = "the oldest app the server still understands is the same for all its organizations"

// checkAppVersion is a version an app can say it has, or "".
func checkAppVersion(v any) (any, error) {
	s := strings.TrimSpace(v.(string))
	if _, ok := clientinfo.ParseVersion(s); s != "" && !ok {
		return nil, bad("%q is not a version such as 1.2.0", s)
	}
	return s, nil
}

// checkTypes is the list of attachments.types.
func checkTypes(v any) (any, error) {
	out, err := filetypes.Normalize(v.([]string))
	if err != nil {
		return nil, bad("%s: %v", AttachmentsTypes, err)
	}
	return out, nil
}

// checkSocial is a list of provider slugs, or ["*"] (every provider): "*"
// with anything else is "*" alone.
func checkSocial(v any) (any, error) {
	in := v.([]string)
	if len(in) > 50 {
		return nil, bad("at most 50 providers")
	}
	seen := map[string]bool{}
	out := []string{}
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "*" {
			return []string{"*"}, nil
		}
		if !socialSlugRE.MatchString(p) {
			return nil, bad("%q is not the slug of a provider", p)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

var socialSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func checkDomains(v any) (any, error) {
	in := v.([]string)
	if len(in) > 200 {
		return nil, bad("at most 200 domains")
	}
	seen := map[string]bool{}
	out := []string{}
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(d, "@")))
		if d == "" || len(d) > 253 || !strings.Contains(d, ".") || strings.ContainsAny(d, " @/:") {
			return nil, bad("%q is not a domain", d)
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out, nil
}

// removedKeys are the settings the storage pressure controller and the automatic
// partial sync replaced: a PUT of one answers 400 invalid and says what to use.
var removedKeys = map[string]string{
	"cache.partial":        "nothing: partial sync is decided per host (see storage.partial.unsupported for what to do with a host that cannot)",
	"cache.evictAfterDays": "storage.advanced.evictDays and storage.advanced.evictDaysElevated",
	"cache.minIdleHours":   "storage.advanced.protectHours",
	"cache.clonesBytes":    "storage.siteBudget",
	"cache.minFreeBytes":   "storage.siteBudget (the disk wins when it has less room than what is left of the budget)",
	"cache.assetsBytes":    "storage.advanced.attachmentCacheBytes",
}

// RemovedKey says that key was a setting and no longer is, with what replaced it.
func RemovedKey(key string) (replacedBy string, removed bool) {
	r, ok := removedKeys[key]
	return r, ok
}

// languageTags are the tags of the language registry, the values of
// language.default.
func languageTags() []string {
	var out []string
	for _, l := range locale.All() {
		out = append(out, l.Tag)
	}
	return out
}
