package spaces

import (
	"context"

	"petalbook.app/server/internal/store"
)

// checkRepoFree refuses (RepoInUseError) a repository that is the remote of
// another space, in either role, or that was made at a storage target for
// another space. A space may connect the repository it follows in the same role
// again; spaceID is "" for a space that does not exist yet. provider is the
// provider's id ("git" for a plain address) and repoID the provider's id of the
// repository, 0 where it is not known.
func (m *Manager) checkRepoFree(ctx context.Context, spaceID, role, provider string, repoID int64, url string) error {
	used, err := store.RepoInUse(ctx, m.opt.Store.Q(), provider, repoID, url, spaceID, roleName(role))
	if err != nil {
		return err
	}
	if used {
		return &RepoInUseError{Repo: store.NormRepoURL(url)}
	}
	return nil
}

func roleName(r string) string {
	if r == "" {
		return store.RoleContent
	}
	return r
}
