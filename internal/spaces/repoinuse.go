package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// checkRepoFree refuses (RepoInUseError) a repository that is the remote of
// another space, in either role, or that was made at a storage target for
// another space. A space may connect the repository it follows in the same role
// again; spaceID is "" for a space that does not exist yet. provider is the
// provider's id ("git" for a plain address) and repoID the provider's id of the
// repository, 0 where it is not known.
func (m *Manager) checkRepoFree(ctx context.Context, spaceID, role, provider string, repoID int64, url string) error {
	// In the order a claim turns into a row: a claim is dropped only after its
	// row is stored, so one of the looks sees it.
	used := m.reservedByOther(spaceID, url)
	m.at("repo-looked")
	var err error
	if !used {
		used, err = m.claimedByConnection(ctx, spaceID, provider, repoID, url)
	}
	if !used && err == nil {
		used, err = store.RepoInUse(ctx, m.opt.Store.Q(), provider, repoID, url, spaceID, roleName(role))
	}
	if err != nil {
		return err
	}
	if used {
		return &RepoInUseError{Repo: store.NormRepoURL(url)}
	}
	return nil
}

// claim takes the repository for the space, so that no other space takes it
// while this one is being connected, moved or made. It is let go (releaseRepo,
// releaseRepos) only once the space's row is stored or the thing failed.
func (m *Manager) claim(ctx context.Context, spaceID, role, provider string, repoID int64, url string) error {
	if err := m.claimMu.LockContext(ctx); err != nil {
		return err
	}
	defer m.claimMu.Unlock()
	if err := m.checkRepoFree(ctx, spaceID, role, provider, repoID, url); err != nil {
		return err
	}
	return m.reserveRepo(spaceID, url)
}

// claimFailure is how a creation answers a claim that failed: the repository is
// another space's, or it could not be looked up, which is not said as a refusal.
func claimFailure(err error) (code string, status int, said error) {
	var riu *RepoInUseError
	if errors.As(err, &riu) {
		return codeRepoInUse, http.StatusConflict, err
	}
	return connections.CodeInternal, http.StatusInternalServerError, errors.New("the repository could not be checked; the space was not made")
}

// claimRow takes the repository of the row for its space until releaseRepos.
func (m *Manager) claimRow(ctx context.Context, row store.Remote) error {
	prov := row.Provider
	if prov == "" {
		prov = store.ProviderGit
	}
	return m.claim(ctx, row.SpaceID, store.RoleContent, prov, row.RepoID, row.URL)
}

// claimAssetsRepo takes the repository for the space's attachments until
// releaseRepo.
func (m *Manager) claimAssetsRepo(ctx context.Context, id, provider string, repoID int64, url string) error {
	return m.claim(ctx, id, store.RoleAssets, provider, repoID, url)
}

func (m *Manager) releaseRepo(spaceID, url string) {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	if norm := store.NormRepoURL(url); m.sm.reserved[norm] == spaceID {
		delete(m.sm.reserved, norm)
	}
}

// claimedByConnection reports whether another space's job, queued or running,
// has the repository: a connection that has sent history to it, or a move that
// made it. It is that space's until the job ends, over its waits and over a
// restart.
func (m *Manager) claimedByConnection(ctx context.Context, spaceID, provider string, repoID int64, url string) (bool, error) {
	// Neither kind has a repository before it has recorded something.
	active, err := store.JobsUnderWay(ctx, m.opt.Store.Q(), store.JobRemoteConnect, StorageMoveKind, store.JobStorageOwn)
	if err != nil {
		return false, err
	}
	// A move across has its new repository from the moment it is asked for.
	across, err := m.movesAcross(ctx)
	if err != nil {
		return false, err
	}
	for _, j := range across {
		if t := paramsOf(j).To; j.Subject != spaceID && t != nil &&
			(store.NormRepoURL(t.URL) == store.NormRepoURL(url) || repoID != 0 && t.RepoID == repoID && roleProvider(t.row(j.Subject)) == provider) {
			return true, nil
		}
	}
	for _, j := range active {
		if j.Subject == spaceID {
			continue
		}
		if j.Kind == StorageMoveKind {
			// A move's repositories are its space's from the moment they are made.
			var cp moveCheckpoint
			if json.Unmarshal(j.Result, &cp) == nil && cp.sameRepo(provider, repoID, url) {
				return true, nil
			}
		}
		if j.Kind == store.JobStorageOwn {
			var res ownResult
			if json.Unmarshal(j.Result, &res) == nil && res.takes(provider, repoID, url) {
				return true, nil
			}
		}
		if j.Kind != store.JobRemoteConnect {
			continue
		}
		var p connectParams
		var cp connectCheckpoint
		if json.Unmarshal(j.Params, &p) == nil && p.Assets.is(provider, repoID, url) {
			return true, nil // looked at and taken for it when it was asked for
		}
		if json.Unmarshal(j.Params, &p) != nil || json.Unmarshal(j.Result, &cp) != nil || cp.Pushing == "" {
			continue
		}
		theirs := store.ProviderGit
		if p.CredType == CredConnection {
			theirs = p.Provider
		}
		if store.NormRepoURL(p.URL) == store.NormRepoURL(url) || repoID != 0 && p.RepoID == repoID && theirs == provider {
			return true, nil
		}
	}
	return false, nil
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
