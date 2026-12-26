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
// target's own changes ask for it at once. A push never waits for an
// attachment: one that cannot be had stays on the site as it is if it is known
// not to have changed, else the site goes without it, and it is tried again
// with a back-off of its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/client/ghpages"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/spaces"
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
	// PushToken is the token of the first credential that can push to owner/name: the App's
	// installation on it, then each of users in turn (while live, only those who still manage spaceID).
	PushToken(ctx context.Context, spaceID string, live bool, inst store.InstallOwner, users []string, owner, name string) (string, error)
	// HasInstallation says whether the App has an installation on owner/name that belongs to io.
	HasInstallation(ctx context.Context, inst store.InstallOwner, owner, name string) bool
	// SealCredential keeps a sealed copy of a person's connection on the targets, for a removal made
	// after their account is gone; SealedPushToken is the token the copy on a target gives. EndSealed
	// takes the copy off a target (with forget, the target goes too), and ends the grant at GitHub with the last.
	SealCredential(ctx context.Context, userID string, targets []store.PagesCopy) error
	SealedPushToken(ctx context.Context, repo, branch string) (string, error)
	EndSealed(ctx context.Context, repo, branch string, forget bool) error
	// WipeSealed takes the copy off a target when its time is over; unless last, it may stay for the
	// next sweep where its grant cannot be ended now.
	WipeSealed(ctx context.Context, repo, branch string, last bool) error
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
	timer *time.Timer // the quiet time
	since time.Time   // when the quiet time began
	retry *time.Timer
	// wait is the timer of the next try for an attachment that could not be
	// had, apart from retry, which is for a push that failed; due: it fired.
	wait    *time.Timer
	due     bool
	running bool
	again   bool
	// force: the next push is made whatever the fingerprint says (a request by hand).
	force bool
}

func (s *Service) fetchBudget() time.Duration {
	if s.opt.PagesFetchBudget > 0 {
		return s.opt.PagesFetchBudget
	}
	return 15 * time.Second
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

// PagesNow pushes at once (after a takedown, a change of the target).
func (s *Service) PagesNow(ctx context.Context, id string) { s.pagesNow(ctx, id, false) }

// PagesForce is PagesNow for a request by hand: what is there is compared again, whatever was pushed last.
func (s *Service) PagesForce(ctx context.Context, id string) { s.pagesNow(ctx, id, true) }

func (s *Service) pagesNow(ctx context.Context, id string, force bool) {
	if !s.pagesKnown(ctx, id) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	c := s.pagesCtl(id)
	if force {
		c.force = true
	}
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

// pagesKickLocked starts the loop that pushes the space, or asks the one under way to go round again. A
// restored site pushes nothing until an administrator lets it go: every target is looked at then (startPages).
func (s *Service) pagesKickLocked(id string) {
	if _, held := s.opt.Store.Held(); held {
		s.idle.Broadcast()
		return
	}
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
		s.mu.Lock()
		force, due := s.pagesCtl(id).force, s.pagesCtl(id).due
		s.pagesCtl(id).force, s.pagesCtl(id).due = false, false
		s.mu.Unlock()
		s.pushOnce(id, force, due)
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

// SweepPages looks, now, for what must go: the files of targets no space holds
// any more (a space that was recycled, purged or deleted, or whose target changed
// or was turned off), and the files of spaces whose target a layer above turned
// off. A space that may publish again, has public pages and has no files there is
// pushed. What failed waits for its backoff.
func (s *Service) SweepPages(ctx context.Context) {
	s.sweepOrphans(ctx)
	s.load(ctx)
	s.mu.Lock()
	ids := make([]string, 0, len(s.gh))
	for id := range s.gh {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	sort.Strings(ids)
	q := s.opt.Store.Q()
	now := s.opt.Now().UnixMilli()
	for _, id := range ids {
		site, err := store.PublishOfSpace(ctx, q, id)
		if err != nil || !site.Github.On() {
			continue
		}
		st, err := store.GetPagesPush(ctx, q, id)
		if err != nil || st.NextAt > now {
			continue
		}
		if s.pushes(ctx, site.Tenant, site.PublishRow, site.Off) {
			if st.Repo != "" || s.pagesWaiting(id) {
				continue
			}
			if has, err := store.HasPublicPages(ctx, q, id); err != nil || !has {
				continue
			}
		} else if st.Repo == "" {
			continue
		}
		s.PagesNow(ctx, id)
	}
}

// pagesWaiting says whether a push of the space is under way or waits for its
// quiet time.
func (s *Service) pagesWaiting(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.ctl[id]
	return c != nil && (c.running || c.timer != nil)
}

// KickOrphans removes, in the background, the files of targets no space holds
// any more. What deletes a space asks for it, so that a binned space publishes nothing at once.
func (s *Service) KickOrphans() {
	s.mu.Lock()
	if s.closed || s.orphans {
		s.mu.Unlock()
		return
	}
	s.orphans = true
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		s.sweepOrphans(context.Background())
	}()
}

// sweepOrphans removes the files of the targets nobody holds, one at a time.
func (s *Service) sweepOrphans(ctx context.Context) {
	s.orphanMu.Lock()
	defer s.orphanMu.Unlock()
	defer func() {
		s.mu.Lock()
		s.orphans = false
		s.idle.Broadcast()
		s.mu.Unlock()
	}()
	if _, held := s.opt.Store.Held(); held {
		return
	}
	q := s.opt.Store.Q()
	// A sealed copy is for a removal soon after the account went: it is wiped after thirty days, whatever
	// became of the removal, and also where a space holds the target again (three days more, at most, while
	// GitHub cannot be asked to end its grant).
	if s.opt.Pages != nil {
		old, err := store.OldPagesCopies(ctx, q, s.opt.Now().Add(-sealedFor))
		if err != nil {
			s.log.Warn("could not look for old copies of connections", "error", err)
		}
		for _, c := range old {
			last := !c.Sealed.After(s.opt.Now().Add(-sealedFor - sealedMore))
			if err := s.opt.Pages.WipeSealed(ctx, c.Repo, c.Branch, last); err != nil {
				s.log.Warn("could not wipe a sealed copy of a connection", "repo", c.Repo, "error", err)
			}
		}
	}
	list, err := store.OrphanPagesTargets(ctx, q)
	if err != nil {
		s.log.Warn("could not look for GitHub Pages targets no space holds", "error", err)
		return
	}
	now := s.opt.Now().UnixMilli()
	for _, t := range list {
		if t.NextAt > now {
			continue
		}
		inst := store.InstallOwner{TenantID: t.InstallTenant, UserID: t.InstallUser}
		err := s.removeFiles(ctx, t.Repo, t.Branch, t.SpaceID, false, inst, t.Users, func() {
			// The target and the sealed copy go together; the grant the copy held ends.
			forget := func() error { return store.DeletePagesTarget(ctx, q, t.Repo, t.Branch) }
			if s.opt.Pages != nil {
				forget = func() error { return s.opt.Pages.EndSealed(ctx, t.Repo, t.Branch, true) }
			}
			if err := forget(); err != nil {
				s.log.Warn("could not forget a GitHub Pages target", "repo", t.Repo, "error", err)
			}
			s.forgetPushed(ctx, t.SpaceID, t.Repo, t.Branch)
		})
		if err == nil || errors.Is(err, errTargetHeld) {
			continue
		}
		code, msg, wait := failure(err)
		t.Attempts++
		d := s.backoff(int(t.Attempts))
		if wait > d {
			d = wait
		}
		t.NextAt, t.ErrMsg = now+d.Milliseconds(), msg
		if t.FailingSince == 0 {
			t.FailingSince = now
		}
		s.log.Warn("could not remove the files a space published to GitHub Pages", "repo", t.Repo, "branch", t.Branch, "code", code, "attempt", t.Attempts, "error", err)
		if t.Told == 0 {
			t.Told = now
			s.toldLeftOnGitHub(ctx, t, msg)
		}
		if t.AdminTold == 0 && time.Duration(now-t.FailingSince)*time.Millisecond >= adminAfter {
			t.AdminTold = now
			s.toldSiteAdmins(ctx, t, msg)
		}
		if err := store.PutPagesTarget(ctx, q, t); err != nil {
			s.log.Warn("could not store the state of a GitHub Pages removal", "repo", t.Repo, "error", err)
		}
	}
}

const (
	// sealedFor is how long a sealed copy of a deleted person's connection is kept.
	sealedFor = 30 * 24 * time.Hour
	// sealedMore is how much longer it may wait for GitHub to end its grant.
	sealedMore = 3 * 24 * time.Hour
	// adminAfter is how long a removal may fail before the site's administrators are told.
	adminAfter = 7 * 24 * time.Hour
)

// toldSiteAdmins tells the site's administrators (not the owners, who may be gone)
// that files a space published to GitHub could not be removed for a week.
func (s *Service) toldSiteAdmins(ctx context.Context, t store.PagesTarget, msg string) {
	q := s.opt.Store.Q()
	admins, err := store.SiteAdminIDs(ctx, q)
	if err != nil {
		s.log.Warn("could not list the site's administrators", "error", err)
		return
	}
	err = notify.WithAudit(context.WithoutCancel(ctx), q, notify.PagesLeftOnGitHub, notify.Entry{
		Tenant: store.DefaultTenantID, Ref: t.SpaceID, To: admins, Now: s.opt.Now(),
		Detail:  map[string]any{"space": t.SpaceID, "repository": t.Repo, "branch": t.Branch, "error": msg},
		Payload: map[string]any{"repository": t.Repo, "branch": t.Branch, "error": msg},
	})
	if err != nil {
		s.log.Warn("could not tell the site's administrators what is left on GitHub", "repo", t.Repo, "error", err)
	}
}

// SealCredentialsOf is called right before a person's connections are removed with their account: for each target
// whose only credential is that person's own connection (no installation of the
// App that is the space's, no one else who could push), a sealed copy of the
// connection is kept on the target, for the removal of its files after the
// space has gone. It is used by the sweep alone, and wiped when the removal is
// made or after thirty days.
func (s *Service) SealCredentialsOf(ctx context.Context, userID string) {
	if s.opt.Pages == nil {
		return
	}
	q := s.opt.Store.Q()
	list, err := store.PagesTargetsOfUser(ctx, q, userID)
	if err != nil {
		s.log.Warn("could not look for the GitHub Pages targets of a person", "user", userID, "error", err)
		return
	}
	var alone []store.PagesCopy
	for _, t := range list {
		owner, name, _ := strings.Cut(t.Repo, "/")
		others := false
		for _, u := range t.Users {
			if u != "" && u != userID {
				others = true
			}
		}
		if others || s.opt.Pages.HasInstallation(ctx, store.InstallOwner{TenantID: t.InstallTenant, UserID: t.InstallUser}, owner, name) {
			continue
		}
		alone = append(alone, store.PagesCopy{Repo: t.Repo, Branch: t.Branch})
	}
	if len(alone) == 0 {
		return
	}
	// The grant is not revoked with the account while a copy waits for its removal.
	if err := s.opt.Pages.SealCredential(ctx, userID, alone); err != nil {
		s.log.Warn("could not keep a sealed copy of a connection for a removal", "user", userID, "targets", len(alone), "error", err)
	}
}

// toldLeftOnGitHub tells the owners, once, what is left on GitHub because no credential could remove it.
func (s *Service) toldLeftOnGitHub(ctx context.Context, t store.PagesTarget, msg string) {
	what := fmt.Sprintf("The pages published to %s (branch %s) could not be removed: %s", t.Repo, t.Branch, msg)
	name := t.Name
	if name == "" {
		name = t.SpaceID
	}
	err := notify.WithAudit(context.WithoutCancel(ctx), s.opt.Store.Q(), notify.PublishingFailed, notify.Entry{
		Tenant: t.Tenant, Ref: t.SpaceID, To: t.Owners, Now: s.opt.Now(),
		Detail:  map[string]any{"space": t.SpaceID, "target": "githubPages", "error": what},
		Payload: map[string]any{"space": name, "target": "githubPages", "error": what},
	})
	if err != nil {
		s.log.Warn("could not tell the owners what is left on GitHub", "space", t.SpaceID, "error", err)
	}
}

// --- one push ------------------------------------------------------------------------

func samePlace(t store.GithubTarget, st store.PagesPush) bool {
	return strings.EqualFold(t.Repo, st.Repo) && t.Branch == st.Branch && t.Via == st.Via && t.User == st.User
}

func targetKey(repo, branch string) string { return strings.ToLower(repo) + "@" + branch }

func (s *Service) maxFile() int64 {
	if s.opt.PagesMaxFile > 0 {
		return s.opt.PagesMaxFile
	}
	return ghpages.MaxFileBytes
}

// begin takes the target (one push at a time per target) and a place among the
// few pushes that run at once on the server; the returned func gives both back.
func (s *Service) begin(ctx context.Context, repo, branch string) (func(), error) {
	key := targetKey(repo, branch)
	s.mu.Lock()
	l := s.tlocks[key]
	if l == nil {
		l = &sync.Mutex{}
		s.tlocks[key] = l
	}
	s.mu.Unlock()
	l.Lock()
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		l.Unlock()
		return nil, ctx.Err()
	}
	return func() { <-s.sem; l.Unlock() }, nil
}

// usersOf are the people whose connections may push for a space: the one who saved the target, then its owners.
func (s *Service) usersOf(ctx context.Context, id, saver string) []string {
	out := []string{saver}
	if owners, err := store.ActiveOwners(ctx, s.opt.Store.Q(), id); err == nil {
		out = append(out, owners...)
	}
	return out
}

// installOwnerOf is whose installation of the App may push for the space: the
// tenant's for an organisation's space, the person's (the saver's) for a personal one.
func (s *Service) installOwnerOf(ctx context.Context, id, saver string) store.InstallOwner {
	tenant, personal, err := store.SpaceOwnership(ctx, s.opt.Store.Q(), id)
	if err != nil {
		return store.InstallOwner{}
	}
	if connections.ScopeOfSpace(tenant, personal).Personal {
		return store.InstallOwner{UserID: saver}
	}
	return store.InstallOwner{TenantID: tenant}
}

// pushOnce brings the target to what the space says: the files go when the
// space does not publish now (a takedown, a layer above, a disabled space), else
// the site is pushed. What a space no longer holds is the sweep's.
func (s *Service) pushOnce(id string, force, due bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	// A push waits for the attachments that are not at hand only so long, all of them together.
	ctx = assetrepo.WithBudget(ctx, s.fetchBudget())
	q := s.opt.Store.Q()
	st, err := store.GetPagesPush(ctx, q, id)
	if err != nil {
		s.log.Warn("could not read the state of a space's GitHub Pages pushes", "space", id, "error", err)
		s.scheduleRetry(id, s.backoff(1))
		return
	}
	site, err := store.PublishOfSpace(ctx, q, id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("could not read the publishing row of a space", "space", id, "error", err)
			s.scheduleRetry(id, s.backoff(1))
		}
		return
	}
	// What is known of the push is stored although the push's time is over.
	save := func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := store.PutPagesPush(c, q, st); err != nil {
			s.log.Warn("could not store the state of a space's GitHub Pages pushes", "space", id, "error", err)
		}
	}
	failed := func(err error) {
		s.stopWaiting(id) // the retry of the failed push comes first
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		s.pagesFailed(c, id, &st, err)
		save()
	}
	if !site.Github.On() {
		// What was waited for is not waited for by a target turned on again.
		s.stopWaiting(id)
		if st.Waiting != "" {
			st.Waiting = ""
			save()
		}
		return
	}
	g := site.Github
	if !s.pushes(ctx, site.Tenant, site.PublishRow, site.Off) {
		if err := s.removeFiles(ctx, g.Repo, g.Branch, id, true, s.installOwnerOf(ctx, id, g.User), s.usersOf(ctx, id, g.User), nil); err != nil {
			failed(err)
			return
		}
		st.Repo, st.Branch, st.Via, st.User, st.Fingerprint, st.LeftOut = "", "", "", "", "", ""
		st.Files, st.Bytes = 0, 0
		st.PagesState, st.SiteURL, st.PagesBranch = "", "", ""
		st.Waiting = ""
		s.stopWaiting(id)
		clearFailure(&st)
		save()
		return
	}
	plan, err := s.pagesPlan(ctx, id, site, g, st)
	if err != nil {
		failed(err)
		return
	}
	wait := waitingOf(st)
	if !samePlace(g, st) {
		wait = attachmentsWait{}
	}
	seen, err := store.PagesFiles(ctx, q, g.Repo, g.Branch)
	if err != nil {
		failed(err)
		return
	}
	if !force && st.Fingerprint == plan.fp && samePlace(g, st) && st.ErrCode == "" && !unsure(seen) {
		// Nothing changed. A try for a missing attachment is made when it is due.
		if len(wait.Paths) == 0 {
			return
		}
		if left := wait.Next - s.opt.Now().UnixMilli(); !due && left > 0 {
			s.scheduleWait(id, time.Duration(left)*time.Millisecond, false)
			return
		}
		// It asks for what is waited for, and pushes only when that changed something.
		if !s.anyCame(ctx, id, plan, wait, seen) {
			s.waitForAttachments(context.WithoutCancel(ctx), id, &st, wait, slices.Collect(maps.Keys(wait.Paths)), true)
			save()
			return
		}
	}
	// Built before the target and a place among the pushes are taken: here is
	// where attachments are waited for.
	plan.rec = seen
	built, left := s.fit(plan.spec)
	done, err := s.begin(ctx, g.Repo, g.Branch)
	if err != nil {
		s.scheduleRetry(id, s.backoff(1))
		return
	}
	defer done()
	// The site was built without the target: meanwhile it may have been turned
	// off, or given to another space, whose site this one must not replace.
	ours := func() error {
		cur, err := store.PublishOfSpace(ctx, q, id)
		if err == nil && (cur.Github != g || !s.pushes(ctx, cur.Tenant, cur.PublishRow, cur.Off)) {
			return errTargetGone
		}
		return err
	}
	gone := func(err error) {
		switch {
		case errors.Is(err, store.ErrNotFound):
		case errors.Is(err, errTargetGone):
			s.mu.Lock()
			if !s.closed {
				s.pagesKickLocked(id)
			}
			s.mu.Unlock()
		default:
			failed(err)
		}
	}
	if err := ours(); err != nil {
		gone(err)
		return
	}
	// Pages may have been withdrawn or changed meanwhile as well.
	now, err := s.pagesPlan(ctx, id, site, g, st)
	if err != nil {
		failed(err)
		return
	}
	changed := now.fp != plan.fp
	if changed {
		now.take(plan)
		plan = now
	}
	rec, err := store.PagesFiles(ctx, q, g.Repo, g.Branch)
	if err != nil {
		failed(err)
		return
	}
	users := s.usersOf(ctx, id, g.User)
	inst := s.installOwnerOf(ctx, id, g.User)
	// Who the target is for is kept before anything is pushed: a removal needs it whatever becomes of the space.
	tg := store.PagesTarget{Repo: g.Repo, Branch: g.Branch, SpaceID: id, Tenant: site.Tenant, Users: users, InstallTenant: inst.TenantID, InstallUser: inst.UserID}
	tg.Name = s.spaceName(ctx, id)
	tg.Owners, _ = store.ActiveOwners(ctx, q, id)
	if err := store.PutPagesTarget(ctx, q, tg); err != nil {
		s.log.Warn("could not store a GitHub Pages target", "space", id, "error", err)
	}
	if unsure(rec) {
		c, err := s.pagesClient(ctx, id, true, inst, users, g.Repo, nil)
		if err != nil {
			failed(err)
			return
		}
		owner, name, _ := strings.Cut(g.Repo, "/")
		now, err := s.settle(ctx, c, ghpages.Target{Owner: owner, Repo: name, Branch: g.Branch}, rec)
		if err == nil {
			err = store.SetPagesFiles(ctx, q, g.Repo, g.Branch, rec, now)
		}
		if err != nil {
			failed(err)
			return
		}
		rec = now
	}
	var (
		keep   map[string]store.PagesFile
		keptN  int64
		keptSz int64
		res    ghpages.Result
		info   *ghpages.PagesInfo
	)
	// stored is the record as the database has it now, with what attempts that
	// did not end have written.
	stored := rec
	sizes := map[string]int64{}
	store1 := func(c context.Context, files map[string]store.PagesFile) error {
		if err := store.SetPagesFiles(c, q, g.Repo, g.Branch, stored, files); err != nil {
			return err
		}
		stored = files
		return nil
	}
	// An attachment that left the cache since the site was built is waited for
	// again, each on its own, until one cannot be had.
	sending := assetrepo.WithoutBudget(ctx)
	rebuild := changed || !maps.Equal(rec, seen)
	plan.rec = rec
	again := 0 // rounds made for an edit alone
	for {
		if rebuild {
			plan.reset()
			built, left = s.fit(plan.spec)
		}
		rebuild = true
		// What is to stay is looked for on the branch: the record does not know what others did there.
		if gone, err := s.keptGone(ctx, id, inst, users, g, plan); err != nil {
			failed(err)
			return
		} else if gone {
			continue
		}
		// What stays as it is on the site is neither sent nor removed: it is
		// not among the files of the push, nor in the record the push goes by.
		keep, keptN, keptSz = map[string]store.PagesFile{}, 0, 0
		send := *built
		send.Files = nil
		for _, f := range built.Files {
			sizes[f.Path] = f.Size
			if n, ok := plan.kept[f.Asset]; ok && f.Asset != "" {
				row := rec[f.Path]
				row.Size = n
				keep[f.Path] = row
				keptN, keptSz = keptN+1, keptSz+n
				send.Bytes -= f.Size
				continue
			}
			send.Files = append(send.Files, f)
		}
		goBy := fromFiles(rec)
		for p := range keep {
			delete(goBy, p)
		}
		// The record is kept twice: as it will be if the push lands, before the branch
		// moves, with the names not yet known to be there marked and the old ones kept
		// beside them; and as it is, after. The fingerprint goes first, so that a push
		// that does not reach its end is not taken as made.
		pending := func(intended map[string]ghpages.Recorded) error {
			// Sending took its time too: the last look before the branch moves.
			if err := ours(); err != nil {
				return err
			}
			now, err := s.pagesPlan(ctx, id, site, g, st)
			if err != nil {
				return err
			}
			withdrawn, edited := now.differs(plan)
			if edited && again < maxAgain {
				again++
			} else {
				edited = false // the push the edit asked for brings it
			}
			if withdrawn || edited {
				now.take(plan)
				plan = now
				return errChanged
			}
			st.Fingerprint = ""
			if err := store.PutPagesPush(ctx, q, st); err != nil {
				return err
			}
			files := make(map[string]store.PagesFile, len(intended)+len(keep))
			for p, r := range intended {
				old, had := rec[p]
				if had && old.SHA == r.SHA && old.Adopted == r.Adopted {
					files[p] = old
					continue
				}
				f := store.PagesFile{SHA: r.SHA, Adopted: r.Adopted, Size: sizes[p]}
				if !r.Adopted && old.SHA != r.SHA {
					f.Unsure, f.Was = true, old.SHA
				}
				files[p] = f
			}
			return store1(ctx, withFiles(files, keep))
		}
		res, info, err = s.pushTo(sending, id, true, inst, users, g.Repo, g.Branch, &send, goBy, true, pending, nil)
		if errors.Is(err, errChanged) {
			continue // there is a page less, or it is counted
		}
		if errors.Is(err, errTargetGone) || errors.Is(err, store.ErrNotFound) {
			gone(err)
			return
		}
		var bad *assetReadError
		if errors.As(err, &bad) && plan.marked[bad.rel] == nil {
			// Built again with that one marked, and with every other that is not
			// at hand: each would begin the push anew. Each is marked once.
			plan.marked[bad.rel] = bad.err // logged when the site is built again
			for _, f := range send.Files {
				if f.Asset != "" && plan.marked[f.Asset] == nil && !s.opt.Spaces.PublicAssetAtHand(ctx, id, f.Asset) {
					plan.marked[f.Asset] = &space.NotCachedError{Fetching: true}
				}
			}
			sending = ctx
			continue
		}
		break
	}
	if err != nil {
		failed(err)
		return
	}
	for rel, why := range plan.lost {
		left = append(left, leftItem{Path: assetSitePath(rel), Reason: why})
	}
	for rel := range plan.waiting {
		left = append(left, leftItem{Path: assetSitePath(rel), Reason: reasonUnavailable})
	}
	sort.Slice(left, func(i, j int) bool { return left[i].Path < left[j].Path })
	if s.opt.PagesRecordFault != nil {
		if err := s.opt.PagesRecordFault("final"); err != nil {
			failed(err)
			return
		}
	}
	written := toFiles(res.Written)
	for p, f := range written {
		f.Size = sizes[p]
		written[p] = f
	}
	after, cancelAfter := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancelAfter()
	if err := store1(after, withFiles(written, keep)); err != nil {
		s.log.Warn("could not store what was written to GitHub Pages", "space", id, "error", err)
	}
	for _, c := range res.Conflicts {
		// What somebody changed there is said once, also when it cannot be read now.
		left = slices.DeleteFunc(left, func(l leftItem) bool { return l.Path == c.Path })
		left = append(left, leftItem{Path: c.Path, Reason: c.Reason})
	}
	lb, _ := json.Marshal(left)
	st.Repo, st.Branch, st.Via, st.User = g.Repo, g.Branch, g.Via, g.User
	st.PushedAt, st.Commit, st.Files, st.Bytes = s.opt.Now().UnixMilli(), res.Commit, int64(res.Files)+keptN, res.Bytes+keptSz
	st.LeftOut = ""
	if len(left) > 0 {
		st.LeftOut = string(lb)
	}
	if info != nil {
		st.PagesState, st.SiteURL, st.PagesBranch = info.State, info.URL, info.Branch
	}
	st.Fingerprint = plan.fp
	clearFailure(&st)
	s.stopRetry(id) // the retry of an earlier failure has nothing left to do
	if len(plan.waiting)+len(plan.kept) > 0 {
		rels := append(slices.Collect(maps.Keys(plan.waiting)), slices.Collect(maps.Keys(plan.kept))...)
		s.waitForAttachments(after, id, &st, wait, rels, due)
	} else {
		st.Waiting = ""
		s.stopWaiting(id)
	}
	save()
}

// reasonUnavailable: an attachment the site does not have could not be read; it
// is tried again.
const reasonUnavailable = "unavailable"

// attachmentsWait is the back-off of the tries for attachments that could not
// be had (pages_push.waiting). Times are milliseconds.
type attachmentsWait struct {
	Tries int   `json:"tries"`
	Next  int64 `json:"next"`
	// Paths are the attachments waited for, each with its own day.
	Paths map[string]waitedFor `json:"paths"`
}

type waitedFor struct {
	Since int64 `json:"since"`
	Told  bool  `json:"told,omitempty"`
}

func waitingOf(st store.PagesPush) attachmentsWait {
	var w attachmentsWait
	if st.Waiting != "" && json.Unmarshal([]byte(st.Waiting), &w) != nil {
		return attachmentsWait{}
	}
	return w
}

// waitForAttachments sets the next try after a push, or a try, that went
// without some (rels). A push the space's edits made neither lengthens the wait
// nor shortens it: only a try that was due counts.
func (s *Service) waitForAttachments(ctx context.Context, id string, st *store.PagesPush, w attachmentsWait, rels []string, due bool) {
	now := s.opt.Now().UnixMilli()
	due = due || now >= w.Next
	if due {
		w.Tries++
		w.Next = now + s.backoff(w.Tries).Milliseconds()
	}
	paths, tell := make(map[string]waitedFor, len(rels)), false
	for _, rel := range rels {
		p, ok := w.Paths[rel]
		if !ok {
			p.Since = now
		}
		if !p.Told && time.Duration(now-p.Since)*time.Millisecond >= s.failAfter() {
			p.Told, tell = true, true
		}
		paths[rel] = p
	}
	w.Paths = paths
	if tell {
		s.toldPagesFailed(ctx, id, "An attachment could not be read for a day. The site is published without replacing it, and it is tried again.")
	}
	b, _ := json.Marshal(w)
	st.Waiting = string(b)
	s.scheduleWait(id, max(time.Duration(w.Next-now)*time.Millisecond, 0), due)
}

// prober asks for attachments, each once but for those that are not there.
func (s *Service) prober(ctx context.Context, id string) func(rel string) (int64, error) {
	type answer struct {
		size int64
		err  error
	}
	asked := map[string]answer{}
	return func(rel string) (int64, error) {
		if a, ok := asked[rel]; ok {
			return a.size, a.err
		}
		var a answer
		if s.opt.PagesAssetFault != nil {
			a.err = s.opt.PagesAssetFault(rel)
		}
		if a.err == nil {
			var f io.Closer
			if f, a.size, _, a.err = s.opt.Spaces.OpenPublicAsset(ctx, id, rel); a.err == nil {
				f.Close()
			}
		}
		// One that is not there may be a moment later, when the site is built again.
		if gone, _ := assetFailure(a.err); a.err == nil || !gone {
			asked[rel] = a
		}
		return a.size, a.err
	}
}

// assetFailure says what a failed read of an attachment means: it is not there,
// or it is lost (why), or else it is to be tried again.
func assetFailure(err error) (gone bool, why string) {
	var ue *space.UnavailableError
	var nc *space.NotCachedError
	if errors.Is(err, spaces.ErrNotFound) || errors.Is(err, space.ErrNotFound) {
		return true, ""
	}
	if errors.As(err, &ue) || errors.As(err, &nc) {
		return false, spaces.AssetPushReason(err)
	}
	return false, ""
}

// anyCame asks for the attachments waited for and reports whether a push would
// now change something: one can be had, or is known to be lost, or what the
// site keeps of one is no longer known to be what it is.
func (s *Service) anyCame(ctx context.Context, id string, plan *pagesPlan, w attachmentsWait, rec map[string]store.PagesFile) bool {
	came := false
	for rel := range w.Paths {
		_, err := plan.probe(rel)
		if err == nil {
			came = true
			continue
		}
		if gone, why := assetFailure(err); gone || why != "" {
			came = true
			continue
		}
		if _, there := rec[assetSitePath(rel)]; there {
			if _, ok := s.onSite(ctx, id, rel, rec); !ok {
				came = true
			}
		}
	}
	return came
}

// scheduleWait makes the next try for attachments after d; a timer that is
// running is left to run unless anew.
func (s *Service) scheduleWait(id string, d time.Duration, anew bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	c := s.pagesCtl(id)
	if c.wait != nil {
		if !anew {
			return
		}
		c.wait.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || c.wait != t {
			return
		}
		c.wait, c.due = nil, true
		s.pagesKickLocked(id)
	})
	c.wait = t
}

func (s *Service) stopRetry(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.pagesCtl(id); c.retry != nil {
		c.retry.Stop()
		c.retry = nil
	}
}

func (s *Service) stopWaiting(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pagesCtl(id).stopWaiting()
}

func (c *pushCtl) stopWaiting() {
	if c.wait != nil {
		c.wait.Stop()
		c.wait = nil
	}
}

// withFiles is files with those that stay as they are.
func withFiles(files, keep map[string]store.PagesFile) map[string]store.PagesFile {
	for p, f := range keep {
		files[p] = f
	}
	return files
}

func toFiles(m map[string]ghpages.Recorded) map[string]store.PagesFile {
	out := make(map[string]store.PagesFile, len(m))
	for p, r := range m {
		out[p] = store.PagesFile{SHA: r.SHA, Adopted: r.Adopted}
	}
	return out
}

func fromFiles(m map[string]store.PagesFile) map[string]ghpages.Recorded {
	out := make(map[string]ghpages.Recorded, len(m))
	for p, r := range m {
		out[p] = ghpages.Recorded{SHA: r.SHA, Adopted: r.Adopted}
	}
	return out
}

func (s *Service) spaceName(ctx context.Context, id string) string {
	if sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, id); err == nil {
		defer release()
		return sp.Name()
	}
	return id
}

// leftItem is a path a push left out, and why.
type leftItem struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

func clearFailure(st *store.PagesPush) {
	st.ErrCode, st.ErrMsg, st.ErrAt, st.FailingSince, st.Told, st.Attempts, st.NextAt = "", "", 0, 0, 0, 0, 0
}

// pagesPlan is what a push of the space would be: the spec of its static site and
// a fingerprint of everything the site is made from (not rendered yet).
type pagesPlan struct {
	spec publish.SiteSpec
	fp   string
	revs map[string]string // the version of each page, by its id
	// What the attachments the site refers to came to while it was built:
	// waiting could not be had at the moment and are not on the site, kept
	// could not but the site has them already (their sizes).
	waiting map[string]bool
	kept    map[string]int64
	// rec is the record of the target, and marked are attachments that could
	// not be read when they were sent.
	rec    map[string]store.PagesFile
	marked map[string]error
	// set is the fingerprint of the site's settings alone, without its pages.
	set string
	// there says of an attachment to be kept whether the branch has it.
	there map[string]bool
	// probe asks for an attachment once in a push, whatever is built how often.
	probe func(rel string) (int64, error)
	// lost are the attachments left out because they cannot be had, with why.
	lost map[string]string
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
	section := sectionShown(sp)
	pages, err := s.collect(ctx, sp, site, section)
	if err != nil {
		return nil, err
	}
	title, err := s.titleShown(ctx, site, section)
	if err != nil {
		return nil, err
	}
	shown := title
	if title == "" {
		title = site.Slug
	}
	if title == "" {
		_, title, _ = strings.Cut(want.Repo, "/") // never the space's own name: it is not public
	}
	plan := &pagesPlan{revs: map[string]string{}, marked: map[string]error{}, there: map[string]bool{}}
	plan.reset()
	plan.probe = s.prober(ctx, id)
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
	parts := []string{renderVersion, shown, want.Repo, want.Branch, want.Via, want.Domain, baseURL, fmt.Sprint(cfg.Index, cfg.ShowFolders, cfg.Fields), spec.Home,
		fmt.Sprint(s.pagesMax(), s.maxFile())}
	plan.set = hashOf(parts...)
	for _, p := range pages {
		upd := p.page.Updated
		if p.page.LastEditor != nil {
			upd = p.page.LastEditor.At
		}
		spec.Pages = append(spec.Pages, publish.SitePage{ID: p.row.PageID, Slug: p.slug, Folder: p.folder, Meta: p.page.Meta, Body: p.page.Body, Updated: upd})
		parts = append(parts, p.row.PageID+"="+p.slug+"@"+p.page.Rev)
		plan.revs[p.row.PageID] = p.page.Rev
	}
	spec.AssetSize = func(rel string) (int64, bool) {
		err := plan.marked[rel]
		var size int64
		if err == nil {
			size, err = plan.probe(rel)
		}
		if err == nil {
			return size, true
		}
		// One that is not there is passed over. One that will not be had by
		// waiting is left out and said to be. Anything else does not hold the
		// push up either: it is tried again.
		gone, why := assetFailure(err)
		if gone {
			return 0, false
		}
		if why != "" {
			plan.lost[rel] = why
			return 0, false
		}
		s.log.Warn("could not read an attachment a public page refers to", "space", id, "error", err)
		if there, asked := plan.there[rel]; asked && !there {
			// It was taken off the branch.
		} else if n, ok := s.onSite(ctx, id, rel, plan.rec); ok {
			plan.kept[rel] = n
			return n, true
		}
		plan.waiting[rel] = true
		return 0, false
	}
	plan.spec, plan.fp = spec, hashOf(parts...)
	return plan, nil
}

func (p *pagesPlan) reset() {
	p.lost, p.waiting, p.kept = map[string]string{}, map[string]bool{}, map[string]int64{}
}

// take gives a plan made again in the same push what the first one learned.
func (p *pagesPlan) take(old *pagesPlan) {
	p.rec, p.marked, p.there, p.probe = old.rec, old.marked, old.there, old.probe
}

// differs reports whether something of old may no longer be public (a page, or
// what the settings showed of all of them), and whether the text of a page is
// another.
func (p *pagesPlan) differs(old *pagesPlan) (withdrawn, edited bool) {
	withdrawn = p.set != old.set
	for id, rev := range old.revs {
		now, ok := p.revs[id]
		withdrawn = withdrawn || !ok
		edited = edited || ok && now != rev
	}
	return withdrawn, edited
}

// maxAgain is how often a push begins anew because a text changed while it was
// sent: somebody who keeps writing must not hold it up for ever.
const maxAgain = 2

var (
	// errChanged: a page of the site that was about to go out is no longer public, or has another text.
	errChanged = errors.New("the site changed while it was sent")
	// errTargetGone: the space no longer publishes to the target.
	errTargetGone = errors.New("the target is no longer the space's")
)

// onSite reports whether the site has the attachment at rel already, as the
// record says the server wrote it, and it is not known to have changed since:
// its file then stays, untouched, while it cannot be had. When what it is now
// cannot be told (the clone of its repository is not open, its file cannot be
// read) it does not stay: replaced contents must not remain public. A table
// that is as old as the last fetch is what is known.
func (s *Service) onSite(ctx context.Context, id, rel string, rec map[string]store.PagesFile) (int64, bool) {
	f, ok := rec[assetSitePath(rel)]
	if !ok || f.Unsure {
		return 0, false
	}
	blob, size, ok := s.opt.Spaces.PublicAssetID(ctx, id, rel)
	if size < 0 {
		size = f.Size
	}
	return size, ok && blob == f.SHA
}

// keptGone reads the branch at the attachments that are to stay on it, each
// once in a push, and reports whether one is not there as the server wrote it.
func (s *Service) keptGone(ctx context.Context, id string, inst store.InstallOwner, users []string, g store.GithubTarget, plan *pagesPlan) (bool, error) {
	var rels, paths []string
	for rel := range plan.kept {
		if _, asked := plan.there[rel]; !asked {
			rels, paths = append(rels, rel), append(paths, assetSitePath(rel))
		}
	}
	if len(rels) == 0 {
		return false, nil
	}
	c, err := s.pagesClient(ctx, id, true, inst, users, g.Repo, nil)
	if err != nil {
		return false, err
	}
	owner, name, _ := strings.Cut(g.Repo, "/")
	have, err := readBranch(ctx, c, ghpages.Target{Owner: owner, Repo: name, Branch: g.Branch}, paths)
	if err != nil {
		return false, err
	}
	gone := false
	for i, rel := range rels {
		f, ok := have[paths[i]]
		plan.there[rel] = ok && f.SHA == plan.rec[paths[i]].SHA
		gone = gone || !plan.there[rel]
	}
	return gone, nil
}

// assetReadError is an attachment that could not be read when it was sent. Its
// words name nothing of the server.
type assetReadError struct {
	rel string
	err error
}

func (e *assetReadError) Error() string { return "An attachment could not be read at the moment." }
func (e *assetReadError) Unwrap() error { return e.err }

// assetReader reports what a read of an attachment fails with as that.
type assetReader struct {
	io.ReadCloser
	rel string
}

func (r assetReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = &assetReadError{r.rel, err}
	}
	return n, err
}

func domainPtr(d string) *string {
	if d == "" {
		return nil
	}
	return &d
}

// fit builds the site so that it fits what GitHub takes: an attachment larger
// than a file may be, or that would take the site past its limit, is left out
// (the pages that refer to it show its name as text), and when pages alone are
// too many the latest made public are left out. What is left out is said. A
// removal never goes through here: it is not blocked by size.
func (s *Service) fit(spec publish.SiteSpec) (*publish.Built, []leftItem) {
	var left []leftItem
	maxFile, limit := s.maxFile(), s.pagesMax()
	size := spec.AssetSize
	excluded := map[string]bool{}
	tooBig := map[string]bool{}
	spec.AssetSize = func(rel string) (int64, bool) {
		if excluded[rel] {
			return 0, false
		}
		n, ok := size(rel)
		if ok && n > maxFile {
			tooBig[rel] = true
			return 0, false
		}
		return n, ok
	}
	built := publish.BuildSite(spec)
	if built.Bytes > limit {
		var assets []publish.File
		for _, f := range built.Files {
			if f.Asset != "" {
				assets = append(assets, f)
			}
		}
		sort.Slice(assets, func(i, j int) bool { return assets[i].Size > assets[j].Size })
		total := built.Bytes
		for _, a := range assets {
			if total <= limit {
				break
			}
			excluded[a.Asset] = true
			total -= a.Size
			left = append(left, leftItem{Path: a.Path, Reason: "too_large"})
		}
		if len(excluded) > 0 {
			built = publish.BuildSite(spec)
		}
		for built.Bytes > limit && len(spec.Pages) > 0 {
			keep := len(spec.Pages) / 2
			for _, p := range spec.Pages[keep:] {
				left = append(left, leftItem{Path: p.Slug + "/index.html", Reason: "too_large"})
			}
			spec.Pages = spec.Pages[:keep]
			built = publish.BuildSite(spec)
		}
	}
	for rel := range tooBig {
		left = append(left, leftItem{Path: assetSitePath(rel), Reason: "too_large"})
	}
	sort.Slice(left, func(i, j int) bool { return left[i].Path < left[j].Path })
	return built, left
}

// assetSitePath is where an attachment would be in a pushed site.
func assetSitePath(rel string) string {
	if rest, ok := strings.CutPrefix(rel, "assets/"); ok {
		return "assets/" + rest
	}
	return "assets/~/" + rel
}

// pagesClient is GitHub with the first credential that can write to the
// repository; a removal may use the sealed copy the target holds (tg), after
// the ordinary ones failed.
func (s *Service) pagesClient(ctx context.Context, id string, live bool, inst store.InstallOwner, users []string, repo string, tg *store.PagesTarget) (*ghpages.Client, error) {
	owner, name, _ := strings.Cut(repo, "/")
	tok, err := s.opt.Pages.PushToken(ctx, id, live, inst, users, owner, name)
	if err != nil && tg != nil && tg.Sealed != "" {
		t2, serr := s.opt.Pages.SealedPushToken(ctx, tg.Repo, tg.Branch)
		var ce *gitstore.CredentialError
		switch {
		case serr == nil:
			tok, err = t2, nil
		case errors.As(serr, &ce) && ce.Offline:
			err = serr // it may work at the next try: that is what the removal waits for
			fallthrough
		default:
			s.log.Warn("the sealed copy of a connection could not be used", "repo", repo, "error", serr)
		}
	}
	if err != nil {
		return nil, err
	}
	return &ghpages.Client{API: s.opt.Pages.APIBase(), Token: tok, HTTP: s.opt.PagesHTTP, UserAgent: "PetalBook"}, nil
}

// pushTo pushes built (nil removes what rec lists) to the repository with the
// first credential that can write there, and, for a site, reads (and turns on)
// GitHub's Pages setting. A removal after the space is gone may use the sealed
// copy of a deleted person's connection that the target holds (tg), after the
// ordinary credentials failed. pending is given the record as it will be before the branch moves.
func (s *Service) pushTo(ctx context.Context, id string, live bool, inst store.InstallOwner, users []string, repo, branch string, built *publish.Built, rec map[string]ghpages.Recorded, settings bool, pending func(map[string]ghpages.Recorded) error, tg *store.PagesTarget) (ghpages.Result, *ghpages.PagesInfo, error) {
	c, err := s.pagesClient(ctx, id, live, inst, users, repo, tg)
	if err != nil {
		return ghpages.Result{}, nil, err
	}
	owner, name, _ := strings.Cut(repo, "/")
	t := ghpages.Target{Owner: owner, Repo: name, Branch: branch}
	res, err := ghpages.Push(ctx, c, t, built, ghpages.Options{Message: "Publish pages", Record: rec, MaxFile: s.maxFile(), Pending: pending,
		OpenAsset: func(rel string) (io.ReadCloser, error) {
			if s.opt.PagesReadFault != nil {
				if err := s.opt.PagesReadFault(rel); err != nil {
					return nil, &assetReadError{rel, err}
				}
			}
			f, _, _, err := s.opt.Spaces.OpenPublicAsset(ctx, id, rel)
			if err != nil {
				return nil, &assetReadError{rel, err}
			}
			return assetReader{f, rel}, nil
		}})
	if err != nil {
		return ghpages.Result{}, nil, err
	}
	if !settings {
		return res, nil, nil
	}
	info, err := ghpages.EnsurePages(ctx, c, t)
	if err != nil {
		// The site is pushed; the setting could not be read now.
		s.log.Warn("could not read GitHub's Pages setting after a push", "space", id, "error", err)
		info = ghpages.PagesInfo{State: ghpages.PagesUnknown}
	}
	return res, &info, nil
}

// removeFiles takes from a target what the record says the server wrote, and
// only that, only while the branch still holds it. A repository or branch that
// is gone has nothing left.
// A target that no space holds (orphan) is removed with what orphan does, under
// the target's lock, so that a space that takes it again meanwhile is not
// emptied: it is errTargetHeld then.
func (s *Service) removeFiles(ctx context.Context, repo, branch, spaceID string, live bool, inst store.InstallOwner, users []string, orphan func()) error {
	q := s.opt.Store.Q()
	done, err := s.begin(ctx, repo, branch)
	if err != nil {
		return err
	}
	defer done()
	if orphan != nil {
		holder, err := store.PagesTargetHolder(ctx, q, repo, branch)
		if err != nil {
			return err
		}
		if holder != "" {
			return errTargetHeld
		}
	}
	err = s.removeRecorded(ctx, repo, branch, spaceID, live, inst, users)
	if err == nil && orphan != nil {
		orphan()
	}
	return err
}

var errTargetHeld = errors.New("a space holds the target again")

func (s *Service) removeRecorded(ctx context.Context, repo, branch, spaceID string, live bool, inst store.InstallOwner, users []string) error {
	q := s.opt.Store.Q()
	rec, err := store.PagesFiles(ctx, q, repo, branch)
	if err != nil || len(rec) == 0 {
		return err
	}
	var tg *store.PagesTarget
	if t, err := store.GetPagesTarget(ctx, q, repo, branch); err == nil && !live {
		tg = &t
	}
	gone := func(err error) error {
		if ghpages.IsStatus(err, 404) {
			return store.SetPagesFiles(ctx, q, repo, branch, rec, nil)
		}
		return err
	}
	if unsure(rec) {
		c, err := s.pagesClient(ctx, spaceID, live, inst, users, repo, tg)
		if err != nil {
			return err
		}
		owner, name, _ := strings.Cut(repo, "/")
		now, err := s.settle(ctx, c, ghpages.Target{Owner: owner, Repo: name, Branch: branch}, rec)
		if err != nil {
			return gone(err)
		}
		if err := store.SetPagesFiles(ctx, q, repo, branch, rec, now); err != nil {
			return err
		}
		rec = now
	}
	res, _, err := s.pushTo(ctx, spaceID, live, inst, users, repo, branch, nil, fromFiles(rec), false, nil, tg)
	if err != nil {
		return gone(err)
	}
	return store.SetPagesFiles(ctx, q, repo, branch, rec, toFiles(res.Written))
}

// forgetPushed clears what the space's state says of a target whose files were removed.
func (s *Service) forgetPushed(ctx context.Context, id, repo, branch string) {
	q := s.opt.Store.Q()
	st, err := store.GetPagesPush(ctx, q, id)
	if err != nil || !strings.EqualFold(st.Repo, repo) || st.Branch != branch {
		return
	}
	s.stopWaiting(id)
	st = store.PagesPush{SpaceID: id}
	if err := store.PutPagesPush(ctx, q, st); err != nil {
		s.log.Warn("could not store the state of a space's GitHub Pages pushes", "space", id, "error", err)
	}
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
	// The text of any other error may name a path of the server or be Git's:
	// the log has it.
	return "unavailable", "The pages could not be pushed; it is tried again.", 0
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
	// NotPublished are the paths the last push left out (a path that is not the
	// server's, one changed since it wrote it, one too large, an attachment
	// that is lost or could not be read), with the page
	// each is of when it is one.
	NotPublished []PagesLeftOut
}

// PagesLeftOut is a path left out of a push.
type PagesLeftOut struct {
	Path, Reason string
	// PageID and Title name the page it is the page of ("" for none).
	PageID, Title string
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
	if st.LeftOut != "" {
		var items []leftItem
		if json.Unmarshal([]byte(st.LeftOut), &items) == nil {
			slugs := map[string]PagesLeftOut{}
			if rows, err := store.PublicPages(ctx, q, id); err == nil {
				for _, r := range rows {
					slugs[r.Slug+"/index.html"] = PagesLeftOut{PageID: r.PageID}
				}
			}
			for _, it := range items {
				lo := slugs[it.Path]
				lo.Path, lo.Reason = it.Path, it.Reason
				out.NotPublished = append(out.NotPublished, lo)
			}
			s.titlesOf(ctx, id, out.NotPublished)
		}
	}
	s.mu.Lock()
	if c := s.ctl[id]; c != nil {
		switch {
		case c.running:
			out.State = "pushing"
		case c.timer != nil || c.retry != nil || c.wait != nil:
			out.State = "waiting"
		}
	}
	s.mu.Unlock()
	return out, nil
}

// titlesOf fills in the titles of the pages a list names.
func (s *Service) titlesOf(ctx context.Context, id string, l []PagesLeftOut) {
	var ids []string
	for _, it := range l {
		if it.PageID != "" {
			ids = append(ids, it.PageID)
		}
	}
	if len(ids) == 0 {
		return
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, id)
	if err != nil {
		return
	}
	defer release()
	sums, err := sp.Summaries(ids)
	if err != nil {
		return
	}
	for i := range l {
		if sm, ok := sums[l[i].PageID]; ok {
			l[i].Title = sm.Label
		}
	}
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

// PublishNow asks for a push now, whatever was pushed last: ErrNoTarget for a
// space that has none on. What does not fit is left out and said, not refused.
func (s *Service) PublishNow(ctx context.Context, id string) error {
	site, err := store.PublishOfSpace(ctx, s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !s.pushes(ctx, site.Tenant, site.PublishRow, site.Off) {
		return ErrNoTarget
	}
	if err != nil {
		return err
	}
	s.PagesForce(ctx, id)
	return nil
}

func (s *Service) pagesMax() int64 {
	if s.opt.PagesMaxBytes > 0 {
		return s.opt.PagesMaxBytes
	}
	return ghpages.MaxSiteBytes
}
