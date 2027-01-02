CREATE TABLE plans (
  id          TEXT COLLATE "C" PRIMARY KEY,
  slug        TEXT COLLATE "C" NOT NULL UNIQUE,
  name        TEXT COLLATE "C" NOT NULL,
  description TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE TABLE tenants (
  id       TEXT COLLATE "C" PRIMARY KEY,
  slug     TEXT COLLATE "C" NOT NULL UNIQUE,
  name     TEXT COLLATE "C" NOT NULL,
  name_key TEXT COLLATE "C" NOT NULL DEFAULT '',
  disabled BIGINT NOT NULL DEFAULT 0,
  plan_id  TEXT COLLATE "C" REFERENCES plans(id),
  created  BIGINT NOT NULL,
  updated  BIGINT NOT NULL,
  origin     TEXT COLLATE "C" NOT NULL DEFAULT 'admin' CHECK (origin IN ('default', 'admin', 'self')),
  created_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  logo_version BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX tenants_created_by ON tenants(created_by) WHERE created_by <> '';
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
  avatar_version    BIGINT NOT NULL DEFAULT 0,
  welcome_tenant    TEXT COLLATE "C" NOT NULL DEFAULT '',
  welcome_given     BIGINT,
  welcome_tries     BIGINT NOT NULL DEFAULT 0,
  lang              TEXT COLLATE "C" NOT NULL DEFAULT '',
  news_mail         BIGINT CHECK (news_mail IN (0, 1)),
  news_mail_at      BIGINT,
  push              BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX users_created ON users(created);
CREATE INDEX users_site_admins ON users(id) WHERE site_admin = 1 AND deleted_at IS NULL;
CREATE INDEX users_live_all ON users(created, id) WHERE deleted_at IS NULL;
CREATE INDEX users_live_name_all ON users(name_key, id) WHERE deleted_at IS NULL;
CREATE INDEX users_live_active_all ON users(last_active DESC, id) WHERE deleted_at IS NULL;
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
CREATE INDEX tenant_members_user ON tenant_members(user_id);
CREATE INDEX tenant_members_name ON tenant_members(tenant_id, name_key, user_id);
CREATE INDEX tenant_members_joined ON tenant_members(tenant_id, joined, user_id);
CREATE INDEX tenant_members_admins ON tenant_members(tenant_id, joined, user_id) WHERE role = 'admin';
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
CREATE TABLE awaiting_sso (
  user_id   TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  created   BIGINT NOT NULL
);
CREATE TABLE passwords (
  user_id TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  hash    TEXT COLLATE "C" NOT NULL,
  updated BIGINT NOT NULL,
  must_change BIGINT NOT NULL DEFAULT 0,
  last_used   BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE sessions (
  id        TEXT COLLATE "C" PRIMARY KEY,
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created   BIGINT NOT NULL,
  last_used BIGINT NOT NULL,
  held      BIGINT NOT NULL DEFAULT 0,
  user_agent TEXT COLLATE "C" NOT NULL DEFAULT '',
  method     TEXT COLLATE "C" NOT NULL DEFAULT '',
  current_tenant TEXT COLLATE "C" NOT NULL DEFAULT '',
  proofs         TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  client         TEXT COLLATE "C" NOT NULL DEFAULT 'web',
  device_id      TEXT COLLATE "C" NOT NULL DEFAULT '',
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
CREATE TABLE session_ends (
  id      TEXT COLLATE "C" PRIMARY KEY,
  user_id TEXT COLLATE "C" NOT NULL,
  reason  TEXT COLLATE "C" NOT NULL,
  ended   BIGINT NOT NULL
);
CREATE INDEX session_ends_ended ON session_ends(ended);
CREATE INDEX session_ends_user ON session_ends(user_id);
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
  groups     TEXT COLLATE "C" NOT NULL DEFAULT '',
  email_key  TEXT COLLATE "C" NOT NULL DEFAULT '',
  proves     BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX invites_expires ON invites(expires);
CREATE INDEX invites_tenant ON invites(tenant_id);
CREATE INDEX invites_email ON invites(tenant_id, email_key) WHERE email_key <> '';
CREATE INDEX invites_created_by ON invites(created_by);
CREATE TABLE spaces (
  id           TEXT COLLATE "C" PRIMARY KEY,
  tenant_id    TEXT COLLATE "C" NOT NULL DEFAULT '0000000000' REFERENCES tenants(id),
  name         TEXT COLLATE "C" NOT NULL,
  name_key     TEXT COLLATE "C" NOT NULL DEFAULT '',
  personal_of  TEXT COLLATE "C" UNIQUE REFERENCES users(id) ON DELETE CASCADE,
  created      BIGINT NOT NULL,
  inbox        TEXT COLLATE "C" NOT NULL DEFAULT 'Inbox',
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
  assets_lost_at BIGINT NOT NULL DEFAULT 0,
  kept         BIGINT NOT NULL DEFAULT 0,
  archived_at  BIGINT NOT NULL DEFAULT 0,
  restored_at  BIGINT NOT NULL DEFAULT 0,
  restore_bytes BIGINT NOT NULL DEFAULT 0,
  storage_mode   TEXT COLLATE "C" NOT NULL DEFAULT 'server',
  storage_target TEXT COLLATE "C" NOT NULL DEFAULT '',
  icon           TEXT COLLATE "C" NOT NULL DEFAULT '',
  icon_small     TEXT COLLATE "C" NOT NULL DEFAULT '',
  open_role      TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (open_role IN ('', 'viewer', 'commenter', 'editor')),
  attachments      TEXT COLLATE "C" NOT NULL CHECK (attachments IN ('git', 'disk', 'bucket')),
  attachments_used BIGINT NOT NULL DEFAULT 0,
  attachments_job  TEXT COLLATE "C" NOT NULL DEFAULT '',
  disk_bytes       BIGINT NOT NULL DEFAULT 0,
  open_to          TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (open_to IN ('', 'organization', 'signedIn')),
  CHECK ((open_to = '') = (open_role = ''))
);
CREATE INDEX spaces_bucket ON spaces(id) WHERE attachments = 'bucket';
CREATE INDEX spaces_open ON spaces(tenant_id, name_key, id) WHERE open_to <> '';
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
CREATE INDEX spaces_idle ON spaces(last_used, id) WHERE pinned = 0 AND exempt = 0 AND remote_via <> '';
CREATE INDEX spaces_idle_t ON spaces(tenant_id, last_used, id) WHERE pinned = 0 AND exempt = 0 AND remote_via <> '';
CREATE INDEX spaces_owner ON spaces(usage_user, created, id);
CREATE INDEX spaces_storage ON spaces(tenant_id, storage_mode, storage_target, id);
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
CREATE INDEX space_members_role ON space_members(role) WHERE role NOT IN ('owner', 'editor', 'viewer');
CREATE TABLE person_blocks (
  user_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  blocked TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created BIGINT NOT NULL,
  PRIMARY KEY (user_id, blocked),
  CHECK (user_id <> blocked)
);
CREATE INDEX person_blocks_blocked ON person_blocks(blocked);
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
  shared   BIGINT NOT NULL DEFAULT 0,
  meta     TEXT COLLATE "C" NOT NULL,
  body     TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (space_id, page_id, user_id)
);
CREATE INDEX drafts_due ON drafts(held, due);
CREATE INDEX drafts_applying ON drafts(applying) WHERE applying = 1;
CREATE INDEX drafts_user ON drafts(user_id);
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
  seen_head       TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (space_id, role)
);
CREATE INDEX remotes_installation ON remotes(installation_id) WHERE installation_id <> 0;
CREATE INDEX remotes_cred_user ON remotes(cred_user_id) WHERE cred_user_id <> '';
CREATE INDEX remotes_repo ON remotes(repo_id) WHERE repo_id <> 0;
CREATE INDEX remotes_target ON remotes(target_id) WHERE target_id <> '';
CREATE INDEX remotes_rescued ON remotes(space_id) WHERE role = 'content' AND error_kind = 'rescued';
CREATE TABLE remote_attempts (
  space_id  TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  job_id    TEXT COLLATE "C" NOT NULL,
  token_enc TEXT COLLATE "C" NOT NULL DEFAULT '',
  created   BIGINT NOT NULL
);
CREATE TABLE remote_hosts (
  host    TEXT COLLATE "C" NOT NULL PRIMARY KEY,
  partial TEXT COLLATE "C" NOT NULL DEFAULT 'unknown' CHECK (partial IN ('yes', 'no', 'unknown')),
  checked BIGINT NOT NULL DEFAULT 0
);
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
CREATE UNIQUE INDEX remote_pushes_hook ON remote_pushes(hook_id) WHERE hook_id <> '';
CREATE TABLE site_records (
  key     TEXT COLLATE "C" PRIMARY KEY,
  value   TEXT COLLATE "C" NOT NULL,
  updated BIGINT NOT NULL
);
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
  note     TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (length(note) <= 200),
  PRIMARY KEY (layer, layer_id, key, source),
  CHECK (ends IS NULL OR starts IS NULL OR ends > starts)
);
CREATE INDEX layered_settings_starts ON layered_settings(starts) WHERE starts IS NOT NULL;
CREATE INDEX layered_settings_ends ON layered_settings(ends) WHERE ends IS NOT NULL;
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
CREATE TABLE settings_rev (
  id  BIGINT PRIMARY KEY CHECK (id = 1),
  rev BIGINT NOT NULL
);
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
CREATE TABLE space_autoclean (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  enabled  BIGINT,
  days     BIGINT
);
CREATE INDEX space_autoclean_on ON space_autoclean(space_id) WHERE enabled = 1;
CREATE TABLE tenant_move_after (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  source   TEXT COLLATE "C" NOT NULL,
  job_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  created  BIGINT NOT NULL
);
CREATE INDEX tenant_move_after_source ON tenant_move_after(source);
CREATE TABLE space_publish (
  space_id    TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  slug        TEXT COLLATE "C" NOT NULL DEFAULT '',
  site        BIGINT NOT NULL DEFAULT 0,
  gh_repo     TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_branch   TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_via      TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_domain   TEXT COLLATE "C" NOT NULL DEFAULT '',
  gh_user     TEXT COLLATE "C" NOT NULL DEFAULT '',
  title_ok    TEXT COLLATE "C" NOT NULL DEFAULT '',
  flag_due    TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX space_publish_slug ON space_publish(slug) WHERE slug <> '';
CREATE UNIQUE INDEX space_publish_gh_target ON space_publish(lower(gh_repo), gh_branch) WHERE gh_repo <> '';
CREATE TABLE publish_takedowns (
  space_id    TEXT COLLATE "C" PRIMARY KEY,
  down_at     BIGINT NOT NULL,
  down_by     TEXT COLLATE "C" NOT NULL DEFAULT '',
  down_reason TEXT COLLATE "C" NOT NULL DEFAULT '',
  layer       TEXT COLLATE "C" NOT NULL DEFAULT 'organisation' CHECK (layer IN ('organisation', 'site'))
);
CREATE TABLE publish_traffic (
  day       TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  space_id  TEXT COLLATE "C" NOT NULL,
  sent      BIGINT NOT NULL DEFAULT 0,
  pictures  BIGINT NOT NULL DEFAULT 0,
  downloads BIGINT NOT NULL DEFAULT 0,
  views     BIGINT NOT NULL DEFAULT 0,
  told      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (day, space_id)
);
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
  checked  TEXT COLLATE "C" NOT NULL DEFAULT '',
  matched  TEXT COLLATE "C" NOT NULL DEFAULT '',
  flags    TEXT COLLATE "C" NOT NULL DEFAULT '',
  flagged  TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (space_id, page_id),
  UNIQUE (space_id, slug)
);
CREATE TABLE public_redirects (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  slug     TEXT COLLATE "C" NOT NULL,
  page_id  TEXT COLLATE "C" NOT NULL,
  n        BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (space_id, slug)
);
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
  left_out      TEXT COLLATE "C" NOT NULL DEFAULT '',
  waiting       TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE TABLE pages_files (
  repo   TEXT COLLATE "C" NOT NULL,
  branch TEXT COLLATE "C" NOT NULL,
  path   TEXT COLLATE "C" NOT NULL,
  sha    TEXT COLLATE "C" NOT NULL,
  adopted BIGINT NOT NULL DEFAULT 0,
  unsure BIGINT NOT NULL DEFAULT 0,
  was    TEXT COLLATE "C" NOT NULL DEFAULT '',
  size   BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (repo, branch, path)
);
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
  install_tenant TEXT COLLATE "C" NOT NULL DEFAULT '',
  install_user   TEXT COLLATE "C" NOT NULL DEFAULT '',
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
CREATE TABLE space_prefs (
  user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  space_id   TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  pinned_at  BIGINT,
  visited_at BIGINT,
  added_at   BIGINT,
  PRIMARY KEY (user_id, space_id)
);
CREATE INDEX space_prefs_space ON space_prefs(space_id);
CREATE INDEX space_prefs_added ON space_prefs(user_id) WHERE added_at IS NOT NULL;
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
CREATE TABLE invited_addresses (
  key_hash TEXT COLLATE "C" PRIMARY KEY,
  day      BIGINT NOT NULL,
  sent     BIGINT NOT NULL,
  refused  BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX invited_addresses_day ON invited_addresses(day) WHERE refused = 0;
CREATE TABLE notifications (
  id        TEXT COLLATE "C" PRIMARY KEY,
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  kind      TEXT COLLATE "C" NOT NULL,
  ref       TEXT COLLATE "C" NOT NULL DEFAULT '',
  payload   TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  created   BIGINT NOT NULL,
  read_at   BIGINT,
  push_at   BIGINT
);
CREATE INDEX notifications_user ON notifications(user_id, id DESC);
CREATE INDEX notifications_unread ON notifications(user_id) WHERE read_at IS NULL;
CREATE INDEX notifications_tenant ON notifications(tenant_id);
CREATE INDEX notifications_push ON notifications(push_at) WHERE push_at > 0;
CREATE TABLE push_targets (
  id              TEXT COLLATE "C" PRIMARY KEY,
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind            TEXT COLLATE "C" NOT NULL CHECK (kind IN ('apns', 'apns_sandbox', 'fcm', 'webpush')),
  address         TEXT COLLATE "C" NOT NULL,
  device_id       TEXT COLLATE "C" NOT NULL DEFAULT '',
  session_id      TEXT COLLATE "C" REFERENCES sessions(id) ON DELETE CASCADE,
  keys            TEXT COLLATE "C" NOT NULL,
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
CREATE TABLE folder_moves (
  space_id  TEXT COLLATE "C" NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  from_path TEXT COLLATE "C" NOT NULL,
  to_path   TEXT COLLATE "C" NOT NULL,
  created   BIGINT NOT NULL,
  PRIMARY KEY (space_id, from_path, to_path)
);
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
  end_reason TEXT COLLATE "C" NOT NULL DEFAULT '',
  end_copies TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX api_tokens_hash ON api_tokens(hash);
CREATE INDEX api_tokens_user ON api_tokens(user_id, created);
CREATE INDEX api_tokens_created ON api_tokens(created, id);
CREATE INDEX api_tokens_expiring ON api_tokens(expires, id) WHERE expires > 0 AND revoked = 0;
CREATE TABLE api_token_spaces (
  token_id TEXT COLLATE "C" NOT NULL REFERENCES api_tokens(id) ON DELETE CASCADE,
  space_id TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (token_id, space_id)
);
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
  refresh_gen  BIGINT NOT NULL DEFAULT 0,
  app          TEXT COLLATE "C" NOT NULL DEFAULT '',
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
  unpresented   BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX passkeys_user ON passkeys(user_id);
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
  category  TEXT COLLATE "C" NOT NULL DEFAULT 'admin',
  capacity  TEXT COLLATE "C" NOT NULL DEFAULT '',
  sensitive BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX audit_log_kind ON audit_log(kind, id);
CREATE INDEX audit_log_user ON audit_log(user_id, id);
CREATE INDEX audit_log_tenant ON audit_log(tenant_id, id);
CREATE INDEX audit_log_tenant_kind ON audit_log(tenant_id, kind, id);
CREATE INDEX audit_log_tenant_cat ON audit_log(tenant_id, category, id);
CREATE INDEX audit_log_cat ON audit_log(category, id);
CREATE INDEX audit_log_capacity ON audit_log(capacity, id) WHERE capacity <> '';
CREATE INDEX audit_log_tenant_capacity ON audit_log(tenant_id, capacity, id) WHERE capacity <> '';
CREATE INDEX audit_log_sensitive ON audit_log(id) WHERE sensitive = 1;
CREATE INDEX audit_log_tenant_sensitive ON audit_log(tenant_id, id) WHERE sensitive > 0;
CREATE INDEX audit_log_actor ON audit_log(actor, id);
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
CREATE TABLE roles (
  id          TEXT COLLATE "C" PRIMARY KEY,
  tenant_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  scope       TEXT COLLATE "C" NOT NULL CHECK (scope IN ('site', 'tenant', 'space')),
  name        TEXT COLLATE "C" NOT NULL,
  name_key    TEXT COLLATE "C" NOT NULL,
  description TEXT COLLATE "C" NOT NULL DEFAULT '',
  keys        TEXT COLLATE "C" NOT NULL DEFAULT '[]',
  ceiling     TEXT COLLATE "C" NOT NULL DEFAULT '' CHECK (ceiling IN ('', 'read', 'write')),
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL,
  UNIQUE (tenant_id, name_key)
);
CREATE TABLE role_grants (
  role_id      TEXT COLLATE "C" NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
  subject_kind TEXT COLLATE "C" NOT NULL CHECK (subject_kind IN ('user', 'group')),
  subject_id   TEXT COLLATE "C" NOT NULL,
  tenant_id    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created      BIGINT NOT NULL,
  PRIMARY KEY (role_id, subject_kind, subject_id, tenant_id)
);
CREATE INDEX role_grants_subject ON role_grants(subject_kind, subject_id);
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
  org_name      TEXT COLLATE "C" NOT NULL DEFAULT '',
  org_slug      TEXT COLLATE "C" NOT NULL DEFAULT '',
  join_domain   TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX registrations_org_slug ON registrations(org_slug) WHERE org_slug <> '';
CREATE INDEX registrations_tenant ON registrations(tenant_id, expires);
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
CREATE TABLE usage (
  kind            TEXT COLLATE "C" NOT NULL,
  id              TEXT COLLATE "C" NOT NULL,
  tenant_id       TEXT COLLATE "C" NOT NULL REFERENCES tenants(id),
  spaces          BIGINT NOT NULL DEFAULT 0,
  bytes           BIGINT NOT NULL DEFAULT 0,
  assets          BIGINT NOT NULL DEFAULT 0,
  pages           BIGINT NOT NULL DEFAULT 0,
  people          BIGINT NOT NULL DEFAULT 0,
  org_people      BIGINT NOT NULL DEFAULT 0,
  org_dormant     BIGINT NOT NULL DEFAULT 0,
  over            TEXT COLLATE "C" NOT NULL DEFAULT '',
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
  active_day      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (kind, id, tenant_id)
);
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
CREATE INDEX usage_marks ON usage(tenant_id, id) WHERE kind = 'user' AND (over <> '' OR near <> '');
CREATE INDEX usage_marks_all ON usage(kind, id, tenant_id) WHERE kind = 'user' AND (over <> '' OR near <> '');
CREATE INDEX usage_tenant_over ON usage(id, over) WHERE kind = 'tenant' AND over <> '';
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
CREATE TABLE app_device_saml (
  device_id     TEXT COLLATE "C" NOT NULL REFERENCES app_devices(id) ON DELETE CASCADE,
  tenant_id     TEXT COLLATE "C" NOT NULL,
  provider_id   TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  name_id       TEXT COLLATE "C" NOT NULL,
  session_index TEXT COLLATE "C" NOT NULL DEFAULT '',
  PRIMARY KEY (device_id, tenant_id)
);
CREATE INDEX app_device_saml_name ON app_device_saml(provider_id, name_id);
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
  scoped          BIGINT NOT NULL DEFAULT 0,
  signin_since    BIGINT NOT NULL DEFAULT 0,
  created         BIGINT NOT NULL,
  last_used       BIGINT NOT NULL DEFAULT 0,
  updated         BIGINT NOT NULL,
  UNIQUE (provider_id, subject),
  UNIQUE (provider_id, user_id)
);
CREATE INDEX linked_accounts_user ON linked_accounts(user_id);
CREATE INDEX linked_accounts_renew ON linked_accounts(renew_at) WHERE renew_at > 0;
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
CREATE TABLE provider_shares (
  provider_id     TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  tenant_id       TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  PRIMARY KEY (provider_id, tenant_id)
);
CREATE INDEX provider_shares_tenant ON provider_shares(tenant_id);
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
CREATE UNIQUE INDEX storage_targets_in_use ON storage_targets(owner) WHERE in_use <> 0;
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
CREATE TABLE storage_target_shares (
  target_id TEXT COLLATE "C" NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  PRIMARY KEY (target_id, tenant_id)
);
CREATE INDEX storage_target_shares_tenant ON storage_target_shares(tenant_id);
CREATE TABLE tenant_integrations (
  tenant_id  TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  kind       TEXT COLLATE "C" NOT NULL CHECK (kind <> ''),
  id         TEXT COLLATE "C" NOT NULL DEFAULT '',
  config     TEXT COLLATE "C" NOT NULL DEFAULT '{}',
  updated_by TEXT COLLATE "C" NOT NULL DEFAULT '',
  updated    BIGINT NOT NULL,
  PRIMARY KEY (tenant_id, kind, id)
);
CREATE TABLE tenant_usage_daily (
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  day       TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  key       TEXT COLLATE "C" NOT NULL,
  value     BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, day, key)
);
CREATE TABLE site_usage_daily (
  day   TEXT COLLATE "C" NOT NULL CHECK (length(day) = 10),
  key   TEXT COLLATE "C" NOT NULL,
  value BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (day, key)
);
CREATE TABLE group_mappings (
  provider_id TEXT COLLATE "C" NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  value       TEXT COLLATE "C" NOT NULL,
  group_id    TEXT COLLATE "C" NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  PRIMARY KEY (provider_id, value, group_id)
);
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
CREATE INDEX recycle_items_busy ON recycle_items(job_id) WHERE job_id <> '';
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
CREATE UNIQUE INDEX tenant_domains_verified ON tenant_domains(domain) WHERE verified_at > 0;
CREATE INDEX tenant_domains_domain ON tenant_domains(domain, tenant_id);
CREATE INDEX tenant_domains_due ON tenant_domains(next_check_at, tenant_id, domain) WHERE verified_at > 0;
CREATE INDEX tenant_domains_provider ON tenant_domains(provider_id, domain) WHERE provider_id <> '';
CREATE INDEX tenant_domains_trouble ON tenant_domains(tenant_id, domain) WHERE lapsed_at > 0 OR missing_since > 0;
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
CREATE TABLE scim_users (
  tenant_id   TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  user_id     TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  external_id TEXT COLLATE "C" NOT NULL DEFAULT '',
  user_name   TEXT COLLATE "C" NOT NULL DEFAULT '',
  name_set    TEXT COLLATE "C" NOT NULL DEFAULT '',
  lang_set    TEXT COLLATE "C",
  suspended   BIGINT NOT NULL DEFAULT 0 CHECK (suspended IN (0, 1)),
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL,
  PRIMARY KEY (tenant_id, user_id)
);
CREATE UNIQUE INDEX scim_users_external ON scim_users(tenant_id, external_id) WHERE external_id <> '';
CREATE TABLE scim_groups (
  group_id    TEXT COLLATE "C" PRIMARY KEY REFERENCES groups(id) ON DELETE CASCADE,
  external_id TEXT COLLATE "C" NOT NULL DEFAULT '',
  made        BIGINT NOT NULL DEFAULT 0,
  created     BIGINT NOT NULL,
  updated     BIGINT NOT NULL
);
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
CREATE UNIQUE INDEX tenant_hosts_verified ON tenant_hosts(host) WHERE verified_at > 0;
CREATE INDEX tenant_hosts_due ON tenant_hosts(next_check_at, tenant_id, host) WHERE verified_at > 0;
CREATE TABLE session_handoffs (
  id         TEXT COLLATE "C" PRIMARY KEY,
  session_id TEXT COLLATE "C" NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  host       TEXT COLLATE "C" NOT NULL,
  expires    BIGINT NOT NULL
);
CREATE INDEX session_handoffs_expires ON session_handoffs(expires);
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
CREATE UNIQUE INDEX join_requests_person ON join_requests(tenant_id, email_key) WHERE state = 'pending';
CREATE UNIQUE INDEX join_requests_account ON join_requests(tenant_id, user_id) WHERE state = 'pending' AND user_id <> '';
CREATE INDEX join_requests_identity ON join_requests(provider_id, subject) WHERE state = 'pending' AND provider_id <> '';
CREATE INDEX join_requests_user ON join_requests(user_id, tenant_id) WHERE user_id <> '';
CREATE INDEX join_requests_list ON join_requests(tenant_id, state, created, id);
CREATE INDEX join_requests_all ON join_requests(tenant_id, created, id);
CREATE INDEX join_requests_expires ON join_requests(expires) WHERE state = 'pending';
CREATE INDEX join_requests_domain ON join_requests(tenant_id, domain) WHERE state = 'pending';
CREATE TABLE join_declined (
  user_id   TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tenant_id TEXT COLLATE "C" NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  at        BIGINT NOT NULL,
  PRIMARY KEY (user_id, tenant_id)
);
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
CREATE TABLE terms_notices (
  layer   TEXT COLLATE "C" PRIMARY KEY,
  version TEXT COLLATE "C" NOT NULL,
  gen     TEXT COLLATE "C" NOT NULL,
  cursor  TEXT COLLATE "C" NOT NULL DEFAULT '',
  started BIGINT NOT NULL
);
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
  progressed   BIGINT NOT NULL DEFAULT 0,
  step         TEXT COLLATE "C" NOT NULL DEFAULT '',
  not_before   BIGINT NOT NULL DEFAULT 0,
  stalled      BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX jobs_active ON jobs(state, created, id) WHERE state IN ('queued', 'running');
CREATE UNIQUE INDEX jobs_lock ON jobs(lock_key) WHERE lock_key <> '' AND state IN ('queued', 'running');
CREATE INDEX jobs_tenant ON jobs(tenant_id, kind, created DESC, id DESC);
CREATE INDEX jobs_expires ON jobs(expires) WHERE expires > 0;
CREATE INDEX jobs_subject ON jobs(subject, kind, created DESC) WHERE subject <> '';
CREATE INDEX jobs_made_by ON jobs(made_by, kind, created DESC);
CREATE INDEX jobs_updated ON jobs(updated);
CREATE INDEX jobs_trouble ON jobs(tenant_id, updated DESC, id) WHERE state = 'failed' OR (state = 'done' AND failed <> '[]');
CREATE INDEX jobs_trouble_all ON jobs(updated DESC, id) WHERE state = 'failed' OR (state = 'done' AND failed <> '[]');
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
CREATE UNIQUE INDEX attachments_live ON attachments(space_id, path) WHERE state = 'live';
CREATE INDEX attachments_removed ON attachments(space_id, removed_at) WHERE state = 'removed';
CREATE INDEX attachments_due ON attachments(due) WHERE state <> 'live';
CREATE INDEX attachments_bucket ON attachments(space_id) WHERE place = 'bucket';
CREATE TABLE storage_deadlines (
  subject_kind TEXT COLLATE "C" NOT NULL CHECK (subject_kind IN ('user', 'tenant')),
  subject_id   TEXT COLLATE "C" NOT NULL,
  until        BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (subject_kind, subject_id)
);
CREATE INDEX storage_deadlines_until ON storage_deadlines(subject_kind, until) WHERE until <> 0;
CREATE TABLE storage_told (
  user_id  TEXT COLLATE "C" NOT NULL,
  space_id TEXT COLLATE "C" NOT NULL,
  about    TEXT COLLATE "C" NOT NULL CHECK (about IN ('notes', 'assets')),
  day      BIGINT NOT NULL,
  stage    BIGINT NOT NULL,
  PRIMARY KEY (user_id, space_id, about)
);
CREATE INDEX storage_told_space ON storage_told(space_id);
CREATE TABLE missing_attachments (
  space_id TEXT COLLATE "C" NOT NULL,
  path     TEXT COLLATE "C" NOT NULL,
  bytes    BIGINT NOT NULL,
  blob_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  untold   BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (space_id, path)
);
CREATE INDEX missing_attachments_blob ON missing_attachments(space_id, blob_id);
CREATE TABLE assets_listing (
  space_id TEXT COLLATE "C" NOT NULL,
  role     TEXT COLLATE "C" NOT NULL DEFAULT 'assets' CHECK (role = 'assets'),
  path     TEXT COLLATE "C" NOT NULL,
  blob_id  TEXT COLLATE "C" NOT NULL,
  bytes    BIGINT NOT NULL,
  PRIMARY KEY (space_id, path),
  FOREIGN KEY (space_id, role) REFERENCES remotes(space_id, role) ON DELETE CASCADE
);
CREATE TABLE assets_moves (
  space_id TEXT COLLATE "C" PRIMARY KEY REFERENCES spaces(id) ON DELETE CASCADE,
  job_id   TEXT COLLATE "C" NOT NULL,
  secret   TEXT COLLATE "C" NOT NULL DEFAULT '',
  created  BIGINT NOT NULL
);
CREATE TABLE assets_move_files (
  space_id TEXT COLLATE "C" NOT NULL REFERENCES assets_moves(space_id) ON DELETE CASCADE,
  path     TEXT COLLATE "C" NOT NULL,
  blob_id  TEXT COLLATE "C" NOT NULL,
  bytes    BIGINT NOT NULL,
  PRIMARY KEY (space_id, path)
);
CREATE TABLE attachment_store (
  id       BIGINT PRIMARY KEY CHECK (id = 1),
  store_id TEXT COLLATE "C" NOT NULL
);
CREATE TABLE attachment_sweep (
  id         BIGINT PRIMARY KEY CHECK (id = 1),
  seen_at    BIGINT NOT NULL,
  hold_until BIGINT NOT NULL DEFAULT 0
);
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
CREATE INDEX feedback_target ON feedback(to_kind, tenant_id, id DESC);
CREATE INDEX feedback_target_state ON feedback(to_kind, tenant_id, state, id DESC);
CREATE INDEX feedback_user ON feedback(user_id, id);
CREATE INDEX feedback_screenshot ON feedback(screenshot) WHERE screenshot <> '';
CREATE TABLE feedback_uploads (
  id      TEXT COLLATE "C" PRIMARY KEY,
  user_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  ext     TEXT COLLATE "C" NOT NULL CHECK (ext IN ('png', 'jpg')),
  bytes   BIGINT NOT NULL,
  created BIGINT NOT NULL
);
CREATE INDEX feedback_uploads_user ON feedback_uploads(user_id, created);
CREATE INDEX feedback_uploads_created ON feedback_uploads(created);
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
  fresh   BIGINT NOT NULL,
  client_key TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX drop_items_list ON drop_items(user_id, pinned DESC, id DESC);
CREATE INDEX drop_items_bytes ON drop_items(user_id, bytes);
CREATE INDEX drop_items_expires ON drop_items(expires) WHERE expires > 0;
CREATE UNIQUE INDEX drop_items_key ON drop_items(user_id, client_key) WHERE client_key <> '';
CREATE TABLE drop_prefs (
  user_id     TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  expiry_days BIGINT NOT NULL CHECK (expiry_days IN (0, 1, 7, 30))
);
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
CREATE INDEX account_deletions_next ON account_deletions(next);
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
CREATE INDEX todos_due ON todos(next_fire, user_id) WHERE next_fire IS NOT NULL;
CREATE INDEX todos_mail ON todos(mail_at, user_id) WHERE mail_at IS NOT NULL;
CREATE INDEX todos_pairs ON todos(user_id, space_id) WHERE space_id IS NOT NULL;
CREATE INDEX todos_open ON todos(user_id, sort_key, id) WHERE done_at IS NULL;
CREATE INDEX todos_done ON todos(user_id, done_at DESC, id) WHERE done_at IS NOT NULL;
CREATE UNIQUE INDEX todos_page ON todos(space_id, page_id, user_id);
CREATE INDEX todos_lost ON todos(lost_at) WHERE lost_at IS NOT NULL;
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
  expires         BIGINT NOT NULL DEFAULT 0,
  created         BIGINT NOT NULL
);
CREATE UNIQUE INDEX reports_open ON reports(to_kind, tenant_id, target_key) WHERE state = 'open';
CREATE INDEX reports_target ON reports(target_key, id);
CREATE INDEX reports_list ON reports(to_kind, tenant_id, state, due_at, id);
CREATE INDEX reports_space ON reports(space_id, to_kind, tenant_id, state, due_at, id) WHERE space_id <> '';
CREATE INDEX reports_person ON reports(person, to_kind, tenant_id, state, due_at, id) WHERE person <> '';
CREATE INDEX reports_expires ON reports(expires) WHERE expires > 0 AND held = 0;
CREATE TABLE report_owners (
  report_id TEXT COLLATE "C" NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
  user_id   TEXT COLLATE "C" NOT NULL,
  PRIMARY KEY (report_id, user_id)
);
CREATE INDEX report_owners_user ON report_owners(user_id);
CREATE TABLE report_entries (
  id        TEXT COLLATE "C" PRIMARY KEY,
  report_id TEXT COLLATE "C" NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
  user_id   TEXT COLLATE "C" NOT NULL DEFAULT '',
  category  TEXT COLLATE "C" NOT NULL,
  body      TEXT COLLATE "C" NOT NULL DEFAULT '',
  filter    BIGINT NOT NULL DEFAULT 0,
  sends     BIGINT NOT NULL DEFAULT 1,
  last_at   BIGINT NOT NULL,
  created   BIGINT NOT NULL
);
CREATE INDEX report_entries_report ON report_entries(report_id, id);
CREATE UNIQUE INDEX report_entries_once ON report_entries(report_id, user_id) WHERE user_id <> '';
CREATE INDEX report_entries_user ON report_entries(user_id, last_at) WHERE user_id <> '';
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
CREATE TABLE announcements (
  id         TEXT COLLATE "C" PRIMARY KEY,
  tenant_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  state      TEXT COLLATE "C" NOT NULL CHECK (state IN ('draft', 'scheduled', 'live', 'withdrawn', 'template')),
  name       TEXT COLLATE "C" NOT NULL DEFAULT '',
  name_key   TEXT COLLATE "C" NOT NULL DEFAULT '',
  kind       TEXT COLLATE "C" NOT NULL CHECK (kind IN ('general', 'warning', 'urgent')),
  color      TEXT COLLATE "C" NOT NULL CHECK (color IN ('blue', 'white', 'amber', 'red')),
  audience   TEXT COLLATE "C" NOT NULL CHECK (audience IN ('all', 'tenants', 'people')),
  conditions TEXT COLLATE "C" NOT NULL,
  reach_people  BIGINT,
  reach_devices BIGINT,
  bar        BIGINT NOT NULL DEFAULT 0 CHECK (bar IN (0, 1)),
  mail       BIGINT NOT NULL DEFAULT 0 CHECK (mail IN (0, 1)),
  bar_days   BIGINT NOT NULL DEFAULT 0,
  lang       TEXT COLLATE "C" NOT NULL,
  starts     BIGINT,
  ends       BIGINT,
  zone       TEXT COLLATE "C" NOT NULL DEFAULT '',
  publish_at BIGINT,
  published  BIGINT,
  bar_until  BIGINT,
  withdrawn  BIGINT,
  notice_id  TEXT COLLATE "C" NOT NULL DEFAULT '',
  rev        BIGINT NOT NULL DEFAULT 1,
  made_by    TEXT COLLATE "C" NOT NULL,
  sent_by    TEXT COLLATE "C" NOT NULL DEFAULT '',
  created    BIGINT NOT NULL,
  updated    BIGINT NOT NULL,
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
CREATE TABLE announcement_reads (
  user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  announcement_id TEXT COLLATE "C" NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
  read_at         BIGINT NOT NULL,
  closed_at       BIGINT,
  PRIMARY KEY (user_id, announcement_id)
);
CREATE INDEX announcement_reads_of ON announcement_reads(announcement_id);
CREATE TABLE announcement_mail (
  announcement_id TEXT COLLATE "C" PRIMARY KEY REFERENCES announcements(id) ON DELETE CASCADE,
  state           TEXT COLLATE "C" NOT NULL CHECK (state IN ('sending', 'stopped', 'done')),
  reason          TEXT COLLATE "C" NOT NULL DEFAULT '',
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
  reason          TEXT COLLATE "C" NOT NULL,
  detail          TEXT COLLATE "C" NOT NULL DEFAULT '',
  tries           BIGINT NOT NULL DEFAULT 1,
  again_at        BIGINT,
  at              BIGINT NOT NULL,
  PRIMARY KEY (announcement_id, user_id)
);
CREATE INDEX announcement_failures_again ON announcement_failures(announcement_id, again_at) WHERE again_at IS NOT NULL;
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
