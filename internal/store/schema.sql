-- The schema of PetalBook's state database, for SQLite and PostgreSQL alike:
-- what a new database is made from. Until the first release it is edited in place:
-- run "make schema-sample" after a change. A database records the hash of the
-- schema it was made from (schema_baseline), and one made from another is
-- refused at start and must be made again. After the first release, a change here
-- comes with a step in internal/store/upgrade, which brings a database of the
-- version before to the same (docs/design/database.md, "5.6 Upgrading the database").
--
-- One schema for both databases: TEXT and BIGINT columns only, times as Unix
-- milliseconds, booleans as 0/1. Every TEXT column is COLLATE "C": text
-- compares and sorts by its bytes on PostgreSQL as it does on SQLite (where the
-- statements are run with COLLATE BINARY), whatever the database's locale, so
-- the two give the same order, a cursor means the same on both, and the
-- indexes serve the ORDER BYs and cursor comparisons as they are written.
--
-- Statements end with a semicolon at the end of a line; keep semicolons out of
-- everything else in this file. A comment line "-- dialect: postgres" (or
-- sqlite) right before a statement runs it on that database only (schema.go).

-- Plans (3.6): a named bundle of rules (docs/api.md, "Plans"). The rules are
-- rows of layered_settings with layer 'plan' and layer_id the plan's id. It
-- comes before tenants, which may name one.
CREATE TABLE plans (
  id          TEXT COLLATE "C" PRIMARY KEY,
  slug        TEXT COLLATE "C" NOT NULL UNIQUE,
  name        TEXT COLLATE "C" NOT NULL,
  description TEXT COLLATE "C" NOT NULL DEFAULT ''
);

-- Tenants (3.3). Every user, space, group, invite, registration, usage row,
-- recycle item, export and bulk job belongs to one, by a foreign key. The
-- default tenant (0000000000, slug default) is made with the database
-- (schema.go), with the time it was made.
CREATE TABLE tenants (
  id       TEXT COLLATE "C" PRIMARY KEY,
  slug     TEXT COLLATE "C" NOT NULL UNIQUE,
  name     TEXT COLLATE "C" NOT NULL,
  name_key TEXT COLLATE "C" NOT NULL DEFAULT '',
  disabled BIGINT NOT NULL DEFAULT 0,
  plan_id  TEXT COLLATE "C" REFERENCES plans(id),
  created  BIGINT NOT NULL,
  updated  BIGINT NOT NULL,
  -- How it came to be: with the database ('default'), by a site administrator
  -- ('admin') or by a person who registered it ('self'); created_by is that
  -- person's id ('' for the others). Not a foreign key: it outlives the person.
  origin     TEXT COLLATE "C" NOT NULL DEFAULT 'admin' CHECK (origin IN ('default', 'admin', 'self')),
  created_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The organisation's logo (3.9), kept like a person's picture
  -- (users.avatar_version): DATA/avatars/tenants/{id}.{png|webp}.
  logo_version BIGINT NOT NULL DEFAULT 0
);
-- What a person has made (orgCreation.perPerson counts it).
CREATE INDEX tenants_created_by ON tenants(created_by) WHERE created_by <> '';

-- People. username is stored in lower case and unique on the whole server.
-- username_changed bounds how often a person changes it: NULL while it is the
-- one the server made, 0 once they have chosen one (which counts for nothing),
-- and then the time of their last change.
-- name_key is the name folded by Go (FoldName): every write of the name writes
-- it too, so a search reads a column instead of calling a function on every
-- row. email, email_key, email_verified and email_verified_by are a copy of
-- the primary row of user_emails (below), written with it in one transaction
-- (SetPrimaryEmail), so the lists and the search need no join; nothing looks
-- an account up by them.
-- email_verified_by says who vouched for a verified address ('' the person or
-- a site administrator; 'provider:<slug>' a trusted sign-in; 'tenant_admin' a
-- tenant administrator
-- alone, which does not count for merging a sign-in by address).
-- The person's role and who gave it are the membership's (tenant_members): the
-- account has none of its own.
-- quota is a person's own limits (JSON; '' follows the tenant and the site). What
-- a person agreed to is terms_acceptances (below).
-- deleted_at is when the person was deleted (NULL for everyone else) and
-- recycle_item the item that holds what was taken from them; delete_pending is
-- a deletion under way (JSON, '' when none is). last_active (a session or a
-- token, written at most once an hour) and first_write (the first change in a
-- space) are NULL until then.
CREATE TABLE users (
  id                TEXT COLLATE "C" PRIMARY KEY,
  username          TEXT COLLATE "C" NOT NULL UNIQUE,
  username_changed  BIGINT,
  name              TEXT COLLATE "C" NOT NULL,
  name_key          TEXT COLLATE "C" NOT NULL DEFAULT '',
  email             TEXT COLLATE "C" NOT NULL DEFAULT '',
  email_key         TEXT COLLATE "C" NOT NULL DEFAULT '',
  disabled          BIGINT NOT NULL DEFAULT 0,
  created           BIGINT NOT NULL,
  email_verified    BIGINT NOT NULL DEFAULT 0,
  email_verified_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  passkey_required  BIGINT NOT NULL DEFAULT 0,
  remote_exempt     BIGINT NOT NULL DEFAULT 0,
  site_admin        BIGINT NOT NULL DEFAULT 0,
  quota             TEXT COLLATE "C" NOT NULL DEFAULT '',
  deleted_at        BIGINT,
  recycle_item      TEXT COLLATE "C" NOT NULL DEFAULT '',
  delete_pending    TEXT COLLATE "C" NOT NULL DEFAULT '',
  last_active       BIGINT,
  first_write       BIGINT,
  -- The picture the person gave (3.9): DATA/avatars/users/{id}.{png|webp}. A
  -- count of changes that never goes back: positive while there is a picture,
  -- negative (the version it had) after it was removed, 0 for one who never
  -- had one. The next picture is the next number, so a URL with ?v= that a
  -- browser keeps for a year never shows an older one.
  avatar_version    BIGINT NOT NULL DEFAULT 0,
  -- The welcome pages (docs/api.md, "Welcome pages"). welcome_tenant is the
  -- organisation the account was made in ('' for one of the personal home),
  -- written when the account is made; welcome_given is the time the account
  -- was dealt with, once, when the pages were copied or when there was nothing
  -- to give (NULL until then); welcome_tries counts the jobs that gave up, so
  -- that a copy that cannot be made is not tried at every sign-in.
  welcome_tenant    TEXT COLLATE "C" NOT NULL DEFAULT '',
  welcome_given     BIGINT,
  welcome_tries     BIGINT NOT NULL DEFAULT 0,
  -- The person's language (docs/api.md, "Languages"): a tag of the language
  -- registry, or '' while it is not known (an account an administrator made
  -- without one; the first sign-in fills it from the request).
  lang              TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- Product news by e-mail (announcements of kind general): NULL follows the
  -- site's default, 0 off, 1 on; and when it was last chosen.
  news_mail         BIGINT CHECK (news_mail IN (0, 1)),
  news_mail_at      BIGINT,
  -- What the person chose about notices to closed apps and browsers, as bits that say where it differs from the
  -- defaults (docs/api.md of Core, "Push"): 0 is the four groups on and the details named (store.PushChoice).
  push              BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX users_created ON users(created);
-- The lists of people read this partial index, which holds only those who are
-- not deleted.
-- The administrators of the whole server, a handful among the people: the checks
-- that keep one read this, not the table.
CREATE INDEX users_site_admins ON users(id) WHERE site_admin = 1 AND deleted_at IS NULL;
-- The administration's list of people (3.10) pages by keyset over one of these
-- for each sort; the *_all ones serve an administrator of the whole server.
CREATE INDEX users_live_all ON users(created, id) WHERE deleted_at IS NULL;
CREATE INDEX users_live_name_all ON users(name_key, id) WHERE deleted_at IS NULL;
CREATE INDEX users_live_active_all ON users(last_active DESC, id) WHERE deleted_at IS NULL;

-- Who is in which organisation (3.7), and the one place a person's role is
-- kept: users has none. role is the person's role in the tenant and
-- role_source who gave it ('' a person, or what IdPRoleSource makes); via how
-- they came in (open: the tenant's registration was open); state 'suspended'
-- keeps the row and shuts the person out of the tenant; emergency marks one of
-- the at most two administrators who may sign in when the tenant's single
-- sign-on is down (the cap is kept in the transaction that sets it). joined and
-- name_key (copied from the account) serve the lists by keyset.
-- The default tenant is the personal home of everyone, so a person is in it
-- without a row, as a member (a site administrator as an administrator): a
-- million personal accounts cost no rows. A row there records only a role that
-- is not that: a viewer, or an administrator of the default tenant who is not a
-- site administrator. The people of any other tenant all have one.
CREATE TABLE tenant_members (
  tenant_id   TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role        TEXT COLLATE "C" NOT NULL CHECK (role IN ('admin', 'member', 'viewer')),
  role_source TEXT COLLATE "C" NOT NULL DEFAULT '',
  via         TEXT COLLATE "C" NOT NULL CHECK (via IN ('invite', 'open', 'domain', 'request', 'sso', 'created', 'admin', 'scim')),
  state       TEXT COLLATE "C" NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'suspended')),
  emergency   BIGINT NOT NULL DEFAULT 0 CHECK (emergency IN (0, 1)),
  joined      BIGINT NOT NULL,
  name_key    TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (tenant_id, user_id)
);
-- A person's organisations (the session's one indexed read).
CREATE INDEX tenant_members_user ON tenant_members(user_id);
CREATE INDEX tenant_members_name ON tenant_members(tenant_id, name_key, user_id);
CREATE INDEX tenant_members_joined ON tenant_members(tenant_id, joined, user_id);
-- The administrators of one tenant: a few are read without walking its people.
CREATE INDEX tenant_members_admins ON tenant_members(tenant_id, joined, user_id) WHERE role = 'admin';

-- The addresses of people (3.6). An address belongs to one account on the
-- whole server, verified or not, and also to a deleted one until it is purged
-- (the purge deletes its rows). email_key is the address as addresses are
-- compared (EmailKey: the domain as IDNA punycode, the local part NFC and case
-- folded; '' for one that has no key, which matches nothing). One primary
-- address per account, its UPN, copied to users.email*. Signing in and
-- resetting by address read a verified row; there may be several rows per
-- account (the others are not primary).
-- verified_by as users.email_verified_by. undeliverable is what Apple last told of
-- a hidden address of its own, whose forwarding the person can switch: the time
-- (ms) it was switched off, or that time negative when it was switched on; 0 is
-- never. So an event that comes late does not undo a newer one.
CREATE TABLE user_emails (
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  email       TEXT COLLATE "C" NOT NULL,
  email_key   TEXT COLLATE "C" NOT NULL,
  is_primary  BIGINT NOT NULL DEFAULT 0,
  verified    BIGINT NOT NULL DEFAULT 0,
  verified_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  created     BIGINT NOT NULL,
  undeliverable BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, email)
);
CREATE UNIQUE INDEX user_emails_key ON user_emails(email_key) WHERE email_key <> '';
CREATE UNIQUE INDEX user_emails_primary ON user_emails(user_id) WHERE is_primary = 1;

-- An account an administrator made for a tenant that requires its single
-- sign-on: it has no password, and waits for the first sign-in of that tenant's
-- SSO, which claims it (the row goes) when the sign-in's trusted address is the
-- account's. tenant_id is the tenant it waits in.
CREATE TABLE awaiting_sso (
  user_id   TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  created   BIGINT NOT NULL
);

CREATE TABLE passwords (
  user_id TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  hash    TEXT COLLATE "C" NOT NULL,
  updated BIGINT NOT NULL,
  -- 1 for a temporary password an administrator set: the next sign-in with it
  -- is held until the person chooses their own. Any other way of setting the
  -- password clears it.
  must_change BIGINT NOT NULL DEFAULT 0,
  -- The last password sign-in (0: never), for the account's list of sign-in
  -- methods. Written once per sign-in.
  last_used   BIGINT NOT NULL DEFAULT 0
);


-- A held session may only register a passkey and sign out.
CREATE TABLE sessions (
  id        TEXT COLLATE "C" PRIMARY KEY,
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created   BIGINT NOT NULL,
  last_used BIGINT NOT NULL,
  held      BIGINT NOT NULL DEFAULT 0,
  -- What the administrator's list of a person's sessions shows: the browser's
  -- own name for itself (cut to 200 bytes) and how they signed in ("password",
  -- "passkey", "sso:<provider slug>", "invite", "registration", "reset").
  user_agent TEXT COLLATE "C" NOT NULL DEFAULT '',
  method     TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- Several organizations per account (3.7). current_tenant is the organization
  -- the session last chose ('' is none). proofs is JSON: a map from tenant id
  -- to {method, provider, pid, at, seen, passkey, after}. The default tenant's entry
  -- is the sign-in (method password|passkey|sso|social, the provider's slug and
  -- id, passkey: when one was last presented); an organization's entry is a
  -- verification made for it afterwards (sso|passkey), or expired once its
  -- idle time passed (after: when; only what was proved later counts for it).
  -- The default tenant's entry also holds when the person last verified themselves
  -- again in this session (rv, epoch ms) and how (rvby: password|passkey|email):
  -- the step-up of high-risk actions, which counts for ten minutes and never slides.
  -- Times are epoch milliseconds. client is web, signin for the unfinished
  -- sign-in of an app, which reaches only what the sign-in still needs (internal/api/appsignin.go), or
  -- app for the session of the page in an app: device_id is then its app_devices row, with which it
  -- ends ('' for every other; no foreign key: a device is never deleted before it has ended).
  current_tenant TEXT COLLATE "C" NOT NULL DEFAULT '',
  proofs         TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  client         TEXT COLLATE "C" NOT NULL DEFAULT 'web',
  device_id      TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- What the client said it is (the PetalBook-Client header; '' when not known) and, for a browser, its name
  -- worked out from the User-Agent. For diagnosis and counts, never a permission: anybody can write it. client_day is the last
  -- UTC day ('YYYY-MM-DD') the session was counted in site_client_daily.
  platform       TEXT COLLATE "C" NOT NULL DEFAULT '',
  os             TEXT COLLATE "C" NOT NULL DEFAULT '',
  browser        TEXT COLLATE "C" NOT NULL DEFAULT '',
  app_version    TEXT COLLATE "C" NOT NULL DEFAULT '',
  web_build      TEXT COLLATE "C" NOT NULL DEFAULT '',
  client_day     TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions(user_id, last_used);
CREATE INDEX sessions_last_used ON sessions(last_used);
CREATE INDEX sessions_created ON sessions(created);
CREATE INDEX sessions_device ON sessions(device_id, created) WHERE device_id <> '';

-- Why a session ended without the person signing out (the sign-in page says so
-- when they come back). One row is kept for 30 days with the SHA-256 of the
-- session cookie value (never the value), the reason and the time; the daily
-- sweep deletes by session_ends_ended. It is looked up only by the hash of a
-- cookie the browser sent. user_id is whose it was, so that enabling a person
-- (or their tenant) again can forget their `disabled` records. No foreign key:
-- the record of a deleted person goes with the daily sweep like any other.
CREATE TABLE session_ends (
  id      TEXT COLLATE "C" PRIMARY KEY,
  user_id TEXT COLLATE "C" NOT NULL,
  reason  TEXT COLLATE "C" NOT NULL,
  ended   BIGINT NOT NULL
);
CREATE INDEX session_ends_ended ON session_ends(ended);
CREATE INDEX session_ends_user ON session_ends(user_id);

-- name and email are what an invite fills in on the form that
-- accepts it; site_admin makes the account a site administrator.
CREATE TABLE invites (
  id         TEXT COLLATE "C" PRIMARY KEY,
  tenant_id  TEXT COLLATE "C" NOT NULL DEFAULT '0000000000' REFERENCES tenants(id),
  token_hash TEXT COLLATE "C" NOT NULL UNIQUE,
  role       TEXT COLLATE "C" NOT NULL,
  site_admin BIGINT NOT NULL DEFAULT 0,
  created_by TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created    BIGINT NOT NULL,
  expires    BIGINT NOT NULL,
  used       BIGINT NOT NULL DEFAULT 0,
  used_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  name       TEXT COLLATE "C" NOT NULL DEFAULT '',
  email      TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The ids of the local groups of the tenant the account joins when the invite
  -- is accepted (a batch of new people by file names them), comma separated.
  groups     TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- email_key is email in EmailKey form ('' without one): a batch of new
  -- people does not invite an address that has an open invite of the tenant.
  email_key  TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- 1 when following the link proves email: the site's own sender mailed it
  -- there and nobody else was given it. Any other link asks for a mailed code.
  proves     BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX invites_expires ON invites(expires);
CREATE INDEX invites_tenant ON invites(tenant_id);
CREATE INDEX invites_email ON invites(tenant_id, email_key) WHERE email_key <> '';
-- Deleting a person deletes their invites (the foreign key's cascade).
CREATE INDEX invites_created_by ON invites(created_by);

-- Spaces. name_key is the name folded by Go (FoldName), so that both databases
-- search and sort the same. inbox is the folder quick notes go to. size_bytes
-- is the background measurement (NULL until the first one; when it was made is
-- in space_measure).
-- last_used, cache_state, pinned, exempt and index_bytes are the server storage
-- of 3.1. page_count and usage_bytes are what the quotas count (usage_assets is
-- the attachments' part of usage_bytes, and asset_size the attachments' part of
-- what the last measurement found, counted or not), usage_user the
-- person the space is counted for (its first owner, '' when none). location
-- says where the bytes live (server, own, tenant, site), remote_via is '' without
-- a remote, the provider of a connection or 'git', remote_state the remote's
-- state ('' without one). remote_lost_at is when the space last lost the GitHub
-- access its remote synced through (0: never): the
-- storage requirement's grace period starts again from then.
-- kept, archived_at, restored_at and restore_bytes are the archive of 3.5:
-- kept is a tenant's request that the space is never archived, archived_at when
-- the space was archived (0: it is not), restored_at when its text was last
-- fetched again after an eviction or an archive (the controller leaves it alone
-- for protectHours), and restore_bytes what its clone held when it left, which
-- is what a restore fetches (the estimate of how long one takes).
-- storage_mode (server, own, tenant or site) and storage_target (the id of the
-- storage target a tenant or site space is at, '' for the others) are the space's mode
-- of 3.6, kept like remote_via from the content remote: the list of the spaces
-- that are not where the organisation's rules now put new ones is one index.
CREATE TABLE spaces (
  id           TEXT COLLATE "C" PRIMARY KEY,
  tenant_id    TEXT COLLATE "C" NOT NULL DEFAULT '0000000000' REFERENCES tenants(id),
  name         TEXT COLLATE "C" NOT NULL,
  name_key     TEXT COLLATE "C" NOT NULL DEFAULT '',
  personal_of  TEXT COLLATE "C" UNIQUE REFERENCES users(id) ON DELETE CASCADE,
  created      BIGINT NOT NULL,
  inbox        TEXT COLLATE "C" NOT NULL DEFAULT 'Inbox',
  -- 0, 1 (disabled by its organisation) or 2 (by the site, which only the site undoes); readers compare with 0.
  disabled     BIGINT NOT NULL DEFAULT 0,
  size_bytes   BIGINT,
  last_used    BIGINT NOT NULL DEFAULT 0,
  cache_state  TEXT COLLATE "C" NOT NULL DEFAULT '',
  pinned       BIGINT NOT NULL DEFAULT 0,
  exempt       BIGINT NOT NULL DEFAULT 0,
  index_bytes  BIGINT NOT NULL DEFAULT 0,
  page_count   BIGINT NOT NULL DEFAULT 0,
  usage_bytes  BIGINT NOT NULL DEFAULT 0,
  asset_size   BIGINT NOT NULL DEFAULT 0,
  usage_assets BIGINT NOT NULL DEFAULT 0,
  usage_user   TEXT COLLATE "C" NOT NULL DEFAULT '',
  location     TEXT COLLATE "C" NOT NULL DEFAULT 'server',
  remote_via   TEXT COLLATE "C" NOT NULL DEFAULT '',
  remote_state TEXT COLLATE "C" NOT NULL DEFAULT '',
  remote_lost_at BIGINT NOT NULL DEFAULT 0,
  -- The later of when the space lost the access its attachment repository synced
  -- through and when it last got attachments, having none, while it was asked.
  assets_lost_at BIGINT NOT NULL DEFAULT 0,
  kept         BIGINT NOT NULL DEFAULT 0,
  archived_at  BIGINT NOT NULL DEFAULT 0,
  restored_at  BIGINT NOT NULL DEFAULT 0,
  restore_bytes BIGINT NOT NULL DEFAULT 0,
  storage_mode   TEXT COLLATE "C" NOT NULL DEFAULT 'server',
  storage_target TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The space's icon (3.9, docs/api.md, "A space's icon"), kept from its
  -- repository so that a list shows it without opening the space, also while it
  -- is evicted or archived: icon is "" (none), "e:" and the emoji, "n:" and the
  -- icon's name (and "|" and its color, when it has one), or "i:" and the
  -- version of the image; icon_small is the 64 px
  -- copy of that image, at most 16 KB, as base64 text ("" for the others).
  icon           TEXT COLLATE "C" NOT NULL DEFAULT '',
  icon_small     TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- What the space's general access gives: '' nothing, 'viewer' or 'editor' (Core's
  -- docs/api.md, "Sharing"). For whom is open_to.
  -- 'commenter', here and in the tables of page sharing, and the report kind 'comment' are kept for comments on
  -- pages: no code writes them yet, and adding them later would rebuild these tables on SQLite.
  open_role      TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (open_role IN ('', 'viewer', 'commenter', 'editor')),
  -- Where the attachments are: 'git' (the space's repository, or its attachment repository
  -- when remotes has one), 'disk' (DATA/attachments) or 'bucket' (the site's). No default on
  -- purpose: who makes a space says it. attachments_used and attachments_job are of the moves
  -- into the bucket and out of it: what has gone there (0 nothing, 1 an attachment, 2 the
  -- space's own were moved, 3 they were moved back and attachments is 'git' again), and the
  -- last move's job (which may have been pruned).
  attachments      TEXT COLLATE "C" NOT NULL CHECK (attachments IN ('git', 'disk', 'bucket')),
  attachments_used BIGINT NOT NULL DEFAULT 0,
  attachments_job  TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- What the live attachments on the server's disk weigh (the sum of their rows), kept with
  -- them. size_bytes, asset_size, usage_bytes and usage_assets have it in them.
  disk_bytes       BIGINT NOT NULL DEFAULT 0,
  -- Who has the general access besides the members: '' nobody, everyone in the organisation, or
  -- also everyone with an account who opened the space's link (share_links with page_id '').
  -- Always '' for a personal space, and never 'organization' in the default tenant.
  open_to          TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (open_to IN ('', 'organization', 'signedIn')),
  CHECK ((open_to = '') = (open_role = ''))
);
-- Whether the site's bucket is in use.
CREATE INDEX spaces_bucket ON spaces(id) WHERE attachments = 'bucket';
-- The spaces open to more than their members: what the server holds in memory, and the list of them by name.
CREATE INDEX spaces_open ON spaces(tenant_id, name_key, id) WHERE open_to <> '';
-- The lists of spaces: one index for each sort, within a tenant and across all
-- of them; the filters that pick a few rows (a pin, an exemption) or a column
-- (where the remote stands) have their own.
CREATE INDEX spaces_created_t ON spaces(tenant_id, created, id);
CREATE INDEX spaces_created ON spaces(created, id);
CREATE INDEX spaces_name_t ON spaces(tenant_id, name_key, id);
CREATE INDEX spaces_name ON spaces(name_key, id);
CREATE INDEX spaces_bytes_t ON spaces(tenant_id, size_bytes DESC, id);
CREATE INDEX spaces_bytes ON spaces(size_bytes DESC, id);
CREATE INDEX spaces_used_t ON spaces(tenant_id, last_used DESC, id);
CREATE INDEX spaces_used ON spaces(last_used DESC, id);
CREATE INDEX spaces_via_t ON spaces(tenant_id, remote_via, created, id);
CREATE INDEX spaces_via ON spaces(remote_via, created, id);
CREATE INDEX spaces_rstate_t ON spaces(tenant_id, remote_state, created, id);
CREATE INDEX spaces_rstate ON spaces(remote_state, created, id);
CREATE INDEX spaces_pinned ON spaces(created, id) WHERE pinned <> 0;
CREATE INDEX spaces_lost ON spaces(remote_lost_at, id) WHERE remote_lost_at <> 0;
CREATE INDEX spaces_lost_t ON spaces(tenant_id, remote_lost_at, id) WHERE remote_lost_at <> 0;
CREATE INDEX spaces_assets_lost ON spaces(assets_lost_at, id) WHERE assets_lost_at <> 0;
CREATE INDEX spaces_assets_lost_t ON spaces(tenant_id, assets_lost_at, id) WHERE assets_lost_at <> 0;
CREATE INDEX spaces_exempt ON spaces(created, id) WHERE exempt <> 0;
-- The controller's idle spaces (eviction and archive), the least recently used
-- first, among the ones nothing keeps.
CREATE INDEX spaces_idle ON spaces(last_used, id) WHERE pinned = 0 AND exempt = 0 AND remote_via <> '';
-- The same within one tenant (its administrator's own next candidates).
CREATE INDEX spaces_idle_t ON spaces(tenant_id, last_used, id) WHERE pinned = 0 AND exempt = 0 AND remote_via <> '';
CREATE INDEX spaces_owner ON spaces(usage_user, created, id);
-- The moves list: the spaces whose mode or target is not the effective one.
CREATE INDEX spaces_storage ON spaces(tenant_id, storage_mode, storage_target, id);

-- The queue of the background measurement: when each space was last measured
-- (NULL: never). It is a table of its own so that the measurement, which
-- visits every space again and again, writes this narrow row and leaves the
-- space's wide, many-indexed row alone unless what it found changed.
-- size_at is when the space was last measured or tried (a failing space goes
-- to the back of the queue). measured_at is when it was last measured, set only
-- by a success (NULL: never), and is what the tenant's measuredAt shows.
-- tenant_id is the space's (it follows the space when an administrator moves it to
-- another organisation, 5.14), so that when
-- a tenant was last measured is one index lookup (its newest measured_at).
CREATE TABLE space_measure (
  space_id  TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  size_at   BIGINT,
  measured_at BIGINT
);
CREATE INDEX space_measure_due ON space_measure(size_at, space_id);
CREATE INDEX space_measure_tenant ON space_measure(tenant_id, measured_at);

CREATE TABLE space_members (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  user_id  TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role     TEXT COLLATE "C" NOT NULL,
  created  BIGINT NOT NULL,
  PRIMARY KEY (space_id, user_id)
);
CREATE INDEX space_members_user ON space_members(user_id);
-- Who holds a space role (docs/design/custom-roles.md, 3): only the rows whose role is the id of one, so a server
-- with no custom role pays nothing for it. The reads of a role's holders say the same predicate.
CREATE INDEX space_members_role ON space_members(role) WHERE role NOT IN ('owner', 'editor', 'viewer');

-- Whom a person has blocked (Core's docs/api.md, "Blocking, and invitations to a space"). Private: no query of an
-- administrator reads it, and nothing is audited. The index is for the purge of the blocked.
CREATE TABLE person_blocks (
  user_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  blocked TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created BIGINT NOT NULL,
  PRIMARY KEY (user_id, blocked),
  CHECK (user_id <> blocked)
);
CREATE INDEX person_blocks_blocked ON person_blocks(blocked);

-- The people invited to a space of the personal home who have not accepted: the membership is made when they do, and
-- until then they are strangers to the space.
CREATE TABLE space_invites (
  space_id   TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role       TEXT COLLATE "C" NOT NULL,
  invited_by TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created    BIGINT NOT NULL,
  PRIMARY KEY (space_id, user_id)
);
CREATE INDEX space_invites_user ON space_invites(user_id, created);
CREATE INDEX space_invites_by ON space_invites(invited_by, user_id);

-- Every stored draft has an opaque version, so two devices of one person
-- cannot silently replace each other's draft. The texts are last: SQLite goes
-- through them to reach a column after them.
CREATE TABLE drafts (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id  TEXT COLLATE "C" NOT NULL,
  user_id  TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  base_rev TEXT COLLATE "C" NOT NULL,
  version  TEXT COLLATE "C" NOT NULL DEFAULT '',
  created  BIGINT NOT NULL,
  updated  BIGINT NOT NULL,
  held     BIGINT NOT NULL DEFAULT 0,
  due      BIGINT NOT NULL,
  applying BIGINT NOT NULL DEFAULT 0,
  -- Written when the page is deleted: what its sharing, which ends then, still gave the author (1: the page; and 2:
  -- only with the organisation's proof; and 4: its title to change). 0: nothing. It lets them have this text back.
  shared   BIGINT NOT NULL DEFAULT 0,
  meta     TEXT COLLATE "C" NOT NULL,
  body     TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (space_id, page_id, user_id)
);
CREATE INDEX drafts_due ON drafts(held, due);
CREATE INDEX drafts_applying ON drafts(applying) WHERE applying = 1;
-- Deleting a person deletes their drafts (the foreign key's cascade).
CREATE INDEX drafts_user ON drafts(user_id);

-- The remote repositories of a space, one row per role, and their credentials.
-- role 'content' is the repository the space follows (a row with an empty url
-- is a space that only has an SSH key pair so far); role 'assets' is its
-- attachment repository (3.1). Tokens and private keys are stored encrypted
-- (see the secret package). provider is the provider a remote goes through:
-- 'git' for a plain address with a key or a token, otherwise a connection's
-- provider; via, installation_id, repo_id and cred_user_id say which of that
-- provider's credentials syncs it (via 'app': the installation; via 'user':
-- the person whose link it is). target_id is reserved for the storage target
-- (3.6) that made the repository. used (role 'assets'): 1 once an attachment
-- has gone to it, 2 once the space's own attachments were moved into it (its
-- repository ignores assets/ from then on). job_id (role 'assets'): the last
-- move of the space's attachments into it, a row of jobs (pruned with it).
CREATE TABLE remotes (
  space_id        TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  role            TEXT COLLATE "C" NOT NULL CHECK (role IN ('content', 'assets')),
  url             TEXT COLLATE "C" NOT NULL DEFAULT '',
  branch          TEXT COLLATE "C" NOT NULL DEFAULT 'main',
  cred_type       TEXT COLLATE "C" NOT NULL DEFAULT '',
  username        TEXT COLLATE "C" NOT NULL DEFAULT '',
  token_enc       TEXT COLLATE "C" NOT NULL DEFAULT '',
  privkey_enc     TEXT COLLATE "C" NOT NULL DEFAULT '',
  pubkey          TEXT COLLATE "C" NOT NULL DEFAULT '',
  last_good       TEXT COLLATE "C" NOT NULL DEFAULT '',
  state           TEXT COLLATE "C" NOT NULL DEFAULT 'local',
  error_kind      TEXT COLLATE "C" NOT NULL DEFAULT '',
  last_error      TEXT COLLATE "C" NOT NULL DEFAULT '',
  remote_tip      TEXT COLLATE "C" NOT NULL DEFAULT '',
  last_sync       BIGINT NOT NULL DEFAULT 0,
  updated         BIGINT NOT NULL,
  provider        TEXT COLLATE "C" NOT NULL DEFAULT 'git',
  via             TEXT COLLATE "C" NOT NULL DEFAULT '',
  installation_id BIGINT NOT NULL DEFAULT 0,
  repo_id         BIGINT NOT NULL DEFAULT 0,
  cred_user_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  target_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
  used            BIGINT NOT NULL DEFAULT 0,
  job_id          TEXT COLLATE "C" NOT NULL DEFAULT '',
  found_empty     BIGINT NOT NULL DEFAULT 0,
  -- Of an attachment repository: the head last taken over from it or pushed to it,
  -- '-' when it had no branch, 'named' when assets_listing has only what the pages
  -- named, '' before any of these.
  seen_head       TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (space_id, role)
);
-- "The spaces using a connection": one index scan for both roles.
CREATE INDEX remotes_installation ON remotes(installation_id) WHERE installation_id <> 0;
CREATE INDEX remotes_cred_user ON remotes(cred_user_id) WHERE cred_user_id <> '';
-- "Is this repository some space's remote".
CREATE INDEX remotes_repo ON remotes(repo_id) WHERE repo_id <> 0;
-- "The spaces made at a storage target".
CREATE INDEX remotes_target ON remotes(target_id) WHERE target_id <> '';
-- The spaces whose content was set aside (error_kind 'rescued'): rare, and they
-- stay until an owner syncs; the home lists them.
CREATE INDEX remotes_rescued ON remotes(space_id) WHERE role = 'content' AND error_kind = 'rescued';

-- The last connection of a space to a repository (kind remote.connect) while it
-- is under way or has failed: the token it was given, sealed, which its job
-- does not hold. Deleted when it succeeds or is cancelled, and a week after.
CREATE TABLE remote_attempts (
  space_id  TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  job_id    TEXT COLLATE "C" NOT NULL,
  token_enc TEXT COLLATE "C" NOT NULL DEFAULT '',
  created   BIGINT NOT NULL
);

-- What is known of a remote host (3.6, "Partial sync is automatic"): whether it
-- can filter a fetch (Git protocol v2 "fetch" advertising "filter"), found the
-- first time a space connects to it and again every 30 days. host is the host
-- in lower case, with its port when the address names one that is not the
-- scheme's own; a local remote (tests only) is "file://" and its path.
-- partial is 'yes', 'no' or 'unknown'; checked is when it was last asked (ms).
CREATE TABLE remote_hosts (
  host    TEXT COLLATE "C" NOT NULL PRIMARY KEY,
  partial TEXT COLLATE "C" NOT NULL DEFAULT 'unknown' CHECK (partial IN ('yes', 'no', 'unknown')),
  checked BIGINT NOT NULL DEFAULT 0
);

-- Push notifications (5.6, docs/api.md "Push notifications"): what a space
-- that follows a remote knows of being told about pushes. One row at most for
-- a space (its content remote), made when there is something to say:
--   kind           'gitlab' or 'gitea' (a hook of the space's own: which
--                  signature a delivery must carry) or 'app' (a GitHub remote
--                  the App's push events cover: the App is installed on the
--                  repository);
--   hook_id        the public part of POST /api/hooks/{hook}; '' when no hook is
--                  kept (the row then only records why, in reason);
--   hook_url       the address the forge was given, to see that the public
--                  address has not changed since;
--   forge_hook     the hook's id at the forge, for deleting it;
--   secret_enc     the hook's secret (32 random bytes, sealed like the other
--                  secrets);
--   reason         why there is no hook: 'no_permission', 'app_not_installed';
--   created        when the row (the hook, or the refusal) was made, ms: a
--                  refusal is tried again a day later;
--   last_delivery  the last good delivery, ms (0: none yet, so the space is not
--                  trusted to be told); pushed_at the last push told while the
--                  space was closed or evicted (0: none);
--   silent         1 when a poll found commits no delivery had announced: the
--                  space polls at the interval until the next good delivery.
-- A GitHub App's pushes are matched through remotes_repo, not here.
CREATE TABLE remote_pushes (
  space_id      TEXT COLLATE "C" NOT NULL PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  kind          TEXT COLLATE "C" NOT NULL DEFAULT '',
  hook_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
  hook_url      TEXT COLLATE "C" NOT NULL DEFAULT '',
  forge_hook    TEXT COLLATE "C" NOT NULL DEFAULT '',
  secret_enc    TEXT COLLATE "C" NOT NULL DEFAULT '',
  reason        TEXT COLLATE "C" NOT NULL DEFAULT '',
  created       BIGINT NOT NULL DEFAULT 0,
  last_delivery BIGINT NOT NULL DEFAULT 0,
  pushed_at     BIGINT NOT NULL DEFAULT 0,
  silent        BIGINT NOT NULL DEFAULT 0
);
-- A delivery names its hook: one indexed read.
CREATE UNIQUE INDEX remote_pushes_hook ON remote_pushes(hook_id) WHERE hook_id <> '';

-- Server-wide records as text by key (most are JSON): what is not a setting.
-- The daily text's interfaces and providers, the captcha's site key, the
-- storage policy's 'since', the mail sender, the
-- marker 'passkey_fake_key', and 'first_user', the time
-- the first account was made (MarkFirstUser). Policy is in layered_settings and
-- every secret in secrets; nothing here is a setting or a secret.
CREATE TABLE site_records (
  key     TEXT COLLATE "C" PRIMARY KEY,
  value   TEXT COLLATE "C" NOT NULL,
  updated BIGINT NOT NULL
);

-- The layered settings (see internal/settings). A row is one layer's value of
-- one key and what that layer lets the layers below do.
--   layer 'site', layer_id '':       the site's own value and lower.
--   layer 'site', layer_id a tenant: the site's rule for that tenant. It has a
--                                    source (manual, billing) and may have a
--                                    window: starts and ends (milliseconds,
--                                    NULL for none; it counts from starts up to,
--                                    not including, ends).
--   layer 'tenant', layer_id a tenant: the tenant's own value and lower.
--   layer 'plan', layer_id a plan:   a rule of the plan (source 'plan').
-- One row per (layer, layer_id, key, source). There is no foreign key on the
-- shared layer_id column: DeleteTenant and DeletePlan delete their rows.
CREATE TABLE layered_settings (
  layer    TEXT COLLATE "C" NOT NULL,
  layer_id TEXT COLLATE "C" NOT NULL,
  key      TEXT COLLATE "C" NOT NULL,
  source   TEXT COLLATE "C" NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'billing', 'plan')),
  value    TEXT COLLATE "C" NOT NULL DEFAULT '',
  lower    TEXT COLLATE "C" NOT NULL DEFAULT '',
  starts   BIGINT,
  ends     BIGINT,
  set_by   TEXT COLLATE "C" NOT NULL DEFAULT '',
  updated  BIGINT NOT NULL,
  -- The reason shown to a tenant's administrators beside what the rule
  -- leaves them (docs/api.md, "Forced, minimum, default"); '' for none, at
  -- most 200 characters. Nothing reads or writes it through the API yet.
  note     TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (length(note) <= 200),
  PRIMARY KEY (layer, layer_id, key, source),
  CHECK (ends IS NULL OR starts IS NULL OR ends > starts)
);
CREATE INDEX layered_settings_starts ON layered_settings(starts) WHERE starts IS NOT NULL;
CREATE INDEX layered_settings_ends ON layered_settings(ends) WHERE ends IS NOT NULL;

-- Every secret the server keeps for the site or for a tenant, sealed with the
-- server's key (internal/secret) and bound to its scope and name. The API only
-- ever says whether one is set and when it changed; the value goes to the code
-- that uses it, nowhere else. There is no foreign key on the shared tenant_id
-- column: DeleteTenant deletes a tenant's rows.
--   scope 'site',   tenant_id '':        a secret of the site.
--   scope 'tenant', tenant_id a tenant:  a secret of that tenant.
CREATE TABLE secrets (
  scope      TEXT COLLATE "C" NOT NULL CHECK (scope IN ('site', 'tenant')),
  tenant_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  name       TEXT COLLATE "C" NOT NULL,
  value      TEXT COLLATE "C" NOT NULL,
  updated    BIGINT NOT NULL,
  updated_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (scope, tenant_id, name),
  CHECK ((scope = 'site') = (tenant_id = ''))
);

-- One row: every write of layered_settings adds one to rev in its transaction,
-- so a process that did not make the write (the CLI, a standby server) is seen
-- by one point read.
CREATE TABLE settings_rev (
  id  BIGINT PRIMARY KEY CHECK (id = 1),
  rev BIGINT NOT NULL
);

-- The daily text: the lines an administrator pasted or uploaded, a space's
-- choice of the server's sources, and what the external interfaces said
-- (kept seven days).
CREATE TABLE daily_lines (
  position BIGINT PRIMARY KEY,
  lang     TEXT COLLATE "C" NOT NULL DEFAULT '',
  body     TEXT COLLATE "C" NOT NULL,
  author   TEXT COLLATE "C" NOT NULL DEFAULT '',
  source   TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX daily_lines_lang ON daily_lines(lang, position);

CREATE TABLE space_daily (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  inherit  BIGINT NOT NULL DEFAULT 1,
  apis     TEXT COLLATE "C" NOT NULL DEFAULT '[]'
);

-- A space's own values of the automatic cleanup of attachments no page refers to
-- (the space layer of attachments.autoCleanup and attachments.autoCleanupDays):
-- NULL follows the layers above. The daily pass reads the rows with enabled = 1
-- through the partial index, so finding the spaces that have it on is one
-- indexed read, with no space opened.
CREATE TABLE space_autoclean (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  enabled  BIGINT,
  days     BIGINT
);
CREATE INDEX space_autoclean_on ON space_autoclean(space_id) WHERE enabled = 1;

-- A space moved to another organisation (5.14 part 3) whose follow-up steps
-- (publishing turned off, the webhook made again, a storage move) are not all
-- done: written in the transaction that moves the space, deleted when they are.
-- source is the organisation the space left (a merge of it finishes these before
-- it ends, a merge asked again included), job_id the job that moved it.
CREATE TABLE tenant_move_after (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  source   TEXT COLLATE "C" NOT NULL,
  job_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  created  BIGINT NOT NULL
);
CREATE INDEX tenant_move_after_source ON tenant_move_after(source);

-- A space's public name and whether it is served (5.11, Core's docs/api.md,
-- "Public pages"). The settings themselves are the publish section of the
-- space's space.yml; this row is the copy the server looks the space up by
-- (the slug is unique on the site). A row exists while the space's section has a
-- slug or a GitHub Pages target. An administrator's takedown is not here but in
-- publish_takedowns: it must outlive the row.
CREATE TABLE space_publish (
  space_id    TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  slug        TEXT COLLATE "C" NOT NULL DEFAULT '',
  site        BIGINT NOT NULL DEFAULT 0,
  -- The GitHub Pages target (5.11 part B), the copy the server pushes by: the
  -- repository ("owner/name", '' for none), branch, how it is reached ("app" or
  -- "user") and the custom domain ('' for none); gh_user is the person whose
  -- GitHub credential reaches it (the one who saved the target).
  gh_repo     TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_branch   TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_via      TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_domain   TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_user     TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The public title the word filter last let through: another one in the section is looked at before it is shown.
  title_ok    TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- Set with a public title or address that has flagged words, emptied when they are reported.
  flag_due    TEXT COLLATE "C" NOT NULL DEFAULT ''
);
-- A row with no slug is a takedown of a space that has no public name (it holds until lifted),
-- or a space that publishes to GitHub Pages alone.
CREATE UNIQUE INDEX space_publish_slug ON space_publish(slug) WHERE slug <> '';
-- A repository and branch are the target of one space, on the whole server.
CREATE UNIQUE INDEX space_publish_gh_target ON space_publish(lower(gh_repo), gh_branch) WHERE gh_repo <> '';

-- The pages a space has made public, in the order they were made public (seq):
-- the order that decides which of two pages with one slug keeps it, and the
-- slug each has now (unique within the space).
-- An administrator's takedown of a space's publishing (down_at in ms). It has no
-- foreign key to the space and is kept apart from space_publish, which goes with
-- the space into the recycle bin: a takedown is lifted only by the administrator
-- who lifts it, never by a space leaving the bin or by publishing settings.
CREATE TABLE publish_takedowns (
  space_id    TEXT COLLATE "C" PRIMARY KEY,
  down_at     BIGINT NOT NULL,
  down_by     TEXT COLLATE "C" NOT NULL DEFAULT '',
  down_reason TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- Who took it down: what the site did, only the site lifts or repeats.
  layer       TEXT COLLATE "C" NOT NULL DEFAULT 'organisation' CHECK (layer IN ('organisation', 'site'))
);

-- What a public site sent in bytes and how often it was opened, a row per UTC day ('YYYY-MM-DD') and space
-- (docs/api.md, "Traffic of public sites"), kept 35 days. It has no foreign key
-- to the space: deleting a space and restoring it does not reset the day.
CREATE TABLE publish_traffic (
  day       TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  space_id  TEXT COLLATE "C" NOT NULL,
  sent      BIGINT NOT NULL DEFAULT 0,
  pictures  BIGINT NOT NULL DEFAULT 0,
  downloads BIGINT NOT NULL DEFAULT 0,
  views     BIGINT NOT NULL DEFAULT 0,
  -- Reserved for a later notice to the owners; nothing writes it now.
  told      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (day, space_id)
);

-- How many people and devices used which client, a row per UTC day, client and version (docs/api.md, "Usage by
-- platform and version"), kept 13 months. Counts only: no person, session or address. client is '' (everybody),
-- 'app', 'web' or one client's id; version is '' for the client as a whole. The people7 ... devices30 columns
-- are what the 7 and 30 days that ended with the day came to, written once the day is over.
CREATE TABLE site_client_daily (
  day       TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  client    TEXT COLLATE "C" NOT NULL,
  version   TEXT COLLATE "C" NOT NULL DEFAULT '',
  people    BIGINT NOT NULL DEFAULT 0,
  devices   BIGINT NOT NULL DEFAULT 0,
  people7   BIGINT,
  devices7  BIGINT,
  people30  BIGINT,
  devices30 BIGINT,
  PRIMARY KEY (day, client, version)
);

-- Who was at which version of the apps at the end of each UTC day (docs/api.md, "Usage by platform and
-- version"), kept as long as site_client_daily. Counts only. client is an app's id and version its version,
-- 'unknown' or 'other'; the row client '' version '' is all people of the apps, each once, and their devices,
-- written for every day counted. Days are counted from the first with somebody on an app.
CREATE TABLE site_version_daily (
  day     TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  client  TEXT COLLATE "C" NOT NULL,
  version TEXT COLLATE "C" NOT NULL DEFAULT '',
  people  BIGINT NOT NULL,
  devices BIGINT NOT NULL,
  PRIMARY KEY (day, client, version)
);

CREATE TABLE public_pages (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id  TEXT COLLATE "C" NOT NULL,
  seq      BIGINT NOT NULL,
  slug     TEXT COLLATE "C" NOT NULL,
  -- What the word filter said of the version shown (Core's docs/design/moderation.md, 7). checked names what it is of:
  -- the page's revision and what of it is shown, and for a refused one the words looked for; '' before the first.
  -- matched are the refused words, one a line: the page is then withheld and answers as if it were not public. flags
  -- are the flagged words of this version and flagged those a report was made for, normalised, one a line; those
  -- reported to an organisation, being its own alone, begin with its id and a tab.
  checked  TEXT COLLATE "C" NOT NULL DEFAULT '',
  matched  TEXT COLLATE "C" NOT NULL DEFAULT '',
  flags    TEXT COLLATE "C" NOT NULL DEFAULT '',
  flagged  TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (space_id, page_id),
  UNIQUE (space_id, slug)
);

-- A slug a page had and gave up: its old address answers 301 for as long as no
-- other page has taken the slug.
CREATE TABLE public_redirects (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  slug     TEXT COLLATE "C" NOT NULL,
  page_id  TEXT COLLATE "C" NOT NULL,
  -- Counts up in the space: the oldest redirects go first when there are too many.
  n        BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (space_id, slug)
);

-- The state of a space's pushes to GitHub Pages: where the files it wrote are
-- now (repo, branch, via, user: empty when none), a fingerprint of what was
-- pushed last (so an unchanged space is not pushed again), the last push and
-- the last error with when it began (a failure that lasts a day tells the
-- owners), and when the next try is due. pages_state is GitHub's own Pages
-- setting as the last push saw it: on, off, unknown.
CREATE TABLE pages_push (
  space_id      TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  repo          TEXT COLLATE "C" NOT NULL DEFAULT '',
  branch        TEXT COLLATE "C" NOT NULL DEFAULT '',
  via           TEXT COLLATE "C" NOT NULL DEFAULT '',
  user_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
  fp            TEXT COLLATE "C" NOT NULL DEFAULT '',
  pushed_at     BIGINT NOT NULL DEFAULT 0,
  commit_sha    TEXT COLLATE "C" NOT NULL DEFAULT '',
  files         BIGINT NOT NULL DEFAULT 0,
  bytes         BIGINT NOT NULL DEFAULT 0,
  err_code      TEXT COLLATE "C" NOT NULL DEFAULT '',
  err_msg       TEXT COLLATE "C" NOT NULL DEFAULT '',
  err_at        BIGINT NOT NULL DEFAULT 0,
  failing_since BIGINT NOT NULL DEFAULT 0,
  told          BIGINT NOT NULL DEFAULT 0,
  attempts      BIGINT NOT NULL DEFAULT 0,
  next_at       BIGINT NOT NULL DEFAULT 0,
  pages_state   TEXT COLLATE "C" NOT NULL DEFAULT '',
  site_url      TEXT COLLATE "C" NOT NULL DEFAULT '',
  pages_branch  TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- What the last push left out: a JSON list of {path, reason}.
  left_out      TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- While attachments cannot be had and pushes go out without them: a JSON
  -- object with since when, how many tries, and when the next one is due.
  waiting       TEXT COLLATE "C" NOT NULL DEFAULT ''
);

-- What the server wrote to GitHub, by target: each path with the name of the
-- content it wrote (Git's blob name). This is the only record: a push replaces or
-- removes a path only if it is here and the branch still holds this very content.
-- It has no foreign key, so that it outlives the space: a deleted, purged or
-- recycled space's files are still removed by the sweep. repo is lower case.
CREATE TABLE pages_files (
  repo   TEXT COLLATE "C" NOT NULL,
  branch TEXT COLLATE "C" NOT NULL,
  path   TEXT COLLATE "C" NOT NULL,
  sha    TEXT COLLATE "C" NOT NULL,
  -- 1: the file was in the branch already with this very content; it is never removed.
  adopted BIGINT NOT NULL DEFAULT 0,
  -- unsure 1: the push that wrote sha is not known to have moved the branch;
  -- was is the name the path had there before ('' when the push was to add it).
  -- The next push or removal reads the branch and settles it.
  unsure BIGINT NOT NULL DEFAULT 0,
  was    TEXT COLLATE "C" NOT NULL DEFAULT '',
  size   BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (repo, branch, path)
);

-- Who a target belongs to and how to reach it, kept with the files above and
-- also past the space: the people whose connections may push there (the saver
-- first, then the owners), the owners to tell when what is left on GitHub cannot
-- be removed, and the state of the removal. A target with no space that holds it
-- in space_publish is an orphan, and its files are removed.
CREATE TABLE pages_targets (
  repo     TEXT COLLATE "C" NOT NULL,
  branch   TEXT COLLATE "C" NOT NULL,
  space_id TEXT COLLATE "C" NOT NULL DEFAULT '',
  name     TEXT COLLATE "C" NOT NULL DEFAULT '',
  tenant   TEXT COLLATE "C" NOT NULL DEFAULT '',
  users    TEXT COLLATE "C" NOT NULL DEFAULT '',
  owners   TEXT COLLATE "C" NOT NULL DEFAULT '',
  attempts BIGINT NOT NULL DEFAULT 0,
  next_at  BIGINT NOT NULL DEFAULT 0,
  err_msg  TEXT COLLATE "C" NOT NULL DEFAULT '',
  told     BIGINT NOT NULL DEFAULT 0,
  -- Whose installation of the App may push there: the tenant's, or the person's
  -- (the saver's), as when the target was saved; none of another's ever.
  install_tenant TEXT COLLATE "C" NOT NULL DEFAULT '',
  install_user   TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- A sealed copy of what a removal needs of the connection of a person whose
  -- account is deleted (the only credential that could remove the files), used by
  -- the sweep alone and wiped when the removal is done or after thirty days
  -- (sealed_at, ms). failing_since is when the removal first failed; admin_told
  -- when the site's administrators were told (after a week). Copies of one
  -- connection hold the same pair of tokens; renewing_until is the lease of the
  -- one process asking the host for a new one, as in linked_accounts.
  sealed        TEXT COLLATE "C" NOT NULL DEFAULT '',
  sealed_at     BIGINT NOT NULL DEFAULT 0,
  renewing_until BIGINT NOT NULL DEFAULT 0,
  failing_since BIGINT NOT NULL DEFAULT 0,
  admin_told    BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (repo, branch)
);

CREATE TABLE daily_cache (
  api_key TEXT COLLATE "C" NOT NULL,
  lang    TEXT COLLATE "C" NOT NULL,
  period  TEXT COLLATE "C" NOT NULL,
  skip    BIGINT NOT NULL,
  body    TEXT COLLATE "C" NOT NULL,
  fetched BIGINT NOT NULL,
  PRIMARY KEY (api_key, lang, period, skip)
);
CREATE INDEX daily_cache_latest ON daily_cache(api_key, lang, fetched);
CREATE INDEX daily_cache_fetched ON daily_cache(fetched);
CREATE INDEX daily_cache_api ON daily_cache(api_key, fetched);

-- A person's favourites in a space: pages, folders and saved views, in the
-- order the person put them. kind is page, folder or view.
CREATE TABLE favorites (
  user_id  TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  kind     TEXT COLLATE "C" NOT NULL,
  target   TEXT COLLATE "C" NOT NULL,
  position BIGINT NOT NULL,
  created  BIGINT NOT NULL,
  PRIMARY KEY (user_id, space_id, kind, target)
);
CREATE INDEX favorites_order ON favorites(user_id, space_id, position);
CREATE INDEX favorites_space ON favorites(space_id);

-- What one person keeps of a space for their own switcher: when they pinned it
-- and when they last opened it (Unix milliseconds, NULL for none). A row exists
-- only once the person pins, visits or adds the space; pins are listed in the order of
-- pinned_at. A row of a space the person can no longer reach stays until the
-- space or the account goes.
CREATE TABLE space_prefs (
  user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  space_id   TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  pinned_at  BIGINT,
  visited_at BIGINT,
  -- When the person put a space that is open to their organisation in their own list (ms; NULL: not).
  added_at   BIGINT,
  PRIMARY KEY (user_id, space_id)
);
CREATE INDEX space_prefs_space ON space_prefs(space_id);
CREATE INDEX space_prefs_added ON space_prefs(user_id) WHERE added_at IS NOT NULL;

-- One page open to more than its space, and links (Core's docs/api.md, "Sharing one page, and links").
-- open_to is the page's own choice ('' for the people of its space only) and open_role what it gives. A row also
-- stays for a page that is open to nobody while somebody is blocked from its links, or was added to it by name. The row
-- with page_id '' is only what the openers of the space's own link hang on: what a space is open to is in spaces. title
-- is the last known one, for "Shared with me". gone_at is when the page was found missing; the daily sweep deletes the
-- row 30 days later.
CREATE TABLE page_sharing (
  space_id  TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id   TEXT COLLATE "C" NOT NULL,
  title     TEXT COLLATE "C" NOT NULL DEFAULT '',
  open_to   TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (open_to IN ('', 'organization', 'signedIn', 'anyone')),
  open_role TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (open_role IN ('', 'viewer', 'commenter', 'editor')),
  gone_at   BIGINT,
  updated   BIGINT NOT NULL,
  PRIMARY KEY (space_id, page_id),
  CHECK ((open_to = '') = (open_role = ''))
);
CREATE INDEX page_sharing_gone ON page_sharing(gone_at) WHERE gone_at IS NOT NULL;

-- The link of a page, or of a whole space (page_id ''). key_hash is the SHA-256 (hex) of the key and
-- key_sealed the key itself sealed with the server's secret box, to show the link again. ends is NULL for a link
-- without an end. used is when it was last opened, written at most once a day: it keeps the space on the server.
CREATE TABLE share_links (
  id         TEXT COLLATE "C" PRIMARY KEY,
  space_id   TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  key_hash   TEXT COLLATE "C" NOT NULL,
  key_sealed TEXT COLLATE "C" NOT NULL,
  ends       BIGINT,
  used       BIGINT NOT NULL DEFAULT 0,
  created    BIGINT NOT NULL,
  created_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  UNIQUE (space_id, page_id)
);

-- Who with an account opened a page, or a whole space (page_id ''), by a link. The row opens it while link_id is its
-- link; blocked keeps the person from every link of it.
CREATE TABLE page_openers (
  space_id TEXT COLLATE "C" NOT NULL,
  page_id  TEXT COLLATE "C" NOT NULL,
  user_id  TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  link_id  TEXT COLLATE "C" NOT NULL,
  opened   BIGINT NOT NULL,
  blocked  BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (space_id, page_id, user_id),
  FOREIGN KEY (space_id, page_id) REFERENCES page_sharing(space_id, page_id) ON DELETE CASCADE
);
CREATE INDEX page_openers_page ON page_openers(space_id, page_id, opened, user_id);
CREATE INDEX page_openers_user ON page_openers(user_id, opened);

-- The people a page is shared with by name. shared_by is who added them ('' once that account is gone).
CREATE TABLE page_shares (
  space_id  TEXT COLLATE "C" NOT NULL,
  page_id   TEXT COLLATE "C" NOT NULL,
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role      TEXT COLLATE "C" NOT NULL CHECK (role IN ('viewer', 'commenter', 'editor')),
  shared_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  created   BIGINT NOT NULL,
  PRIMARY KEY (space_id, page_id, user_id),
  FOREIGN KEY (space_id, page_id) REFERENCES page_sharing(space_id, page_id) ON DELETE CASCADE
);
CREATE INDEX page_shares_user ON page_shares(user_id, created);

-- Editing without an account (Core's docs/api.md, "Editing without signing in"). These three are empty while
-- nobody may.
-- A page guests have changed. before is the version before their first change since somebody last looked ('' when
-- nothing is to be looked at), since and last when that and their latest change were. bytes is what they wrote
-- into it in all, and bytes_max how much they may.
CREATE TABLE guest_pages (
  space_id  TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id   TEXT COLLATE "C" NOT NULL,
  before    TEXT COLLATE "C" NOT NULL DEFAULT '',
  since     BIGINT NOT NULL DEFAULT 0,
  last      BIGINT NOT NULL DEFAULT 0,
  bytes     BIGINT NOT NULL DEFAULT 0,
  bytes_max BIGINT NOT NULL,
  PRIMARY KEY (space_id, page_id)
);

-- Texts of guests on their way into a page. held is when one was put aside for a person to look at, and why what
-- for (0 and '': it is written into the page once it is due). bytes is the length of body.
CREATE TABLE guest_drafts (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id  TEXT COLLATE "C" NOT NULL,
  guest_id TEXT COLLATE "C" NOT NULL,
  link_id  TEXT COLLATE "C" NOT NULL,
  base_rev TEXT COLLATE "C" NOT NULL,
  version  TEXT COLLATE "C" NOT NULL,
  created  BIGINT NOT NULL,
  updated  BIGINT NOT NULL,
  held     BIGINT NOT NULL DEFAULT 0,
  why      TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (why IN ('', 'conflict', 'access', 'content')),
  due      BIGINT NOT NULL,
  bytes    BIGINT NOT NULL,
  body     TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (space_id, page_id, guest_id),
  CHECK ((held = 0) = (why = ''))
);
CREATE INDEX guest_drafts_due ON guest_drafts(held, due);

-- Who edited without an account: a row when a guest begins (rev '') and one for each text written into a page. The
-- id begins with the time, as in notifications, so the daily sweep deletes by the primary key. No foreign key: a
-- row outlives the space. ip is for site administrators only.
CREATE TABLE guest_log (
  id        TEXT COLLATE "C" PRIMARY KEY,
  tenant_id TEXT COLLATE "C" NOT NULL,
  space_id  TEXT COLLATE "C" NOT NULL,
  page_id   TEXT COLLATE "C" NOT NULL,
  link_id   TEXT COLLATE "C" NOT NULL,
  guest_id  TEXT COLLATE "C" NOT NULL,
  rev       TEXT COLLATE "C" NOT NULL DEFAULT '',
  bytes     BIGINT NOT NULL DEFAULT 0,
  ip        TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX guest_log_tenant ON guest_log(tenant_id, id);

-- The addresses that were invited to a page and have not accepted: the right is made for the account that holds the
-- address when it accepts, never before. An ended row stays for as long again and is then deleted. page_id '' is
-- an invitation to the space, of the personal home. declined hides it from the invited person and from nobody else. sent and sends are of
-- the mail.
CREATE TABLE share_invites (
  id         TEXT COLLATE "C" PRIMARY KEY,
  space_id   TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  page_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  email      TEXT COLLATE "C" NOT NULL,
  email_key  TEXT COLLATE "C" NOT NULL,
  role       TEXT COLLATE "C" NOT NULL CHECK (role IN ('viewer', 'commenter', 'editor')),
  invited_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  created    BIGINT NOT NULL,
  expires    BIGINT NOT NULL,
  sent       BIGINT NOT NULL DEFAULT 0,
  sends      BIGINT NOT NULL DEFAULT 0,
  declined   BIGINT NOT NULL DEFAULT 0,
  UNIQUE (space_id, page_id, email_key)
);
CREATE INDEX share_invites_email ON share_invites(email_key, expires);
CREATE INDEX share_invites_expires ON share_invites(expires);
CREATE INDEX share_invites_by ON share_invites(invited_by);

-- The invitation mails of an address (to spaces, pages and organisations), and whether it refused them. key_hash is a
-- MAC of the EmailKey with a key of the server's (secret.Box.Derive), so the table alone does not tell an address, not
-- even by guessing. day is the days since 1970 (UTC), and sent the mails of that day. refused is 1 for an address that
-- wants none; such a row is kept, the others are swept after two days.
CREATE TABLE invited_addresses (
  key_hash TEXT COLLATE "C" PRIMARY KEY,
  day      BIGINT NOT NULL,
  sent     BIGINT NOT NULL,
  refused  BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX invited_addresses_day ON invited_addresses(day) WHERE refused = 0;

-- The notification centre (3.10 part 4). A row is something that happened to one
-- person: kind says what (see store/notifications.go for the registry), ref the
-- thing it is about (a space id), payload the facts as JSON (the web app writes
-- the sentence, in the person's language). id is the time in Unix milliseconds
-- as 12 hexadecimal digits and a sequence, so ids sort by time. read_at is NULL
-- while unread. Space-wide events (the problems of a space) are not rows: they
-- are read from the index when the list is asked for, and notification_seen
-- keeps, for each of them, what the person last read.
CREATE TABLE notifications (
  id        TEXT COLLATE "C" PRIMARY KEY,
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  kind      TEXT COLLATE "C" NOT NULL,
  ref       TEXT COLLATE "C" NOT NULL DEFAULT '',
  payload   TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  created   BIGINT NOT NULL,
  read_at   BIGINT,
  -- When to push it to the person's closed apps and browsers (internal/push); 0 once pushed, while the phones may
  -- still have to take it away; NULL never.
  push_at   BIGINT
);
CREATE INDEX notifications_user ON notifications(user_id, id DESC);
CREATE INDEX notifications_unread ON notifications(user_id) WHERE read_at IS NULL;
CREATE INDEX notifications_tenant ON notifications(tenant_id);
CREATE INDEX notifications_push ON notifications(push_at) WHERE push_at > 0;

-- Where a person can be pushed to (Core's docs/api.md, "Push"). One row per address: id is a hash of kind and
-- address, so that a second sign-in on the same device takes the row over. An app's row belongs to device_id and ends
-- with that sign-in (store.endAppDevices), a browser's to session_id.
CREATE TABLE push_targets (
  id              TEXT COLLATE "C" PRIMARY KEY,
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind            TEXT COLLATE "C" NOT NULL CHECK (kind IN ('apns', 'apns_sandbox', 'fcm', 'webpush')),
  address         TEXT COLLATE "C" NOT NULL,
  device_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
  session_id      TEXT COLLATE "C" REFERENCES sessions(id) ON DELETE CASCADE,
  -- The device's public key and secret, sealed with the server's key.
  keys            TEXT COLLATE "C" NOT NULL,
  -- What a phone reminds of itself (asOf and until of the contract; 0: nothing, and all).
  reminders_as_of BIGINT NOT NULL DEFAULT 0,
  reminders_until BIGINT NOT NULL DEFAULT 0,
  created         BIGINT NOT NULL
);
CREATE INDEX push_targets_user ON push_targets(user_id);
CREATE INDEX push_targets_device ON push_targets(device_id) WHERE device_id <> '';
CREATE INDEX push_targets_session ON push_targets(session_id) WHERE session_id IS NOT NULL;

CREATE TABLE notification_seen (
  user_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key     TEXT COLLATE "C" NOT NULL,
  sig     TEXT COLLATE "C" NOT NULL,
  seen    BIGINT NOT NULL,
  PRIMARY KEY (user_id, key)
);

-- Folder moves whose favourites have not been made to follow yet.
CREATE TABLE folder_moves (
  space_id  TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  from_path TEXT COLLATE "C" NOT NULL,
  to_path   TEXT COLLATE "C" NOT NULL,
  created   BIGINT NOT NULL,
  PRIMARY KEY (space_id, from_path, to_path)
);

-- API tokens (2.6). Only the SHA-256 of the secret is kept, with its first
-- characters. tenant_id is the tenant the token is bound to (3.7): the one it
-- acts in, whatever other tenants its owner is in; the same on oauth_grants. A token's spaces are not foreign keys: a deleted space stays
-- listed and does nothing. proof_method, proof_provider and proof_at record how the session that made the token (or gave the consent to the
-- grant) had proved itself to the bound tenant at that moment: the method ('sso', 'passkey', 'password', 'social'; '' for none, for the personal
-- home and for the command line), the id of the provider for 'sso' and when. The tenant's sign-in rules are judged against it at every request
-- (auth.Service.GrantGate), so a token made before a rule turned on is refused by it.
CREATE TABLE api_tokens (
  id        TEXT COLLATE "C" PRIMARY KEY,
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  proof_method   TEXT COLLATE "C" NOT NULL DEFAULT '',
  proof_provider TEXT COLLATE "C" NOT NULL DEFAULT '',
  proof_at       BIGINT NOT NULL DEFAULT 0,
  name      TEXT COLLATE "C" NOT NULL,
  prefix    TEXT COLLATE "C" NOT NULL,
  hash      TEXT COLLATE "C" NOT NULL,
  access    TEXT COLLATE "C" NOT NULL,
  created   BIGINT NOT NULL,
  expires   BIGINT NOT NULL DEFAULT 0,
  last_used BIGINT NOT NULL DEFAULT 0,
  revoked   BIGINT NOT NULL DEFAULT 0,
  -- Why the token ended and what that says of the offline copies made with it: 'keep', 'release' or 'remove', '' while it
  -- has not ended or has only expired. A later ending only raises the value.
  end_reason TEXT COLLATE "C" NOT NULL DEFAULT '',
  end_copies TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX api_tokens_hash ON api_tokens(hash);
CREATE INDEX api_tokens_user ON api_tokens(user_id, created);
CREATE INDEX api_tokens_created ON api_tokens(created, id);
-- The tokens that expire (and are not revoked), by when: the site's home lists
-- the ones about to, across tenants, so the time leads.
CREATE INDEX api_tokens_expiring ON api_tokens(expires, id) WHERE expires > 0 AND revoked = 0;

CREATE TABLE api_token_spaces (
  token_id TEXT COLLATE "C" NOT NULL REFERENCES api_tokens(id) ON DELETE CASCADE,
  space_id TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (token_id, space_id)
);

-- What the refusal of a token says after its row is gone: written in the transaction that deletes the row. It names nobody
-- once the account is gone. until is when the row may go (later while a removal is pending, or its person can be restored).
CREATE TABLE credential_ends (
  hash       TEXT COLLATE "C" PRIMARY KEY,
  credential TEXT COLLATE "C" NOT NULL,
  user_id    TEXT COLLATE "C" NOT NULL,
  tenant_id  TEXT COLLATE "C" NOT NULL,
  reason     TEXT COLLATE "C" NOT NULL,
  copies     TEXT COLLATE "C" NOT NULL,
  ended      BIGINT NOT NULL,
  until      BIGINT NOT NULL
);
CREATE INDEX credential_ends_user ON credential_ends(user_id, tenant_id);
CREATE INDEX credential_ends_until ON credential_ends(until);

-- One installed app that signed in, and the sign-in it holds: there is one for each, so both are one row, and the id is what
-- its tokens name. platform is desktop, ios or android; signed_in is when the person last signed in on it (what the longest
-- age counts from), last_seen its last refresh. proofs is as in sessions: what the sign-in proved, and what an organization no
-- longer counts. current_tenant is the organization its page last chose, for the page's next session. refresh_hash is the one live refresh token's, of the generation refresh_gen; refresh_prev the one's it took
-- the place of, which stays good until the live one is presented, since its answer may have been lost; tokens of a generation
-- below refresh_floor are of an earlier sign-in on the same device. An ended row is kept 90 days (400 when its copies are to
-- be removed) to tell the device why (end_reason) and what becomes of its copies (end_copies: keep, release or remove).
CREATE TABLE app_devices (
  id            TEXT COLLATE "C" PRIMARY KEY,
  user_id       TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  platform      TEXT COLLATE "C" NOT NULL,
  os            TEXT COLLATE "C" NOT NULL DEFAULT '',
  name          TEXT COLLATE "C" NOT NULL,
  app_version   TEXT COLLATE "C" NOT NULL DEFAULT '',
  created       BIGINT NOT NULL,
  signed_in     BIGINT NOT NULL,
  last_seen     BIGINT NOT NULL,
  -- The provider the person signed in through, '' for none (no foreign key: its deletion ends the sign-in).
  provider_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  proofs        TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  current_tenant TEXT COLLATE "C" NOT NULL DEFAULT '',
  refresh_hash  TEXT COLLATE "C" NOT NULL,
  refresh_gen   BIGINT NOT NULL DEFAULT 0,
  refresh_prev  TEXT COLLATE "C" NOT NULL DEFAULT '',
  refresh_floor BIGINT NOT NULL DEFAULT 0,
  ended         BIGINT NOT NULL DEFAULT 0,
  ended_by      TEXT COLLATE "C" NOT NULL DEFAULT '',
  end_reason    TEXT COLLATE "C" NOT NULL DEFAULT '',
  end_copies    TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX app_devices_user ON app_devices(user_id, ended, created);
CREATE INDEX app_devices_seen ON app_devices(last_seen) WHERE ended = 0;
CREATE INDEX app_devices_signed_in ON app_devices(signed_in) WHERE ended = 0;
CREATE INDEX app_devices_ended ON app_devices(ended) WHERE ended > 0;
CREATE INDEX app_devices_provider ON app_devices(provider_id) WHERE ended = 0 AND provider_id <> '';

-- The copies of spaces that devices keep to read without a network: one row for a person, a space and an installation of an
-- app (install, an id the app made). The space and its organization are no foreign keys: the row outlives both, and so tells
-- a device that a space is no longer shared from one the server does not know. credential_kind ('token' or 'app') and
-- credential are what the copy was last registered with. unsent is what the device last reported, seen when it was last
-- heard of (to the day). A removal an administrator asked for (removal_asked, removal_by) holds until it is allowed again;
-- removal_done is when the device said that the copy is gone. lost is 'membership' while the person is out of the
-- organization by an ending of their membership, which is the one reason that lets a device delete the copy at once.
CREATE TABLE offline_copies (
  user_id         TEXT COLLATE "C" NOT NULL,
  space_id        TEXT COLLATE "C" NOT NULL,
  install         TEXT COLLATE "C" NOT NULL,
  tenant_id       TEXT COLLATE "C" NOT NULL,
  personal        BIGINT NOT NULL DEFAULT 0,
  credential_kind TEXT COLLATE "C" NOT NULL,
  credential      TEXT COLLATE "C" NOT NULL,
  device_name     TEXT COLLATE "C" NOT NULL DEFAULT '',
  created         BIGINT NOT NULL,
  seen            BIGINT NOT NULL,
  last_fetch      BIGINT NOT NULL DEFAULT 0,
  unsent          BIGINT NOT NULL DEFAULT 0,
  unsent_at       BIGINT NOT NULL DEFAULT 0,
  removal_asked   BIGINT NOT NULL DEFAULT 0,
  removal_by      TEXT COLLATE "C" NOT NULL DEFAULT '',
  removal_done    BIGINT NOT NULL DEFAULT 0,
  lost            TEXT COLLATE "C" NOT NULL DEFAULT '',
  lost_at         BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, space_id, install)
);
CREATE INDEX offline_copies_credential ON offline_copies(credential_kind, credential);
CREATE INDEX offline_copies_tenant ON offline_copies(tenant_id, user_id);
CREATE INDEX offline_copies_space ON offline_copies(space_id);
CREATE INDEX offline_copies_seen ON offline_copies(seen);

-- The authorization server for MCP clients (2.6): the signing key, the clients
-- that registered themselves, and the grants (one approval of one client by
-- one person, with the hash of its refresh token and of the few replaced ones).
CREATE TABLE oauth_keys (
  id      TEXT COLLATE "C" PRIMARY KEY,
  sealed  TEXT COLLATE "C" NOT NULL,
  created BIGINT NOT NULL
);

CREATE TABLE oauth_clients (
  id            TEXT COLLATE "C" PRIMARY KEY,
  name          TEXT COLLATE "C" NOT NULL,
  redirect_uris TEXT COLLATE "C" NOT NULL,
  fingerprint   TEXT COLLATE "C" NOT NULL,
  created       BIGINT NOT NULL,
  last_used     BIGINT NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX oauth_clients_fingerprint ON oauth_clients(fingerprint);
CREATE INDEX oauth_clients_created ON oauth_clients(created);

CREATE TABLE oauth_grants (
  id           TEXT COLLATE "C" PRIMARY KEY,
  user_id      TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tenant_id    TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  proof_method   TEXT COLLATE "C" NOT NULL DEFAULT '',
  proof_provider TEXT COLLATE "C" NOT NULL DEFAULT '',
  proof_at       BIGINT NOT NULL DEFAULT 0,
  client_id    TEXT COLLATE "C" NOT NULL,
  client_name  TEXT COLLATE "C" NOT NULL,
  access       TEXT COLLATE "C" NOT NULL,
  resource     TEXT COLLATE "C" NOT NULL,
  created      BIGINT NOT NULL,
  last_used    BIGINT NOT NULL,
  refresh_hash TEXT COLLATE "C" NOT NULL,
  -- refresh_gen counts the refreshes: the live token is of this generation, and
  -- a token of an earlier one (its generation is signed) is a replaced token.
  refresh_gen  BIGINT NOT NULL DEFAULT 0,
  -- app is which app the grant is of, as worked out when it was approved: a
  -- host, or @local for one that runs on its person's own device; '' when that
  -- is not known. thirdParty.apps is judged by it.
  app          TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- pending_until is 0 for a grant that is in use. Approval stores the grant
  -- with the time its authorization code expires here: it is in no list and no
  -- count, every ending and narrowing acts on it, and only the redeeming of the
  -- code, before that time, sets 0. One never redeemed is swept.
  pending_until BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX oauth_grants_app ON oauth_grants(app, id);
CREATE INDEX oauth_grants_user ON oauth_grants(user_id, created);
CREATE INDEX oauth_grants_created ON oauth_grants(created, id);
CREATE INDEX oauth_grants_client ON oauth_grants(client_id);
CREATE INDEX oauth_grants_used ON oauth_grants(last_used);

CREATE TABLE oauth_grant_spaces (
  grant_id TEXT COLLATE "C" NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  space_id TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (grant_id, space_id)
);


-- credential is the JSON of the WebAuthn credential; rp_id is the host the
-- passkey was made for.
CREATE TABLE passkeys (
  id            TEXT COLLATE "C" PRIMARY KEY,
  user_id       TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  credential_id TEXT COLLATE "C" NOT NULL UNIQUE,
  credential    TEXT COLLATE "C" NOT NULL,
  name          TEXT COLLATE "C" NOT NULL,
  rp_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
  synced        BIGINT NOT NULL DEFAULT 0,
  created       BIGINT NOT NULL,
  last_used     BIGINT NOT NULL DEFAULT 0,
  -- 1: added while the account had a passkey, by a session in which none was
  -- presented. Such a passkey presents nothing to a session that has not
  -- presented another (3.7, decision 4).
  unpresented   BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX passkeys_user ON passkeys(user_id);

-- The audit log. tenant_id is a plain column, not a foreign key: the record of
-- what happened in a tenant outlives the tenant. id is 12 hexadecimal digits of
-- the time in Unix milliseconds and a sequence number, so the ids sort by time:
-- the trim deletes a range of ids, and no index of `at` is needed.
CREATE TABLE audit_log (
  id        TEXT COLLATE "C" PRIMARY KEY,
  tenant_id TEXT COLLATE "C" NOT NULL DEFAULT '0000000000',
  at        BIGINT NOT NULL,
  kind      TEXT COLLATE "C" NOT NULL,
  actor     TEXT COLLATE "C" NOT NULL DEFAULT '',
  user_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  username  TEXT COLLATE "C" NOT NULL DEFAULT '',
  ip        TEXT COLLATE "C" NOT NULL DEFAULT '',
  detail    TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  -- Written from the registry of kinds (internal/auditlog) when the row is
  -- inserted, not worked out when it is read: a kind that moves to another
  -- category keeps its old rows' category, and the filter and the trim use the
  -- index. capacity is reserved for acting as a tenant's administrator ('',
  -- site_admin or tenant_admin).
  category  TEXT COLLATE "C" NOT NULL DEFAULT 'admin',
  capacity  TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- 1 for a sensitive action (auditlog.IsSensitive), decided at insert like the
  -- category: the administration's home reads the newest of them from a partial
  -- index.
  sensitive BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX audit_log_kind ON audit_log(kind, id);
CREATE INDEX audit_log_user ON audit_log(user_id, id);
CREATE INDEX audit_log_tenant ON audit_log(tenant_id, id);
-- A tenant's log filtered by kind (a tenant administrator's view).
CREATE INDEX audit_log_tenant_kind ON audit_log(tenant_id, kind, id);
-- A tenant's log filtered by category, and the site's log or the trim of the
-- optional categories' rows by category.
CREATE INDEX audit_log_tenant_cat ON audit_log(tenant_id, category, id);
CREATE INDEX audit_log_cat ON audit_log(category, id);
-- Only the rows written in a capacity: the filter by capacity reads them alone.
CREATE INDEX audit_log_capacity ON audit_log(capacity, id) WHERE capacity <> '';
CREATE INDEX audit_log_tenant_capacity ON audit_log(tenant_id, capacity, id) WHERE capacity <> '';
-- The sensitive actions only: the home's list and the filter sensitive=1.
CREATE INDEX audit_log_sensitive ON audit_log(id) WHERE sensitive = 1;
-- The tenant's has another predicate (sensitive > 0) so that only a query that asks for it is planned on it.
CREATE INDEX audit_log_tenant_sensitive ON audit_log(tenant_id, id) WHERE sensitive > 0;
-- A filter on the actor pages by id; the daily sweep of tombstones asks whether
-- the audit log still names a person.
CREATE INDEX audit_log_actor ON audit_log(actor, id);

-- Groups (3.2): a set of people that can be a member of a shared space with a
-- role. source is 'local' or 'synced'; name_key is the folded name, unique
-- within a tenant. A synced membership says where it came from (provider and
-- claim value; both '' for a local group).
CREATE TABLE groups (
  id          TEXT COLLATE "C" PRIMARY KEY,
  tenant_id   TEXT COLLATE "C" NOT NULL DEFAULT '0000000000' REFERENCES tenants(id),
  name        TEXT COLLATE "C" NOT NULL,
  name_key    TEXT COLLATE "C" NOT NULL,
  description TEXT COLLATE "C" NOT NULL DEFAULT '',
  source      TEXT COLLATE "C" NOT NULL,
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL,
  UNIQUE (tenant_id, name_key)
);

CREATE TABLE group_members (
  group_id TEXT COLLATE "C" NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  user_id  TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  provider TEXT COLLATE "C" NOT NULL DEFAULT '',
  value    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created  BIGINT NOT NULL,
  -- 1: the person administers the group (key group.members.manage on it). A person with
  -- several rows in a group (a synced one: one a claim value) is one if any row says so.
  admin    BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (group_id, user_id, provider, value)
);
CREATE INDEX group_members_user ON group_members(user_id);
CREATE INDEX group_members_admin ON group_members(group_id, user_id) WHERE admin = 1;
CREATE INDEX group_members_admin_user ON group_members(user_id) WHERE admin = 1;

CREATE TABLE space_groups (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  group_id TEXT COLLATE "C" NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  role     TEXT COLLATE "C" NOT NULL,
  created  BIGINT NOT NULL,
  PRIMARY KEY (space_id, group_id)
);
CREATE INDEX space_groups_group ON space_groups(group_id);
CREATE INDEX space_groups_role ON space_groups(role) WHERE role NOT IN ('owner', 'editor', 'viewer');

-- Custom roles (docs/design/custom-roles.md). The built-in roles are code
-- (internal/authz), not rows. scope is 'site', 'tenant' or 'space'; tenant_id
-- is '' for a role of the site. keys is a JSON list of key names. name_key is
-- the name folded (FoldName), unique in its tenant without regard to case. A
-- tenant's roles go with it (DeleteTenant).
CREATE TABLE roles (
  id          TEXT COLLATE "C" PRIMARY KEY,
  tenant_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  scope       TEXT COLLATE "C" NOT NULL CHECK (scope IN ('site', 'tenant', 'space')),
  name        TEXT COLLATE "C" NOT NULL,
  name_key    TEXT COLLATE "C" NOT NULL,
  description TEXT COLLATE "C" NOT NULL DEFAULT '',
  keys        TEXT COLLATE "C" NOT NULL DEFAULT '[]',
  -- ceiling (3.7, reserved) is the most a holder has of a space's permissions:
  -- '' for none set, or 'read' or 'write'.
  ceiling     TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (ceiling IN ('', 'read', 'write')),
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL,
  UNIQUE (tenant_id, name_key)
);

-- A role held by a person or a group: across the site (tenant_id '') or in one
-- tenant. A space role is held through the space's members (space_members.role
-- and space_groups.role hold its id), not through a grant. The subject is not a foreign key (it is either table's): a group's grants go
-- with the group (DeleteGroup), a person's stay with their tombstone. The
-- session cache reads a person's grants by the index on the subject, and only
-- while some role exists (Store.CustomRoles).
CREATE TABLE role_grants (
  role_id      TEXT COLLATE "C" NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
  subject_kind TEXT COLLATE "C" NOT NULL CHECK (subject_kind IN ('user', 'group')),
  subject_id   TEXT COLLATE "C" NOT NULL,
  tenant_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created      BIGINT NOT NULL,
  PRIMARY KEY (role_id, subject_kind, subject_id, tenant_id)
);
CREATE INDEX role_grants_subject ON role_grants(subject_kind, subject_id);

-- A registration waiting for its link to be followed. The password is already
-- hashed; only the SHA-256 of the token is stored. It holds no username: one is
-- made with the account.
CREATE TABLE registrations (
  id            TEXT COLLATE "C" PRIMARY KEY,
  tenant_id     TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  name          TEXT COLLATE "C" NOT NULL,
  email         TEXT COLLATE "C" NOT NULL,
  password_hash TEXT COLLATE "C" NOT NULL,
  token_hash    TEXT COLLATE "C" NOT NULL UNIQUE,
  terms         TEXT COLLATE "C" NOT NULL DEFAULT '',
  created       BIGINT NOT NULL,
  expires       BIGINT NOT NULL,
  -- A registration that makes an organisation (docs/design/3-6-c.md, 2) names
  -- it; org_slug <> '' marks it, and holds the slug (unique) until the row ends.
  -- Its tenant_id is the default tenant, which keeps the foreign key.
  org_name      TEXT COLLATE "C" NOT NULL DEFAULT '',
  org_slug      TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- A registration that joins its tenant by the domain of its address (3.6
  -- d5) names that domain (its key); '' for one that joins by the tenant's
  -- open registration. Its link checks the domain's join mode again.
  join_domain   TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX registrations_org_slug ON registrations(org_slug) WHERE org_slug <> '';
CREATE INDEX registrations_tenant ON registrations(tenant_id, expires);

-- Links that confirm an address ('verify'), reset a password ('reset') or set the
-- first password of an account an administrator made ('welcome', and
-- 'welcome_mail' when it was mailed): only the SHA-256 of the token is stored.
CREATE TABLE email_tokens (
  hash    TEXT COLLATE "C" PRIMARY KEY,
  kind    TEXT COLLATE "C" NOT NULL,
  user_id TEXT COLLATE "C" NOT NULL,
  email   TEXT COLLATE "C" NOT NULL,
  created BIGINT NOT NULL,
  expires BIGINT NOT NULL,
  used    BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX email_tokens_user ON email_tokens(user_id, kind);
CREATE INDEX email_tokens_expires ON email_tokens(expires);

-- One row per person and tenant ('user': what the person's spaces in that tenant
-- use; every person has one in the default tenant, and one for each membership)
-- and one per tenant ('tenant'): what they use, so that reading anyone's usage
-- in a tenant is one row. Kept in step by the statements that change
-- a space, a member or a measurement, and recounted once a day. 'over' lists the
-- quotas the row is over, 'measured' is when a measurement last changed it.
-- held_bytes and the counts of spaces are what the storage lists show; a
-- tenant's row holds the sums over its people and spaces. connected, dormant,
-- created and last_active are the person's own and copied to each of their rows,
-- so that a list of people is one index.
CREATE TABLE usage (
  kind            TEXT COLLATE "C" NOT NULL,
  id              TEXT COLLATE "C" NOT NULL,
  tenant_id       TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  spaces          BIGINT NOT NULL DEFAULT 0,
  bytes           BIGINT NOT NULL DEFAULT 0,
  -- The attachments' part of bytes.
  assets          BIGINT NOT NULL DEFAULT 0,
  pages           BIGINT NOT NULL DEFAULT 0,
  people          BIGINT NOT NULL DEFAULT 0,
  -- The default tenant's row only: the live accounts that have an active
  -- membership of an organisation (and, of those, the dormant ones). people and
  -- dormant there are the personal home's own (the accounts in no organisation,
  -- what its quota.people caps); the whole site is the two together.
  org_people      BIGINT NOT NULL DEFAULT 0,
  org_dormant     BIGINT NOT NULL DEFAULT 0,
  over            TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The quotas the row is at 80 % of or more and not over: set beside over by
  -- the quota service, and listed by the home with the rows that are over.
  near            TEXT COLLATE "C" NOT NULL DEFAULT '',
  measured        BIGINT NOT NULL DEFAULT 0,
  held_bytes      BIGINT NOT NULL DEFAULT 0,
  remote_spaces   BIGINT NOT NULL DEFAULT 0,
  partial_spaces  BIGINT NOT NULL DEFAULT 0,
  evicted_spaces  BIGINT NOT NULL DEFAULT 0,
  archived_spaces BIGINT NOT NULL DEFAULT 0,
  pinned_spaces   BIGINT NOT NULL DEFAULT 0,
  connected       BIGINT NOT NULL DEFAULT 0,
  dormant         BIGINT NOT NULL DEFAULT 0,
  created         BIGINT NOT NULL DEFAULT 0,
  last_active     BIGINT NOT NULL DEFAULT 0,
  -- A person's row only: the start of the UTC day (ms) the person was last
  -- counted active in this tenant (tenant_usage_daily's activePeople), so that
  -- each is counted once a day whatever the number of processes (NoteActive).
  active_day      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (kind, id, tenant_id)
);
-- The lists of people: one index for each sort, within a tenant and across all
-- of them (a site administrator's). They hold the people's rows only (kind
-- 'user'): the tenants' rows are read by their key. The indexes across all
-- tenants keep kind in front, which SQLite's planner needs to take them for the
-- ORDER BY: without an equality on a leading column it costs the partial index
-- as a scan and prefers the primary key and a sort.
CREATE INDEX usage_rank ON usage(tenant_id, bytes DESC, id) WHERE kind = 'user';
CREATE INDEX usage_rank_all ON usage(kind, bytes DESC, id) WHERE kind = 'user';
CREATE INDEX usage_held ON usage(tenant_id, held_bytes DESC, id) WHERE kind = 'user';
CREATE INDEX usage_held_all ON usage(kind, held_bytes DESC, id) WHERE kind = 'user';
CREATE INDEX usage_active ON usage(tenant_id, last_active, id) WHERE kind = 'user';
CREATE INDEX usage_active_all ON usage(kind, last_active, id) WHERE kind = 'user';
CREATE INDEX usage_created ON usage(tenant_id, created, id) WHERE kind = 'user';
CREATE INDEX usage_created_all ON usage(kind, created, id) WHERE kind = 'user';
CREATE INDEX usage_dormant ON usage(tenant_id, dormant, created, id) WHERE kind = 'user';
CREATE INDEX usage_dormant_all ON usage(kind, dormant, created, id) WHERE kind = 'user';
CREATE INDEX usage_nspaces ON usage(tenant_id, spaces DESC, id) WHERE kind = 'user';
CREATE INDEX usage_nspaces_all ON usage(kind, spaces DESC, id) WHERE kind = 'user';
-- The people over a limit or near one are few: the home's list, within a tenant
-- and across all of them (kind in front, as for the other indexes across all).
CREATE INDEX usage_marks ON usage(tenant_id, id) WHERE kind = 'user' AND (over <> '' OR near <> '');
CREATE INDEX usage_marks_all ON usage(kind, id, tenant_id) WHERE kind = 'user' AND (over <> '' OR near <> '');
-- The tenants over one of their totals (the site's home).
CREATE INDEX usage_tenant_over ON usage(id, over) WHERE kind = 'tenant' AND over <> '';

-- Every outside system a person can sign in with or connect repositories to
-- (consolidation 5). owner is 'site' or the id of the tenant that owns the row
-- (org SSO); slug is the URL name, unique on the whole server (it is in the
-- callback addresses registered at each identity provider); for a site row the
-- id is the slug, for a tenant's row a generated id. class is a sign-in row's
-- 'social' or 'sso', chosen when it is made and never written again ('' for a
-- row that only holds repositories); template is the preset a site social row
-- was made from (google, microsoft, apple, gitlab-com; '' for none), fixed too,
-- and the trust rules of its addresses are the template's. kind 'oauth2' (a
-- plain OAuth 2.0 provider) is reserved. signin and repos say what the row
-- may be used for. issuer is what an administrator typed (an OIDC iss, a SAML
-- entity id) and only for display and discovery: no account is ever found by
-- it, only by the row's own id (linked_accounts). config is JSON with nothing
-- secret in it, secret_enc the sealed client secret (or SAML signing key),
-- cache the discovery document or the identity provider's metadata. jit_tenant
-- is where its new accounts land; trust_email_optin is a site-owned
-- custom OIDC or SAML provider's "its address is verified" switch; groups_version
-- is bumped by every change of the row. The GitLab and Gitea rows (repos = 1)
-- keep their state in status_ok and status_checked.
CREATE TABLE providers (
  id                TEXT COLLATE "C" PRIMARY KEY,
  owner             TEXT COLLATE "C" NOT NULL DEFAULT 'site',
  slug              TEXT COLLATE "C" NOT NULL,
  kind              TEXT COLLATE "C" NOT NULL CHECK (kind IN ('oidc', 'oauth2', 'saml', 'github', 'gitlab', 'gitea')),
  class             TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (class IN ('', 'social', 'sso')),
  template          TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (template IN ('', 'google', 'microsoft', 'apple', 'gitlab-com')),
  name              TEXT COLLATE "C" NOT NULL,
  icon              TEXT COLLATE "C" NOT NULL DEFAULT '',
  signin            BIGINT NOT NULL DEFAULT 0,
  repos             BIGINT NOT NULL DEFAULT 0,
  enabled           BIGINT NOT NULL DEFAULT 0,
  position          BIGINT NOT NULL DEFAULT 0,
  issuer            TEXT COLLATE "C" NOT NULL DEFAULT '',
  host              TEXT COLLATE "C" NOT NULL DEFAULT '',
  scheme            TEXT COLLATE "C" NOT NULL DEFAULT 'https',
  client_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
  secret_enc        TEXT COLLATE "C" NOT NULL DEFAULT '',
  config            TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  jit_tenant        TEXT COLLATE "C" NOT NULL DEFAULT '',
  trust_email_optin BIGINT NOT NULL DEFAULT 0,
  cache             TEXT COLLATE "C" NOT NULL DEFAULT '',
  status_ok         BIGINT NOT NULL DEFAULT 0,
  status_checked    BIGINT NOT NULL DEFAULT 0,
  status_message    TEXT COLLATE "C" NOT NULL DEFAULT '',
  platform_version  TEXT COLLATE "C" NOT NULL DEFAULT '',
  groups_version    BIGINT NOT NULL DEFAULT 0,
  updated_by        TEXT COLLATE "C" NOT NULL DEFAULT '',
  created           BIGINT NOT NULL,
  updated           BIGINT NOT NULL,
  CHECK (signin = 0 OR class <> ''),
  CHECK (template = '' OR (kind = 'oidc' AND class = 'social' AND owner = 'site'))
);
CREATE UNIQUE INDEX providers_slug ON providers(slug);
CREATE UNIQUE INDEX providers_owner_host ON providers(owner, kind, host) WHERE host <> '';

-- What a session made through a SAML provider needs for single logout (5.10):
-- the NameID (with the format and qualifiers the assertion gave it, which a
-- LogoutRequest to the identity provider repeats) and the SessionIndex of the
-- sign-in. One row per such session; it goes with the session (or the
-- provider). An identity provider's LogoutRequest finds sessions by
-- (provider_id, name_id), and by session_index when it names one.
CREATE TABLE saml_sessions (
  session_id        TEXT COLLATE "C" PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  provider_id       TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  name_id           TEXT COLLATE "C" NOT NULL,
  name_format       TEXT COLLATE "C" NOT NULL DEFAULT '',
  name_qualifier    TEXT COLLATE "C" NOT NULL DEFAULT '',
  sp_name_qualifier TEXT COLLATE "C" NOT NULL DEFAULT '',
  session_index     TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX saml_sessions_name ON saml_sessions(provider_id, name_id);

-- What a device proved through a SAML provider keeps of it, as saml_sessions does for a session: a logout that the
-- identity provider asks for finds the device by it. tenant_id is whose proof it is (see sessions.proofs): the default
-- tenant's is the sign-in, with which the device ends; an organization's is taken from the device. It goes when the
-- sign-in of the device ends.
CREATE TABLE app_device_saml (
  device_id     TEXT COLLATE "C" NOT NULL REFERENCES app_devices(id) ON DELETE CASCADE,
  tenant_id     TEXT COLLATE "C" NOT NULL,
  provider_id   TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  name_id       TEXT COLLATE "C" NOT NULL,
  session_index TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (device_id, tenant_id)
);
CREATE INDEX app_device_saml_name ON app_device_saml(provider_id, name_id);

-- A person's account at a provider: one per (provider, person), and one person
-- per (provider, subject). subject is the OIDC sub, the SAML NameID, or the
-- numeric id on GitHub, GitLab or Gitea. An account is found by the provider's
-- own id and the subject, never by an issuer string. The token columns are for
-- repository links (GitHub, GitLab, Gitea; sealed, bound to the provider and the
-- person); a sign-in link has none, but for one to Apple: its refresh_enc keeps
-- Apple's refresh tokens, sealed and bound to the provider, which are only ever
-- given back (jobs of the kind apple.revoke) and never renewed (renew_at 0, so
-- a sign-in that replaces them touches no index).
-- version counts replacements of the tokens.
-- state is ok, or expired: the tokens are gone and the person must authorise
-- again. renew_at is when the one renewal loop next renews the refresh token (0:
-- never); the partial index serves "the next one due" and "all due now".
-- renewing_until is the lease of the one process asking the host for a new pair
-- (0: none): a refresh token used twice is dead at some hosts, so a renewal
-- claims the row first, and a lease left by a process that died ends by itself.
CREATE TABLE linked_accounts (
  id              TEXT COLLATE "C" PRIMARY KEY,
  provider_id     TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  subject         TEXT COLLATE "C" NOT NULL,
  login           TEXT COLLATE "C" NOT NULL DEFAULT '',
  email           TEXT COLLATE "C" NOT NULL DEFAULT '',
  email_trusted   BIGINT NOT NULL DEFAULT 0,
  signin          BIGINT NOT NULL DEFAULT 0,
  access_enc      TEXT COLLATE "C" NOT NULL DEFAULT '',
  refresh_enc     TEXT COLLATE "C" NOT NULL DEFAULT '',
  access_expires  BIGINT NOT NULL DEFAULT 0,
  refresh_expires BIGINT NOT NULL DEFAULT 0,
  scopes          TEXT COLLATE "C" NOT NULL DEFAULT '',
  renew_at        BIGINT NOT NULL DEFAULT 0,
  renewing_until  BIGINT NOT NULL DEFAULT 0,
  state           TEXT COLLATE "C" NOT NULL DEFAULT 'ok',
  version         BIGINT NOT NULL DEFAULT 1,
  is_admin        BIGINT NOT NULL DEFAULT 0,
  label           TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- 1: an organization's own single sign-on made this link by its domain rule
  -- (the identity's address is verified, on the organization's verified domain,
  -- and a verified address of the account: 3.7), not the person. A sign-in
  -- through it gives a session for that organization only, until the person,
  -- signed in as themself, links the identity.
  scoped          BIGINT NOT NULL DEFAULT 0,
  -- When the link became a way to sign in to the whole account, which may be long
  -- after it was made (for repositories, or scoped); 0: it is none.
  signin_since    BIGINT NOT NULL DEFAULT 0,
  created         BIGINT NOT NULL,
  last_used       BIGINT NOT NULL DEFAULT 0,
  updated         BIGINT NOT NULL,
  UNIQUE (provider_id, subject),
  UNIQUE (provider_id, user_id)
);
CREATE INDEX linked_accounts_user ON linked_accounts(user_id);
CREATE INDEX linked_accounts_renew ON linked_accounts(renew_at) WHERE renew_at > 0;

-- The installations of an App-kind provider (GitHub), each connected to its
-- one owner on this server: a person (owner_user: their own GitHub account) or
-- a tenant (owner_tenant: a GitHub organisation), never both and never two.
-- An owner claims an installation on the App's setup callback, after GitHub
-- showed with the claimer's own token that they reach it. A person's spaces
-- sync only through their own installation, a tenant's only through its own.
-- account_id is GitHub's immutable id of the account; claimed_by who claimed it.
CREATE TABLE provider_installations (
  provider_id  TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  id           BIGINT NOT NULL,
  account      TEXT COLLATE "C" NOT NULL,
  account_id   BIGINT NOT NULL DEFAULT 0,
  account_type TEXT COLLATE "C" NOT NULL DEFAULT 'Organization',
  owner_user   TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE,
  owner_tenant TEXT COLLATE "C" REFERENCES tenants(id) ON DELETE CASCADE,
  claimed_by   TEXT COLLATE "C" NOT NULL DEFAULT '',
  created      BIGINT NOT NULL,
  updated      BIGINT NOT NULL,
  PRIMARY KEY (provider_id, id),
  CHECK ((owner_user IS NULL AND owner_tenant IS NOT NULL) OR (owner_user IS NOT NULL AND owner_tenant IS NULL))
);
CREATE INDEX provider_installations_user ON provider_installations(owner_user) WHERE owner_user IS NOT NULL;
CREATE INDEX provider_installations_tenant ON provider_installations(owner_tenant) WHERE owner_tenant IS NOT NULL;

-- Who installed each installation of the GitHub App, as GitHub's signed
-- installation webhook (action created) said: sender_id is the GitHub user who
-- installed it (on an organisation, an owner: only they install, or approve a
-- member's request). An organisation's installation is claimed only by that
-- user. Written again, the same, when GitHub redelivers; deleted with the
-- installation (action deleted).
CREATE TABLE github_installers (
  provider_id     TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  installation_id BIGINT NOT NULL,
  account_id      BIGINT NOT NULL,
  account         TEXT COLLATE "C" NOT NULL,
  account_type    TEXT COLLATE "C" NOT NULL,
  sender_id       BIGINT NOT NULL,
  sender          TEXT COLLATE "C" NOT NULL,
  created         BIGINT NOT NULL,
  PRIMARY KEY (provider_id, installation_id)
);

-- An organisation's claim of an installation made on the setup callback before
-- GitHub's webhook said who installed it: the webhook completes it when its
-- sender is the claimer's GitHub user (claimer_gh). state is '' while it
-- waits, 'claiming' while one request completes it, else the code it failed
-- with (shown until it expires). One per installation and claimer.
CREATE TABLE github_pending_claims (
  provider_id     TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  installation_id BIGINT NOT NULL,
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  owner_user      TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE,
  owner_tenant    TEXT COLLATE "C" REFERENCES tenants(id) ON DELETE CASCADE,
  claimer_gh      BIGINT NOT NULL,
  account_id      BIGINT NOT NULL,
  account         TEXT COLLATE "C" NOT NULL,
  account_type    TEXT COLLATE "C" NOT NULL,
  state           TEXT COLLATE "C" NOT NULL DEFAULT '',
  created         BIGINT NOT NULL,
  expires         BIGINT NOT NULL,
  PRIMARY KEY (provider_id, installation_id, user_id),
  CHECK ((owner_user IS NULL AND owner_tenant IS NOT NULL) OR (owner_user IS NOT NULL AND owner_tenant IS NULL))
);
CREATE INDEX github_pending_claims_tenant ON github_pending_claims(owner_tenant) WHERE owner_tenant IS NOT NULL;
CREATE INDEX github_pending_claims_user ON github_pending_claims(owner_user) WHERE owner_user IS NOT NULL;
CREATE INDEX github_pending_claims_expires ON github_pending_claims(expires);

-- A site SSO provider offered to a list of tenants (3.6 d3): with
-- config.offer = 'list' only the people of these tenants sign in through it;
-- otherwise it is offered to all and has no rows here. GitHub installations
-- are never shared; each has its own owner (provider_installations).
CREATE TABLE provider_shares (
  provider_id     TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  tenant_id       TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  PRIMARY KEY (provider_id, tenant_id)
);
CREATE INDEX provider_shares_tenant ON provider_shares(tenant_id);

-- Where the spaces of an owner ('site' or a tenant id) get repositories made
-- automatically (3.6: a tenant's own storage target).
--   app:        for a GitHub target, whose App made the installation: 'site'
--               (the tenant's own installation of the site's App), 'tenant'
--               (the tenant's own App; reserved, not built); '' for the others.
--   prefix:     put before a space's slug in the name of its repository.
--   state:      'checking' (a check is under way or has not run), 'ok' or
--               'broken'; state_error is what the last failed check said and
--               checked_at when it last ran (0: never).
--   in_use:     1 for the target new spaces go to (a tenant has one), 0 for an
--               old one kept only for the spaces still on it.
--   updated_by: the person who last changed it ('' for the system).
-- The tenants a site-owned target is shared with are in storage_target_shares.
-- There is no foreign key on owner: DeleteTenant deletes a tenant's targets.
CREATE TABLE storage_targets (
  id              TEXT COLLATE "C" PRIMARY KEY,
  owner           TEXT COLLATE "C" NOT NULL,
  provider_id     TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  installation_id BIGINT NOT NULL DEFAULT 0,
  namespace       TEXT COLLATE "C" NOT NULL,
  namespace_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  app             TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (app IN ('', 'site', 'tenant')),
  prefix          TEXT COLLATE "C" NOT NULL DEFAULT '',
  state           TEXT COLLATE "C" NOT NULL DEFAULT 'checking' CHECK (state IN ('checking', 'ok', 'broken')),
  state_error     TEXT COLLATE "C" NOT NULL DEFAULT '',
  checked_at      BIGINT NOT NULL DEFAULT 0,
  in_use          BIGINT NOT NULL DEFAULT 1 CHECK (in_use IN (0, 1)),
  updated_by      TEXT COLLATE "C" NOT NULL DEFAULT '',
  created         BIGINT NOT NULL,
  updated         BIGINT NOT NULL
);
CREATE INDEX storage_targets_owner ON storage_targets(owner);
-- An owner (a tenant, or the site) has one target in use; the old ones are kept
-- while spaces are on them.
CREATE UNIQUE INDEX storage_targets_in_use ON storage_targets(owner) WHERE in_use <> 0;

-- The repositories made at a target: each is written as soon as the platform
-- made it ('made'), flipped to 'used' in the transaction that records its space,
-- and to 'released' when the space is purged (the repository itself is kept). One
-- that a failed creation could not delete, or that a request left without
-- finishing, is 'left': listed, and used again by the person who made it
-- (made_by) in the same tenant for a space of the same name (space_name), unless
-- no later try can want it (by_hand): that one is for a person to delete at
-- GitHub, and its row goes once it is gone (looked at last at checked_at). At a
-- target of the site, whose organisation the server manages, a purge deletes the
-- space's repositories at GitHub; a space that moved out of the site leaves them
-- 'behind' (behind_at is when), to be deleted after recycle.days. One the server
-- should delete and could not is 'waiting' (since behind_at; why is purged or
-- moved_out): emptied_at is when its content was taken away, reason why it was
-- not, try_at when it is looked at next, after tries failures in a row.
CREATE TABLE storage_target_repos (
  target_id TEXT COLLATE "C" NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
  repo_id   BIGINT NOT NULL,
  full_name TEXT COLLATE "C" NOT NULL,
  role      TEXT COLLATE "C" NOT NULL CHECK (role IN ('content', 'assets')),
  space_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  state     TEXT COLLATE "C" NOT NULL CHECK (state IN ('made', 'used', 'released', 'left', 'behind', 'waiting')),
  created   BIGINT NOT NULL,
  behind_at BIGINT NOT NULL DEFAULT 0,
  made_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  tenant_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  space_name TEXT COLLATE "C" NOT NULL DEFAULT '',
  by_hand    BIGINT NOT NULL DEFAULT 0 CHECK (by_hand IN (0, 1)),
  checked_at BIGINT NOT NULL DEFAULT 0,
  why        TEXT COLLATE "C" NOT NULL DEFAULT '',
  reason     TEXT COLLATE "C" NOT NULL DEFAULT '',
  emptied_at BIGINT NOT NULL DEFAULT 0,
  try_at     BIGINT NOT NULL DEFAULT 0,
  tries      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (target_id, repo_id)
);
CREATE INDEX storage_target_repos_space ON storage_target_repos(space_id) WHERE space_id <> '';
CREATE INDEX storage_target_repos_made ON storage_target_repos(created) WHERE state = 'made';
CREATE INDEX storage_target_repos_behind ON storage_target_repos(behind_at) WHERE state = 'behind';
CREATE INDEX storage_target_repos_waiting ON storage_target_repos(try_at) WHERE state = 'waiting';

-- A target of the site offered to a tenant (as provider_shares does for sign-in).
CREATE TABLE storage_target_shares (
  target_id TEXT COLLATE "C" NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  PRIMARY KEY (target_id, tenant_id)
);
CREATE INDEX storage_target_shares_tenant ON storage_target_shares(tenant_id);

-- What a tenant keeps of its own integrations that is not a secret: kind
-- 'smtp', 'captcha', 'daily', 'github', 'gitlab' or 'gitea', and id told apart
-- among several of a kind ('' for the kinds a tenant has one of). config is
-- JSON, owned by the code of the kind. The secrets of an integration are in
-- secrets (scope 'tenant'). The per-tenant counterpart of site_records.
CREATE TABLE tenant_integrations (
  tenant_id  TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  kind       TEXT COLLATE "C" NOT NULL CHECK (kind <> ''),
  id         TEXT COLLATE "C" NOT NULL DEFAULT '',
  config     TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  updated_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  updated    BIGINT NOT NULL,
  PRIMARY KEY (tenant_id, kind, id)
);

-- What a tenant used, a row per day and key (docs/api.md, "Storage of this
-- section"): the usage export's rows. day is the UTC date, 'YYYY-MM-DD'. The
-- counters (apiRequests, mcpRequests, mail, outgoing) are added to as they
-- happen; the totals (people, spaces, bytes, pinnedBytes) are set by the daily
-- recount. The keys are store.UsageKey*.
CREATE TABLE tenant_usage_daily (
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  day       TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  key       TEXT COLLATE "C" NOT NULL,
  value     BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, day, key)
);

-- What the whole server used each day, as tenant_usage_daily is for a tenant:
-- the sum of the tenants' counters (added in the transaction that adds theirs),
-- the totals the recount sets, and the number of accounts that were active
-- (SiteKey*). The home's site charts are one range of the primary key.
CREATE TABLE site_usage_daily (
  day   TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  key   TEXT COLLATE "C" NOT NULL,
  value BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (day, key)
);

-- An identity provider's group claim value mapped to a PetalBook group.
CREATE TABLE group_mappings (
  provider_id TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  value       TEXT COLLATE "C" NOT NULL,
  group_id    TEXT COLLATE "C" NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  PRIMARY KEY (provider_id, value, group_id)
);

-- A reminder that a failed attempt to make a space with a new repository left
-- an empty one on a provider. repo_id is the platform's own id of it, as text.
-- Deleting a person deletes their reminders (the foreign key's cascade).
CREATE TABLE repo_leftovers (
  provider_id TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  repo_id     TEXT COLLATE "C" NOT NULL,
  full_name   TEXT COLLATE "C" NOT NULL,
  html_url    TEXT COLLATE "C" NOT NULL,
  space_name  TEXT COLLATE "C" NOT NULL DEFAULT '',
  created     BIGINT NOT NULL,
  PRIMARY KEY (provider_id, user_id, repo_id)
);
CREATE INDEX repo_leftovers_user ON repo_leftovers(user_id);

-- The recycle bin (3.5): one row per space, person or merged organisation (kind
-- 'tenant', 5.14: it holds only its name; the organisation's own rows stay, disabled,
-- until the item is purged) that went into it. A
-- space's rows are kept whole in records (JSON) and are gone from the live
-- tables; dirs lists the directories that were moved; job_id is the job that
-- holds the item (recycle.move, recycle.restore or recycle.purge: what the
-- item is doing) and '' for one at rest; parent is the item of the person a
-- space was recycled with ('' for none).
CREATE TABLE recycle_items (
  id              TEXT COLLATE "C" PRIMARY KEY,
  tenant_id       TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  kind            TEXT COLLATE "C" NOT NULL,
  space_id        TEXT COLLATE "C" NOT NULL DEFAULT '',
  user_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
  parent          TEXT COLLATE "C" NOT NULL DEFAULT '',
  name            TEXT COLLATE "C" NOT NULL DEFAULT '',
  name_key        TEXT COLLATE "C" NOT NULL DEFAULT '',
  personal        BIGINT NOT NULL DEFAULT 0,
  records         TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  dirs            TEXT COLLATE "C" NOT NULL DEFAULT '[]',
  bytes           BIGINT NOT NULL DEFAULT 0,
  deleted_at      BIGINT NOT NULL,
  deleted_by      TEXT COLLATE "C" NOT NULL DEFAULT '',
  deleted_by_name TEXT COLLATE "C" NOT NULL DEFAULT '',
  reason          TEXT COLLATE "C" NOT NULL DEFAULT '',
  job_id          TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX recycle_items_tenant ON recycle_items(tenant_id, deleted_at DESC, id DESC);
CREATE INDEX recycle_items_purge ON recycle_items(deleted_at);
CREATE INDEX recycle_items_parent ON recycle_items(parent);
CREATE INDEX recycle_items_space ON recycle_items(space_id);
-- Items that are not at rest (a job holds them; one a crash or a failure left
-- is found again by the hourly look): a few rows.
CREATE INDEX recycle_items_busy ON recycle_items(job_id) WHERE job_id <> '';

-- The email domains tenants claim (3.6 d2), verified by a DNS record. domain is
-- the IDNA (UTS #46) form in punycode, lower case. A tenant may claim a domain
-- many have claimed, but only one holds it verified (tenant_domains_verified):
-- the first to verify gets it. code_hash is the SHA-256 of the verification
-- code (the code itself is shown once), valid until code_expires. verified_at
-- is 0 for a claim not (or no longer) verified; lapsed_at when the daily
-- recheck cancelled it. checked_at and last_check (JSON) are the latest check,
-- by hand or by the recheck; missing_since when the recheck first did not find
-- the record (0: found). next_check_at is when the recheck looks again (0: not
-- verified). provider_id is the tenant's own sign-in provider the domain
-- routes to ('' for none; 3.6 d3, cleared when the provider is deleted);
-- join_mode is how people of the domain join the tenant at sign-up (3.6 d5):
-- '' (off), 'auto' or 'request'.
CREATE TABLE tenant_domains (
  tenant_id     TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  domain        TEXT COLLATE "C" NOT NULL,
  code_hash     TEXT COLLATE "C" NOT NULL DEFAULT '',
  code_expires  BIGINT NOT NULL DEFAULT 0,
  verified_at   BIGINT NOT NULL DEFAULT 0,
  lapsed_at     BIGINT NOT NULL DEFAULT 0,
  checked_at    BIGINT NOT NULL DEFAULT 0,
  missing_since BIGINT NOT NULL DEFAULT 0,
  last_check    TEXT COLLATE "C" NOT NULL DEFAULT '',
  next_check_at BIGINT NOT NULL DEFAULT 0,
  provider_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  join_mode     TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (join_mode IN ('', 'auto', 'request')),
  restrict_orgs BIGINT NOT NULL DEFAULT 0,
  created_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created       BIGINT NOT NULL,
  updated       BIGINT NOT NULL,
  PRIMARY KEY (tenant_id, domain)
);
-- One verified holder of a domain; it is also the in-memory map's read at start.
CREATE UNIQUE INDEX tenant_domains_verified ON tenant_domains(domain) WHERE verified_at > 0;
-- The site's list, by domain, every claim.
CREATE INDEX tenant_domains_domain ON tenant_domains(domain, tenant_id);
-- The recheck's timer: the next one due, and those due now.
CREATE INDEX tenant_domains_due ON tenant_domains(next_check_at, tenant_id, domain) WHERE verified_at > 0;
-- The domains routed to a sign-in provider (3.6 d3): its view, and clearing
-- them when it is deleted.
CREATE INDEX tenant_domains_provider ON tenant_domains(provider_id, domain) WHERE provider_id <> '';
-- The claims in trouble (cancelled by the recheck, or whose record is missing):
-- few, and the home's list across tenants.
CREATE INDEX tenant_domains_trouble ON tenant_domains(tenant_id, domain) WHERE lapsed_at > 0 OR missing_since > 0;

-- SCIM 2.0 provisioning (5.10): an organisation's tokens for its identity
-- provider's client. Only the SHA-256 of a secret is kept, with its first
-- characters (prefix) to tell tokens apart; a token reaches its own
-- organisation and nothing else. last_used is written at most once a minute.
-- Revoking a token deletes its row.
CREATE TABLE scim_tokens (
  id         TEXT COLLATE "C" PRIMARY KEY,
  tenant_id  TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  name       TEXT COLLATE "C" NOT NULL,
  prefix     TEXT COLLATE "C" NOT NULL,
  hash       TEXT COLLATE "C" NOT NULL,
  created_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  created    BIGINT NOT NULL,
  last_used  BIGINT NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX scim_tokens_hash ON scim_tokens(hash);
CREATE INDEX scim_tokens_tenant ON scim_tokens(tenant_id, created, id);

-- What the identity provider's client knows of a person of an organisation:
-- the externalId it keeps, the address it named (user_name, as sent) and the
-- display name SCIM last wrote to the account (name_set: the account's name
-- follows SCIM only while it is still that one). suspended is 1 while the
-- membership is suspended by SCIM (active: false): SCIM lifts only those, so an
-- administrator's own suspension stays until an administrator lifts it; any
-- change of the membership to active clears it (SetMembershipState). The
-- membership is the person's place; this row is only the client's handle on
-- it, and goes with it.
CREATE TABLE scim_users (
  tenant_id   TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  external_id TEXT COLLATE "C" NOT NULL DEFAULT '',
  user_name   TEXT COLLATE "C" NOT NULL DEFAULT '',
  name_set    TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The language SCIM last wrote to an account it made (NULL: SCIM has no say
  -- over the account's language: it existed before, or never was SCIM's). SCIM
  -- changes the language only while the account still has this value.
  lang_set    TEXT COLLATE "C",
  suspended   BIGINT NOT NULL DEFAULT 0 CHECK (suspended IN (0, 1)),
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL,
  PRIMARY KEY (tenant_id, user_id)
);
CREATE UNIQUE INDEX scim_users_external ON scim_users(tenant_id, external_id) WHERE external_id <> '';

-- The synced groups an identity provider's client feeds (a group is fed by
-- SCIM or by a sign-in claim, never both). created is 1 for a group SCIM made
-- (it is deleted with its SCIM resource when nothing else uses it).
CREATE TABLE scim_groups (
  group_id    TEXT COLLATE "C" PRIMARY KEY REFERENCES groups(id) ON DELETE CASCADE,
  external_id TEXT COLLATE "C" NOT NULL DEFAULT '',
  made        BIGINT NOT NULL DEFAULT 0,
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL
);

-- The hosts an organisation is served at besides its slug host (5.14): a name
-- the organisation's administrators point at the server and prove with a DNS
-- TXT record (_petalbook-host.<host>), as an email domain is proved. host is the
-- IDNA form in punycode, lower case, without a port. Many tenants may claim a
-- host; only one holds it verified (tenant_hosts_verified). code_hash is the
-- SHA-256 of the verification code (shown once), valid until code_expires.
-- verified_at is 0 for a claim not verified; checked_at and last_check (JSON)
-- are the latest check; missing_since is when the recheck first did not find
-- the record (0: found); next_check_at is when the recheck looks again (0: not
-- verified).
CREATE TABLE tenant_hosts (
  tenant_id     TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  host          TEXT COLLATE "C" NOT NULL,
  code_hash     TEXT COLLATE "C" NOT NULL DEFAULT '',
  code_expires  BIGINT NOT NULL DEFAULT 0,
  verified_at   BIGINT NOT NULL DEFAULT 0,
  checked_at    BIGINT NOT NULL DEFAULT 0,
  missing_since BIGINT NOT NULL DEFAULT 0,
  last_check    TEXT COLLATE "C" NOT NULL DEFAULT '',
  next_check_at BIGINT NOT NULL DEFAULT 0,
  created_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created       BIGINT NOT NULL,
  updated       BIGINT NOT NULL,
  PRIMARY KEY (tenant_id, host)
);
-- One verified holder of a host; the in-memory map is read from it at start, and
-- the TLS ask endpoint's answer is one lookup by it.
CREATE UNIQUE INDEX tenant_hosts_verified ON tenant_hosts(host) WHERE verified_at > 0;
-- The recheck's timer: the next one due, and those due now.
CREATE INDEX tenant_hosts_due ON tenant_hosts(next_check_at, tenant_id, host) WHERE verified_at > 0;

-- The one-time tickets that carry a session to another of the server's hosts
-- (5.14): id is the SHA-256 of the ticket (the ticket itself is shown once, in
-- the address the browser goes to), bound to the session and to the host it is
-- for, good until expires (epoch milliseconds, 60 seconds), used once.
CREATE TABLE session_handoffs (
  id         TEXT COLLATE "C" PRIMARY KEY,
  session_id TEXT COLLATE "C" NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  host       TEXT COLLATE "C" NOT NULL,
  expires    BIGINT NOT NULL
);
CREATE INDEX session_handoffs_expires ON session_handoffs(expires);

-- Requests to join a tenant by the domain of an address (3.6 d5): a sign-up
-- whose address is on a domain the tenant holds verified with join_mode
-- 'request' becomes one when its link is followed, and waits for the tenant's
-- administrators, until expires (30 days). Approving it makes the account
-- (made_user); a decided, withdrawn, expired or cancelled one keeps no
-- password hash. user_id is reserved for 3.7 (an account asking to join;
-- '' for a sign-up). token_hash is the SHA-256 of the registration link's
-- token, which the waiting page shows the request by. email_key is the
-- address as addresses are compared; domain the domain's key. decided_by is
-- the administrator who approved or denied it ('' otherwise). A request made by
-- a site social provider's sign-in has no password; it holds the identity
-- (provider_id, subject, identity_label) the approval links to the account,
-- cleared with the password hash when the request is decided. email_unverified
-- marks a request held for an organisation's single sign-on (5.14 part 2) whose
-- provider did not vouch for an address or gave none: the address is not kept
-- (email '', and email_key names the identity instead), and the account the
-- approval makes has none. email_relay marks an address the provider vouched
-- for that is a relay (Apple's): it never takes the address from an account that
-- holds it unverified, as a sign-in that made the account at once would not.
CREATE TABLE join_requests (
  id            TEXT COLLATE "C" PRIMARY KEY,
  tenant_id     TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  user_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
  name          TEXT COLLATE "C" NOT NULL,
  email         TEXT COLLATE "C" NOT NULL,
  email_key     TEXT COLLATE "C" NOT NULL,
  domain        TEXT COLLATE "C" NOT NULL,
  password_hash TEXT COLLATE "C" NOT NULL DEFAULT '',
  terms         TEXT COLLATE "C" NOT NULL DEFAULT '',
  lang          TEXT COLLATE "C" NOT NULL DEFAULT '',
  token_hash    TEXT COLLATE "C" NOT NULL UNIQUE,
  state         TEXT COLLATE "C" NOT NULL DEFAULT 'pending'
                CHECK (state IN ('pending', 'approved', 'denied', 'withdrawn', 'expired', 'cancelled')),
  created       BIGINT NOT NULL,
  expires       BIGINT NOT NULL,
  decided_at    BIGINT NOT NULL DEFAULT 0,
  decided_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  made_user     TEXT COLLATE "C" NOT NULL DEFAULT '',
  provider_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  subject       TEXT COLLATE "C" NOT NULL DEFAULT '',
  identity_label TEXT COLLATE "C" NOT NULL DEFAULT '',
  email_unverified BIGINT NOT NULL DEFAULT 0,
  email_relay BIGINT NOT NULL DEFAULT 0
);
-- One person (address) has one pending request per tenant.
CREATE UNIQUE INDEX join_requests_person ON join_requests(tenant_id, email_key) WHERE state = 'pending';
-- And an account (3.7: one that asks to join) has one per tenant.
CREATE UNIQUE INDEX join_requests_account ON join_requests(tenant_id, user_id) WHERE state = 'pending' AND user_id <> '';
-- Whether an account has asked before, in whatever state (the automatic join held for approval asks once).
-- How many requests one identity of a provider has waiting, in every tenant (the cap on filling the queue).
CREATE INDEX join_requests_identity ON join_requests(provider_id, subject) WHERE state = 'pending' AND provider_id <> '';
CREATE INDEX join_requests_user ON join_requests(user_id, tenant_id) WHERE user_id <> '';
-- The administrators' lists, newest first: a tenant's pending ones, and all of them.
CREATE INDEX join_requests_list ON join_requests(tenant_id, state, created, id);
CREATE INDEX join_requests_all ON join_requests(tenant_id, created, id);
-- The sweep: the pending ones by when they expire.
CREATE INDEX join_requests_expires ON join_requests(expires) WHERE state = 'pending';
-- Cancelling a domain's pending requests when it goes.
CREATE INDEX join_requests_domain ON join_requests(tenant_id, domain) WHERE state = 'pending';

-- A person who left an organization, or was taken out of it, is not put back in
-- by an automatic way in (its domain's automatic join, its single sign-on) at
-- their next sign-in (3.7): one row says so, until they join it again by their
-- own act (AddMembership without Automatic deletes it). Asking to join
-- (POST /api/join-requests) or accepting an invitation is how they come back.
CREATE TABLE join_declined (
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  at        BIGINT NOT NULL,
  PRIMARY KEY (user_id, tenant_id)
);

-- What a person agreed to (5.14, part 2): one row for each layer whose terms
-- apply to them, replaced when they agree again. layer is 'site' or the id of an
-- organisation; version is the layer's legal.version when they agreed ('' when it
-- had none); the two addresses are what the terms and privacy links were then.
-- The count of who has agreed to a version reads terms_acceptances_version.
CREATE TABLE terms_acceptances (
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  layer       TEXT COLLATE "C" NOT NULL,
  version     TEXT COLLATE "C" NOT NULL DEFAULT '',
  terms_url   TEXT COLLATE "C" NOT NULL DEFAULT '',
  privacy_url TEXT COLLATE "C" NOT NULL DEFAULT '',
  accepted    BIGINT NOT NULL,
  PRIMARY KEY (user_id, layer)
);
CREATE INDEX terms_acceptances_version ON terms_acceptances(layer, version);

-- The notice that a layer's terms changed (5.14) goes to its people a few at a
-- time, at the pace the mail queue takes them, and this is where it stands (the
-- id of the last person told, by id order), so that a restart goes on from there
-- instead of losing the rest. One row a layer; a new change starts it again.
-- version is the layer's version the notice is about (it stops when the layer's
-- version is another) and gen names this start of it, so that a notice that was
-- started again is never moved on by the one it replaced.
CREATE TABLE terms_notices (
  layer   TEXT COLLATE "C" PRIMARY KEY,
  version TEXT COLLATE "C" NOT NULL,
  gen     TEXT COLLATE "C" NOT NULL,
  cursor  TEXT COLLATE "C" NOT NULL DEFAULT '',
  started BIGINT NOT NULL
);

-- Background work, one row per job whatever its kind (internal/jobs): a bulk
-- action over many spaces, people or items now; exports, recycle actions,
-- attachment and storage moves, rebuilds, invite sending and group sync are the
-- kinds reserved for it (docs/design/consolidation-2.md, section 4). params is
-- the request (JSON), failed a JSON list of the items that did not work and why,
-- result what the job made. lock_key, when set, allows one active job per key
-- (jobs_lock). capacity is the acting scope the job was asked in (site_admin,
-- tenant_admin or ''), site_only marks a job only site administrators see.
-- runner and lease_until name the process that claimed it; leasing (a standby
-- server) is reserved: today a start recovers every active row.
CREATE TABLE jobs (
  id           TEXT COLLATE "C" PRIMARY KEY,
  tenant_id    TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  kind         TEXT COLLATE "C" NOT NULL,
  subject      TEXT COLLATE "C" NOT NULL DEFAULT '',
  lock_key     TEXT COLLATE "C" NOT NULL DEFAULT '',
  made_by      TEXT COLLATE "C" NOT NULL DEFAULT '',
  made_by_name TEXT COLLATE "C" NOT NULL DEFAULT '',
  capacity     TEXT COLLATE "C" NOT NULL DEFAULT '',
  site_only    BIGINT NOT NULL DEFAULT 0,
  params       TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  state        TEXT COLLATE "C" NOT NULL DEFAULT 'queued',
  total        BIGINT NOT NULL DEFAULT 0,
  done         BIGINT NOT NULL DEFAULT 0,
  bytes_total  BIGINT NOT NULL DEFAULT 0,
  bytes_done   BIGINT NOT NULL DEFAULT 0,
  failed       TEXT COLLATE "C" NOT NULL DEFAULT '[]',
  error        TEXT COLLATE "C" NOT NULL DEFAULT '',
  result       TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  attempt      BIGINT NOT NULL DEFAULT 0,
  runner       TEXT COLLATE "C" NOT NULL DEFAULT '',
  lease_until  BIGINT NOT NULL DEFAULT 0,
  created      BIGINT NOT NULL,
  started      BIGINT NOT NULL DEFAULT 0,
  updated      BIGINT NOT NULL,
  expires      BIGINT NOT NULL DEFAULT 0,
  -- When the progress of a running job was last written (0 until it is claimed).
  progressed   BIGINT NOT NULL DEFAULT 0,
  -- Where a running job is; a queued job that waits is not started before
  -- not_before; stalled counts the claims since the last progress.
  step         TEXT COLLATE "C" NOT NULL DEFAULT '',
  not_before   BIGINT NOT NULL DEFAULT 0,
  stalled      BIGINT NOT NULL DEFAULT 0
);
-- The runner's scans (at start, and when it is woken) read the active jobs only.
CREATE INDEX jobs_active ON jobs(state, created, id) WHERE state IN ('queued', 'running');
CREATE UNIQUE INDEX jobs_lock ON jobs(lock_key) WHERE lock_key <> '' AND state IN ('queued', 'running');
CREATE INDEX jobs_tenant ON jobs(tenant_id, kind, created DESC, id DESC);
CREATE INDEX jobs_expires ON jobs(expires) WHERE expires > 0;
-- The latest job of a kind on one thing (LastJobOf).
CREATE INDEX jobs_subject ON jobs(subject, kind, created DESC) WHERE subject <> '';
-- A person's own exports (MemberExportUseOf, ListMemberExports): what they have queued, kept and stored.
CREATE INDEX jobs_made_by ON jobs(made_by, kind, created DESC);
-- The daily pass deletes the jobs that ended long ago (PruneJobs).
CREATE INDEX jobs_updated ON jobs(updated);
-- The jobs that failed or finished with failures, newest first: the home's list.
CREATE INDEX jobs_trouble ON jobs(tenant_id, updated DESC, id) WHERE state = 'failed' OR (state = 'done' AND failed <> '[]');
CREATE INDEX jobs_trouble_all ON jobs(updated DESC, id) WHERE state = 'failed' OR (state = 'done' AND failed <> '[]');

-- PostgreSQL: the tables whose rows are rewritten often (usage counters,
-- measurements of spaces, a person's last activity, a session's last use, a
-- remote's sync state) leave room in each page, so that an update that changes
-- no indexed column is a HOT update: no new index entries, and the old row is
-- reclaimed within the page. (With 80, 4891 of 5000 such updates were HOT,
-- against none at the default 100.)
-- dialect: postgres
ALTER TABLE usage SET (fillfactor = 85);
-- dialect: postgres
ALTER TABLE spaces SET (fillfactor = 85);
-- dialect: postgres
ALTER TABLE users SET (fillfactor = 85);
-- dialect: postgres
ALTER TABLE sessions SET (fillfactor = 85);
-- dialect: postgres
ALTER TABLE remotes SET (fillfactor = 85);
-- dialect: postgres
ALTER TABLE jobs SET (fillfactor = 85);

-- The site's one S3-compatible bucket for attachments (storage.assets "bucket",
-- docs/api.md "Attachments in an S3-compatible bucket"). One row. The keys are
-- sealed with the server's key (internal/secret) and never answered back.
-- state is what the last check found.
CREATE TABLE site_bucket (
  id          BIGINT PRIMARY KEY CHECK (id = 1),
  endpoint    TEXT COLLATE "C" NOT NULL,
  region      TEXT COLLATE "C" NOT NULL DEFAULT '',
  bucket      TEXT COLLATE "C" NOT NULL,
  prefix      TEXT COLLATE "C" NOT NULL DEFAULT '',
  path_style  BIGINT NOT NULL DEFAULT 0 CHECK (path_style IN (0, 1)),
  access_enc  TEXT COLLATE "C" NOT NULL,
  secret_enc  TEXT COLLATE "C" NOT NULL,
  state       TEXT COLLATE "C" NOT NULL DEFAULT 'ok' CHECK (state IN ('ok', 'failing')),
  state_error TEXT COLLATE "C" NOT NULL DEFAULT '',
  checked_at  BIGINT NOT NULL DEFAULT 0,
  updated_by  TEXT COLLATE "C" NOT NULL DEFAULT '',
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL
);

-- One row per attachment file the server keeps outside a space's repository, on its own
-- disk (place 'disk', DATA/attachments/<space>/<object>) or in the site's bucket (place
-- 'bucket', <prefix><space>/<object>). The row is there before the file and goes after
-- it, so nothing ever has to be listed to find a file nobody knows. object_id is 32
-- random hex digits, made for one file and never used again. state:
--   writing   the file is being made and nobody may read it. due is when it is given up
--   live      the attachment at path
--   removed   taken away by a cleanup, kept until due for the undo
--   deleting  nobody may read it or bring it back. The file goes, then the row
-- blob_id is Git's id of the contents (the ETag and the key of the cache), sha256 their
-- SHA-256 in hex ('' while it is written). tries and last_error are of a delete that failed.
-- No foreign key: the rows stay while the space is in the recycle bin.
CREATE TABLE attachments (
  object_id  TEXT COLLATE "C" PRIMARY KEY,
  space_id   TEXT COLLATE "C" NOT NULL,
  path       TEXT COLLATE "C" NOT NULL,
  place      TEXT COLLATE "C" NOT NULL CHECK (place IN ('disk', 'bucket')),
  state      TEXT COLLATE "C" NOT NULL CHECK (state IN ('writing', 'live', 'removed', 'deleting')),
  bytes      BIGINT NOT NULL,
  blob_id    TEXT COLLATE "C" NOT NULL,
  sha256     TEXT COLLATE "C" NOT NULL,
  created    BIGINT NOT NULL,
  removed_at BIGINT NOT NULL DEFAULT 0,
  removed_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  removal    TEXT COLLATE "C" NOT NULL DEFAULT '',
  due        BIGINT NOT NULL DEFAULT 0,
  tries      BIGINT NOT NULL DEFAULT 0,
  last_error TEXT COLLATE "C" NOT NULL DEFAULT ''
);
-- One live file at a path, and all that a space reads, lists and is measured by.
CREATE UNIQUE INDEX attachments_live ON attachments(space_id, path) WHERE state = 'live';
-- What the undo offers.
CREATE INDEX attachments_removed ON attachments(space_id, removed_at) WHERE state = 'removed';
-- What the sweeper looks at.
CREATE INDEX attachments_due ON attachments(due) WHERE state <> 'live';
-- Whether the site's bucket is in use, and all a space has there.
CREATE INDEX attachments_bucket ON attachments(space_id) WHERE place = 'bucket';

-- What the requirement of a repository keeps of a person or an organization. until is the
-- prolonged last day of their spaces (0: none).
CREATE TABLE storage_deadlines (
  subject_kind TEXT COLLATE "C" NOT NULL CHECK (subject_kind IN ('user', 'tenant')),
  subject_id   TEXT COLLATE "C" NOT NULL,
  until        BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (subject_kind, subject_id)
);
-- The prolonged days that have not passed.
CREATE INDEX storage_deadlines_until ON storage_deadlines(subject_kind, until) WHERE until <> 0;

-- What a person was told of a last day of a space, for its notes and for its
-- attachments: the latest day told of, and the furthest stage for it (1 the
-- start, 2 seven days left, 3 one day, 4 overdue).
CREATE TABLE storage_told (
  user_id  TEXT COLLATE "C" NOT NULL,
  space_id TEXT COLLATE "C" NOT NULL,
  about    TEXT COLLATE "C" NOT NULL CHECK (about IN ('notes', 'assets')),
  day      BIGINT NOT NULL,
  stage    BIGINT NOT NULL,
  PRIMARY KEY (user_id, space_id, about)
);
CREATE INDEX storage_told_space ON storage_told(space_id);

-- The attachments a space lacks: those a replaced history of its attachment repository
-- took with it, and those the server had no copy of when the space left one. blob_id is
-- the content id ('' not known), bytes -1 when that is not known. untold is 1 until
-- somebody has taken a repository knowing of it (startAgain).
CREATE TABLE missing_attachments (
  space_id TEXT COLLATE "C" NOT NULL,
  path     TEXT COLLATE "C" NOT NULL,
  bytes    BIGINT NOT NULL,
  blob_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  untold   BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (space_id, path)
);
-- The sweeper asks of each copy it is about to delete whether the list names it.
CREATE INDEX missing_attachments_blob ON missing_attachments(space_id, blob_id);

-- The files the server knows an attachment repository to hold (those of seen_head),
-- by path below assets/: what a replaced history is compared with.
CREATE TABLE assets_listing (
  space_id TEXT COLLATE "C" NOT NULL,
  role     TEXT COLLATE "C" NOT NULL DEFAULT 'assets' CHECK (role = 'assets'),
  path     TEXT COLLATE "C" NOT NULL,
  blob_id  TEXT COLLATE "C" NOT NULL,
  bytes    BIGINT NOT NULL,
  PRIMARY KEY (space_id, path),
  FOREIGN KEY (space_id, role) REFERENCES remotes(space_id, role) ON DELETE CASCADE
);

-- A move of a space's attachments from one attachment repository to another while it
-- is queued or running: the credential of the new one, sealed, which its job does not
-- hold. Deleted when the job ends.
CREATE TABLE assets_moves (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  job_id   TEXT COLLATE "C" NOT NULL,
  secret   TEXT COLLATE "C" NOT NULL DEFAULT '',
  created  BIGINT NOT NULL
);

-- The files such a move has to account for.
CREATE TABLE assets_move_files (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES assets_moves(space_id) ON DELETE CASCADE,
  path     TEXT COLLATE "C" NOT NULL,
  blob_id  TEXT COLLATE "C" NOT NULL,
  bytes    BIGINT NOT NULL,
  PRIMARY KEY (space_id, path)
);

-- The folder the rows with place 'disk' belong to. One row, made with the folder.
-- store_id is also in DATA/attachments/store-id: where they differ (a disk that is not
-- mounted, another data directory) nothing is read, written or deleted.
CREATE TABLE attachment_store (
  id       BIGINT PRIMARY KEY CHECK (id = 1),
  store_id TEXT COLLATE "C" NOT NULL
);

-- The sweeper of attachments, for every place. One row, made in its first round: seen_at
-- is its last round, and hold_until when it may delete again after the clock jumped.
CREATE TABLE attachment_sweep (
  id         BIGINT PRIMARY KEY CHECK (id = 1),
  seen_at    BIGINT NOT NULL,
  hold_until BIGINT NOT NULL DEFAULT 0
);

-- Notices that wait in the mail queue (internal/mail), kept so that a restart
-- does not lose them: only the kinds that carry no link or token and cannot be
-- asked for again (mailKinds in internal/auth/mailcfg.go). A row is written when
-- the queue accepts the message and removed when it is delivered, given up or
-- dropped; the queue's own bounds bound the table. At a start the rows queued
-- less than 24 hours ago are queued again, the older ones are deleted. route is
-- whose sender sends it ('' for the site's, else a tenant's id; no foreign key:
-- a sender that is gone drops the row), owner the tenant whose allowance it was.
-- handed is 1 from just before the message is handed to the mail server until its
-- answer: a row a start finds so may have been accepted, and is deleted, not sent.
CREATE TABLE mail_outbox (
  id        TEXT COLLATE "C" PRIMARY KEY,
  kind      TEXT COLLATE "C" NOT NULL,
  route     TEXT COLLATE "C" NOT NULL DEFAULT '',
  owner     TEXT COLLATE "C" NOT NULL DEFAULT '',
  security  BIGINT NOT NULL DEFAULT 0,
  to_addr   TEXT COLLATE "C" NOT NULL,
  subject   TEXT COLLATE "C" NOT NULL,
  body_text TEXT COLLATE "C" NOT NULL,
  body_html TEXT COLLATE "C" NOT NULL,
  from_name TEXT COLLATE "C" NOT NULL DEFAULT '',
  queued    BIGINT NOT NULL,
  handed    BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX mail_outbox_queued ON mail_outbox(queued);

-- A view as a person or an administrator's export of a person's data that waits
-- for a second administrator's approval, for the person's consent, or for the
-- requester to go on (5.14, part 4; Core's docs/api.md "Administrators' views of
-- people"). The id of a view is the id of its request (va_..); an approval's is
-- ap_.. (kind export). state is approval (waits for an
-- administrator), consent (a view waits for the person), ready (approved: the
-- requester's same request goes on), started (the view started, or the export was
-- made: the request is used up), denied, declined or expired. expires is the
-- deadline of the stage the request is in (24 hours); a consent that is not
-- answered by it starts the view. key says which request it is (the person for a
-- view, a hash of the body and the scope it was asked in for an export) so that the same request finds it again.
-- scope_wide: the requester held the key across the site (the approver must too).
-- notify is admin.viewAs.notify when the request was made (none, after, before).
-- body (an export): what it would export, as JSON ({"spaces": [{"id", "name"}], "items": [..],
-- "history"}), for the approver to see.
CREATE TABLE access_requests (
  id           TEXT COLLATE "C" PRIMARY KEY,
  tenant_id    TEXT COLLATE "C" NOT NULL,
  kind         TEXT COLLATE "C" NOT NULL CHECK (kind IN ('view_as', 'export')),
  requester    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  subject      TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key          TEXT COLLATE "C" NOT NULL,
  reason       TEXT COLLATE "C" NOT NULL DEFAULT '',
  session_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  scope        TEXT COLLATE "C" NOT NULL DEFAULT '',
  capacity     TEXT COLLATE "C" NOT NULL DEFAULT '',
  scope_wide   BIGINT NOT NULL DEFAULT 0,
  notify       TEXT COLLATE "C" NOT NULL DEFAULT 'none',
  state        TEXT COLLATE "C" NOT NULL CHECK (state IN ('approval', 'consent', 'ready', 'started', 'denied', 'declined', 'expired')),
  approver     TEXT COLLATE "C" NOT NULL DEFAULT '',
  consent      TEXT COLLATE "C" NOT NULL DEFAULT '',
  created      BIGINT NOT NULL,
  expires      BIGINT NOT NULL,
  decided      BIGINT,
  started      BIGINT,
  body         TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX access_requests_requester ON access_requests(requester, kind, key, created DESC);
CREATE INDEX access_requests_subject ON access_requests(subject, state);
CREATE INDEX access_requests_tenant ON access_requests(tenant_id, state, created);
CREATE INDEX access_requests_created ON access_requests(created);

-- In-app feedback (item 7; docs/api.md, "Feedback"). One row is something a
-- person wrote to the administrators of an organisation (to_kind
-- 'organisation', tenant_id the organisation) or of the site (to_kind 'site',
-- tenant_id the default tenant's, which is the site's own). The text is data
-- and is never rendered as anything else. A screenshot is a file of its own in
-- DATA/feedback/ named here ("<upload id>.png|jpg", "" for none); diagnostics
-- is a JSON object or "". Kept 365 days; a person's rows go with their
-- account's purge, an organisation's with the organisation. ids sort by time
-- (store.NewFeedbackID), so "newest first" and "older than" are ranges of them.
CREATE TABLE feedback (
  id          TEXT COLLATE "C" PRIMARY KEY,
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  to_kind     TEXT COLLATE "C" NOT NULL CHECK (to_kind IN ('organisation', 'site')),
  tenant_id   TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  kind        TEXT COLLATE "C" NOT NULL CHECK (kind IN ('problem', 'idea', 'question')),
  body        TEXT COLLATE "C" NOT NULL,
  page        TEXT COLLATE "C" NOT NULL DEFAULT '',
  diagnostics TEXT COLLATE "C" NOT NULL DEFAULT '',
  screenshot  TEXT COLLATE "C" NOT NULL DEFAULT '',
  state       TEXT COLLATE "C" NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'closed')),
  reply       TEXT COLLATE "C" NOT NULL DEFAULT '',
  closed_by   TEXT COLLATE "C" NOT NULL DEFAULT '',
  closed_at   BIGINT NOT NULL DEFAULT 0,
  created     BIGINT NOT NULL
);
-- The administrators' list of a target, with and without the state in the key.
CREATE INDEX feedback_target ON feedback(to_kind, tenant_id, id DESC);
CREATE INDEX feedback_target_state ON feedback(to_kind, tenant_id, state, id DESC);
-- A person's day (the count of the last 24 hours) and their rows at an account's end.
CREATE INDEX feedback_user ON feedback(user_id, id);
-- The files the daily cleanup finds kept.
CREATE INDEX feedback_screenshot ON feedback(screenshot) WHERE screenshot <> '';

-- A screenshot the person chose and no feedback has taken yet: a file in
-- DATA/feedback/ (id.ext). Taken by the feedback that names it (the row goes), or
-- deleted with its file after an hour.
CREATE TABLE feedback_uploads (
  id      TEXT COLLATE "C" PRIMARY KEY,
  user_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  ext     TEXT COLLATE "C" NOT NULL CHECK (ext IN ('png', 'jpg')),
  bytes   BIGINT NOT NULL,
  created BIGINT NOT NULL
);
CREATE INDEX feedback_uploads_user ON feedback_uploads(user_id, created);
CREATE INDEX feedback_uploads_created ON feedback_uploads(created);

-- The drop area (docs/api.md, "Drop area"): what a person put there to take on
-- another device, theirs alone. kind is 'text' (body), 'link' (url, title) or
-- 'file' (name to show, type sniffed from its bytes; the bytes are the file
-- DATA/drop/<id>, never named by anything the person typed). bytes is what the
-- item takes of the person's room, for every kind. expires is Unix milliseconds,
-- 0 for never, and always 0 while pinned; the sweep deletes what is past it.
-- ids sort by time (store.NewDropID), so "newest first" is a descending id.
CREATE TABLE drop_items (
  id      TEXT COLLATE "C" PRIMARY KEY,
  user_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind    TEXT COLLATE "C" NOT NULL CHECK (kind IN ('text', 'link', 'file')),
  body    TEXT COLLATE "C" NOT NULL DEFAULT '',
  url     TEXT COLLATE "C" NOT NULL DEFAULT '',
  title   TEXT COLLATE "C" NOT NULL DEFAULT '',
  name    TEXT COLLATE "C" NOT NULL DEFAULT '',
  type    TEXT COLLATE "C" NOT NULL DEFAULT '',
  bytes   BIGINT NOT NULL,
  pinned  BIGINT NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  expires BIGINT NOT NULL DEFAULT 0,
  created BIGINT NOT NULL,
  -- When the item's days began: when it was made, or when it was last unpinned. A change of the person's expiry
  -- counts from here, so that an item unpinned lately keeps its fresh start.
  fresh   BIGINT NOT NULL,
  -- The client's own name for what it sent, so that sending it again makes no
  -- second item; '' when it gave none.
  client_key TEXT COLLATE "C" NOT NULL DEFAULT ''
);
-- The person's list: pinned first, then newest first (one range of this index).
CREATE INDEX drop_items_list ON drop_items(user_id, pinned DESC, id DESC);
-- The person's total and count: SUM(bytes) and COUNT(*) of one person read this
-- index alone (at most store.DropMaxItems entries).
CREATE INDEX drop_items_bytes ON drop_items(user_id, bytes);
-- The sweep: only what can expire is in it (a pinned or never-expiring item is not).
CREATE INDEX drop_items_expires ON drop_items(expires) WHERE expires > 0;
-- A person has at most one item with a key. Only the items that have one are in
-- it.
CREATE UNIQUE INDEX drop_items_key ON drop_items(user_id, client_key) WHERE client_key <> '';

-- A person's choice of how long the drop area keeps an item, in days (0 for
-- never). No row is the default, 7 days.
CREATE TABLE drop_prefs (
  user_id     TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  expiry_days BIGINT NOT NULL CHECK (expiry_days IN (0, 1, 7, 30))
);

-- The deletion of an account that waits for its day (docs/api.md, "Deleting your
-- own account"): one row until it is carried out. due is when it
-- is carried out (Unix milliseconds; the time it was asked for "now"); cause is
-- '' when the person asked, or 'apple': Apple said that they ended their only way
-- in, and asked is when that happened; next is
-- when the server tries next (due, or a day after an attempt that a blocker
-- stopped); started is when the attempt under way began (0 while none is: a
-- sign-in deletes the row then, which cancels the deletion). blocked is the
-- reason the last attempt was refused ('' for none). mail_* are what the mail
-- that says the account is deleted needs, copied when an attempt begins (the
-- account's address is gone when it is sent). The row goes when the deletion is
-- done or cancelled.
CREATE TABLE account_deletions (
  user_id   TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  asked     BIGINT NOT NULL,
  due       BIGINT NOT NULL,
  next      BIGINT NOT NULL,
  started   BIGINT NOT NULL DEFAULT 0,
  blocked   TEXT COLLATE "C" NOT NULL DEFAULT '',
  cause     TEXT COLLATE "C" NOT NULL DEFAULT '',
  mail_to   TEXT COLLATE "C" NOT NULL DEFAULT '',
  mail_name TEXT COLLATE "C" NOT NULL DEFAULT '',
  mail_user TEXT COLLATE "C" NOT NULL DEFAULT '',
  mail_lang TEXT COLLATE "C" NOT NULL DEFAULT ''
);
-- The hourly look: the rows whose next try is due, earliest first.
CREATE INDEX account_deletions_next ON account_deletions(next);

-- A person's to-dos (docs/design/milestones/todo-reminders.md). A row belongs to
-- user_id alone. space_id and page_id point at a page (both NULL / '' for a
-- to-do with no page); one row per person and page. title is the person's own
-- text ('' on a page to-do: show the page's title). page_title is the page's
-- title as last read for this person, shown only while they can read the space.
-- remind_at is the reminder's time (NULL: none); next_fire is when the
-- scheduler fires next (NULL: nothing to fire); sort_key orders the open list
-- the same on both databases (remind_at, or 8e15 for "no time"). tz is the IANA
-- zone the time was chosen in. rrule is how it repeats ('': once).
-- channels: 1 in-app (always), 2 email, 4 phone push (reserved). rev counts
-- changes, for clients that edit offline. late is 1 when the last firing was
-- more than an hour late (so it went in-app only); lost_at is when the person
-- was first found unable to read the space. mail_at is set while the email of a firing is still to be sent (its
-- notice is already written); the time is when the reminder was due.
CREATE TABLE todos (
  id         TEXT COLLATE "C" PRIMARY KEY,
  user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  space_id   TEXT COLLATE "C" REFERENCES spaces(id) ON DELETE CASCADE,
  page_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  title      TEXT COLLATE "C" NOT NULL DEFAULT '',
  page_title TEXT COLLATE "C" NOT NULL DEFAULT '',
  remind_at  BIGINT,
  next_fire  BIGINT,
  sort_key   BIGINT NOT NULL,
  tz         TEXT COLLATE "C" NOT NULL DEFAULT '',
  rrule      TEXT COLLATE "C" NOT NULL DEFAULT '',
  channels   BIGINT NOT NULL DEFAULT 1,
  done_at    BIGINT,
  fired_at   BIGINT,
  lost_at    BIGINT,
  mail_at    BIGINT,
  late       BIGINT NOT NULL DEFAULT 0,
  rev        BIGINT NOT NULL DEFAULT 1,
  created    BIGINT NOT NULL,
  updated    BIGINT NOT NULL,
  CHECK ((space_id IS NULL AND page_id = '') OR (space_id IS NOT NULL AND page_id <> ''))
);
-- The scheduler: what is due, in time order (only rows with something to fire).
CREATE INDEX todos_due ON todos(next_fire, user_id) WHERE next_fire IS NOT NULL;
-- The emails that had to wait (the notice is written when the row is claimed; its email is its own step): in time order.
CREATE INDEX todos_mail ON todos(mail_at, user_id) WHERE mail_at IS NOT NULL;
-- The daily pass over the pages a person has a to-do on, by person and space.
CREATE INDEX todos_pairs ON todos(user_id, space_id) WHERE space_id IS NOT NULL;
-- The person's open list and its count, by keyset (sort_key, id).
CREATE INDEX todos_open ON todos(user_id, sort_key, id) WHERE done_at IS NULL;
-- The person's done list, newest first, and its trimming.
CREATE INDEX todos_done ON todos(user_id, done_at DESC, id) WHERE done_at IS NOT NULL;
-- One row per person and page; also the page header's lookup and the cascade
-- of a deleted space. Rows with no page (space_id NULL) are not constrained.
CREATE UNIQUE INDEX todos_page ON todos(space_id, page_id, user_id);
-- The daily pass: rows whose space the person could no longer read.
CREATE INDEX todos_lost ON todos(lost_at) WHERE lost_at IS NOT NULL;

-- Reports (Core's docs/api.md, "Reports and content rules"). One row is a target and everyone who reported it to the
-- same handlers. space_id, page_id and person have no foreign key: a report outlives them. person is the reported
-- person, or the one the handler chose; never one read from Git. tenant_id is the handlers' (the default tenant: the
-- site's), org_id the organisation the thing is in ('' for the personal home). ids sort by time.
CREATE TABLE reports (
  id              TEXT COLLATE "C" PRIMARY KEY,
  to_kind         TEXT COLLATE "C" NOT NULL CHECK (to_kind IN ('organisation', 'site')),
  tenant_id       TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  kind            TEXT COLLATE "C" NOT NULL CHECK (kind IN ('public_page', 'publisher', 'page', 'space', 'person', 'comment')),
  space_id        TEXT COLLATE "C" NOT NULL DEFAULT '',
  page_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
  person          TEXT COLLATE "C" NOT NULL DEFAULT '',
  target_key      TEXT COLLATE "C" NOT NULL,
  title           TEXT COLLATE "C" NOT NULL DEFAULT '',
  url             TEXT COLLATE "C" NOT NULL DEFAULT '',
  space_name      TEXT COLLATE "C" NOT NULL DEFAULT '',
  org_id          TEXT COLLATE "C" NOT NULL DEFAULT '',
  category        TEXT COLLATE "C" NOT NULL,
  entries         BIGINT NOT NULL DEFAULT 0,
  last_at         BIGINT NOT NULL,
  due_at          BIGINT NOT NULL,
  state           TEXT COLLATE "C" NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'closed')),
  actions         TEXT COLLATE "C" NOT NULL DEFAULT '',
  note            TEXT COLLATE "C" NOT NULL DEFAULT '',
  closed_by       TEXT COLLATE "C" NOT NULL DEFAULT '',
  closed_at       BIGINT NOT NULL DEFAULT 0,
  overturned      BIGINT NOT NULL DEFAULT 0,
  overturned_note TEXT COLLATE "C" NOT NULL DEFAULT '',
  held            BIGINT NOT NULL DEFAULT 0,
  -- When a closed report is deleted (fixed at closing), 0 while open; held ones are not deleted.
  expires         BIGINT NOT NULL DEFAULT 0,
  created         BIGINT NOT NULL
);
CREATE UNIQUE INDEX reports_open ON reports(to_kind, tenant_id, target_key) WHERE state = 'open';
CREATE INDEX reports_target ON reports(target_key, id);
CREATE INDEX reports_list ON reports(to_kind, tenant_id, state, due_at, id);
CREATE INDEX reports_space ON reports(space_id, to_kind, tenant_id, state, due_at, id) WHERE space_id <> '';
CREATE INDEX reports_person ON reports(person, to_kind, tenant_id, state, due_at, id) WHERE person <> '';
CREATE INDEX reports_expires ON reports(expires) WHERE expires > 0 AND held = 0;

-- Who owned the space of a report when it was sent, and when the space was deleted or moved: they never see it.
CREATE TABLE report_owners (
  report_id TEXT COLLATE "C" NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
  user_id   TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (report_id, user_id)
);
CREATE INDEX report_owners_user ON report_owners(user_id);

-- What one reporter said. user_id is '' for a purged account (and, later, for a signed-out visitor).
CREATE TABLE report_entries (
  id        TEXT COLLATE "C" PRIMARY KEY,
  report_id TEXT COLLATE "C" NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
  user_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  category  TEXT COLLATE "C" NOT NULL,
  body      TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- 1: made by the word filter, body being the words, one a line. It has no user_id, as an entry of a purged account.
  filter    BIGINT NOT NULL DEFAULT 0,
  sends     BIGINT NOT NULL DEFAULT 1,
  last_at   BIGINT NOT NULL,
  created   BIGINT NOT NULL
);
CREATE INDEX report_entries_report ON report_entries(report_id, id);
CREATE UNIQUE INDEX report_entries_once ON report_entries(report_id, user_id) WHERE user_id <> '';
CREATE INDEX report_entries_user ON report_entries(user_id, last_at) WHERE user_id <> '';

-- What was reported, as it was: html (a public page), markdown (a page) or facts (JSON). files is a JSON list of
-- {name, type, bytes, file}; file is a name under DATA/reports, '' for one that was not kept.
CREATE TABLE report_copies (
  report_id TEXT COLLATE "C" NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
  n         BIGINT NOT NULL,
  rev       TEXT COLLATE "C" NOT NULL DEFAULT '',
  visitor   BIGINT NOT NULL DEFAULT 0,
  editor    TEXT COLLATE "C" NOT NULL DEFAULT '',
  format    TEXT COLLATE "C" NOT NULL CHECK (format IN ('html', 'markdown', 'facts')),
  body      TEXT COLLATE "C" NOT NULL,
  files     TEXT COLLATE "C" NOT NULL DEFAULT '[]',
  created   BIGINT NOT NULL,
  PRIMARY KEY (report_id, n)
);

-- Announcements (Core's docs/api.md, "Announcements"): one row however many people see it. A row for a person is
-- written only when they read or close one (announcement_reads).
CREATE TABLE announcements (
  id         TEXT COLLATE "C" PRIMARY KEY,
  -- '' is the site's; room for announcements of an organisation.
  tenant_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  state      TEXT COLLATE "C" NOT NULL CHECK (state IN ('draft', 'scheduled', 'live', 'withdrawn', 'template')),
  -- A template's name; '' otherwise.
  name       TEXT COLLATE "C" NOT NULL DEFAULT '',
  name_key   TEXT COLLATE "C" NOT NULL DEFAULT '',
  kind       TEXT COLLATE "C" NOT NULL CHECK (kind IN ('general', 'warning', 'urgent')),
  -- The level's color; blue or white for general.
  color      TEXT COLLATE "C" NOT NULL CHECK (color IN ('blue', 'white', 'amber', 'red')),
  audience   TEXT COLLATE "C" NOT NULL CHECK (audience IN ('all', 'tenants', 'people')),
  -- Who of the audience it is for: JSON as the contract's "Conditions", checked by the server. What cannot be read,
  -- '' too, is met by nobody.
  conditions TEXT COLLATE "C" NOT NULL,
  -- How many people and devices met them when it was sent; NULL before.
  reach_people  BIGINT,
  reach_devices BIGINT,
  bar        BIGINT NOT NULL DEFAULT 0 CHECK (bar IN (0, 1)),
  mail       BIGINT NOT NULL DEFAULT 0 CHECK (mail IN (0, 1)),
  -- Becomes bar_until when it is sent.
  bar_days   BIGINT NOT NULL DEFAULT 0,
  -- The default language: its text must exist to be sent.
  lang       TEXT COLLATE "C" NOT NULL,
  -- The event it is about, and the IANA zone both times are written in.
  starts     BIGINT,
  ends       BIGINT,
  zone       TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- Set while scheduled.
  publish_at BIGINT,
  published  BIGINT,
  bar_until  BIGINT,
  withdrawn  BIGINT,
  -- Its place among the notifications: an id of theirs for the time it was sent.
  notice_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- Goes up with every change of a draft.
  rev        BIGINT NOT NULL DEFAULT 1,
  made_by    TEXT COLLATE "C" NOT NULL,
  sent_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created    BIGINT NOT NULL,
  updated    BIGINT NOT NULL,
  -- An urgent announcement walking the push targets: the id of the last one done ('' at the start); NULL when there
  -- is nothing to push.
  push_after TEXT COLLATE "C"
);
CREATE INDEX announcements_list ON announcements(tenant_id, state, updated DESC, id);
CREATE INDEX announcements_live ON announcements(published) WHERE state = 'live';
CREATE INDEX announcements_due ON announcements(publish_at) WHERE state = 'scheduled';
CREATE UNIQUE INDEX announcements_template ON announcements(tenant_id, name_key) WHERE state = 'template';

CREATE TABLE announcement_texts (
  announcement_id TEXT COLLATE "C" NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
  lang            TEXT COLLATE "C" NOT NULL,
  title           TEXT COLLATE "C" NOT NULL,
  body            TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (announcement_id, lang)
);

CREATE TABLE announcement_targets (
  announcement_id TEXT COLLATE "C" NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
  kind            TEXT COLLATE "C" NOT NULL CHECK (kind IN ('tenant', 'user')),
  target_id       TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (announcement_id, kind, target_id)
);
CREATE INDEX announcement_targets_of ON announcement_targets(kind, target_id);

-- Written when a person reads or closes one, never when it is sent.
CREATE TABLE announcement_reads (
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  announcement_id TEXT COLLATE "C" NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
  read_at         BIGINT NOT NULL,
  closed_at       BIGINT,
  PRIMARY KEY (user_id, announcement_id)
);
CREATE INDEX announcement_reads_of ON announcement_reads(announcement_id);

-- Where the e-mail of one announcement stands. One small row, rewritten per message.
CREATE TABLE announcement_mail (
  announcement_id TEXT COLLATE "C" PRIMARY KEY REFERENCES announcements(id) ON DELETE CASCADE,
  state           TEXT COLLATE "C" NOT NULL CHECK (state IN ('sending', 'stopped', 'done')),
  -- Why it waits: '', mail_off, mail_server.
  reason          TEXT COLLATE "C" NOT NULL DEFAULT '',
  -- The last person dealt with, by id, and the one whose mail is being handed over.
  cursor          TEXT COLLATE "C" NOT NULL DEFAULT '',
  inflight        TEXT COLLATE "C" NOT NULL DEFAULT '',
  total           BIGINT NOT NULL DEFAULT 0,
  sent            BIGINT NOT NULL DEFAULT 0,
  failed          BIGINT NOT NULL DEFAULT 0,
  skipped         BIGINT NOT NULL DEFAULT 0,
  started         BIGINT NOT NULL,
  updated         BIGINT NOT NULL,
  ended           BIGINT
);

CREATE TABLE announcement_failures (
  announcement_id TEXT COLLATE "C" NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  -- refused, busy, unknown.
  reason          TEXT COLLATE "C" NOT NULL,
  -- The mail server's answer, cut short, without the address.
  detail          TEXT COLLATE "C" NOT NULL DEFAULT '',
  tries           BIGINT NOT NULL DEFAULT 1,
  again_at        BIGINT,
  at              BIGINT NOT NULL,
  PRIMARY KEY (announcement_id, user_id)
);
CREATE INDEX announcement_failures_again ON announcement_failures(announcement_id, again_at) WHERE again_at IS NOT NULL;

-- Reports of crashes that people sent from an app or a crash view (Core's
-- docs/design/apps.md §13). Nothing says who sent one or from where. Equal
-- crashes are one row (signature: app, kind and top frames, hashed) with their
-- count, the first and the newest report, scrubbed, as JSON in report and
-- first_report, and in notes the newest store.CrashReportNotes things the people
-- said they were doing. solved_at is 0 while a crash is open; returned says it
-- was sent again after it was solved. Deleted 90 days after last_seen; at most
-- store.CrashReportRows rows.
CREATE TABLE crash_reports (
  id             TEXT COLLATE "C" PRIMARY KEY,
  signature      TEXT COLLATE "C" NOT NULL UNIQUE,
  app            TEXT COLLATE "C" NOT NULL,
  kind           TEXT COLLATE "C" NOT NULL,
  message        TEXT COLLATE "C" NOT NULL,
  place          TEXT COLLATE "C" NOT NULL,
  first_version  TEXT COLLATE "C" NOT NULL,
  version        TEXT COLLATE "C" NOT NULL,
  report         TEXT COLLATE "C" NOT NULL,
  first_report   TEXT COLLATE "C" NOT NULL,
  notes          TEXT COLLATE "C" NOT NULL DEFAULT '[]',
  times          BIGINT NOT NULL DEFAULT 1,
  first_seen     BIGINT NOT NULL,
  last_seen      BIGINT NOT NULL,
  solved_at      BIGINT NOT NULL DEFAULT 0,
  solved_version TEXT COLLATE "C" NOT NULL DEFAULT '',
  returned       BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX crash_reports_seen ON crash_reports(last_seen, id);

-- dialect: postgres
ALTER TABLE announcement_mail SET (fillfactor = 85);
