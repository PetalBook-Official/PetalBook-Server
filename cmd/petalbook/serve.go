package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"petalbook.app/core/client/cmdenv"
	"petalbook.app/core/client/datalock"
	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/client/webui"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/appui"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/backup"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/domains"
	"petalbook.app/server/internal/forge"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/hostname"
	"petalbook.app/server/internal/ipplaces"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/push"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tenanthosts"
	"petalbook.app/server/internal/todos"
	"petalbook.app/server/internal/tokens"
)

type serveConfig struct {
	// space selects single-user mode, data accounts mode; exactly one is set.
	space, data                       string
	listen, name, stateDir, committer string
	database                          string
	// profile is --profile: the site values to seed when the database is empty.
	profile   string
	publicURL string
	// upgradeCopy is --upgrade-copy, whether a copy of the database is kept before it is
	// upgraded; upgradeCopies is where (openStore).
	upgradeCopy   bool
	upgradeCopies string
	// schema is that of a later build (tests).
	schema *store.Schema
	// web is the web app to serve in place of the one built in (tests).
	web fs.FS
	// publishURL is --publish-url: the address that serves public pages alone.
	publishURL string
	// interfaceDir is --interface-dir, the folder of the interface updates for
	// the apps; interfaceKey and interfaceReserve are the public keys of the lists.
	interfaceDir, interfaceKey, interfaceReserve string
	// tenantHostBase is --tenant-host-base: {slug}.<base> serves each organisation.
	tenantHostBase string
	// appleApp and androidApps are --apple-app-id and --android-app.
	appleApp                                   string
	androidApps                                []string
	trustedProxies                             []string
	commitIdle, commitMax, draftIdle, draftMax time.Duration
	// maxSpaces is how many spaces one user may own (0: no limit); spaceIdle
	// and maxOpenSpaces decide when spaces that are not in use are closed.
	maxSpaces, maxOpenSpaces int
	// lockWait is how long to wait for another process that holds the data
	// directory (--lock-wait).
	lockWait time.Duration
	// openSpacesMB is the memory budget of the open spaces (MiB), maxRebuilds
	// how many big index syncs run at once.
	openSpacesMB, maxRebuilds int
	// maxSpacesSet is whether --max-spaces was given: then it is the site's
	// quota.spacesPerPerson, read only.
	maxSpacesSet bool
	// maxUpload is the largest file accepted as an upload, in bytes; inbox is
	// the folder quick notes go to in single-user mode.
	maxUpload int64
	// acceptCrashReports makes crashReports.accept on by default.
	acceptCrashReports bool
	// maxImport is the largest body of an import, in bytes.
	maxImport int64
	inbox     string
	// noMCP switches /mcp off in single-user mode (--mcp=false); mcpSet says
	// the flag was given.
	noMCP, mcpSet bool
	spaceIdle     time.Duration
	// pullInterval is how often a space that follows a remote is fetched (0:
	// never by itself), remoteHosts the hosts a remote may be on, remoteTimeout
	// how long one command that talks to a remote may take. remoteSet says one
	// of them was given. remoteUnsafe lets tests use local paths as remotes.
	pullInterval, remoteTimeout time.Duration
	remoteHosts                 []string
	remoteSet, remoteUnsafe     bool
	// hostsSet: --remote-host was given, which wins over the setting of the
	// administration page (milestone 3.1).
	hostsSet bool
	// draftTick is how often due drafts are looked for (tests shorten it).
	draftTick         time.Duration
	nameSet, insecure bool
	allowOrigins      []string
	logger            *slog.Logger
	// onReady is told the address once the server is accepting requests.
	onReady func(addr net.Addr)
	// oidcHTTPClient reaches the identity provider (tests).
	oidcHTTPClient *http.Client
	// githubAPI and githubWeb are the base URLs of GitHub (the defaults are
	// api.github.com and github.com; tests point them at a fake), githubHTTP
	// and reaches it through githubHTTP.
	githubAPI, githubWeb string
	githubHTTP           *http.Client
}

// passwordParams are the password hashing parameters; zero means the default.
// Tests lower them: argon2 at its real cost is slow under the race detector.
var passwordParams auth.PasswordParams

func newServe() *cobra.Command {
	var c serveConfig
	var mcpOn bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve spaces over HTTP",
		Long: `Serve pages over the HTTP API, in one of two modes. Give exactly one of
--space and --data.

--space DIR is single-user mode: the directory is one space, nobody signs in,
and the server listens on a loopback address only unless --insecure-no-auth
says that is acceptable.

--data DIR is accounts mode: people sign in with a password, a passkey or a
provider (OpenID Connect, SAML or GitHub) that the administrators set up on the
Security page, each has a personal space and may make more, and the server
may listen on any address. Spaces live in DIR/spaces/<id>, their indexes in
DIR/cache/<id>, and the state database (users, sessions, drafts) in
DIR/petalbook.db unless --database says otherwise. The first run prints a
set-up link in the log; open it to create the administrator. If nobody can
sign in, "petalbook user add", "petalbook user passwd" and "petalbook security
reset" work on the data directory directly.

Either way a space is a Git repository. Typing is kept as a draft in the state
database; a draft becomes the file after --draft-idle without changes (or
--draft-max after the first), and the file is committed a few seconds later by
a background committer, and when the server stops.

In accounts mode the owner of a space may make it follow a remote repository
(https with an access token, or ssh with a deploy key the server makes). Then
the remote branch is the truth: every change is committed and pushed before the
request is answered, and the server fetches the remote every --pull-interval and
moves the space forward to it. It never forces a push and never rewrites
anything on the remote; if the remote's history was rewritten the space pauses
until its owner accepts the new history. Remotes may only be on the hosts given
with --remote-host. Their credentials are stored encrypted with the key in
DATA/secret.key (made on first use) or in PETALBOOK_SECRET_KEY, and are passed to
git through its environment, never on a command line or in a log.

--database is a SQLite file path or a postgres:// URL; as it may contain a
password, prefer PETALBOOK_DATABASE and note that the URL is never logged.

A new version upgrades the state database of an earlier one before it serves:
wholly or not at all, whatever stops it. It first keeps a copy, for going back, in
DIR/before-upgrade (single-user mode: in the state directory), and does not start
when the disk has no room for that; --upgrade-copy=false makes none. A database of
a newer version is refused and left as it is.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c.nameSet = cmd.Flags().Changed("name")
			c.mcpSet = cmd.Flags().Changed("mcp")
			c.maxSpacesSet = cmd.Flags().Changed("max-spaces")
			c.noMCP = !mcpOn
			c.hostsSet = cmd.Flags().Changed("remote-host")
			c.remoteSet = cmd.Flags().Changed("pull-interval") || cmd.Flags().Changed("remote-host") || cmd.Flags().Changed("remote-timeout")
			c.logger = slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runServe(ctx, c)
		},
	}
	f := cmd.Flags()
	f.StringVar(&c.space, "space", "", "single-user mode: directory of the space (created if missing)")
	f.StringVar(&c.data, "data", "", "accounts mode: data directory (created if missing)")
	f.StringVar(&c.listen, "listen", "127.0.0.1:8080", "address to listen on")
	f.StringVar(&c.database, "database", "", "state database: a SQLite file path or a postgres:// URL (default: DATA/petalbook.db, or state.db in the state directory)")
	f.BoolVar(&c.upgradeCopy, "upgrade-copy", true, "keep a copy of the state database, for 7 days, before a new version upgrades it; without it, have a backup of your own")
	f.StringVar(&c.profile, "profile", "", "accounts mode: site defaults to seed on the first start, when the database is empty ("+strings.Join(settings.ProfileNames(), " or ")+"); later starts ignore the same profile and refuse a different one")
	f.StringVar(&c.publicURL, "public-url", "", "accounts mode: the address people use, e.g. https://notes.example.com (decides whether cookies are Secure, and is accepted as the server's own origin; required for providers)")
	f.StringVar(&c.publishURL, "publish-url", "", "accounts mode: serve public pages only on this host, e.g. https://pub.example.com (the app's host then sends /p/ there, and the app's cookies never go with a public page; needs --public-url)")
	f.StringVar(&c.tenantHostBase, "tenant-host-base", "", "accounts mode: serve every organisation also at {slug}.<this host>, e.g. notes.example.com (a wildcard DNS name and certificate the operator provides; needs --public-url); an organisation's administrators may add hosts of their own, which a reverse proxy asks GET /api/tls/allowed?domain= about")
	f.StringVar(&c.appleApp, "apple-app-id", "", "accounts mode: the PetalBook app for iPhone and iPad that belongs to this server, as TEAMID.bundle.id (without it that app cannot sign in with a provider or a passkey here; needs an https --public-url)")
	f.StringArrayVar(&c.androidApps, "android-app", nil, "accounts mode: the PetalBook app for Android that belongs to this server, as package:sha256[,sha256] with the fingerprints of its signing certificates (repeatable; without it that app cannot sign in with a provider or a passkey here; needs an https --public-url)")
	f.StringVar(&c.interfaceDir, "interface-dir", "", "accounts mode: the folder of the signed interface updates for the apps, <platform>.list and <platform>/<version>.zip as Core's scripts/interface makes them; served at /app/ui/ (without it no updates are offered; needs --interface-key)")
	f.StringVar(&c.interfaceKey, "interface-key", "", "accounts mode: the public key in use for the lists in --interface-dir, 64 hex digits (never the private key: the server does not need it)")
	f.StringVar(&c.interfaceReserve, "interface-reserve-key", "", "accounts mode: the public key in reserve for the lists in --interface-dir, 64 hex digits; once a list signed with it was offered, lists of --interface-key are refused")
	f.StringSliceVar(&c.trustedProxies, "trusted-proxy", nil, "address or CIDR of a reverse proxy whose X-Forwarded-For is believed when limiting sign-in attempts (repeatable, or comma-separated)")
	f.StringVar(&c.name, "name", space.DefaultName, "single-user mode: display name; used when the space is created, otherwise space.yml decides unless this is given")
	f.StringVar(&c.stateDir, "state-dir", "", "single-user mode: where the index and state database are kept (default: <space>/.git/petalbook-state)")
	f.StringVar(&c.committer, "committer", space.DefaultCommitter, "Git committer of automatic commits, \"Name <email>\" (the author is the space's owner in accounts mode)")
	f.DurationVar(&c.commitIdle, "commit-idle", space.DefaultCommitIdle, "commit this long after the last file write")
	f.DurationVar(&c.commitMax, "commit-max", space.DefaultCommitMax, "commit at most this long after the first uncommitted write")
	f.DurationVar(&c.draftIdle, "draft-idle", drafts.DefaultIdle, "write a draft to its file after this long without changes")
	f.DurationVar(&c.draftMax, "draft-max", drafts.DefaultMax, "write a draft to its file at most this long after it was first stored")
	f.DurationVar(&c.pullInterval, "pull-interval", spaces.DefaultPullInterval, "accounts mode: fetch the remote of every open space that follows one this often, jittered (0: never by itself; a space is also fetched when it is opened)")
	f.StringSliceVar(&c.remoteHosts, "remote-host", gitstore.DefaultHosts, "accounts mode: a host a space's remote repository may be on (repeatable, or comma-separated; * allows any host); giving it replaces the default list")
	f.DurationVar(&c.remoteTimeout, "remote-timeout", 60*time.Second, "accounts mode: how long one fetch or push may take before the remote counts as unreachable")
	f.StringVar(&c.githubAPI, "github-api-url", "", "accounts mode: the REST address of GitHub (default "+githubapp.DefaultAPI+"; for tests)")
	f.StringVar(&c.githubWeb, "github-url", "", "accounts mode: the web address of GitHub (default "+githubapp.DefaultWeb+"; for tests)")
	f.MarkHidden("github-api-url")
	f.MarkHidden("github-url")
	f.Int64Var(&c.maxUpload, "max-upload", api.DefaultMaxUpload, "largest file accepted as an upload, in bytes (0: the default, 10 MiB)")
	f.BoolVar(&c.acceptCrashReports, "accept-crash-reports", false, "accounts mode: take the crash reports people send from the apps and from a page's crash view (the site's crashReports.accept is on unless an administrator switches it off); behind a proxy it needs --trusted-proxy, or everybody shares the limits of one address")
	f.Int64Var(&c.maxImport, "max-import", api.DefaultMaxImport, "largest Markdown file or zip accepted as an import, in bytes (0: the default, 100 MiB)")
	f.BoolVar(&mcpOn, "mcp", true, "single-user mode: serve /mcp for MCP clients with an API token (false: it answers 404); in accounts mode an administrator decides, in the app")
	f.StringVar(&c.inbox, "inbox", store.DefaultInbox, "single-user mode: the folder quick notes go to")
	f.IntVar(&c.maxSpaces, "max-spaces", spaces.DefaultMaxSpaces, "accounts mode: how many spaces one user may own (0: no limit); when given, it is the site's quota.spacesPerPerson and cannot be changed in the app")
	f.DurationVar(&c.spaceIdle, "space-idle", spaces.DefaultIdleAfter, "accounts mode: close a space that has not been used for this long (it reopens on the next request)")
	f.IntVar(&c.maxOpenSpaces, "max-open-spaces", spaces.DefaultMaxOpen, "accounts mode: at most this many spaces open at once, whatever they cost; the least recently used are closed first")
	f.IntVar(&c.openSpacesMB, "open-spaces-memory", spaces.DefaultMemoryBudget>>20, "accounts mode: the memory (MiB, estimated) the open spaces may hold together; past it the least recently used idle ones are closed")
	f.DurationVar(&c.lockWait, "lock-wait", 60*time.Second, "how long to wait for another process that is using the data directory (or the space) to stop, before giving up")
	f.IntVar(&c.maxRebuilds, "max-rebuilds", index.DefaultBigSyncs, "at most this many index rebuilds (and syncs that read over 1000 files) run at once; others wait their turn")
	f.BoolVar(&c.insecure, "insecure-no-auth", false, "single-user mode: allow a non-loopback --listen address (anyone who can reach it can read and edit everything). The checks against requests from other web sites stay on, and without loopback-only mode there is no implicit own origin: a browser needs --allow-origin for the address it uses")
	f.StringSliceVar(&c.allowOrigins, "allow-origin", nil, "an origin besides the server's own that may call the API, e.g. http://localhost:5173 for a dev server that proxies here (repeatable, or comma-separated)")
	return cmd
}

// checkListen refuses to expose an unauthenticated server beyond this machine.
func checkListen(addr net.Addr, insecure bool) error {
	if cmdenv.IsLoopback(addr.String()) {
		return nil
	}
	if !insecure {
		return fmt.Errorf("refusing to listen on %s without authentication: listen on 127.0.0.1, or pass --insecure-no-auth (PETALBOOK_INSECURE_NO_AUTH=true) to accept that anyone who can reach it can read and edit everything", addr)
	}
	return nil
}

// checked is the configuration after validation.
type checked struct {
	origins   []string
	publicURL string // normalised, no trailing slash; "" if none
	// publishURL is the address of --publish-url, normalised; "" if none.
	publishURL string
	// tenantHostBase is --tenant-host-base, normalised (host[:port]); "" if none.
	tenantHostBase string
	apps           apphost.Apps
	interfaceKeys  appui.Keys
	proxies        []netip.Prefix
	accounts       bool
}

// check validates the configuration without touching the disk or the network,
// so a mistake fails before anything is created.
func (c serveConfig) check() (*checked, error) {
	var out checked
	if (c.space == "") == (c.data == "") {
		return nil, errors.New("give exactly one of --space (single-user mode) and --data (accounts mode)")
	}
	out.accounts = c.data != ""
	if c.profile != "" {
		if !out.accounts {
			return nil, errors.New("--profile is for accounts mode (--data)")
		}
		if _, ok := settings.ProfileValues(c.profile); !ok {
			return nil, fmt.Errorf("--profile: unknown profile %q (one of %s)", c.profile, strings.Join(settings.ProfileNames(), ", "))
		}
	}
	if strings.ContainsAny(c.data, "?#") {
		return nil, errors.New("--data: '?' and '#' in the path are not supported")
	}
	var err error
	if out.origins, err = cmdenv.ParseOrigins(c.allowOrigins); err != nil {
		return nil, err
	}
	if c.lockWait < 0 {
		return nil, errors.New("--lock-wait must not be negative")
	}
	if c.maxSpaces < 0 || c.maxOpenSpaces < 0 || c.spaceIdle < 0 || c.openSpacesMB < 0 || c.maxRebuilds < 0 {
		return nil, errors.New("--max-spaces, --max-open-spaces, --space-idle, --open-spaces-memory and --max-rebuilds must not be negative")
	}
	// An upload is held in memory while it is stored, so the limit has a limit.
	// An import is read into memory too.
	if c.maxImport < 0 || c.maxImport > 512<<20 {
		return nil, errors.New("--max-import must be between 0 and 536870912 (512 MiB)")
	}
	if c.maxUpload < 0 || c.maxUpload > 256<<20 {
		return nil, errors.New("--max-upload must be between 0 and 268435456 (256 MiB)")
	}
	if c.inbox != "" {
		if _, err := spaces.ValidInbox(c.inbox); err != nil {
			return nil, fmt.Errorf("--inbox: %s", strings.TrimPrefix(err.Error(), spaces.ErrInvalid.Error()+": "))
		}
	}
	if c.pullInterval < 0 || c.remoteTimeout < 0 {
		return nil, errors.New("--pull-interval and --remote-timeout must not be negative")
	}
	for _, h := range c.remoteHosts {
		if h = strings.TrimSpace(h); h == "" || strings.ContainsAny(h, "/@ \t") || strings.Contains(h, "://") {
			return nil, fmt.Errorf("--remote-host %q must be a host name such as github.com, or *", h)
		}
	}
	if c.draftIdle < 0 || c.draftMax < 0 || (c.draftIdle > 0 && c.draftMax > 0 && c.draftMax < c.draftIdle) {
		return nil, errors.New("--draft-max must not be shorter than --draft-idle")
	}
	if out.accounts {
		if c.insecure {
			return nil, errors.New("--insecure-no-auth is for single-user mode (--space); accounts mode has sign-in")
		}
		if c.stateDir != "" || c.nameSet {
			return nil, errors.New("--state-dir and --name are for single-user mode (--space); in accounts mode the data directory holds everything")
		}
		if c.mcpSet {
			return nil, errors.New("--mcp is for single-user mode (--space); in accounts mode an administrator switches MCP in the app")
		}
	} else {
		if c.remoteSet {
			return nil, errors.New("--pull-interval, --remote-host and --remote-timeout are for accounts mode (--data): a single-user space stays local")
		}
		if c.githubAPI != "" || c.githubWeb != "" {
			return nil, errors.New("--github-api-url and --github-url are for accounts mode (--data)")
		}
		if c.publicURL != "" || len(c.trustedProxies) > 0 || c.publishURL != "" || c.tenantHostBase != "" {
			return nil, errors.New("--public-url, --publish-url, --tenant-host-base and --trusted-proxy are for accounts mode (--data)")
		}
		if c.interfaceDir != "" || c.interfaceKey != "" || c.interfaceReserve != "" {
			return nil, errors.New("--interface-dir, --interface-key and --interface-reserve-key are for accounts mode (--data)")
		}
		if c.appleApp != "" || len(c.androidApps) > 0 {
			return nil, errors.New("--apple-app-id and --android-app are for accounts mode (--data)")
		}
		return &out, nil
	}
	if (c.interfaceDir == "") != (c.interfaceKey == "") || c.interfaceDir == "" && c.interfaceReserve != "" {
		return nil, errors.New("--interface-dir and --interface-key go together; --interface-reserve-key needs both")
	}
	if c.interfaceDir != "" {
		if out.interfaceKeys, err = appui.ParseKeys(c.interfaceKey, c.interfaceReserve); err != nil {
			return nil, fmt.Errorf("--interface-key and --interface-reserve-key: %w", err)
		}
	}
	if c.publicURL != "" {
		if out.publicURL, err = parsePublicURL(c.publicURL); err != nil {
			return nil, err
		}
	}
	if out.apps, err = apphost.Parse(c.appleApp, c.androidApps); err != nil {
		return nil, err
	}
	if (c.appleApp != "" || len(c.androidApps) > 0) && !strings.HasPrefix(out.publicURL, "https://") {
		return nil, errors.New("--apple-app-id and --android-app need an https --public-url: phones tie an app to no other")
	}
	if c.publishURL != "" {
		if out.publishURL, err = parsePublicURL(c.publishURL); err != nil {
			return nil, fmt.Errorf("--publish-url: %w", err)
		}
		if out.publicURL == "" {
			return nil, errors.New("--publish-url needs --public-url")
		}
		if out.publishURL == out.publicURL {
			return nil, errors.New("--publish-url must be another host than --public-url: on the same one the app's cookies would be sent with public pages")
		}
	}
	if c.tenantHostBase != "" {
		if out.publicURL == "" {
			return nil, errors.New("--tenant-host-base needs --public-url")
		}
		if out.tenantHostBase, err = parseHostBase(c.tenantHostBase); err != nil {
			return nil, err
		}
		pu, _ := url.Parse(out.publicURL)
		if out.tenantHostBase == hostname.Norm(pu.Host) {
			return nil, errors.New("--tenant-host-base must be another host than --public-url: the organisations are served at {slug}.<base>")
		}
		if out.publishURL != "" {
			if pb, _ := url.Parse(out.publishURL); pb != nil && strings.HasSuffix(hostname.Norm(pb.Host), "."+out.tenantHostBase) {
				return nil, errors.New("--publish-url must not be under --tenant-host-base: {slug}.<base> is the organisations'")
			}
		}
		if strings.HasSuffix(hostname.Norm(pu.Host), "."+out.tenantHostBase) {
			return nil, errors.New("--public-url must not be under --tenant-host-base: {slug}.<base> is the organisations'")
		}
	}
	if out.proxies, err = auth.ParseTrustedProxies(c.trustedProxies); err != nil {
		return nil, fmt.Errorf("--trusted-proxy: %w", err)
	}
	return &out, nil
}

// parseHostBase accepts host[:port] (a name, not an address with a scheme or a
// path) and returns it normalised.
func parseHostBase(raw string) (string, error) {
	h := hostname.Norm(raw)
	if h == "" || strings.ContainsAny(h, "/\\@?# ") || strings.Contains(h, "://") || strings.HasPrefix(h, ".") || strings.HasPrefix(h, "*") {
		return "", fmt.Errorf("--tenant-host-base %q must be a host name such as notes.example.com (no scheme, no path)", raw)
	}
	name := hostname.NoPort(h)
	if _, ok := domains.Key(name); !ok && name != "localhost" && !strings.HasSuffix(name, ".localhost") {
		return "", fmt.Errorf("--tenant-host-base %q must be a host name such as notes.example.com", raw)
	}
	return h, nil
}

// parsePublicURL accepts scheme://host[:port] and returns it without a trailing slash.
func parsePublicURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("--public-url %q must look like https://notes.example.com (scheme, host and port only)", raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// hasPublicHost says the public URL is one of another host than this machine:
// only such a server fetches the address database by itself, so that a server
// started for tests or development reaches nothing.
func hasPublicHost(publicURL string) bool {
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return !ip.Unmap().IsLoopback() && !ip.IsUnspecified()
	}
	return host != "localhost" && !strings.HasSuffix(host, ".localhost")
}

// openStore opens the state database for a server, which holds the lock of its
// directory: this is where a database of an earlier version is upgraded. copies is where
// a copy of it as it was is kept.
func (c *serveConfig) openStore(ctx context.Context, target, copies string) (*store.Store, error) {
	c.upgradeCopies = copies
	o := store.UpgradeOptions{Free: api.DiskFree, Logger: c.logger}
	if c.upgradeCopy {
		o.CopyDir = copies
	}
	schema := c.schema
	if schema == nil {
		schema = store.ThisSchema()
	}
	return schema.Open(ctx, target, &o)
}

// removeOldCopies removes the copies of the database from before an upgrade when their
// time is over, now and every day.
func (c *serveConfig) removeOldCopies(ctx context.Context) {
	for {
		if err := store.RemoveOldCopies(c.upgradeCopies, time.Now()); err != nil && c.logger != nil {
			c.logger.Warn("an old copy of the database from before an upgrade could not be removed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

// runServe runs until ctx is cancelled, then stops accepting requests, waits
// for those in flight, stops the draft sweeper, and flushes the committers so
// nothing is left uncommitted. Drafts that are not yet applied stay in the
// database.
func runServe(ctx context.Context, c serveConfig) error {
	log := c.logger
	if log == nil {
		log = slog.Default()
	}
	cfg, err := c.check()
	if err != nil {
		return err
	}
	ratelimit.ForgetIdle()
	if c.maxRebuilds > 0 {
		index.SetBigSyncLimit(c.maxRebuilds)
	}
	// One process per directory, taken before anything is opened: the space
	// locks are in-process only, and two processes running git on the same
	// repositories can corrupt them. Even with PostgreSQL as the state
	// database the spaces are in the data directory, so the lock is still per
	// directory. A restart's new process waits here for the old one to stop.
	var releaseLock func() error
	if cfg.accounts {
		if err := os.MkdirAll(c.data, 0o755); err != nil {
			return err
		}
		if releaseLock, err = datalock.Acquire(ctx, c.data, c.lockWait, log); err != nil {
			return err
		}
		// A restore that did not finish (its database is not loaded, or not whole).
		if _, err := os.Stat(filepath.Join(c.data, backup.RestoringMarker)); err == nil {
			releaseLock()
			releaseLock = nil
			return fmt.Errorf("%s holds a restore that did not finish (the file %s is there): restore again into a new directory and an empty database", c.data, backup.RestoringMarker)
		}
	} else {
		dir, err := datalock.SpaceDir(c.space)
		if err != nil {
			return err
		}
		if dir != "" {
			if releaseLock, err = datalock.Acquire(ctx, dir, c.lockWait, log); err != nil {
				return err
			}
		}
	}
	// Released last: after the spaces are closed and the database too.
	defer func() {
		if releaseLock != nil {
			releaseLock()
		}
	}()
	// Listen next: a bad address or a refused exposure should fail before
	// the (possibly long) index build.
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	loopback := cmdenv.IsLoopback(ln.Addr().String())
	if cfg.accounts {
		if !loopback && cfg.publicURL == "" && len(cfg.origins) == 0 {
			log.Warn("no --public-url or --allow-origin is set: a browser cannot use this server, because nothing is accepted as its own origin")
		}
		if !loopback && (cfg.publicURL == "" || strings.HasPrefix(cfg.publicURL, "http://")) {
			log.Warn("sessions are not protected by https: put the server behind a TLS proxy and set --public-url to its https address")
		}
	} else {
		if err := checkListen(ln.Addr(), c.insecure); err != nil {
			return err
		}
		if !loopback {
			log.Warn("listening on a non-loopback address without authentication", "addr", ln.Addr().String())
			if w := noOriginWarning(cfg.origins); w != "" {
				log.Warn(w)
			}
		}
	}

	// The state database and the spaces. Each of these, once opened, is
	// closed on every path out of here.
	var (
		st         *store.Store
		mgr        *spaces.Manager
		sp         *space.Space
		svc        *auth.Service
		ghs        *github.Service
		ghm        *github.Manager
		fgs        *forge.Manager
		conns      *connections.Registry
		linkTokens *connections.Tokens
		dom        *domains.Service
		hosts      *tenanthosts.Service
		spClosed   bool
	)
	defer func() {
		if sp != nil && !spClosed {
			sp.Close()
		}
		if mgr != nil && cfg.accounts {
			mgr.Close() // idempotent: the normal path has closed it already
		}
		if st != nil {
			st.Close()
		}
	}()
	if cfg.accounts {
		if err := os.MkdirAll(c.data, 0o755); err != nil {
			return err
		}
		target := c.database
		if target == "" {
			target = filepath.Join(c.data, "petalbook.db")
		}
		if st, err = c.openStore(ctx, target, filepath.Join(c.data, backup.UpgradeCopies)); err != nil {
			return err
		}
		// Before anything writes a site value: the database must still be empty.
		if seeded, err := settings.Of(st).SeedProfile(ctx, c.profile); err != nil {
			return err
		} else if seeded && c.profile != "" {
			log.Info("first start: seeded the site settings of a profile", "profile", c.profile)
		} else if c.profile != "" {
			log.Info("the database is already set up: --profile is ignored", "profile", c.profile)
		}
		box := secret.NewBox(c.data)
		ghc, err := githubapp.New(githubapp.Config{API: c.githubAPI, Web: c.githubWeb, HTTP: c.githubHTTP})
		if err != nil {
			return err
		}
		// One token service for every provider that holds people's tokens: the GitHub
		// App and the GitLab and Gitea hosts below renew through its one loop.
		conns = connections.NewRegistry(connections.NewGit())
		linkTokens = connections.NewTokens(connections.TokenOptions{Store: st, Secrets: box, Registry: conns, Logger: log})
		if ghs, err = github.New(github.Options{Store: st, Secrets: box, Client: ghc, PublicURL: cfg.publicURL, Logger: log, Tokens: linkTokens}); err != nil {
			return err
		}
		conns.Add(ghs)
		// The GitHub providers the administrators added (a GitHub Enterprise Server,
		// a second App); their addresses are never private ones without --remote-unsafe.
		if ghm, err = github.NewManager(ctx, github.ManagerOptions{Store: st, Secrets: box, Registry: conns, First: ghs, Tokens: linkTokens,
			PublicURL: cfg.publicURL, Logger: log, Unsafe: c.remoteUnsafe}); err != nil {
			return err
		}
		// The GitLab and Gitea hosts the administrators set up; --remote-unsafe also lets one be plain http.
		if fgs, err = forge.NewManager(ctx, forge.Options{Store: st, Secrets: box, Registry: conns, PublicURL: cfg.publicURL, Logger: log, Unsafe: c.remoteUnsafe, Tokens: linkTokens}); err != nil {
			return err
		}
		// The tenants' verified email domains, in memory: sign-in and registration ask them.
		dom = domains.New(domains.Options{Store: st, SiteHost: api.SiteHostOf(cfg.publicURL), Logger: log})
		// Where each organisation is served (5.14): the one place an organisation's address is made.
		hosts = tenanthosts.New(tenanthosts.Options{Store: st, Domains: dom, AppURL: cfg.publicURL, PublishURL: cfg.publishURL, Base: cfg.tenantHostBase, Logger: log})
		if err := hosts.Load(ctx); err != nil {
			return err
		}
		if mgr, err = spaces.NewAccounts(spaces.Options{Store: st, DataDir: c.data, Serve: true, Committer: c.committer,
			CommitIdle: c.commitIdle, CommitMax: c.commitMax, Logger: log,
			MaxSpaces: c.maxSpaces, IdleAfter: c.spaceIdle, MaxOpen: c.maxOpenSpaces, MemoryBudget: int64(c.openSpacesMB) << 20,
			PullInterval: c.pullInterval, NetTimeout: c.remoteTimeout, Secrets: box, Connections: conns,
			RemotePolicy: gitstore.Policy{Hosts: c.remoteHosts, AllowUnsafe: c.remoteUnsafe}, HostsFromFlag: c.hostsSet,
			PushURL: cfg.publicURL, PushURLFor: hosts.URLForSpace, AppPush: func(ctx context.Context, provider string) bool {
				if p, ok := conns.Get(provider); ok {
					if svc, ok := p.(*github.Service); ok {
						return svc.PushOn(ctx)
					}
				}
				return false
			}}); err != nil {
			return err
		}
		fgs.SetHostAllowed(mgr.HostAllowed)
		ghm.SetHostAllowed(mgr.HostAllowed)
		conns.OnChange(func(_, userID string) { mgr.ConnectionFixed(userID) })
		if svc, err = auth.New(ctx, auth.Config{Store: st, Spaces: mgr, PublicURL: cfg.publicURL, PasskeyOrigins: cfg.apps.PasskeyOrigins(), AppleAppID: cfg.apps.AppleAppID(), URLFor: hosts.URLFor, ServesHost: hosts.Serves, TrustedProxies: cfg.proxies,
			HTTPClient: c.oidcHTTPClient, RemoteUnsafe: c.remoteUnsafe, Password: passwordParams, Logger: log, OrgDomains: dom.OfTenant, ManagedDomain: dom.Managed,
			RouteDomain: dom.Route, RoutedProviders: dom.RoutedProviders, JoinDomain: dom.Join, JoiningTenants: dom.JoiningTenants}); err != nil {
			return err
		}
	} else {
		if sp, err = space.Open(space.Options{
			Root: c.space, Name: c.nameIfSet(), StateDir: c.stateDir, Committer: c.committer,
			CommitIdle: c.commitIdle, CommitMax: c.commitMax, Logger: log,
			// The server holds the space's lock: the locks Git left in a crash
			// are stale, unless the person's own git is at work in the folder.
			ClearStaleGitLocksIfNoGit: releaseLock != nil,
		}); err != nil {
			return err
		}
		if releaseLock == nil {
			// A new space: opening made its repository, which is what is
			// locked. Two servers starting on one new folder at the same
			// moment is the one case this cannot rule out.
			if releaseLock, err = datalock.Acquire(ctx, filepath.Join(sp.Root(), ".git"), c.lockWait, log); err != nil {
				return err
			}
		}
		target := c.database
		if target == "" {
			target = filepath.Join(sp.StateDir(), "state.db")
		}
		if st, err = c.openStore(ctx, target, filepath.Join(sp.StateDir(), backup.UpgradeCopies)); err != nil {
			return err
		}
		if mgr, err = spaces.NewSingle(ctx, st, sp, log); err != nil {
			return err
		}
		if c.inbox != "" {
			if err := mgr.SetSingleInbox(c.inbox); err != nil {
				return err
			}
		}
	}
	if w := st.LocaleWarning(); w != "" {
		log.Warn(w)
	}
	drf, err := drafts.New(ctx, st, mgr, drafts.Config{Idle: c.draftIdle, Max: c.draftMax, Tick: c.draftTick}, log)
	if err != nil {
		return err
	}

	tokenSvc := api.NewTokens(tokens.Config{Store: st, Logger: log}, svc)
	// The authorization server for MCP clients needs accounts and the address
	// people use: it is the issuer of its tokens.
	var oauthSvc *oauth.Service
	if cfg.accounts && cfg.publicURL != "" {
		if oauthSvc, err = oauth.New(ctx, oauth.Config{Store: st, Secrets: mgr.Secrets(), Users: svc, Gates: svc, Apps: svc, Machine: tokenSvc, Issuer: cfg.publicURL,
			ClientIP: svc.ClientAddr, Logger: log}); err != nil {
			return fmt.Errorf("the authorization server: %w", err)
		}
	}
	var todoSched *todos.Scheduler
	if cfg.accounts && svc != nil {
		todoSched = todos.New(todos.Config{Store: st, Spaces: mgr, Mail: todos.FromAuth(svc), Critical: mgr.Critical, Log: log})
		mgr.SetTodosWake(func() { todoSched.Wake(time.Time{}) })
	}
	// Notices to closed apps and browsers.
	var pusher *push.Service
	if cfg.accounts && svc != nil {
		subject := "mailto:admin@localhost"
		if strings.HasPrefix(cfg.publicURL, "https://") {
			subject = cfg.publicURL
		}
		pusher = push.New(push.Config{Store: st, Box: mgr.Secrets(), People: svc, Spaces: mgr, Subject: subject, Log: log})
	}
	// The places of addresses: a database in the data directory, fetched in the
	// background. Without it the server serves, only without places.
	var places *ipplaces.Service
	if cfg.accounts {
		dir := filepath.Join(c.data, "ip-places")
		if places, err = ipplaces.New(ipplaces.Options{Dir: dir, Settings: settings.Of(st), Secrets: secrets.Of(st, mgr.Secrets()), Query: st.Q(),
			Automatic: hasPublicHost(cfg.publicURL), Unsafe: c.remoteUnsafe, Free: func() (uint64, bool) { return api.DiskFree(dir) }, Logger: log}); err != nil {
			log.Warn("no places of addresses: their database cannot be kept", "error", err)
			places = nil
		}
	}
	handler := api.New(api.Options{Places: places, RemoteUnsafe: c.remoteUnsafe, Todos: todoSched, Push: pusher, Store: st, Spaces: mgr, Drafts: drf, Auth: svc, Tokens: tokenSvc, OAuth: oauthSvc, Connections: conns, PublicURL: cfg.publicURL, Apps: cfg.apps, PublishURL: cfg.publishURL, Hosts: hosts, MaxSpaces: c.maxSpacesFlag(), NoMCP: c.noMCP, Version: version, BuildTime: buildTime, MaxUpload: c.maxUpload, MaxImport: c.maxImport, AcceptCrashReports: c.acceptCrashReports,
		RestrictHost: loopback, AllowOrigins: cfg.origins, Logger: log, Domains: dom, Avatars: avatar.NewFetcher(c.remoteUnsafe)})
	var webOpts []webui.Option
	if svc != nil {
		// The page's policy lets the widget of every captcha provider in force load (the site's and the organisations').
		webOpts = append(webOpts, webui.WithCaptcha(func(r *http.Request) []string { return svc.CaptchaProviders(r.Context()) }))
		// What the sign-in page needs is in the page: there in the first frame of a first visit.
		webOpts = append(webOpts, webui.WithPublicData(handler.PageData))
	}
	web := c.web
	if web == nil {
		web = webFS(log)
	}
	webApp := webui.New(web, webOpts...)
	// Before the server answers: the files fit the list, or nothing is offered.
	interfaces := appui.New(appui.Options{Dir: c.interfaceDir, Keys: cfg.interfaceKeys, Store: st, ClientAddr: handler.ClientAddr, Log: log})
	interfaces.Check(ctx)
	// Requests still running when the shutdown's grace ends are cancelled,
	// and the git commands they run (a clone, a push) with them. The cause tells them from those the client
	// gave up (the log's lines).
	reqCtx, cancelRequests := context.WithCancelCause(context.Background())
	defer cancelRequests(http.ErrServerClosed)
	srv := &http.Server{
		BaseContext: func(net.Listener) context.Context { return reqCtx },
		// /api/, /mcp and the endpoints of the authorization server are the API's.
		Handler:           withPublicPages(handler, localapi.WithWebApp(interfaces, localapi.WithWebApp(handler, webApp, api.HandlesPath), appui.Handles)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // a reindex of a large space is slow
		IdleTimeout:       2 * time.Minute,
	}
	// The live streams of the drop area end as the shutdown begins: they are requests that never end by themselves.
	srv.RegisterOnShutdown(handler.CloseStreams)
	if cfg.accounts {
		log.Info("petalbook serving accounts", "version", version, "data", c.data, "listen", ln.Addr().String(), "database", string(st.Dialect()),
			"sign-in", signInMethods(cfg), "browser origins", browserOrigins(loopback, append(append([]string(nil), cfg.origins...), originOf(cfg.publicURL)...)))
		if tok := svc.SetupToken(); tok != "" {
			base := cfg.publicURL
			if base == "" {
				base = "http://" + ln.Addr().String()
			}
			log.Info("no account exists yet: open this link to create the administrator", "link", base+"/setup#"+tok)
		}
	} else {
		log.Info("petalbook serving", "version", version, "space", sp.Root(), "name", sp.Name(), "listen", ln.Addr().String(),
			"browser origins", browserOrigins(loopback, cfg.origins))
	}

	// Once, with the mail settings in force and before the queue is delivered: the notices
	// that were waiting when the server last stopped. (Only here: the user command makes a service of
	// its own with mail off and must not touch them.)
	if svc != nil {
		if err := svc.RestoreMail(ctx); err != nil {
			return err
		}
	}
	// A restored site that no administrator has let go (petalbook backup release).
	hold, held := st.Held()
	if held {
		log.Warn("this is a restored site: mail that waited, reminders, publishing, moves and syncs wait; see what waits with 'petalbook backup held' and let it go with 'petalbook backup release'",
			"backup", hold.Backup.Format(time.RFC3339), "restored", hold.Since.Format(time.RFC3339))
	}
	// Background work stops with this context, before the spaces are closed.
	bg, stopBg := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	run := func(f func(context.Context)) {
		wg.Add(1)
		go func() { defer wg.Done(); f(bg) }()
	}
	// What the server does outward by itself, once nothing is held.
	runReleased := func(f func(context.Context)) {
		run(func(ctx context.Context) {
			if st.WaitReleased(ctx) {
				f(ctx)
			}
		})
	}
	if held {
		run(st.WatchHold)
		runReleased(func(ctx context.Context) {
			log.Info("the restored site was let go")
			if svc == nil {
				return
			}
			if err := svc.ReleaseMail(ctx, hold.Since); err != nil {
				log.Error("could not queue the notices that waited in the backup", "error", err)
			}
		})
	}
	runReleased(drf.Run) // the drafts of a backup are all due: they would be saved, and pushed, over what came after them
	run(tokenSvc.Run)
	run(c.removeOldCopies)
	if oauthSvc != nil {
		run(oauthSvc.Run)
	}
	if cfg.accounts {
		run(mgr.Run)
		run(mgr.RunPull)
		runReleased(mgr.RunGuests)  // as the drafts
		runReleased(linkTokens.Run) // a renewal ends the tokens another server on the same data holds
		runReleased(dom.Run)        // until the names point at this machine again, a check would find them lost
		if places != nil {
			run(places.Run)
		}
		runReleased(hosts.Run)
		run(interfaces.Run)
		run(fgs.RunReload)
		run(ghm.RunReload)
		if mgr.PushEnabled() {
			runReleased(func(ctx context.Context) { ghm.RunEvents(ctx, 0) })
		}
	}
	if svc != nil {
		run(svc.Run)
		run(svc.WarmProviders)
		if todoSched != nil {
			runReleased(todoSched.Run)
		}
		runReleased(handler.RunStorageDue)
		if pusher != nil {
			runReleased(pusher.Run)
		}
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	if c.onReady != nil {
		c.onReady(ln.Addr())
	}

	var serveErr error
	select {
	case <-ctx.Done():
		log.Info("shutting down")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		serveErr = srv.Shutdown(shutCtx)
		cancel()
		cancelRequests(http.ErrServerClosed)
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	stopBg()
	wg.Wait()
	// The API's own background work (bulk jobs) ends before what it works on is
	// closed: a job cut off here reads as interrupted.
	handler.Close()
	places.Close()
	// Requests are done; commit what is pending before exiting.
	closeErr := func(what string, err error) {
		if err != nil {
			log.Error("closing "+what, "error", err)
			if serveErr == nil {
				serveErr = err
			}
		}
	}
	if mgr != nil && cfg.accounts {
		closeErr("the spaces", mgr.Close())
	}
	if sp != nil {
		spClosed = true
		closeErr("the space", sp.Close())
	}
	return serveErr
}

func signInMethods(cfg *checked) string {
	return "password, passkeys, providers of the state database"
}

func originOf(u string) []string {
	if o := api.OriginOf(u); o != "" {
		return []string{o}
	}
	return nil
}

// maxSpacesFlag is --max-spaces when it was given, else nil.
func (c serveConfig) maxSpacesFlag() *int {
	if !c.maxSpacesSet {
		return nil
	}
	n := c.maxSpaces
	return &n
}

// nameIfSet returns the name only when the user gave one, so a name already
// in space.yml is not overridden by the flag's default.
func (c serveConfig) nameIfSet() string {
	if c.nameSet {
		return c.name
	}
	return ""
}

// browserOrigins describes, for the start-up line, which browser origins the
// server will accept.
func browserOrigins(loopback bool, allowed []string) string {
	own := "loopback addresses on the listen port"
	if !loopback {
		own = "none implicit (--insecure-no-auth)"
	}
	if len(allowed) == 0 {
		return own
	}
	return own + ", plus " + strings.Join(allowed, ", ")
}

// noOriginWarning is the start-up warning for --insecure-no-auth without any
// --allow-origin, which leaves browsers locked out; "" when there is nothing to warn about.
func noOriginWarning(allowed []string) string {
	if len(allowed) > 0 {
		return ""
	}
	return "no --allow-origin is set: a browser cannot use this server, because with --insecure-no-auth there is no implicit own origin; add --allow-origin http://<address you open in the browser>"
}

// withPublicPages sends the requests for public pages (on the host of
// --publish-url, or under /p/) to the API's handler, which answers them without
// a session: the web app does not.
func withPublicPages(h *api.Handler, rest http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The host of a disabled organisation answers a 404 page, for the web app's files as well.
		if h.HostRefused(w, r) {
			return
		}
		if h.ServesPublic(r) {
			h.ServeHTTP(w, r)
			return
		}
		// The address of a link to a page: the web app, with headers of its own.
		if h.LinkPage(w, r) {
			return
		}
		rest.ServeHTTP(w, r)
	})
}
