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
// is skipped: the repository is recorded at a target the site owns; it is in
// that target's organisation (by the name it was recorded with, and again by
// the provider, which finds it by its id); nothing else points to it (no live
// space's remote, no repository kept for another space, no space in the
// recycle bin); only then is it deleted, and audited.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// errSiteRepoRefused: the repository is not one the server may delete.
var errSiteRepoRefused = errors.New("the repository is not one the server may delete")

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

// deleteSiteRepo deletes one repository of the site's organisation, after the
// rules above. deleted is false with no error when a rule keeps it (something
// points to it); an error is a refusal (errSiteRepoRefused: the repository is not
// the site's), errNoAdministration, or a failure to reach the provider.
// exceptSpace and exceptItem are the space being purged and its recycle item
// (their own records do not point to it); a sweep gives neither.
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
	// 2. In the target's organisation, by the name it was recorded with.
	owner, name, ok := strings.Cut(repo.FullName, "/")
	if !ok || name == "" || !strings.EqualFold(owner, t.Namespace) {
		return false, fmt.Errorf("%w: %s is not in %s", errSiteRepoRefused, repo.FullName, t.Namespace)
	}
	// 3. Nothing points to it.
	url := ""
	if p, err := m.provider(t.ProviderID); err == nil {
		url = p.RepoURL(owner, name)
	}
	pointed, err := store.SiteRepoPointedTo(ctx, q, repo, url, exceptSpace, exceptItem)
	if err != nil {
		return false, err
	}
	if pointed {
		return false, nil
	}
	// 4. The provider deletes it by its id, and only in the organisation.
	so, err := m.siteOrg(t.ProviderID)
	if err != nil {
		return false, err
	}
	if err := m.takeOutbound(ctx, tenantID); err != nil {
		return false, err
	}
	look, err := so.LookRepo(ctx, sitePlan(t), repo.RepoID)
	if err != nil {
		return false, err
	}
	if !look.Administration {
		return false, errNoAdministration
	}
	if err := so.DeleteOrgRepo(ctx, sitePlan(t), &connections.Repo{ID: repo.RepoID, Owner: owner, Name: name, FullName: repo.FullName}); err != nil {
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
// site's organisation (the first step of what a purge does with them; the
// records of the ones a tenant's target holds are only released, never
// deleted). A repository that cannot be deleted now (the provider failed, or the
// installation may not) waits from now on, due at once (siteempty.go), and the
// purge is not held up; one that something points to, or that is not the
// site's, is kept untouched.
func (m *Manager) deleteSiteReposOfPurge(ctx context.Context, it *store.RecycleItem) error {
	q := m.opt.Store.Q()
	repos, err := store.ListSiteSpaceRepos(ctx, q, it.SpaceID)
	if err != nil {
		return err
	}
	for _, r := range repos {
		deleted, err := m.deleteSiteRepo(ctx, r, it.TenantID, it.SpaceID, it.ID, whyPurged)
		switch {
		case err == nil:
			_ = deleted // kept when something points to it: released below
		case errors.Is(err, errSiteRepoRefused):
			m.log.Warn("a repository recorded at the site's target is not the site's: kept", "repo", r.FullName, "space", it.SpaceID, "error", err)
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
// more than recycle.days ago, under the rules of deleteSiteRepo (a repository
// anything points to is kept, and recorded as released), and sees to the ones
// that wait. It reports how many it deleted. Nothing is deleted while the setting cannot be read.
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
			// Something points to it now: it is no longer the server's to delete.
			if rerr := store.ReleaseBehindRepo(ctx, q, r.TargetID, r.RepoID); rerr != nil {
				return n, rerr
			}
		case errors.Is(err, errSiteRepoRefused):
			m.log.Warn("a repository recorded at the site's target is not the site's: kept", "repo", r.FullName, "error", err)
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
