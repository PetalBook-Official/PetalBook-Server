package pubsite

// Publishing to GitHub Pages (5.11, part B; Core's docs/api.md, "Public pages",
// "GitHub Pages"): the pages the database says are public are rendered to a
// static site (Core's engine/publish) and pushed to a branch of the target
// repository through the Git Data API (Core's client/ghpages), as one commit on
// top of the branch. Pushes are debounced (a quiet time after the last commit),
// one at a time per space, retried with backoff, and what they say is kept in
// the pages_push row: the last push, the last error and when it began, where the
// files are now. A revocation (a page turned off, a takedown, the target turned
// off or changed) removes the files at the next push; the takedown and the
// target's own changes ask for it at once.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"petalbook.app/core/client/ghpages"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/store"
)

const (
	defaultPagesDelay = time.Minute
	// pagesFailAfter is how long pushes must have failed before the owners are told.
	pagesFailAfter = 24 * time.Hour
	// pagesMaxWait caps how long a stream of saves can keep a push waiting: this many times the quiet time.
	pagesMaxWait = 10
)

// PagesBackend is what pushing to GitHub Pages needs of GitHub: the address of
// the API and the credential of a person for a repository (internal/github.Service).
type PagesBackend interface {
	APIBase() string
	// PagesToken is the token for owner/name, as via ("app" or "user") reaches
	// it for userID, who must still manage the space. Every error is a *gitstore.CredentialError.
	PagesToken(ctx context.Context, spaceID, userID, owner, name, via string) (string, error)
}

// ErrNoTarget: the space has no GitHub Pages target on.
var ErrNoTarget = errors.New("the space has no GitHub Pages target")

// TargetError says why a target cannot be pushed to (409 target_unreachable).
type TargetError struct {
	// Reason is not_found, no_push, empty, unauthorized, unavailable,
	// not_connected, no_installation or access_lost.
	Reason string
	Msg    string
}

func (e *TargetError) Error() string { return e.Msg }

// pushCtl is the timers and flags of one space's pushes.
type pushCtl struct {
	timer   *time.Timer // the quiet time
	since   time.Time   // when the quiet time began
	retry   *time.Timer
	running bool
	again   bool
}

func (s *Service) pagesDelay() time.Duration {
	if s.opt.PagesDelay == 0 {
		return defaultPagesDelay
	}
	return s.opt.PagesDelay
}

func (s *Service) pagesCtl(id string) *pushCtl {
	c := s.ctl[id]
	if c == nil {
		c = &pushCtl{}
		s.ctl[id] = c
	}
	return c
}

// pagesBusyLocked says whether a push is running (one that waits for its quiet
// time, or for a retry, is not busy).
func (s *Service) pagesBusyLocked() bool {
	for _, c := range s.ctl {
		if c.running {
			return true
		}
	}
	return false
}

// pagesKnown says whether the space has a GitHub Pages target, or files to take away.
func (s *Service) pagesKnown(ctx context.Context, id string) bool {
	s.load(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gh[id]
}

func (s *Service) setGH(id string, on bool) {
	s.mu.Lock()
	if s.gh == nil {
		s.gh = map[string]bool{}
	}
	if on {
		s.gh[id] = true
	} else {
		delete(s.gh, id)
	}
	s.mu.Unlock()
}

// PagesTouch says what is public in the space may have changed: a push follows
// the quiet time after the last such change.
func (s *Service) PagesTouch(ctx context.Context, id string) {
	if !s.pagesKnown(ctx, id) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	d := s.pagesDelay()
	if d < 0 {
		s.pagesKickLocked(id)
		return
	}
	c := s.pagesCtl(id)
	now := s.opt.Now()
	switch {
	case c.timer == nil:
		c.since = now
		c.timer = time.AfterFunc(d, func() { s.pagesFire(id) })
	case now.Sub(c.since) < pagesMaxWait*d:
		c.timer.Reset(d)
	}
}

// PagesNow pushes at once (after a takedown, a change of the target, a request).
func (s *Service) PagesNow(ctx context.Context, id string) {
	if !s.pagesKnown(ctx, id) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	c := s.pagesCtl(id)
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	s.pagesKickLocked(id)
}

func (s *Service) pagesFire(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.pagesCtl(id)
	c.timer = nil
	if s.closed {
		s.idle.Broadcast()
		return
	}
	s.pagesKickLocked(id)
}

// pagesKickLocked starts the loop that pushes the space, or asks the one under way to go round again.
func (s *Service) pagesKickLocked(id string) {
	c := s.pagesCtl(id)
	if c.running {
		c.again = true
		return
	}
	c.running = true
	s.wg.Add(1)
	go s.pagesLoop(id)
}

func (s *Service) pagesLoop(id string) {
	defer s.wg.Done()
	for {
		s.pushOnce(id)
		s.mu.Lock()
		c := s.pagesCtl(id)
		if c.again && !s.closed {
			c.again = false
			s.mu.Unlock()
			continue
		}
		c.running = false
		s.idle.Broadcast()
		s.mu.Unlock()
		return
	}
}

// scheduleRetry makes the next try of a failed push after d.
func (s *Service) scheduleRetry(id string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	c := s.pagesCtl(id)
	if c.retry != nil {
		c.retry.Stop()
	}
	c.retry = time.AfterFunc(d, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		c.retry = nil
		if !s.closed {
			s.pagesKickLocked(id)
		}
	})
}

// SweepPages asks the spaces that have files pushed, or a target, whether
// anything must go: a layer above that turned the target off removes them.
func (s *Service) SweepPages(ctx context.Context) {
	s.load(ctx)
	s.mu.Lock()
	ids := make([]string, 0, len(s.gh))
	for id := range s.gh {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		q := s.opt.Store.Q()
		st, err := store.GetPagesPush(ctx, q, id)
		if err != nil || st.Repo == "" {
			continue
		}
		site, err := store.PublishOfSpace(ctx, q, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && !s.pushes(ctx, site.Tenant, site.PublishRow, site.Off) {
			s.PagesNow(ctx, id)
		}
	}
}

// --- one push ------------------------------------------------------------------------

func samePlace(t store.GithubTarget, st store.PagesPush) bool {
	return strings.EqualFold(t.Repo, st.Repo) && t.Branch == st.Branch && t.Via == st.Via && t.User == st.User
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// pushOnce brings the target to what the space says: removes the files from a
// place the space no longer publishes to, then pushes the site to the one it does.
func (s *Service) pushOnce(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	q := s.opt.Store.Q()
	st, err := store.GetPagesPush(ctx, q, id)
	if err != nil {
		s.log.Warn("could not read the state of a space's GitHub Pages pushes", "space", id, "error", err)
		return
	}
	site, err := store.PublishOfSpace(ctx, q, id)
	hasRow := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("could not read the publishing row of a space", "space", id, "error", err)
		return
	}
	var want *store.GithubTarget
	if hasRow && s.pushes(ctx, site.Tenant, site.PublishRow, site.Off) {
		g := site.Github
		want = &g
	}
	save := func() {
		if err := store.PutPagesPush(ctx, q, st); err != nil {
			s.log.Warn("could not store the state of a space's GitHub Pages pushes", "space", id, "error", err)
		}
	}
	if st.Repo != "" && (want == nil || !samePlace(*want, st)) {
		// The files are somewhere the space no longer publishes to: they go.
		res, err := s.pagesPush(ctx, id, st.Repo, st.Branch, st.Via, st.User, nil, "Remove the pages PetalBook published", false)
		if err != nil {
			s.pagesFailed(ctx, id, &st, err)
			save()
			return
		}
		st.Repo, st.Branch, st.Via, st.User, st.Fingerprint = "", "", "", "", ""
		st.PushedAt, st.Commit, st.Files, st.Bytes = s.opt.Now().UnixMilli(), res.Commit, 0, 0
		st.PagesState, st.SiteURL, st.PagesBranch = "", "", ""
		clearFailure(&st)
		save()
	}
	if want == nil {
		if st.NextAt != 0 || st.ErrCode != "" {
			clearFailure(&st)
			save()
		}
		if !hasRow || !site.Github.On() {
			s.setGH(id, st.Repo != "")
		}
		return
	}
	plan, err := s.pagesPlan(ctx, id, site, *want, st)
	if err != nil {
		s.pagesFailed(ctx, id, &st, err)
		save()
		return
	}
	if st.Fingerprint == plan.fp && samePlace(*want, st) && st.ErrCode == "" {
		return
	}
	built := publish.BuildSite(plan.spec)
	res, err := s.pagesPush(ctx, id, want.Repo, want.Branch, want.Via, want.User, built, plan.message, true)
	if err != nil {
		s.pagesFailed(ctx, id, &st, err)
		save()
		return
	}
	st.Repo, st.Branch, st.Via, st.User = want.Repo, want.Branch, want.Via, want.User
	st.Fingerprint = plan.fp
	st.PushedAt, st.Commit, st.Files, st.Bytes = s.opt.Now().UnixMilli(), res.Commit, int64(res.Files), res.Bytes
	if res.info != nil {
		st.PagesState, st.SiteURL, st.PagesBranch = res.info.State, res.info.URL, res.info.Branch
	}
	clearFailure(&st)
	save()
}

func clearFailure(st *store.PagesPush) {
	st.ErrCode, st.ErrMsg, st.ErrAt, st.FailingSince, st.Told, st.Attempts, st.NextAt = "", "", 0, 0, 0, 0, 0
}

// pagesPlan is what a push of the space would be: the spec of its static site and
// a fingerprint of everything the site is made from (not rendered yet).
type pagesPlan struct {
	spec    publish.SiteSpec
	fp      string
	message string
}

type pushResult struct {
	ghpages.Result
	info *ghpages.PagesInfo
}

// renderVersion changes when the rendering does: the version of Core the server was built with.
var renderVersion = func() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == "petalbook.app/core" {
				if d.Replace != nil {
					return d.Replace.Version
				}
				return d.Version
			}
		}
	}
	return "(unknown)"
}()

func (s *Service) pagesPlan(ctx context.Context, id string, site store.PublishSite, want store.GithubTarget, st store.PagesPush) (*pagesPlan, error) {
	l := s.spaceLock(id)
	l.Lock()
	defer l.Unlock()
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	cfg := sp.Publish()
	gp, perr := space.ParseGithubPages(nil)
	if cfg != nil {
		gp, perr = space.ParseGithubPages(cfg.GithubPages)
	}
	pages, err := s.collect(ctx, sp, id)
	if err != nil {
		return nil, err
	}
	title := ""
	if cfg != nil {
		title = cfg.Title
	}
	if title == "" {
		title = site.Slug
	}
	if title == "" {
		_, title, _ = strings.Cut(want.Repo, "/") // never the space's own name: it is not public
	}
	plan := &pagesPlan{message: fmt.Sprintf("Publish %s (%s) from PetalBook at %s", sp.Name(), id, shortSHA(sp.HeadCommit(ctx)))}
	agree := cfg != nil && perr == nil && gp != nil && gp.Equal(space.GithubPagesConfig{Repository: want.Repo, Branch: want.Branch, Via: want.Via, Domain: domainPtr(want.Domain)})
	if !agree {
		// The settings are not the row's (a pull rewrote them): nothing is published until they agree.
		s.log.Warn("the publish section of a space does not name the GitHub Pages target the server holds; its pages are taken down there until they agree", "space", id)
		plan.fp = "disagree"
		plan.spec = publish.SiteSpec{Title: title}
		return plan, nil
	}
	baseURL := ""
	if want.Domain != "" {
		baseURL = "https://" + want.Domain + "/"
	} else if st.PagesState == ghpages.PagesOn && st.SiteURL != "" && samePlace(want, st) {
		baseURL = st.SiteURL
	}
	spec := publish.SiteSpec{Title: title, Index: cfg.Index, ShowFolders: cfg.ShowFolders, Fields: cfg.Fields, Domain: want.Domain, BaseURL: baseURL}
	if cfg.Home != nil {
		spec.Home = *cfg.Home
	}
	parts := []string{renderVersion, cfg.Title, want.Repo, want.Branch, want.Via, want.Domain, baseURL, fmt.Sprint(cfg.Index, cfg.ShowFolders, cfg.Fields), spec.Home}
	for _, p := range pages {
		upd := p.page.Updated
		if p.page.LastEditor != nil {
			upd = p.page.LastEditor.At
		}
		spec.Pages = append(spec.Pages, publish.SitePage{ID: p.row.PageID, Slug: p.slug, Folder: p.folder, Meta: p.page.Meta, Body: p.page.Body, Updated: upd})
		parts = append(parts, p.row.PageID+"="+p.slug+"@"+p.page.Rev)
	}
	spec.AssetSize = func(rel string) (int64, bool) {
		f, size, _, err := s.opt.Spaces.OpenPublicAsset(ctx, id, rel)
		if err != nil {
			return 0, false
		}
		f.Close()
		return size, true
	}
	plan.spec, plan.fp = spec, hashOf(parts...)
	return plan, nil
}

func domainPtr(d string) *string {
	if d == "" {
		return nil
	}
	return &d
}

// pagesPush pushes built (nil removes what an earlier push wrote) to the
// repository with the credential of user, and, for a site, reads (and turns on) GitHub's Pages setting.
func (s *Service) pagesPush(ctx context.Context, id, repo, branch, via, user string, built *publish.Built, message string, settings bool) (*pushResult, error) {
	owner, name, _ := strings.Cut(repo, "/")
	tok, err := s.opt.Pages.PagesToken(ctx, id, user, owner, name, via)
	if err != nil {
		return nil, err
	}
	c := &ghpages.Client{API: s.opt.Pages.APIBase(), Token: tok, HTTP: s.opt.PagesHTTP, UserAgent: "PetalBook"}
	t := ghpages.Target{Owner: owner, Repo: name, Branch: branch}
	res, err := ghpages.Push(ctx, c, t, built, ghpages.Options{Message: message, MaxBytes: s.opt.PagesMaxBytes,
		OpenAsset: func(rel string) (io.ReadCloser, error) {
			f, _, _, err := s.opt.Spaces.OpenPublicAsset(ctx, id, rel)
			if err != nil {
				return nil, err
			}
			return f, nil
		}})
	if err != nil {
		return nil, err
	}
	out := &pushResult{Result: res}
	if settings {
		info, err := ghpages.EnsurePages(ctx, c, t)
		if err != nil {
			// The site is pushed; the setting could not be read now.
			s.log.Warn("could not read GitHub's Pages setting after a push", "space", id, "error", err)
			info = ghpages.PagesInfo{State: ghpages.PagesUnknown}
		}
		out.info = &info
	}
	return out, nil
}

// --- failures ---------------------------------------------------------------------------

// failure is an error as the panel shows it: a code, and words.
func failure(err error) (code, msg string, retryAfter time.Duration) {
	var ce *gitstore.CredentialError
	var ae *ghpages.APIError
	switch {
	case errors.Is(err, ghpages.ErrTooLarge):
		return "too_large", "The site is larger than GitHub Pages takes (1 GiB, and no file over 100 MiB).", 0
	case errors.As(err, &ce):
		code = ce.Code
		if code == "" {
			code = "unavailable"
		}
		return code, ce.Msg, 0
	case errors.As(err, &ae):
		msg = ae.Message
		switch {
		case ae.Status == 404:
			code = "not_found"
		case ae.Status == 401:
			code = "unauthorized"
		case ae.Status == 403 && ae.RetryAfter == 0:
			code = "forbidden"
		case ae.Status == 409:
			code = "empty"
			msg = "The repository has no commit yet: make a first commit before publishing to it."
		default:
			code = "unavailable"
		}
		return code, "GitHub refused: " + msg, ae.RetryAfter
	case errors.Is(err, ghpages.ErrMoved):
		return "unavailable", "The branch kept changing while the pages were pushed; the next try goes on from there.", 0
	}
	return "unavailable", "The pages could not be pushed: " + err.Error(), 0
}

func (s *Service) backoff(attempt int) time.Duration {
	if s.opt.PagesBackoff != nil {
		return s.opt.PagesBackoff(attempt)
	}
	d := time.Minute
	for i := 1; i < attempt && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// pagesFailed records a failed push, schedules the next try, and tells the
// owners once the failures have lasted a day.
func (s *Service) pagesFailed(ctx context.Context, id string, st *store.PagesPush, err error) {
	code, msg, wait := failure(err)
	now := s.opt.Now().UnixMilli()
	st.ErrCode, st.ErrMsg, st.ErrAt = code, msg, now
	if st.FailingSince == 0 {
		st.FailingSince = now
	}
	st.Attempts++
	d := s.backoff(int(st.Attempts))
	if wait > d {
		d = wait
	}
	st.NextAt = now + d.Milliseconds()
	s.log.Warn("could not push a space's pages to GitHub Pages", "space", id, "code", code, "attempt", st.Attempts, "error", err)
	if st.Told == 0 && time.Duration(now-st.FailingSince)*time.Millisecond >= s.failAfter() {
		st.Told = now
		s.toldPagesFailed(ctx, id, msg)
	}
	s.scheduleRetry(id, d)
}

func (s *Service) failAfter() time.Duration {
	if s.opt.PagesFailAfter > 0 {
		return s.opt.PagesFailAfter
	}
	return pagesFailAfter
}

func (s *Service) toldPagesFailed(ctx context.Context, id, msg string) {
	q := s.opt.Store.Q()
	row, err := store.PublishOfSpace(ctx, q, id)
	if err != nil {
		return
	}
	owners, err := store.ActiveOwners(ctx, q, id)
	if err != nil {
		s.log.Warn("could not list the owners of a space whose pages cannot be pushed", "space", id, "error", err)
		return
	}
	name := id
	if sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, id); err == nil {
		name = sp.Name()
		release()
	}
	err = notify.WithAudit(context.WithoutCancel(ctx), q, notify.PublishingFailed, notify.Entry{
		Tenant: row.Tenant, Ref: id, To: owners, Now: s.opt.Now(),
		Detail:  map[string]any{"space": id, "target": "githubPages", "error": msg},
		Payload: map[string]any{"space": name, "target": "githubPages", "error": msg},
	})
	if err != nil {
		s.log.Warn("could not tell the owners that pages are not pushed", "space", id, "error", err)
	}
}

// --- what the API shows ------------------------------------------------------------------

// PagesStatus is the state of a space's GitHub Pages target as the panel shows it.
type PagesStatus struct {
	Repository string
	Branch     string
	// State is idle, waiting (a push is due, or a retry) or pushing.
	State     string
	LastPush  *PagesLastPush
	LastError *PagesLastError
	Pages     PagesSetting
}

// PagesLastPush is the last push that landed.
type PagesLastPush struct {
	At     time.Time
	Commit string
	Files  int64
	Bytes  int64
}

// PagesLastError is the push that failed last.
type PagesLastError struct {
	At       time.Time
	Code     string
	Message  string
	Since    time.Time
	Attempts int64
	Next     *time.Time
}

// PagesSetting is GitHub's own Pages setting as the last push saw it: on, off
// (and this credential could not turn it on) or unknown ("" before a push).
type PagesSetting struct {
	State  string
	URL    string
	Branch string
}

// PagesState is the status of the space's GitHub Pages pushes; nil when it has
// no target and nothing pushed.
func (s *Service) PagesState(ctx context.Context, id string) (*PagesStatus, error) {
	q := s.opt.Store.Q()
	row, err := store.PublishOfSpace(ctx, q, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	st, err := store.GetPagesPush(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if !row.Github.On() {
		return nil, nil
	}
	out := &PagesStatus{Repository: row.Github.Repo, Branch: row.Github.Branch, State: "idle"}
	if samePlace(row.Github, st) {
		out.Pages = PagesSetting{State: st.PagesState, URL: st.SiteURL, Branch: st.PagesBranch}
		if row.Github.Domain != "" && out.Pages.State == ghpages.PagesOn {
			out.Pages.URL = "https://" + row.Github.Domain + "/"
		}
	}
	if st.PushedAt != 0 && st.Commit != "" && st.Repo != "" {
		out.LastPush = &PagesLastPush{At: time.UnixMilli(st.PushedAt).UTC(), Commit: st.Commit, Files: st.Files, Bytes: st.Bytes}
	}
	if st.ErrCode != "" {
		e := &PagesLastError{At: time.UnixMilli(st.ErrAt).UTC(), Code: st.ErrCode, Message: st.ErrMsg, Since: time.UnixMilli(st.FailingSince).UTC(), Attempts: st.Attempts}
		if st.NextAt != 0 {
			n := time.UnixMilli(st.NextAt).UTC()
			e.Next = &n
		}
		out.LastError = e
	}
	s.mu.Lock()
	if c := s.ctl[id]; c != nil {
		switch {
		case c.running:
			out.State = "pushing"
		case c.timer != nil || c.retry != nil:
			out.State = "waiting"
		}
	}
	s.mu.Unlock()
	return out, nil
}

// --- the target -----------------------------------------------------------------------------

// CheckTarget says whether userID's credential can push to the target: nil, or a
// *TargetError with the reason.
func (s *Service) CheckTarget(ctx context.Context, spaceID, userID string, g space.GithubPagesConfig) error {
	if s.opt.Pages == nil {
		return &TargetError{Reason: "unavailable", Msg: "GitHub is not set up on this server."}
	}
	tok, err := s.opt.Pages.PagesToken(ctx, spaceID, userID, g.Owner(), g.Name(), g.Via)
	if err != nil {
		return credentialTargetError(err)
	}
	c := &ghpages.Client{API: s.opt.Pages.APIBase(), Token: tok, HTTP: s.opt.PagesHTTP, UserAgent: "PetalBook"}
	if err := ghpages.Check(ctx, c, ghpages.Target{Owner: g.Owner(), Repo: g.Name(), Branch: g.Branch}); err != nil {
		var ce *ghpages.CheckError
		if errors.As(err, &ce) {
			return &TargetError{Reason: ce.Reason, Msg: ce.Msg}
		}
		return &TargetError{Reason: "unavailable", Msg: "Could not reach GitHub."}
	}
	return nil
}

func credentialTargetError(err error) error {
	var ce *gitstore.CredentialError
	if !errors.As(err, &ce) {
		return &TargetError{Reason: "unavailable", Msg: "Could not reach GitHub."}
	}
	reason := "unavailable"
	switch ce.Code {
	case connections.CodeConnectionMissing, connections.CodeConnectionExpired:
		reason = "not_connected"
	case connections.CodeInstallationGone:
		reason = "no_installation"
	case connections.CodeAccessLost:
		reason = "access_lost"
	case connections.CodeMissingPermission:
		reason = "no_push"
	}
	if ce.Offline {
		reason = "unavailable"
	}
	return &TargetError{Reason: reason, Msg: ce.Msg}
}

// PublishNow asks for a push now, after measuring the site: ErrNoTarget for a
// space that has none on, ErrTooLarge when the site is over the limit.
func (s *Service) PublishNow(ctx context.Context, id string) error {
	q := s.opt.Store.Q()
	site, err := store.PublishOfSpace(ctx, q, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !s.pushes(ctx, site.Tenant, site.PublishRow, site.Off) {
		return ErrNoTarget
	}
	if err != nil {
		return err
	}
	st, err := store.GetPagesPush(ctx, q, id)
	if err != nil {
		return err
	}
	plan, err := s.pagesPlan(ctx, id, site, site.Github, st)
	if err != nil {
		return err
	}
	if b := publish.BuildSite(plan.spec); b.Bytes > s.pagesMax() {
		return ErrTooLarge
	}
	s.PagesNow(ctx, id)
	return nil
}

func (s *Service) pagesMax() int64 {
	if s.opt.PagesMaxBytes > 0 {
		return s.opt.PagesMaxBytes
	}
	return ghpages.MaxSiteBytes
}
