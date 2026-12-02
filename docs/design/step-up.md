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
  primary address, a sign-in link, an approved grant, a disabled account,
  `signin.ssoOnly` while on) or only of who may act at all (a site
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
  fresh: it can do only that, and was just signed in.
- **The mailed code** is six digits, kept in memory as a keyed hash (a key made
  at start and never stored) per session, constant-time compared. In memory
  like the other short ceremonies (confirmation tokens, passkey ceremonies): a
  restart forgets it and the person asks again. Five tries; ten minutes; one
  live code per session; five mails an hour per account; the address's own
  allowance of the other notes is not spent by it.
- **Failures** count like a sign-in's: the password and the code go through the
  same failure caps and lock-out as the password sign-in (and share its counts,
  so a stolen session cannot guess the password without locking the account's
  sign-in too), a wrong passkey spends the address's cap. Attempts are also
  capped per session and per account.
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
  administrator's disabling of an account asks; enabling does not. Turning
  `signin.ssoOnly` off is asked whenever it is on and the rule is changed (the
  change may only be to a layer: the simpler reading is to ask).
- **Two emergency accounts losing readiness at the same moment** are one notice
  (`toldJustNow`: another account of the organisation told of within five
  seconds). The same account again is a notice of its own, judged by the hour's
  mail cap as before.

## The web

One dialog, `ReverifyDialog`, used by every high-risk action: when the server
answers `reverify_required`, it offers the methods the person has (passkey
first, then the password, then "email me a code", then signing in again), and
repeats the action on success without a reload; what was typed in the form is
kept.
