package backup

import (
	"petalbook.app/core/client/datalock"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/spaces"
)

// What a backup holds is decided here, table by table and folder by folder. A new
// table of schema.sql, or a new name in the data directory, belongs in one of these
// lists: decisions_test.go fails until it is there. Leaving something out needs a
// reason a restored site can live with; when in doubt it is kept.

// keptTables are copied with all their rows.
var keptTables = []string{
	// People, organizations, how they sign in, and who may do what.
	"plans", "tenants", "users", "tenant_members", "user_emails", "awaiting_sso", "passwords", "sessions", "session_ends",
	"passkeys", "providers", "provider_shares", "provider_installations", "saml_sessions", "app_device_saml", "linked_accounts",
	"github_installers", "github_pending_claims", "registrations", "email_tokens", "session_handoffs", "groups",
	"group_members", "group_mappings", "space_groups", "roles", "role_grants", "scim_tokens", "scim_users", "scim_groups",
	"tenant_domains", "tenant_hosts", "tenant_integrations", "tenant_move_after", "join_requests", "join_declined", "access_requests",
	"terms_acceptances", "account_deletions", "app_devices", "offline_copies",
	// Where notices are pushed; each row belongs to a sign-in above, and its keys are sealed.
	"push_targets",
	"api_tokens", "api_token_spaces", "credential_ends", "oauth_keys", "oauth_clients", "oauth_grants", "oauth_grant_spaces",
	// Invitations: those not yet answered stay open.
	"invites", "space_invites", "share_invites", "invited_addresses",
	// Settings and sealed secrets; the word filter and its lists are settings.
	"site_records", "layered_settings", "secrets", "settings_rev",
	// Spaces and what people keep in the database: drafts are only there.
	"spaces", "space_measure", "space_members", "space_prefs", "space_daily", "space_autoclean", "drafts", "favorites",
	"folder_moves", "todos", "drop_items", "drop_prefs", "recycle_items", "daily_lines",
	"notifications", "notification_seen",
	// Sharing and public pages.
	"page_sharing", "share_links", "page_openers", "page_shares", "space_publish", "publish_takedowns", "public_pages",
	"public_redirects", "pages_push", "pages_files", "pages_targets",
	// Editing without an account: texts that wait for a person are only there.
	"guest_pages", "guest_drafts", "guest_log",
	// Remotes, storage and what is still owed to them.
	"remotes", "assets_listing", "remote_attempts", "remote_hosts", "remote_pushes", "repo_leftovers", "storage_targets", "storage_target_repos",
	"storage_target_shares", "site_bucket", "attachments", "missing_attachments", "assets_moves", "assets_move_files", "attachment_store", "attachment_sweep",
	// Safety: blocks, reports with their copies, the audit log, feedback.
	"person_blocks", "reports", "report_owners", "report_entries", "report_copies", "audit_log", "feedback", "feedback_uploads", "crash_reports",
	// Announcements, and who has read them.
	"announcements", "announcement_texts", "announcement_targets", "announcement_reads", "announcement_mail", "announcement_failures",
	// Work under way. A restored site does none of it by itself (store.Hold).
	"jobs", "mail_outbox", "terms_notices",
	// Counts that no other place has.
	"storage_deadlines", "storage_told", "usage", "tenant_usage_daily", "site_usage_daily", "site_client_daily", "site_version_daily", "publish_traffic",
}

// emptyTables are in a backup with no rows, for the reason given.
var emptyTables = map[string]string{
	"daily_cache": "answers of the service of daily sentences, fetched again when they are asked for",
}

// keptFolders are the names in the data directory a backup holds something of.
var keptFolders = map[string]string{
	"petalbook.db":  "the state database, as rows of its tables (also where it is a PostgreSQL database)",
	secret.FileName: "the secret key, unless it comes from the environment",
	"spaces":        "the repository of each space; its work tree is checked out again",
	"recycle":       "the repository of each space in the recycle bin",
	"cache":         "the index of an evicted space alone; the others are rebuilt",
	"lost-git":      "repositories set aside because their remote had lost commits",
	"known_hosts":   "the SSH host keys of remotes",
	"avatars":       "pictures of people, organizations and spaces",
	spaces.DropDir:  "the files of the drop area its rows name",
	"feedback":      "the screenshots of feedback its rows name",
	attachmentsDir:  "the attachments kept on the server's disk that are live or can be brought back, and the copies of missing files; the folder's id is in the database",
	moderation.Dir:  "the images of reported pages the copies name",
}

// leftFolders are the names in the data directory a backup leaves out, for the reason given.
var leftFolders = map[string]string{
	"petalbook.db-wal": "part of the state database, which is read through it",
	"petalbook.db-shm": "part of the state database, which is read through it",
	datalock.FileName:  "the lock of a running server",
	"serve.lock":       "the lock of a running server",
	UpgradeCopies:      "copies of the database from before an upgrade; the database itself is in the backup",
	RestoringMarker:    "the mark of a restore that has not finished",
	"published":        "public pages, rendered again from their spaces",
	"exports":          "finished exports, made again on request; their rows are marked expired",
	"assetrepos":       "attachment repositories, whose content is on their remote",
	"assetcache":       "attachments fetched from remotes and buckets",
	"device-blobs":     "attachments a device has sent ahead of a change; it sends them again",
	"ip-places":        "the database of places for addresses, downloaded again",
	"evicting":         "clones being deleted, whose content is on their remote",
	"restoring":        "clones being fetched again",
	"staging":          "imports and new spaces that were not finished",
	"probing":          "scratch of checks of a remote",
	"moves":            "scratch of moves of repositories; a move begins again",
}

// UpgradeCopies is the folder in the data directory for the copies of the state database
// that are kept from before an upgrade (store.UpgradeOptions).
const UpgradeCopies = "before-upgrade"

// fileRoots are the places a plain file of a backup may be restored into.
var fileRoots = map[string]bool{secret.FileName: true, "lost-git": true, "known_hosts": true, "avatars": true, spaces.DropDir: true, "feedback": true, moderation.Dir: true}

// Decided says whether a name in the data directory is in one of the lists.
func Decided(name string) bool {
	_, kept := keptFolders[name]
	_, left := leftFolders[name]
	return kept || left
}
