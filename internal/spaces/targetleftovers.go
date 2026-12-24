package spaces

// What becomes of the repositories failed tries left at storage targets
// (storage_target_repos, "left"): each is looked at now and then, by its id,
// and its record goes once the repository is gone from the organisation.
// Nothing here changes anything on the platform.

import (
	"context"
	"errors"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

const (
	// leftoverLookEvery is how often one repository is looked at.
	leftoverLookEvery = 24 * time.Hour
	// leftoverLooks is the most looked at in one round.
	leftoverLooks = 20
)

// LookAtLeftovers looks at the repositories left at any target that were not
// looked at for a day, a few each round.
func (m *Manager) LookAtLeftovers(ctx context.Context) error {
	if m.single != nil {
		return nil
	}
	q := m.opt.Store.Q()
	due, err := store.ListLeftoversToCheck(ctx, q, m.opt.Now().Add(-leftoverLookEvery), leftoverLooks)
	if err != nil {
		return err
	}
	for _, l := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.lookAtLeftover(ctx, l, l.TenantID, false); err != nil {
			m.log.Info("could not look at a repository left at a storage target", "repo", l.FullName, "error", err)
		}
	}
	return nil
}

// LookAtLeftoversOf looks at every repository left at the target, for an
// administrator who asked to check it.
func (m *Manager) LookAtLeftoversOf(ctx context.Context, targetID string) error {
	left, err := store.ListTargetLeftovers(ctx, m.opt.Store.Q(), targetID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, l := range left {
		err := m.lookAtLeftover(ctx, l, l.TenantID, true)
		var rl *RateLimitedError
		if errors.As(err, &rl) || ctx.Err() != nil {
			return nil // the rest is looked at by the rounds
		}
		if err != nil {
			m.log.Info("could not look at a repository left at a storage target", "repo", l.FullName, "error", err)
		}
	}
	return nil
}

// lookAtLeftover asks the platform about one repository and forgets it when it
// is gone. asked is an administrator's own check: an installation that reaches
// only chosen repositories cannot tell one that is gone from one taken out of
// the choice, and then only a person who looks says it is gone. At a target of
// the site that is not enough for one that may hold what a space had: its
// record is all by which the purge of that space finds it.
func (m *Manager) lookAtLeftover(ctx context.Context, l store.TargetRepo, tenant string, asked bool) error {
	q := m.opt.Store.Q()
	if err := store.CheckedTargetRepo(ctx, q, l.TargetID, l.RepoID, m.opt.Now()); err != nil {
		return err
	}
	t, err := store.GetStorageTarget(ctx, q, l.TargetID)
	if err != nil {
		return err
	}
	p, err := m.provider(t.ProviderID)
	if err != nil {
		return err
	}
	lk, ok := p.(connections.RepoLooker)
	if !ok {
		return nil
	}
	if tenant == "" {
		tenant = store.DefaultTenantID
	}
	if err := m.takeOutbound(ctx, tenant); err != nil {
		return err
	}
	got, err := lk.LookRepo(ctx, sitePlan(t), l.RepoID)
	if err != nil {
		return err
	}
	content := t.Owner == store.SiteOwner && (l.SpaceID != "" || l.ByHand)
	if got.Gone && (!got.Unsure || asked && !content) {
		return store.ForgetLeftTargetRepo(ctx, q, l.TargetID, l.RepoID)
	}
	return nil
}
