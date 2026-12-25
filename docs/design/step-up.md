# Re-verification for high-risk actions (the step-up)

Status: built. The routes and the list of actions are in docs/api.md,
"Re-verification for high-risk actions".

## The rule

A session is *fresh* when the person signed in, or verified themselves again in
it, within the last ten minutes. One rule, in one place (`internal/auth/stepup.go`,
`Fresh`); one helper in the API (`requireFresh`) that every high-risk handler
calls; one pinned list of the routes that ask (`highRiskRoutes`,
`highRiskInHandler`), with a test that refuses a stale session on each.

- The fact is the personal home's proof of the session (`store.Proof.Reverified`,
  `ReverifiedBy`): in the session's row and its cache, so a request reads
  nothing from the database for it, and the gate's tests still hold. It is the
  account's own, not an organisation's.
- It does not slide, is not shared with another session of the same person, and
  ends with the session.
- The sign-in itself counts (it replaces the special case of ten minutes for
  registering a passkey).

## What the owner decided (2026-12-01)

- High-risk actions ask the signed-in person to verify again by any one method
  they have: an existing passkey, the password, or a code mailed to a verified
  address.
- Any one is enough for every action, deleting the last passkey and changing
  the primary address included ("Discord only asks for the password again
  while signed in"). No stricter tier.
- The actions: the password, passkeys, addresses, linked sign-ins, API tokens,
  OAuth consent, deleting the account, ending other sessions; not leaving an
  organisation. An organisation's emergency accounts, `ssoOnly` off, a provider
  or a verified domain deleted ask on top of their confirmation step, and a
  single sign-on of that organisation within ten minutes counts there. Site
  administrators acting on other people's accounts are asked to be fresh.
- (Review, same day.) Every administrator's act that changes how a person signs
  in or where their mail goes asks, on another account or one's own: the
  username, the role, the address and its verification, the passkey rule, the
  state (either way), the site administration, a temporary password, a reset, a
  passkey or a linked sign-in removed, sessions ended. So does making a way in:
  an account made by an administrator (its link sets the password and proves
  the address), an invitation that makes an administrator, a member made an
  active administrator. Otherwise a stolen administrator's session that is not
  fresh could give its own account an address it holds, marked verified, and
  verify itself with a code mailed there, or put its address on another person
  and reset their password.
- (Review.) A bulk action asks exactly when its single twin does: each
  confirmed action names its route (`bulkTwins`), and `POST /api/admin/bulk`
  asks for the twin's freshness before it spends the token, so a stale
  administrator refused on disabling one account is refused on disabling it
  in bulk, and the token is still good once they verified.
- Notices are mailed to the primary address after each action, never failing
  it.
- An organisation never acts on a person's account, and a person's own action
  is never blocked by an organisation.

## What was decided in the build

- **Where it is stored.** In the home's proof, not a new column: the proofs are
  already written by `ChangeSessionProofs` in one transaction and dropped from
  the cache with the session, which is exactly the lifetime wanted. No schema
  change beyond the comment.
- **Enforcement.** Central in `handle` for the routes that always ask, after the
  caller was found allowed to use the route (so nothing is told to anyone else);
  inside the handler for those that ask only for some requests (a changed
  primary address, a sign-in link, an approved grant, a patch of how a person
  signs in, an invitation of an administrator, `signin.ssoOnly` while on) or only of who may act at all (a site
  administrator on another account: an organisation's administrator is still
  answered `account_not_held`). A request for a grant that is gone is `404`
  before it is asked.
- **Credentials.** A token cannot verify, and no account route takes one (the
  token-allowed list is unchanged, nothing new is opened); a credential is never
  fresh. A session for one organisation only reaches no account and no
  re-verification route (`session_scoped`). An emergency entry is a passkey
  presented in a password session, so it counts as a re-verification by passkey
  itself; its entrant can verify again by the routes, which no organisation's
  gate closes.
- **A held session** (a temporary password, or a first passkey to register) is
  fresh: it can do only that, and was just signed in. For the password this
  holds for ten minutes ("The password", below).
- **Where freshness is asked on the way to a mailed code.** Adding an address
  (`POST /api/account/emails`), changing the primary one (`PATCH /api/account`,
  `POST /api/account/emails/primary`) and every administrator's change of an
  address (`PATCH /api/users/{id}` with `email` or `emailVerified`) ask. The
  link that proves an address (`POST /api/email/confirm`) asks nothing: it
  proves the mailbox and needs no session. The code (`email/begin`) goes only
  to an address the account holds verified *and* had by the end of the
  session's last fresh window (the row's `created` against `Fresh(p).Until`, from
  rows the route reads anyway): an address that came later is not that
  session's to verify with, by whatever route it came. A change of the primary
  address, or of its verification, writes the row anew with the service's
  clock, so it counts as new.
- **The mailed code** is six digits, kept in memory as a keyed hash (a key made
  at start and never stored) per session, constant-time compared. In memory
  like the other short ceremonies (confirmation tokens, passkey ceremonies): a
  restart forgets it and the person asks again. Five tries; ten minutes; one
  live code per session; five mails an hour per account, spent only when the
  queue took the message (checked, queued and spent under one lock, so a `503`
  costs nothing and two requests cannot pass the fifth together); the
  address's own allowance of the other notes is not spent by it.
- **Failures.** The password goes through the same failure caps and lock-out
  as the password sign-in (and shares its counts, so a stolen session cannot
  guess the password without locking the account's sign-in too). A passkey and
  a mailed code do not: anyone can lock an account's password sign-in by typing
  wrong passwords at `/api/login`, and that must not shut the signed-in owner
  out of every way to verify (a passkey sign-in is not stopped by it either).
  A wrong passkey is only refused; a wrong code spends the code's own five
  tries. Every attempt, by any method, is also capped per session and per
  account, which no one without the session reaches. A good passkey or code
  leaves the sign-in's counts alone (a good password forgives them, as at
  sign-in).
- **Someone whose only way in is a provider** (no password, no passkey, no
  verified address) verifies by signing in again through it (`signin` in the
  methods, with the provider's start address): a fresh sign-in is fresh. Where
  the round trip of a verification for the account (as there is for an
  organisation) would keep the typed form, signing in again does not: the web
  warns that the page is left. No one is without a way, and no new provider
  round trip was added.
- **Simpler readings taken.** No route exists for a person to delete their own
  account or to end their own other sessions; nothing was invented for them (the
  password change ends the other sessions, and one notice says both). The
  profile's address change by `PATCH /api/account` asks like making an address
  primary. A notice also goes for an approved grant, like a token. A site
  administrator's change of an account's state asks either way (enabling gives
  a way in back), as every field of the patch that touches signing in does. Turning
  `signin.ssoOnly` off is asked whenever it is on and the rule is changed (the
  change may only be to a layer: the simpler reading is to ask).
- **Two emergency accounts losing readiness at the same moment** are one notice
  (`toldJustNow`: another account of the organisation told of within five
  seconds). The same account again is a notice of its own, judged by the hour's
  mail cap as before.

- **More than one process.** The fact is written to the session's row, and the
  session is dropped from the cache of the process that wrote it, only. The
  server is one instance serving requests (the standby of phase 5 serves none
  while the primary does), as elsewhere; what a second process on the same
  database would see is only ever *less* fresh, never more: its cached copy of
  the session (trusted for at most `CacheTTL`, five minutes) holds the proofs as
  they were, so it asks again (`reverify_required`) until it reads the row
  anew, and a window that has ended is judged by the clock on each request,
  in every process. A mailed code and a passkey ceremony are in the memory of
  the process that began them: finished at another, they do not verify
  (`reverify_failed`) and the person asks again. Nothing is let through that
  the rule refuses; a person may be asked once more. The counts (the caps, the
  lock, the mail allowance) are per process, as the sign-in's are.
- *What makes a way in for someone else asks too.* A stale administrator's session
  could point the site's sender of mail at its own relay (the mailed code, and
  every reset link, would go there), or make or re-point a sign-in provider
  (whoever answers for a provider signs in as the people linked to it, or as
  anyone whose address it asserts on a domain it serves, which in an
  organisation also makes a fresh single sign-on of it). So the sender, the
  providers of the site and of an organisation (made, changed or deleted), the
  sign-in settings and every `signin.*` or `registration.*` key ask, at the site
  of the session itself and in an organisation of the session or its single
  sign-on. Making a site administrator asks the session itself, whatever
  organisation the request names. The rule of thumb for a route added later: if
  it changes who can sign in as someone, or where their security mail goes, it
  asks.
- *`signin.ssoOnly` asks either way.* Turning it off opens the organisation;
  turning it on can shut its people out.

## The password

`POST /api/account/password` takes no current password, so that nobody is asked
twice who they are. The ten minutes are then not enough for it: with them, whoever
picks up an unlocked phone soon after a sign-in could change the password and
keep the account. It asks for a verification made for it, every time
(`highRiskPurpose`, `auth.FreshFor`).

- **For one purpose.** The way chosen is told the purpose (`password`), and the
  proof keeps it (`store.Proof.For`, `ForAt`, `ForBy`) beside `Reverified`. A
  passkey's ceremony and a mailed code keep the purpose they were begun with, so
  one begun for something else cannot be turned into this.
- **Used up.** The change takes it from the session's row in its own
  transaction, under the row's lock, whatever the copy in memory says: a second
  change, or one at the same moment, is refused. A new password that is refused
  leaves it.
- **Five minutes, one session.** It ends with the session, is not copied to the
  other pages of an app's device, and is not handed on when a sign-in becomes an
  app's.
- **Only by a way the account had when the session signed in** (`serves`). A
  recent sign-in is enough to add a passkey, an address or a provider; without
  this rule the way just added would verify for the password. A new sign-in may
  use what was added; the person was mailed a notice of it by then. A link counts
  from when it became a way to sign in to the whole account
  (`linked_accounts.signin_since`), not from when it was made for repositories
  or by an organisation's rule.
- **At a provider only without a password** (`providerServes`). A browser still
  signed in at the provider comes back without a question, so whoever sits at an
  unlocked computer would change a password they do not know. An account with a
  password gives it, or a passkey or a mailed code. The start and the return both
  check, as a password may be set in between.
- **How a provider verifies.** The same session is verified (intent `reverify`),
  as linking one works. A new sign-in would be a session that nothing ties to the one that
  asked, and any recent sign-in through a provider would do. In an app the page
  gets the ticket that a link gets, so the apps need no change.
- **A new sign-in at the provider** is asked for where OpenID Connect has a way
  (`prompt=login`, `max_age=0`), and refused when the token says that it was made
  before (`auth_time`, two minutes for the clocks). Google and Apple have no such
  parameter and are not sent it; a provider that leaves `auth_time` out is not
  refused. GitHub, OAuth 2.0 and SAML providers are not asked: the first two have
  no such request, and the SAML library makes none with `ForceAuthn`. There the
  provider may answer without a question; that reaches accounts without a
  password only.
- **A temporary password** (a session held for a new one): for ten minutes the
  sign-in stands for the verification, once, as the change lifts the hold. The
  person has just typed the temporary password and the session does nothing else.
  The hold is read from the session's row and lifted in the transaction of the
  change, so a request let in before it does not change the password again.
  A held session left open longer is asked like any other, and reaches the
  re-verification routes for it.
- **A first password** is asked the same: without it, an unlocked device would be
  enough to add a way in that lasts.

It counts for other actions as any verification does.

## The web

One dialog, `ReverifyDialog`, used by every high-risk action: when the server
answers `reverify_required`, it offers the methods the person has (passkey
first, then the password, then "email me a code", then signing in again), and
repeats the action on success without a reload; what was typed in the form is
kept.
