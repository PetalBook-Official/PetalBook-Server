package github

import (
	"context"
	"net/http"
	"strings"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// LocateRepo is the space's repository as GitHub has it now, by its id
// (connections.RepoLocator).
func (s *Service) LocateRepo(ctx context.Context, r *store.Remote) (*connections.Repo, error) {
	token, err := s.GitToken(ctx, r, false)
	if err != nil {
		return nil, err
	}
	got, err := s.c.GetRepoByID(ctx, token, r.RepoID)
	if err != nil {
		return nil, s.siteErr(err)
	}
	if got.ID != r.RepoID || !strings.Contains(got.FullName, "/") {
		return nil, s.errf(http.StatusConflict, CodeRefused, "GitHub answered about another repository.")
	}
	return repoOf(got), nil
}
