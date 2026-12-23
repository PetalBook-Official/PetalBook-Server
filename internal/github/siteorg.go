package github

// The site's storage organisation (3.6): the calls the server makes to manage
// the repositories of the one organisation it stores spaces in. Every one is
// made with the installation's token and is held to the organisation the plan
// names; a repository is found by the id the server recorded, never by a name.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
)

// maxOrgPages bounds the pages of one listing of the organisation.
const maxOrgPages = 500

// siteErr is wrap for these calls: what GitHub said in a refusal is not passed
// on, since these errors go to the log and into a job's result.
func (s *Service) siteErr(err error) error {
	err = s.wrap(err)
	var se *githubapp.StatusError
	var he *connections.Error
	if errors.As(err, &he) || !errors.As(err, &se) {
		return err
	}
	return &connections.Error{Provider: s.id, Code: CodeRefused, Status: http.StatusBadGateway, Msg: "GitHub refused the request (status " + strconv.Itoa(se.Status) + ").", Err: err}
}

func (s *Service) orgToken(ctx context.Context, st *appState, p *connections.Plan, perms map[string]string) (string, error) {
	if p.Via != ViaApp || p.InstallationID == 0 || p.Owner == "" {
		return "", s.errf(http.StatusBadRequest, CodeInvalid, "The site's storage organization is reached through the App's installation.")
	}
	tok, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: p.InstallationID, Perms: perms})
	if err != nil {
		switch {
		case githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err):
			return "", s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
		case githubapp.IsPermissionRefusal(err):
			return "", s.missingPermission(ctx, st, p.InstallationID, perms)
		case githubapp.IsStatus(err, http.StatusNotFound, http.StatusForbidden, http.StatusUnprocessableEntity) && !limited(err):
			return "", s.errf(http.StatusForbidden, CodeRefused, "The App is not installed there, or GitHub refused it a token for the installation.")
		}
		return "", s.siteErr(err)
	}
	return tok, nil
}

// orgRepo reads the repository by its id and holds it to the plan's
// organisation (an error when it is another's); nil with no error when there is
// no such repository.
func (s *Service) orgRepo(ctx context.Context, token string, p *connections.Plan, repo *connections.Repo) (*githubapp.Repo, error) {
	got, err := s.c.GetRepoByID(ctx, token, repo.ID)
	if err != nil {
		if githubapp.IsStatus(err, http.StatusNotFound) && !limited(err) {
			return nil, nil
		}
		return nil, s.siteErr(err)
	}
	if got.ID != repo.ID || !strings.EqualFold(got.Owner.Login, p.Owner) {
		return nil, s.errf(http.StatusConflict, CodeRefused, "The repository %s is not in %s.", got.FullName, p.Owner)
	}
	return got, nil
}

// DeleteOrgRepo deletes a repository of the site's storage organisation (see
// connections.SiteOrg).
func (s *Service) DeleteOrgRepo(ctx context.Context, p *connections.Plan, repo *connections.Repo) error {
	st, err := s.need(ctx)
	if err != nil {
		return err
	}
	// Deleting takes administration: "Repository creation" does not give it.
	token, err := s.orgToken(ctx, st, p, map[string]string{"administration": "write"})
	if err != nil {
		return err
	}
	got, err := s.orgRepo(ctx, token, p, repo)
	if err != nil || got == nil {
		return err
	}
	owner, name, ok := strings.Cut(got.FullName, "/")
	if !ok || !strings.EqualFold(owner, p.Owner) {
		return s.errf(http.StatusConflict, CodeRefused, "The repository %s is not in %s.", got.FullName, p.Owner)
	}
	if err := s.c.DeleteRepo(ctx, token, owner, name); err != nil {
		if githubapp.IsStatus(err, http.StatusNotFound) && !limited(err) {
			return nil
		}
		return s.siteErr(err)
	}
	return nil
}

// OrgRepoBytes is the size GitHub reports for a repository of the site's
// organisation, in bytes.
func (s *Service) OrgRepoBytes(ctx context.Context, p *connections.Plan, repo *connections.Repo) (int64, error) {
	st, err := s.need(ctx)
	if err != nil {
		return 0, err
	}
	token, err := s.orgToken(ctx, st, p, map[string]string{"metadata": "read"})
	if err != nil {
		return 0, err
	}
	got, err := s.orgRepo(ctx, token, p, repo)
	if err != nil {
		return 0, err
	}
	if got == nil {
		return 0, s.errf(http.StatusNotFound, CodeNotFound, "The repository is not there any more.")
	}
	return got.Size * 1024, nil
}

// ListOrgRepos lists the repositories of the organisation.
func (s *Service) ListOrgRepos(ctx context.Context, p *connections.Plan) ([]connections.ListedRepo, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	token, err := s.orgToken(ctx, st, p, map[string]string{"metadata": "read"})
	if err != nil {
		return nil, err
	}
	var out []connections.ListedRepo
	page := 1
	for n := 0; page > 0 && n < maxOrgPages; n++ {
		list, next, err := s.c.InstallationRepos(ctx, token, page)
		if err != nil {
			return nil, s.listError(err)
		}
		for _, r := range list {
			if !strings.EqualFold(r.Owner.Login, p.Owner) {
				continue
			}
			out = append(out, connections.ListedRepo{
				Repo:        connections.Repo{ID: r.ID, Owner: r.Owner.Login, Name: r.Name, FullName: r.FullName, HTMLURL: r.HTMLURL, Private: r.Private},
				Description: r.Description, Fork: r.Fork,
			})
		}
		page = next
	}
	return out, nil
}

// ReadRepoFile reads a file of the default branch of a repository of the
// organisation.
func (s *Service) ReadRepoFile(ctx context.Context, p *connections.Plan, repo *connections.Repo, path string) ([]byte, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	token, err := s.orgToken(ctx, st, p, map[string]string{"contents": "read"})
	if err != nil {
		return nil, err
	}
	got, err := s.orgRepo(ctx, token, p, repo)
	if err != nil {
		return nil, err
	}
	if got == nil {
		return nil, s.errf(http.StatusNotFound, CodeNotFound, "The repository is not there any more.")
	}
	owner, name, _ := strings.Cut(got.FullName, "/")
	b, err := s.c.ReadFile(ctx, token, owner, name, path)
	if err != nil {
		return nil, s.siteErr(err)
	}
	return b, nil
}

// LookRepo says what became of a repository, by its id, and whether the
// installation may delete it now (see connections.RepoLooker).
func (s *Service) LookRepo(ctx context.Context, p *connections.Plan, id int64) (*connections.RepoLook, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	token, err := s.orgToken(ctx, st, p, map[string]string{"metadata": "read"})
	if err != nil {
		return nil, err
	}
	in, err := st.app.Installation(ctx, p.InstallationID)
	if err != nil {
		return nil, s.siteErr(err)
	}
	out := &connections.RepoLook{Administration: hasPermission(in.Permissions, "administration", "write")}
	got, err := s.c.GetRepoByID(ctx, token, id)
	switch {
	case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
		out.Gone, out.Unsure = true, in.RepositorySelection != "all"
		return out, nil
	case err != nil:
		return nil, s.siteErr(err)
	case got.ID != id:
		return nil, s.errf(http.StatusConflict, CodeRefused, "GitHub answered about another repository.")
	}
	out.Repo, out.OwnerID, out.Branch, out.Description = repoOf(got), got.Owner.ID, got.DefaultBranch, got.Description
	return out, nil
}

var (
	_ connections.SiteOrg     = (*Service)(nil)
	_ connections.RepoLooker  = (*Service)(nil)
	_ connections.RepoRemover = (*Service)(nil)
)
