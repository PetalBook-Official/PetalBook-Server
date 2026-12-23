package spaces

// What the server does with the repositories of the site's storage
// organisation. Unlike a tenant's target or a person's own remote, where the
// server never touches a repository, this organisation is the server's to
// manage (docs/api.md "The site's storage organisation"):
//
//   - purging a space in the recycle bin deletes its repositories there;
//   - a space that moved out of "site" leaves its repositories, recorded as
//     left behind, and a sweep deletes them once recycle.days have passed;
//   - where the installation may not delete repositories, or a deletion fails,
//     the repository waits: it is emptied and listed for an administrator
//     (siteempty.go);
//   - the size of a space's repositories is read there in the background, a
//     repository at a time, for the quota.
//
// Deleting a repository is the one thing here that cannot be undone, so every
// deletion goes through deleteSiteRepo and its rules, in this order, and none
// is skipped: the repository is recorded at a target the site owns; GitHub,
// asked by the repository's id, says it is in the account of that target, by the
// account's id (names change, and may be another's by now); nothing else points
// to it (no live space's remote, no repository kept for another space, no space
// in the recycle bin); only then is it deleted, and audited.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// The reasons recorded with the deletion of a repository (space_repo_deleted).
const (
	whyPurged   = "purged"    // its space was purged
	whyMovedOut = "moved_out" // its space moved out of the site's organisation, and recycle.days passed
)

// errNoAdministration: the installation may not delete repositories now.
var errNoAdministration = errors.New("the GitHub App's installation has no Administration permission")

var (
	// errSiteRepoRefused: the repository is not one the server may delete.
	errSiteRepoRefused = errors.New("the repository is not one the server may delete")
	// errSiteRepoInUse: a space may need it, by its address or by records that
	// cannot be read.
	errSiteRepoInUse = errors.New("a space on this server may need the repository")
	// errSiteRepoRenamed: it is called something else than was recorded.
	errSiteRepoRenamed = errors.New("the repository has another name than was recorded")
	// errSiteRepoGone: GitHub does not show it.
	errSiteRepoGone = errors.New("the repository is not there, or the installation does not reach it")
)

// siteOrg is the provider's calls for the site's organisation.
func (m *Manager) siteOrg(providerID string) (connections.SiteOrg, error) {
	p, err := m.provider(providerID)
	if err != nil {
		return nil, err
	}
	so, ok := p.(connections.SiteOrg)
	if !ok {
		return nil, fmt.Errorf("the %s connection cannot manage the site's storage organization", providerID)
	}
	return so, nil
}

// sitePlan is the plan through which the site's organisation is reached: its
// owner is the target's organisation, whatever else a request says.
func sitePlan(t store.StorageTarget) *connections.Plan {
	return &connections.Plan{Owner: t.Namespace, Org: t.Namespace, Via: connections.ViaApp, InstallationID: t.InstallationID}
}

// lookSiteRepo asks GitHub about a repository of the site's organisation by its
// id. ours says whether it is there and in the target's account, by the
// account's id. Then plan is the one to reach it with, whatever the
// organisation is called by now, and the name it has now is recorded, in r too.
func (m *Manager) lookSiteRepo(ctx context.Context, so connections.SiteOrg, t store.StorageTarget, r *store.SiteRepo) (look *connections.RepoLook, plan *connections.Plan, ours bool, err error) {
	plan = sitePlan(t)
	look, err = so.LookRepo(ctx, plan, r.RepoID)
	if err != nil || look.Repo == nil || look.Repo.ID != r.RepoID || t.NamespaceID == "" || strconv.FormatInt(look.OwnerID, 10) != t.NamespaceID {
		return look, plan, false, err
	}
	plan.Owner, plan.Org = look.Repo.Owner, look.Repo.Owner
	if look.Repo.FullName != r.FullName {
		if err := store.RenameTargetRepo(ctx, m.opt.Store.Q(), r.TargetID, r.RepoID, look.Repo.FullName); err != nil {
			return look, plan, false, err
		}
		r.FullName = look.Repo.FullName
	}
	return look, plan, true, nil
}

// repoURL is the address of a repository of the target now.
func (m *Manager) repoURL(t store.StorageTarget, r store.SiteRepo) (string, error) {
	p, err := m.provider(t.ProviderID)
	if err != nil {
		return "", err
	}
	owner, name, _ := strings.Cut(r.FullName, "/")
	return p.RepoURL(owner, name), nil
}

// deleteSiteRepo deletes one repository of the site's organisation, after the
// rules above. deleted is false with no error when a space has it, by its id;
// an error is a refusal (errSiteRepoRefused, errSiteRepoInUse), errSiteRepoRenamed, errSiteRepoGone,
// errNoAdministration, or a failure to reach the provider. exceptSpace and
// exceptItem are the space being purged and its recycle item (their own records
// do not point to it); a sweep gives neither.
func (m *Manager) deleteSiteRepo(ctx context.Context, repo store.SiteRepo, tenantID, exceptSpace, exceptItem, why string) (deleted bool, err error) {
	q := m.opt.Store.Q()
	// 1. A target the site owns, read again (the list that gave the repository
	// may be old), in the provider's own kind.
	t, err := store.GetStorageTarget(ctx, q, repo.TargetID)
	if err != nil {
		return false, err
	}
	if t.Owner != store.SiteOwner || !m.githubProvider(t.ProviderID) {
		return false, fmt.Errorf("%w: it is not at a target of the site", errSiteRepoRefused)
	}
	pointed, err := store.SiteRepoPointedTo(ctx, q, repo, "", exceptSpace, exceptItem)
	if err != nil || pointed == store.PointedByID {
		return false, err
	}
	// 2. In the target's account.
	so, err := m.siteOrg(t.ProviderID)
	if err != nil {
		return false, err
	}
	if err := m.takeOutbound(ctx, tenantID); err != nil {
		return false, err
	}
	was := repo.FullName
	look, plan, ours, err := m.lookSiteRepo(ctx, so, t, &repo)
	switch {
	case err != nil:
		return false, err
	case look.Gone:
		return false, errSiteRepoGone
	case !ours:
		return false, fmt.Errorf("%w: %s is not in the account of the target", errSiteRepoRefused, repo.FullName)
	case !strings.EqualFold(was, repo.FullName):
		// The id is the recorded one, and something happened to it: it waits, and
		// goes once it says itself which space it is of (sameRepo).
		return false, errSiteRepoRenamed
	}
	// 3. Nothing points to it, by its id or by the address it has now.
	url, err := m.repoURL(t, repo)
	if err != nil {
		return false, err
	}
	switch pointed, err = store.SiteRepoPointedTo(ctx, q, repo, url, exceptSpace, exceptItem); {
	case err != nil || pointed == store.PointedByID:
		return false, err
	case pointed != store.NotPointed:
		return false, errSiteRepoInUse
	}
	// 4. The provider deletes it by its id, and only in the organisation.
	if !look.Administration {
		return false, errNoAdministration
	}
	if err := so.DeleteOrgRepo(ctx, plan, look.Repo); err != nil {
		return false, err
	}
	if err := store.ForgetTargetRepo(ctx, q, repo.TargetID, repo.RepoID); err != nil {
		m.log.Warn("could not forget a repository deleted from the site's organization", "repo", repo.FullName, "error", err)
	}
	m.auditSiteRepo(ctx, "space_repo_deleted", repo, tenantID, why)
	return true, nil
}

func (m *Manager) auditSiteRepo(ctx context.Context, kind string, repo store.SiteRepo, tenantID, why string) {
	detail, _ := json.Marshal(map[string]any{"space": repo.SpaceID, "repository": repo.FullName, "why": why})
	now := m.opt.Now()
	row := store.AuditRow{ID: store.NewAuditID(now), At: now.UTC(), Kind: kind, Detail: string(detail), TenantID: tenantID}
	if err := store.InsertAudit(context.WithoutCancel(ctx), m.opt.Store.Q(), []store.AuditRow{row}); err != nil {
		m.log.Warn("could not write an audit row", "kind", kind, "error", err)
	}
}

// deleteSiteReposOfPurge deletes the repositories a purged space had in the
// site's organisation, with what moves of it made there and did not hand to it
// (the first step of what a purge does with them; the records of the ones a
// tenant's target holds are only released, never deleted). A repository that is
// not deleted now, for whatever reason, waits from now on, due at once
// (siteempty.go), and the purge is not held up; one that a space has is let go.
func (m *Manager) deleteSiteReposOfPurge(ctx context.Context, it *store.RecycleItem) error {
	q := m.opt.Store.Q()
	repos, err := store.ListSitePurgeRepos(ctx, q, it.SpaceID)
	if err != nil {
		return err
	}
	for _, r := range repos {
		deleted, err := m.deleteSiteRepo(ctx, r, it.TenantID, it.SpaceID, it.ID, whyPurged)
		switch {
		case err == nil && !deleted && r.State != store.TargetRepoUsed: // a used one is released with the space's others
			if rerr := store.ReleaseBehindRepo(ctx, q, r.TargetID, r.RepoID); rerr != nil {
				return rerr
			}
		case err == nil:
		case ctx.Err() != nil:
			return ctx.Err()
		default:
			m.noteNotDeleted(r, err)
			now := m.opt.Now()
			if werr := store.WaitRepo(ctx, q, r, whyPurged, it.TenantID, "", 0, now, now); werr != nil {
				return werr
			}
		}
	}
	return nil
}

// sweepBehindLimit is the most repositories one round of the sweep deletes.
const sweepBehindLimit = 50

// SweepSiteRepos deletes the repositories that moves out of "site" left behind
// more than recycle.days ago, under the rules of deleteSiteRepo (a repository a
// space has is kept, and recorded as released), and sees to the ones that wait. It reports how many it deleted. Nothing is deleted while the setting cannot be read.
func (m *Manager) SweepSiteRepos(ctx context.Context) (int, error) {
	if m.single != nil {
		return 0, nil
	}
	days, err := m.purgeDays(ctx)
	if err != nil {
		return 0, err
	}
	q := m.opt.Store.Q()
	due, err := store.ListBehindRepos(ctx, q, m.opt.Now().Add(-time.Duration(days)*24*time.Hour), sweepBehindLimit)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range due {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		tenant, err := store.SpaceTenantAny(ctx, q, r.SpaceID)
		if err != nil {
			return n, err
		}
		deleted, err := m.deleteSiteRepo(ctx, r, tenant, "", "", whyMovedOut)
		switch {
		case err == nil && deleted:
			n++
		case err == nil:
			// A space has it now: it is no longer the server's to delete.
			if rerr := store.ReleaseBehindRepo(ctx, q, r.TargetID, r.RepoID); rerr != nil {
				return n, rerr
			}
		case ctx.Err() != nil:
			return n, ctx.Err()
		default:
			m.noteNotDeleted(r, err)
			now := m.opt.Now()
			if werr := store.WaitRepo(ctx, q, r, whyMovedOut, tenant, "", 0, now, now); werr != nil {
				return n, werr
			}
		}
	}
	deleted, err := m.tendWaiting(ctx)
	return n + deleted, err
}

func (m *Manager) noteNotDeleted(r store.SiteRepo, err error) {
	if errors.Is(err, errNoAdministration) {
		m.log.Info("a repository in the site's organization waits for an administrator to delete it", "repo", r.FullName)
		return
	}
	m.log.Warn("could not delete a repository from the site's organization; tried again later", "repo", r.FullName, "error", err)
}

// --- the size ----------------------------------------------------------------------------

// measureSite reads the size GitHub reports for the repositories of a space in
// the site's organisation (the content's and the attachments'), one request for
// each, and stores the sum as what the quotas count. It is the background
// sizer's step for a space whose location is "site"; the repositories are never
// downloaded. false when the space is not at the site (the sizer measures it as
// usual). A failure leaves the size as it was.
func (m *Manager) measureSite(ctx context.Context, id string) (handled bool, err error) {
	q := m.opt.Store.Q()
	loc, err := store.SpaceLocation(ctx, q, id)
	if err != nil {
		return false, err
	}
	if loc != store.LocationSite {
		return false, nil
	}
	repos, err := store.ListSiteSpaceRepos(ctx, q, id)
	if err != nil {
		return true, err
	}
	tenant, _, err := store.SpaceOwnership(ctx, q, id)
	if err != nil {
		return true, err
	}
	var total int64
	for _, r := range repos {
		t, err := store.GetStorageTarget(ctx, q, r.TargetID)
		if err != nil {
			return true, err
		}
		so, err := m.siteOrg(t.ProviderID)
		if err != nil {
			return true, err
		}
		if err := m.takeOutbound(ctx, tenant); err != nil {
			return true, err
		}
		owner, name, _ := strings.Cut(r.FullName, "/")
		n, err := so.OrgRepoBytes(ctx, sitePlan(t), &connections.Repo{ID: r.RepoID, Owner: owner, Name: name, FullName: r.FullName})
		if err != nil {
			return true, err
		}
		total += n
	}
	touched, _, err := m.opt.Store.SetSiteSpaceSize(context.WithoutCancel(ctx), id, total, m.opt.Now())
	if err != nil {
		return true, err
	}
	if m.quota.usage != nil {
		m.quota.usage(context.WithoutCancel(ctx), UsageEvent{Touched: []store.Touched{touched}})
	}
	return true, nil
}
