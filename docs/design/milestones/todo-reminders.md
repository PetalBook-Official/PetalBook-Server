# Milestone: to-dos with reminders, step 1 (in-app and email)

English | [简体中文](todo-reminders.zh-CN.md)

The owner's item of 2026-11-24 ([decisions-2026-11-24.md](../decisions-2026-11-24.md),
"Phase 5 addition"): to-dos in the sidebar, with in-app, email and phone
reminders through the notification centre, and a calendar connected later. This
is the contract of **step 1: to-dos, in-app reminders and email reminders.**
Repeats came after it and are described here too. Phone push, snooze actions and
calendars are reserved here (their data shape is fixed below) and built in later
steps.

It is built beside the native-app work (offline copies of server spaces with
two-way sync, native sign-in, the Electron shell). Section 10 says exactly where
the two meet and why they do not get in each other's way.

## 1. What a to-do is

**Decided: a to-do is a row of the state database that belongs to one person.
It may point at a page; it is never written into a page's file.**

| | What | For | Against |
|---|---|---|---|
| A. A page property | A page of a type with `due` and `remind` fields in its header (front matter) | Visible in views, calendars and boards; no new store | A page is shared: one member's reminder would be every member's, and "who is reminded, when" is personal. Every snooze or "done" would be a commit, pushed to the remote and synced to every offline copy, with merge conflicts on the header. The status values of a type are the space's own (`计划 / 进行中 / 完成` in the demo's 日程 folder), so the server cannot know what "done" means |
| B. A separate personal row | `todos (user, optional space + page, time, …)` in the state database | Personal by construction; no commit, no sync, no conflict; one index finds what is due across every person | A page's own date fields are not followed automatically (see "later" below) |
| C. Checklist lines in a page body (`- [ ]`) | A reminder on a line of Markdown | Natural for notes | A line has no stable identity across edits, merges and offline sync; the body is shared |

**B**, with these rules:

- **A to-do has a title of its own, or points at a page, or both.** Quick-adding
  "Pay the water bill" in the sidebar makes a to-do with no page. "Remind me"
  on a page makes a to-do that points at it (space id + page id; the page id
  never changes, so moves and renames keep the link).
- **One to-do per person per page.** A page shows the person's own reminder in
  its header; marking it done and setting a new time reopens the same row. Two
  people can each have their own reminder on the same page; neither sees the
  other's.
- **One time per to-do: when to remind.** A to-do whose time has passed and
  that is not done is overdue. There is no separate due date in step 1.
- **"Done" is the person's mark on the row.** It does not change the page's
  `status` or any other property (that is shared content; see section 9 for
  later).
- **Later, not in step 1:** following a page's date field ("remind me at 9:00
  on the `due` date, and move when it moves"); reminders on a checklist line;
  assigning a to-do to someone else (a shared act that needs its own design,
  with mentions).

## 2. Data shape

One table, edited into `internal/store/schema.sql` in place (v0: no migration;
dev and demo databases are recreated). Same SQL on SQLite and PostgreSQL, in the
file's conventions: TEXT `COLLATE "C"`, BIGINT Unix milliseconds, random text ids.

```sql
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
-- changes, for clients that edit offline.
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
  rev        BIGINT NOT NULL DEFAULT 1,
  created    BIGINT NOT NULL,
  updated    BIGINT NOT NULL,
  CHECK ((space_id IS NULL AND page_id = '') OR (space_id IS NOT NULL AND page_id <> ''))
);
-- The scheduler: what is due, in time order (only rows with something to fire).
CREATE INDEX todos_due ON todos(next_fire) WHERE next_fire IS NOT NULL;
-- The person's open list and its count, by keyset (sort_key, id).
CREATE INDEX todos_open ON todos(user_id, sort_key, id) WHERE done_at IS NULL;
-- The person's done list, newest first, and its trimming.
CREATE INDEX todos_done ON todos(user_id, done_at DESC, id) WHERE done_at IS NOT NULL;
-- One row per person and page; also the page header's lookup and the cascade
-- of a deleted space. Rows with no page (space_id NULL) are not constrained.
CREATE UNIQUE INDEX todos_page ON todos(space_id, page_id, user_id);
-- The daily pass: rows whose space the person could no longer read.
CREATE INDEX todos_lost ON todos(lost_at) WHERE lost_at IS NOT NULL;
```

Why this shape:

- **`next_fire` apart from `remind_at`.** `remind_at` is what the person chose;
  `next_fire` is the scheduler's work list. After a one-off reminder fires,
  `next_fire` is NULL and the row leaves `todos_due`, so the scheduler's index
  holds only pending firings, never the history. One that
  repeats sets `next_fire` to the next occurrence without touching `remind_at`.
- **`sort_key`, not `ORDER BY remind_at`:** SQLite sorts NULLs first and
  PostgreSQL last; a NOT NULL key gives the same order and the same cursor on
  both, as `schema.sql` requires of every ordered list.
- **Limits** (fixed by the product, constants in code): at most **1,000 open
  to-dos** per person; at most **200 done** kept per person (marking one done
  deletes the oldest past 200 in the same transaction: no daily scan, no extra
  index); `title` 1 to 200 characters, one line; `page_title` cut to 200.
- **Cost:** about 400 bytes per to-do with its indexes. 100,000 people with 20
  to-dos each is 2 million rows, about 0.8 GB. Every read is one range of one
  index; the scheduler reads only due rows.

**Repeats** (built after step 1; the rule is Core's `client/todos/repeat`, one
code for this server and a phone's engine, and Core's docs/api.md, "Repeats", is
its contract):

- `rrule` holds the parts of RFC 5545 that are used, on one line:
  `DTSTART=2026-12-22T09:00;FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,FR;UNTIL=2027-06-30`.
  `FREQ` is `DAILY`, `WEEKLY`, `MONTHLY` or `YEARLY`; `BYDAY` only with weeks;
  `UNTIL` a day, that day included. `DTSTART` is the first time by the clock of
  `tz`: the 31st stays the 31st after a short month, and a time that was put off
  does not move the ones after it. `MOVED=2026-12-26T09:00`, a part of our own, is
  there while the to-do is at another time than the rule's: the time of the rule it
  stands for, by the same clock. The rule goes on after that one, so a time moved
  earlier and finished does not come again. It needs no column. The API gives and takes it as `repeat`; `rrule`
  in a body is refused.
- **Finishing moves on.** `done: true` sets `remind_at` to the first time of the
  rule after now, after the present time and after `MOVED`, and the to-do stays
  open; with no time left it is done. An app sends the time it worked out at the
  tick instead, so that a tick that arrives days later finishes one time only. No row is made for a time.
- **Not finished, it reminds again.** A claim sets `next_fire` to the next time of
  the rule after now and after `MOVED`, in the statement that ends the firing, so there is one
  pending time and never a list of them; `remind_at` stays at the time that is
  overdue. What passed while the server was down is one reminder.
  The time a reminder names is the rule's, also when a restored server put the
  firing back to an hour at which no email leaves.
- **`updated`** changes with every change by the person, also when a to-do moves
  on, and never with a firing. With `asOf`, the server's time in the answer of the
  list, a phone and the server can tell which list the phone has.

**Reserved, not created in step 1** (each in its own later step; the shapes are
fixed now so that nothing above changes):

- **Phone push and Web Push**: `channels` bit 4, and a table
  `push_targets (id, user_id → users ON DELETE CASCADE, kind 'webpush' | 'apns' | 'fcm',
  endpoint, keys (sealed with internal/secret), session_id (the app session or
  grant it belongs to; ends with it), created, last_ok, failures)`, index
  `(user_id)`. Registering a device belongs to the native sign-in work; this
  milestone only delivers to what is registered. The reserved routes are the ones
  Core's docs/api.md already names: `GET /api/notifications/push` (the VAPID
  public key), `PUT` / `DELETE` of a subscription.
- **Snooze**: needs no column. It is a new `remind_at` (and `next_fire`). The
  notification's payload carries the to-do id so that a "Remind me again in 1
  hour" button on the notice (with push, later) is one `PATCH`.
- **Calendars**: the to-do's `id` is its iCalendar `UID`. A read-only feed
  first (`GET /ical/{secret}.ics`, a per-person secret that can be reset, VTODO
  and VALARM), then two-way CalDAV or Google: a table `todo_links (todo_id →
  todos ON DELETE CASCADE, link_id, remote_uid, etag, synced)` per connected
  calendar.

## 3. The scheduler

One goroutine in the server process (`internal/todos`), with an injected clock
(`Now` and a timer) so tests run it on a fake one.

- **Finding what is due.** It sleeps until the earliest `next_fire`
  (`SELECT MIN(next_fire)`: one seek on `todos_due`). A write that sets a
  `next_fire` earlier than the current wake-up wakes it, in memory; nothing
  polls. Times are whole minutes (a `remindAt` is truncated to the minute), so
  reminders at the same minute fire together and the scheduler wakes at most
  once a minute while anything is due, and not at all otherwise.
- **Claiming a batch.** On waking it reads up to 200 due rows
  (`WHERE next_fire <= now ORDER BY next_fire LIMIT 200`, a range of
  `todos_due`) and handles them in transactions of up to 50. For each row, in
  one transaction: `UPDATE todos SET next_fire = NULL, fired_at = :now, rev =
  rev + 1 WHERE id = :id AND next_fire = :seen` (a compare-and-set: of two
  processes, or a firing and an edit, only one wins); if it changed one row,
  insert the notification and, for email, the `mail_outbox` row. Committed, the
  firing has happened exactly once in the database; not committed, nothing
  happened and the next wake-up takes it again. It repeats until nothing is due,
  yielding between batches.
- **At-least-once outside the database, idempotent inside.** The in-app
  notice is written in the claiming transaction, so it is never doubled. Email
  goes through `mail_outbox` (the durable path of link-free notices, owner's
  answer of 2026-12-08): queued again after a restart within 24 hours, unless
  it was just being handed to the mail server when the server stopped. That one
  may have been accepted, so it is not sent again: an email never arrives twice.
- **Restarts.** Nothing is kept in memory that a restart needs: at start the
  scheduler reads `MIN(next_fire)`, and everything that fell due while the server
  was down fires at once, oldest first. A firing more than **1 hour** late is
  written in-app with `late: true` and sends no email (a stale email is noise);
  a firing is never dropped for being late.
- **Load.** The scheduler does the least it can and steps back when the server
  is busy:
  - batches are small (50 rows) and each one is a short transaction, so SQLite's
    single writer is never held long;
  - when the mail queue is more than half full (`mail.Stats().Waiting`), or a
    tenant's sender is at `MaxPerSender`, rows that would send email are left
    due and tried at the next wake-up (in-app-only rows go on); after 1 hour they
    fall under the "late" rule above;
  - in the storage pressure's critical band it writes in-app notices only.
  It takes no slot of the jobs runner: a firing is a few row writes, not a job.
- **Time and zones.** Every instant is stored in UTC milliseconds. `tz` is the
  IANA zone the person's browser reported when the time was chosen
  (`Intl.DateTimeFormat().resolvedOptions().timeZone`), checked with
  `time.LoadLocation`; the server embeds `time/tzdata` (about 450 KB of binary;
  the alpine image has no zoneinfo, and the desktop build needs the same). A
  one-off reminder is an instant, so daylight saving time does not move it. For
  repeats the next occurrence is the rule's wall time in `tz`: a wall time
  that does not exist (spring forward) fires at the first minute after the gap; a
  wall time that occurs twice (fall back) fires at the first of the two. `tz`
  also formats the time in the email.
- **Two processes.** The compare-and-set claim is safe if a standby ever runs
  the scheduler too (reserved.md §16); sending mail stays behind the outbox's
  own single place, where a lease check can be added.

## 4. Delivery

At a firing, for each claimed row, with the person and the space read once per
batch (one `IN` query each):

1. **Skip silently** when the account is disabled or deleted, or the person can
   no longer read the space (the same check as `GET /api/spaces`: direct
   membership, groups, the tenant membership not suspended, the space not
   deleted). For a lost space the row's `lost_at` is set (once); nothing is
   sent, and no title is written anywhere.
2. **The title.** A to-do with no page: `title`. A page to-do: when the space is
   open, its index is read for the page id (one indexed lookup) and
   `page_title` is updated if it changed; when the space is closed it is not
   opened, and `page_title` is used. A page that the open index no longer has is
   reported with `pageGone: true` and no link.
3. **In-app notification**, kind `todo` (the reserved kind gets its producer
   "the to-do scheduler"), `ref` the space id (`''` for a to-do with no page),
   tenant the space's tenant (the default tenant for none), payload
   `{"todo": id, "title", "space": name | "", "page": id | "", "at": remindAt,
   "late"?: true, "pageGone"?: true}`. As with every kind, the notice records
   what was true when it was made, by someone who could read it then. The bell's
   60-second poll and the browser notice (or the shell's `notify.show`) show it
   as they show any kind.
4. **Email**, when the row has the email channel **and** the setting `todos.email`
   is in effect **and** the person's primary address is verified:
   - Kind `todo_reminder` in `internal/mail`, rendered in the person's language
     (`users.lang`), the time in `tz`. Sent by the space's tenant's sender when
     it has one (`mail.ownSender`), else the site's, by the existing routing.
   - Reminders of one person claimed in the same batch become **one email**
     listing up to 10 of them ("and 3 more").
   - At most **20 reminder emails per person per hour** (in memory, by the
     existing `internal/ratelimit`); beyond that the notice is in-app only.
   - The link is the page (`/s/{space}/p/{page}`) or the to-do list (`/todos`),
     on the tenant's public URL; it carries no token. The footer says why the
     email was sent and links to the to-do list, where email can be turned off.
     One-click unsubscribe (RFC 8058) needs a signed token and is left for later.
5. **`todos.email`**: a new layered setting, Bool, layers Site and Tenant,
   default `true`, `Lower: Allow` (a site may default it, restrict it or lock
   it; a tenant decides inside that). It is read for **the space's tenant**: an
   organisation decides whether reminders about its pages may leave by email.
   A to-do with no page, and one on a personal-home space, follow the site's
   value. When it is off, the row keeps its email choice (it counts again when
   the setting is turned on) and the UI says so (section 6).

**Page deleted, moved, access lost.**

- *Moved or renamed:* nothing to do; the page id is the link, the title is
  refreshed when read.
- *Deleted* (in the recycle bin or gone): the row stays; it fires with
  `pageGone`, and the list shows "This page was deleted". Restoring the page
  restores the link. The person removes the to-do when they wish.
- *Space deleted for good:* the rows go with it (`ON DELETE CASCADE`).
- *Access lost* (removed from the space or its group, suspended or removed from
  the organisation, the space moved somewhere the person is not): found at a
  firing or when the list is read; `lost_at` is set. Such a row never fires,
  and the list shows it without its page title, space name or link
  ("A page you can no longer open"), only the person's own `title` if they
  wrote one. Regaining access clears `lost_at`. The daily pass deletes rows lost
  for more than 30 days (range of `todos_lost`).

## 5. API

Core's docs/api.md gains a section "To-dos", in its usual style; this is its
content. Accounts mode, signed in, a browser session. In single-user mode every
route answers `404` (as the drop area: the local engine has no to-dos yet). The
routes are the caller's own, as the drop area's: they take no user, an API token
or an OAuth access token gets `403 token_scope`, a view as a person
`403 view_as_read_only`, `PetalBook-Scope` on them `400 invalid`. A session made
by an organisation's single sign-on by the domain rule sees only the to-dos of
that organisation's spaces.

**To-do**:

```json
{"id": "01JF8Y2K3M", "title": "", "space": {"id": "6FAVM4ZE32", "name": "Home"},
 "page": "01FXPLAN04", "pageTitle": "交水电费", "access": "ok",
 "remindAt": "2026-12-22T01:00:00Z", "tz": "Asia/Shanghai",
 "email": true, "emailAllowed": true, "repeat": null,
 "done": null, "firedAt": null, "rev": 3,
 "created": "2026-12-20T08:00:00Z", "updated": "2026-12-20T08:00:00Z"}
```

`space` and `page` are null for a to-do with no page. `access` is `ok`, `lost`
(no `space`, `page` or `pageTitle`: section 4) or `gone` (the page was deleted).
`emailAllowed` is `todos.email` in effect for the space's tenant (for the site
when none). `repeat` is the rule (section 2), null for once.

| Route | Body | Answer |
|---|---|---|
| `GET /api/todos?state=open\|done&cursor=&limit=` | | `{"items": [To-do], "next": "…", "asOf": "…"}`. `open` (default): by `sort_key`, then id (overdue and upcoming by time, those with no time last); `done`: newest first. `limit` 1 to 100, default 50. Page titles are refreshed from the indexes of spaces that are open (one query per open space, for the ids on the page); closed spaces are not opened. |
| `GET /api/todos/due?before=<RFC 3339>` | | `{"count": n}`: open to-dos with a time before `before` (the client sends the end of its local today), counted on `todos_open`, stopping at 100. The web asks it with the bell's poll. |
| `POST /api/todos` | `{"title", "id"?, "remindAt"?, "tz"?, "repeat"?, "passed"?, "email"?, "done"?}` | `201 To-do` with no page. `id` is given by the device that makes it; one the person has already is `200` as it is now. |
| `GET /api/spaces/{space}/pages/{id}/todo` | | `{"todo": To-do \| null}`: the caller's to-do on the page (one seek of `todos_page`). |
| `PUT /api/spaces/{space}/pages/{id}/todo` | `{"remindAt"?, "tz"?, "repeat"?, "passed"?, "email"?, "title"?, "done"?, "rev"?}` | `200 To-do`, made or changed (setting a time on a done one reopens it). Needs read permission in the space; the page must exist. |
| `DELETE /api/spaces/{space}/pages/{id}/todo` | | `204`. |
| `PATCH /api/todos/{id}` | `{"title"?, "remindAt"?: … \| null, "tz"?, "repeat"?: … \| null, "passed"?, "email"?, "done"?: bool, "rev"?}` | `200 To-do`. |
| `DELETE /api/todos/{id}` | | `204`. |
| `POST /api/todos/email` | `{"email": false}` | `{"changed": n}`: the email choice of all the caller's open to-dos at once. |

- `remindAt` is RFC 3339 with an offset; it is truncated to the minute and must
  lie between one minute ago and five years ahead. `tz` is required with it.
  `null` in a `PATCH` removes the reminder and its rule (the to-do stays).
- `passed: true` puts an earlier state back ("Undo"): `remindAt` may lie up to five
  years back, and such a time does not fire.
- `rev`, when given, must equal the row's (`409 todo_changed` with the current
  To-do otherwise); without it the last write wins. Native clients that edit
  offline send it.
- A new reminder takes the email choice the client sends; the web sends the
  person's preference `pb.todos.email` (in `.petalbook/prefs.yml`, default
  `true`: the owner's answer to question 2, section 11).

Errors (each with its translation in both languages, by the existing test):

| Code | Status | When |
|---|---|---|
| `invalid` | 400 | a bad title, time, zone or `repeat`, an `rrule`, a scope header |
| `not_found` | 404 | not the caller's, gone, or a space or page the caller cannot read (the same answer for all) |
| `todo_changed` | 409 | `rev` does not match; the body has the current To-do |
| `todos_full` | 409 | the caller has 1,000 open to-dos; `{"limit"}` |
| `rate_limited` | 429 | more than 120 writes a minute by one person |
| `token_scope`, `view_as_read_only` | 403 | as above |

**MCP and tokens (later):** a token scope `todos` and the tools `todos_list`,
`todo_create`, `todo_update`; noted in 5.9.

## 6. UI (Core web)

- **Sidebar**: an entry "To-dos" (待办) after "Recent", with a count badge of
  overdue and due-today to-dos (`GET /api/todos/due`, asked with the bell's
  60-second poll, only while the window is in front). It opens `/todos`.
- **`/todos`**: one list of the person's to-dos across every space the session
  reaches, each row labelled with its space (see question 3). Groups: Overdue,
  Today, Upcoming, No time; Done is a collapsed group at the end. "Today" is the
  browser's local day. At the top, an input "Add a to-do" with a time button.
  A row: a checkbox, the title, the time, the space; the title opens the page.
  Rows that are `lost` or `gone` are muted and say why.
- **On a page**: "Remind me…" in the page's header actions (a bell icon; in
  the "more" menu on phones). When set, a line under the properties:
  "Reminder: Tue 22 Dec, 09:00 · Only you can see this" with Change and Remove.
  It is not a property of the page and never goes into the file. The picker:
  - quick picks: "Later today" (3 hours from now, rounded to the hour; hidden
    after 18:00), "Tomorrow, 09:00", "Next Monday, 09:00", and, for each `date`
    field of the page's type that has a value, "On {field title}, 09:00" (the
    date is read once when chosen, not followed);
  - "Custom…": a date and a time input (the system's pickers on touch);
  - "Also send me an email", hidden when `emailAllowed` is false; then the
    picker says: "Email reminders are turned off for this organization." For
    those who may change `todos.email`, a link to that setting in the console
    follows ("Change this in Settings → …", the path the console has then).
- **Notification text** (en-US / zh-CN, following docs/design/copy.md; new
  terms "to-do" / 待办 and "reminder" / 提醒 added to its table):
  - title: "Reminder: {title}" / "提醒：{title}";
  - body: "{space} · {time}" / "{space} · {time}"; with `late`: "Sent late
    because the server was unavailable." / "因服务器暂不可用，此提醒延后发送。";
    with `pageGone`: "This page was deleted." / "此页面已被删除。";
  - email subject as the title; body: the title, the space, the time in the
    person's zone, a button "Open the page" / "打开页面", and the footer "You
    receive this email because you set a reminder in PetalBook. Manage
    reminders: {link}" / "你在 PetalBook 中设置了提醒，因此收到此邮件。管理提醒：{link}".
- **Phones and tablets** (375 and 768 wide, and landscape): the picker is a
  bottom sheet on phones and a popover on wider screens; list rows and the
  checkbox have a 44px tap area on touch (`pointer: coarse`); the time chip
  wraps under the title instead of widening the row; no horizontal scroll;
  date and time inputs at 16px or more (no iOS zoom). The sidebar entry is in
  the drawer on phones.

## 7. Permissions and organisations

- **Whose:** the person's alone. No administrator route lists or reads another
  person's to-dos, at the site or in an organisation's console (as the drop
  area). Organisations manage memberships, not people's to-dos.
- **Personal and shared spaces:** the same rules; read permission is enough to
  set a reminder on a page (a reader may want to be reminded).
- **Organisations:** a to-do is not owned by the organisation of its space; the
  organisation controls only `todos.email` for its spaces, and access through
  membership as everywhere. A space that moves to another organisation keeps its
  to-dos; the new organisation's `todos.email` applies from then.
- **Disabled accounts:** nothing fires (section 4); firings that fall while
  disabled are dropped, and the rows stay. Deleting the account deletes them.
- **Removed from a space:** `lost` (section 4): no firing, no title, cleaned
  after 30 days unless access returns.

## 8. Tests and pull requests

**Tests**

- *Store, on SQLite and PostgreSQL* (`make test-postgres` before each commit):
  create, change, done, reopen; one row per person and page; the same order and
  cursors on both databases (to-dos with and without a time); the 1,000 / 200
  limits; cascade on space and user deletion; the compare-and-set claim with two
  claimers (one wins); EXPLAIN tests that the list, the count, the due scan and
  the page lookup use their indexes (as `db_explain_test.go`).
- *Scheduler, with a fake clock:* fires at the minute and not before; a write
  that moves the time earlier wakes it; restart catch-up in time order; more
  than 1 hour late gives `late` and no email; a full mail queue leaves email rows
  due while in-app rows go on; coalescing into one email; the 20-an-hour cap;
  disabled account, lost access (no title anywhere, `lost_at` set), a deleted
  page (`pageGone`); `todos.email` off at the site, locked, off for one tenant;
  an unverified address sends nothing; a zone given and the time rendered in it.
- *API:* every route's errors; `token_scope`, view-as, the scope header, the
  single sign-on session that sees one organisation only; a space the caller
  cannot read is `404` like a missing one.
- *Web:* grouping by local day in a fixed zone; quick picks computed in a fixed
  zone and clock; the picker hides email when not allowed; `notifyKinds.json`
  and both languages of the `todo` kind and every new string; a check at 375,
  768 and a landscape phone in the browser pane.

**Pull requests** (one per side, reviewed part by part on the branch):

1. **Core**: the docs/api.md section "To-dos", the `todo` row of the
   notification table filled in, `todos.email` under the settings, the terms in
   copy.md; then the web: the sidebar entry, `/todos`, the page's reminder line
   and picker, the notice text, mock fixtures (the 日程 folder gets a few
   reminders). Merged first: it is the contract.
2. **Server**: the table, `internal/store/todos.go`, `internal/todos` (the
   scheduler), the routes, the mail kind, the setting, the daily pass's purge of
   lost rows, and the Core bump. Built against the contract while the Core PR is
   reviewed; merged after it.

## 9. Not in step 1

Phone push and Web Push (`push_targets`); snooze buttons on
the notice and in the email; following a page's date field; marking the page's
own status done along with the to-do; checklist-line reminders; assigning to
others; calendars (the feed, then CalDAV / Google); MCP tools; one-click
unsubscribe; reminders in single-user mode and in the native apps' local place
(through the shell, see below).

## 10. Where this meets the native-app work

| Meets | How it stays clear |
|---|---|
| **Notifications** | A to-do's notice is a row of the existing table with the reserved kind `todo`. The bell, `BrowserNotifier` and the shell's `notify.show` show it with no change; the bridge (Core docs/design/apps.md §7) gains no call. Phone push is reserved here as `push_targets` and channel bit 4; registering devices is the native sign-in work's, delivery is a later step of this one. |
| **Sync of page headers** | Nothing is written into a page's file or `.petalbook/`, and no commit is made. Offline copies, the `apply` route (apps.md §9.3 C) and the per-page merge see no difference. A page id is the only link, and it never changes. |
| **Offline clients** | The routes are online-only in step 1. Each to-do carries `rev` and `updated`, so an app can keep a read-only copy now and queue edits later with `409 todo_changed` to resolve them; no route shape changes for that. A local place (no account) has no server to-dos; local reminders through the shell (a reserved call `notify.schedule`) are for the native team to decide. |
| **Native sign-in** | The routes take a browser session in step 1; an app session made by the handoff counts as one. No new grant or audience is added. |
| **Files touched** | Server: `schema.sql` (one new table, appended), new `internal/store/todos.go` and `internal/todos`, one route file, `internal/mail/templates.go` (a kind), `internal/settings/registry.go` (a key), `store.NotifyKinds` (a producer string). Core: docs/api.md (a new section, one table row), copy.md, `AppSidebar.tsx` (one entry), new web components, the `notify` texts. None of `web/src/lib/shell.ts`, sign-in, sync or the engine. The small shared edits (`AppSidebar.tsx`, the `notify` texts) are made against the latest main, right before merging. |

## 11. The owner's answers (2026-12-21)

The three questions of this design were answered on 2026-12-21; the sections
above are written to match.

1. **To-dos without a page: yes.** "Pay the water bill" typed straight into the
   sidebar is a to-do with no page, the same row.
2. **Email for a new reminder: on by default** (the owner chose this over the
   recommended "off"). It stays a per-reminder toggle ("Also send me an email");
   the person's last choice is remembered as their preference `pb.todos.email`
   (default `true`). Email still goes only to a verified primary address and only
   where the layered setting `todos.email` allows it.
3. **The list shows every organisation's to-dos together**, each labelled with
   its space, with a filter by organisation when the person is in more than one.
   A session limited to one organisation by its single sign-on sees only that
   organisation's to-dos.
