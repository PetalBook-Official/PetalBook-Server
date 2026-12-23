package spaces

import (
	"context"
	"maps"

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
	if used || m.reservedByOther(spaceID, url) {
		return &RepoInUseError{Repo: store.NormRepoURL(url)}
	}
	return nil
}

func (m *Manager) reservedByOther(spaceID, url string) bool {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	by, ok := m.sm.reserved[store.NormRepoURL(url)]
	return ok && by != spaceID
}

// reserveRepo keeps the address for the space while it is being connected
// (checkRepoFree refuses it to every other).
func (m *Manager) reserveRepo(spaceID, url string) error {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	norm := store.NormRepoURL(url)
	if by, ok := m.sm.reserved[norm]; ok && by != spaceID {
		return &RepoInUseError{Repo: norm}
	}
	if m.sm.reserved == nil {
		m.sm.reserved = map[string]string{}
	}
	m.sm.reserved[norm] = spaceID
	return nil
}

func (m *Manager) releaseRepos(spaceID string) {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	maps.DeleteFunc(m.sm.reserved, func(_, by string) bool { return by == spaceID })
}

func roleName(r string) string {
	if r == "" {
		return store.RoleContent
	}
	return r
}
