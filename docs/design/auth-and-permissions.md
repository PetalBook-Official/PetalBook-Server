# Sign-in and permissions

## 6. Sign-in and permissions

### 6.1 Sign-in methods

| Method | Notes | Phase |
|---|---|---|
| Local account | Password. The first start creates an administrator, people are added by invitation link, and registration is closed by default | 1 |
| OIDC | authcore `oidc`, keeping Rackbook's configuration shape | 1 |
| passkey | authcore `passkey`, can be bound to both local and external accounts | 2 |
| SAML | authcore `saml` | 2 |

The administrator can configure which methods are enabled. One account can have
several at once (email plus password, Google, GitHub, Microsoft, ...), and bind
and unbind them at any time. Besides the preset templates, the site
administrator can also add any OIDC / OAuth 2.0 provider (decided by the owner
on 2026-11-23, done in 3.6, see the 3.6 contract in
[phase-3-autonomy-and-providers.md](milestones/phase-3-autonomy-and-providers.md)).

An account's email address is its UPN, unique on the server. Behind the layered
setting `accounts.multipleEmails` (on by default) an account may have several:
each is unique on the server and held by the same rule (an address another
account holds verified cannot be added; one held only unverified goes to
whoever proves it first). Any address the account holds verified signs in and
resets, and (once the organisation part of 3.6 lands) will meet an
organisation's domain requirement, which calls `HasVerifiedEmailIn`; the
primary one is the UPN and gets the notices. A new address counts only once its link is followed,
only a verified address can be made primary, and the primary cannot be removed,
nor the last address that signs in when the account has no other way in. The
first address an account proves is its primary one. A new primary address typed
in the profile waits unverified, and the old one, if it was verified, stays on
the account and goes on signing in. An account has at most 10. Access given to
an address (a space, group or organisation batch) goes only to the account that
holds it verified, and nobody is told who only typed one. The setting belongs to the server and to each organisation: off for an
organisation, its sessions cannot add or change addresses, while signing in
follows the server's value (off there is off everywhere), because an account is the person's and not an
organisation's. Turned off for the server, the extra addresses are kept but
unused. See docs/api.md, "More than one email address".

### 6.2 Roles

- **Instance level**: administrator, member.
- **Space level**: owner, editor, read-only.
- **Private space**: one is created automatically for each user, and only that
  user is a member.
- **The administrator can see everything** (the owner's decision of
  2026-11-22, replacing the earlier "the administrator cannot see other
  people's private spaces in the UI and API"): the administrator can view and
  manage all spaces on the server and the content in them. The reason is that
  this could never keep out someone with access to the server's disk, so making
  it invisible was only an illusion. Real secrecy from the administrator relies
  on the encrypted space below. Until 1.7 is implemented, the API still has the
  old behavior.
- **Reserved: encrypted space.** Content is encrypted and decrypted in the
  browser. The server and the repository hold only ciphertext, so the
  administrator physically cannot see it. The costs must be stated: server-side
  search, history comparison, server-side rendering and password recovery
  cannot be done, or need another approach. Not done now, but two things are
  held to: permission checks do not assume the server can read the body, and
  the page read and write API can later be swapped for a form where "the body
  is ciphertext".
- **Reserved: custom roles.** Besides the built-in owner, editor and read-only,
  roles can later be defined by the admin, each made of a set of permissions
  (view, edit, delete, manage members, manage sync and import, and so on). So
  permission checks are written from the start as "does this person have
  permission X on this space". A role is only a set of permissions, and role
  names are not compared all over the code.
- **Shared space**: members can be users or groups.
- **Open to an organisation** (sharing, first part): a space of an organisation
  may be open to everyone who stands in that organisation, for reading or for
  editing (`spaces.open_to`, for whom, and `open_role`, empty, `viewer` or `editor`). It only adds to
  what a person holds directly or through a group, and never gives `members` or
  `manage`. Standing means an active membership of an organisation other than
  the default tenant; an organisation viewer reads at most. Personal spaces and
  spaces of the default tenant are never open to an organisation.
  - Changing it takes `members` on the space (giving or taking editing also
    takes holding `write` as a member). An administrator of the organisation
    who is not a member may only narrow; widening is a takeover first.
  - `sharing.maxOpen` and `sharing.maxEdit` (site and tenant, tighten only) and
    `sharing.spaceDefault` (the value of a new space; may be locked) are applied
    when permissions are read. The stored choice is never rewritten.
  - An open space enters nobody's list, search, notifications or export of all
    until they add it (`space_prefs.added_at`, at most 1,000).
  - Reading is allowed by the URL to everyone it is open to, and leaves no view
    record: it is not an administrator's view.
  - Cost: each open space's choice is kept in one map, loaded whole on first use
    and refreshed after every change of it (a failed refresh drops the map); a
    person's organisations and added spaces are cached with their memberships. A
    warm permission check makes no query.
  - Moving a space to another organisation ends its sharing. A space restored
    from the recycle bin has the same choice again, and those who had added it
    have it in their list again.
- **A page that people without an account edit** (Core's docs/api.md, "Editing
  without signing in"; `internal/spaces/guests.go`, `internal/api/guests.go`).
  Off until `sharing.guestEdit` is turned on; while it is off it costs no row and
  no query.
  - A guest is the pass of a link with a random id in it. They change the text of
    the page and nothing else, never one on the public site or in a space that
    follows a repository, and each of the two ends it at once.
  - What they type is stored first (`guest_drafts`) and written into the page by
    `SweepGuestTexts`, through the save every other change goes through. The
    access is asked under the space's lock right before, and every change of the
    access takes that lock after its commit: once it is answered, nothing of a
    guest is written any more.
  - No text is dropped. One that cannot be merged, or whose writer may not write
    any more, is held for 30 days for the people who can edit the page. A limit
    refuses a new text, or lets a stored one wait; it never deletes one.
  - A text is marked before it is written and deleted after. One found with the
    mark after a crash is done when the page has it, and held otherwise; it is
    never written a second time.
  - A guest adds no picture of another host and adds or changes no diagram:
    either can make every reader's browser ask another host
    (`internal/api/guestimages.go`, which counts too many rather than too few).
  - The limits stop a page before its space and a space before the site. A guest's
    address is in `guest_log` and in no other place.
- **A whole space by its link** (the contract is "A whole space by its link" in
  Core's docs/api.md): `spaces.open_to = 'signedIn'` lets in everyone with an
  account who opened the space's link (`share_links` and `page_openers` with
  `page_id` empty). Never without an account.
  - It is no part of what a person has in a space. Whoever asks for a person's
    permissions gets them without the link; a caller that lets such a person in
    says so (`spaces.WithLink`). Of the routes only those marked `byLink` do, and
    for the others there is no such space: a route added later is closed until it
    is marked, and entered in the table of `TestEveryRouteOfASpaceOpenByItsLink`.
  - The organisation's own people have the general access and nothing more by the
    link; who is suspended there has nothing.
  - The settings' limits, the link's end, a takedown and a disabled space are
    applied when it is asked, from memory. A new link, a block or another choice
    refreshes one entry of the map of open spaces or one person's; nobody else's
    is dropped.
  - A change by the link costs from a budget (`linkCosts`) where the space takes
    the place of the page, and stops at 90 % of a quota.
    What is of more pages than an hour's budget is for is refused as that.
  - Nobody loses unsaved text by it: deleting a page removes only the draft of
    whoever deletes it (for members too), and a restored space brings back the
    drafts of everybody who still has an account.
  - Not by link: tokens, OAuth grants, MCP, device copies, views as a person, and
    sessions for one organisation only.
- **One page, to read** (sharing, second part; the contract is "Sharing one
  page, and links" in Core's docs/api.md): a page may be open to its
  organisation, to people with an account who have its link, or to anyone who
  has it (`page_sharing`, `share_links`, `page_openers`).
  - It never adds to what a person may do in the space. `/api/shared/…` and
    `/api/links/…` are the only routes that ask it, and one table test calls
    every route as a person with a link and as nobody signed in: a new route
    fails it until it is entered.
  - The access is decided in one place, `spaces.PageAccess`, at each request:
    the stored step, then `sharing.maxOpen`, a takedown, the end of the link, a
    block. A warm check makes no query, and opening a page inside its space asks
    nothing of it. Whatever changes the answer drops what is cached of the space.
  - The key of a link is in the body of one request. The server keeps its
    SHA-256, and the key sealed with the secret key to show the link again;
    without a right key there is one answer whatever the reason.
  - A person without an account holds a pass: a cookie for the one page's path,
    with the link's id and a MAC. It is no session, and it is asked again whether
    the link still opens.
  - A link, of a page or of a space, may have a password. `share_links.pass_hash`
    is argon2id as an account's password is, and nobody can read it again.
    `pass_rev` is drawn anew when the password is set, changed or removed; it is
    part of a guest's pass and of the row in `page_openers`, so an earlier
    opening ends with it, as with a new link. Only who has the page by the link
    alone is asked: not members, not people added by name, not the
    organisation's people where the page is open to them.
    - Wrong and missing have one answer, and nothing of the page is in it. A wrong
      key is answered as before, without a look at the password.
    - Tries are counted for the link with the address, for the address and for
      the link. These passwords have a hasher of their own, two at a time, so
      guesses at a link neither fill the memory nor hold up signing in.
    - A page on the public site has no password: each refuses the other.
  - What such a reader gets is written anew: no destination in the text names
    anything of the space, and a file is sent only when the page's text uses it.
  - The public site is a switch of the step "anyone", not a second access. When
    access widens, the row is written before the commit that publishes, and is
    taken back if that fails; when it narrows, the row is first as well, so a
    failed commit never leaves a link open.
  - The sharing ends with the page, so what it gave the author of an unsaved draft
    is written on the draft in the same transaction (`drafts.shared`). Only that
    lets them have their own text back from `/api/shared/…`; who was shut out
    before the page was deleted gets nothing.
  - `members` chooses `members` and `organization`; a link step needs `manage`.
    An administrator who is not a member may only take access away.
- **People on one page, and editing with an account** (sharing, third part; the
  contract is "People added by name", "Editing a page that is shared" and
  "Editing in the space" in Core's docs/api.md): a page may have people of its
  own, who read or edit it (`page_shares`), and addresses that were invited
  (`share_invites`); its organisation and its link may give editing too.
  - An invitation gives nothing. The right is made for the account that accepts
    it and holds the address, verified; an address that is not a colleague's
    shown one is always invited, so the answer never says whether it has an
    account.
  - The same function decides (`spaces.PageAccess`), at each request, for
    somebody from outside and for a member who only reads the space. The routes
    a page can open to the latter are a list of four (`pageEditRoutes`).
  - A draft of such a person is asked about again right before it is written, by
    a commit or by the sweeper: a right that was withdrawn is not used once more
    by text that was typed earlier.
  - Somebody from outside the organisation who edits by a link only has a budget
    of changes and bytes, on the page, over all pages and in the space. It is
    kept in memory, as the other limits of requests are. People of the
    organisation and people added by name have none, but nobody from outside can
    use the last tenth of a quota. The title can be changed only by people who
    were added by name.
  - A target that was hidden from the editor comes back as its code and is put
    back before the text is saved. A code the page does not have, or a file that
    is neither the page's nor an upload to it, is refused, and nothing is stored.
- **Groups**: from the group claims of OIDC/SAML (with a mapping), or created
  manually in the app.
- **What a sign-in reads beyond the ID token** (5.10, decided 2026-12-10): the
  claims the token lacks come from the userinfo endpoint (same subject or the
  sign-in fails; any other failure leaves the token's claims alone), and an Entra
  ID overage from Microsoft Graph on its own opt-in. A group list that cannot
  be read whole is never mapped in part: more than 1,000 groups, or a failed
  Graph read, refuse the sign-in. Partial sets are the one outcome that can both
  keep lost access and deny held access, and a refusal is visible and fixable.
- **SAML single logout and key rotation** (5.10, 2026-12-10): a session made
  through SAML records its `NameID` and `SessionIndex`, so the identity provider's
  signed logout request ends exactly those sessions (strict signature, issuer,
  destination and time checks, used once), and signing out here sends a signed
  request to the identity provider. Our signing key rotates in two steps
  (publish the next beside the current, then switch and drop the old) with a day
  between unless forced; the identity provider's rotate by listing several
  signing certificates in its metadata (at most 5), re-read when a signature
  fails.

### 6.3 Machine access

- API token: limited to a space, either read-only or read-write.
- MCP is at `/mcp`, reusing Rackbook's implementation, and both ways of
  connecting are supported:
  1. **Direct connection**: this service has its own OAuth authorization
     service, and any MCP-capable client can connect by entering the address.
     An API token can also be used.
  2. **Through MCPHub**: tokens issued by MCPHub are accepted, and each person
     calls with their own identity. An MCPHub user is bound to an account in
     this app as one kind of external identity.
- MCP permissions are exactly the same as the web app's: it can only see
  spaces the user has access to, and read-only members cannot write.
- Tools: list spaces and folders, search, read a page, create, modify, move,
  tag, view history. Search and listing use the same index. Writes also follow
  the draft and commit rules. The commit author is the person the token
  belongs to, and the commit message notes that it came from MCP.

### 6.4 Apps on devices, and the copies they keep

What an app sends and gets is in Core's `docs/api.md` ("Offline copies: the routes of
a device") and `docs/design/milestones/native-sign-in.md`. This is how the server does it.

**The sign-in of an app.** `POST /api/app/signin` gives a secret. The person signs in on
the web's routes, whose requests carry the secret (`PetalBook-Signin`). The session made
on the way is good for what a sign-in still needs (a new password, a passkey, the terms)
and is refused everywhere else, by the accounts service itself. `finish` turns it into a
device: one row of `app_devices`, with one live refresh token. A session of a browser
cannot be turned into one.

**The session of its page.** `POST /api/app/session` makes it from the access token. It is a
row of `sessions` with the device's id: it takes the device's proofs with their times, lasts a
day at most, and ends in the transaction that ends the device, whatever the reason. A device
has two at most. What the person verifies in the page is written to the device too, or it would
be lost with the next session; an emergency sign-in never is. An app's session or token has no
right in a site or an organization, whoever its person is, and opens a space to its members
alone.

**Through a provider.** The app shows `GET /oauth/authorize` in a sheet of the phone's system,
which reads no session and makes none. The provider's callback keeps what the provider said
and sends a code to the app's own address; `POST /api/app/signin/code` takes it with the attempt's
secret and the verifier, and only there is the account looked up, made or linked. So whoever
opens the address elsewhere, or sees the code, gets nothing and changes nothing. The attempt
may be begun with the device's token: to prove an organization's single sign-on, to link a
provider (with a ticket from a page session that is fresh enough), or to sign the same person in
again. The proof is then the device's and its pages'.

The app of a desktop opens the same address in the person's own browser and listens on a port of
`127.0.0.1` or `[::1]` for the answer. Another program there could do the same, so the person is
always asked: Google, Microsoft and GitHub are sent `prompt=select_account`, Apple asks by itself,
and before any other provider the server shows a page of its own (`internal/api/appask.go`), whose
answer is taken once and only from that page in that browser. An answer for an attempt that is
over ends on a page of the server, never at the port; the `state` a provider is given ends in the
platform, so it is told from a sign-in of the browser's own. The same address in a second browser
ends the request for both, and the app has to name its `redirect_uri` again with the code.

A program on a computer may call itself the app of a phone. An iPhone's sheet never asks the server
for `/app/callback/ios`, so a code that arrives there is void. For Android the page above is shown
when the browser does not say that it runs on Android.

**Apple's own sheet.** For Sign in with Apple the app for iOS may show the system's sheet
instead, and sends its answer to `POST /api/app/signin/apple` (`internal/auth/apple.go`). The app
is a client of its own at Apple (its bundle id, from `--apple-app-id`), whose client secret the
same key signs. The nonce is made from the attempt's secret, so a token is good in its attempt
only. The token is checked before the code is exchanged, and both must name the same person;
from there on it is the code of every provider's answer.

**Apple's tokens and events.** Apple asks that its tokens are revoked when an account is
deleted. The refresh token of a sign-in is kept, sealed, on the link (`linked_accounts.refresh_enc`,
one per client), for that alone. Unlinking and the purge of a person put a job (`apple.revoke`)
in their own transaction, so neither waits for Apple: it is tried for seven days, then a warning
is logged. A link made again meanwhile ends the job. No list shows these jobs.

`POST /api/auth/apple/{slug}/events` takes what Apple tells of a person (`internal/auth/appleevents.go`);
only its signature counts. When they ended the consent or deleted the Apple Account, the tokens go,
and the sessions and devices signed in through Apple end. When a password, a passkey or another
provider's link signs them in now, the link goes too. Else it stays: Apple gives the same subject when
they allow it again, which opens their account instead of making a second one. A mailed code does not
count here, as it may not be sent, or may lead to another account. An event older than the last sign-in with Apple does
nothing.

When there is no other way in at all (`hasOtherWay`: no password, passkey, other link or address of
their own, whether or not the settings let it work now), and the account is not disabled, it is also
scheduled for deletion, 30 days after the event was taken
(`AppleDeletionDays`), and every session and device ends, so that only a sign-in uses the account
again and cancels it. It is a row of `account_deletions` with the cause `apple`, carried out by the
job of a person's own deletion, and its blockers hold. A row that is there already is never touched,
whoever caused it. When the day comes the job asks once more (`AppleDeletionNow`), and again once it has disabled the
account and before anything goes, as a sign-in may have come between: with another way in, or a
sign-in since the event, the row goes and the account stays, enabled. The days run only while the
person can cancel. While Apple's sign-in does not work here the hourly look holds the rows
(`HoldAppleDeletions`), and all 30 days start again when it works; they also start again when a
disabled account is enabled or a deleted one restored. Nobody is mailed that it is scheduled or
done: who has an address that could be told has another way in. Who deleted the Apple
Account cannot sign in with it again: the audit row names the event, and the server's log says that
nothing else signs them in. The answer to Apple is the same whether there is an account or not.

A link that an organization's rule made (`scoped`) opens no session for the whole account, so it is
not another way, here as when a person removes a method. Events that Apple signed have the limit of
the hooks' shared senders (1200 a minute for an address); what is not Apple's has 60, and an address
over a limit is logged.

The same events tell when the forwarding of a hidden address is switched. While it is off the
address is `undeliverable`, and the queue drops what is addressed to it (`unwanted`), so that a
code or a reset is answered as for any other address.

- Attempts, codes and tickets are in memory: a restart of the server ends them, and the
  person starts again.
- A provider is asked once at a time in an attempt; a new one makes the one before void.
- `--apple-app-id` and `--android-app` name the apps that belong to the host. The files that
  tie them to it, the addresses a sign-in returns to and the passkey origins come from these
  and nothing else. They are not settings of the console: a wrong one lets another app take the
  sign-ins.
- Deleting a provider, a logout by an identity provider and a suspension by a directory end
  the devices whose sign-in came from there, as they end sessions. A logout by a SAML provider
  where a device only proved an organization's sign-in later takes that proof and ends the
  sessions of its page; the person stays signed in (`app_device_saml`).
- The page of an app where somebody is signed in cannot make another session of its own: the
  routes that sign in refuse it without an attempt of the app (`409 signin_expired`), before
  anything is done. Such a session would be a browser's, with administration, and outlive the device.

- The device and its sign-in are one row, not a device and an OAuth grant: there is
  exactly one of each for the other, and every statement about the grants of MCP clients
  would have had to leave the apps out.
- The access token (10 minutes, audience `<origin>/api/app`) is accepted on the routes of
  a device and on `GET /api/session`, nowhere else, `/mcp` included. The token of an MCP
  client is not accepted there. The app's sign-in does not depend on `features.mcp`.
- A refresh token that was replaced stays good until the one that replaced it is
  presented: a phone loses answers. After that, an older one ends the sign-in.
- The sign-in is the person's and bound to no organization. Its proofs are kept as a
  session's are, and the same gate (`GateOf`) judges them at every request, so an
  organization that asks for its single sign-on closes its spaces to an app that did not
  prove it, and the others stay open.
- `apps.access` and `apps.platforms` say whether apps may sign in, or enter an
  organization. `apps.idleDays` and `apps.maxDays` say how long the sign-in lasts.
  `sessions.idleDays` and `sessions.maxDays` count for apps only where an administrator set
  them, not by their defaults.
- Signing out everywhere, a temporary password, a password reset by a mailed link, one set with
  `petalbook user passwd` and the deletion of the account, by its person or an administrator, end every device of the
  person, and a restored account does not bring them back. One's own new password does not
  end them: the person holds the account, and is usually on one of the devices.
- Anybody may begin a sign-in, so what was begun is bounded: 100 at once for an address
  and 10,000 in all. Where there are too many, one in which nobody signed in makes room:
  one of the address that has the most, and of those the oldest.

**The copies.** `offline_copies` has a row for a person, a space and an installation of an
app. The space is no foreign key: a row outlives it, and so a device is told that a space
is no longer shared (`unshared`) and not only that the server does not know it (`gone`).
The reason `membership`, which makes a device delete the copy, is said only when an ending
of the membership was recorded. The end of a credential says what becomes of the copies
made with it: `keep`, `release` or `remove`, where the strongest wins and stays, also after
the row of the credential is gone (`credential_ends`). A removal that an administrator asked
for is told to the device at every request about the space until the device confirms it, for
which a credential that has ended will do.

**Which installation is asking** is said by the header `PetalBook-Install`, the id with
which it registers its copies, on every request of an app. Several installations may use
one token, and nothing else tells them apart. With the header an answer is about the copies
of that installation alone, whichever credential they were registered with: a removal asked
for it is in its next heads, refuses it the content at once, and is named when its
credential has ended, and the others go on. A registration names the installation in its body
too, and there the body counts. For a request that names none, or one that is not registered
for the space, the credential decides: it is told only what is asked of all the copies
registered with it, as the wrong one must not be told to delete what it keeps. So a removal
is not got round with an id nobody knows, and a device that lost its id still hears it. Only
the information about one space (`GET /api/app/copies/{space}`), which has no content, is
given to an installation that is not registered: it may be about to take its first copy.
The header is taken as said. It opens nothing: what may be read is decided by the credential.
An app that registers under another id keeps its access to the space, as one that hides a
copy does, and that registration is in the organization's list and in its log. Git sends no such header, so its routes, which are
not built yet, will go by the credential.

**An organization that is closed to the app** is not in the list of what may be copied, and
none of its names is: its rules keep the app out, it is disabled, or its terms changed and
the person has not agreed to them. A copy that a device has of it is `disabled` in heads, and
every other request about it gets the refusal that says what is missing.

`POST /api/app/copies/heads` is asked every minute by every phone. It opens no space and
starts no git process: the rights are in memory, one query reads the copies and one the
remotes, and the commit is read from the repository's files. A credential may ask 40 times a
minute, 100 spaces at a time, which is twice all the copies a person may have (2,000). A
device that is refused one part of its question keeps the answers to the parts before it,
and asks for the rest when it is told to.

## 16. Reserved: custom roles and permissions

Not done for now (the owner asked on 2026-11-23 to reserve it). In the future
the admin can **create roles themselves** ("identities"), tick a set of
permissions for each, such as "read some kind of content", "view usage and
audit", "change mail settings", "delete people", and then assign the role to
people or groups. The built-in roles (site administrator, tenant administrator,
and a space's owner / editor / read-only) would then be just a few preset
roles.

Also restating a rule that is already decided: **the site administrator can
manage and operate all settings in all tenants** (the tenant detail page of
3.6, `setBy`, `siteLock`). For content, as in 3.5: viewing and exporting must go
through a "view" that is recorded in the audit log, and personal spaces are
never visible to the tenant administrator.

The conventions to hold to now, for this purpose:

- **Check by permission, not by role name.** The code asks "does this person
  have permission X in this scope", not "is he an administrator". The space
  level is already like this (`perm.Set.Has`). At the admin level, from part 1
  of 3.6, every admin endpoint registers the permission key it needs in the
  route table (the same key names as the admin item list and the capabilities
  of 3.6, such as `tenant.settings.write`, `users.delete`, `data.view`,
  `audit.read`), and the check goes through one function. The built-in site
  administrator and tenant administrator are "all keys in that scope".
- **Permission keys are a registry.** When a new feature adds an endpoint, it
  registers its key, scope (site / tenant / space) and description at the same
  time, and a test checks that every admin route is registered. Future custom
  roles only pick from the registry, and the UI is generated from it too.
- **Roles and grants are stored separately.** The current `role` string (space
  members) and the administrator flag do not change. Later, add `roles` (id,
  scope, name, set of permission keys) and a table for "grant a role to a person
  or group, in which scope", with the built-in roles as rows that cannot be
  deleted. The space level's `perm.Set` is 4 bits now, and will then be widened
  or changed to a set of keys.
- **Guardrails.** A custom role cannot grant permissions the granter does not
  have themselves. Roles created in a tenant cannot touch site-level keys.
  Changes that would lock oneself out (removing the last person who can manage
  roles) are rejected. Every role change and grant is audited.
- The isolation table (3.3) and the "capabilities" of 3.6 stay in front as
  before: first ask whether the tenant has the capability, then ask whether
  this person has the permission.

### 16.1 Permission keys (3.6 part 1, built)

What the conventions above became in code:

- **`internal/authz`** (server only; the engine never imports it, see
  `internal/boundary`). `Register(name, scope, capability, description)` at init
  returns a `Key`; a duplicate name, or one that does not begin with its scope,
  panics. The bit of a key exists only in the process: anything stored or sent
  names the key. A `Set` is `[2]uint64` (up to 128 keys), so a check is one AND.
- **Subject.** `Subject{Site Set; Tenant map[tenant]Set}`; a tenant key in
  `Site` is held in every tenant. The session cache builds it when it loads a
  person (from `role` and `site_admin` today; from 3.7 the person's memberships
  of organisations fill `Tenant`) and keeps it with the user, so
  `Principal.Access` costs no query and no allocation on a request.
- **Built-in roles, in code**: site administrator = every site and tenant key, in
  every tenant; tenant administrator = every tenant key in their tenant; member =
  `tenant.spaces.create`; viewer = none, and a ceiling of `read` on every space of
  their organisation (`authz.SpaceCeiling`, applied where the person's space list
  is built). Custom roles (stored) are a later part, and add their own ceilings
  there.
- **The check** is `allow(c, key, tenant)`, the tenant always explicit (the
  route table checks the caller's own): (1) the tenant's capability, which a
  holder of the key across the site is not bound by, `403 feature_off`;
  (2) the key, `403 forbidden` naming it; (3) a hook that allows everything
  until 3.7 checks the caller's standing in that organisation.
- **Routes** say `needs(key)` in place of the old `admin` and `siteAdmin`
  levels; space routes keep `inSpace(perm.X)`, and `perm.Set` stays the space
  level's bitset, its four permissions registered as `space.read`,
  `space.write`, `space.members.manage` and `space.manage` (the API keeps the
  short names). A golden file pins every route's decision for a site
  administrator, a tenant administrator, a member and an API token, written
  before the change; the keys decide the same except where listed below.
- **Admin keys never grant content.** No site or tenant key reads or writes a
  space; content goes only through space keys, held as a member of the space or,
  for reading, in an administrator's audited view.
- **The tenant administrator's bypass is closed** (the owner's decision,
  2026-11-25). An administrator who was not a member of a space had `members`
  and `manage` there (`spaces.AdminPerms`), enough to add themselves, make
  anyone an owner, or point the space's remote at their own repository: taking
  the space over unnoticed. Now `tenant.spaces.manage` covers a space's
  settings and members except its owners and its remote. Making, unmaking,
  demoting or removing an owner (a person or a group), giving oneself or a group
  one is in a role, and changing the remote (`PUT`/`DELETE …/remote`,
  `…/remote/key`, `…/remote/accept`, `…/remote/assets`, `…/remote/assets/move`)
  answer `403 takeover_required` to an administrator who is not a member. The
  one way is the new key `tenant.spaces.takeover` through
  `POST /api/admin/spaces/{space}/takeover` with a reason: the administrator
  becomes the owner and the owners editors, it is audited
  (`space_taken_over`), and each replaced owner gets a `space_taken_over` notification, written with the audit row in one transaction.
  `…/transfer` needs the same key and is audited and told the same way. The
  built-in tenant (and site) administrator holds `takeover`, but only these two
  endpoints use it, and a transfer to oneself is refused (it would be a takeover
  without a reason). A site administrator may take over a space of any tenant
  (the owner's decision, 2026-11-25), which makes the one membership that joins
  two tenants (`TransferOwnership` accepts it only for a site administrator); a
  tenant administrator only within their tenant; a personal space nobody.
  Groups that held the owner role become editors (part 2, below).
- Whether someone reaches a space they are not a member of is decided by
  `tenant.spaces.manage` in the space's tenant, not by the role name.
- Token and OAuth principals carry no `Access`: no route outside spaces takes
  them, so nothing is built for them per request.
- Left for later parts then: the in-handler checks and the group path, done in
  part 2 (16.2).

### 16.2 One authorisation path, custom-role tables (3.6 part 2, built)

- **Every check asks a key.** What a handler decides beyond its route's key
  asks the caller's subject: `c.can(key)` (held in their own tenant, a site
  key across the site) or `c.siteWide(key)` (a tenant key held in every
  tenant) in `internal/api`, `Subject.Can`/`SiteWide` in `internal/auth` and
  `internal/spaces`. Three site keys were added for what only a site
  administrator did and no route names: `site.admins.manage` (change, delete,
  make or end a site administrator, reset their password or passkeys, end
  their sessions, disconnect their accounts, revoke their tokens);
  `site.spaces.personal.meta` (personal spaces in the bin and on a person's
  page, restored with their person, managed without being a member); and
  `site.spaces.personal.content` (the audited view and the export of a
  personal space). The last is **built-in only** (`authz.BuiltInOnly`): no
  custom role may list it (`InsertRole` refuses it, the subject builder drops
  it), so a person's content stays the built-in site administrator's alone. The other moved checks use existing keys: the disk and
  restore counts and evict/pin are `site.storage.manage`; a tenant's slug,
  state and quota and a quota above the tenant's are `site.tenants.manage`;
  an early purge `site.recycle.purge`; a history export, a site-only export or
  job, the site's audit rows, a site-set setting, reading a person's sessions
  and invites into another tenant are the route's tenant key held across the
  site. The built-in roles decide exactly as before.
- **Rules about the account acted on** ask `store.User`: `IsAdmin()` (an
  administrator is never merged by address and may sign in with a password
  under ssoOnly), `IsSiteAdmin()` (the last enabled one is kept; only who
  holds `site.admins.manage` changes one), and `store.IsAdminRole` for an
  invitation's role.
- **A source scan** (`internal/boundary`, go/ast, about 0.1 s) fails on a
  role compared with `"admin"` or `.SiteAdmin` used as a condition outside
  `internal/authz` and `internal/store`; copying the field is allowed. A
  vitest does the same for the web app outside `src/lib/access.ts`, whose
  `can(key)` reads `user.permissions`.
- **Custom roles are stored, with no endpoint yet.** `roles` (id, tenant_id
  `''` for the site's, scope, name, keys as a JSON list of key names, created,
  updated) and `role_grants` (role_id, subject_kind `user`|`group`,
  subject_id, tenant_id; indexed on the subject; a space role is held through
  `space_members.role` and `space_groups.role`, not through a grant). The session cache
  builds a subject from the built-in role and, only while
  `Store.CustomRoles()` says some role exists (one atomic load, read at start,
  set when a role is inserted), from the person's grants and their groups'
  (one query, two index reads). Guardrails in the store: `InsertRole` and
  `UpdateRole` refuse a key that does not exist, one not of the role's scope
  (a site role holds site and tenant keys, a tenant role tenant keys only, a
  space role space keys) and a built-in-only key, and store keys by their
  current names; a site role belongs to no tenant and a tenant role to one;
  `InsertRoleGrant` refuses a tenant's role held in another tenant, and
  `HeldRoles` never reads such a row. The builder holds the same lines again:
  a tenant role adds only tenant keys, in the tenant it is held in; a site
  role held in a tenant only its tenant keys there; space grants are the
  space level's and add nothing outside spaces. A name that is no key (a renamed one included: there
  are no aliases) grants nothing and is logged. A
  tenant's roles and grants go with the tenant, a group's grants with the
  group. `auth.Service.RolesChanged` drops the cached people when roles or
  grants change; a change of a person's groups drops that person
  (`spaces.Manager.OnMembershipChanged`, only while some role exists).
- **The group path is closed.** An administrator adding themselves to a group
  that gives them more in some space than they hold (directly or through
  another group) is `403 takeover_required`; with a `reason` it needs
  `tenant.spaces.takeover` and is audited (`group_self_added`, with the
  spaces). A group that holds a custom role outside spaces counts the same
  (its keys would be theirs): the choice was to count it as a gain rather
  than refuse site roles to groups, so groups stay a way to give roles, and
  the audit row names the roles. Adding other people is unchanged. The check
  is in `spaces.AddGroupPeople`, inside its transaction.
- **Owner groups on a takeover or transfer** become editors in the same
  transaction (`store.DemoteOwnerGroups`), their people's lists are dropped at
  once, and the audit row's `ownerGroups` names them.
- **Known, for the endpoint work.** A site administrator who maps an identity
  provider's group to a local group and then signs in through it joins that
  group without the takeover check: this was so before part 2, and the sync
  is audited (`groups_synced`). `Store.CustomRoles` is per process: a role
  written by another process (a second server on the same database) is not
  seen until that process restarts. Neither matters while no endpoint writes
  roles; the role endpoints must settle both (a check on the mapped sync, and
  a flag read from the database or told across processes).
