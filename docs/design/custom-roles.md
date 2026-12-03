# Custom roles

An organisation makes its own roles, at two levels:

- **Organisation roles**: a named set of the organisation's permission keys
  (`tenant.*`), given to members or groups on top of their built-in role.
- **Space roles**: a named set of a space's permissions, chosen for a member or
  a group of a space where `owner`, `editor` and `viewer` are chosen today.

The foundations are in place since 3.6 (`internal/authz`, `roles`,
`role_grants`, `Store.SubjectOf`, `Subject.WithGrants`,
`auth.Service.RolesChanged`). This part adds the rules, the endpoints and the
pages. Nothing is released yet, so the schema is edited in place and there is
no migration.

## 1. What does not change

- The built-in roles stay code, not rows: site administrator, an
  organisation's `admin`, `member` and `viewer`, and a space's `owner`,
  `editor` and `viewer`.
- A custom role only **adds**. It never takes a permission away, and it never
  stands in for the built-in role: every member still has exactly one of
  `admin`, `member`, `viewer`. `roles.ceiling` stays reserved and unread.
- No key of an organisation reads or writes a space's content. That stays
  with the space's permissions and the audited view.
- Roles of the whole site (`scope = 'site'`) stay reserved: the store accepts
  them, no endpoint makes them.
- The personal home (the default tenant) has no custom roles of either level.

## 2. Organisation roles

### 2.1 The role

- `roles` row with `scope = 'tenant'` and the organisation's `tenant_id`.
- Name: 1 to 64 characters after trimming, unique in the organisation without
  regard to case, and never `admin`, `member`, `viewer`, `owner` or `editor`.
- Keys: any `tenant.*` key that is grantable (`authz.GrantableKeys`).
  An empty list is allowed (a role being prepared).
- Four keys are built-in only and stay the administrator's:
  `tenant.roles.manage` (§2.2), and the three that decide who signs in and as
  whom. `tenant.signin.manage`: a provider answers for the identities linked
  to it (a changed issuer signs in as anyone linked), and maps the provider's
  groups to administrators and to groups that hold roles.
  `tenant.mail.manage`: the sender carries the links and codes.
  `tenant.domains.manage`: the domains say whose addresses are the
  organisation's own, who joins by them and where they sign in. The first
  review signed in as an administrator through each path of the first; no
  rule per field is as sure as nobody else holding the key.
- At most 50 roles of each level per organisation (`409 role_limit`).
- An optional description of up to 200 characters (`roles.description`, new).

### 2.2 Who manages roles

- A new key **`tenant.roles.manage`**, behind the capability
  `features.customRoles` (a site setting in the allow / restrict / lock layers
  like the other capabilities; on by default).
- The key is **built-in only** (`authz.BuiltInOnly`): only the organisation's
  administrators (and the site's) make, change, delete and give roles. No
  custom role can hold it, so nobody can widen the role they hold.
- Reading the list of roles and who holds them: `tenant.users.read` (the
  people pages show a person's roles) or `tenant.roles.manage`.

### 2.3 Who may hold one

- A member of the organisation whose membership is active or suspended (a
  suspended one holds nothing until it is active again; `verify` already
  stops it), or a group of the organisation.
- A grant to someone who is not a member is refused (`InsertRoleGrant`
  already joins `tenant_members`). Removing a membership removes the
  person's grants (3.7, built).
- A person may hold up to 20 roles directly.

### 2.4 Nobody gives more than they hold

This is the rule the reviews look at first. It is one function,
`authz.Subject.Covers(tenant, keys Set) bool`: the caller holds every key of
`keys` in the tenant.

Every action that leaves another person (or the caller) with more keys in the
organisation goes through it, inside the same transaction as the change:

| Action | What must be covered |
|---|---|
| Give a custom role to a person or a group | the role's keys |
| Change a custom role's keys | the keys being added |
| Set a membership's built-in role (`SetRole`, bulk, invitation, join approval, IdP mapping set by hand) | the built-in role's keys |
| Add a person to a group that holds roles | the keys of the group's roles |
| Give a role to a group | the role's keys |

With `tenant.roles.manage` built-in only the first two rows hold today for
every caller who reaches them. They are still checked, so that the rule does
not depend on which keys happen to be built-in only.

The third row is the one that matters now: a person who holds
`tenant.users.manage` or `tenant.invites.manage` through a custom role must
not be able to make an administrator. Making or inviting an `admin` needs
every tenant key, which only an administrator has.

The same holds downwards: a caller who does not cover a person's keys in the
organisation cannot change that person's membership (role, state, removal),
end their sessions, remove their sign-in methods, or revoke their tokens.
`403 forbidden` with `reason: "outranked"`.

Adding **oneself** to a group that holds roles stays `403 takeover_required`
(built in 3.6).

### 2.5 Sign-in rules for holders

A person who holds any organisation key beyond what `member` holds is held to
the rules the organisation sets for its administrators:

- `passkeyRoles` naming `admin` also asks these people for a passkey.
- The step-up rules apply to the same routes whoever calls them (they are on
  the route, not on the role).

The rules about the account as the one acted on stay with the built-in role:
`IsAdminRole` is not widened (an SSO auto-link, the kept last administrator
and `local_admin_required` look at `admin` only). The emergency accounts stay
administrators.

### 2.6 Effects

- `auth.Service.RolesChanged` drops the cached subjects after a role's keys
  change, a role is deleted, or a grant is made or removed. A change to one
  person's grants drops that person only; a change to a role or a group's
  grants drops the people it reaches (`RoleHolders`), not everyone.
- API tokens and OAuth grants act with the person's current keys, as today.
- Deleting a role removes its grants (the foreign key) in the same
  transaction. The confirmation shows how many people and groups hold it.
- Every change writes an audit row: `role_created`, `role_changed` (keys added
  and removed), `role_deleted`, `role_granted`, `role_revoked`, each with the
  role's id and name and the subject.
- Making, changing, deleting and giving a role are high-risk
  (`docs/design/step-up.md`): they are in `highRiskRoutes` and `orgHighRisk`.
- None of the role routes is reachable under an emergency proof.

## 3. Space roles

### 3.1 The role

- `roles` row with `scope = 'space'` and the organisation's `tenant_id`: the
  organisation defines the roles, every space of it offers them.
- Keys: a subset of `space.read`, `space.write`, `space.members.manage`,
  `space.manage` that includes `space.read`.
- The same name rules and the same limit of 50.
- Managed with the same key, `tenant.roles.manage`.

Four permissions give few useful sets today (a moderator who edits and manages
members but not the space's settings; a member manager who cannot edit). The
level is built now so that a finer permission (comments, deleting, exporting)
is later one more bit and one more key, with the roles, the checks and the
pages already there.

### 3.2 How it is held

- `space_members.role` and `space_groups.role` hold either a built-in name or
  the id of a space role of the space's organisation. One role per member per
  space, as today.
- `role_grants.space_id` is removed: nothing holds a space role through
  `role_grants`.
- **Resolution** stays one read. Where a person's access to spaces is built
  (`ListUserAccess` and the single-space read), the query left-joins
  `roles r ON r.id = m.role AND r.scope = 'space' AND r.tenant_id = s.tenant_id`
  and takes `r.keys`, only while `Store.CustomRoles()` is true. A server with
  no custom role runs today's query.
- The join's `tenant_id` equality is what keeps one organisation's role from
  giving anything in another's space. A role id that matches no row gives
  **nothing** (the member is listed, with no permissions).
- The person's set is still the union of their own role and their groups',
  under the ceiling of their built-in organisation role (`viewer` reads only).

### 3.3 What the API says

A member's `role` is the stored value (a built-in name or a role id), and
`permissions` the names it gives. A person's own effective access, a union,
is named: the built-in role with exactly that set, else the id of a custom
role held with exactly that set, else `""` with the permissions listed.

`GET /api/spaces/{space}/roles` lists what may be chosen in this space: the
built-in three, then the organisation's space roles (id, name, description,
permissions). It needs `space.members.manage`.

### 3.4 Rules in a space

- **Owner stays a name.** A space keeps at least one `owner`; a custom role
  with all four permissions does not count as one, and is not the Git author
  rule's owner.
- **Nobody gives more than they hold**: a caller gives, changes to, or takes
  away only roles whose permissions they hold in that space. So a moderator
  (`read`, `write`, `members`) adds viewers, editors and moderators, and cannot
  add, change or remove an owner. `403 forbidden`, `reason: "outranked"`.
  An organisation administrator acting through `tenant.spaces.manage` is not
  bound by it (as today, and still never the owners).
- Takeover, transfer and `DemoteOwnerGroups` are unchanged.

### 3.5 Changing and deleting

- Changing a space role's permissions applies at once to every holder; the
  people it reaches are dropped from the access cache.
- Deleting a space role that is held needs `replaceWith` (`viewer` or
  `editor`): the rows are rewritten in the same transaction. Without it,
  `409 role_in_use` with the counts.
- A space moved to another organisation, or made personal, rewrites custom
  roles to the built-in role with the largest set they cover (`editor` when
  the role writes, else `viewer`), in the move's transaction.

## 4. API

Under `/api/admin/tenants/{tenant}`:

| Route | Key |
|---|---|
| `GET /roles` (both levels; `?scope=`) | `tenant.users.read` or `tenant.roles.manage` |
| `POST /roles` | `tenant.roles.manage` |
| `GET /roles/{id}` (with holders: people and groups, counts of spaces) | as the list |
| `PATCH /roles/{id}` (name, description, keys) | `tenant.roles.manage` |
| `DELETE /roles/{id}` (`replaceWith` for a held space role) | `tenant.roles.manage` |
| `PUT /roles/{id}/holders/{kind}/{subject}` | `tenant.roles.manage` |
| `DELETE /roles/{id}/holders/{kind}/{subject}` | `tenant.roles.manage` |

A person's page and a group's page list their roles from the same store read.
`GET /api/session` already carries the person's keys per organisation.

Errors: `400 invalid_role` (name, key, scope), `403 feature_off`,
`403 forbidden` (`outranked`), `403 reverify_required`, `404`,
`409 role_exists`, `409 role_limit`, `409 role_in_use`.

## 5. Web

- **Organisation console → Roles**: two lists (organisation roles, space
  roles) with holders counted; the built-in roles shown first, read only, so
  people see what each already holds.
- **The role editor**: name, description, and the keys as a checklist grouped
  by area (people, groups, spaces, data, sign-in, settings), each with its
  one-line description from the registry, in both languages. A key behind a
  capability the organisation does not have is shown disabled with the reason.
  Space roles show the four permissions.
- **Holders**: add people and groups by search; remove.
- **A person's page and a group's page**: their roles, add and remove.
- **A space's members**: the role picker lists the built-in roles, then the
  organisation's.
- Every screen is checked at 375 px and 768 px: the lists are narrow rows, the
  checklist is one column, no horizontal scroll.

## 6. Order of work

One pull request for the milestone, reviewed part by part on the branch:

1. Organisation roles on the server: the key, the capability, the rule of §2.4
   on every path, endpoints, audit, step-up, tests on both databases.
2. Space roles on the server: schema, resolution, the rules of §3.4, the
   endpoints' `scope=space` half, deletion with replacement, moves.
3. Web: the pages of §5.

## 7. Where the reviews will look

1. A holder of `tenant.users.manage`, `tenant.invites.manage`,
   `tenant.groups.manage` or `tenant.bulk.run` through a custom role reaching
   administrator: by role change, invitation, join approval, a group that
   holds roles, bulk actions, or by acting on an administrator's account.
2. A role of organisation A giving anything in B (grants, groups, space
   members after a move).
3. A stale cache after a revoke or a narrowed role.
4. A deleted or unknown role id on a space member giving anything.
5. A moderator removing or demoting an owner, or leaving a space with none.
6. The capability turned off while roles exist: the roles stop giving
   anything (the subject builder drops them) and come back when it is on.
7. Reading a person's grants inside a store transaction that also reads
   settings (never).

## As built

### Step 1: organisation roles on the server

Only where the build differs from the text above.

- **`?level=` is the filter of the list, not `?scope=`.** `scope` is the request's acting scope on
  every route (`PetalBook-Scope`, or `?scope=tenant:<id>`): a list asked with `?scope=space` is a
  `400` of that rule. The body of `POST /roles` keeps `scope`. The list answers the built-in roles
  and the limits beside the roles, and a role carries `keys` (the organisation's level; the
  spaces' level will carry `permissions`).
- **Reads ask `tenant.users.read` alone.** `needsAny` takes keys of one feature, and the two keys
  differ in it; whoever holds `tenant.roles.manage` (built-in only) holds `tenant.users.read` too.
  The two reads declare `features.customRoles` on the route, so they answer `403 feature_off` as the
  writes do.
- **20 roles held directly are counted in one organisation**, not across a person's organisations:
  an administrator cannot see the others, and the other's roles are not theirs to count.
- **The rule is asked on more paths than the table lists**, by the same function and in the same
  transaction (or, for an invitation, where it is written): making a role (all its keys), taking a
  role back and deleting it (its keys: taking keys away from someone is not for who does not hold
  them), taking a person out of a group that holds roles and deleting such a group, an invitation
  that names such a group (read in the transaction that inserts the invitations), a provider's
  `groups.adminGroups` (an administrator's keys) and a newly mapped synced group that holds roles,
  and designating an emergency account. The account paths of 2.4's last paragraph (sessions, sign-in
  methods, tokens, the account) ask it at the route (`heldAccount`, `refuseSiteAdminOwner`) and, for
  `UpdateUser` (which also serves the bulk actions and the deletion's first step), in the
  transaction; they need a site key already, and a caller who holds only part of an organisation's
  keys with a site key is a site role, which no endpoint makes and whose scope does not see accounts
  that belong to an organisation, so these checks stand behind the scope.
- **"Member" is a role with a key.** Inviting, approving or setting `member` asks for
  `tenant.spaces.create`, as the table says: a viewer who manages people through a custom role
  makes viewers only.
- **A refusal before anything is told.** `PATCH …/members/{id}` asks the rule before its other
  answers (`owns_spaces`, `last_admin`), so nothing of a person the caller outranks is told; the
  transaction asks it again.
- **Nothing is read while no custom role exists.** The downward checks read the person's keys only
  while `Store.CustomRoles()` is true: without a role, whoever reaches the act holds every key of
  the organisation. The flag is looked at again from the database at most every 30 seconds while it
  is false (`Store.RefreshCustomRoles`, called where the session cache loads a person), so a role
  made by a second process on the same database is seen; the cached subjects of that process catch
  up within the cache's time to live.
- **The capability is asked in the subject builder only**, through a gate the store is given
  (`Store.SetRoleGate`); a transaction reads the stored roles whatever the gate says (it never reads
  the settings). When a setting of a tenant changes (`settings.Service.OnInvalidate`), the cached
  subjects of that tenant's members are dropped (all of them for the site layer), while some role
  exists. A rule with dates that starts or ends is told the same way by the server that watches the
  boundaries; another process sees it within the cache's time to live.
- **Cache drops are targeted**: `auth.Service.RolesChangedFor(ids…)` with the people a change
  reaches (`store.RoleReach`: holders and the members of the groups that hold it, read in the
  transaction of the change). `RolesChanged()` (everyone) is left for tests.
- **Schema.** `roles.name_key` (the name folded, as a group's) carries the case-insensitive
  uniqueness; `roles.description` is new.

### Step 2: space roles on the server

Only where the build differs from the text above.

- **Where a stored space role becomes permissions.** `store.ListUserAccess` (the cache fill) and
  `store.MemberStanding` (what a credential's owner may still do) left-join `roles` only while
  `Store.CustomRoles()` is true; without a role they run the statements they ran before (a test
  records the SQL and counts one statement, with no look at `roles`). The row carries `Perms` (the role's
  set, before the ceiling) and `Custom`. The feature gate is **not** asked in the store: the cache fill
  (`spaces.cellsOf`) asks `Store.RolesOn` once for each organisation of a custom role it read, before it takes
  its lock, and gives nothing for a role of an organisation without the feature; `MemberStanding` asks the
  gate only outside a transaction (`rolesGate`). Inside a transaction every stored role counts, as for
  organisation roles. The "single-space read" is the same cache: there is no other read of one space's role.
  Lists that name an effective role (members, the people who reach a space, a group's spaces) load the
  organisation's space roles in one query (`Manager.RoleSets`, at most 50 rows, none while no role exists).
- **Naming** (3.3) has one exception to "the built-in role with exactly that set": the `owner` name is given
  only when the owner role itself is one of the roles held (`cellOwner`), so a custom role of all four
  permissions is named by its own id (3.4: it does not count as an owner). A cell stays 24 bytes: the ids of
  the custom roles that name the union and the direct set are small numbers into a table of the manager
  (`roleTable`), 0 for none.
- **A change of the feature drops the cached lists**: `Manager.RolesGateChanged(tenant)` is called from
  `auth.Service.settingsChanged`; it drops everybody's list only when a cached list holds a custom role of
  that tenant (`customIn`, set whether the role gave anything or not, so that turning the feature back on
  reads the lists again).
- **The rule of 3.4 is `spaces.Manager.checkRoles`**, run inside the change's transaction after the space is
  locked: it validates what is given (`store.SpaceRolePerms`: a built-in name, or a space role of the space's
  own organisation, never in a personal space or the default tenant; on PostgreSQL the role's row is
  share-locked, and the role's deletion locks it first) and, for a caller who is a member of the space,
  covers given and taken roles (`store.CoverSpaceRoles`, which reads the caller's permissions in that
  space with the cache's own rule, ungated). With no custom role in the process nothing is read. Leaving
  oneself is exempt. In a batch a row that is refused is `forbidden` (outranked) or `invalid`, the others go
  on.
- **No invitation names a space** in this codebase (an invitation names groups, and what a group holds in
  spaces is the rule of joining it, which is unchanged); and **no path moves a space to another organisation
  or makes it personal**, so §3.5's rewrite has nothing to hook into. The one way a stored id can be left
  with no role is a space put back from the recycle bin after its role was deleted:
  `store.DropDanglingSpaceRoles` rewrites those rows to `viewer` in the restore's transaction. Anything else
  that holds an id with no role (a row written behind the API) gives nothing, by the join.
- **Deleting** a space role is `DELETE …/roles/{id}?replaceWith=viewer|editor` (a query parameter: a body on
  a `DELETE` is not safe through proxies); the counts of `409 role_in_use` are `members`, `groups`,
  `spaces`. The holders are listed by `GET …/roles/{id}` one row for each space.
- **The list** has both levels without `?level=`, and carries `spaceBuiltIn` beside `builtIn`. A space role
  says its `permissions` (the short names) beside its `keys`, and `people`/`groups`/`spaces` are its holders in
  spaces. The personal home has no roles of either level (`CreateRole` refuses its id).
- **`GET /api/spaces/{space}/roles`** also says whether each role is `assignable` by the caller, and offers
  the built-in roles only while the capability is off.
- **Texts.** A notification of being added to a space and the `roleName` of the audit rows of a group's role
  say the role's name, not its id.

### After the second review

- **An administrator outside the space gives no role that manages it.** Through
  `tenant.spaces.manage` (not a member), giving, changing or taking a role that
  holds `space.manage` is `403 takeover_required`, as the owner role already
  was: a helper given every permission would otherwise make the administrator
  the owner with no takeover written down. Such roles are listed
  `assignable: false` to them.
- **A tenant's secret goes with its service's key.** `mail.password` needs
  `tenant.mail.manage` and `captcha.secret` `tenant.captcha.manage`, besides
  the route's key, to set or clear.
- A change of the capability moves the lists' generation even when no cached
  list holds a custom role yet, so a list being read at that moment is not kept.
- Known and left: a `viewer` who holds `tenant.settings.write` through a role
  can set `domains.joinRole` to `member` (it never reaches administrator).

### Step 3: the web pages

Only where the build differs from §5.

- **Where the pages are.** Roles is a section of the organisation's console (`/admin/t/<id>/roles`, or `/admin/roles` for
  the person's own organisation): its entry is offered only in an organisation's console, while
  `features.customRoles` is on and the person holds `tenant.users.read` (or `tenant.roles.manage`); a link to it
  otherwise goes to the people. Both levels are on the one page, each with the built-in roles first (read only, the
  organisation's open to show the keys they hold), then the custom ones with how many hold them. Opening a role is the
  editor, a dialog on a computer and a sheet from the bottom on a phone (the same component as the add dialogs); someone
  who may only read sees it with nothing to change. Writes are for `tenant.roles.manage`.
- **The editor.** The organisation keys are a checklist by area (people, groups, spaces, data and audit, sign-in,
  settings), one column in a narrow container and two in a wide one (container queries on the dialog, not the
  viewport). The keys are the registry's (`api/generated/registries.json`) without the built-in-only ones; a key behind
  a feature the organisation lacks (read from the organisation's settings) is disabled with the feature's name, and can
  still be unticked when the role holds it. The one-line texts are in `i18n/roles` in both languages; a test fails when a
  key of the registry has no text in either, or no area. A space role shows its four permissions, `read` ticked and
  disabled. A name the server refuses (`role_exists`, `invalid_role`) is told at the name, the others (`role_limit`,
  `outranked`) in the dialog.
- **Holders** are listed in the editor of an organisation role (people, groups), with a search of the organisation's
  members (`GET …/members?q=`) and groups (`GET /api/admin/groups?q=`) to give it to more, and "take back".
- **A person and a group.** An organisation's console has no page of a person (the account is theirs), so a member's
  roles open from the "Roles" item of the row menu of the members list; the page of a person, where the console is the
  person's own organisation's, has a Roles tab. A group's dialog has a Roles section. Both read the organisation roles
  they hold, and add or take back with `tenant.roles.manage`.
- **Deleting** asks with how many hold the role; a space role that members or groups of spaces hold needs the choice of
  viewer or editor before the button works. If the server says `role_in_use` (the role was taken up since the list was
  read) the choice appears with the counts it sent.
- **A space's members and groups.** The role picker is one select: the built-in roles, then the organisation's space
  roles in a second group (only when it has any), read from `GET /api/spaces/{space}/roles` by whoever manages the
  members. A choice with `assignable: false` is listed disabled with the reason; the same options are in the add dialogs.
  A member whose role is the id of a custom role shows its name. Someone who may not read the list has no names: the role
  is shown as "Custom (Read · Edit)", from the `permissions` of the member. `403 forbidden` with `reason: "outranked"`
  (the client no longer takes it for the refused-origin notice) and `takeover_required` have texts of their own.
- **Step-up** needs nothing in the pages: the role writes answer `403 reverify_required` and the app's one dialog
  verifies and sends the request again. The fixtures ask for it on the same routes.
- **The three gaps the first web part worked around are closed on the server.**
  - *The roles a person or a group holds* are one read, `GET …/roles?heldBy=user:{id}|group:{id}`
    (`store.RolesHeldBy`: two statements by the index on the grant's subject, however many roles there
    are). It lists organisation roles only, with `direct` and, for a person, `viaGroups`, so a role held
    only through a group is shown read only ("Through Team") and cannot be taken back from the person's
    own page. A subject of another organisation, or unknown, is an empty list. The person's and the
    group's sections read it beside the list of all roles (for what may still be added); the request
    for each role, and the cap of 200 holders with its notice, are gone.
  - *A custom space role's name* comes beside its id (`roleName`, `directRoleName`, `effectiveRoleName`;
    absent for a built-in role) in the Space, the members and groups of a space, a group's spaces and the
    people who reach a space. It is read with what the role gives: the cache fill's join takes `r.name`
    with `r.keys` (nothing added while no custom role exists), the lists take it from the one read of
    the organisation's space roles that they already made (`store.SpaceRoleDef`). The access cache
    keeps the name beside the role's number in its table, and renaming a space role reaches the same
    people as changing its keys, so no cell keeps an old name. Everyone who sees the members list sees
    the name; "Custom (Read · Edit)" is left only for a union of roles that no single role holds, and a
    role that no longer exists is "Custom role".
  - *The contract is recorded*: the suite makes an organisation, its roles of both levels, their
    holders and a space role held in a space, so the routes are in `recorded/shapes.json` and no longer
    listed as unrecorded.

### After the last review

Passed. Fixed from its notes: a group a person is in twice is listed once in
`viaGroups`; a batch row naming a role that manages the space, asked by an
administrator outside it, is refused alone; the holder counts in the editor
follow a change.

Known and left:

- A fill of the access cache that read a role's old name just before a rename
  can show the old name until the next fill. Display only.

### A space role in use is not given the management of a space

An administrator who is not a member of a space may not give a role that holds `space.manage` there (`ErrTakeover`);
taking the space over is the one recorded way. That left a side door: give a helper a space role without
`space.manage`, then edit the role to add it. An edit that makes a space role gain `space.manage` (it did not hold it
before and would after) is therefore refused while any member or group of any space holds the role: `409 role_in_use`
with a message of its own. `ChangeRole` checks it in the transaction that updates the role, after locking the role's
row (the same lock a deletion takes, which a member being given the role waits for), reading the role's use with the
counts a deletion reads (indexed), and only when the edit adds the key. Removing `space.manage`, renaming, adding the
other keys and adding `space.manage` to a role nobody holds stay allowed; the last is safe because giving the role
afterwards meets the takeover rule with its keys as they are then. Roles of the organisation's own level are not
concerned: they cannot hold `space.manage`.

A space in the recycle bin is not counted: its members are kept with the bin and come back with their roles when it
is restored, whatever the role holds by then. Whoever restores a space as an administrator may name its owner in the
same step, which is recorded, so this gives them nothing they do not have.
