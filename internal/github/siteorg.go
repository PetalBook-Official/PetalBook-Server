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

// noInstallation: GitHub knows no such installation of the App.
func (s *Service) noInstallation() error {
	return s.errf(http.StatusConflict, CodeAppNotInstalled, "The App is not installed in the site's storage organization any more.")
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
		case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
			return "", s.noInstallation()
		case githubapp.IsStatus(err, http.StatusForbidden, http.StatusUnprocessableEntity) && !limited(err):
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

// OrgAccount is the account the plan's installation is on now (see
// connections.SiteOrg).
func (s *Service) OrgAccount(ctx context.Context, p *connections.Plan) (id int64, login string, err error) {
	st, err := s.need(ctx)
	if err != nil {
		return 0, "", err
	}
	in, err := st.app.Installation(ctx, p.InstallationID)
	if githubapp.IsStatus(err, http.StatusNotFound) && !limited(err) {
		return 0, "", s.noInstallation()
	}
	if err != nil {
		return 0, "", s.siteErr(err)
	}
	return in.Account.ID, in.Account.Login, nil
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
	if githubapp.IsStatus(err, http.StatusNotFound) && !limited(err) {
		return nil, s.noInstallation()
	}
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

// oneRepo is the repository the id names, read with a token that reaches no
// other: whatever has its name by the time of a later call is out of reach.
func (s *Service) oneRepo(ctx context.Context, p *connections.Plan, repo *connections.Repo, level string) (token, owner, name, branch string, err error) {
	st, err := s.need(ctx)
	if err != nil {
		return "", "", "", "", err
	}
	if p.Via != ViaApp || p.InstallationID == 0 || p.Owner == "" || repo.ID == 0 {
		return "", "", "", "", s.errf(http.StatusBadRequest, CodeInvalid, "The site's storage organization is reached through the App's installation.")
	}
	perms := map[string]string{"contents": level}
	token, err = st.app.Token(ctx, githubapp.TokenSpec{Installation: p.InstallationID, RepoIDs: []int64{repo.ID}, Perms: perms})
	switch {
	case githubapp.IsPermissionRefusal(err):
		return "", "", "", "", s.missingPermission(ctx, st, p.InstallationID, perms)
	case githubapp.IsStatus(err, http.StatusNotFound, http.StatusUnprocessableEntity) && !limited(err):
		return "", "", "", "", s.errf(http.StatusNotFound, CodeNotFound, "The repository is not there any more, or the installation does not reach it.")
	case err != nil:
		return "", "", "", "", s.siteErr(err)
	}
	got, err := s.orgRepo(ctx, token, p, repo)
	if err != nil {
		return "", "", "", "", err
	}
	if got == nil {
		return "", "", "", "", s.errf(http.StatusNotFound, CodeNotFound, "The repository is not there any more.")
	}
	owner, name, ok := strings.Cut(got.FullName, "/")
	if !ok || !strings.EqualFold(owner, p.Owner) || got.DefaultBranch == "" {
		return "", "", "", "", s.errf(http.StatusConflict, CodeRefused, "The repository %s is not in %s.", got.FullName, p.Owner)
	}
	return token, owner, name, got.DefaultBranch, nil
}

func (s *Service) headOf(ctx context.Context, token, owner, name, branch string, refs []githubapp.Ref) (*connections.RepoHead, error) {
	for _, r := range refs {
		if r.Ref != "refs/heads/"+branch {
			continue
		}
		c, err := s.c.GetCommit(ctx, token, owner, name, r.Object.SHA)
		if err != nil {
			return nil, s.siteErr(err)
		}
		return &connections.RepoHead{Blank: c.Blank(), Message: c.Message, Others: len(refs) > 1}, nil
	}
	return &connections.RepoHead{None: len(refs) == 0, Others: len(refs) > 0}, nil
}

// OrgRepoHead says what the default branch is on (see connections.SiteOrg).
func (s *Service) OrgRepoHead(ctx context.Context, p *connections.Plan, repo *connections.Repo) (*connections.RepoHead, error) {
	token, owner, name, branch, err := s.oneRepo(ctx, p, repo, "read")
	if err != nil {
		return nil, err
	}
	refs, err := s.c.Refs(ctx, token, owner, name)
	if err != nil {
		return nil, s.siteErr(err)
	}
	return s.headOf(ctx, token, owner, name, branch, refs)
}

// EmptyOrgRepo takes the content of a repository away (see
// connections.SiteOrg). The commit it ends on is made first: where GitHub refuses
// that, the repository stays whole. The default branch is last: until then the
// repository still says which space it is of, so that a run cut short can be
// taken up.
func (s *Service) EmptyOrgRepo(ctx context.Context, p *connections.Plan, repo *connections.Repo, message string) error {
	token, owner, name, branch, err := s.oneRepo(ctx, p, repo, "write")
	if err != nil {
		return err
	}
	refs, err := s.c.Refs(ctx, token, owner, name)
	if err != nil {
		return s.siteErr(err)
	}
	var refused error
	change := func(err error) error {
		switch {
		case err == nil:
			return nil
		case !limited(err) && githubapp.IsStatus(err, http.StatusForbidden, http.StatusConflict, http.StatusUnprocessableEntity):
			// One that is gone by now is among these: the look at the end says.
			if refused == nil {
				refused = s.errf(http.StatusConflict, connections.CodeRefRefused, "GitHub refused to change a branch or a tag: a rule of the organization or of the repository protects it.")
			}
			return nil
		}
		return s.siteErr(err)
	}
	was, err := s.headOf(ctx, token, owner, name, branch, refs)
	if err != nil || was.None {
		return err
	}
	sha := ""
	if !was.Blank {
		if sha, err = s.c.CreateBlankCommit(ctx, token, owner, name, message, s.opt.Now()); err != nil {
			return s.siteErr(err)
		}
	}
	head := "refs/heads/" + branch
	for _, r := range refs {
		if r.Ref == head {
			continue
		}
		if err := change(s.c.DeleteRef(ctx, token, owner, name, r.Ref)); err != nil {
			return err
		}
	}
	// What is there now decides, not what was answered.
	left := func() (*connections.RepoHead, error) {
		if refs, err = s.c.Refs(ctx, token, owner, name); err != nil {
			return nil, s.siteErr(err)
		}
		now, err := s.headOf(ctx, token, owner, name, branch, refs)
		if err != nil {
			return nil, err
		}
		if now.Others {
			if refused != nil {
				return nil, refused
			}
			return nil, s.errf(http.StatusConflict, CodeUnavailable, "The repository has other content than before.")
		}
		return now, nil
	}
	now, err := left()
	if err != nil {
		return err
	}
	if now.None || now.Blank {
		return nil
	}
	if sha == "" { // it was blank a moment ago
		return s.errf(http.StatusConflict, CodeUnavailable, "The repository has other content than before.")
	}
	refused = nil
	if err := change(s.c.ForceRef(ctx, token, owner, name, head, sha)); err != nil {
		return err
	}
	if now, err = left(); err != nil {
		return err
	}
	switch {
	case now.None, now.Blank:
		return nil
	case refused != nil:
		return refused
	}
	return s.errf(http.StatusConflict, CodeUnavailable, "The repository has other content than before.")
}

var (
	_ connections.SiteOrg     = (*Service)(nil)
	_ connections.RepoRemover = (*Service)(nil)
)
