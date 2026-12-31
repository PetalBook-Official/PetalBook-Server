package spaces

// What a connection does with the attachments a space has on the server's disk (Core's
// docs/api.md, "Attachments on the server's disk"). A space gets a second repository for
// them where it can: the server then moves them there by itself once the text is connected
// (disk_move.go). Where it gets none they stay on the server, and if there are any the
// request has to say so.
//
// The second repository is made and looked at before the connection's job is added, so that
// everything that can be refused is refused with the space as it was. Its row is written in
// the transaction that writes the text's.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// AttachmentsStayError refuses a request that would leave attachments on the server's disk
// though the space goes to a repository, and does not say that they stay
// (409 attachments_stay). Nothing was made or changed.
type AttachmentsStayError struct{ Files, Bytes int64 }

func (e *AttachmentsStayError) Error() string {
	return fmt.Sprintf("the space has %d attachments (%d bytes) on the server, which stay there", e.Files, e.Bytes)
}

// ConnectAttachments is where a request wants the attachments of a space on the disk. The
// zero value is a repository of the same owner, named after the text's.
type ConnectAttachments struct {
	Stay bool
	// Name is the repository to make, or to use when it is there, beside the text's.
	Name string
	// URL is a repository that is there, for the credential of the text's; Branch is "main"
	// when it is empty.
	URL, Branch string
}

// connectAssets is the attachment repository a connection was started with, as its job keeps
// it: no secret is in it, a token is the text's.
type connectAssets struct {
	URL            string `json:"url"`
	Branch         string `json:"branch"`
	Provider       string `json:"provider,omitempty"`
	Via            string `json:"via,omitempty"`
	InstallationID int64  `json:"installationId,omitempty"`
	RepoID         int64  `json:"repoId,omitempty"`
	CredUserID     string `json:"credUserId,omitempty"`
}

// row is the attachment repository's row beside the text's.
func (c *connectAssets) row(text store.Remote, now time.Time) *store.Remote {
	if c == nil {
		return nil
	}
	return &store.Remote{SpaceID: text.SpaceID, Role: store.RoleAssets, URL: c.URL, Branch: c.Branch, State: store.RemoteOK, Updated: now,
		CredType: text.CredType, Username: text.Username, TokenEnc: text.TokenEnc, PrivKeyEnc: text.PrivKeyEnc, PubKey: text.PubKey,
		Provider: c.Provider, Via: c.Via, InstallationID: c.InstallationID, RepoID: c.RepoID, CredUserID: c.CredUserID}
}

func (c *connectAssets) is(provider string, repoID int64, url string) bool {
	return c != nil && (store.NormRepoURL(c.URL) == store.NormRepoURL(url) || repoID != 0 && c.RepoID == repoID && c.Provider == provider)
}

// attachmentsAsk is what a connection is to do for the attachments, before anything is made.
type attachmentsAsk struct {
	want *ConnectAttachments // nil: nothing
	// optional: the request did not ask for a repository, so one that cannot be had is no
	// failure of it.
	optional     bool
	files, bytes int64
}

// askAttachments decides what a connection of the space does with its attachments. It makes
// nothing.
func (m *Manager) askAttachments(ctx context.Context, sp *store.SpaceInfo, req ConnectRequest) (ask attachmentsAsk, err error) {
	if req.attachmentsLater {
		return ask, nil
	}
	want := req.Attachments
	on, err := m.onDisk(ctx, sp.ID)
	if err != nil {
		return ask, err
	}
	follows := false
	if on {
		row, err := store.GetRemote(ctx, m.opt.Store.Q(), sp.ID, store.RoleContent)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return ask, err
		}
		follows = err == nil && row.Connected()
	}
	if !on || follows {
		// Nothing changes for the attachments.
		if want != nil && !want.Stay {
			return ask, fmt.Errorf("%w: attachments names a repository only for a space that is connected for the first time and whose attachments are on the server's disk; use PUT …/remote/assets", ErrInvalid)
		}
		return ask, nil
	}
	if ask.files, ask.bytes, err = m.diskWeight(ctx, sp.ID); err != nil {
		return ask, err
	}
	pol, err := m.assetsPolicyForSpace(ctx, sp.ID, sp.TenantID, true)
	if err != nil {
		return ask, err
	}
	only := pol.Locked && pol.Default == "repository"
	switch {
	case req.assets != nil:
		return ask, nil // made by the connection this one goes on from
	case want == nil && req.CredType == CredConnection && pol.Default == "repository":
		ask.want, ask.optional = &ConnectAttachments{}, !only
	case only && ask.files > 0 && (want == nil || want.Stay):
		return ask, pol.check("space")
	case want == nil && ask.files > 0:
		return ask, ask.stay()
	case want != nil && !want.Stay:
		if err := pol.check("repository"); err != nil {
			return ask, err
		}
		ask.want = want
	}
	return ask, nil
}

func (a attachmentsAsk) stay() error { return &AttachmentsStayError{Files: a.files, Bytes: a.bytes} }

// without is the end of an attachment repository that cannot be had: err for one that was
// asked for, else the space goes on without, if that leaves no attachments behind unsaid.
func (a attachmentsAsk) without(err error) error {
	var used *RepoInUseError
	if !a.optional || !withoutSecondRepo(err) && !errors.Is(err, ErrAssetsConflict) && !errors.As(err, &used) {
		return err
	}
	if a.files > 0 {
		return a.stay()
	}
	return nil
}

// haveAttachments has the attachment repository the ask is for: made or found, claimed for
// the space, and seen to work and to have nothing but the space's files. text is the row the
// space will have for its own repository, not stored yet. nil: the space gets none.
func (m *Manager) haveAttachments(ctx context.Context, sp *store.SpaceInfo, ask attachmentsAsk, req ConnectRequest, text store.Remote) (*connectAssets, error) {
	if ask.want == nil {
		return nil, nil
	}
	if ask.want.URL != "" {
		return m.attachmentsAt(ctx, sp, ask.want, req, text)
	}
	if req.CredType != CredConnection {
		return nil, fmt.Errorf("%w: a repository for the attachments can be made with a connection only; with a token or a key name one that is there (attachments.url)", ErrInvalid)
	}
	p, err := m.provider(req.Provider)
	if err != nil {
		return nil, err
	}
	owner, name, ok := p.ParseRepoURL(text.URL)
	if !ok {
		return nil, fmt.Errorf("%w: the address is not one of a repository of %s", ErrInvalid, req.Provider)
	}
	want := ask.want.Name
	if want == "" {
		want = name + "-assets"
	}
	if !p.ValidRepoName(want) || strings.EqualFold(want, name) {
		if ask.optional {
			return nil, ask.without(assetsConflict("The name of the repository leaves no room for one of its attachments."))
		}
		return nil, invalidAt(p.Descriptor().ID, "attachments.name names a repository other than the space's")
	}
	c, err := m.makeAttachments(ctx, sp, p, req, text, owner, name, want)
	if err != nil {
		return nil, ask.without(err)
	}
	return c, nil
}

// makeAttachments makes the repository beside the text's, or takes the one of that name.
func (m *Manager) makeAttachments(ctx context.Context, sp *store.SpaceInfo, p connections.Provider, req ConnectRequest, text store.Remote, owner, name, want string) (*connectAssets, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	sc := connections.ScopeOfSpace(sp.TenantID, sp.Personal)
	_, notes, err := resolveExisting(ctx, p, sc, req.UserID, owner, name, text.Via)
	if err != nil {
		return nil, err
	}
	plan, err := planCreate(ctx, p, sc, req.UserID, owner)
	if err != nil {
		return nil, err
	}
	created := true
	var cred *connections.Cred
	numbered := req.Create != nil && want == name+"-assets" // the server's name for it, not the person's
	repo, err := createNumbered(ctx, p, plan, connections.NewRepoSpec{Name: want, Private: notes.Private, Description: "Attachments of " + name}, numbered, sp.ID, nil)
	var ce *connections.Error
	switch {
	case err == nil:
		m.hook("assets-created")
		// Forgotten once the space follows it (store.PutRemote): whatever ends before that
		// leaves the person a reminder of it.
		if rerr := p.RecordLeftover(ctx, req.UserID, repo, sp.Name); rerr != nil {
			m.log.Warn("could not remember a repository made for attachments", "repo", repo.FullName, "error", rerr)
		}
		cred, err = p.ChooseCredential(ctx, plan, repo)
	case errors.As(err, &ce) && ce.Code == connections.CodeNameTaken:
		// One made by a request before this one, or the person's own: used while it has
		// nothing of somebody else's.
		taken := err
		created = false
		if cred, repo, err = resolveExisting(ctx, p, sc, req.UserID, owner, want, ""); err != nil {
			err = taken
		}
	}
	if err == nil {
		c := &connectAssets{URL: p.RepoURL(repo.Owner, repo.Name), Branch: "main", Provider: req.Provider,
			Via: cred.Via, InstallationID: cred.InstallationID, RepoID: cred.RepoID, CredUserID: cred.UserID}
		if err = m.tryAttachments(ctx, c, text); err == nil {
			return c, nil
		}
	}
	return nil, m.markRepo(ctx, p, req.UserID, sp.Name, err, repo, created)
}

// attachmentsAt is a repository that is there, by its address, with the text's credential.
func (m *Manager) attachmentsAt(ctx context.Context, sp *store.SpaceInfo, want *ConnectAttachments, req ConnectRequest, text store.Remote) (*connectAssets, error) {
	c := &connectAssets{Branch: strings.TrimSpace(want.Branch), Provider: store.ProviderGit}
	if c.Branch == "" {
		c.Branch = "main"
	}
	if err := gitstore.ValidBranch(c.Branch); err != nil {
		return nil, fmt.Errorf("%w: %s is not a usable branch name", ErrInvalid, c.Branch)
	}
	if req.CredType == CredConnection {
		req.URL = want.URL
		remote, cred, err := m.resolveConnection(ctx, connections.ScopeOfSpace(sp.TenantID, sp.Personal), req)
		if err != nil {
			return nil, err
		}
		c.URL, c.Provider = remote.URL, req.Provider
		c.Via, c.InstallationID, c.RepoID, c.CredUserID = cred.Via, cred.InstallationID, cred.RepoID, cred.UserID
	} else {
		remote, err := gitstore.ParseURL(want.URL, m.hostPolicy())
		if err != nil {
			return nil, err
		}
		own, err := gitstore.ParseURL(text.URL, m.hostPolicy())
		if err != nil {
			return nil, err
		}
		// The token was given for one host, as in connectAttempt.
		if own.Scheme != remote.Scheme || own.Host != remote.Host || gitstore.CredentialScope(own.URL) != gitstore.CredentialScope(remote.URL) {
			return nil, fmt.Errorf("%w: the repository for the attachments is on another host than the space's; connect the space with attachments \"stay\", and then the repository with a credential of its own (PUT …/remote/assets)", ErrInvalid)
		}
		c.URL = remote.URL
	}
	if store.NormRepoURL(c.URL) == store.NormRepoURL(text.URL) {
		return nil, fmt.Errorf("%w: the attachments need a repository other than the space's", ErrInvalid)
	}
	return c, m.tryAttachments(ctx, c, text)
}

// tryAttachments looks at the repository with the credential it will have, in a directory of
// its own: it can be reached, no other space has it, and it has no files but the space's.
func (m *Manager) tryAttachments(ctx context.Context, c *connectAssets, text store.Remote) error {
	id := text.SpaceID
	if err := m.checkRepoFree(ctx, id, store.RoleAssets, c.Provider, c.RepoID, c.URL); err != nil {
		return err
	}
	cache := m.AssetCache()
	if cache == nil {
		return errors.New("the attachment cache is not available")
	}
	l := m.assetOpenLock(id) // two requests for one space would share the directory
	if err := l.LockContext(ctx); err != nil {
		return err
	}
	defer l.Unlock()
	dir, hosts := m.assetsDir(id)+".new", m.knownHosts(id)+".assets"
	os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	defer os.Remove(hosts)
	row := c.row(text, m.opt.Now())
	repo, err := assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: dir, URL: row.URL, Branch: row.Branch, Cred: m.credentialAt(id, row, hosts), Cache: cache,
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe, NetTimeout: m.opt.NetTimeout, FetchFresh: time.Nanosecond,
	})
	if err != nil {
		return err
	}
	defer repo.CloseWait()
	if _, _, err := m.refreshProbe(ctx, repo); err != nil {
		return err
	}
	return m.fitsDisk(ctx, id, repo)
}
