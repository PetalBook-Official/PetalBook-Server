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
// waiting repository is deleted, sameRepo asks GitHub what is there: the
// repository with the recorded id, in the site's organisation, made by this
// server, and naming the space the record names; and no space, live or in the
// recycle bin, may have anything to do with it. Where one of these fails the
// repository is not touched, and the list says why.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// Why a waiting repository was neither deleted nor emptied.
const (
	waitUnavailable  = "unavailable"   // GitHub failed, or limits the server: tried again
	waitProtected    = "protected"     // a branch or tag is protected
	waitNoPermission = "no_permission" // the installation has no write permission on contents
	waitUnreachable  = "unreachable"   // gone, or not among the repositories chosen for the installation
	waitMoved        = "moved"         // it is in another organisation
	waitNotOurs      = "not_ours"      // its description is not one this server writes
	waitOtherSpace   = "other_space"   // it does not say it is of the space it was recorded for
	waitChanged      = "changed"       // it was emptied, and has content again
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

func emptiedMessage(spaceID string) string { return emptiedPrefix + spaceID + " was deleted" }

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
	failed := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.log.Warn("could not see to a repository that waits in the site's organization; tried again later", "repo", r.FullName, "error", err)
		return wait(waitReason(err), r.Tries+1, waitPause(r.Tries))
	}
	t, err := store.GetStorageTarget(ctx, q, r.TargetID)
	if err != nil {
		return false, err
	}
	so, err := m.siteOrg(t.ProviderID)
	if err != nil {
		return false, failed(err)
	}
	free, err := m.nobodysRepo(ctx, r)
	switch {
	case errors.Is(err, errItemBusy):
		return false, nil
	case err != nil:
		return false, err
	case !free:
		return false, store.ReleaseBehindRepo(ctx, q, r.TargetID, r.RepoID)
	}
	if err := m.takeOutbound(ctx, r.TenantID); err != nil {
		return false, wait(r.Reason, r.Tries, 10*time.Minute)
	}
	wctx, cancel := context.WithTimeout(ctx, emptyTimeout)
	defer cancel()
	plan := sitePlan(t)
	look, err := so.LookRepo(wctx, plan, r.RepoID)
	if err != nil {
		return false, failed(err)
	}
	if look.Gone {
		if look.Unsure && !asked {
			return false, wait(waitUnreachable, 0, waitLookEvery)
		}
		return false, store.ForgetTargetRepo(ctx, q, r.TargetID, r.RepoID)
	}
	if !look.Administration && !r.EmptiedAt.IsZero() {
		return false, wait("", 0, waitLookEvery) // what was emptied is not touched again
	}
	blank, reason, err := m.sameRepo(wctx, so, plan, t, r, look)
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
		if free, err := m.nobodysRepo(ctx, r); err != nil || !free {
			return false, err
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

// errItemBusy: the purge that left the repository waiting is not over.
var errItemBusy = errors.New("the space's item in the recycle bin is not at rest")

// nobodysRepo says whether nothing on this server has to do with a waiting
// repository any more: no space follows it, and one that was purged is neither
// live nor in the recycle bin.
func (m *Manager) nobodysRepo(ctx context.Context, r store.SiteRepo) (bool, error) {
	q := m.opt.Store.Q()
	t, err := store.GetStorageTarget(ctx, q, r.TargetID)
	if err != nil {
		return false, err
	}
	owner, name, ok := strings.Cut(r.FullName, "/")
	if t.Owner != store.SiteOwner || !m.githubProvider(t.ProviderID) || !ok || !strings.EqualFold(owner, t.Namespace) || r.SpaceID == "" {
		return false, nil
	}
	if r.Why != whyMovedOut {
		busy, err := store.SpaceItemBusy(ctx, q, r.SpaceID)
		if err != nil {
			return false, err
		}
		if busy {
			return false, errItemBusy
		}
		if known, err := store.SpaceKnown(ctx, q, r.SpaceID); err != nil || known {
			return false, err
		}
	}
	p, err := m.provider(t.ProviderID)
	if err != nil {
		return false, err
	}
	pointed, err := store.SiteRepoPointedTo(ctx, q, r, p.RepoURL(owner, name), "", "")
	return !pointed && err == nil, err
}

// sameRepo compares what GitHub has with the record; reason is "" when all of
// it matches. blank is a repository with nothing in it: it was emptied, or
// nothing was ever pushed there.
func (m *Manager) sameRepo(ctx context.Context, so connections.SiteOrg, plan *connections.Plan, t store.StorageTarget, r store.SiteRepo, look *connections.RepoLook) (blank bool, reason string, err error) {
	if look.Repo == nil || look.Repo.ID != r.RepoID || !strings.EqualFold(look.Repo.Owner, t.Namespace) ||
		t.NamespaceID != "" && strconv.FormatInt(look.OwnerID, 10) != t.NamespaceID {
		return false, waitMoved, nil
	}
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
	if errors.As(err, &ce) {
		switch ce.Code {
		case connections.CodeRefRefused:
			return waitProtected
		case connections.CodeMissingPermission:
			return waitNoPermission
		}
	}
	return waitUnavailable
}
