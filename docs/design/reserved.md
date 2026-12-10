# Reserved: public publishing, tables and multi-region redundancy

## 14. Reserved: public publishing

Planned whole on 2026-12-10 (5.11): the contract is "Public pages" in Core's
`docs/api.md`. The conventions below still hold.

Part A (the pages this server serves) is built, in `internal/pubsite`:

- **Which pages are public** is the page's own header (`publish`, `slug`),
  changed only by `Space.SetPublic` (Core); a save keeps what the file has, and
  a creation and an import drop `publish`. The server keeps the order they were made public in
  (`public_pages`, which also holds each page's slug in effect, and
  `public_redirects` for slugs given up) and the space's public name
  (`space_publish`, unique on the site, with an administrator's takedown). The
  settings are the `publish` section of the space's `space.yml`.
- **The publish store** (`DATA/published/<space>/`) holds HTML only, one file
  per page named by the hash of its slug, the index (the home page or the list),
  a `sitemap.xml` while the space asks to be indexed, an empty marker file for
  each attachment a public page refers to, and a manifest of what was
  rendered from which revision. It is derived: delete it and the next pass makes
  it again. A commit of the space (the committer's, and the pushed commits of a
  space that follows a remote, through `Space.OnCommitted`) and any change a
  route makes queue the space; the pass renders only what changed (the page's
  revision, the pages it links to by ID, the settings), after a short wait that
  merges a burst of saves. Making a page public renders it before the call
  answers.
- **A reader opens no space.** The row of the public name, one stored file, and
  for an attachment `Manager.OpenPublicAsset` (the bucket, the attachment
  repository or the directory on the disk, never `Acquire`). A space with public
  pages is never evicted.
- **Addresses** are made from the tenant's public URL in one place
  (`Service.BaseURL`), so a tenant with a host of its own (§16) changes that
  place only. The pages' own links are rooted paths, which work on either host.

Originally not being done. The goal is to publish chosen pages publicly, with a
choice of publishing targets:

- **Served directly by this service**: read-only pages, no sign-in needed, with
  addresses of the form `/p/<space>/<slug>`.
- **GitHub Pages**: generate static HTML for the selected pages and push it to a
  public repository.

The conventions to be kept from now on for this:

- The header keeps a `publish` field; when it is absent or `false`, the page is
  never made public.
- The header keeps a `slug` field as the public address; when it is missing, it
  is generated from the title.
- Links between pages are a relative path plus the target's ID (for the form see
  the 2.4 contract in [phase-2.md](milestones/phase-2.md)), and on publishing they are
  replaced by public addresses according to the ID. A link to an unpublished page
  degrades to plain text, and does not leak anything beyond the title.
- Attachments are referenced by relative path, and the address carries no token,
  so that on publishing they can be copied unchanged to the public target.
- The rendering of Markdown to HTML needs an implementation that does not depend
  on the editor, shared by the server and static generation.
- `space.yml` keeps a `publish` section, recording the publishing target and the
  theme.
- Publishing is an explicit action of the space owner, and the UI clearly shows
  which pages are currently public.

## 15. Reserved: tables

Not being done for now. The plan is, apart from documents, to make **tables**
another kind of content in a space: a complete spreadsheet (rows, columns,
types, sorting and filtering), not a Markdown table in the body of a document,
and not the view in [editor-and-frontend.md §8.4](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/docs/design/editor-and-frontend.md#84-folder-view) that
"lays out the pages of a folder as a table".

Direction (to be refined when the time comes):

- **A table is a file in the space**, and like a page it follows Git: it has
  history, can be compared, and can be viewed directly in the remote repository.
  The data uses a row-based plain text format (CSV is preferred, one record per
  line, so changing one cell touches only one line), and the column definitions
  (name, type, options, width, order) go in an accompanying description file or
  in the file header, not mixed into the data.
- **At the same level as pages**: it appears in the folder tree, lists, search,
  recent, and tags; it has its own ID, its address is located by ID like a page's,
  and renaming and moving do not affect the links pointing to it.
- **Editing goes through the same save flow**: drafts, commits, the `baseRev`
  conflict check, and remote sync. When several people change one table at the
  same time, conflicts are judged per row and per cell, not for the whole file.
- **Pages can reference tables** (embed a view or link to it), and on publishing
  the same rules of [reserved.md §14](reserved.md#14-reserved-public-publishing) apply.

The conventions to be kept from now on for this:

- **"Page" is not the same as "content in a space".** Everywhere in the API and
  the index that lists content (page summaries, search, folder counts), it must
  be possible to add a kind field later; it is not added now, but the frontend
  must not assume that every item in a list is a Markdown page. The `type` that
  already exists in the page summary is the page type
  ([data-model.md §3.3](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/docs/design/data-model.md#33-organization)), and is not used to express the kind.
- **The format and allocation of IDs are common to all kinds**, and an ID in one
  space is unique across all kinds.
- **Addresses go by ID, not by kind**: `/s/<space>/p/<id>` can later open any
  kind; no separate set of addresses is created for tables.
- **Files other than `.md` are for now only attachments** (`GET …/files/…` gives
  them as they are). When some extension becomes a table in the future, it will be
  read and written through a dedicated interface like `.md`; so attachments are
  placed only under `assets/`, and it is discouraged to scatter data files in
  folders and rely on them being treated as attachments.
- **The layer of commits, log, undo and sync knows only paths, not content** (the
  `txn` of 1.3 is already like this, and the attachments of 1.4 also go through
  it). A new kind only needs to add its own read/write and index on top of it.
- **The parts of the save flow that depend on the body format must be kept to the
  side**: a draft stores "header + body", which is the shape of a page; the state
  machine itself (version number, `prev`, commit, conflict) does not depend on
  it, and should be reusable when content of another shape comes along.
- The name `tables/` under `.petalbook/` is reserved.

## 16. Reserved: redundancy across regions

Not being done for now. The first deployment is one server with a daily
off-site backup (owner, 2026-12-10); the primary and standby of 5.17 come
later. Beyond that the owner wants room for **several regions**: a standby in
another region, and organisations whose data stays in one region (for
example one region in mainland China and one outside it). Each region is
still one primary at a time ([overview.md §1](overview.md#1-goals-and-non-goals)):
regions are not active-active over the same data.

The conventions to be kept from now on, so that this needs no change to the
shape of the data:

- **Every key is a random text ID, never a counter.** Two regions, or a
  primary and a standby after a split, must be able to create rows without
  asking each other. No new table uses `AUTOINCREMENT`, `SERIAL` or an
  identity column; IDs from outside (GitHub installation numbers) stay
  attributes, not keys.
- **Time is stored as UTC milliseconds**, and ordering never relies on two
  machines' clocks agreeing: anything that must be ordered across machines
  carries its own sequence (a version number, a `prev`), as drafts and
  commits already do.
- **A server process has a node name**, and work that one process does for
  everyone (jobs, timers, sweeps, the mail outbox) records which node holds it
  and until when, as jobs already do with `runner` and `lease_until`. New
  background work takes the same lease shape rather than assuming it is the
  only process.
- **Writes outside the state database are fenced.** A push to a remote, a
  write to a bucket or a mail send that follows a state change happens only
  while the process still holds its lease, so a fenced-off old primary cannot
  act after failover. New code that writes outside the state database is
  written so that one lease check can later be put in front of it (one
  place per kind of write, not writes scattered through handlers).
- **A tenant has one home region.** Everything a tenant owns (its rows, spaces,
  attachments, bucket objects, mail) lives in that region. Today every tenant's
  home is the only region; a `home_region` attribute is added when a second
  region exists. Until then no feature may join one tenant's content with
  another tenant's on a hot path, and site-wide views (the admin overview,
  site search) read per-tenant summaries, so that they can later be gathered
  from several regions.
- **Site-wide singletons are per region.** Settings that describe the machine
  (the site bucket, storage pressure, the data directory, the public URL) are
  kept apart from settings that describe the site's policy, so that a second
  region gets its own copy of the first kind and shares the second.
- **Addresses come from the tenant's public URL**, never from a site-wide
  constant, so that a tenant can later be served from its own region's host.
  Links in mail, webhooks, OAuth callbacks and published pages follow this.
- **Tokens and cookies name nothing about the machine that issued them.** A
  session, API token or OAuth grant is checked against the state database
  only, so that it keeps working on the standby after failover.
- **Moving a tenant between regions is a planned action, not replication**: it
  reuses the moves between tenants of 5.14 and the storage moves of 3.5, so
  those keep working on whole tenants, not only single spaces.
  As built (5.14 part 3): a space's move between tenants is one transaction on
  the state database (`store.MoveSpaceTenant`: the row, what is counted, the
  people, the audit row and the notices), and everything that follows it (public
  pages off, the webhook for the new address, a storage move to a place the
  target allows, files outside the database) is decided from the rows as they are
  and may be done again, so a job taken up after a crash, or by another region's
  runner, does what is left and nothing twice. A merge is the same move run for
  every space of a tenant in phases that each read what is left. Anything a
  region move adds that lives outside the state database goes behind the same
  lease check as the other writes of this section.

Related: 5.17 in [milestones/phase-5.md](milestones/phase-5.md).
