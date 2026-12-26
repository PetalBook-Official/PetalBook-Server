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
or none. A backup can leave the directory out: all of it is fetched again. To
use a database of your own, put it at `ip-places/own.mmdb`, choose "Own file"
and keep a copy elsewhere. The details of one address can also be asked of an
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
directory, so the lock is still one per directory. The `user`, `security reset`,
`token` and `draft` commands use only the state database and are meant to run
beside the server, so they do not take it.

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
