# App clients, desktop first

Status: proposal, 2026-12-03. Nothing here is built. It replaces the shell
direction of 4.4 in [milestones/phase-4.md](milestones/phase-4.md) (Wails or
webview_go, a "connect to a server" mode that relied on the web's offline
store) and keeps its other rules: the official build has no server address
setting, the local engine is guarded by a per-launch secret, and a native app
syncs by Git. Framework facts that matter were checked against the
frameworks' own documentation on 2026-12-03; what could not be checked is
marked **to verify in the spike** and listed again in §11.

## 1. Scope and non-goals

What the owner decided, stated here as decided:

- **One codebase for the engine and the web content.** Each platform gets a
  native shell around one shared web content area. When the team later splits
  by platform, each platform may design its own shell (iOS materials, Face ID
  or fingerprint app lock); what is inside the content area stays shared.
- **The official server is the default**, a local mode without sign-in exists,
  and the client is open (the planned public repository PetalBook-App holds
  the engine, the web and the apps). The server may go closed.
- **Offline is for the apps only.** The web keeps no offline copies; its
  offline store, the service worker plan and the server's sync routes were
  removed (#176). An app does offline itself, with a local engine and Git sync.
- **Apps carry no administration**: no site console, no organisation console.
  An app has the person's own management only: account, security, app lock,
  preferences, their spaces. Administration stays on the web.
- **Mobile editing must be good.** The phone editor (the bar above the
  keyboard, sheets) lives in the shared web content, not in a shell.
- **Desktop comes first**: Windows, macOS and Linux from one codebase, with
  little per-platform work, so that a teammate can start now.

In scope here: the desktop client in full; the contract between any shell and
the web content; sign-in for native clients; offline on desktop; updates and
versions; the security points; where the code lives.

Not in scope: mobile storage and the embedded engine on phones (gomobile or
otherwise; §6.5 says only what is left open for it); mobile store listings;
real-time collaboration; a server address setting in the official build;
administration in any app.

## 2. What the code gives today

| Area | What exists | Where |
|---|---|---|
| Commands | `serve`, `user`, `security`, `draft`, `token`, `version`; every flag also from `PETALBOOK_<FLAG>` | `cmd/petalbook/root.go` |
| Single-user mode | `serve --space DIR`: one space, nobody signs in, loopback only unless `--insecure-no-auth`; `--state-dir` (default `<space>/.git/petalbook-state`), `--mcp` (default on, with an API token), `--inbox` | `cmd/petalbook/serve.go` |
| Accounts mode | `serve --data DIR`: sign-in, many spaces, remotes, `--public-url` (needed for providers and for the authorization server) | `cmd/petalbook/serve.go` |
| Remotes in single-user mode | Refused: `--pull-interval`, `--remote-host` and `--remote-timeout` are for accounts mode, "a single-user space stays local" | `cmd/petalbook/serve.go` (`serveConfig.check`) |
| Loopback guard | `RestrictHost`: a request whose `Host` is not a loopback name is refused (DNS rebinding); loopback origins on the request's port count as the server's own; cross-site checks on every non-GET | `internal/api/api.go` |
| Stop | `SIGINT`/`SIGTERM` stop the server; the background committer commits on the way out | `cmd/petalbook/serve.go` |
| Ready | `onReady` is a test hook only; the listening address is printed in a text log line, not in a form a program should parse | `cmd/petalbook/serve.go` |
| Web UI | Embedded by `make release` into `internal/webui/dist`; served as a single-page app with a strict CSP (`script-src 'self'`, `connect-src 'self'`, `frame-ancestors 'none'`); captcha providers widen it only while in force | `internal/webui/webui.go`, `Makefile` |
| Mode and version for the web | `GET /api/meta` gives `version` (the binary's version string), `maxUpload`, `maxImport`, `spaces`; `GET /api/session` gives `mode` (`single` or `accounts`) and the user; `GET /api/settings` gives the `features` map | `internal/api/accounts.go`, `internal/api/settings.go`, docs/api.md "Meta" |
| Git | The engine runs the `git` program (looked up on `PATH`; on macOS the real git behind the Xcode shim). There is no flag to name it | `internal/gitstore/runner.go` |
| Builds | `CGO_ENABLED=0` cross-compiles for Windows, macOS and Linux (checked 2026-12-03: about 56 to 59 MB before the web is embedded). SQLite is pure Go (`modernc.org/sqlite`). CI runs the tests on Linux only | `go.mod`, `.github/workflows/ci.yml` |

What the server has for clients that are not a browser:

- **Sessions** are cookies, made by the sign-in routes; each records a proof
  (how the person signed in) that the organisations' sign-in rules and the
  step-up read (`store.Proof`, docs/design/step-up.md).
- **API tokens** (`internal/tokens`, `internal/api/tokens.go`) are bound to
  spaces, read or read-write, and reach only the space routes plus
  `GET /api/meta`, `GET /api/session` and `GET /api/spaces`; never drafts,
  commits, account routes or administration. A token is never fresh for the
  step-up.
- **The authorization server** (`internal/oauth`): OAuth 2.1, public clients,
  PKCE with S256 only, resource indicators, the `iss` parameter, client ID
  metadata documents with dynamic registration as the fallback, rotating
  refresh tokens (access 10 minutes, idle expiry 90 days). Redirect URIs may be
  https, http on a loopback host with any port (RFC 8252 §7.3,
  `redirectAllowed` in `internal/oauth/flow.go`), or a private-use scheme
  (`validateRedirect` in `internal/oauth/cimd.go`). Its consent page is a page
  of the web app (`/oauth/consent`). It exists only in accounts mode with a
  public URL, and only while MCP is on (`Config.Machine`). Its access tokens
  are for `/mcp` only: every `/api` route answers `403 token_scope` to one
  (`internal/api/routes.go`). A grant is bound to one tenant and to chosen
  spaces, and `gateGrant` refuses it when its organisation now asks for single
  sign-on the grant was made without (`internal/api/tokens.go`). There is no
  revocation endpoint (RFC 7009); a person revokes a grant with
  `DELETE /api/account/grants/{id}` from a session.
- **Sign-in providers**: password, passkey, OIDC and plain OAuth 2.0 providers,
  SAML, GitHub; an organisation may be single-sign-on only
  (`signin.ssoOnly`). All of them start with a full-page navigation from the
  web (`window.location.assign(providerStartUrl(...))` in
  `web/src/pages/auth/LoginPage.tsx`, `SsoEntryPage.tsx`).
- **Step-up** (docs/design/step-up.md): a session is fresh for ten minutes after
  sign-in or re-verification by passkey, password or a mailed code; an
  organisation's own sensitive acts also count its single sign-on within ten
  minutes.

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

## 3. The desktop client

### 3.1 Three architectures

**(a) A thin shell** that opens the official server's web app in a window.

**(b) A shell with the engine** as a local process (a sidecar): the same Go
program in single-user mode, serving its embedded web app to the window over a
private channel, for local spaces that work offline; the same app also signs
in to a server account.

**(c) Both in one app**: the local engine always runs; the official server is
reached either through the engine (the engine as a client of the server) or
directly (the window opens the server's web app, as in (a)).

What each gives:

| | (a) thin shell | (b) engine only | (c) engine, server direct | (c') engine, server through engine |
|---|---|---|---|---|
| Local spaces, no sign-in | No | Yes | Yes | Yes |
| Own Git repository | No | Yes (when §6.2 is built) | Yes (same) | Yes (same) |
| Server account online | Yes | Only if the engine speaks to the server | Yes | Yes, once the engine proxies the whole API |
| Server spaces offline | No | Later, by a local clone | Later, by a local clone (§6.3) | Later, same |
| New server and web features reach the app | At once, with the server | Only with an app release | At once for server spaces; local spaces with an app release | Only with an app release |
| Work before the first release | Smallest | Medium | Medium | Largest: a client of the whole API, versioned against every server |

What "the app does not change when the server updates" means in each:

- In **(a)** the window's content is the server's web app, so every change of
  the web or the server reaches the app at the next load. What ships with an
  app release is only the shell: window, menus, sign-in, updater, the bridge.
- In **(b)** and **(c')** the web content is the copy bundled with the engine.
  Nothing reaches the app without a new app version. Auto-update makes that
  quiet, but it is still a release, signed and notarised on three systems.
- In **(c)** there are two contents in one app. Server spaces show the server's
  web app and update with the server. Local spaces show the engine's bundled
  web app and update with the app. The shell and the bridge (§4) ship with the
  app. Versions are negotiated at two edges only: the shell's bridge against
  whichever web content it shows (§4.4), and the app against the server's
  minimum client version (§7).

**Recommendation: (c), with the server reached directly.** Reasons:

1. It is the only option that gives both decided things: a local mode that
   works without the network, and server updates that reach the app without a
   release.
2. Server-account offline is not lost: it becomes a local clone kept by the
   same engine (§6.3), shown in the local content. It does not need the engine
   to proxy the whole API, which (c') would, and which would make every server
   change an app change.
3. The engine and its bundled web are built together from one commit, so they
   never disagree. The only cross-version edges are small and named.

The cost: two web contents of possibly different versions in one app. Both are
built from the same `web/` source, so the cost is that the server's web must
keep supporting every bridge version the server still accepts (§4.4, §7).

### 3.2 Framework

Candidates: Tauri 2 (Rust shell, system webview), Electron (bundled Chromium,
Node.js main process). One line each for the others:

- **Wails** (Go, system webview): the engine could live in the same process,
  but a crash of the UI layer would take the engine with it, the server
  packages would sit inside the UI process, and its release, updater and
  mobile story are thinner than Tauri's (current major version and its
  stability **to verify**).
- **webview_go and similar bindings**: a window and nothing else; no packaging,
  updater, deep links or single instance.
- **Native per platform** (WinUI, AppKit, GTK): three shells from the start,
  which the decision to begin with one desktop codebase rules out.

| | Tauri 2 | Electron |
|---|---|---|
| Rendering | System webview: WebView2 (Chromium, updates itself) on Windows, WKWebView on macOS (updates with the OS; an unsupported macOS keeps an old WebKit), WebKitGTK on Linux (version follows the distribution) | One Chromium, the same on all three, chosen by us |
| The editor across systems | Two engines to test: Chromium (Windows) and WebKit (macOS, Linux). The web already supports Safari, so WebKit is a known target; WebKitGTK is the risk: IME, selection, paste, drag and performance on older distributions (**to verify in the spike**) | One engine; what passes on Chromium passes everywhere |
| Size | Shell a few MB plus the engine (about 57 MB uncompressed today, before the web is embedded) and git | About 100 MB or more of Chromium plus the engine and git (**to verify**: current installer sizes) |
| Memory | One webview process family per window, shared with the system where the system shares it | A Chromium per app; more per window |
| Sidecar | First-class: `bundle.externalBin` with a target-triple suffix, started from Rust with the shell plugin (`app.shell().sidecar(...)`), stdin writable, stdout as events. Whether the sidecar is killed when the app exits is not stated in the docs (**to verify**; §3.3 does not rely on it) | `child_process` or `utilityProcess` from the main process; packaging the binary is our own work in the build config |
| Auto-update | The updater plugin: signatures mandatory and separate from OS signing; static JSON or a dynamic endpoint; Windows MSI and NSIS, macOS `.app.tar.gz`, Linux AppImage only (not deb or rpm). The plugin's Rust requirement (the docs say 1.94) **to verify** | Built-in `autoUpdater` on macOS (needs a signed app) and Windows (Squirrel or MSIX); no Linux updater (the docs point at the package manager); AppImage self-update needs a third-party module |
| Code signing | Apple Developer ID and notarisation; a Windows certificate or a signing service; Linux has none in common use. Same for both frameworks | Same |
| Web content confinement | Capabilities per window label and per platform; commands reach bundled content by default, and remote URLs only when a capability lists them (`remote.urls`). On Linux and Android Tauri cannot tell an iframe from the window (stated in its docs) | `contextIsolation`, `sandbox`, a preload with `contextBridge`; checks of the sender's frame and origin are ours to write |
| Deep links, single instance | The deep-link plugin plus the single-instance plugin (Windows and Linux deliver a link as a new process's argument); macOS registers schemes only at install; an AppImage loses its registration when moved | `setAsDefaultProtocolClient`, `requestSingleInstanceLock`; the same AppImage limit |
| Tray, menus | Built in (menus, tray, predefined items) | Built in |
| Mobile later | Tauri 2 builds iOS and Android from the same project, with the system webviews | No mobile; the phone shells are separate projects |

**Recommendation: Tauri 2.** Reasons, in the order of the project's rules:

1. *Correctness.* The risk Tauri adds is WebKitGTK on Linux. The web already has
   to work in Safari and on iOS, so WebKit is not new; the spike measures
   WebKitGTK on the distributions we name as supported, and if the editor is
   not good enough there, the fallback is to ship Linux later or on Electron
   (§10, Q2). The bundle can be a lean shell of Rust code whose only job is
   window, bridge and process; the Go engine stays the one place of logic.
2. *Runtime cost.* An installer of tens of MB instead of a hundred more, less
   memory per window, nothing to update but our own code.
3. *Maintainability.* The updater with mandatory signatures, sidecars, deep
   links and single instance are documented plugins. Whether the same project
   carries the phone shells is not needed for this decision (§6.5 and the
   platform split say each phone platform may design its own shell); that it
   can is an option, not a reason.

What the recommendation does not settle: the team must write some Rust. The
shell is small (process supervision, bridge commands, sign-in listener,
keychain), so it stays small on purpose: no business logic goes into it.

### 3.3 The engine as a sidecar

The app ships the `petalbook` binary (single-user mode for now; a client-only
binary is a later step, §9) and a `git` program (§3.6).

**Start.** The shell starts
`petalbook serve --space <space dir> --state-dir <state dir> --app-launch`
with stdin and stdout as pipes. `--app-launch` is a new hidden flag that means:

- read one line from stdin: the launch secret (32 random bytes, base64url),
  never on the command line (which other users can read) and never in the
  environment;
- listen where the shell says (§3.4), and when ready write one JSON line to
  stdout: `{"ready": "127.0.0.1:49731", "version": "…", "api": 1}`;
- **exit when stdin reaches end of file.** This is how the engine never
  outlives the shell, on all three systems, without job objects, process
  groups or `prctl`: when the shell exits or is killed, the system closes the
  pipe. The exit is the normal stop (drafts written, commits made), the same
  as `SIGTERM` today. Windows has no `SIGTERM` for a child process, so this
  path is also the only clean stop there;
- `--mcp=false` unless the person turns MCP on in the app's preferences (a
  later item: an MCP client would need a stable address).

**Quit.** The shell sends `app.quitting` to the web (§4.2), waits up to two
seconds for `app.readyToQuit` (the page's unsaved typing reaches the engine),
closes the engine's stdin, waits up to fifteen seconds for it to exit, then
kills it. A kill at that point loses nothing that was stored: drafts are in the
state database and file writes go through the write journal
([storage-and-sync.md §4.9](storage-and-sync.md#49-the-write-journal-and-how-commits-are-cut-approved-2026-11-24)),
which the next start replays.

**Crash.** When the engine exits on its own, the shell shows a native "The
local engine stopped" view with Restart, and keeps the last lines of its
stderr (no page content, §8) for a report. The web content of server spaces is
not affected.

**Where things live.** Under the system's app data directory
(`%APPDATA%\PetalBook`, `~/Library/Application Support/PetalBook`,
`$XDG_DATA_HOME/petalbook`): `spaces/<id>/` (the repositories),
`state/<id>/` (index and state database, outside the repository, so that a
synced folder never carries a SQLite file), `app.json` (the shell's own
settings). Several local spaces need the single-user form to hold more than
one space ("several spaces, no accounts", phase-4 4.4); until then the app
starts one engine per open local space, which is correct but costs one process
each, so it is a stopgap for the spike, not the release.

### 3.4 How the window reaches the engine

Two ways, decided by measurement in the spike:

1. **Loopback TCP with a per-launch secret.** The engine listens on
   `127.0.0.1` on a port the shell remembers in `app.json` (chosen once; a new
   one only when it is taken). Every request must carry the secret in a cookie
   (`pb_launch`, HttpOnly, SameSite=Strict, compared in constant time), or it
   is refused with 403 before routing; the `Host` check stays. The window gets
   the cookie by a first navigation to `/app/enter?ticket=…`: the ticket is a
   second random value, single use, valid for 30 seconds, which the engine
   trades for the cookie and a redirect to `/`. So the secret never appears in
   a URL, and a ticket seen later in a history is spent.
2. **A custom scheme proxied by the shell to a private socket**: the window
   loads `petalbook-local://…`; the shell forwards each request to the engine
   over a Unix socket (Windows: an AF_UNIX socket or a named pipe). No TCP port
   is open at all, so neither other users of the machine nor web pages can
   reach the engine, and no secret is needed.

The port must be **stable**, because a web origin includes its port and
`localStorage` belongs to the origin: a new port each launch would lose the
theme, the home preferences and, worse, the unsent text of the quick-capture
box. Option 2 has a stable origin by construction. Option 2 is preferred if the
spike shows on all three systems that a custom-scheme handler streams large
uploads and downloads without holding them in memory, keeps cookies and
`localStorage`, and gives the page an origin the engine's cross-site checks
can accept (Tauri maps custom schemes to `http://<scheme>.localhost` on
Windows: **to verify** how that looks to the engine). Otherwise option 1.

### 3.5 What the shell owns, what the web owns

| The shell | The web content |
|---|---|
| Windows: open, close, restore size and place, one window per place (§4.2 `places.*`), the window title from `nav.changed` | Everything inside the page: navigation, spaces, editor, search, settings pages |
| Menus and system shortcuts (New window, Close, Quit, Find in page where the webview lacks it); menu items that are app commands are sent as `menu.command` | Shortcuts inside the page (the editor's, `/`, search) |
| Links to other sites: opened in the system browser, never in the window (§8) | Deciding what is a link and where it goes |
| Downloads: the webview's download events, a native save dialog | The links and buttons that start them |
| File pickers: the webview's own (`<input type=file>`) | Uploads |
| Notifications: native notices, the dock or taskbar badge | What is new (the bell's polling), what a notice says |
| Sign-in: the system browser, the redirect listener, the keychain, renewing the web's session (§5) | The account pages (profile, security, tokens, sessions) as on the web |
| Updates: checking, downloading, verifying, restarting | Nothing |
| App lock: covering the window, the system's authentication | Nothing; it does not know |
| The engine process | Nothing; it sees an origin |
| Deep links and the single instance | Reacting to `nav.open` |

The web hides, inside a shell, the entry points of the site and organisation
administration (the administration's home, `/admin/…`, an organisation's
console). A route of the administration opened in a shell shows one line, "The
administration is on the web", with a button that calls
`link.openExternal` with the same address on the server. The person's own
pages (account, security, sessions, tokens, their spaces, preferences) stay.

### 3.6 Git on the desktop

The engine needs a `git` program. Windows usually has none; macOS has one only
after the Xcode command-line tools are installed (the shim asks to install
them); Linux distributions have it as a package. The app therefore ships a git
of its own on Windows and macOS and names it to the engine with a new flag
(`--git PATH`, also `PETALBOOK_GIT`), which `gitstore.gitProgram` uses before
`PATH`. On Linux the package depends on the distribution's git; the AppImage
carries one. The version the engine needs (partial clone, the allow-list of
`safegit.go`) sets the minimum. Which git build to ship on each system, and its
size, are **to verify in the spike**.

### 3.7 First milestones

Each is small enough to start now. None adds a per-pull-request CI job: the
engine side is tested in the existing Go job, the web side in the existing web
job, and the three-system builds run in `release.yml` on a tag and by manual
dispatch. Adding any other job is asked first (the project's CI rule).

**D1. The spike** (one person, about two weeks).

- A Tauri 2 app with one window. It starts `petalbook serve --space …
  --app-launch` as a sidecar, passes the secret, waits for the ready line,
  enters through the ticket, shows the local web app.
- Quit from the menu and by closing the last window: the engine exits within
  the timeouts of §3.3, its last commit is made.
- Kill the shell (`kill -9`, Task Manager): the engine exits by itself within a
  second, no orphan process.
- Kill the engine while typing: restart from the crash view; what had reached
  the engine is there; the journal replayed.
- Measure on Windows 11, macOS (the oldest version we support) and two Linux
  distributions (one LTS from two years ago, one current): installer size, cold
  start to first paint, memory with one open page, and the editor checklist on
  WebKitGTK (IME for Chinese and Japanese, selection across blocks, paste from a
  browser and from an office suite, drag of a block, image upload, the phone
  layout at a narrow window).
- Decide §3.4 (loopback or custom scheme) on the measurements.
- Done looks like: a short report with the numbers and the decisions, the
  `--app-launch` and `--git` flags merged with their tests, the shell in
  `apps/desktop/` building on all three by manual dispatch.
- Tests: Go tests of `--app-launch` (the ready line; stdin closed → normal stop
  with the commit made; a request without the cookie refused; a ticket used
  twice refused; an expired ticket refused); a shell unit test (Rust) of the
  supervisor's timeouts with a fake engine. The kill tests are a written
  checklist run by hand on each system once, recorded in the report.

**D2. Sign-in to a server account.**

- Server: the app client and the `app` resource on the authorization server,
  the handoff into a web session, revocation, the minimum client version
  (§5.3, §7). The authorization server runs for apps even while MCP is off.
- Shell: the system browser with PKCE, the loopback redirect, the refresh token
  in the keychain, a window that opens the server's web app with the handed-off
  session, renewal on 401, sign-out.
- Web: `shell.ts` (§4.1), the hidden administration, `account.*` calls instead
  of the sign-in page.
- Done looks like: sign in with a password, a passkey in the browser, Google,
  and an organisation's SAML; the app's session appears in the person's list of
  sessions as "PetalBook for macOS", and ending it there signs the app out;
  an organisation that turns on single sign-on only refuses the app's grant
  made without it, and the app asks to sign in again.
- Tests: Go tests in the existing go job, written like `internal/oauth`'s and
  `internal/api/signin_oauth2_flow_test.go`: the full flow with a fake loopback
  redirect; the handoff ticket single use and expiry; the session ends with the
  grant; an `/mcp` token refused by the handoff and an `app` token refused by
  `/mcp`; `ssoOnly` refusing an old grant; a client below the minimum refused.
  Web tests with a fake bridge in the existing web job.

**D3. Packaging, signing, update.**

- Windows: NSIS per-user installer (no administrator rights), signed.
  macOS: a universal `.app` in a `.dmg`, signed with Developer ID and
  notarised. Linux: AppImage (self-updating) and `.deb` (updated by the
  package manager).
- The updater with its own signing key (kept like the release key), a static
  JSON feed with `stable` and `beta` channels.
- Done looks like: install fresh, then update from the previous version, on
  each system, without the person doing more than "Restart"; an update with a
  bad signature is refused; the engine's data is untouched by an update.
- Tests: the release workflow builds and signs on three runners on a tag; a
  manual-dispatch run publishes to the `beta` channel; the update from the
  previous beta is checked by hand once per system and recorded in the release
  notes.

After these: several local spaces in one engine; own-repository sync (§6.2);
offline copies of server spaces (§6.3).

## 4. The contract between a shell and the web content

### 4.1 How the web knows it is in a shell

The shell injects, before any page script runs, one global object:
`window.petalbookShell`. In Tauri it is an initialization script that wraps
Tauri's IPC; in any other shell it is that shell's equivalent (a preload with a
context bridge in Electron, a user script in a native WKWebView or Android
WebView). The web never imports a framework's package: it reads only this
object, through one module, `web/src/lib/shell.ts`. Without the object the web
is in a browser and behaves exactly as today.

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
the handoff (§5.3), which records the client, so no user-agent sniffing.

### 4.2 Calls and events, version 1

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

### 4.3 Rules for the bridge

- **Only two origins may call it**: the local place's own origin (§3.4) and the
  official server's origin, in the top frame. A call from any other origin, or
  from a frame, is refused as `denied` in the shell's code, whatever the
  framework's capabilities say (Tauri cannot tell a frame from the window on
  Linux; see §8).
- **Nothing in it reads or writes files, starts programs, or returns secrets.**
  `link.openExternal` accepts only http, https and mailto, and the shell shows
  links to other hosts in the system browser, so the worst a hostile page can
  do through it is open a web page or show a notice.
- **Payloads are checked by the shell** (types, lengths, a path must start with
  `/` and not `//`), as the server checks request bodies.

### 4.4 Versions of the contract

- `bridge` is a major version. A call is never changed in place: a new shape is
  a new name (`notify.show2`), and the old name stays while any supported shell
  may lack the new one.
- Adding a call or an event does not change `bridge`; the web finds it in
  `calls` and `events`.
- `bridge` changes only when the envelope itself changes (how `call` and `on`
  work). Then the server's web keeps both majors until the minimum client
  version (§7) has passed every shell of the old one.
- The bundled web and its shell come from the same release, so the local place
  never meets an unknown version; the server's web meets every app version at
  or above the minimum, which is why every call has a fallback.

## 5. Sign-in for native clients

### 5.1 The choice

| | Sign-in inside the webview, cookies | The system browser, authorization code with PKCE |
|---|---|---|
| Providers | Google refuses sign-in in embedded webviews; other providers may; organisations' SAML pages work but without the person's password manager | Every provider works as in the browser, with the browser's saved passwords, passkeys and the identity provider's existing session |
| Passkeys | WebView2: to verify; WKWebView: only with an associated-domains entitlement (**to verify**); WebKitGTK: no WebAuthn (WebKit bug 205350 is open as of the check) | The browser's own |
| Trust | The person types the password into our window, which they cannot check is the real site | The person sees the real address in their own browser |
| Where the credential lives | The webview's cookie store on disk | The system keychain |
| Server work | None | Some (§5.3) |

**Decision proposed: the system browser, authorization code with PKCE**
(RFC 8252), against the authorization server that already exists. The redirect
on desktop is a **loopback** URI: the shell listens on `127.0.0.1` on a free
port for exactly one request to `/callback`, then stops listening. The server
already accepts any port for a registered loopback redirect. A private-use
scheme (`app.petalbook:/callback`) is allowed by the server too, but on
desktop any program can register a scheme and an AppImage loses its
registration when moved, so loopback is the desktop choice; phones use claimed
https links or a private-use scheme, decided with the phone shells.

### 5.2 The flow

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

### 5.3 What the server has and what is missing

Has: the authorize and token endpoints, PKCE S256, loopback redirects with any
port, private-use schemes, rotating refresh tokens with a grace period, the
consent page in the web, grants listed and revocable in the account, the proof
recorded on a grant and `gateGrant` against an organisation's single sign-on.

Missing, all small and each tested in D2:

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
   from the app, so the refresh token dies on the server, not only in the
   keychain.
6. **The client version** on every app call (§7).

Why a handoff into a cookie session, rather than bearer tokens on `/api`: the
web app, the cross-site checks, the step-up, view-as refusal, the sessions
list and every route's access rules are built and tested for sessions. A
second kind of credential on every person route would double that surface. The
handoff adds one route and keeps one way of being signed in on the web.

### 5.4 Keeping and ending the credential

- **The refresh token is kept in the system keychain**: macOS Keychain, Windows
  Credential Manager, the Secret Service on Linux (GNOME Keyring, KWallet).
  Where there is no Secret Service, the app does not write the token anywhere
  and asks the person to sign in at each launch. Access tokens and tickets live
  in memory only. Which Rust library, and its behaviour on each system, **to
  verify in the spike**.
- **The window's session cookie** is a session cookie (no `Max-Age`) for app
  sessions, so the webview does not need to keep it across launches; a new one
  is handed off at each launch. Whether each webview drops session cookies on
  exit **to verify**; if one does not, the server's short life for app sessions
  bounds the exposure.
- **Sign-out in the app** revokes the refresh token (5.3 item 5), ends the
  session, deletes the keychain entry and clears the account place's webview
  data.
- **Revocation elsewhere** (the person ends the session on the web, an
  administrator ends their sessions, the account is disabled): the next refresh
  fails, the shell shows the place as signed out, and the local spaces are
  untouched.

### 5.5 Step-up, single sign-on, app lock

- **Step-up.** The account pages in the app ask for re-verification as on the
  web. Password and a mailed code work in every webview. A passkey works where
  the webview supports WebAuthn for the server's domain; elsewhere the web hides
  that method (`web/src/lib/webauthn.ts` already tests for WebAuthn before offering it). "Verify with the
  organisation's sign-in" calls `account.reauthenticate`: the shell runs 5.2
  again in the system browser, the new session is fresh, and the window
  replaces its session. Most acts that count single sign-on are an
  organisation's administration, which is not in the app.
- **Single-sign-on-only organisations.** The sign-in in step 2 is the
  organisation's own, in the browser, so it meets its rule; the grant records
  that proof. When the organisation turns the rule on later, `gateGrant` already
  refuses a grant made without it, and the shell asks to sign in again.
- **App lock gates the interface; it is not the credential.** It covers the
  window at launch and after a chosen idle time, and unlocks by the system's
  authentication (Touch ID, Windows Hello; on Linux a PIN of the app). The
  refresh token's protection is the keychain's. The server does not know about
  app lock and never asks for it. While locked, the shell does not hand off a
  session. Desktop app lock is §10 Q4.

## 6. Offline and sync

### 6.1 What the engine and Git give now

- **A local space in single-user mode works fully offline**: the repository,
  the index (search, lists, links), drafts in the state database, history, all
  on the machine.
- **Nothing syncs.** Single-user mode refuses a remote. The remote mode of
  accounts mode is "the remote is the truth": every write is pushed before it
  is answered (`internal/space/remote.go`), so with the network gone a write
  is refused (`UnavailableError`, state `offline`). That is right for a server;
  it is the opposite of what an offline client needs.
- **Designed, not built**: two devices on one repository with fetch, merge,
  push, a three-way merge per page by its ID, conflict copies, and "a change
  beats a deletion"
  ([storage-and-sync.md §4.7](storage-and-sync.md#47-two-devices-using-the-same-repository-of-their-own-owner-2026-11-23));
  the same merge for drafts on the server (the 4.2 item of §4.6 that was never
  done).
- **Partial clone** (`--filter=blob:none`) and the attachment repository with a
  bounded cache exist on the server (3.1) and are engine code.

Gaps for a desktop client:

| Gap | Why it matters |
|---|---|
| Sync for a local space (the §4.7 mode) | Own-repository sync, and the base for server spaces offline |
| The per-page three-way merge and conflict copies | Without it any sync either refuses or loses one side |
| Several spaces in single-user mode | One engine per space is a stopgap |
| Drafts | A draft in the app's engine is local; it becomes a commit locally and syncs as a commit. Server drafts of the same person are not seen offline (correct: they are the other device's typing) |
| Attachments | Offline only what is cached; the bounded cache exists for the attachment repository on the server and must be reused in the engine |
| Notifications | Server-only (`/api/notifications`); an offline place has none, and a local place has none at all |
| Search index | Already local per space; nothing to add |

### 6.2 First: local spaces and the person's own repository

Build the §4.7 mode in the engine: a space whose repository follows a remote
**later**, not at once. Each change is a local commit; sync is fetch, merge per
page, push, at open, on a timer, after an edit and by hand; a rejected push
fetches and merges again; never a forced push. It needs no server change and no
sign-in, it is what local mode with "connect your own repository" already
promises, and the merge it needs is the same merge server spaces offline need.
The merge lives in the engine packages, as §4.7 says, so the server uses the
same code for its drafts later.

### 6.3 Then: server spaces offline on desktop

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
Nothing is overwritten and nothing is silently dropped, so the rule
"never implicitly drop a draft" holds offline too.

Offline content is never evicted while it has unsynced changes, whatever the
cache limit.

### 6.4 What to build first

1. The merge and conflict copies in the engine (shared, tested on both sides).
2. The §6.2 sync mode for local spaces.
3. Then C: the read path and `apply` on the server, the "keep on this computer"
   choice in the app.

### 6.5 Left open for mobile

How a phone holds an engine (gomobile, a smaller engine, or no engine and a
different store) is a separate design. This document fixes only what a phone
reuses: the bridge (§4), the sign-in (§5, with its own redirect form), and the
server's side of offline (§6.3 C), which does not care what the client's
engine is.

## 7. Updates and compatibility

Three parts, three update paths:

| Part | Updated by | Must match |
|---|---|---|
| The shell, the engine and the bundled web | An app release (auto-update) | Each other: built together, never negotiated |
| The server and its web | A server deploy | Each other: served together |
| Between them | | The bridge (§4.4), and the app's calls to the server (sign-in, handoff, later sync) |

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
- **An app newer than the server** reads `api`; what the server lacks is hidden
  (for example "keep on this computer" against a server without §6.3). It never
  blocks.
- **The server's web inside an older shell** finds calls missing in `calls` and
  uses its fallbacks. Raising `min` is how old shells are retired; the web may
  drop a fallback only after `min` has passed every shell that needed it.
- The minimum is raised only for a security or data reason, not to push people
  to new features.

## 8. Security review points

- **Loopback exposure.** Other users of the machine can reach a loopback port,
  and so can any web page through the browser. Option 2 of §3.4 opens no port.
  Option 1 needs the per-launch secret on every request, the existing `Host`
  check against DNS rebinding, the cross-site checks, and a secret that is
  never in a URL, argv or the environment. Processes of the same user are
  outside the model: they can read the repository files directly.
- **The bridge as an attack surface.** Allowed origins are the local place's
  origin and the official server's, top frame only, checked in the shell's own
  command code. The server's pages that show third-party frames are the
  captcha widgets on sign-in and registration; in the app those pages are in
  the system browser, never in the window. Tauri's documented limit (on Linux
  it cannot tell a frame from the window) is why the shell checks the frame
  itself where the webview lets it, and why the bridge has nothing dangerous
  in it (§4.3).
- **Navigation.** The window may show only its place's origin. Any navigation
  or new-window request to another origin is cancelled and handed to the
  system browser. The server's CSP stays as it is (`frame-ancestors 'none'`,
  `connect-src 'self'`). The window never shows a provider's sign-in page.
- **The engine's cross-site rules** stay on in app launch mode; only the
  secret is added.
- **Auto-update integrity.** Updates are verified with the updater's signature
  key (mandatory in Tauri) on top of the systems' code signing; the feed is
  https only; a downgrade is refused. The private keys live only in the release
  environment's secrets, with an offline backup: losing the updater key strands
  every installed app.
- **Secrets at rest.** The refresh token only in the keychain; no plain-text
  fallback. The launch secret only in memory. The repositories and the state
  database are as private as the person's other files; the app does not
  encrypt them (disk encryption is the system's).
- **Crash logs** carry the engine's and shell's own messages, versions and
  stack traces, never page text, titles, paths of pages, URLs with tickets or
  tokens. The engine's log lines are reviewed for this before D1 ships (they
  are written for an operator, who may see paths); the shell redacts query
  strings. Reports are written to a local file; sending them anywhere is §10
  Q5.
- **Deep links** are untrusted input: a link may only open a path in a place
  (`nav.open`), never sign in, sign out, change a setting or start a sync.
- **The sign-in redirect listener** accepts one request, on `127.0.0.1` only,
  checks `state` and `iss`, and closes; PKCE makes a stolen code useless.
- **The git binary** the app ships is verified by the app's own signature like
  the rest of the bundle; the engine runs only that one (`--git`).

## 9. Repository and build layout

**For now: `apps/desktop/` in this repository.** The engine and the web are
here, and a teammate can start today without a second repository's release
process. It contains the Tauri project (`src-tauri/`), the injected bridge
script, and a build script that:

1. runs `make release` with the target's `GOOS`/`GOARCH` (the engine with the
   web embedded, `CGO_ENABLED=0`);
2. places it as the sidecar with its target-triple name;
3. places the git build for the target;
4. runs the Tauri build.

The shell depends on no Go package and the web depends on no shell package;
the only links are the `--app-launch` protocol (§3.3) and the bridge (§4), both
written in docs/api.md when D1 lands.

**Later: the public PetalBook-App repository** (engine, web, apps), as the
open-source split plans. Two things move with it: the shell, and a
**client-only engine binary** (`cmd/petalbook-engine`) that serves the local
API without the server-only packages, which the boundary test
(`internal/boundary/boundary_test.go`) already keeps apart for the engine
packages. Until then the sidecar is the full `petalbook` binary in single-user
mode; it is larger than it needs to be and carries server code into an open
client, which is acceptable only while both are in one public repository.

**CI.** Per pull request: nothing new. The `--app-launch`, `--git`, handoff and
sync tests run in the existing Go job; `shell.ts` and the hidden
administration in the existing web job. The Tauri shell's own Rust tests run
in the desktop build. The desktop builds for three systems run in
`release.yml` on a tag and by manual dispatch. A per-pull-request desktop
build job, if wanted later, is asked first.

## 10. Open questions for the owner

Each has a recommendation, so work can start before the answer.

1. **Server spaces in the app show the server's own web app, loaded live from
   the server.** This is what makes server updates reach the app without a
   release, and it means the app needs the network for server spaces until
   §6.3. *Recommendation: yes.*
2. **Linux on the system webview.** If the D1 spike finds the editor not good
   enough on WebKitGTK, do we (a) ship Windows and macOS first and Linux later,
   (b) ship Linux on Electron, or (c) ship Linux as is with a note?
   *Recommendation: (a); a second shell framework doubles the shell work.*
3. **Signing identities and the update feed.** Under whose name are the Apple
   Developer account and the Windows signing identity (the legal entity the CLA
   assigns to, or a maintainer for now), and where is the update feed (the
   public app repository's releases, or an official domain)? *Recommendation:
   the entity the CLA names, once it exists; until then unsigned beta builds
   for the team only; the feed on the official domain, so the repository can
   move without breaking installed apps.*
4. **App lock on desktop in the first release.** *Recommendation: not in the
   first release; the system's screen lock covers a desktop; it comes with the
   phone shells, where it matters more, and the desktop gets it from the same
   design.*
5. **Crash reports.** *Recommendation: local files only in the first release,
   with a "copy report" button; no sending anywhere until there is a privacy
   statement (5.15) that names it, and then only by the person's explicit
   choice.*

## 11. To verify in the spike

Facts this design relies on that could not be checked from documentation:

- WebKitGTK: the D1 editor checklist, and the version each supported
  distribution ships.
- WebAuthn in WebView2, WKWebView (associated domains?) and WebKitGTK (WebKit
  bug 205350 was open when checked).
- Whether Tauri kills a sidecar when the app exits (the design does not rely
  on it).
- Tauri custom schemes: streaming large bodies, cookies, `localStorage`, the
  origin the page gets (`http://<scheme>.localhost` on Windows).
- Downloads through Tauri on each webview; `<input type=file>` and HTML drag
  and drop with Tauri's file-drop handling off.
- That the initialization script runs before page scripts on every navigation.
- Whether each webview drops session cookies on exit.
- The updater plugin's Rust requirement (the docs said 1.94); the current
  Tauri and Electron versions to pin; installer sizes and memory of both.
- The keychain library per system, and Linux without a Secret Service.
- The git build to ship on Windows and macOS, its size, the oldest git the
  allow-list accepts.
- The engine on Windows and macOS: it cross-compiles, but CI tests only Linux
  and it has not been run on either.
