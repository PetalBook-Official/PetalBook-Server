package github

import (
	"context"
	"net/http"

	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// The credential of a push to GitHub Pages (5.11, part B): the repository is
// not the space's own remote, but it is reached the same ways: the App's
// installation (the person's own for a personal space, the organisation's for
// an organisation's) narrowed to that repository, or the person's own GitHub
// connection (a personal space only). userID is the person whose connection or
// installation it is (the one who saved the target); they must still manage the
// space. Every error is a *gitstore.CredentialError, as GitToken's.

var (
	contentsAndPages = map[string]string{"contents": "write", "pages": "write"}
	metadataRead     = map[string]string{"metadata": "read"}
)

// APIBase is the address of this GitHub's API.
func (s *Service) APIBase() string { return s.c.API() }

// PagesToken is the token a push to owner/name is given. With the App it asks
// for "Pages: write" besides Contents, and settles for Contents alone when the
// installation lacks it (the push then leaves GitHub's Pages setting to its owner).
func (s *Service) PagesToken(ctx context.Context, spaceID, userID, owner, name, via string) (string, error) {
	if via != ViaApp {
		return s.gitToken(ctx, &store.Remote{SpaceID: spaceID, Via: ViaUser, CredUserID: userID}, true)
	}
	st, err := s.state(ctx)
	if err != nil {
		return "", offlineErr(err)
	}
	if st == nil {
		return "", credErr(CodeNotConfigured, "the server's GitHub App is not set up any more; an administrator must set it up again", nil)
	}
	inst, err := st.app.RepoInstallation(ctx, owner, name)
	if err != nil {
		switch {
		case limited(err):
			return "", offlineErr(s.wrap(err))
		case githubapp.IsStatus(err, http.StatusNotFound):
			return "", credErr(CodeInstallationGone, "the App is not installed on that repository; install it, or add the repository to its installation", err)
		case githubapp.IsStatus(err, http.StatusUnauthorized):
			return "", credErr(CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App", err)
		}
		return "", offlineErr(s.wrap(err))
	}
	r := &store.Remote{SpaceID: spaceID, Via: ViaApp, InstallationID: inst, CredUserID: userID}
	if lost, err := s.lostAccess(ctx, r, true); err != nil {
		return "", offlineErr(err)
	} else if lost != nil {
		return "", lost
	}
	probe, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: inst, Perms: metadataRead, Once: true})
	if err != nil {
		return "", s.appTokenError(ctx, st, inst, err)
	}
	repo, err := s.c.GetRepo(ctx, probe, owner, name)
	if err != nil {
		if githubapp.IsStatus(err, http.StatusNotFound, http.StatusForbidden) && !limited(err) {
			return "", credErr(CodeInstallationGone, "the App's installation does not reach that repository; add it to the installation", err)
		}
		return "", offlineErr(s.wrap(err))
	}
	r.RepoID = repo.ID
	tok, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: inst, RepoIDs: []int64{repo.ID}, Perms: contentsAndPages})
	if err == nil {
		return tok, nil
	}
	if githubapp.IsPermissionRefusal(err) {
		// No Pages permission: Contents alone, which is what a push needs.
		return s.gitToken(ctx, r, true)
	}
	return "", s.appTokenError(ctx, st, inst, err)
}

func (s *Service) appTokenError(ctx context.Context, st *appState, inst int64, err error) error {
	switch {
	case limited(err):
		return offlineErr(s.wrap(err))
	case githubapp.IsStatus(err, http.StatusUnauthorized):
		return credErr(CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App", err)
	case githubapp.IsPermissionRefusal(err):
		s.autoRecheck(ctx, st)
		return credErr(CodeMissingPermission, "the App or its installation lacks the Contents permission; an administrator must add it to the App on GitHub and accept the change in the installation's settings", err)
	case githubapp.IsStatus(err, http.StatusNotFound, http.StatusForbidden, http.StatusUnprocessableEntity):
		return credErr(CodeInstallationGone, "the App is no longer installed there, or its installation no longer reaches the repository; install it again or add the repository", err)
	}
	return offlineErr(s.wrap(err))
}
