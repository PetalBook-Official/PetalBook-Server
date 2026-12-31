package github

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// connected is the user's connection when it is usable, with its token; nil
// when there is none or it has expired.
func (s *Service) connected(ctx context.Context, userID string) (*store.RepoLink, string, error) {
	row, err := store.GetRepoLink(ctx, s.opt.Store.Q(), s.id, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if row.State != store.LinkOK {
		return row, "", nil
	}
	tok, err := s.UserToken(ctx, userID)
	switch {
	case errors.Is(err, ErrNoAuthorization), errors.Is(err, ErrAuthorizationExpired):
		return nil, "", nil
	case err != nil:
		return nil, "", err
	}
	return row, tok, nil
}

// userFailed turns an error of a call made with a user's token (after asUser
// has had its say) into an answer.
func (s *Service) userFailed(err error) error {
	if unauthorized(err) {
		return s.notConnected()
	}
	return s.wrap(err)
}

// unauthorized reports GitHub refusing a token; a rate limit is not that.
func unauthorized(err error) bool {
	return githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err)
}

// asUser makes a call with a person's token, renewing it once after a 401
// (connections.Tokens.AsUser); *tok becomes the token the call was last made
// with, for the calls that follow.
func (s *Service) asUser(ctx context.Context, userID string, tok *string, call func(tok string) error) error {
	used, err := s.tok.AsUser(ctx, s.id, userID, *tok, unauthorized, call)
	*tok = used
	switch {
	case errors.Is(err, ErrNoAuthorization), errors.Is(err, ErrAuthorizationExpired):
		return s.notConnected()
	case err != nil && !errors.As(err, new(*githubapp.StatusError)):
		return s.wrap(err)
	}
	return err
}

// noAppFor is how long "the App is not installed for this person" is
// remembered, so reading the owners again and again costs GitHub no call.
const noAppFor = time.Minute

// maxNoApp bounds the logins remembered as having no App.
const maxNoApp = 10_000

// notInstalledFor reports whether the App is not installed on the account of
// login. A "no" from GitHub is remembered for a minute; a "yes" is remembered
// by the App's own lookup while the App is there.
func (s *Service) notInstalledFor(ctx context.Context, st *appState, login string) bool {
	key := strings.ToLower(login)
	now := s.opt.Now()
	s.mu.Lock()
	until, ok := s.noApp[key]
	s.mu.Unlock()
	if ok && now.Before(until) {
		return true
	}
	_, err := st.app.UserInstallation(ctx, login)
	missing := githubapp.IsStatus(err, http.StatusNotFound)
	s.mu.Lock()
	if missing {
		if len(s.noApp) >= maxNoApp {
			for k, t := range s.noApp {
				if !now.Before(t) {
					delete(s.noApp, k)
				}
			}
			if len(s.noApp) >= maxNoApp {
				s.noApp = map[string]time.Time{}
			}
		}
		s.noApp[key] = now.Add(noAppFor)
	} else {
		delete(s.noApp, key)
	}
	s.mu.Unlock()
	return missing
}

// forgetNoApp drops the memory of the App not being installed for a login: it
// is known to be, or the person has just connected.
func (s *Service) forgetNoApp(login string) {
	s.mu.Lock()
	delete(s.noApp, strings.ToLower(login))
	s.mu.Unlock()
}

// recheckEvery is how often one person may make the next Owners ask GitHub
// again: each ask costs a call of the App's rate limit, which everyone shares.
const recheckEvery = time.Minute

// maxRechecked bounds the people remembered as having just rechecked.
const maxRechecked = 10_000

// RecheckPerson forgets that the App was not installed on the person's own account,
// for a person who has installed it since (the next Owners asks GitHub). It
// is allowed once a minute per person; within the minute it changes nothing
// and the answer stays the remembered one.
func (s *Service) RecheckPerson(ctx context.Context, userID string) {
	now := s.opt.Now()
	s.mu.Lock()
	if until, ok := s.rechecked[userID]; ok && now.Before(until) {
		s.mu.Unlock()
		return
	}
	if len(s.rechecked) >= maxRechecked {
		for k, t := range s.rechecked {
			if !now.Before(t) {
				delete(s.rechecked, k)
			}
		}
		if len(s.rechecked) >= maxRechecked {
			// All are recent: refuse this one rather than forget the others.
			s.mu.Unlock()
			return
		}
	}
	s.rechecked[userID] = now.Add(recheckEvery)
	s.mu.Unlock()
	if row, err := store.GetRepoLink(ctx, s.opt.Store.Q(), s.id, userID); err == nil && row != nil {
		s.forgetNoApp(row.Login)
	}
}

// --- creating a repository -----------------------------------------------------------

const maxOwnerPages = 10

var ownerRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func validOwner(s string) bool { return ownerRe.MatchString(s) }

// ValidRepoName checks a repository name: what GitHub keeps as it is.
func ValidRepoName(name string) bool {
	return repoNameRe.MatchString(name) && name != "." && name != ".." && !strings.HasSuffix(strings.ToLower(name), ".git")
}

func repoOf(r *githubapp.Repo) *connections.Repo {
	owner, name, _ := strings.Cut(r.FullName, "/")
	return &connections.Repo{ID: r.ID, Owner: owner, Name: name, FullName: r.FullName, HTMLURL: r.HTMLURL, Private: r.Private}
}

// creationToken is one request's token that creates repositories with the
// installation, no repository named. It asks for "Repository creation", and for
// administration where the installation has only that. extra are more
// permissions asked with it.
func creationToken(ctx context.Context, st *appState, installation int64, extra map[string]string) (string, error) {
	ask := func(name string) (string, error) {
		perms := map[string]string{name: "write"}
		for k, v := range extra {
			perms[k] = v
		}
		return st.app.Token(ctx, githubapp.TokenSpec{Installation: installation, Perms: perms, Once: true})
	}
	refused := func(err error) bool {
		return githubapp.IsPermissionRefusal(err) || (githubapp.IsStatus(err, http.StatusUnprocessableEntity) && !limited(err))
	}
	token, err := ask(repoCreation)
	if err == nil || !refused(err) {
		return token, err
	}
	if old, oerr := ask("administration"); oerr == nil || !refused(oerr) {
		return old, oerr
	}
	return "", err
}

// repoToken is the token that makes repositories for the plan: a person's own,
// or creationToken of the installation.
func (s *Service) repoToken(ctx context.Context, st *appState, p *connections.Plan, extra map[string]string) (string, error) {
	var err error
	var token string
	switch p.Via {
	case ViaUser:
		if token, err = s.UserToken(ctx, p.UserID); err != nil {
			return "", s.tokenError(err)
		}
	default:
		if token, err = creationToken(ctx, st, p.InstallationID, extra); err != nil {
			switch {
			case githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err):
				return "", s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
			case githubapp.IsPermissionRefusal(err):
				asked := map[string]string{repoCreation: "write"}
				for k, v := range extra {
					asked[k] = v
				}
				return "", s.missingPermission(ctx, st, p.InstallationID, asked)
			case githubapp.IsStatus(err, http.StatusUnprocessableEntity, http.StatusForbidden, http.StatusNotFound) && !limited(err):
				return "", s.errf(http.StatusForbidden, CodeRefused, "The App is not installed there, or GitHub refused it a token for the installation.")
			}
			return "", s.wrap(err)
		}
	}
	return token, nil
}

// CreateRepo creates the empty repository the plan describes. When the name is
// taken by the empty repository an earlier try of this person left, that one is
// used.
func (s *Service) CreateRepo(ctx context.Context, p *connections.Plan, n connections.NewRepoSpec) (*connections.Repo, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	token, err := s.repoToken(ctx, st, p, nil)
	if err != nil {
		return nil, err
	}
	var r *githubapp.Repo
	create := func(tok string) (err error) {
		if p.Via == ViaUser && p.Org == "" {
			// GitHub makes it in the account of whoever's token this is, and the
			// person may have connected another one since the plan was made.
			link, err := store.GetRepoLink(ctx, s.opt.Store.Q(), s.id, p.UserID)
			if errors.Is(err, store.ErrNotFound) || (err == nil && !strings.EqualFold(link.Login, p.Owner)) {
				return s.notConnected()
			}
			if err != nil {
				return err
			}
		}
		r, err = s.c.CreateRepo(ctx, tok, p.Org, githubapp.NewRepo{Name: n.Name, Private: n.Private, Description: n.Description})
		return err
	}
	if p.Via == ViaUser {
		// A second POST after a 401 is safe: the first made nothing.
		err = s.asUser(ctx, p.UserID, &token, create)
	} else {
		err = create(token)
	}
	if err != nil {
		cerr := s.createError(ctx, p, err)
		var ce *connections.Error
		if errors.As(cerr, &ce) && ce.Code == CodeNameTaken {
			left, lerr := s.reuseLeftover(ctx, p, n)
			if lerr != nil {
				return nil, lerr
			}
			if left != nil {
				return left, nil
			}
		}
		return nil, cerr
	}
	s.forgetNoApp(p.Owner) // it worked: the App is there
	return repoOf(r), nil
}

// FindRepo is the repository at the name (connections.RepoFinder).
func (s *Service) FindRepo(ctx context.Context, p *connections.Plan, fullName string) (*connections.Repo, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	token, err := s.repoToken(ctx, st, p, map[string]string{"contents": "read"})
	if err != nil {
		return nil, err
	}
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok || !strings.EqualFold(owner, p.Owner) {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "That repository is not in %s.", p.Owner)
	}
	got, err := s.c.GetRepo(ctx, token, owner, name)
	if err != nil {
		return nil, s.wrap(err)
	}
	return &connections.Repo{ID: got.ID, Owner: owner, Name: name, FullName: got.FullName, HTMLURL: got.HTMLURL, Private: got.Private}, nil
}

// reuseLeftover is the repository at the name the plan and spec ask for when it
// is one this server made for this person in a try that failed (their reminder
// of it), is still empty and no space follows it; nil when there is none. Taking
// the reminder makes it this try's alone.
func (s *Service) reuseLeftover(ctx context.Context, p *connections.Plan, n connections.NewRepoSpec) (*connections.Repo, error) {
	if p.UserID == "" {
		return nil, nil
	}
	q := s.opt.Store.Q()
	left, err := store.ListRepoLeftovers(ctx, q, s.id, p.UserID)
	if err != nil {
		return nil, err
	}
	for _, l := range left {
		if !strings.EqualFold(l.FullName, p.Owner+"/"+n.Name) {
			continue
		}
		repo, err := s.EmptyRepo(ctx, p, &connections.Repo{ID: l.RepoID, FullName: l.FullName}, n.Private)
		if err != nil || repo == nil {
			return nil, err
		}
		inUse, err := store.RepoInUse(ctx, q, s.id, repo.ID, s.RepoURL(repo.Owner, repo.Name), "", "")
		if err != nil || inUse {
			return nil, err
		}
		if took, err := store.DeleteRepoLeftover(ctx, q, s.id, p.UserID, repo.ID); err != nil || !took {
			return nil, err
		}
		return repo, nil
	}
	return nil, nil
}

// EmptyRepo is the repository repo names (by name and id) as it is now, when it
// is in the plan's account, private as asked and has no commit; nil, with no
// error, when any of that is not so (see connections.RepoReuser).
func (s *Service) EmptyRepo(ctx context.Context, p *connections.Plan, repo *connections.Repo, private bool) (*connections.Repo, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	owner, name, ok := strings.Cut(repo.FullName, "/")
	if !ok || !strings.EqualFold(owner, p.Owner) {
		return nil, nil
	}
	token, err := s.repoToken(ctx, st, p, map[string]string{"contents": "read"})
	if err != nil {
		return nil, err
	}
	var got *githubapp.Repo
	look := func(tok string) error {
		got = nil
		r, err := s.c.GetRepo(ctx, tok, owner, name)
		if err != nil {
			return err
		}
		if r.ID != repo.ID || !strings.EqualFold(r.FullName, repo.FullName) || r.Private != private {
			return nil
		}
		empty, err := s.c.RepoIsEmpty(ctx, tok, owner, name)
		if err != nil || !empty {
			return err
		}
		got = r
		return nil
	}
	if p.Via == ViaUser {
		err = s.asUser(ctx, p.UserID, &token, look)
	} else {
		err = look(token)
	}
	switch {
	case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
		return nil, nil
	case err != nil:
		return nil, s.userFailed(err)
	case got == nil:
		return nil, nil
	}
	return repoOf(got), nil
}

// MadeSince is the empty repository at the name in the plan's account, private as asked,
// that was made at or after since (connections.RepoAdopter).
func (s *Service) MadeSince(ctx context.Context, p *connections.Plan, name string, private bool, since time.Time) (*connections.Repo, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	token, err := s.repoToken(ctx, st, p, map[string]string{"contents": "read"})
	if err != nil {
		return nil, err
	}
	var got *githubapp.Repo
	look := func(tok string) error {
		got = nil
		r, err := s.c.GetRepo(ctx, tok, p.Owner, name)
		if err != nil {
			return err
		}
		made, err := time.Parse(time.RFC3339, r.CreatedAt)
		if err != nil || made.Before(since.Truncate(time.Second)) || r.Private != private || !strings.EqualFold(r.FullName, p.Owner+"/"+name) {
			return nil
		}
		empty, err := s.c.RepoIsEmpty(ctx, tok, p.Owner, name)
		if err != nil || !empty {
			return err
		}
		got = r
		return nil
	}
	if p.Via == ViaUser {
		err = s.asUser(ctx, p.UserID, &token, look)
	} else {
		err = look(token)
	}
	switch {
	case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
		return nil, nil
	case err != nil:
		return nil, s.userFailed(err)
	case got == nil:
		return nil, nil
	}
	return repoOf(got), nil
}

// DeleteEmptyRepo deletes a repository a failed try made, while it has no commit
// (see connections.RepoRemover). It takes administration, which an installation
// need not have. The token is for this repository alone, so that another one
// that has its name by now is out of reach.
func (s *Service) DeleteEmptyRepo(ctx context.Context, p *connections.Plan, repo *connections.Repo) (connections.Removal, error) {
	st, err := s.need(ctx)
	if err != nil {
		return connections.RemovalNotAllowed, err
	}
	owner, name, ok := strings.Cut(repo.FullName, "/")
	if p.Via != ViaApp || p.InstallationID == 0 || repo.ID == 0 || !ok || !strings.EqualFold(owner, p.Owner) {
		return connections.RemovalNotAllowed, nil
	}
	token, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: p.InstallationID, RepoIDs: []int64{repo.ID}, Perms: map[string]string{"administration": "write", "contents": "read"}})
	switch {
	case githubapp.IsPermissionRefusal(err), githubapp.IsStatus(err, http.StatusUnprocessableEntity) && !limited(err):
		return connections.RemovalNotAllowed, nil
	case err != nil:
		return connections.RemovalNotAllowed, s.siteErr(err)
	}
	got, err := s.c.GetRepo(ctx, token, owner, name)
	switch {
	case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
		return connections.RemovalNotAllowed, nil // gone, renamed or out of reach: not this one's to say
	case err != nil:
		return connections.RemovalNotAllowed, s.siteErr(err)
	case got.ID != repo.ID || !strings.EqualFold(got.FullName, repo.FullName):
		return connections.RemovalNotAllowed, s.errf(http.StatusConflict, CodeRefused, "The repository %s is not the one that was made.", repo.FullName)
	}
	empty, err := s.c.RepoIsEmpty(ctx, token, owner, name)
	if err != nil {
		return connections.RemovalNotAllowed, s.siteErr(err)
	}
	if !empty {
		return connections.RemovalNotEmpty, nil
	}
	if err := s.c.DeleteRepo(ctx, token, owner, name); err != nil {
		return connections.RemovalNotAllowed, s.siteErr(err)
	}
	return connections.RemovalDone, nil
}

// tokenError maps what UserToken fails with.
func (s *Service) tokenError(err error) error {
	switch {
	case errors.Is(err, ErrNoAuthorization), errors.Is(err, ErrAuthorizationExpired):
		return s.notConnected()
	}
	return s.wrap(err)
}

func (s *Service) createError(ctx context.Context, p *connections.Plan, err error) error {
	var se *githubapp.StatusError
	if !errors.As(err, &se) || se.RateLimited {
		return s.wrap(err)
	}
	said := se.Message
	if len(se.Errors) > 0 {
		said = strings.Join(se.Errors, "; ")
	}
	switch se.Status {
	case http.StatusUnprocessableEntity:
		for _, e := range append(se.Errors, se.Message) {
			if strings.Contains(strings.ToLower(e), "already exists") {
				return s.errf(http.StatusConflict, CodeNameTaken, "%s already has a repository with that name.", p.Owner)
			}
		}
		return s.errf(http.StatusBadRequest, CodeInvalid, "GitHub refused the repository: %s.", said)
	case http.StatusForbidden, http.StatusNotFound:
		if githubapp.IsPermissionRefusal(err) {
			if st, serr := s.need(ctx); serr == nil {
				switch {
				case p.Via == ViaApp: // the installation's token may not create it
					return s.missingPermission(ctx, st, p.InstallationID, creationWrite)
				case p.Org != "":
					// The person's own token, refused in an organisation: the App may not
					// be installed there (then it is not a permission the App lacks), or
					// it is, and the installation lacks the permission.
					st.app.ForgetLookup("org", p.Org)
					_, ierr := st.app.OrgInstallation(ctx, p.Org)
					switch {
					case githubapp.IsStatus(ierr, http.StatusNotFound):
						e := s.errf(http.StatusConflict, CodeAppNotInstalled, "The GitHub App is not installed on %s, and GitHub lets no repository be made there until it is; an owner of %s installs it first.", p.Owner, p.Owner)
						e.InstallURL = installURL(st.rec.HTMLURL)
						return e
					case ierr == nil:
						return s.missingPermission(ctx, st, p.InstallationID, creationWrite)
					}
				default:
					// The person's own account: a user's token reaches only the accounts the App is installed on.
					_, ierr := st.app.UserInstallation(ctx, p.Owner)
					switch {
					case githubapp.IsStatus(ierr, http.StatusNotFound):
						e := s.errf(http.StatusConflict, CodeAppNotInstalled, "The GitHub App is not installed on your account %s, and GitHub lets no repository be made there until it is; install it there first.", p.Owner)
						e.InstallURL = installURL(st.rec.HTMLURL)
						return e
					case ierr == nil:
						return s.missingPermission(ctx, st, 0, creationWrite)
					}
				}
			}
		}
		return s.errf(http.StatusForbidden, CodeRefused, "GitHub refused to create the repository: %s.", said)
	case http.StatusUnauthorized:
		if p.Via == ViaUser {
			return s.userFailed(err) // asUser has tried again
		}
		return s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
	}
	return s.wrap(err)
}

// --- the credential of a space --------------------------------------------------------

var (
	contentsWrite = map[string]string{"contents": "write"}
	creationWrite = map[string]string{repoCreation: "write"}
)

// hasPermission reports whether a set of granted permissions holds one at
// least at the level wanted. Administration write also serves for "Repository
// creation".
func hasPermission(have map[string]string, name, want string) bool {
	got := have[name]
	if name == repoCreation && got != "write" && have["administration"] == "write" {
		got = "write"
	}
	return got != "" && (want != "write" || got == "write")
}

// missingPermission is the answer for a token GitHub refused because the App
// or its installation lacks permissions: it names which of those asked for
// are missing, from what GitHub says the installation has and what was stored
// of the App. When that finds nothing (the stored view is old) it names all
// that were asked for.
func (s *Service) missingPermission(ctx context.Context, st *appState, installation int64, asked map[string]string) *connections.Error {
	// What the administrator sees should not stay as old as the day the App was saved.
	s.autoRecheck(ctx, st)
	if fresh, err := s.state(ctx); err == nil && fresh != nil {
		st = fresh
	}
	var instPerms map[string]string
	instKnown := false
	if installation > 0 {
		if in, err := st.app.Installation(ctx, installation); err == nil {
			instPerms, instKnown = in.Permissions, true
		}
	}
	var names []string
	for name, want := range asked {
		if !hasPermission(st.rec.Permissions, name, want) || (instKnown && !hasPermission(instPerms, name, want)) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		for name := range asked {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	e := s.errf(http.StatusForbidden, CodeMissingPermission, "The GitHub App or its installation lacks the %s permission; an administrator must add it to the App on GitHub and accept the change in the installation's settings.", strings.Join(names, ", "))
	e.Missing = names
	return e
}

// reaches asks for the narrow token a space syncs with: false when the
// installation does not reach the repository (a 404 or 422 of GitHub); an
// App or installation that lacks the permission is an error of its own.
func (s *Service) reaches(ctx context.Context, st *appState, installation, repoID int64) (bool, error) {
	_, err := st.app.Token(ctx, githubapp.TokenSpec{Installation: installation, RepoIDs: []int64{repoID}, Perms: contentsWrite})
	switch {
	case err == nil:
		return true, nil
	case githubapp.IsPermissionRefusal(err):
		return false, s.missingPermission(ctx, st, installation, contentsWrite)
	case githubapp.IsStatus(err, http.StatusNotFound, http.StatusUnprocessableEntity, http.StatusForbidden) && !limited(err):
		return false, nil
	case githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err):
		return false, s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
	}
	return false, s.wrap(err)
}

// ParseRepoURL reads the address of a repository on this GitHub: https, ssh
// and the scp form (git@host:owner/name.git), with or without ".git".
func (s *Service) ParseRepoURL(raw string) (owner, name string, ok bool) {
	raw = strings.TrimSpace(raw)
	host := strings.ToLower(s.c.Host())
	var path string
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery != "" || u.Fragment != "" || strings.ToLower(u.Host) != host {
			return "", "", false
		}
		switch u.Scheme {
		case "https", "ssh":
		case "http":
			if !strings.HasPrefix(s.c.Web(), "http://") {
				return "", "", false
			}
		default:
			return "", "", false
		}
		if u.Scheme == "ssh" && u.User != nil && u.User.Username() != "git" {
			return "", "", false
		}
		if u.Scheme != "ssh" && u.User != nil {
			return "", "", false
		}
		path = strings.TrimPrefix(u.Path, "/")
	case strings.HasPrefix(raw, "git@") || strings.Contains(raw, ":"):
		h, p, found := strings.Cut(strings.TrimPrefix(raw, "git@"), ":")
		if !found || strings.ToLower(h) != strings.ToLower(strings.Split(host, ":")[0]) {
			return "", "", false
		}
		path = p
	default:
		return "", "", false
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	o, n, found := strings.Cut(path, "/")
	if !found || strings.Contains(n, "/") || !validOwner(o) || !repoNameRe.MatchString(n) || n == "." || n == ".." {
		return "", "", false
	}
	return o, n, true
}
