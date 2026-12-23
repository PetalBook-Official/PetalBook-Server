package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/connections"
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
		tok, err := s.gitToken(ctx, &store.Remote{SpaceID: spaceID, Via: ViaUser, CredUserID: userID}, true)
		if err != nil {
			return "", err
		}
		// Tried here, so that a token GitHub dropped is renewed. What GitHub says of
		// the repository is not decided here: the look at the target tells one that
		// is not there from one the person may not write to.
		_, err = s.repoAs(ctx, userID, &tok, owner, name)
		var ce *gitstore.CredentialError
		if errors.As(err, &ce) && ce.Code == CodeAccessLost {
			return tok, nil
		}
		if err != nil {
			return "", err
		}
		return tok, nil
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

// PushToken is the token a push or a removal at owner/name is given: the first
// credential that can write there. First the App's installation on the
// repository, but only one that is the space's own (io: the tenant's for an
// organisation's space, the person's for a personal one): another owner's
// installation is never used, whatever repository it reaches. Then the
// connection of each of users in order (the one who saved the target, then the
// owners). With live set, a person must still manage the space (spaceID) and a
// personal token serves only a personal space; without it (the space is gone)
// any of them that still works is tried. The error is the first reason none could be had.
func (s *Service) PushToken(ctx context.Context, spaceID string, live bool, io store.InstallOwner, users []string, owner, name string) (string, error) {
	var first error
	note := func(err error) {
		if first == nil {
			first = err
		}
	}
	if st, err := s.state(ctx); err != nil {
		note(offlineErr(err))
	} else if st == nil {
		note(credErr(CodeNotConfigured, "the server's GitHub App is not set up any more; an administrator must set it up again", nil))
	} else if inst, ok := s.ownInstallation(ctx, st, live, spaceID, io, owner, name); ok {
		if tok, err := s.appRepoToken(ctx, st, inst, owner, name, true); err == nil {
			return tok, nil
		} else {
			note(err)
		}
	}
	seen := map[string]bool{}
	for _, u := range users {
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		tok, err := s.gitToken(ctx, &store.Remote{SpaceID: spaceID, Via: ViaUser, CredUserID: u}, live)
		if err != nil {
			note(err)
			continue
		}
		if tok, err = s.canPushWith(ctx, u, tok, owner, name); err != nil {
			note(err)
			continue
		}
		return tok, nil
	}
	if first == nil {
		first = credErr(CodeConnectionMissing, "no one who can write to the repository has a GitHub connection here", nil)
	}
	return "", first
}

// canPushWith says whether the token may write to the repository (nil), or why
// not. With userID the token is that person's live connection, renewed once
// after a 401 (the token returned is the one that was looked with); without,
// it is a sealed copy's.
func (s *Service) canPushWith(ctx context.Context, userID, tok, owner, name string) (string, error) {
	repo, err := s.repoAs(ctx, userID, &tok, owner, name)
	if err != nil {
		return "", err
	}
	if !repo.Permissions.Push && !repo.Permissions.Admin {
		return "", credErr(CodeAccessLost, "that connection may not write to the repository", nil)
	}
	return tok, nil
}

// repoAs reads the repository with the token, which is canPushWith's; *tok is
// the one it was read with.
func (s *Service) repoAs(ctx context.Context, userID string, tok *string, owner, name string) (*githubapp.Repo, error) {
	var repo *githubapp.Repo
	get := func(tok string) (err error) {
		repo, err = s.c.GetRepo(ctx, tok, owner, name)
		return err
	}
	var err error
	if userID != "" {
		err = s.asUser(ctx, userID, tok, get)
	} else {
		err = get(*tok)
	}
	if err != nil {
		var ce *connections.Error
		if errors.As(err, &ce) && ce.Code == CodeNotConnected {
			return nil, credErr(CodeConnectionExpired, "the GitHub authorisation of that connection has expired or was revoked; its owner must connect again", err)
		}
		if githubapp.IsStatus(err, http.StatusNotFound, http.StatusForbidden) && !limited(err) {
			return nil, credErr(CodeAccessLost, "that connection does not reach the repository", err)
		}
		return nil, offlineErr(s.wrap(err))
	}
	return repo, nil
}

// ownInstallation is the installation of the App on owner/name that belongs to
// io (see PushToken), if there is one.
func (s *Service) ownInstallation(ctx context.Context, st *appState, live bool, spaceID string, io store.InstallOwner, owner, name string) (int64, bool) {
	if io.TenantID == "" && io.UserID == "" {
		return 0, false
	}
	inst, err := st.app.RepoInstallation(ctx, owner, name)
	if err != nil {
		return 0, false
	}
	claim, err := store.GetGitHubInstallation(ctx, s.opt.Store.Q(), s.id, inst)
	if err != nil {
		return 0, false
	}
	switch {
	case io.TenantID != "" && claim.OwnerTenant == io.TenantID:
	case io.UserID != "" && claim.OwnerUser == io.UserID:
		if live {
			if ok, err := s.canManage(ctx, spaceID, io.UserID); err != nil || !ok {
				return 0, false
			}
		}
	default:
		return 0, false
	}
	return inst, true
}

// HasInstallation says whether the App has an installation on owner/name that belongs to io.
func (s *Service) HasInstallation(ctx context.Context, io store.InstallOwner, owner, name string) bool {
	st, err := s.state(ctx)
	if err != nil || st == nil {
		return false
	}
	_, ok := s.ownInstallation(ctx, st, false, "", io, owner, name)
	return ok
}

// sealed is what a sealed copy of a person's connection holds.
type sealed struct {
	Access         string    `json:"a"`
	Refresh        string    `json:"r"`
	AccessExpires  time.Time `json:"ae"`
	RefreshExpires time.Time `json:"re"`
}

const sealPurpose = "pages-removal"

// SealCredential makes a sealed copy of the person's connection, for a removal
// that has to be made after their account is gone. It is opened by SealedPushToken alone.
func (s *Service) SealCredential(ctx context.Context, userID string) (string, error) {
	p, err := s.tok.Export(ctx, s.id, userID)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(sealed{Access: p.Access, Refresh: p.Refresh, AccessExpires: p.AccessExpires, RefreshExpires: p.RefreshExpires})
	return s.opt.Secrets.Seal("pages:"+userID, sealPurpose, b)
}

// openSealed opens a sealed copy and renews its tokens when the access token
// has ended (the renewed pair is returned sealed again, to be kept in its place,
// since the old refresh token is dead then).
func (s *Service) openSealed(ctx context.Context, userID, copy string) (c sealed, resealed string, err error) {
	raw, err := s.opt.Secrets.Open("pages:"+userID, sealPurpose, copy)
	if err != nil {
		return c, "", err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, "", err
	}
	if !c.AccessExpires.IsZero() && !s.opt.Now().Add(5*time.Minute).Before(c.AccessExpires) {
		if c.Refresh == "" {
			return c, "", credErr(CodeConnectionExpired, "the sealed connection has expired", nil)
		}
		pair, err := s.RefreshTokens(ctx, c.Refresh)
		if err != nil {
			return c, "", offlineErr(err)
		}
		c = sealed{Access: pair.Access, Refresh: pair.Refresh, AccessExpires: pair.AccessExpires, RefreshExpires: pair.RefreshExpires}
		b, _ := json.Marshal(c)
		if resealed, err = s.opt.Secrets.Seal("pages:"+userID, sealPurpose, b); err != nil {
			return c, "", err
		}
	}
	return c, resealed, nil
}

// SealedPushToken is the token a sealed copy gives for owner/name (see openSealed).
// An error says the copy can no longer push there.
func (s *Service) SealedPushToken(ctx context.Context, userID, copy, owner, name string) (token, resealed string, err error) {
	c, resealed, err := s.openSealed(ctx, userID, copy)
	if err != nil {
		return "", resealed, err
	}
	if _, err := s.canPushWith(ctx, "", c.Access, owner, name); err != nil {
		return "", resealed, err
	}
	return c.Access, resealed, nil
}

// DeferRevoke makes the next removal of the person's GitHub connection leave the
// grant alive at GitHub: a sealed copy of it is kept for a removal of files, and
// the grant is ended when that copy goes (RevokeSealed).
func (s *Service) DeferRevoke(userID string) { s.deferred.Store(userID, true) }

// RevokeSealed ends, at GitHub, the grant a sealed copy holds (best effort).
func (s *Service) RevokeSealed(ctx context.Context, userID, copy string) {
	st, err := s.state(ctx)
	if err != nil || st == nil || st.rec.ClientID == "" || st.secret == "" {
		return
	}
	c, _, err := s.openSealed(ctx, userID, copy)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.c.RevokeGrant(ctx, st.rec.ClientID, st.secret, c.Access); err != nil {
		s.log.Info("GitHub did not revoke a grant", "reason", reason(err))
	}
}

// appRepoToken is an installation token narrowed to the repository, with Pages
// besides Contents when the installation has it.
func (s *Service) appRepoToken(ctx context.Context, st *appState, inst int64, owner, name string, withPages bool) (string, error) {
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
	if withPages {
		tok, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: inst, RepoIDs: []int64{repo.ID}, Perms: contentsAndPages})
		if err == nil {
			return tok, nil
		}
		if !githubapp.IsPermissionRefusal(err) {
			return "", s.appTokenError(ctx, st, inst, err)
		}
	}
	tok, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: inst, RepoIDs: []int64{repo.ID}, Perms: contentsWrite})
	if err != nil {
		return "", s.appTokenError(ctx, st, inst, err)
	}
	return tok, nil
}
