# App clients: the engine first, then the desktop

Status: proposal, 2026-12-03, revised the same day with the owner's decisions
(§1), the repositories, the early split and the phones among them. Nothing
here is built. It replaces the shell direction of 4.4 in
[milestones/phase-4.md](milestones/phase-4.md) (Wails or webview_go, a
"connect to a server" mode on the web's offline store) and keeps its other
rules: no server address setting in the official build, a per-launch secret
for the local engine, Git sync in native apps. Facts were checked on
2026-12-03 in primary sources; what could not be is marked **to verify in the
spike** (listed in §14) or **not verified** (§2).

## 1. Scope and decisions

What the owner decided, stated here as decided:

- **The engine first, the split early, the shell paused.** The order is E1, R,
  E2, S, then phones (§4), so that the server can go private at any time.
- **Five repositories, named alike so that every platform is treated alike**
  (§12): `PetalBook-Server`, `PetalBook-Core` (engine, the whole web app,
  bridge contract; public, AGPL-3.0, the CLA kept), `PetalBook-Desktop`,
  `PetalBook-iOS`, `PetalBook-Android`. Platforms consume Core's release
  artefacts, never its sources; the server depends on Core too.
- **The client never ships server code.** A release of any app carries the
  client-only engine (§5), never the `petalbook` server binary. Running the full
  binary in single-user mode behind a shell is acceptable for an internal spike
  only. Multi-space and sync are engine work, built in the engine packages, not
  taken from the server side.
- **Electron for the desktop shell, Tauri 2 as the alternative** (§6.2), unless
  the spike finds something that changes the picture.
- **One codebase for the engine and the web content**, in Core. Each platform
  gets a native shell around one shared web content area. When the team later
  splits by platform, each platform may design its own shell (iOS materials,
  Face ID or fingerprint app lock); what is inside the content area stays
  shared.
- **Phones: native around the page, the shared web editor for the page**
  (§9.4). Navigation, lists, search, settings, app lock, share, widgets and
  notifications are native; the page editor is the web editor embedded, at
  first, so mobile editing, which must be good, is made once in the shared
  web. A native editor is decided per platform later, from use.
- **The official server is the default**, a local mode without sign-in exists,
  and the client is open (PetalBook-Core and the platform repositories). There
  is no plan to close the server for now; it may go private later, and what
  was already public stays public under its licence.
- **Offline is for the apps only.** The web keeps no offline copies; its
  offline store, the service worker plan and the server's sync routes were
  removed (#176). An app does offline itself, with a local engine and Git sync.
- **Apps carry no administration**: no site console, no organisation console.
  An app has the person's own management only: account, security, app lock,
  preferences, their spaces. Administration stays on the web.

Not in scope: mobile storage and the engine on phones (§9.4 records what
peers do and what is open); the native phone screens' design; mobile store
listings; real-time collaboration; a server address setting in the official
build.

## 2. What comparable products do

The question is how products close to PetalBook are built, as evidence and as
a quality bar, not as parts to copy. PetalBook's own model decides: Markdown
files in a Git repository per space, a Go engine, a React web app, an official
server by default, local mode without sign-in. Checked on 2026-12-03 from each
product's own documentation, blog or public repository; a claim with no
primary source is marked **not verified**.

| Product | Desktop | Phones | Core logic and where it lives | Offline and sync | Updates |
|---|---|---|---|---|---|
| Anytype | Electron + TypeScript [a1] | Native: Swift [a3], Kotlin [a4] | One Go core, anytype-heart [a2]: on desktop a **separate process** (`anytypeHelper`, gRPC on loopback) [a5][a6]; on phones the **same Go code linked as a library** by `gomobile bind` (`Lib.xcframework`, `lib.aar`) [a7] | Local-first; any-sync, encrypted DAGs, peer-to-peer or through sync nodes [a8] | `electron-updater` [a9] |
| AFFiNE | Electron (electron-forge) [f1] | Capacitor on iOS and Android [f2] | A Rust storage core (`affine_nbstore`, SQLite, y-octo CRDT) [f3]: linked into Electron as a Node addon (napi) [f4] and into the phone apps by uniffi (`affine_mobile_native`) [f5] | CRDT documents (y-octo) [f3] | `electron-updater` [f1] |
| AppFlowy | Flutter [p1] | Flutter, same project [p1] | Rust core linked by FFI as a static library (`dart-ffi`) [p2] | CRDT (`collab`, built on yrs) [p3] | Flutter `auto_updater` [p4] |
| Obsidian | Electron ("the framework Obsidian is built on") [o1] | Capacitor (listed in the official credits) [o2] | In the app's JavaScript; the Node and Electron APIs are missing on phones [o3] | Files in a folder; Obsidian Sync merges Markdown with diff-match-patch, other files last-modified-wins, optionally a conflict file instead [o4] | App code updates itself; Electron itself only by a new installer [o1] |
| Logseq | Electron (electron-builder) [l1] | Capacitor (iOS) [l2] | ClojureScript in the app [l2] | The database version adds "RTC" sync; mobile and RTC are alpha [l3] | `electron-updater` [l1] |
| Joplin | Electron [j1] | React Native [j2] | Shared TypeScript package `@joplin/lib`, used by both apps [j1][j2] | Offline-first; items synced to a target (Joplin Server, Dropbox, WebDAV, S3, a folder) [j3] | `electron-updater` [j1] |
| Standard Notes | Electron [s1] | React Native shell that **loads the bundled web app** in a WebView with a postMessage bridge and its own keyboard height handling [s2][s3] | Shared TypeScript packages (`snjs`, `services`, `models`) [s4] | Notes are encrypted (README [s3]); the sync design not verified | `electron-updater` [s1] |
| Notion | Electron: **not verified** (no Notion primary source found) | Began as "simple wrappers that opened the web app in a WebView"; native screens added since 2020 (Home, Search), bridged by Message Ports [n1]; iOS moved to SwiftUI, the editor last [n2] | Server-side; a local SQLite store on every client [n1][n3] | Pages can be kept offline: the SQLite cache became persistent storage with a reason per offline page; on reconnect only pages newer on the server are fetched [n3] | Not verified |
| VS Code | Electron, sandboxed renderers without Node; privileged work in a shared process and in utility processes; message ports between them [v1] | None | Separate processes per role [v1] | Not applicable | Not verified here |

What PetalBook takes from this:

- **Framework.** Seven of the nine use Electron on the desktop (Notion likely
  too, not verified); none uses Tauri; AppFlowy, the verified exception, is
  Flutter throughout, which would mean a second UI codebase for PetalBook. The
  products closest to PetalBook (Markdown or local-first notes with a web
  technology editor) all ship one Chromium. This supports §6.2.
- **Engine as a separate process on the desktop.** Anytype is the direct
  precedent: a Go core run by an Electron shell as a child process on
  loopback. The shell starts it on `127.0.0.1:0`, reads the address from
  stdout, stops it with `SIGTERM` (on Windows by writing `shutdown` to stdin),
  and on an unexpected exit keeps the stderr history and shows a dialog [a6].
  §6.3 does the same with a smaller surface (stdin end-of-file on all systems,
  a per-launch secret, a stable port). Linking Go into Electron would need cgo
  and a Node addon; Anytype builds a C archive of its core too, yet its desktop
  runs the binary [a7]. AFFiNE's napi addon suits Rust, not Go.
- **Phones.** The core is either linked into the native app as a library
  (Anytype by `gomobile bind`, a build tag leaving its server out [a7]; AFFiNE
  by uniffi; AppFlowy by FFI) or kept in JavaScript in a webview shell
  (Standard Notes, Obsidian, Logseq). Standard Notes shows a native shell
  loading the bundled web app and talking to it by messages, as §7 does;
  Notion made navigation, home and search native first and the editor last
  [n1][n2], the shape §9.4 starts from.
- **Sync.** Two families: CRDTs (Anytype, AFFiNE, AppFlowy, Logseq's database
  version) and file-level sync with a text merge (Obsidian, Joplin). PetalBook
  is in the second by its model and has what plain file sync lacks: a real
  common ancestor for every merge, and history. Obsidian merges Markdown
  automatically by default and offers "create a conflict file" instead since
  1.9.7 [o4]; PetalBook's rule is the stricter one from the start: what does
  not merge cleanly becomes a conflict copy (§9.3).
- **Updates.** Every Electron peer whose package file was checked uses
  `electron-updater` [a9][f1][l1][j1][s1]. Obsidian updates its own code apart
  from Electron [o1], which keeps most updates small; noted for later.

Sources (checked 2026-12-03):

- Anytype: [a1] https://github.com/anyproto/anytype-ts (README: "Electron + TypeScript"); [a2] https://github.com/anyproto/anytype-heart (README: "Middleware library for Anytype, distributed as part of the Anytype clients"; Any Source Available License 1.0); [a3] https://github.com/anyproto/anytype-swift; [a4] https://github.com/anyproto/anytype-kotlin; [a5] https://github.com/anyproto/anytype-heart/blob/main/makefiles/install.mk (copies `dist/server` to the desktop client as `anytypeHelper`) and https://github.com/anyproto/anytype-heart/blob/main/cmd/grpcserver/grpc.go (listens on `127.0.0.1`); [a6] https://github.com/anyproto/anytype-ts/blob/main/electron/js/server.js; [a7] https://github.com/anyproto/anytype-heart/blob/main/makefiles/ios.mk, https://github.com/anyproto/anytype-heart/blob/main/makefiles/android.mk, https://github.com/anyproto/anytype-heart/blob/main/makefiles/build.mk; [a8] https://github.com/anyproto/any-sync; [a9] https://github.com/anyproto/anytype-ts/blob/main/package.json
- AFFiNE: [f1] https://github.com/toeverything/AFFiNE/blob/canary/packages/frontend/apps/electron/package.json; [f2] https://github.com/toeverything/AFFiNE/blob/canary/packages/frontend/apps/ios/package.json, https://github.com/toeverything/AFFiNE/blob/canary/packages/frontend/apps/android/package.json; [f3] https://github.com/toeverything/AFFiNE/blob/canary/packages/frontend/native/nbstore/Cargo.toml; [f4] https://github.com/toeverything/AFFiNE/blob/canary/packages/frontend/native/Cargo.toml; [f5] https://github.com/toeverything/AFFiNE/blob/canary/packages/frontend/mobile-native/Cargo.toml
- AppFlowy: [p1] https://github.com/AppFlowy-IO/AppFlowy/tree/main/frontend/appflowy_flutter (android, ios, linux, macos, windows in one project); [p2] https://github.com/AppFlowy-IO/AppFlowy/blob/main/frontend/rust-lib/dart-ffi/Cargo.toml; [p3] https://github.com/AppFlowy-IO/AppFlowy-Collab; [p4] https://github.com/AppFlowy-IO/AppFlowy/blob/main/frontend/appflowy_flutter/pubspec.yaml
- Obsidian: [o1] https://obsidian.md/help/updates; [o2] https://obsidian.md/help/credits; [o3] https://docs.obsidian.md/Plugins/Getting+started/Mobile+development; [o4] https://obsidian.md/help/sync/troubleshoot
- Logseq: [l1] https://github.com/logseq/logseq/blob/master/resources/package.json; [l2] https://github.com/logseq/logseq/blob/master/package.json; [l3] https://github.com/logseq/logseq (README)
- Joplin: [j1] https://github.com/laurent22/joplin/blob/dev/packages/app-desktop/package.json; [j2] https://github.com/laurent22/joplin/blob/dev/packages/app-mobile/package.json; [j3] https://joplinapp.org/help/dev/spec/sync
- Standard Notes: [s1] https://github.com/standardnotes/app/blob/main/packages/desktop/package.json; [s2] https://github.com/standardnotes/app/blob/main/packages/mobile/src/MobileWebAppContainer.tsx; [s3] https://github.com/standardnotes/app/blob/main/packages/mobile/README.md; [s4] https://github.com/standardnotes/app/tree/main/packages
- Notion: [n1] https://www.notion.com/blog/notion-on-android-is-now-more-than-twice-as-fast-to-launch; [n2] https://developer.apple.com/news/?id=tejokjnx; [n3] https://www.notion.com/blog/how-we-made-notion-available-offline
- VS Code: [v1] https://code.visualstudio.com/blogs/2022/11/28/vscode-sandbox

## 3. What the code gives today

| Area | What exists | Where |
|---|---|---|
| Commands | Two binaries. `cmd/petalbook`: `serve`, `user`, `security`, `draft`, `token`, `version`. `cmd/petalbook-engine`: `serve` and `version`, the client-only engine (§5). Every flag of both also from `PETALBOOK_<FLAG>` | `cmd/petalbook/root.go`, `cmd/petalbook-engine/root.go` |
| Single-user mode | `serve --space DIR`: one space, nobody signs in, loopback only unless `--insecure-no-auth`; `--state-dir` (default `<space>/.git/petalbook-state`), `--mcp` (default on, with an API token), `--inbox` | `cmd/petalbook/serve.go` |
| What single-user mode is built from | `petalbook serve --space` is still built from server packages: `api` (which imports `auth`, `oauth`, `mail`, `quota`, `store`, `tokens` and about twenty more), `store` (the whole state database), `spaces`. It runs the shared handlers of `internal/localapi` for all 65 routes it serves (of the 348 in the route table), so it answers exactly as the engine does. Switching it to the engine's host waits for MCP (§5, out of scope) | `cmd/petalbook/serve.go`, `internal/api/routes.go` (`accountsOnly`), `internal/api/host.go` |
| The client-only engine | `petalbook-engine serve --space`: the same 65 routes from `localapi` behind the engine's own host (one person who owns one space, no roles), the drafts (`internal/drafts`, on a database and the spaces they are given), the person's own state in a SQLite file of its own (`internal/userstate` holds the statements, `internal/localstate` the file), the web app. No `/mcp`, no tokens | `cmd/petalbook-engine`, `internal/localapi`, `internal/localstate`, `internal/userstate` |
| The boundary | `internal/boundary/boundary_test.go`: the engine set (`space`, `gitstore`, `index`, `page`, `links`, and the leaf helpers `langtag`, `sentence`, `icons`, `yamlfile`) may not reach any other internal package, nor `net/http`, `net/smtp`, `net/rpc`, `pgx`, `lib/pq`. The client set (the engine command, `localapi`, `userstate`, `localstate`, `drafts`, `importer`, `webui`, `webdist`, `cmdenv`) may reach the engine set, itself and `net/http`, and none of the server's libraries (SAML, WebAuthn, JOSE, OAuth, the MCP SDK). No known exceptions | [overview.md §10](overview.md#10-reuse) |
| Accounts mode | `serve --data DIR`: sign-in, many spaces, remotes, `--public-url` (needed for providers and for the authorization server) | `cmd/petalbook/serve.go` |
| Remotes in single-user mode | Refused: `--pull-interval`, `--remote-host` and `--remote-timeout` are for accounts mode, "a single-user space stays local" | `cmd/petalbook/serve.go` (`serveConfig.check`) |
| Loopback guard | `RestrictHost`: a request whose `Host` is not a loopback name is refused (DNS rebinding); loopback origins on the request's port count as the server's own; cross-site checks on every non-GET | `internal/api/api.go` |
| Stop | `SIGINT`/`SIGTERM` stop the server; the background committer commits on the way out | `cmd/petalbook/serve.go` |
| Ready | `onReady` is a test hook only; the listening address is printed in a text log line, not in a form a program should parse | `cmd/petalbook/serve.go` |
| Web UI | Embedded by `make release` into `internal/webdist/dist` (`webdist` holds only the embed; `webui` takes the file system as an argument and imports no internal package); served as a single-page app with a strict CSP (`script-src 'self'`, `connect-src 'self'`, `frame-ancestors 'none'`) | `internal/webdist/webdist.go`, `internal/webui/webui.go`, `Makefile` |
| Mode and version for the web | `GET /api/meta` gives `version`, `maxUpload`, `maxImport`, `spaces`; `GET /api/session` gives `mode` (`single` or `accounts`) and the user; `GET /api/settings` gives the `features` map | `internal/api/accounts.go`, `internal/api/settings.go`, docs/api.md "Meta" |
| Contract tests | The server's `make contract` runs Core's `scripts/contract.sh ./petalbook` from the tree of the pinned Core version (`.core/<version>`, made by `make core-tree`): the suite `web/src/api/contract.test.ts` once against `serve --space` (single-user, selected when no contract user is set) and once against `serve --data`; every JSON answer is checked against `web/src/api/fixtures/recorded/shapes.json`. Core's own `make contract` runs the single-user half against `./petalbook-engine` | `Makefile`; Core's `scripts/contract.sh` |
| Git | The engine runs the `git` program (looked up on `PATH`; on macOS the real git behind the Xcode shim). There is no flag to name it | `internal/gitstore/runner.go` |
| Builds | `CGO_ENABLED=0` cross-compiles both commands for Windows, macOS and Linux; `make cross-compile` builds them. Sizes in §5 (the server 44.6 MB and the engine 19.2 MB before the web is embedded). SQLite is pure Go (`modernc.org/sqlite`). CI runs the tests on Linux only; the binaries have never been run on Windows or macOS | `go.mod`, `.github/workflows/ci.yml`, `Makefile` |

What the server has for clients that are not a browser:

- **Sessions** are cookies, made by the sign-in routes; each records a proof
  (how the person signed in) that the organisations' sign-in rules and the
  step-up read (`store.Proof`, docs/design/step-up.md).
- **API tokens** (`internal/tokens`) are bound to spaces, reach only the space
  routes plus meta, session and the space list, and are never fresh for the
  step-up.
- **The authorization server** (`internal/oauth`): OAuth 2.1, public clients,
  PKCE S256 only, resource indicators, `iss`, client ID metadata documents
  (dynamic registration as fallback), rotating refresh tokens (access 10
  minutes, idle expiry 90 days). Redirects may be https, loopback http with
  any port (RFC 8252 §7.3, `internal/oauth/flow.go`) or a private-use scheme
  (`internal/oauth/cimd.go`); consent is a web page (`/oauth/consent`). It
  exists only in accounts mode with a public URL and only while MCP is on
  (`Config.Machine`). Its tokens are for `/mcp` only (`/api` answers
  `403 token_scope`). A grant has one tenant and chosen spaces; `gateGrant`
  refuses it when its organisation now asks for single sign-on it was made
  without. There is no revocation endpoint (RFC 7009); a person revokes a
  grant from a session (`DELETE /api/account/grants/{id}`).
- **Sign-in providers**: password, passkey, OIDC, OAuth 2.0, SAML, GitHub; an
  organisation may be single-sign-on only (`signin.ssoOnly`). All start with a
  full-page navigation from the web (`LoginPage.tsx`, `SsoEntryPage.tsx`).
- **Step-up** (docs/design/step-up.md): a session is fresh for ten minutes after
  sign-in or re-verification; an organisation's own sensitive acts also count
  its single sign-on within ten minutes.

The web's seams a shell meets:

| Seam | Today | File |
|---|---|---|
| Routing | A browser history with `/o/{slug}` put on and taken off at the edge; addresses `/s/{space}`, `/s/{space}/p/{id}`, `/f/…`, `/t/…` | `web/src/lib/orgAddress.ts`, `web/src/App.tsx`, `internal/webui/webui.go` (`clientRoutes`) |
| New tabs | `window.open(url, '_blank', 'noopener')` for a page or folder | `web/src/components/files/FileOps.tsx`, `web/src/components/search/SearchDialog.tsx` |
| Full-page navigation | Provider sign-in, consent, re-verification by a provider, view-as | `LoginPage.tsx`, `ConsentPage.tsx`, `ReverifyDialog.tsx`, `viewas/Banner.tsx` |
| Files | `<input type="file">` pickers | `web/src/components/editor/useFilePickers.tsx` |
| Notifications | The bell polls `GET /api/notifications/unread` every 60 s; `BrowserNotifier` shows a browser notice when the count rises and the page is hidden | `web/src/api/hooks.ts` (`UNREAD_POLL_MS`), `web/src/components/notifications/BrowserNotifier.tsx` |
| Theme | `theme-init.js` reads `localStorage.theme` and `prefers-color-scheme` before first paint | `web/public/theme-init.js` |
| Per-device state | `localStorage`: theme, the quick-capture box's unsent text, home preferences, the last account | `web/src/lib/capture.ts`, `homePrefs.ts`, `lastAccount.ts` |
| Keyboard on phones | While the keyboard is up the page is laid out inside what it leaves in view (`keyboardShell.ts`, sized from `visualViewport`), and the bar is the last row of that shell (`KeyboardBar.tsx`) | `web/src/components/editor/keyboardShell.ts`, `web/src/hooks/use-visual-viewport.ts`, `web/src/components/editor/KeyboardBar.tsx` |
| Passkeys | `navigator.credentials` | `web/src/lib/webauthn.ts` |

## 4. The order of work

| Step | What | Starts when | Done when |
|---|---|---|---|
| **E1** | The client-only engine binary, `cmd/petalbook-engine`, in this repository (§5) | Built; see §5 | It serves one local space from engine and client packages only, and the single-user contract run passes against it |
| **R** | The engine and client packages, the web and the bridge contract move into PetalBook-Core; this repository becomes PetalBook-Server and depends on Core (§12) | E1 merged: the extended boundary test is the cut line | The server builds and passes `make check` and `make contract` against a pinned Core release; Core builds the engine and passes its own tests and the engine's contract run; nothing in Core imports the server; petalbook.app serves Core's `go-import` meta, or the fallback of §12 is in place |
| **E2** | In Core: the engine serving several local spaces; sync between two devices on one repository (the merge of [storage-and-sync.md §4.7](storage-and-sync.md#47-two-devices-using-the-same-repository-of-their-own-owner-2026-11-23), designed, not built; §9.2) | R done. E2 gets its own short design note (the data directory's layout, the space list routes, the sync states) before code | Several spaces in one process; a space follows a remote later, not at once, with the per-page three-way merge and conflict copies, tested with two clones |
| **S** | The desktop shell (§6), its milestones S1 to S3, in PetalBook-Desktop | The multi-space part of E2 is in a Core release; sync may still be in progress | §6.7 |
| **Phones** | PetalBook-iOS and PetalBook-Android (§9.4) | A phone engine is designed (§9.4) | Each platform's own design |

**What the early split costs.** The server's storage rounds still to come
(partial-sync detection, archive and restore, storage pressure, attachment
cleanup) change engine internals, so each now spans two repositories: a Core
pull request and release, then a server pull request raising the pinned
version. Pinning keeps it small: the server names one exact Core version
(§12), so Core never changes under it; a local `go.work` builds and tests both
sides together before either merges; Core is in v0, so its Go API changes need
no shims. What remains is a release step and a second review per engine
change, the price of a server that can go private at any time.

Single-user mode today holds one space and refuses a remote. E2 does not
borrow the server's code for either: the server's remote mode is "the remote
is the truth" (a write is pushed before it is answered,
`internal/space/remote.go`), the opposite of what an offline client needs, and
its multi-space manager (`spaces`) carries tenants, connections and
permissions. Both are written in the engine and client packages, by then in
Core; the server takes the shared merge from Core later.

## 5. E1, the client-only engine

**Goal.** A second command, `cmd/petalbook-engine`, built from the engine
packages and a small set of client packages only. It serves one local space
exactly as `petalbook serve --space` does: the local API and the
embedded web app, nobody signs in. No accounts, organisations, administration,
single sign-on, quotas, mail, OAuth or tokens code is in its import graph. It
is what every app release will ship (§1). It is also the line the split cuts
along: right after E1, the engine set, the client set, the command and `web/`
move to PetalBook-Core (R, §12), and the server keeps the rest.

**Name and flags.** `cmd/petalbook-engine` beside `cmd/petalbook` (the
repository has one command directory per binary). Its `serve` takes the
single-user flags that make sense for a client and the same spelling, so the
contract script starts it unchanged: `--space`, `--state-dir`, `--name`,
`--listen` (loopback only), `--committer`, `--commit-idle`, `--commit-max`,
`--draft-idle`, `--draft-max`, `--inbox`, and `--allow-origin` (the web's
development server needs it). It has no `--data`, `--public-url`,
`--insecure-no-auth`, remote or provider flags. `PETALBOOK_<FLAG>` works as in
the server. `version` prints the same version string as the server build of the
same commit. docs/api.md ("The engine") lists the flags.

**What it serves.** The 65 routes the single-user server answers (§3: the space
routes, meta, session, preferences, notifications, and the web app), with the
same JSON. Every route the single-user contract run expects to answer 404
still answers 404 (the run checks a list of them, administration and accounts
included). MCP is out of E1 (it needs the token store); `--mcp` is absent, and
`/mcp` answers 404, and so does `GET /api/settings`, as in single-user mode.

**How it is built.** Single-user mode was assembled from server packages, so E1
moved code down, and nothing was copied:

1. **A client layer**: `internal/localapi` holds the handlers of the 65 routes,
   the HTTP plumbing and the engine's own host; `internal/userstate` holds the
   statements for what single-user mode keeps in the state database (drafts,
   favourites, moves of folders, the marks of notifications) and
   `internal/localstate` the engine's SQLite file that runs them. The
   preferences are a file in the space, as before.
2. **Shared handlers, one copy.** `internal/api` keeps the route table (who
   may call a route, in which mode, behind which feature), the roles and
   permissions, tenants, the audit and the limits, and calls the shared
   handlers through the `Host` and `State` interfaces of `localapi` (who is
   asking, what they may do, where their state is). The server's answers in
   accounts mode and in `serve --space` did not change; a parity test
   (`internal/api/engine_parity_*_test.go`) sends the same requests to the
   single-user server and to the engine and compares the answers, and a test
   holds the engine's routes to be exactly the server's routes that are not
   for accounts mode.
3. **Drafts.** The draft engine stays in `internal/drafts`, in the client set:
   it depends on a database and the spaces it is given, not on `store` and
   `spaces`. The server and the engine each give it theirs, and the engine runs
   its sweeper.

**When a needed function lives in a server-only package**: move the engine or
client part down into the engine or client set and make the server call it
there; never import upward, never add a `knownExceptions` entry to get past
it.

**The boundary.** `internal/boundary/boundary_test.go` has a second set, the
client packages, walked from `cmd/petalbook-engine`: a client package may
reach the engine set, the client set, `net/http` and the SQLite driver,
nothing else internal; `net/smtp`, `net/rpc`, `pgx` and `lib/pq`, and the
server's sign-in, SAML, passkey, JOSE, OAuth and MCP libraries, stay forbidden.
The engine set's rule is unchanged (no `net/http` below it).
[overview.md §10](overview.md#10-reuse) lists the set.

**Proof.**

- Core's `make contract` builds the engine and runs the single-user half of
  Core's `scripts/contract.sh` against it (`PETALBOOK_CONTRACT_SINGLE_ONLY=1`; the
  accounts half does not apply). The shapes check stays on, so the engine is
  held to the server's recorded JSON shapes; recording is never done against
  it. It passes the same 196 tests the server's single-user half does. It runs
  in Core's CI; the server runs Core's suite, from the tree of the pinned
  version, against its own binary.
- `make cross-compile` builds both commands, `CGO_ENABLED=0`; `make
  release-engine` builds the engine with the web embedded.
- An engine test starts the real command, sends `SIGTERM` and checks that what
  was saved and the preferences are committed and a draft not yet due is kept.

**Sizes** (`-s -w`, `CGO_ENABLED=0`, linux/amd64, measured on 2026-12-03):

| | Without the web | With the web |
|---|---|---|
| `petalbook` | 44.6 MB | 55.4 MB |
| `petalbook-engine` | 19.2 MB | 30.0 MB |

**Out of scope, and still to do.** Several spaces in one engine, sync and any
remote (E2); any shell, the `--app-launch` and `--git` flags, packaging (S);
MCP in the engine, which attaches at `/mcp` in `localapi` with a credential of
the engine's own once the MCP tools no longer need the server (most of what
they call is in `localapi` now), and with it `petalbook serve --space` can
switch to the engine's host and the single-user checks leave `internal/api`;
the repository split itself (R, the next step).

## 6. The desktop client

### 6.1 Three architectures

**(a) A thin shell** that opens the official server's web app in a window.

**(b) A shell with the engine** as a local process (a sidecar), serving its
embedded web app to the window over a private channel, for local spaces that
work offline; the same app also signs in to a server account.

**(c) Both in one app**: the local engine always runs; the official server is
reached either through the engine (the engine as a client of the server) or
directly (the window opens the server's web app, as in (a)).

| | (a) thin shell | (b) engine only | (c) engine, server direct | (c') engine, server through engine |
|---|---|---|---|---|
| Local spaces, no sign-in | No | Yes | Yes | Yes |
| Own Git repository | No | Yes (with E2) | Yes (same) | Yes (same) |
| Server account online | Yes | Only if the engine speaks to the server | Yes | Yes, once the engine proxies the whole API |
| Server spaces offline | No | Later, by a local clone | Later, by a local clone (§9.3) | Later, same |
| New server and web features reach the app | At once, with the server | Only with an app release | At once for server spaces; local spaces with an app release | Only with an app release |
| Work before the first release | Smallest | Medium | Medium | Largest: a client of the whole API, versioned against every server |

In (c) server spaces show the server's web app and update with the server;
local spaces show the engine's bundled web app and update with the app.
Versions are negotiated at two edges only: the shell's bridge against
whichever web content it shows (§7.4), and the app against the server's
minimum client version (§10).

**Recommendation: (c), with the server reached directly.** It is the only
option that gives both a local mode that works without the network and server
updates that reach the app without a release. Server-account offline is not
lost: it becomes a local clone kept by the same engine (§9.3), without the
engine proxying the whole API, which (c') would, and which would make every
server change an app change. The engine and its bundled web are built together
from one commit, so they never disagree. The cost: two web contents of
possibly different versions in one app, both built from the same `web/`
source; the server's web must keep supporting every bridge version the server
still accepts (§7.4, §10).

### 6.2 Framework

**Decided: Electron; Tauri 2 is the alternative.** Others in one line each:
Wails (Go, system webview) would put the engine inside the UI process, against
§1; webview_go and similar bindings are a window and nothing else; native per
platform means three shells from the start.

| | Electron | Tauri 2 |
|---|---|---|
| Rendering | One Chromium, the same on all three systems, chosen by us | System webviews: WebView2 (Chromium) on Windows, WKWebView on macOS (follows the OS), WebKitGTK on Linux (follows the distribution) |
| The editor across systems | One engine to test, the one the web is tested on most | Chromium and WebKit; WebKitGTK is the risk (IME, selection, paste, drag, performance on older distributions) |
| Shell language | TypeScript, which the team writes | Rust |
| Size | Chromium adds roughly 100 MB to the installer (**to verify**) | A few MB of shell; but the engine (30.0 MB with the web) and a git build ship in both, so the difference is smaller than it looks |
| Memory | A Chromium per app; more per window | Shared with the system where it shares it |
| Engine process | `child_process.spawn` from the main process (`utilityProcess` forks only Node scripts); the binary is packed outside the asar archive | `bundle.externalBin` and the shell plugin |
| Security defaults | Context isolation (default since 12) and renderer sandbox (default since 20); a preload exposes a narrow API by `contextBridge`; IPC sender checks, navigation limits, permission handlers and fuses are ours to get right | Capabilities per window; on Linux it cannot tell an iframe from the window |
| Auto-update | Built-in `autoUpdater` on macOS (signed app) and Windows; **no Linux updater** (the docs point at package managers); `electron-updater` adds AppImage | Updater plugin with its own mandatory signature; Linux AppImage only |
| Mobile | None | iOS and Android targets, not needed: phone shells are native per platform |

Reasons, in the project's order:

1. *Correctness.* One Chromium on all three systems is the engine the web is
   tested on most; the binary has never run on Windows or macOS, so the fewer
   unknowns beside it the better. WebKitGTK, the main Tauri risk, is gone. The
   peers closest to PetalBook made the same choice (§2).
2. *Runtime cost.* Electron costs more disk and memory. The engine and git ship
   either way, so the gap is a share of the download, not a multiple of it.
3. *Maintainability.* The shell is TypeScript, which the team writes, and the
   web's tooling covers it. Tauri's mobile targets do not count, since phone
   shells are native.

Electron's costs, stated plainly: a larger download and more memory; every
hardening item is ours to get right and to keep right on upgrades (§11); a
Chromium to keep current, which means an app release for each Chromium
security fix that matters; no updater for Linux from Electron itself.

**If Tauri instead**: the shell becomes Rust; the bridge is an initialization
script over Tauri's IPC; the engine is an `externalBin` sidecar; the custom
scheme on Windows appears as `http://<scheme>.localhost`; the updater has its
own signature key; the Linux editor checklist on WebKitGTK becomes part of the
spike. Everything in §7 to §10 holds as written.

### 6.3 The engine as a sidecar

The app ships `petalbook-engine` (§5), taken from the Core release it pins
(§12), and a `git` program (§6.6). The full
`petalbook` binary may stand in for it only in an internal spike, never in a
build that leaves the team.

**Start.** The main process spawns `petalbook-engine serve … --app-launch`
(the app data directory in the multi-space form E2 decides) with stdin, stdout
and stderr as pipes and `windowsHide`. `--app-launch` is a new hidden flag:

- read one line from stdin: the launch secret (32 random bytes, base64url),
  never on the command line (which other users can read) and never in the
  environment;
- listen where the shell says (§6.4), and when ready write one JSON line to
  stdout: `{"ready": "127.0.0.1:49731", "version": "…", "api": 1}`;
- **exit when stdin reaches end of file.** This is how the engine never
  outlives the shell, on all three systems, without job objects, process
  groups or `prctl`: when the shell exits or is killed, the system closes the
  pipe. The exit is the normal stop (drafts written, commits made). Windows has
  no `SIGTERM` for a child process, so this path is also the only clean stop
  there (Anytype writes a `shutdown` line to stdin on Windows for the same
  reason, §2).

**Quit.** The shell sends `app.quitting` to the web (§7.2), waits up to two
seconds for `app.readyToQuit` (the page's unsaved typing reaches the engine),
closes the engine's stdin, waits up to fifteen seconds for it to exit, then
kills it. A kill at that point loses nothing that was stored: drafts are in the
state database and file writes go through the write journal
([storage-and-sync.md §4.9](storage-and-sync.md#49-the-write-journal-and-how-commits-are-cut-approved-2026-11-24)),
which the next start replays.

**Crash.** When the engine exits on its own, the shell shows a native "The
local engine stopped" view with Restart, and keeps the last lines of its stderr
(no page content, §11) for a report. The web content of server spaces is not
affected.

**Where things live.** Under the system's app data directory
(`%APPDATA%\PetalBook`, `~/Library/Application Support/PetalBook`,
`$XDG_DATA_HOME/petalbook`): `spaces/<id>/` (the repositories), `state/<id>/`
(index and state database, outside the repository, so that a synced folder
never carries a SQLite file), `app.json` (the shell's own settings). One
engine serves all local spaces (E2); one process per space is not a release
shape.

### 6.4 How the window reaches the engine

Two ways, decided by measurement in the spike:

1. **Loopback TCP with a per-launch secret.** The engine listens on
   `127.0.0.1` on a port the shell remembers in `app.json` (chosen once; a new
   one only when it is taken). Every request must carry the secret in a cookie
   (`pb_launch`, HttpOnly, SameSite=Strict, compared in constant time), or it
   is refused with 403 before routing; the `Host` check stays. The window gets
   the cookie by a first navigation to `/app/enter?ticket=…`: the ticket is a
   second random value, single use, valid for 30 seconds, which the engine
   trades for the cookie and a redirect to `/`. So the secret never appears in
   a URL, and a ticket seen later in a history is spent. The shell gets a ticket
   with `POST /app/ticket` and the secret as a bearer token
   (`Authorization: Bearer …`); that path and `/app/enter` are the only two a
   request without the cookie reaches (built in Core, PetalBook-Core#7; the
   wire details are in Core's `docs/api.md`, "Started by a desktop shell").
2. **A custom scheme proxied by the shell to a private socket.** The scheme
   `petalbook-local` is registered as privileged (`standard`, `secure`,
   `supportFetchAPI`, `stream`) before the app is ready, so the page has a
   stable origin, `petalbook-local://app`, with cookies and `localStorage`
   (Electron disables web storage for non-standard schemes). `protocol.handle`
   forwards each request to the engine over a Unix socket (Windows: an AF_UNIX
   socket or a named pipe) and returns the engine's answer as a streamed
   `Response`. No TCP port is open at all, and no secret is needed. The engine
   accepts that origin in its cross-site checks only under `--app-launch`.

The port in option 1 must be **stable**: `localStorage` belongs to the origin,
which includes the port, and holds the theme, the home preferences and the
quick-capture box's unsent text. Option 2 is preferred if the spike shows on
all three systems that large uploads and downloads stream through
`protocol.handle` without being held in memory (**to verify**); otherwise
option 1.

### 6.5 What the shell owns, what the web owns

| The shell | The web content |
|---|---|
| Windows: open, close, restore size and place, one window per place (§7.2 `places.*`), the window title from `nav.changed` | Everything inside the page: navigation, spaces, editor, search, settings pages |
| Menus and system shortcuts (New window, Close, Quit, Find in page); menu items that are app commands are sent as `menu.command` | Shortcuts inside the page (the editor's, `/`, search) |
| Links to other sites: opened in the system browser, never in the window (§11) | Deciding what is a link and where it goes |
| Downloads: `will-download`, a native save dialog | The links and buttons that start them |
| File pickers: Chromium's own (`<input type=file>`) | Uploads |
| Notifications: native notices, the dock or taskbar badge | What is new (the bell's polling), what a notice says |
| Sign-in: the system browser, the redirect listener, the stored credential, renewing the web's session (§8) | The account pages (profile, security, tokens, sessions) as on the web |
| Updates: checking, downloading, verifying, restarting | Nothing |
| App lock: covering the window, the system's authentication | Nothing; it does not know |
| The engine process | Nothing; it sees an origin |
| Deep links and the single instance | Reacting to `nav.open` |

Inside a shell the web hides the entry points of site and organisation
administration; an administration route opened there shows "The
administration is on the web" with a button that calls `link.openExternal`.
The person's own pages (account, security, sessions, tokens, spaces,
preferences) stay. Desktop app lock: §13.

### 6.6 Git on the desktop

The engine runs a `git` program. Windows usually has none; macOS has one only
after the Xcode command-line tools are installed; Linux distributions package
it. The app ships its own git on Windows and macOS and names it to the engine
with a new flag (`--git PATH`, also `PETALBOOK_GIT`), which
`gitstore.gitProgram` uses before `PATH`. (Built in Core,
PetalBook-Core#7: the path must be absolute and name an executable, and the
engine runs `git version` with it at start. No minimum version is checked
yet; the spike sets it from the build it ships.) The `.deb` depends on the
distribution's git; the AppImage carries one. The engine's needs (partial
clone, the allow-list of `safegit.go`) set the minimum version. Which build to
ship, and its size, are **to verify in the spike**.

### 6.7 Shell milestones

They start under the conditions of §4. Engine and web changes land in Core and
are tested in Core's Go and web jobs; the shell's changes land in
PetalBook-Desktop, whose three-system builds run in its release workflow on a
tag and by manual dispatch. No per-pull-request job is added beyond those;
adding any other job is asked first (the project's CI rule).

**S1. The spike** (one person, about two weeks).

- An Electron app with one window, context isolation and the sandbox on, Node
  integration off, a preload that exposes only `window.petalbookShell`. It
  spawns `petalbook-engine serve … --app-launch`, passes the secret, waits for
  the ready line, enters through the ticket or the custom scheme, and shows the
  local web app.
- Quit from the menu and by closing the last window: the engine exits within
  the timeouts of §6.3, its last commit is made.
- Kill the shell (`kill -9`, Task Manager): the engine exits by itself within a
  second, no orphan process.
- Kill the engine while typing: restart from the crash view; what had reached
  the engine is there; the journal replayed.
- Measure on Windows 11, macOS (the oldest version we support) and two Linux
  distributions (one LTS from two years ago, one current, including an Ubuntu
  that restricts unprivileged user namespaces): installer size, cold start to
  first paint, memory with one open page, the engine's behaviour on Windows and
  macOS (first runs there), and the editor checklist (IME for Chinese and
  Japanese, selection across blocks, paste from a browser and from an office
  suite, drag of a block, image upload, the phone layout at a narrow window).
- Decide §6.4 (loopback or custom scheme) on the measurements.
- Done looks like: a short report with the numbers and the decisions, the
  `--app-launch` and `--git` flags merged in Core with their tests and in a
  Core release, the shell in PetalBook-Desktop pinning that release and
  building on all three by manual dispatch.
- Tests: Go tests of `--app-launch` (the ready line; stdin closed → normal stop
  with the commit made; no cookie, a reused or an expired ticket refused);
  TypeScript tests of the supervisor's timeouts with a fake engine and of the
  bridge's sender and payload checks. The kill tests are a written checklist
  run by hand once per system, recorded in the report.

**S2. Sign-in to a server account.**

- Server: the app client and the `app` resource on the authorization server,
  the handoff into a web session, revocation, the minimum client version
  (§8.3, §10). The authorization server runs for apps even while MCP is off.
- Shell: the system browser with PKCE, the loopback redirect, the refresh token
  stored as §8.4 says, a window that opens the server's web app with the
  handed-off session, renewal on 401, sign-out.
- Web, in Core: `shell.ts` (§7.1), the hidden administration, `account.*`
  calls instead of the sign-in page.
- Done looks like: sign in with a password, a passkey in the browser, Google,
  and an organisation's SAML; the app's session appears in the person's list of
  sessions as "PetalBook for macOS", and ending it there signs the app out; an
  organisation that turns on single sign-on only refuses the app's grant made
  without it, and the app asks to sign in again.
- Tests: Go tests like `internal/oauth`'s and
  `internal/api/signin_oauth2_flow_test.go`: the full flow with a fake loopback
  redirect; the ticket single use and expiry; the session ends with the grant;
  `/mcp` and `app` tokens each refused on the other's route; `ssoOnly` refusing
  an old grant; a client below the minimum refused. Web tests with a fake
  bridge.

**S3. Packaging, signing, update.**

- Windows: NSIS per-user installer (no administrator rights), signed. macOS: a
  universal `.app` in a `.dmg`, signed with Developer ID and notarised. Linux:
  AppImage and `.deb`; packaging by electron-builder (Electron Forge is the
  alternative; chosen in S1).
- Updates by `electron-updater` from a static feed with `stable` and `beta`
  channels; how each update's integrity is checked is §11.
- Electron fuses set at packaging: `RunAsNode` off, the Node inspector
  arguments off, the asar integrity check and "only load the app from asar" on
  (exact names **to verify** against the pinned version).
- Done looks like: install fresh, then update from the previous version, on
  each system, without the person doing more than "Restart"; an update that
  fails its check is refused; the engine's data is untouched by an update.
- Tests: the release workflow builds and signs on three runners on a tag; a
  manual dispatch publishes to `beta`; the update from the previous beta is
  checked by hand once per system and recorded in the release notes.

After these: offline copies of server spaces (§9.3).

## 7. The contract between a shell and the web content

### 7.1 How the web knows it is in a shell

The shell provides, before any page script runs, one global object:
`window.petalbookShell`. In Electron it is exposed by the preload with
`contextBridge.exposeInMainWorld`, as functions that call `ipcRenderer.invoke`
and never hand the page `ipcRenderer` itself; in a native WKWebView or Android
WebView it is a user script over the platform's message channel; in Tauri, an
initialization script over its IPC. The web never imports a framework's
package: it reads only this object, through one module, `web/src/lib/shell.ts`.
Without the object the web is in a browser and behaves exactly as today. The
contract is Core's: the interface below and the lists of calls and events are
published with each Core release (§12), and every shell implements the
version of the release it pins.

```ts
interface PetalbookShell {
  bridge: 1                          // the major version of this contract
  platform: 'desktop' | 'ios' | 'android'
  os: 'windows' | 'macos' | 'linux' | 'ios' | 'android'
  place: 'local' | 'account'         // which content this window shows
  calls: string[]                    // the calls this shell implements
  events: string[]                   // the events it may send
  call(name: string, payload?: object): Promise<unknown>
  on(name: string, handler: (payload: unknown) => void): () => void
}
```

A call that fails rejects with `{code, message}`, where `code` is
`unsupported`, `denied` (the origin or the arguments were refused) or
`failed`. `shell.ts` exposes `inShell()`, `has(name)` and typed wrappers; each
wrapper has the browser's behaviour as its fallback, so a caller writes one
line and never tests for the shell itself.

The server should also know, for naming sessions: an app session is made by
the handoff (§8.3), which records the client, so no user-agent sniffing.

### 7.2 Calls and events, version 1

Calls (web to shell):

| Name | Payload | Result | Without it (browser, or a shell that lacks it) |
|---|---|---|---|
| `shell.info` | none | `{app, engine?, bridge, os, channel}` | Nothing shown |
| `link.openExternal` | `{url}`: http, https or mailto only | none | `window.open(url, '_blank', 'noopener')` |
| `window.open` | `{path}`: a path of this place | none | `window.open(path, '_blank', 'noopener')` |
| `nav.changed` | `{path, title}` | none | `document.title` only |
| `notify.show` | `{id, title, body, path}` | none | The browser's `Notification`, as `BrowserNotifier` does |
| `badge.set` | `{count}` (0 clears) | none | Nothing |
| `theme.set` | `{mode: 'light' \| 'dark' \| 'system'}` | none | Nothing (the page's own theme still applies) |
| `places.list` | none | `[{id, kind: 'local' \| 'account', name}]` | One place, this one |
| `places.open` | `{id, path?}` | none | Nothing (the entry is hidden) |
| `account.signIn` | `{tenant?}` | none (the shell reloads the window when done) | The web's sign-in page |
| `account.renew` | none | `{ok}` | The web's sign-in page |
| `account.reauthenticate` | `{tenant?}` | `{ok}` | The re-verification dialog's provider path as today |
| `account.signOut` | none | none | `POST /api/logout` as today |
| `app.readyToQuit` | none | none | Not needed |

Events (shell to web):

| Name | Payload | When |
|---|---|---|
| `nav.open` | `{path}` | A deep link, a notice clicked, a menu item that opens a page |
| `menu.command` | `{id}`: `newPage`, `search`, `quickCapture`, `preferences` | A menu item or its shortcut |
| `app.quitting` | none | Before quit or update; the web saves what is pending, then calls `app.readyToQuit` |
| `app.focus` | `{focused}` | The window gained or lost focus (the web refetches as on `visibilitychange`) |
| `account.changed` | `{signedIn}` | After sign-in, renewal failure, sign-out |

Mobile only (a desktop shell does not list them; the web does not depend on
them on desktop):

| Name | Kind | Payload | Why |
|---|---|---|---|
| `keyboard.frame` | event | `{bottom, duration}` | Where `visualViewport` is not reliable inside a native webview; the keyboard shell uses it when present |
| `insets` | event | `{top, right, bottom, left}` | Safe areas where `env(safe-area-inset-*)` is not enough |
| `keyboard.accessory` | call | `{hidden: true}` | iOS: hide the system's input accessory bar over our own bar |
| `share.receive` | event | `{text?, url?, files?}` | Sharing from other apps into the inbox |
| `share.send` | call | `{text?, url?}` | The system share sheet |
| `app.state` | event | `{active}` | Foreground and background; the web refetches when active |

App lock and biometrics have no call at all: the shell covers the window and
unlocks it; the web neither knows nor can bypass it.

### 7.3 Rules for the bridge

- **Only two origins may call it**: the local place's own origin (§6.4) and the
  official server's origin, in the top frame. The main process checks every
  call's sender (`event.senderFrame`: the top frame of a window it made, with
  an allowed origin) and refuses anything else as `denied`, whatever else is
  configured. The preload is not run in subframes, which is Electron's default
  and stays so.
- **Nothing in it reads or writes files, starts programs, or returns secrets.**
  `link.openExternal` accepts only http, https and mailto, and the shell shows
  links to other hosts in the system browser, so the worst a hostile page can
  do through it is open a web page or show a notice.
- **Payloads are checked by the shell** (types, lengths, a path must start with
  `/` and not `//`), as the server checks request bodies.

### 7.4 Versions of the contract

- `bridge` is a major version. A call is never changed in place: a new shape is
  a new name (`notify.show2`), and the old name stays while any supported shell
  may lack the new one.
- Adding a call or an event does not change `bridge`; the web finds it in
  `calls` and `events`.
- `bridge` changes only when the envelope itself changes (how `call` and `on`
  work). Then the server's web keeps both majors until the minimum client
  version (§10) has passed every shell of the old one.
- The bundled web is the Core release the shell pins, and the shell's build
  refuses a Core release whose bridge major it does not implement, so the
  local place never meets an unknown version; the server's web meets every app
  version at or above the minimum, which is why every call has a fallback.

## 8. Sign-in for native clients

### 8.1 The choice

| | Sign-in inside the window, cookies | The system browser, authorization code with PKCE |
|---|---|---|
| Providers | Google refuses sign-in in embedded webviews; other providers may; organisations' SAML pages work but without the person's password manager | Every provider works as in the browser, with the browser's saved passwords, passkeys and the identity provider's existing session |
| Passkeys | Depends on the shell's webview (**to verify** for Electron on each system) | The browser's own |
| Trust | The person types the password into our window, which they cannot check is the real site | The person sees the real address in their own browser |
| Where the credential lives | The window's cookie store on disk | The system's credential store (§8.4) |
| Server work | None | Some (§8.3) |

**Decision proposed: the system browser, authorization code with PKCE**
(RFC 8252), against the authorization server that already exists. The redirect
on desktop is a **loopback** URI: the shell listens on `127.0.0.1` on a free
port for exactly one request to `/callback`, then stops listening. The server
already accepts any port for a registered loopback redirect. A private-use
scheme (`app.petalbook:/callback`) is allowed by the server too, but on
desktop any program can register a scheme and an AppImage loses its
registration when moved, so loopback is the desktop choice; phones use claimed
https links or a private-use scheme, decided with the phone shells.

### 8.2 The flow

1. The shell makes a PKCE verifier and `state`, opens the system browser at
   `https://<official>/oauth/authorize?client_id=<app client>&redirect_uri=http://127.0.0.1:<port>/callback&code_challenge=…&code_challenge_method=S256&resource=https://<official>/api/app&state=…`.
2. The person signs in as on the web (any method, the organisation's rules
   included; the browser's existing session is reused), then sees a short page:
   "Sign in to PetalBook for macOS on this device?" with the device name the
   app sent and Allow / Cancel. No choice of spaces or access: the app is the
   person, as a browser is.
3. The browser goes to the loopback redirect with `code`, `state` and `iss`;
   the shell checks `state` and `iss`, shows "You can close this tab", and
   trades the code and verifier at `/oauth/token` for an access token and a
   refresh token.
4. The shell asks the server for a handoff ticket
   (`POST /api/app/session`, bearer: the access token) and opens the window at
   `https://<official>/app/enter?ticket=…&to=/s/…`. The server makes an
   ordinary session cookie for the window and redirects to `to` (a same-origin
   path only).
5. At each later launch, or when the web's session ends, the shell uses the
   refresh token (rotating, as now) and repeats step 4. The person sees no
   sign-in page.

### 8.3 What the server has and what is missing

Has: the authorize and token endpoints, PKCE S256, loopback redirects with any
port, private-use schemes, rotating refresh tokens with a grace period, the
consent page in the web, grants listed and revocable in the account, the proof
recorded on a grant and `gateGrant` against an organisation's single sign-on.

Missing, all small and each tested in S2:

1. **The authorization server for apps while MCP is off.** It is made only with
   `Machine` on. Apps need it whenever the site has a public URL.
2. **A first-party app client.** A fixed client ID per platform (a client ID
   metadata document at a fixed https address of the official site, so nothing
   is registered dynamically), redirect `http://127.0.0.1/callback`, allowed
   only the `app` resource.
3. **The `app` resource and an account-wide grant.** Today a grant has one
   tenant and chosen spaces, which fits an MCP client, not a person's device. An
   `app` grant has no tenant and no space list; it records the proof of the
   sign-in, as a session does. Its access token is accepted by exactly one
   route, the handoff; an `/mcp` token is refused there, and an `app` token is
   refused on `/mcp` (the audience check already does that).
4. **The handoff.** `POST /api/app/session` returns a ticket (random, single
   use, 60 seconds, kept hashed in memory); `GET /app/enter` trades it for a
   session cookie. The session carries the grant's ID: ending the grant ends
   its sessions; the session is listed as the app ("PetalBook for macOS, this
   device name"), and ending that session from the list revokes the grant too.
   The session is fresh for the step-up only if the sign-in in step 2 was
   within ten minutes, by the existing rule of the proof's time.
5. **Revocation by the client**: `POST /oauth/revoke` (RFC 7009) for sign-out
   from the app, so the refresh token dies on the server, not only on the
   device.
6. **The client version** on every app call (§10).

Why a handoff into a cookie session, rather than bearer tokens on `/api`: the
web app, the cross-site checks, the step-up, view-as refusal, the sessions
list and every route's access rules are built and tested for sessions. A
second kind of credential on every person route would double that surface. The
handoff adds one route and keeps one way of being signed in on the web.

### 8.4 Keeping and ending the credential

- **The refresh token is protected by the system's credential store**:
  Electron's `safeStorage` encrypts it with a key held by the macOS Keychain,
  Windows DPAPI or the Linux Secret Service, and the encrypted value is kept in
  the app's data directory. On Linux without a real backend (`safeStorage` can
  fall back to a fixed key; detection **to verify**) the token is not written
  and the person signs in at each launch. Access tokens and tickets live in
  memory only.
- **The window's cookie** for an app session has no `Max-Age`; a new one is
  handed off at each launch. If Electron keeps session cookies across exits
  (**to verify**), the server's short life for app sessions bounds the
  exposure.
- **Sign-out in the app** revokes the refresh token (8.3 item 5), ends the
  session, deletes the stored token and clears the account place's session
  data (cookies and storage of its partition).
- **Revocation elsewhere** (the person ends the session on the web, an
  administrator ends their sessions, the account is disabled): the next refresh
  fails, the shell shows the place as signed out, and the local spaces are
  untouched.

### 8.5 Step-up, single sign-on, app lock

- **Step-up.** The account pages in the app ask for re-verification as on the
  web. Password and a mailed code work everywhere; a passkey where the window
  supports WebAuthn for the server's domain (the web already hides it
  elsewhere, `web/src/lib/webauthn.ts`). "Verify with the organisation's
  sign-in" calls `account.reauthenticate`: the shell runs 8.2 again in the
  system browser and the window takes the new, fresh session. Most acts that
  count single sign-on are administration, which is not in the app.
- **Single-sign-on-only organisations.** The sign-in in step 2 is the
  organisation's own, in the browser, so it meets the rule, and the grant
  records that proof. When the rule is turned on later, `gateGrant` refuses a
  grant made without it and the shell asks to sign in again.
- **App lock gates the interface; it is not the credential.** It covers the
  window at launch and after a chosen idle time and unlocks by the system's
  authentication. The server does not know about it; while locked, the shell
  hands off no session. Desktop timing: §13.

## 9. Offline and sync

### 9.1 What the engine and Git give now

- **A local space in single-user mode works fully offline**: repository,
  index, drafts, history, all on the machine.
- **Nothing syncs.** Single-user mode refuses a remote; accounts mode's remote
  is "the truth" (§4), so offline a write is refused (`UnavailableError`,
  state `offline`).
- **Designed, not built**: two devices on one repository with fetch, merge,
  push, a three-way merge per page by its ID, conflict copies, and "a change
  beats a deletion"
  ([storage-and-sync.md §4.7](storage-and-sync.md#47-two-devices-using-the-same-repository-of-their-own-owner-2026-11-23));
  the same merge for drafts on the server (the 4.2 item of its §4.6 that was never
  done).
- **Partial clone** (`--filter=blob:none`) and the attachment repository with a
  bounded cache exist on the server (3.1) and are engine code.

Gaps for a desktop client:

| Gap | Why it matters | Where it is closed |
|---|---|---|
| A client-only engine | The client may not ship server code | E1 |
| Several spaces in one engine | One process per space is not a release shape | E2 |
| Sync for a local space (the mode of storage-and-sync §4.7), with the per-page three-way merge and conflict copies | Own-repository sync, and the base for server spaces offline; without the merge any sync either refuses or loses one side | E2 |
| Drafts | A draft in the app's engine is local; it becomes a commit locally and syncs as a commit. Server drafts of the same person are not seen offline (correct: they are the other device's typing) | E1 (the draft engine moves down) |
| Attachments | Offline only what is cached; the bounded cache must be reused in the engine | After E2 |
| Notifications | Server-only (`/api/notifications`); a local place has none | Not needed |
| Search index | Already local per space | Nothing to add |

### 9.2 First: local spaces and the person's own repository (E2)

Build the storage-and-sync §4.7 mode in the engine: a space whose repository follows a remote
**later**, not at once. Each change is a local commit; sync is fetch, merge per
page, push, at open, on a timer, after an edit and by hand; a rejected push
fetches and merges again; never a forced push. It needs no server change and no
sign-in, it is what local mode with "connect your own repository" already
promises, and the merge it needs is the same merge server spaces offline need.
The merge lives in the engine packages, as that section says, so the server uses the
same code for its drafts later.

### 9.3 Then (after S): server spaces offline on desktop

The app keeps, for the spaces the person marks "Keep on this computer", a clone
inside its engine, shown in the local place, with a sync state per space.
Options for how it talks to the server:

| | How | For | Against |
|---|---|---|---|
| A. Clone the provider's remote directly | The space's GitHub or other remote, with the person's own credentials | No server work | Does not exist for server-local spaces; bypasses the server's permissions, history rules and author attribution |
| B. Git smart HTTP on the server, both ways | `upload-pack` and `receive-pack` per space | Standard tools | A push would write the repository behind the write path: no journal, no index update, no validation, no quota, no author check, no push on to the provider |
| C. Fetch by Git, write by an endpoint | `upload-pack` only (read), and `POST /api/app/spaces/{space}/apply` taking a Git bundle of the app's commits on top of a commit the server has | Reads are cheap and standard (partial clone works); every write goes through the same write path as the web (txn, journal, index, validation, quotas, push to the provider), merged per page by the shared merge | Two routes to build and secure |

**Proposed: C.** The server checks a bundle before it applies anything: its
base is a commit of the space, it changes only allowed paths, every page
validates, sizes are within the tenant's limits, and the author recorded is the
signed-in person (`via: app`). It applies the bundle's changes as file writes
on top of the current tip with the per-page merge; what does not merge becomes
a conflict copy; the answer lists the new tip and the conflict copies.

**What authorises it**: the `app` grant. The access token gets a second
audience for these two routes (the Git read path and `apply`), and each request
is held to the person's permission in the space (read for fetch, write for
apply) and to the organisation's gates, exactly as a session's request is.
Removing the person from the space stops the next fetch; the app then keeps
the local copy read-only, marks it "No longer shared with you", and lets the
person export unsynced changes before removing it.

**Conflicts are shown** as on the server: a conflict copy is a page next to the
original, named so it sorts beside it, with a notice in the space and in the
app's sync state ("2 pages were changed on both sides; both versions kept").
Nothing is overwritten and nothing is silently combined, so the rule "never
implicitly drop a draft" holds offline too.

Offline content is never evicted while it has unsynced changes, whatever the
cache limit.

### 9.4 Mobile: what is decided, what is open

**Decided: native around the page, the shared web editor for the page.**
PetalBook-iOS and PetalBook-Android make native what surrounds a page:
navigation, page lists, search, settings, app lock, share, widgets,
notifications. The page editor is the shared web editor from Core's bundle in
a native webview, at first: a native Markdown editor on two more platforms is
the costliest part to build and to keep identical, and the web's phone editor
(the keyboard shell, the bar, the sheets; §3) carries over, the native shell
removing the system's accessory row (`keyboard.accessory`, §7.2). Whether a
platform later makes its editor native is decided per platform, from use.

**Open: how a phone holds an engine**, a separate design. The peers (§2) link
a core into the native app as a library (Anytype's Go core by `gomobile bind`)
or keep it in JavaScript in a webview. A gomobile build of the engine and
client packages has a working precedent, and Core's release would carry it
(§12); what it lacks is a `git` program on a phone, which the engine runs
today (§6.6), so a phone engine needs Git in-process or a different store, the
question the mobile design answers first. A phone reuses the web editor and
the bridge (§7), the sign-in (§8, with its own redirect form) and the server's
side of offline (§9.3 C), which does not care what the client's engine is.

**Decided for Git on phones (2026-12-03): keep every route open, measure
before choosing.** iOS cannot start a process at all, so the `git` program of
§6.6 is no answer there. In E2 the layer of `gitstore` that runs git goes
behind an interface (cheap then, while E2 touches that code anyway). Before
phone work starts, a pure-Go Git library is measured on a real phone with a
real-sized space: commit, history and sync, their speed and memory, and
whether it supports partial clone. If it is good enough, phones use it as a
second backend, and the same `gitstore` tests run against both. If not,
server spaces on a phone sync through the server without Git, and local spaces
on a phone look at libgit2 again.

## 10. Updates and compatibility

Three parts, three update paths:

| Part | Updated by | Must match |
|---|---|---|
| The shell, the engine and the bundled web | An app release (auto-update) | Each other: the shell pins one Core release, which holds the engine and the web; never negotiated |
| The server and its web | A server deploy | Each other: served together |
| Between them | | The bridge (§7.4), and the app's calls to the server (sign-in, handoff, later sync) |

The rule:

- Every call the shell or the engine makes to the server sends
  `PetalBook-Client: desktop/<app version> (bridge 1; engine <version>)`.
- `GET /api/meta` gains `api` (an integer that rises when a route used by apps
  changes incompatibly) and `clients`:
  `{"desktop": {"min": "0.4.0", "latest": "0.5.2"}}`, read from the site's
  settings, so raising the minimum needs no deploy.
- **An app below the minimum** is refused by the handoff and, later, by sync
  with `426 client_too_old` (and the download address). The shell shows a
  native "This version of PetalBook is too old for your account; update to
  continue" with Update, and the account place stays closed until updated. The
  local place keeps working, and unsynced changes are kept for after the
  update: an old app never loses data, it only stops writing to the server.
- **An app newer than the server** reads `api` and hides what the server lacks
  (for example "keep on this computer" without §9.3). It never blocks.
- **The server's web inside an older shell** uses its fallbacks for calls
  missing in `calls`; a fallback is dropped only after `min` has passed every
  shell that needed it.
- The minimum is raised only for a security or data reason. A Chromium
  security fix is a reason for an app release of its own.

## 11. Security review points

- **The client carries no server code** (§1, §5), so a flaw in accounts,
  administration or provider code cannot be reached on a person's machine, and
  the open client does not ship the closed server.
- **Loopback exposure.** Other users of the machine can reach a loopback port,
  and so can any web page through the browser. Option 2 of §6.4 opens no port.
  Option 1 needs the per-launch secret on every request, the existing `Host`
  check against DNS rebinding, the cross-site checks, and a secret that is
  never in a URL, argv or the environment. Processes of the same user are
  outside the model: they can read the repository files directly.
- **Electron hardening, ours to keep.** In every window context isolation and
  the sandbox on, Node integration off, `webSecurity` on; one preload exposing
  only `petalbookShell`, never `ipcRenderer` or any Electron or Node object;
  every IPC handler checks its sender (§7.3); the CSPs already served; a
  session permission handler denying camera, microphone, geolocation and the
  rest; fuses set at packaging (§6.7 S3); a supported Electron release. The
  shell is checked against Electron's security checklist at S1 and at each
  Electron major upgrade.
- **The bridge as an attack surface.** Allowed origins are the local place's
  and the official server's, top frame only, checked in the main process. The
  server's pages with third-party frames (captcha on sign-in and registration)
  are in the system browser, never in the window. The bridge has nothing
  dangerous in it (§7.3), so a missed check exposes little.
- **Navigation.** The window may show only its place's origin. `will-navigate`
  and the window-open handler cancel any navigation or new window to another
  origin and hand http and https links to the system browser
  (`shell.openExternal`, only after the scheme check). The server's CSP stays
  as it is (`frame-ancestors 'none'`, `connect-src 'self'`). The window never
  shows a provider's sign-in page.
- **The engine's cross-site rules** stay on in app launch mode; only the
  secret, and for option 2 the custom origin, are added.
- **Auto-update integrity.** Unlike Tauri, Electron has no update signature
  apart from the systems' code signing: macOS checks the update's code
  signature; on Windows `electron-updater` checks the installer's publisher;
  for a Linux AppImage there is only the feed's hash over https (exact checks
  **to verify**). The feed is https only and a downgrade is refused. Whether to
  add our own signature over the feed, checked by the shell before applying
  any update, is decided in S3; such a key lives only in the release
  environment's secrets, with an offline backup.
- **Linux sandbox.** Chromium's sandbox on Linux needs unprivileged user
  namespaces or a setuid helper; some distributions restrict the former. The
  app must not ship with the sandbox off to get around it (**to verify** how
  the AppImage and `.deb` behave on such a distribution, S1).
- **Secrets at rest.** The refresh token only through the system's credential
  store (§8.4); no plain-text fallback. The launch secret only in memory. The
  repositories and the state database are as private as the person's other
  files; the app does not encrypt them (disk encryption is the system's).
- **Crash logs** carry the engine's and shell's own messages, versions and
  stack traces, never page text, titles, paths of pages, URLs with tickets or
  tokens. The engine's log lines are reviewed for this before S1 ships (they
  are written for an operator, who may see paths); the shell redacts query
  strings. Reports are written to a local file; one is sent only when the
  person presses "Send report", after being shown what it holds (§13).
- **Deep links** are untrusted input: a link may only open a path in a place
  (`nav.open`), never sign in, sign out, change a setting or start a sync.
- **The sign-in redirect listener** accepts one request, on `127.0.0.1` only,
  checks `state` and `iss`, and closes; PKCE makes a stolen code useless.
- **The git binary** the app ships is covered by the app's code signature like
  the rest of the bundle; the engine runs only that one (`--git`).

## 12. Repositories and build layout

| Repository | Holds | Visibility |
|---|---|---|
| `PetalBook-Server` | The server-only code: accounts, organisations, the administration's server logic, providers, quotas, mail, the authorization server, the state database, `cmd/petalbook` | This repository after R; may go private |
| `PetalBook-Core` | The engine and client packages, `cmd/petalbook-engine`, the whole web app (the administration screens too, for now), the bridge contract (§7) | Public, AGPL-3.0, the CLA kept |
| `PetalBook-Desktop` | The Electron shell only: main process, preload, packaging, build script | Open, like the rest of the client |
| `PetalBook-iOS`, `PetalBook-Android` | The native apps (§9.4) | Created when that work starts |

**A Core release** is a tag `vX.Y.Z` with: the engine with the web embedded
(`CGO_ENABLED=0`; Windows, macOS, Linux; amd64 and arm64); the web bundle on
its own, for the server and the phone apps; the bridge contract (its major
version and the TypeScript declaration of calls and events); later, once
§9.4 is designed, the engine as a phone library; and a checksums file
(SHA-256 of each artefact). The tag is also the Go module version.

**A platform repository pins Core** in one file: the Core version and the
SHA-256 of each artefact it takes. Its build downloads them, refuses a hash
that differs and a bridge major the shell does not implement; raising the
version is a pull request changing that file. No platform builds Core from
source or reads its tree by path. PetalBook-Desktop's build fetches the engine
for the target, places it and the git build outside the asar archive (an
executable cannot run from inside it), and runs the packager. The shell
depends on no Go package and no web source; the only links are the
`--app-launch` protocol (§6.3) and the bridge (§7).

**The server depends on Core** as Go code and embeds its web bundle. Go
refuses imports of another module's `internal/` packages, so R moves what the
server imports to an importable path in Core (for example
`petalbook.app/core/engine/...`; the names are R's choice). Two ways to pin:

| | A. Git submodule plus `replace` | B. Go module dependency |
|---|---|---|
| How | Core at one commit under `core/`; `replace petalbook.app/core => ./core` | `go.mod` requires a Core tag; `go.sum` and the checksum database hold its content |
| Works today | Yes, whatever the module path | Only for a path that resolves: the GitHub path does; `petalbook.app/core` does not, since petalbook.app serves no `go-import` meta (on 2026-12-03 the name did not resolve at all) |
| What it pins | Any commit, by path, unlike the platforms | A release, checked against `go.sum` |
| Clones, worktrees, CI, Docker | Each needs the submodule step; a missed one fails or builds an old commit | Plain `go build`; one module cache for every worktree |
| Changing both at once | Edit inside the submodule | A local, uncommitted `go.work` (§4) |

**Recommended: B, with the module path `petalbook.app/core`, and petalbook.app
serving its `go-import` meta (one static answer pointing at Core's GitHub
repository) as part of R's done list.** It pins a release, as the platforms
do, verified by `go.sum`; it has no submodule step to forget in the many
worktrees, CI and the Docker build; and the vanity path survives a move of
the repository, which has happened once (2026-11-25), where a GitHub path
would change every import. If the domain is not serving when R is otherwise
ready, A is the fallback with the same module path, so switching to B later
changes `go.mod` only. `make release` fetches the web bundle of the Core
version in `go.mod`, checks it, and embeds it in a small package of the
server's own (where `internal/webdist/dist` is today); the server's contract
run takes the suite from the copy of that version that `make core-tree`
makes in `.core/<version>` (the module cache is read-only, and the suite
installs its packages beside itself).

**CI.** Jobs move rather than multiply: Core runs the Go and web jobs (engine,
client layer, `--app-launch`, `--git`, `shell.ts`); the server its Go job and
contract run against the pinned Core; PetalBook-Desktop the shell's tests, and
its three-system builds on a tag and by manual dispatch. A per-pull-request
desktop build is asked first. The engine's contract run is Core's `make contract`, in
Core's CI; the server's postgres job runs Core's suite from the tree of the
pinned version against the server (`make contract`).

## 13. Decisions and the open question

**Decided by the owner (2026-12-03).**

1. **Server spaces in the app show the server's own web app, loaded live from
   the server**, which is what makes server updates reach the app without a
   release. **They must also work offline**: this is a requirement, not an
   option. While there is no network, the window is served by the local engine
   from the app's own copy of the space (§9.3), and what was written is sent
   when the network is back. Until §9.3 is built, a server space needs the
   network, and no release is called complete without it.
2. **The licence and the server going private.** No plan to close the server
   for now; what was already public stays public under its licence. It must be
   able to go private at any time, hence the early split (§4). PetalBook-Core
   is AGPL-3.0, keeping the CLA.
3. **Crash reports are sent only when the person presses a button.** A report
   stays a local file; "Send report" shows what it holds and sends that one
   report to the official server, and "Copy report" stays beside it. Nothing
   is sent by itself, and no setting turns automatic sending on. A report
   holds the engine's and the shell's own messages and versions and never page
   content (§11). The server's endpoint that receives a report is to be built
   with S3, and the privacy statement (5.15) names it before the first outward
   release.
4. **Linux is in the first release**, as AppImage and `.deb`. What S1 has to
   show is how, not whether: the Chromium sandbox on distributions that
   restrict user namespaces, the credential store where there is no Secret
   Service, and updates (Electron itself has no updater for Linux).
5. **No app lock on the desktop in the first release**; it comes with the
   phone shells.

The repositories, the early split and the phones are decided in §1.

**Open.**

- **Signing identities and the update feed.** Under whose name are the Apple
  Developer account and the Windows signing identity (the legal entity the CLA
  assigns to, or a maintainer for now), and where is the update feed
  (PetalBook-Desktop's releases, or an official domain)? *Recommendation:
  the entity the CLA names, once it exists; until then unsigned beta builds
  for the team only; the feed on the official domain, so the repository can
  move without breaking installed apps.*

## 14. To verify in the spike

Facts this design relies on that could not be checked from documentation:

- The engine on Windows and macOS: it cross-compiles, but CI tests only Linux
  and it has not been run on either.
- Electron's custom scheme through `protocol.handle`: streaming of large
  request bodies and of downloads, cookies and `localStorage` under the
  privileged `standard` scheme, and the origin the engine sees.
- Downloads (`will-download`), file pickers and drag and drop in a sandboxed
  renderer; the preload running before page scripts on every top-frame
  navigation and not in subframes; session cookies dropped on exit; WebAuthn in
  the window on each system.
- `safeStorage` on each system, and how to tell a real Linux backend from the
  fallback on the pinned version.
- `electron-updater`: which checks it makes on each system (code signature,
  publisher, hash), AppImage and `.deb` behaviour, and whether a signature of
  our own over the feed is practical.
- The Chromium sandbox on a distribution that restricts unprivileged user
  namespaces, for the AppImage and the `.deb`.
- The current Electron version to pin, its fuse names, the installer sizes and
  memory with one open page on each system.
- The git build to ship on Windows and macOS, its size, the oldest git the
  allow-list accepts.
