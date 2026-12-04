package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"petalbook.app/server/internal/cmdenv"
	"petalbook.app/server/internal/drafts"
	"petalbook.app/server/internal/localapi"
	"petalbook.app/server/internal/localstate"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/webdist"
	"petalbook.app/server/internal/webui"
)

type serveConfig struct {
	space, listen, name, stateDir, committer string
	commitIdle, commitMax                    time.Duration
	draftIdle, draftMax                      time.Duration
	// draftTick is how often due drafts are looked for (tests shorten it).
	draftTick time.Duration
	// inbox is the folder quick notes go to.
	inbox        string
	nameSet      bool
	allowOrigins []string
	logger       *slog.Logger
	// onReady is told the address once the engine is accepting requests.
	onReady func(addr net.Addr)
}

func newServe() *cobra.Command {
	var c serveConfig
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve one space over HTTP on this machine",
		Long: `Serve the space in --space DIR over the HTTP API, with the web app, on a
loopback address: nobody signs in, and nothing beyond this machine can reach it.

The space is a Git repository. A page written is committed a few seconds
later by a background committer (--commit-idle, --commit-max), and when the
engine stops. What is typed into the web app is kept as a draft beside the
space and written to the page's file once it is left alone (--draft-idle,
--draft-max); drafts not yet due when the engine stops wait for the next run.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c.nameSet = cmd.Flags().Changed("name")
			c.logger = slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runServe(ctx, c)
		},
	}
	f := cmd.Flags()
	f.StringVar(&c.space, "space", "", "directory of the space (created if missing)")
	f.StringVar(&c.listen, "listen", "127.0.0.1:8080", "loopback address to listen on")
	f.StringVar(&c.name, "name", space.DefaultName, "display name; used when the space is created, otherwise space.yml decides unless this is given")
	f.StringVar(&c.stateDir, "state-dir", "", "where the index and the engine's state are kept (default: <space>/.git/petalbook-state)")
	f.StringVar(&c.committer, "committer", space.DefaultCommitter, "Git committer and author of the commits, \"Name <email>\"")
	f.DurationVar(&c.commitIdle, "commit-idle", space.DefaultCommitIdle, "commit this long after the last file write")
	f.DurationVar(&c.commitMax, "commit-max", space.DefaultCommitMax, "commit at most this long after the first uncommitted write")
	f.DurationVar(&c.draftIdle, "draft-idle", drafts.DefaultIdle, "write a draft to its file after this long without changes")
	f.DurationVar(&c.draftMax, "draft-max", drafts.DefaultMax, "write a draft to its file at most this long after it was first stored")
	f.StringVar(&c.inbox, "inbox", localapi.DefaultInbox, "the folder quick notes go to")
	f.StringSliceVar(&c.allowOrigins, "allow-origin", nil, "an origin besides the engine's own that may call the API, e.g. http://localhost:5173 for a dev server that proxies here (repeatable, or comma-separated)")
	return cmd
}

// runServe runs until ctx is cancelled, then stops accepting requests, waits
// for those in flight, stops the handlers' background work (the drafts'
// sweeper among it), and closes the space, which commits what is pending: the
// order of the single-user server (cmd/petalbook's runServe).
func runServe(ctx context.Context, c serveConfig) error {
	log := c.logger
	if log == nil {
		log = slog.Default()
	}
	if c.space == "" {
		return errors.New("give the space's directory with --space")
	}
	origins, err := cmdenv.ParseOrigins(c.allowOrigins)
	if err != nil {
		return err
	}
	if c.inbox != "" {
		if err := space.ValidInbox(c.inbox); err != nil {
			return fmt.Errorf("--inbox: %s", err.Error())
		}
	}
	if c.draftIdle < 0 || c.draftMax < 0 || (c.draftIdle > 0 && c.draftMax > 0 && c.draftMax < c.draftIdle) {
		return errors.New("--draft-max must not be shorter than --draft-idle")
	}
	// Listen first: a bad address should fail before the (possibly long) index
	// build. The engine has no sign-in, so it never listens beyond this machine.
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	if !cmdenv.IsLoopback(ln.Addr().String()) {
		return fmt.Errorf("refusing to listen on %s: the engine has no sign-in and serves this machine only; listen on 127.0.0.1", ln.Addr())
	}

	sp, err := space.Open(space.Options{Root: c.space, Name: c.nameIfSet(), StateDir: c.stateDir, Committer: c.committer,
		CommitIdle: c.commitIdle, CommitMax: c.commitMax, Logger: log})
	if err != nil {
		return err
	}
	spClosed := false
	defer func() {
		if !spClosed {
			sp.Close()
		}
	}()
	// What is the person's own, not the space's, is kept in a file beside the
	// space's index. It is opened after the space and closed before it.
	state, err := localstate.Open(ctx, filepath.Join(sp.StateDir(), "local.db"))
	if err != nil {
		return err
	}
	stateClosed := false
	defer func() {
		if !stateClosed {
			state.Close()
		}
	}()
	created, err := state.Created(ctx, time.Now())
	if err != nil {
		return err
	}
	api, err := localapi.NewLocal(ctx, localapi.LocalOptions{Space: sp, State: state, Inbox: c.inbox, Version: version, AllowOrigins: origins, Logger: log, Created: created,
		DraftIdle: c.draftIdle, DraftMax: c.draftMax, DraftTick: c.draftTick})
	if err != nil {
		return err
	}
	webApp := webui.New(webdist.FS())
	if !webui.Built(webdist.FS()) {
		log.Warn("this binary has no web app built in; only the API is served")
	}
	srv := &http.Server{
		Handler:           localapi.WithWebApp(api, webApp, localapi.HandlesPath),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // a reindex of a large space is slow
		IdleTimeout:       2 * time.Minute,
	}
	browsers := "loopback addresses on the listen port"
	if len(origins) > 0 {
		browsers += ", plus " + strings.Join(origins, ", ")
	}
	log.Info("petalbook-engine serving", "version", version, "space", sp.Root(), "name", sp.Name(), "listen", ln.Addr().String(), "browser origins", browsers)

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
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	// The handlers' own background work, the drafts' sweeper with it, ends
	// before the state and the space it works on are closed; then the space
	// commits what is pending. Drafts not yet due stay in the state.
	api.Close()
	stateClosed = true
	if err := state.Close(); err != nil {
		log.Error("closing the engine's state", "error", err)
		if serveErr == nil {
			serveErr = err
		}
	}
	spClosed = true
	if err := sp.Close(); err != nil {
		log.Error("closing the space", "error", err)
		if serveErr == nil {
			serveErr = err
		}
	}
	return serveErr
}

// nameIfSet returns the name only when it was given, so a name already in
// space.yml is not overridden by the flag's default.
func (c serveConfig) nameIfSet() string {
	if c.nameSet {
		return c.name
	}
	return ""
}
