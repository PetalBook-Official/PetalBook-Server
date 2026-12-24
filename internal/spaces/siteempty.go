package spaces

// The repositories in the site's storage organisation the server should delete
// and could not (storage_target_repos, "waiting"): the GitHub App's
// installation has no Administration permission, or GitHub failed. Each is
// looked at when it is due, by the permission the installation has then:
//
//   - with Administration it is deleted, under the rules of deleteSiteRepo;
//   - without, its content is taken away once, and it stays on the list the
//     site's administrators see until somebody has deleted it on GitHub.
//
// Taking the content away cannot be undone either. Before it, and before a
// waiting repository is deleted, lookSiteRepo and sameRepo ask GitHub what is
// there: the repository with the recorded id, in the account with the recorded
// id, made by this server, and naming the space the record names; and no space,
// live or in the recycle bin, may have anything to do with it. Where one of
// these fails the repository is not touched, it goes on waiting and the list
// says why: only a space that has the repository, by its id, takes it off the
// list.

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// Why a waiting repository was neither deleted nor emptied.
const (
	waitUnavailable  = "unavailable"   // GitHub failed, or limits the server: tried again
	waitNotInstalled = "not_installed" // the App is not installed in the organisation any more: ends once it is again and the organisation is set as the site's target again
	waitProtected    = "protected"     // a branch or tag is protected
	waitNoPermission = "no_permission" // the installation has no write permission on contents
	waitUnreachable  = "unreachable"   // gone, or not among the repositories chosen for the installation
	waitMoved        = "moved"         // it is in another organisation
	waitNotOurs      = "not_ours"      // its description is not one this server writes
	waitOtherSpace   = "other_space"   // it does not say it is of the space it was recorded for
	waitChanged      = "changed"       // it was emptied, and has content again
	waitInUse        = "in_use"        // a space here may need it, and does not name its id
)

const (
	// waitLookEvery is how often a repository that only a person can help with is
	// looked at.
	waitLookEvery = 24 * time.Hour
	// waitFirstRetry is the first pause after a failure; it doubles up to
	// waitLookEvery.
	waitFirstRetry = time.Hour
	// waitLooks is the most looked at in one round.
	waitLooks = 50
	// emptyTimeout bounds what is done with one.
	emptyTimeout = 5 * time.Minute
)

// emptiedPrefix begins the message of the commit an emptied repository is on.
const emptiedPrefix = "PetalBook: the content was removed: space "

// emptiedMessage is true of a space that was deleted and of one that moved.
func emptiedMessage(spaceID string) string {
	return emptiedPrefix + spaceID + " is no longer stored here"
}

func waitPause(tries int) time.Duration {
	d := waitFirstRetry
	for ; tries > 0 && d < waitLookEvery; tries-- {
		d *= 2
	}
	return min(d, waitLookEvery)
}

// tendWaiting sees to the waiting repositories that are due, and reports how
// many it deleted. One that fails holds up no other.
func (m *Manager) tendWaiting(ctx context.Context) (int, error) {
	due, err := store.ListWaitingReposDue(ctx, m.opt.Store.Q(), m.opt.Now(), waitLooks)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range due {
		deleted, err := m.tendWaitingRepo(ctx, r, false)
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		if err != nil {
			m.log.Warn("could not see to a repository that waits in the site's organization", "repo", r.FullName, "error", err)
		}
		if deleted {
			n++
		}
	}
	return n, nil
}

// tendWaitingOfSpace sees to a purged space's repositories right after the purge.
func (m *Manager) tendWaitingOfSpace(ctx context.Context, spaceID string) {
	all, err := store.ListWaitingRepos(ctx, m.opt.Store.Q())
	for _, r := range all {
		if r.SpaceID != spaceID || r.Why != whyPurged || err != nil {
			continue
		}
		_, err = m.tendWaitingRepo(ctx, r, false)
	}
	if err != nil && ctx.Err() == nil {
		m.log.Warn("could not see to a purged space's repositories in the site's organization; the sweep does", "space", spaceID, "error", err)
	}
}

// LookAtWaiting is what an administrator's check of the site's target does with
// the waiting repositories: entries of ones that are gone go, and what the
// installation may delete now is deleted. The rest is due for the next round,
// which empties; a request does not wait for that.
func (m *Manager) LookAtWaiting(ctx context.Context) error {
	if m.single != nil {
		return nil
	}
	all, err := store.ListWaitingRepos(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, r := range all {
		if bounded.Err() != nil {
			break // the rounds look at the rest
		}
		if _, err := m.tendWaitingRepo(bounded, r, true); err != nil && bounded.Err() == nil {
			return err
		}
	}
	return ctx.Err()
}

// WaitingRepo is an entry of the list for the site's administrators.
type WaitingRepo struct {
	store.SiteRepo
	URL string
}

// WaitingRepos is the list of repositories that wait to be deleted.
func (m *Manager) WaitingRepos(ctx context.Context) ([]WaitingRepo, error) {
	q := m.opt.Store.Q()
	all, err := store.ListWaitingRepos(ctx, q)
	if err != nil {
		return nil, err
	}
	var out []WaitingRepo
	for _, r := range all {
		w := WaitingRepo{SiteRepo: r}
		if t, err := store.GetStorageTarget(ctx, q, r.TargetID); err == nil {
			if p, err := m.provider(t.ProviderID); err == nil {
				if owner, name, ok := strings.Cut(r.FullName, "/"); ok {
					w.URL = strings.TrimSuffix(p.RepoURL(owner, name), ".git")
				}
			}
		}
		out = append(out, w)
	}
	return out, nil
}

// tendWaitingRepo sees to one waiting repository. An error is the server's own;
// what GitHub answers is recorded with the repository. asked is an
// administrator's check: nothing is emptied in it.
func (m *Manager) tendWaitingRepo(ctx context.Context, r store.SiteRepo, asked bool) (deleted bool, err error) {
	if !asked {
		m.waitMu.Lock()
	} else if !m.waitMu.TryLock() {
		return false, nil // a round is at it, and a request does not wait
	}
	defer m.waitMu.Unlock()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	q := m.opt.Store.Q()
	now, err := store.WaitingRepo(ctx, q, r.TargetID, r.RepoID) // the list may be old
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r = *now
	wait := func(reason string, tries int, pause time.Duration) error {
		return store.WaitRepo(context.WithoutCancel(ctx), q, r, r.Why, r.TenantID, reason, tries, r.BehindAt, m.opt.Now().Add(pause))
	}
	var t store.StorageTarget
	failed := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reason := waitReason(err)
		if reason == waitUnavailable && t.StateError == store.TargetNotInstalled {
			reason = waitNotInstalled
		}
		m.log.Warn("could not see to a repository that waits in the site's organization; tried again later", "repo", r.FullName, "error", err)
		return wait(reason, r.Tries+1, waitPause(r.Tries))
	}
	if t, err = store.GetStorageTarget(ctx, q, r.TargetID); err != nil {
		return false, err
	}
	so, err := m.siteOrg(t.ProviderID)
	if err != nil {
		return false, failed(err)
	}
	if t.Owner != store.SiteOwner || !m.githubProvider(t.ProviderID) {
		return false, nil
	}
	if r.Why != whyMovedOut {
		// The purge that left it waiting may not be over.
		if busy, err := store.SpaceItemBusy(ctx, q, r.SpaceID); err != nil || busy {
			return false, err
		}
	}
	has, err := store.SiteRepoPointedTo(ctx, q, r, "", "", "")
	switch {
	case err != nil:
		return false, err
	case has == store.PointedByID:
		return false, store.ReleaseBehindRepo(ctx, q, r.TargetID, r.RepoID)
	}
	if err := m.takeOutbound(ctx, r.TenantID); err != nil {
		return false, wait(r.Reason, r.Tries, 10*time.Minute)
	}
	wctx, cancel := context.WithTimeout(ctx, emptyTimeout)
	defer cancel()
	look, plan, ours, err := m.lookSiteRepo(wctx, so, t, &r)
	switch {
	case err != nil:
		return false, failed(err)
	case look.Gone && look.Unsure && (!asked || r.EmptiedAt.IsZero()):
		// Its content may be there still, out of the installation's reach.
		return false, wait(waitUnreachable, 0, waitLookEvery)
	case look.Gone:
		if err := store.ForgetTargetRepo(context.WithoutCancel(ctx), q, r.TargetID, r.RepoID); err != nil {
			return false, err
		}
		if r.EmptiedAt.IsZero() {
			// Somebody deleted it, or took it to another account with all it has.
			m.auditSiteRepo(ctx, "space_repo_gone", r, r.TenantID, r.Why)
		}
		return false, nil
	case !ours:
		return false, wait(waitMoved, 0, waitLookEvery)
	}
	switch reason, err := m.mayBeNeeded(ctx, t, r); {
	case err != nil:
		return false, err
	case reason != "":
		return false, wait(reason, 0, waitLookEvery)
	}
	if !look.Administration && !r.EmptiedAt.IsZero() {
		return false, wait("", 0, waitLookEvery) // what was emptied is not touched again
	}
	blank, reason, err := m.sameRepo(wctx, so, plan, r, look)
	switch {
	case err != nil:
		return false, failed(err)
	case reason != "":
		return false, wait(reason, 0, waitLookEvery)
	}
	if look.Administration {
		deleted, err := m.deleteSiteRepo(wctx, r, r.TenantID, "", "", r.Why)
		switch {
		case err != nil:
			return false, failed(err)
		case !deleted:
			return false, store.ReleaseBehindRepo(ctx, q, r.TargetID, r.RepoID)
		}
		return true, nil
	}
	if !blank {
		if asked {
			return false, wait(r.Reason, r.Tries, 0)
		}
		// GitHub took its time: the last look at who may need it.
		switch reason, err := m.mayBeNeeded(ctx, t, r); {
		case err != nil:
			return false, err
		case reason != "":
			return false, wait(reason, 0, waitLookEvery)
		}
		if err := so.EmptyOrgRepo(wctx, plan, look.Repo, emptiedMessage(r.SpaceID)); err != nil {
			return false, failed(err)
		}
	}
	first, err := store.EmptiedRepo(context.WithoutCancel(ctx), q, r.TargetID, r.RepoID, m.opt.Now())
	if err != nil {
		return false, err
	}
	if first {
		m.auditSiteRepo(ctx, "space_repo_emptied", r, r.TenantID, r.Why)
	}
	return false, wait("", 0, waitLookEvery)
}

// mayBeNeeded says why a waiting repository is left alone for the sake of a
// space on this server ("" when nothing here has to do with it): a space points
// to it, or the space that was purged is here again, live or in the recycle bin.
func (m *Manager) mayBeNeeded(ctx context.Context, t store.StorageTarget, r store.SiteRepo) (string, error) {
	q := m.opt.Store.Q()
	if r.SpaceID == "" {
		return waitOtherSpace, nil
	}
	if r.Why != whyMovedOut {
		if known, err := store.SpaceKnown(ctx, q, r.SpaceID); err != nil || known {
			return waitInUse, err
		}
	}
	url, err := m.repoURL(t, r)
	if err != nil {
		return "", err
	}
	pointed, err := store.SiteRepoPointedTo(ctx, q, r, url, "", "")
	if err != nil || pointed != store.NotPointed {
		return waitInUse, err // one that names its id takes it off the list at the next look
	}
	return "", nil
}

// sameRepo compares what a repository of the site's account says of itself with
// the record; reason is "" when all of
// it matches. blank is a repository with nothing in it: it was emptied, or
// nothing was ever pushed there.
func (m *Manager) sameRepo(ctx context.Context, so connections.SiteOrg, plan *connections.Plan, r store.SiteRepo, look *connections.RepoLook) (blank bool, reason string, err error) {
	said, ok := identityOfDescription(look.Description)
	if !ok || said.assets != (r.Role == store.RoleAssets) {
		return false, waitNotOurs, nil
	}
	head, err := so.OrgRepoHead(ctx, plan, look.Repo)
	if err != nil {
		return false, "", err
	}
	if head.None && !head.Others {
		return true, "", nil
	}
	if head.Blank && head.Message == emptiedMessage(r.SpaceID) {
		if head.Others {
			return false, waitChanged, nil
		}
		return true, "", nil
	}
	if !r.EmptiedAt.IsZero() {
		return false, waitChanged, nil
	}
	if r.Role == store.RoleAssets {
		// It has no file that names its space: the record does. Its description is of
		// a try that failed when that try's repository was used again; one that names
		// a space this server has is another matter.
		if said.spaceID != r.SpaceID {
			if known, err := store.SpaceKnown(ctx, m.opt.Store.Q(), said.spaceID); err != nil || known {
				return false, waitOtherSpace, err
			}
		}
		return false, "", nil
	}
	b, err := so.ReadRepoFile(ctx, plan, look.Repo, spaceFile)
	if err != nil {
		return false, "", err
	}
	var y spaceYML
	if yaml.Unmarshal(b, &y) != nil || y.ID != r.SpaceID {
		return false, waitOtherSpace, nil
	}
	return false, "", nil
}

func waitReason(err error) string {
	var ce *connections.Error
	switch {
	case errors.Is(err, errSiteRepoRefused):
		return waitMoved
	case errors.Is(err, errSiteRepoInUse):
		return waitInUse
	case errors.Is(err, errSiteRepoGone):
		return waitUnreachable
	case errors.Is(err, errNoAdministration):
		return ""
	case errors.As(err, &ce):
		switch ce.Code {
		case connections.CodeRefRefused:
			return waitProtected
		case connections.CodeMissingPermission:
			return waitNoPermission
		case connections.CodeAppNotInstalled:
			return waitNotInstalled
		}
	}
	return waitUnavailable
}
