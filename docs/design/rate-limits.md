# Rate limits

How often somebody may ask, what counts them, and what happens over a limit. The
numbers a client meets are in Core's `docs/api.md` ("Abuse basics", "The routes that
cost the most", and the section of each route); this is how the server keeps them.

## The rules

- **Over a limit** the answer is `429 rate_limited` with `Retry-After` (the OAuth
  endpoints say `temporarily_unavailable`, the word of that protocol; a few limits
  have a code of their own, such as `link_limit`). The web app
  says to try again later, and no number of seconds.
- **Refusing is cheap.** A limit is looked at before what it protects: the
  allowance of an address before a password is hashed or mail is written, the
  allowance of a person before a space is opened. (The body of an upload that is refused
  is read and thrown away, a few at a time for each person, as a browser that is still
  sending would not get the answer.)
- **Before anybody is signed in the client's address counts**
  (`auth.ClientAddr`): the peer of the connection, or, when the peer is a proxy
  named with `--trusted-proxy`, the last address in `X-Forwarded-For` that is not
  itself such a proxy. IPv6 counts by /64. A name or an email address that is typed
  is counted in one spelling (case, surrounding spaces, a leading `@`).
- **A server behind a reverse proxy names it with `--trusted-proxy`.** This has to be
  set wherever anything stands in front of the server (nginx, Caddy, a load balancer, a
  tunnel); see "Behind a proxy" below.
- **Once somebody is signed in the person counts**, or the credential, the
  organization or the device, so an office or a school behind one address is not held
  back by it. Among the few that stay the address's are opening a shared link, starting
  a single sign-on, proving oneself again, registering an OAuth client, and (besides
  the person's own) mail to an address one adds.
- **Tokens.** An API or access token this server never issued is a failure of the
  address it came from; one that expired or was revoked is not. An address with
  failures does not turn away an access token whose signature is good (each is
  checked, about a tenth of a millisecond), nor an API token the server has in
  memory. A refresh token that no sign-in of an app has is a failure too. One refresh
  token is looked up 60 times a minute at most, and a sign-in or grant gets new
  tokens 10 times a minute.

- **Sign-in.** An address has 60 requests a minute and 50 failures in 15 minutes
  (`signin.perMinute`, `signin.maxAddressFailures`): people behind one address share
  them. A name has 10 failures (`signin.maxFailures`): past them a wrong password is
  answered `429`, and at the address they came from no more passwords are tried against
  that name until the window ends. The right password from elsewhere still
  signs in, unless a lockout by name is on (`signin.lockout.scope` `account`).
- **Checking a password is dear** (64 MiB and about an eighth of a second of one core),
  so few run at once: half of the cores, at least one and at most eight. The others
  wait in a queue of 32 for each that may run, about four seconds; past it they are
  refused at once with `429` and a `Retry-After` of 5. This is of the whole process, so many
  addresses together do not take the machine either. Making a new password's hash
  goes through the same queue.

## Behind a proxy

Name each proxy the server sees as its peer, by address or range:

```
petalbook serve --data /srv/petalbook --trusted-proxy 127.0.0.1
```

The proxy has to send `X-Forwarded-For` with the address of its client. Name only proxies of your own: whoever
connects from a named address chooses the address they are counted by.

Without it everybody behind the proxy is one address, and shares one allowance for
signing in, for shared links and for everything else that is counted before sign-in.
How to tell that it is missing:

- the log says once after a start `requests seem to come through a proxy that
  --trusted-proxy does not name`, with the proxy's address. It is said when none is
  named, the proxy is on a loopback or private address and it sends `X-Forwarded-For`;
  with one at a public address, or one that sends no such header, there is no warning;
- the audit log shows the proxy's address as the IP of every sign-in;
- many people get `429` at sign-in at the same time.

## The routes that cost the most

A token bucket for each person (`internal/api/costly.go`), full at the start:

| Allowance | A minute | At once | Routes |
|---|---|---|---|
| searches | 240 | 60 | `GET /api/search`, and `GET /api/spaces/{space}/pages` (and `/groups`) with `q` |
| uploads | 600 | 2,000 | the attachments of a page, and `POST …/import` |
| work on a whole space | 120 | 300 | batches of pages, moving or deleting folders, renaming or deleting tags, renaming a field, reindex, attachment clean-up and restore, `POST …/remote/sync`, `…/remote/accept`, `…/remote/job/retry`, `…/storage/move`, `…/remote/assets/move` and `move-back`, publishing to GitHub Pages now |

The tools of `/mcp` that do the same (`pages_search`, `pages_search_all`, `tag_rename`,
`tag_merge`) spend the same allowances. They are spent before the space is opened, so a request that is then refused for
something else has spent one. Exports have places in a queue of
their own, changes of one page are bounded by its lock and by the size of a page, and
lists that carry texts and the history by the most items of one answer.

## Where the counts are

In the memory of the process (`internal/ratelimit`), in tables with a fixed most
number of keys. What a full table does with a new key is chosen for each: share one
allowance, let it pass, or refuse. A few that must outlive a restart are rows of the
database: feedback and reports of a day, invitations sent again and those mailed to one
address in a day, account exports.

- **A restart** starts the counts in memory again.
- **A key goes when it no longer counts.** About a minute after its window or its lock is
  over, or its allowance is full again, the address or the name is dropped, on an idle
  server too. A limit per minute remembers an address for a few minutes at most; the
  failures at sign-in for `signin.windowMinutes`, or for as long as a lock lasts.
- **Several processes** on one database count each for itself. With *n* processes
  behind a balancer that spreads requests evenly, a limit is in effect *n* times
  its number; one that sends an address always to the same process keeps the limits
  by address as they are. Divide the limits that are settings (`signin.*`,
  `limits.*`, `rate.*`) by *n* where that matters; the others are fixed. The limits in the
  database are the same however many processes there are.
