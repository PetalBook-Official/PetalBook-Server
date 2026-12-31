package spaces

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// The repository of a space that says no name for it.

const ownRepoPrefix = "petalbook-"

// ownRepoName is petalbook-<name>, of letters every platform takes. A name with
// others in it gives four characters of the space's id instead.
func ownRepoName(name, spaceID string) string {
	slug, ok := asciiSlug(name)
	if !ok || slug == "" {
		slug = idEnd(spaceID)
	}
	n := ownRepoPrefix + slug
	if len(n) > maxTargetName {
		n = strings.TrimRight(n[:maxTargetName], "-")
	}
	return n
}

// repoNumbers is the last number put after a taken name: name-2 to name-9.
const repoNumbers = 9

// asking is the record of the repositories a job asks a platform to make, so that one
// whose answer is lost is not made twice.
type asking struct {
	// asked writes down that the name is to be asked for, before it is. earlier says it
	// was written down already, then at since.
	asked func(name string) (since time.Time, earlier bool, err error)
	// free reports that no space has the repository.
	free func(repo *connections.Repo) (bool, error)
	// made is called between the platform's making of the repository and the record of
	// it (tests of a stop there).
	made func() error
}

// madeSkew is by how much a platform's clock may be behind the server's.
const madeSkew = 10 * time.Second

// createNumbered makes the repository. numbered tries another name for one that
// is taken: with a number, then with the last four characters of the space's id.
// One this server made before and nobody used is taken again by the provider
// itself.
func createNumbered(ctx context.Context, p connections.Provider, plan *connections.Plan, spec connections.NewRepoSpec, numbered bool, spaceID string, rec *asking) (*connections.Repo, error) {
	base := spec.Name
	for i := 1; ; i++ {
		var since time.Time
		earlier := false
		if rec != nil {
			var err error
			if since, earlier, err = rec.asked(spec.Name); err != nil {
				return nil, err
			}
		}
		repo, err := p.CreateRepo(ctx, plan, spec)
		if err == nil && rec != nil {
			err = rec.made()
		}
		var ce *connections.Error
		// The name was asked for before: what has it may be what was made then.
		if a, can := p.(connections.RepoAdopter); can && earlier && errors.As(err, &ce) && ce.Code == connections.CodeNameTaken {
			got, aerr := a.MadeSince(ctx, plan, spec.Name, spec.Private, since.Add(-madeSkew))
			if aerr != nil {
				return nil, aerr
			}
			if got != nil {
				if free, ferr := rec.free(got); ferr != nil || free {
					return got, ferr
				}
			}
		}
		if err == nil || !numbered || i > repoNumbers || !errors.As(err, &ce) || ce.Code != connections.CodeNameTaken {
			return repo, err
		}
		suffix := "-" + strconv.Itoa(i+1)
		if i == repoNumbers {
			suffix = "-" + idEnd(spaceID)
		}
		spec.Name = strings.TrimRight(base[:min(len(base), maxTargetName-len(suffix))], "-") + suffix
	}
}

// idEnd is the last four characters of a space's id, in the letters of a name.
// The start is the time it was made, much the same for all.
func idEnd(spaceID string) string {
	slug := slugOf(spaceID)
	if len(slug) > 4 {
		slug = slug[len(slug)-4:]
	}
	return slug
}

// ConnectCreate is the repository a connection makes for the space.
type ConnectCreate struct {
	Owner string
	Name  string // "" for petalbook-<the space's name>, numbered when taken
	// Public makes it readable by everyone.
	Public bool
	// Numbered gives a Name that is taken a number, as one the server chose.
	Numbered bool
	// asking records what a job asks for, nil for a request a person waits for.
	asking *asking
}

// makeOwnRepo makes the repository the request asks for and puts its address and
// credential into the request. Whatever can be refused without it is refused
// first. Until the space follows it the person has a reminder of it, and asking
// again uses it.
func (m *Manager) makeOwnRepo(ctx context.Context, sp *store.SpaceInfo, req *ConnectRequest) error {
	c := req.Create
	if req.URL != "" || req.CredType != CredConnection {
		return fmt.Errorf("%w: create makes a repository with a connection; leave url out", ErrInvalid)
	}
	p, err := m.provider(req.Provider)
	if err != nil {
		return err
	}
	if c.Name != "" && !p.ValidRepoName(c.Name) {
		return invalidAt(p.Descriptor().ID, "create.name is 1 to 100 characters of letters, digits, '.', '_' and '-', not '.' or '..' and not ending in .git")
	}
	if _, err := m.connectPolicy(ctx, sp.ID, *req); err != nil {
		return err
	}
	if err := m.hostAllowed(p); err != nil {
		return err
	}
	old, err := store.GetRemote(ctx, m.opt.Store.Q(), sp.ID, store.RoleContent)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && old.TargetID != "" {
		if err := m.mayLeaveTarget(ctx, sp.ID, old); err != nil {
			return err
		}
	}
	if _, err := m.askAttachments(ctx, sp, *req); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	plan, err := planCreate(ctx, p, connections.ScopeOfSpace(sp.TenantID, sp.Personal), req.UserID, c.Owner)
	if err != nil {
		return err
	}
	name := c.Name
	if name == "" {
		of := sp.Name
		if sp.Personal {
			u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), req.UserID) // the caller, by id
			if err != nil {
				return err
			}
			of = u.Username
		}
		name = ownRepoName(of, sp.ID)
	}
	repo, err := createNumbered(ctx, p, plan, connections.NewRepoSpec{Name: name, Private: !c.Public}, c.Name == "" || c.Numbered, sp.ID, c.asking)
	if err != nil {
		return err
	}
	m.hook("repo-created")
	if rerr := p.RecordLeftover(ctx, req.UserID, repo, sp.Name); rerr != nil {
		m.log.Warn("could not remember a repository made for a space", "repo", repo.FullName, "error", rerr)
	}
	cred, err := p.ChooseCredential(ctx, plan, repo)
	if err != nil {
		return m.markRepo(ctx, p, req.UserID, sp.Name, err, repo, true)
	}
	req.URL, req.Via, req.made = p.RepoURL(repo.Owner, repo.Name), cred.Via, repo
	return nil
}
