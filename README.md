# PetalBook

English | [简体中文](README.zh-CN.md)

A self-hosted writing and notes app. Pages are Markdown files in a Git
repository, edited in the browser without needing to know Markdown.

**Status: early.** Everything planned for the first phase is in place:
accounts and spaces, following a remote Git repository, drafts and page
history, attachments, card view, quick notes, three ways to edit, Markdown
import, and a Chinese and English interface. It has not seen long real use yet.

## Run

**One program, web app included.** Needs Go, Node.js and, the first time, the
network: the web app is
[PetalBook-Core](https://github.com/PetalBook-Official/PetalBook-Core)'s, and
`make release` builds it from the source of the Core version `go.mod` pins.

```bash
make release
```

```bash
./petalbook serve --space ~/notes
```

Then open http://127.0.0.1:8080. The web app is embedded in the binary, and
single-user mode listens on this machine only. Without Node.js, `make build`
builds the API only, and `/` then says the web app is not built in.

Multi-user mode takes `--data` instead of `--space`: on the first start the log
gives a link for creating the administrator, and when nobody can sign in,
`petalbook user add|passwd|list` edits the data directory directly. The state
database is SQLite by default; set `PETALBOOK_DATABASE` to use PostgreSQL.
`petalbook serve --help` lists every option (each can also be set with an
environment variable named `PETALBOOK_` plus the option name in capitals).

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com
```

**First-start profile.** `--profile cn` writes a stricter set of site defaults
once, when the state database is empty (the first start): sharing that lets
content leave the organisation (API tokens, MCP) is off by default, and GitHub
stays on (reachable from China, only slow). They are ordinary site values that
administrators can change one by one; profiles cannot be switched later: on a
database that is already set up the same `--profile` is ignored with a log line,
a different one is refused.

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com --profile cn
```

**PostgreSQL.** Make a database of its own with the builtin `C.UTF-8` locale
(PostgreSQL 17 and later), so that sorting and case do not follow the operating
system's locale, as with SQLite; the server warns at start when the database's
locale is not C (every text column is `COLLATE "C"`, so the data is right
anyway, but other things would follow the locale).

```sql
CREATE DATABASE petalbook OWNER petalbook TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8';
```

```bash
PETALBOOK_DATABASE='postgres://petalbook:…@db.example.com/petalbook' ./petalbook serve --data ~/petalbook-data
```

(On PostgreSQL 16 and earlier use `CREATE DATABASE petalbook TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C.UTF-8'`,
or `LOCALE 'C'`.)

Until the first release the state database has one baseline schema
(`internal/store/schema.sql`), edited in place with no migrations; the database
records which baseline made it, and a development or demonstration database made
from another baseline is refused at start and must be made again.

**Updating.** From the first release on, a new version upgrades the state database of an
earlier one when it starts, before it serves; an update of the server is to stop it and to
start the new version on the same data. The upgrade happens wholly or not at all: whatever
stops it, the database is as it was. The log says that it is upgrading, from which schema
to which, and where the copy is.

- *Before:* make a backup with the version that runs (`petalbook backup create`, below). It
  also holds the spaces and the files; restoring it is the way back to that moment. Stop
  the old server; with PostgreSQL, also any other that uses the database.
- *The copy:* the server first writes the database as it was to
  `before-upgrade/schema-N.db.gz` in the data directory (in single-user mode, in the state
  directory), and removes it after 7 days. It is a compressed SQLite file, for PostgreSQL
  too. While it upgrades it needs room for about twice the size of the database and 64 MB
  (for PostgreSQL, which keeps long texts compressed, twice what they take uncompressed: that
  can be several times the size PostgreSQL gives); what stays is much smaller. Without the room it does not start, says how much is needed, and has changed nothing.
  `--upgrade-copy=false` makes no copy.
- *Going back:* the version before refuses an upgraded database. Stop the server, remove
  `petalbook.db`, `petalbook.db-wal` and `petalbook.db-shm`, unpack the copy with
  `gunzip -c before-upgrade/schema-N.db.gz > petalbook.db` in the data directory, as the
  user the server runs as, and start the version before. (In single-user mode the file is
  `state.db`, in the state directory.) With PostgreSQL, do the same and start it without
  `--database`; to return to PostgreSQL, back that up and restore it into an empty database.
  What the database took in since the upgrade (drafts, accounts, settings) is lost; pages
  that were saved are in the repositories of their spaces. Attachments on the server's disk
  are not in the copy: files uploaded since, or moved to the disk since, are still there but
  have no entry in the database, and spaces whose attachments left the disk since look for
  them there. Run `petalbook attachments check` (below), which lists both, or restore the
  full backup made before the upgrade instead.

The commands that work beside a server (`user`, `token`, `draft`, `security reset`,
`backup`) do not upgrade a database: start the server of the new version first.

**Container image.** The image has `git` and `ssh`, runs as a non-root user and
keeps its data in the volume `/data`. The default command is
`petalbook serve --data /data --listen :8080` (multi-user mode). `--public-url`
is the address people open in the browser and must be set (or use the
environment variable `PETALBOOK_PUBLIC_URL`); otherwise the browser's requests
are refused as cross-site. Behind an https reverse proxy, give the proxy's
address.

```bash
docker build -t petalbook .
```

```bash
docker run -d --name petalbook -p 8080:8080 -v petalbook-data:/data \
  -e PETALBOOK_PUBLIC_URL=https://notes.example.com petalbook
```

To run another command, put its arguments after the image name, for example
`docker run --rm -v petalbook-data:/data petalbook user list --data /data`; to
mount a host directory on `/data`, pass `--user` with a user that can write it.
The binaries and image of a release are built when a `v*` tag is pushed
(`.github/workflows/release.yml`).

**The apps for phones.** An app signs in through a provider (Google, GitHub, an
organization's single sign-on) or with a passkey only on a server that names it. Take the
team and bundle id from the Apple developer account, and the package and the SHA-256
fingerprints of its signing certificates from the Android build or the store's console:

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com \
  --apple-app-id <TEAMID.bundle.id> --android-app <package>:<sha256>[,<sha256>]
```

`--android-app` can be repeated; the environment variables are `PETALBOOK_APPLE_APP_ID` and
`PETALBOOK_ANDROID_APP`. The address has to be https and reachable from the internet, as
Apple and Google read the files at `/.well-known/` from it.

**Interface updates for the apps.** Only the server the apps are built for needs
this; without it `/app/ui/` answers that nothing is offered. The files are made
and signed on another machine with Core's `scripts/interface` ([its
steps](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/CONTRIBUTING.md#updates-of-the-apps-interface));
the private key and the record never come to the server.

```bash
./petalbook serve --data ~/petalbook-data --public-url https://notes.example.com \
  --interface-dir /srv/petalbook-interfaces --interface-key <public key> --interface-reserve-key <reserve public key>
```

The folder holds `ios.list` and `ios/<version>.zip` (`android` and `desktop` the
same way) and may be read-only for the server. Upload the archives first and the
list last, each under another name and then renamed. The server checks the
folder at start and then every 15 seconds, without a restart: the signature,
that the list is not older than the last good one it saw, and the size and hash
of every archive in it. A list that is wrong, cut or older is not offered; the
log says why (`interface updates are not offered`), and the list before stays
while the server runs and its archives are there. After a restart only the list
in the folder counts. A newer list whose archives are missing ends the offer
until they are there; the older list is not offered again, even if it is put
back. To withdraw an interface, sign a new list without it; to stop at once,
delete `ios.list`. An interface that apps already use is replaced only by a
higher one.

**Places of addresses.** The audit log shows where each address is, from a
database in `ip-places/` of the data directory: by default DB-IP City Lite
(about 125 MB), renewed monthly by a server with a `--public-url` that is not on
this machine. An administrator chooses the source instead (DB-IP City or
Country, GeoLite2 City, IPinfo Lite, a MaxMind DB file at a download address),
or none. A backup can leave the directory out, as `backup create` does: all of
it is fetched again. To use a database of your own, put it at
`ip-places/own.mmdb`, choose "Own file" and keep a copy elsewhere. The details of one address can also be asked of an
online source, off until an administrator switches it on: ipinfo.io, MaxMind
(GeoLite, GeoIP City Plus, GeoIP Insights), IP2Location.io, Ipregistry,
ipgeolocation.io, ipdata, or an address of your own that answers in JSON.

What leaves the server: a download from the chosen source of the database, with
its account, key or token where it needs one; and, only when the online details
are on and a site administrator asks, that one address to the chosen online
source, with that source's key. "Test" sends the address of a public name server
in the same way. Addresses of your own are `https` on public hosts; a server
started with `--remote-unsafe` also takes `http` and private ones.

**One process per data directory.** `serve` holds a lock on the data directory
(in single-user mode, the space's `.git` folder) while it runs. A second process
waits up to `--lock-wait` (default 60 seconds) and then exits with a message; the
system drops the lock when a process ends or crashes. In a rolling restart the
new process waits for the old one to stop, which is a few seconds of 503 for
requests; with a container orchestrator, stop the old container before starting
the new one (do not run two `docker run` on the same volume at once). With
PostgreSQL the state database is shared, but the spaces are in the data
directory, so the lock is still one per directory. Two servers on one state
database are not supported, PostgreSQL included. The `user`, `security reset`,
`token` and `draft` commands use only the state database and are meant to run
beside the server, so they do not take it; nor does `backup create` (below),
unless you give it `--offline`.

**Backup and restore.** `petalbook backup create --data DIR -o site.zip` backs up a
whole accounts-mode data directory into one ZIP, while the server runs. It holds
every table of the state database (a logical dump, read in one snapshot), the
server's secret key, the Git repository of each space that has a clone on this
machine (and of each item in the recycle bin), the index of each evicted space,
the attachments kept on the server's disk (`attachments/`, with those a cleanup
removed while they can still be brought back; those that share a file are in it once), and the plain files that belong to
people's data: avatars, the drop area, images of reported pages, feedback
screenshots, SSH host keys. Invitations, the word filter, blocks, reports and
announcements are in the database, so they are in it too. It leaves out what is rebuilt or fetched again: work trees and indexes,
published pages, finished exports, caches of attachments and of daily sentences,
attachments a device had sent ahead of a change, and `ip-places/` (keep a copy of
an own file there yourself). The folder of `--interface-dir` is outside the data
directory and not in it. `internal/backup/decisions.go` lists every table and
folder with the decision. A space that lives on
its remote only (archived, or evicted with no index left), and the contents of
attachment repositories and buckets, are referenced by the database and not
copied: if that remote is lost, the backup cannot bring the content back.
`create` writes to a file made beside its final name and moved into place when it
is whole (nothing is left after an error or an interrupt), `-o -` streams to
standard output, a directory gets a file named for the time, and `--overwrite`
replaces an existing file. It runs at the lowest priority and rests between
chunks (`--fast` turns that off).

The backup is consistent in this sense: the database is read first, in one
snapshot, and the repositories after it (history only grows, so every commit the
database names is in the copy). A space comes back as of its last commit when it
was copied; changes still waiting to be committed (up to `--commit-max`, 10
minutes of continuous typing) are not in it, while drafts, which are in the
database, are. `--offline` takes the data lock instead, so it fails while a
server runs, and refuses spaces a crash left uncommitted changes in (start the
server on the directory once and stop it). The summary names the spaces that had
changes waiting. A space that is deleted, brought back, evicted or fetched again
while the backup is made is looked for in its new place.

The attachments on the server's disk are those the database names in the snapshot:
one that is added later is not in the backup, though a page saved while the backup
runs may name it. The server deletes no attachment file from before the snapshot
until they are copied, which is done before the repositories; a second backup that
starts meanwhile waits, so that deletes get their turn. Each file is compared with
the size and the SHA-256 in its row: one that is missing or different is named, the
others are backed up, and the backup is incomplete (below). A different file is
kept and restored as it was found.

**Checking the attachments on the disk.** `petalbook attachments check --data DIR`
compares the files in `attachments/` with the database: every attachment, those a
cleanup removed and that can still be brought back too, has its file with the right
size, and every file there is one the database names. `--read` also compares each
file's SHA-256, `--space ID` looks at one space, `--json` prints one object, and
`--database` is as for the other commands. A file nobody knows is listed with its
SHA-256. No attachment and no record is changed, and it may run while the server
does: what looks wrong is looked at a second time before it is said. It ends with 0
when nothing is wrong, 3 when it found something, and 1 when it could not look (the
disk is not mounted, or the folder belongs to another database) or not at
everything: a folder of a space that cannot be read is named and the others are
checked. With `--json` the object is printed also then, with `error`. Site
administrators see the counts, the files found missing while serving, and whether
deletes are waiting at `GET /api/admin/storage/attachments`.

**One damaged space does not stop the others.** An object that is lost, or a file a
power cut emptied, is found when the backup is made (`git fsck` of each repository;
`--no-fsck` leaves it out): what can be read of the space is in the file, and the
backup is incomplete. A restore puts back what is there of such a space, does not
take its lost pages for deleted ones, and names it at the end. What is missing or
damaged goes to standard error in `create`, `verify` and `restore`, also with
`--quiet`, and has an exit status of its own: 0 is whole, 3 is done and incomplete,
1 is failed (for `verify`: not valid). Have a scheduled backup tell you about 3.

**The file holds the secret key**, so it is as sensitive as the data directory
and is made with mode 0600. It is not encrypted; encrypt it before it leaves the
machine, for example `petalbook backup create --data DIR -o - | age -r KEY >
site.zip.age`. A key that comes from `PETALBOOK_SECRET_KEY` is not in the file:
set the same value when restoring.

`petalbook backup verify site.zip` checks a file without unpacking it (every
entry's SHA-256, every table's row count, that each ref points at an object the
file holds, and that the attachments and their rows agree, both ways) and exits 1
when it is not valid. It does not walk the history behind those refs; `create` and
`restore` do. It also says whether this version can restore the file: the database of a
backup of an earlier version is upgraded as it is restored, and a backup of a newer
version is refused, as is one of a development build whose database is laid out
differently (use the build that made it). `petalbook backup restore
site.zip --data NEW_DIR` builds the directory beside its final place and moves it
there when whole: the directory must not exist or be empty, and the database must
be new, a SQLite file (by default `NEW_DIR/petalbook.db`) or an empty PostgreSQL
database given with `--database`. The database need not be of the kind the backup
was made from: a SQLite backup restores into PostgreSQL and back. A key that does
not match the backup's fingerprint is refused (`--ignore-key` restores anyway).
Until the database is loaded and everything is on the disk, the file
`.petalbook-restoring` stays in the directory and `serve` refuses to start there;
the restore removes it at the end. PostgreSQL's own continuous
archiving (WAL) remains the way to restore to within minutes; the backup is for a
daily copy off the machine.

**After a restore the server does nothing outward by itself** until an
administrator lets it go. People can sign in and work, and what they do is done
as usual (codes by mail and pushes of what they save included). What waits: mail
that was in the queue, notices of changed terms, reminders, saving drafts that
were left alone, syncs with remotes, publishing to GitHub Pages, jobs from before
the restore (moves of repositories among them), deletions of attachments on the
server's disk and in object storage, the recycle bin, deletions of accounts that
are due, and the rechecks of domains. Scheduled announcements are not sent by any
server yet. The hold outlives restarts, and the log names it at each start.

Connections to GitHub, GitLab and Gitea that came with the backup are used until
their access token ends (some hours) and are not renewed meanwhile: a renewal would
end them on the first server. After that, what needs them answers that the server
has not been released; a person who connects the account again goes on at once.
Disconnecting an account is not held: it ends the authorisation at the host, for the
first server too.

1. Start the restored server and check it: sign in, open some spaces.
2. Stop the server the backup was made from for good. Two servers on the same
   remotes and mail accounts publish over each other and tell people twice.
3. `petalbook backup held --data DIR` shows how much waits, and `petalbook backup
   release --data DIR` lets it go (both with `--database` where it is not in the
   directory; the server may run, and goes on within seconds). The mail that
   waited is dropped, since the first server may have sent it; `--send-mail`
   sends what is less than a day old. Reminders that came due are shown in the
   app and not mailed.

**A restore undoes what was done after the backup**, deletions and safety
measures included. Do these again before you release the server: accounts that
were deleted since, content removed after a report, blocked or disabled people,
sessions and tokens that were ended, changed passwords. Keep the list of accounts
deleted since the oldest backup you hold outside the server (their ids are in the
audit log). For the same reason, delete old backups after a fixed time, and state
that time in the site's privacy policy: until then a deleted account's data is
still in them. The app stores ask for a way to delete an account and for a
privacy policy that says how long data is kept, and this is part of the answer.
A backup also holds reports and the copies of what was reported, so give access
to it only to those who may see them.

**Development.** The API and the web app start separately, and the web app's
dev server passes `/api` on to the API. The web app's source is in Core's
repository:

```bash
make run SPACE=~/notes
```

```bash
git clone https://github.com/PetalBook-Official/PetalBook-Core.git
npm --prefix PetalBook-Core/web ci
```

```bash
npm --prefix PetalBook-Core/web run dev
```

Then open http://localhost:5173. The web app can be installed as an app (the
browser's "Install" or "Add to Home Screen"); it does not work offline.

- [Design and phased plan](docs/design.md)
- [HTTP API](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/docs/api.md) (in Core)
- [Translating the mail](docs/mail-translation.md)
- [Contributing](CONTRIBUTING.md): run `make check` before pushing
- Verification
  - [Markdown round trip and browser editing](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/spikes/markdown-roundtrip/README.md)
  - [Search and list at scale](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/spikes/search-scale/README.md)
  - [Go-side rendering and the front end agreeing](https://github.com/PetalBook-Official/PetalBook-Core/blob/main/spikes/render-parity/README.md)

PetalBook is a sister project of [Rackbook](https://github.com/KazuhaHub/rackbook),
and shares the sign-in protocol layer with [authcore](https://github.com/KazuhaHub/authcore).

## Licence

[AGPL-3.0](LICENSE)
