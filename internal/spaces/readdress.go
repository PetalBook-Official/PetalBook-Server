package spaces

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// A repository renamed on its platform keeps its id. When the platform refuses
// the space at the address it has, the server asks where the repository with
// that id is, with the space's own credential, and follows it there.

// pullFollowing is a pull that goes to where the repository is now when it was
// renamed: at the old address the platform refuses, or another repository answers.
func (m *Manager) pullFollowing(ctx context.Context, id string, sp *space.Space, force bool) error {
	err := sp.Pull(ctx, force)
	var hr *gitstore.HistoryRewrittenError
	if err != nil && (refusedByRemote(err) || errors.Is(err, gitstore.ErrNoBranch) || gitstore.IsNoBranch(err) || errors.As(err, &hr)) && m.readdress(ctx, id, sp) {
		err = sp.Pull(ctx, true)
	}
	return err
}

// errNoLocator: the repository of a row cannot be asked for by an id.
var errNoLocator = errors.New("the repository has no id to ask for")

// locate asks the platform where the repository of row is now. to is its address,
// "" when that is the one of the row.
func (m *Manager) locate(ctx context.Context, row *store.Remote) (p connections.Provider, repo *connections.Repo, to string, err error) {
	if row.URL == "" || row.CredType != CredConnection || row.RepoID == 0 {
		return nil, nil, "", errNoLocator
	}
	if p, err = m.provider(row.Provider); err != nil {
		return nil, nil, "", err
	}
	lo, ok := p.(connections.RepoLocator)
	if !ok {
		return nil, nil, "", errNoLocator
	}
	if repo, err = lo.LocateRepo(ctx, row); err != nil {
		return nil, nil, "", err
	}
	to = p.RepoURL(repo.Owner, repo.Name)
	if repo.ID != row.RepoID || to == "" {
		return nil, nil, "", errNoLocator
	}
	if store.NormRepoURL(to) == store.NormRepoURL(row.URL) {
		to = ""
	}
	return p, repo, to, nil
}

// mayBeElsewhere reports that the repository of row, which its address does not
// give any more, is at another one the space can follow it to, or that the
// platform could not say: its history is not lost then.
func (m *Manager) mayBeElsewhere(ctx context.Context, id string, row *store.Remote) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, repo, to, err := m.locate(ctx, row)
	var ce *connections.Error
	switch {
	case errors.Is(err, errNoLocator):
		return false
	case errors.As(err, &ce):
		return ce.Code == connections.CodeUnavailable || ce.Code == connections.CodeRateLimited
	case err != nil:
		return true
	}
	if to == "" {
		return false
	}
	err = m.mayFollowTo(ctx, id, store.RoleContent, p, row, repo, to)
	return err == nil || !refusedAddress(err)
}

// errOtherAccount: the repository went to another account, and everyone can read it.
var errOtherAccount = errors.New("it is in another account now, where everyone can read it")

// refusedAddress tells the refusals of mayFollowTo from an error of the database.
func refusedAddress(err error) bool {
	var (
		host *gitstore.HostError
		url  *gitstore.URLError
		used *RepoInUseError
	)
	return errors.Is(err, errOtherAccount) || errors.Is(err, ErrTargetBound) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrConnectConflict) ||
		errors.Is(err, store.ErrNotFound) || errors.As(err, &host) || errors.As(err, &url) || errors.As(err, &used)
}

// readdress has an open space follow its repository to where that is now. It
// reports whether the space has another address now. Every doubt leaves the space
// as it is, with the error it shows.
func (m *Manager) readdress(ctx context.Context, id string, sp *space.Space) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	log := m.log.With("space", id)
	seen, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil {
		return false
	}
	// The platform is asked before the lock is taken.
	p, repo, to, err := m.locate(ctx, seen)
	if err != nil {
		if !errors.Is(err, errNoLocator) {
			log.Info("the repository of a space was not found by its id", "error", err)
		}
		return false
	}
	if to == "" || m.refuseWhileMoving(id) != nil {
		return false
	}
	lk := m.remoteLock(id)
	if lk.LockContext(ctx) != nil {
		return false
	}
	defer lk.Unlock()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil || row.URL != seen.URL || row.RepoID != seen.RepoID || row.CredType != seen.CredType || row.TargetID != seen.TargetID || m.refuseWhileMoving(id) != nil {
		return false // connected elsewhere meanwhile
	}
	if err := m.mayFollowTo(ctx, id, store.RoleContent, p, row, repo, to); err != nil {
		log.Warn("a repository that moved is not followed to its new address", "error", err)
		return false
	}
	from := row.URL
	if err := sp.Readdress(ctx, to); err != nil {
		log.Warn("could not follow a repository to its new address", "error", err)
		return false
	}
	err = store.SetRemoteURL(ctx, m.opt.Store.Q(), id, store.RoleContent, from, to)
	if err != nil {
		// What the database has is what the space is opened with.
		if berr := sp.Readdress(context.WithoutCancel(ctx), from); berr != nil {
			log.Error("could not go back to a repository's old address", "error", berr)
		}
		log.Warn("could not record a repository's new address", "error", err)
		return false
	}
	m.dropFacts(id)
	log.Info("a repository is followed to its new address", "from", store.NormRepoURL(from), "to", store.NormRepoURL(to))
	return true
}

// mayFollowTo holds the new address to what a connection to it would be held to:
// an allowed host, no other space's repository, and, for a space stored in an
// organization's or the site's place, still that place.
func (m *Manager) mayFollowTo(ctx context.Context, id, role string, p connections.Provider, row *store.Remote, repo *connections.Repo, to string) error {
	if err := m.hostAllowed(p); err != nil {
		return err
	}
	if _, err := gitstore.ParseURL(to, m.hostPolicy()); err != nil {
		return err
	}
	if row.TargetID != "" {
		t, err := store.GetStorageTarget(ctx, m.opt.Store.Q(), row.TargetID)
		if err != nil {
			return err
		}
		if !strings.EqualFold(repo.Owner, t.Namespace) {
			return ErrTargetBound
		}
	}
	if !repo.Private {
		if owner, name, ok := p.ParseRepoURL(row.URL); ok && !strings.EqualFold(owner, repo.Owner) {
			return fmt.Errorf("%w (it was %s/%s)", errOtherAccount, owner, name)
		}
	}
	return m.checkRepoFree(ctx, id, role, row.Provider, repo.ID, to)
}
