package auditlog

// registered is the table of kinds: the one place a kind is named with its
// category and visibility. A new kind goes here, in its category's block;
// TestEveryKindWrittenIsRegistered fails until it does.
//
// Visibility: a tenant's administrators see the rows about their tenant, a
// site administrator's changes to it included. Only the server's own doings
// (its sign-in providers, mail, rate limits, lockouts and dropped rows) and the
// site's plans (a plan is shared by tenants) are site-only.
var registered = []Kind{
	// security: failures, lockouts, passkeys, identities, addresses, passwords,
	// ended sessions, providers, secrets.
	{Name: "login_failed", Category: Security},
	// A session verified itself for an organisation without signing out (3.7).
	{Name: "tenant_verified", Category: Security},
	// A signed-in person verified themselves again before a high-risk action (the step-up).
	{Name: "reverified", Category: Security},
	// A code was mailed: to an account's address or to sign up (POST /api/auth/email/begin), or to the address of an
	// invitation (POST /api/invites/code/begin; its row names no account).
	{Name: "email_code_sent", Category: Security, AddressFields: []string{"email"}},
	// An organisation's emergency accounts (3.7): designated, released, and used to enter it.
	{Name: "emergency_set", Sensitive: true, Category: Security},
	{Name: "emergency_cleared", Sensitive: true, Category: Security},
	{Name: "emergency_signin", Sensitive: true, Category: Security},
	// Its only ready emergency account stopped being ready; emergency access ended its own limit.
	{Name: "emergency_unready", Category: Security},
	{Name: "emergency_action", Sensitive: true, Category: Security},
	{Name: "rate_limited", Category: Security, Visibility: Site},
	{Name: "lockout", Category: Security, Visibility: Site},
	{Name: "passkey_clone", Category: Security},
	{Name: "passkey_added", Category: Security},
	{Name: "passkey_removed", Category: Security},
	{Name: "identity_linked", Category: Security},
	{Name: "identity_unlinked", Category: Security},
	// The person ended the consent at the provider, which stays their only way to sign in.
	{Name: "identity_revoked", Category: Security},
	{Name: "sessions_ended", Category: Security},
	// The sign-ins of apps: made, made again on a device that has one, ended, over by its age, and a token used twice.
	{Name: "device_added", Category: Security},
	{Name: "device_reauthorized", Category: Security},
	{Name: "device_signed_out", Category: Security},
	{Name: "device_expired", Category: Security},
	{Name: "app_token_reuse", Category: Security},
	// An administrator looked at another person's sessions: at most one row an hour for the two.
	{Name: "sessions_viewed", Category: Security, Visibility: Site},
	// A site administrator had the server send an address of the log to the
	// online provider (POST /api/admin/audit/{id}/ip-details).
	{Name: "ip_details_viewed", Category: Security, Visibility: Site},
	// The settings of the places of addresses or their secrets changed, and the
	// online source was tried. Hosts only: never an address or a value.
	{Name: "ip_places_changed", Category: Security, Visibility: Site},
	{Name: "ip_places_tested", Category: Security, Visibility: Site},
	// The keys of the services that notices are pushed through changed: their names only.
	{Name: "push_keys_changed", Category: Security, Visibility: Site},
	{Name: "password_reset_requested", Category: Security},
	{Name: "password_reset", Category: Security},
	{Name: "password_set_by_admin", Sensitive: true, Category: Security},
	{Name: "email_added", Category: Security, AddressFields: []string{"email"}},
	{Name: "email_verified", Category: Security, AddressFields: []string{"email"}},
	{Name: "email_primary_changed", Category: Security, AddressFields: []string{"email", "old"}},
	{Name: "email_removed", Category: Security, AddressFields: []string{"email"}},
	{Name: "email_claim_withdrawn", Category: Security, AddressFields: []string{"email"}},
	{Name: "email_released", Category: Security, AddressFields: []string{"email"}},
	{Name: "account_connected", Category: Security},
	{Name: "account_disconnected", Category: Security},
	{Name: "github_installation_connected", Category: Security},
	{Name: "github_installation_disconnected", Category: Security},
	// An organisation's storage target (3.6): set, changed, checked or broken by GitHub.
	{Name: "storage_target_changed", Category: Security},
	// The site's storage organisation (3.6): set, changed, checked or removed.
	{Name: "site_storage_target_changed", Category: Security, Visibility: Site},
	// The site's bucket for attachments (5.5): set, checked or removed. Never a key.
	{Name: "storage_bucket_changed", Category: Security, Visibility: Site},
	// The last day for repositories of a person or an organization was moved.
	{Name: "storage_deadline_extended", Category: Security, Visibility: Site},
	{Name: "provider_created", Sensitive: true, Category: Security, Visibility: Site},
	{Name: "provider_changed", Sensitive: true, Category: Security, Visibility: Site},
	{Name: "provider_deleted", Sensitive: true, Category: Security, Visibility: Site},
	// A tenant's own SSO provider (3.6 d3): the tenant's administrators see them.
	{Name: "tenant_provider_created", Sensitive: true, Category: Security},
	{Name: "tenant_provider_changed", Sensitive: true, Category: Security},
	{Name: "tenant_provider_deleted", Sensitive: true, Category: Security},
	// The rotation of a SAML provider's own signing key (5.10): step is started, finished or cancelled.
	{Name: "provider_saml_key", Sensitive: true, Category: Security, Visibility: Site},
	{Name: "tenant_provider_saml_key", Sensitive: true, Category: Security},
	{Name: "connection_provider_changed", Category: Security, Visibility: Site},
	{Name: "mail_changed", Category: Security, Visibility: Site, AddressFields: []string{"from", "to"}},
	{Name: "mail_test", Category: Security, Visibility: Site, AddressFields: []string{"to"}},
	// An organisation's own sender (3.6): its administrators see them. The
	// password is never in a row.
	{Name: "tenant_mail_changed", Category: Security, AddressFields: []string{"from", "replyTo"}},
	{Name: "tenant_mail_test", Category: Security, AddressFields: []string{"to"}},
	// An organisation's own captcha provider (3.6): the secret is never in a row.
	{Name: "tenant_captcha_changed", Category: Security},
	{Name: "tenant_captcha_test", Category: Security},
	// An organisation's own daily text interfaces (3.6): a key is never in a row.
	{Name: "tenant_daily_changed", Category: Security},
	{Name: "secret_changed", Category: Security},
	// Email domains (3.6 d2): claims, codes, every check by hand, verifying,
	// the recheck's findings, and a site administrator's transfers (each
	// tenant sees its own side of one, never the other tenant).
	{Name: "domain_added", Category: Security},
	{Name: "domain_code_made", Category: Security},
	{Name: "domain_checked", Category: Security},
	{Name: "domain_verified", Category: Security},
	{Name: "domain_changed", SensitiveIf: changesRouting, Category: Security},
	{Name: "domain_removed", Category: Security},
	{Name: "domain_missing", Category: Security},
	{Name: "domain_lapsed", Category: Security},
	{Name: "domain_assigned", Category: Security},
	{Name: "domain_unassigned", Category: Security},
	// The hosts an organisation is served at (5.14): added, verified by the
	// record found, and removed (by an administrator, or by the recheck once
	// the record was missing for a week).
	{Name: "tenant_host_added", Category: Security},
	{Name: "tenant_host_verified", Category: Security},
	{Name: "tenant_host_removed", Category: Security},

	// admin: settings, rules, plans, people, invites, groups, roles, tenants,
	// tokens and grants.
	{Name: "setting_changed", SensitiveIf: changesSignin, Category: Admin},
	{Name: "setting_rule_started", Category: Admin},
	{Name: "setting_rule_ended", Category: Admin},
	{Name: "plan_created", Category: Admin, Visibility: Site},
	{Name: "plan_changed", Category: Admin, Visibility: Site},
	{Name: "plan_deleted", Category: Admin, Visibility: Site},
	{Name: "tenant_plan_changed", Category: Admin},
	{Name: "tenant_created", Category: Admin},
	{Name: "tenant_changed", Category: Admin},
	// An organisation's logo was set or removed (3.9).
	{Name: "tenant_logo_changed", Category: Admin},
	{Name: "tenant_deleted", Category: Admin},
	{Name: "tenant_console_opened", Category: Admin},
	{Name: "registered", Category: Admin, AddressFields: []string{"email"}},
	// A person agreed to the terms of the site or of an organisation at a version (5.14).
	{Name: "terms_accepted", Category: Admin},
	// Joining by email domain at sign-up (3.6 d5): an account made at once
	// (auto), a request, its approval or denial by an administrator, the
	// person withdrawing it, and the domain going (it is cancelled). The
	// tenant's administrators see them; the address is the person's, on the
	// tenant's own domain.
	{Name: "join_auto", Category: Admin, AddressFields: []string{"email"}},
	{Name: "join_requested", Category: Admin, AddressFields: []string{"email"}},
	{Name: "join_approved", Category: Admin, AddressFields: []string{"email"}},
	{Name: "join_denied", Category: Admin, AddressFields: []string{"email"}},
	{Name: "join_withdrawn", Category: Admin, AddressFields: []string{"email"}},
	{Name: "join_cancelled", Category: Admin, AddressFields: []string{"email"}},
	{Name: "user_created", SensitiveIf: madeAdmin, Category: Admin, AddressFields: []string{"email"}},
	{Name: "user_changed", SensitiveIf: changesSiteAdmin, Category: Admin, AddressFields: []string{"email", "old.email"}},
	// A person set or removed their picture (3.9).
	{Name: "avatar_changed", Category: Admin},
	{Name: "user_deleted", Category: Admin},
	// A person's deletion of their own account (docs/api.md, "Deleting your own account"): asked for (in 7 days or
	// now), canceled by a sign-in, and refused when due by a blocker. Carrying it out writes user_deleted (self).
	{Name: "account_deletion_scheduled", Category: Admin},
	{Name: "account_deletion_canceled", Category: Admin},
	{Name: "account_deletion_blocked", Category: Admin},
	{Name: "user_restored", Category: Admin},
	{Name: "user_purged", Category: Admin},
	{Name: "member_changed", SensitiveIf: adminRoleMoved, Category: Admin},
	{Name: "member_added", Category: Admin},
	{Name: "member_removed", Category: Admin},
	{Name: "member_left", Category: Admin},
	{Name: "members_batch", Category: Admin, AddressFields: []string{"results[].user"}},
	{Name: "invites_batch", Category: Admin, AddressFields: []string{"results[].user"}},
	{Name: "group_created", Category: Admin},
	{Name: "group_changed", Category: Admin},
	{Name: "group_deleted", Category: Admin},
	// Every change of a group's people ("via": admin, group_admin, scim, signin_sync, invite) and the marking of a
	// group's administrators (5.10 part 4).
	{Name: "group_member_added", Category: Admin},
	{Name: "group_member_removed", Category: Admin},
	{Name: "group_admin_changed", Category: Admin},
	{Name: "group_members_batch", Category: Admin, AddressFields: []string{"results[].user"}},
	{Name: "group_self_added", Category: Admin},
	// An organisation's custom roles (docs/design/custom-roles.md, 2.6): made, changed (keys added and removed),
	// deleted, given to a person or a group, taken back.
	{Name: "role_created", Sensitive: true, Category: Admin},
	{Name: "role_changed", Sensitive: true, Category: Admin},
	{Name: "role_deleted", Sensitive: true, Category: Admin},
	{Name: "role_granted", Sensitive: true, Category: Admin},
	{Name: "role_revoked", Sensitive: true, Category: Admin},
	{Name: "groups_synced", Category: Admin},
	// SCIM provisioning (5.10): an organisation's identity provider's client made, suspended or removed a person
	// or changed a group ("via": "scim" and the token's name in the detail), and an administrator made or
	// revoked a token. No address is in a row.
	{Name: "scim_user_created", Category: Admin},
	{Name: "scim_user_suspended", Category: Admin},
	{Name: "scim_user_removed", Category: Admin},
	{Name: "scim_group_changed", Category: Admin},
	{Name: "scim_token_created", Sensitive: true, Category: Admin},
	{Name: "scim_token_revoked", Sensitive: true, Category: Admin},
	// Feedback (item 7): a person sent some, and an administrator closed some. The text is never in a row.
	{Name: "feedback_sent", Category: Admin},
	{Name: "feedback_closed", Category: Admin},
	// Reports: who reported is never in a row, and neither is a report's text.
	{Name: "report_received", Category: Admin},
	{Name: "report_viewed", Category: Admin},
	{Name: "report_closed", Category: Admin, Sensitive: true},
	{Name: "report_held", Category: Admin},
	{Name: "report_overturned", Category: Admin},
	// The words of the word filter were changed: which list, how many, and the first of them.
	// The site's links: names and hosts only, never a whole address.
	{Name: "links_changed", Category: Admin, Visibility: Site},
	{Name: "moderation_words_changed", Category: Admin},
	{Name: "profile_cleared", Category: Admin, Sensitive: true},
	{Name: "role_from_idp", Category: Admin},
	{Name: "groups_claim_missing", Category: Admin},
	{Name: "groups_claim_truncated", Category: Admin},
	{Name: "space_group_added", Category: Admin},
	{Name: "space_group_changed", Category: Admin},
	{Name: "space_group_removed", Category: Admin},
	// A person added to a space directly, given another role, or taken out or leaving ("via": member, admin,
	// self, invite, move, merge); in the organisation the space belongs to (5.10 part 4).
	{Name: "space_member_added", Category: Admin},
	// Somebody invited to a space of the personal home, and the invitation taken back. Declining is not
	// written, and nothing of a block ever is.
	{Name: "space_member_invited", Category: Admin},
	{Name: "space_invite_withdrawn", Category: Admin},
	{Name: "space_sharing_changed", Category: Admin},
	{Name: "page_sharing_changed", Category: Admin},
	{Name: "link_created", Category: Admin},
	{Name: "link_ended", Category: Admin},
	{Name: "link_renewed", Category: Admin},
	{Name: "link_end_changed", Category: Admin},
	{Name: "link_person_blocked", Category: Admin},
	{Name: "link_person_unblocked", Category: Admin},
	{Name: "page_person_added", Category: Admin},
	{Name: "page_person_changed", Category: Admin},
	{Name: "page_person_removed", Category: Admin},
	{Name: "page_invited", Category: Admin},
	{Name: "page_invitation_removed", Category: Admin},
	{Name: "page_invitation_accepted", Category: Admin},
	{Name: "space_member_role_changed", Category: Admin},
	{Name: "space_member_removed", Category: Admin},
	{Name: "token_created", Category: Admin},
	{Name: "token_revoked", Category: Admin},
	// The copies of spaces that devices keep: kept, gone (on the device's word), and what an administrator asked for.
	{Name: "offline_copy_added", Category: Admin},
	{Name: "offline_copy_removed", Category: Admin},
	{Name: "offline_copy_removal_requested", Sensitive: true, Category: Admin},
	{Name: "offline_copy_allowed", Category: Admin},
	{Name: "grant_created", Category: Admin},
	{Name: "grant_revoked", Category: Admin},
	{Name: "grant_reduced", Category: Admin},
	{Name: "quota_exceeded", Category: Admin},
	// A message a tenant's mail could not be sent by: it has no sender of its own
	// and the site's is not for it (mail.useSite). At most once a day for a tenant.
	{Name: "mail_not_sent", Category: Admin},
	{Name: "usage_exported", Category: Admin},
	{Name: "bulk_started", Category: Admin},
	{Name: "bulk_finished", Category: Admin},
	// The storage pressure controller (3.5): the server's own doing, so only
	// site administrators see them. A band changing, a minute's reclaims, and the
	// budget or the advanced section being changed.
	{Name: "storage_band_changed", Category: Admin, Visibility: Site},
	// A space archived (its clone and its index gone) or coming back: the row is
	// the space's tenant's, by a person or by the controller.
	{Name: "space_archived", Category: Admin},
	{Name: "space_unarchived", Category: Admin},
	// A space moved between storage modes or targets (3.6): its tenant sees it.
	{Name: "space_storage_moved", Category: Admin},
	// A space connected to another repository without its earlier versions, as the one
	// it followed is gone.
	{Name: "remote_connected", Category: Admin},
	// A space moved to another organisation, or to or from the personal home, and an
	// organisation merged into another (5.14 part 3).
	{Name: "space_moved_tenant", Category: Admin},
	{Name: "tenant_merged", Category: Admin},
	// A repository in the site's storage organisation deleted (3.6): a purge of its
	// space, or a move out of "site" after recycle.days.
	{Name: "space_repo_deleted", Category: Admin},
	// Its content taken away instead, where the server may not delete it.
	{Name: "space_repo_emptied", Category: Admin},
	// One that was gone before the server had done either.
	{Name: "space_repo_gone", Category: Admin},
	{Name: "storage_reclaimed", Category: Admin, Visibility: Site},
	// Restore waits rose above their target and reclaiming slowed, or fell back.
	{Name: "storage_waits_high", Category: Admin, Visibility: Site},
	{Name: "storage_settings_changed", Category: Admin, Visibility: Site},

	// data: deleting, restoring, purging, exporting, taking over and
	// transferring spaces, space views, views as a person, opening a page in
	// a view.
	{Name: "space_deleted", Category: Data},
	{Name: "space_restored", Category: Data},
	{Name: "space_purged", Category: Data},
	{Name: "space_taken_over", Sensitive: true, Category: Data},
	{Name: "space_transferred", Sensitive: true, Category: Data},
	{Name: "space_refetched", Category: Data},
	// Attachments no page refers to were removed by hand (count, bytes, the
	// commit), and put back within the 30 days they are offered for.
	{Name: "attachments_removed", Category: Data},
	{Name: "attachments_restored", Category: Data},
	// A space's own values of the automatic cleanup of those files were changed.
	{Name: "attachments_auto_cleanup_changed", Category: Admin},
	// Public pages (5.11): a page was made public or not (the page, its slug), the
	// space's publishing settings were changed, and an administrator took a space's
	// publishing down or lifted that.
	{Name: "page_published", Category: Data},
	{Name: "page_unpublished", Category: Data},
	{Name: "publishing_changed", Category: Admin},
	// People without an account edited a page (5.11): somebody looked at what they
	// wrote, they were paused for a limit (the page, the reason), and an
	// administrator deleted their held texts of a space (how many).
	{Name: "guest_changes_checked", Category: Data},
	{Name: "guest_limit_reached", Category: Data},
	{Name: "guest_texts_deleted", Sensitive: true, Category: Data},
	{Name: "publishing_taken_down", Sensitive: true, Category: Admin},
	{Name: "publishing_takedown_lifted", Category: Admin},
	{Name: "publishing_failed", Category: Admin},
	// A public page is no longer shown, since its latest version has a word the filter refuses (the page, the words).
	{Name: "publishing_withheld", Category: Admin},
	{Name: "pages_left_on_github", Category: Admin},
	// A space's icon was set or removed (3.9).
	{Name: "space_icon_changed", Category: Admin},
	{Name: "space_viewed", Sensitive: true, Category: Data},
	{Name: "page_viewed", Category: Data},
	{Name: "view_as_started", Sensitive: true, Category: Data},
	{Name: "view_as_ended", Category: Data},
	// A view that waits for the person's consent was asked, and the person declined it; a view or an
	// export of a person's data that waits for a second administrator, and the answer (5.14).
	{Name: "view_as_requested", Sensitive: true, Category: Data},
	{Name: "view_as_declined", Category: Data},
	{Name: "approval_requested", Category: Data},
	{Name: "approval_decided", Sensitive: true, Category: Data},
	{Name: "export_created", Category: Data},
	{Name: "export_deleted", Category: Data},
	{Name: "export_downloaded", Category: Data},
	// An export made in the background (a person's export of a space) ended: ready, or failed.
	{Name: "export_ready", Category: Data},
	{Name: "export_failed", Category: Data},
	{Name: "audit_downloaded", Category: Data},

	// system: what the log says about itself.
	{Name: "dropped", Category: System, Visibility: Site},
	// audit_purged: a site administrator purged rows of the log by hand; the
	// one row the purge's job writes about itself when it ends, which neither a
	// purge nor the retention trim ever deletes.
	{Name: "audit_purged", Category: System, Visibility: Site},

	// signins: a session was started.
	{Name: "login", Category: Signins},
	// Sessions ended by a SAML identity provider's single logout request (5.10).
	{Name: "saml_logout", Category: Signins},

	// reads: a member opened a page or a file of a space (once an hour each).
	{Name: "page_read", Category: Reads},
	{Name: "file_read", Category: Reads},

	// downloads: a file was downloaded as an attachment (once an hour each).
	{Name: "file_downloaded", Category: Downloads},
	// A page was downloaded as a file (Markdown or HTML), once for each download. A
	// folder or a space is export_created, in data.
	{Name: "page_downloaded", Category: Downloads},

	// api: a request made with an API token or through MCP.
	{Name: "api_call", Category: API},

	// The site's announcements (Core's docs/api.md, "Announcements"): one sent to everyone, and one withdrawn.
	{Name: "announcement_bar_changed", Category: Admin, Visibility: Site},
	{Name: "announcement_canceled", Category: Admin, Visibility: Site},
	{Name: "announcement_mail_resumed", Sensitive: true, Category: Admin, Visibility: Site},
	{Name: "announcement_mail_stopped", Category: Admin, Visibility: Site},
	{Name: "announcement_scheduled", Sensitive: true, Category: Admin, Visibility: Site},
	{Name: "announcement_sent", Sensitive: true, Category: Admin, Visibility: Site},
	{Name: "announcement_withdrawn", Category: Admin, Visibility: Site},
}
