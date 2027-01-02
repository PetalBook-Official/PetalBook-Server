package spaces

// Remote repositories of spaces: connecting, disconnecting, status, and the
// puller.
//
// Where pulling lives. Spaces are opened lazily and closed when idle, so there
// is no goroutine per space (and none per closed space). One loop in the
// manager (RunPull) looks, every few seconds, at the spaces that are open right
// now and follow a remote, and pulls those whose turn it is (every
// --pull-interval, jittered so spaces do not all fetch together), a few at a
// time. A space that is closed is not pulled: nobody is looking at it, it costs
// nothing, and the pull that every opening starts brings it up to date at the
// moment someone is. A pull never counts as use, so a space that is only being
// pulled still goes idle and closes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/store"
)

// DefaultPullInterval is the flag's default.
const DefaultPullInterval = time.Minute

// pullWorkers bounds how many remotes are fetched at the same time.
const pullWorkers = 4

var (
	// ErrConnected: the space follows a remote; this is only possible while it is local.
	ErrConnected = errors.New("the space follows a remote repository; disconnect it first")
	// ErrNoRemote: the space is local.
	ErrNoRemote = space.ErrNoRemote
)

// Credential types.
const (
	CredSSH        = "ssh"
	CredToken      = "token"
	CredConnection = store.CredConnection
)

// RemoteView is a remote as the API shows it.
type RemoteView struct {
	URL, Branch string
	CredType    string
	Username    string // token
	PublicKey   string // ssh
	Fingerprint string // ssh: of the public key
	HostKey     string // ssh: fingerprint of the host key trusted on first use
	State       string
	LastSync    time.Time
	Error       string
	ErrorCode   string // what an error state needs, for programs
	Rewritten   *Rewritten
	Provider    string          // the provider the remote goes through; "git" for a plain address
	Connection  *ConnectionView // CredType "connection"
	// Updates says how the space learns of changes made on the remote: told of
	// each push, or polling (and why).
	Updates Updates
}

// ConnectionView is the connection credential of a remote, as the API shows it.
type ConnectionView struct {
	Via            string
	InstallationID int64
	Account        string
	RepoID         int64
	UserID         string
	Username       string
	Login          string
	// Target is the storage target the space's repository was made at ("" for
	// another); TargetSite says it is the site's storage organisation rather
	// than the tenant's own target.
	Target     string
	TargetSite bool
}

// Rewritten says which commits the paused remote is about.
type Rewritten struct{ LastGood, Remote string }

// ConnectRequest is what the owner gives to connect a space.
type ConnectRequest struct {
	URL, Branch string
	CredType    string
	Username    string
	Token       string // empty keeps the stored one
	// A connection: Provider is the provider's id, Via is "app" or "user" (or ""
	// to let the server choose, for a new space), UserID the caller.
	Provider, Via, UserID string
	// Mode is the storage mode asked for a new space (CreateWithRemote); "" for none.
	Mode string
	// Bucket is SyncCreate's, for a new space (CreateWithRemote).
	Bucket bool
	// Attachments is where the attachments of a space on the server's disk go when the
	// space gets its first repository; nil for a request that does not say.
	Attachments *ConnectAttachments
	// StartAgain lets the space begin a new history in the repository, which is
	// empty, from its current version: only when the repository it follows is gone
	// and old versions with it.
	StartAgain bool
	// Create makes the repository to connect; URL is empty then.
	Create *ConnectCreate
	// assets is the attachment repository the connection this one goes on from had.
	assets *connectAssets
	// repoID is the provider's id the repository has to have still; 0 for any.
	repoID int64
	// attachmentsLater: whoever asks sees to the attachments itself, after the
	// connection (ownmoves.go).
	attachmentsLater bool
	// made is the repository Create made.
	made *connections.Repo
}

func (m *Manager) knownHosts(id string) string {
	return filepath.Join(m.opt.DataDir, "known_hosts", id)
}

// sealer keeps credentials.
type sealer interface {
	Seal(spaceID, purpose string, plaintext []byte) (string, error)
	Open(spaceID, purpose, sealed string) ([]byte, error)
}

func (m *Manager) box() (sealer, error) {
	if m.opt.Secrets == nil {
		return nil, errors.New("this server has no key for storing credentials")
	}
	return m.opt.Secrets, nil
}

// credentialAt is credential with the host keys of an SSH remote kept in file.
func (m *Manager) credentialAt(id string, r *store.Remote, file string) gitstore.Credential {
	c := m.credential(id, r)
	if ssh, ok := c.(gitstore.SSH); ok {
		ssh.KnownHosts = file
		return ssh
	}
	return c
}

// credential builds what git runs with from a stored row. The secrets stay
// encrypted until a command needs them.
func (m *Manager) credential(id string, r *store.Remote) gitstore.Credential {
	switch r.CredType {
	case CredToken:
		enc := r.TokenEnc
		return gitstore.Token{Username: r.Username, URL: r.URL, Get: func() (string, error) {
			b, err := m.opt.Secrets.Open(id, "token", enc)
			return string(b), err
		}}
	case CredSSH:
		enc := r.PrivKeyEnc
		return gitstore.SSH{KnownHosts: m.knownHosts(id), Key: func() ([]byte, error) {
			return m.opt.Secrets.Open(id, "ssh-key", enc)
		}}
	case CredConnection:
		row := *r
		prov := r.Provider
		user := m.connectionGitUser(prov)
		return gitstore.Token{Username: user, URL: r.URL, Get: func() (string, error) {
			p, ok := m.opt.Connections.Get(prov)
			if !ok {
				return "", &gitstore.CredentialError{Code: connections.CodeNotConfigured, Msg: "This server has no connection to " + prov + " any more."}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			m.mu.Lock()
			staging := m.staging[id]
			m.mu.Unlock()
			now := m.connectionRow(ctx, row)
			return p.GitToken(ctx, &now, staging)
		}}
	}
	return nil
}

// connectionRow is the row of a connection as it is used now: the App may have
// been installed again since the space was opened, and the target knows by which
// installation it is reached.
func (m *Manager) connectionRow(ctx context.Context, row store.Remote) store.Remote {
	if row.TargetID != "" && row.InstallationID != 0 {
		if t, err := store.GetStorageTarget(ctx, m.opt.Store.Q(), row.TargetID); err == nil && t.InstallationID != 0 {
			row.InstallationID = t.InstallationID
		}
	}
	return row
}

// connectionGitUser is the user name Git is given with a provider's token. A
// provider that is not loaded (it is loaded after a start, or was removed) is
// asked of what is stored about it, never answered with GitHub's name: GitLab
// refuses that. For one nobody knows it is "": the token cannot be had either,
// and says so.
func (m *Manager) connectionGitUser(prov string) string {
	if p, ok := m.opt.Connections.Get(prov); ok {
		if gu, ok := p.(connections.GitUser); ok {
			return gu.GitUsername()
		}
		return "x-access-token"
	}
	if prov == "" || prov == store.ProviderGitHub {
		return connections.GitUsernameForType("github")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := store.GetGitHubProviderRow(ctx, m.opt.Store.Q(), prov); err == nil {
		return connections.GitUsernameForType("github")
	}
	if row, err := store.GetConnProviderRow(ctx, m.opt.Store.Q(), prov); err == nil {
		return connections.GitUsernameForType(row.Type)
	}
	return ""
}

// readyClone runs before a space that follows the remote of r is opened, and
// settles what a kill left of a change of its remote: the row says which one it
// follows, and the clone may not be there yet or no longer.
//
// A clone whose origin is not the row's address (a connection that was not
// undone) keeps another remote's last accepted commit, which would read as a
// rewritten history: the row's replaces it.
//
// A clone with no origin was local (it was being disconnected, or moved to the
// server). What was saved in it counts as saved once it is in the journal, and
// opened as one that follows a remote the space would take that back as a change
// that was never pushed. So it is opened as the local space it was first, which
// commits it; the first sync sends the commits to the remote.
func (m *Manager) readyClone(ctx context.Context, id, root string, r *store.Remote, opt space.Options) error {
	out, stderr, err := m.gitRunner().Run(ctx, gitstore.Cmd{Dir: root, Args: []string{"remote", "get-url", "origin"}, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	none := err != nil && strings.Contains(stderr, "No such remote")
	if err != nil && !none {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.log.Warn("could not read which remote a space's clone has", "space", id, "error", err, "stderr", gitstore.Scrub(stderr))
		return nil // the open says what is wrong with it
	}
	if none {
		local := opt
		local.NoServiceWrites = true // only what people saved is committed
		sp, err := space.Open(local)
		if err != nil {
			return err
		}
		err = sp.Flush()
		if cerr := sp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("what was saved before the space's remote was recorded could not be committed: %w", err)
		}
		m.log.Info("a space whose clone had no remote yet was settled before it follows its remote", "space", id)
		return nil
	}
	if r.LastGood == "" || strings.TrimSpace(out) == r.URL {
		return nil
	}
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	if err := repo.WriteLastGood(ctx, r.Branch, r.LastGood); err != nil {
		m.log.Warn("could not restore the last good commit of a space's remote", "space", id, "error", err)
	}
	return nil
}

// disconnectClone makes an open space local while its row still names a remote,
// and puts that on the disk: it is what readyClone goes by after a crash.
func (m *Manager) disconnectClone(id string, sp *space.Space) error {
	if err := sp.Disconnect(); err != nil {
		return err
	}
	root, _ := m.paths(id)
	git := filepath.Join(root, ".git")
	if err := errors.Join(syncDir(git), syncFile(filepath.Join(git, "config"))); err != nil {
		m.log.Warn("could not flush the configuration of a space's clone", "space", id, "error", err)
	}
	return nil
}

func syncFile(name string) error {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func statusOf(r *store.Remote) space.RemoteStatus {
	return space.RemoteStatus{State: r.State, Kind: r.ErrorKind, Error: r.LastError, LastGood: r.LastGood, RemoteTip: r.RemoteTip, LastSync: r.LastSync}
}

// remoteOptions is what a space is opened (or connected) with.
func (m *Manager) remoteOptions(id string, r *store.Remote) *space.RemoteOptions {
	return &space.RemoteOptions{
		URL: r.URL, Branch: r.Branch, Cred: m.credential(id, r), Status: statusOf(r),
		OnStatus:   m.persistStatus(id),
		NetTimeout: m.opt.NetTimeout, FetchFresh: m.opt.FetchFresh, FailFast: m.opt.FailFast,
		Runner: m.watchFilter(r.URL, m.opt.RemoteRunner), AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe,
		OnPush: func(commit string) { m.notePush(id, commit) },
		// What is known of the host, from memory; a connection asks the host
		// first when it has not been asked (connectRemote).
		Partial: m.partialCached(r.URL),
	}
}

// persistStatus is the callback that keeps the database and the list of
// spaces' sync states in line with a space's remote.
func (m *Manager) persistStatus(id string) func(space.RemoteStatus) {
	return func(st space.RemoteStatus) {
		prev := ""
		if m.single == nil {
			m.mu.Lock()
			known := m.syncs != nil
			prev = m.syncs[id]
			m.mu.Unlock()
			if !known {
				// The states are read once before the first change is noted, so that
				// the first change of a run is told from the state it was in.
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				prev = m.syncStates(ctx)[id]
				cancel()
			}
		}
		m.setSync(id, st.State)
		defer m.syncNotice(id, prev, st)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := store.UpdateRemoteStatus(ctx, m.opt.Store.Q(), id, store.RoleContent, store.RemoteStatus{
			State: st.State, ErrorKind: st.Kind, LastError: st.Error, LastGood: st.LastGood, RemoteTip: st.RemoteTip, LastSync: st.LastSync,
		}, m.opt.Now())
		if err != nil {
			m.log.Warn("could not store the state of a remote", "space", id, "error", err)
		}
	}
}

// --- sync states ----------------------------------------------------------------

// syncState is what Info.Sync says for a space: "local" or the remote's state.
func (m *Manager) syncStates(ctx context.Context) map[string]string {
	m.mu.Lock()
	if m.syncs != nil {
		out := m.syncs
		m.mu.Unlock()
		return out
	}
	m.mu.Unlock()
	states, err := store.RemoteStates(ctx, m.opt.Store.Q())
	if err != nil {
		m.log.Warn("could not read the states of the remotes", "error", err)
		return map[string]string{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.syncs == nil {
		m.syncs = states
	}
	return m.syncs
}

func (m *Manager) setSync(id, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.syncs == nil {
		return // loaded from the database on first use
	}
	if state == "" {
		delete(m.syncs, id)
	} else {
		m.syncs[id] = state
	}
}

// withSync fills in Info.Sync. The list of spaces is cached; the sync state
// changes by itself, so it is read at the end, not cached with it. An error when
// where the attachments are cannot be read.
func (m *Manager) withSync(ctx context.Context, in []Info) ([]Info, error) {
	if m.single != nil {
		return in, nil
	}
	states := m.syncStates(ctx)
	m.loadDisabled(ctx) // on failure nothing is shown as disabled here; Open still refuses
	icons := m.iconTable(ctx)
	m.mu.Lock()
	out := make([]Info, len(in))
	for i, x := range in {
		x.Sync = "local"
		if st, ok := states[x.ID]; ok {
			x.Sync = st
		}
		x.Disabled = m.disabled[x.ID]
		x.Icon = IconOfKey(icons[x.ID])
		out[i] = x
	}
	m.mu.Unlock()
	ids := make([]string, len(in))
	for i, x := range in {
		ids[i] = x.ID
	}
	modes, err := m.AssetsModes(ctx, ids)
	if err != nil {
		return nil, err
	}
	// A failed lookup leaves the notices out.
	notices, _ := m.noticesOf(ctx, ids)
	for i := range out {
		out[i].Cache = m.cacheOf(out[i].ID, out[i].Sync != "local")
		if out[i].Cache == "archived" || out[i].Cache == "restoring" {
			out[i].ArchivedAt, out[i].Restore = m.archiveNotes(ctx, out[i].ID)
		}
		out[i].Assets = modes[out[i].ID]
		n := notices[out[i].ID]
		out[i].RemoteNotice, out[i].AssetsRemoteNotice, out[i].AssetsRequired = n.notes, n.assets, n.assetsRequired
	}
	return out, nil
}

// withSyncOne is withSync for one space.
func (m *Manager) withSyncOne(ctx context.Context, in Info) (Info, error) {
	out, err := m.withSync(ctx, []Info{in})
	if err != nil {
		return Info{}, err
	}
	return out[0], nil
}

// --- the owner's operations ------------------------------------------------------

func (m *Manager) viewOf(h *Handle, r *store.Remote) *RemoteView {
	v := &RemoteView{URL: r.URL, Branch: r.Branch, CredType: r.CredType, Username: r.Username, State: r.State, LastSync: r.LastSync, Error: r.LastError}
	if r.State == store.RemoteError {
		v.ErrorCode = r.ErrorKind
	}
	if st, ok := h.Space.Remote(); ok {
		v.State, v.LastSync, v.Error = st.State, st.LastSync, st.Error
		v.ErrorCode = ""
		if st.State == space.RemoteError {
			v.ErrorCode = st.Kind
		}
		if st.State == space.RemoteRewritten {
			v.Rewritten = &Rewritten{LastGood: st.LastGood, Remote: st.RemoteTip}
		}
	}
	v.Provider = r.Provider
	if v.Provider == "" {
		v.Provider = store.ProviderGit
	}
	if r.CredType == CredConnection {
		v.Connection = m.connectionView(r)
	}
	if !m.PushEnabled() {
		v.Updates = Updates{Mode: UpdatesPoll, Reason: ReasonNoPublicURL}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		p, err := store.GetRemotePush(ctx, m.opt.Store.Q(), r.SpaceID)
		if err != nil {
			p = nil
		}
		v.Updates = m.updatesOf(ctx, r, p)
		cancel()
	}
	if r.CredType == CredSSH {
		v.PublicKey = r.PubKey
		v.Fingerprint, _ = gitstore.Fingerprint(r.PubKey)
		v.HostKey = gitstore.HostKeyFingerprint(m.knownHosts(r.SpaceID))
	}
	return v
}

// connectionView says what a connection credential is: no secret, only where it points.
func (m *Manager) connectionView(r *store.Remote) *ConnectionView {
	g := &ConnectionView{Via: r.Via, InstallationID: r.InstallationID, RepoID: r.RepoID, UserID: r.CredUserID, Target: r.TargetID}
	if r.TargetID != "" {
		// One row by id, read only for a space at a target.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if t, err := store.GetStorageTarget(ctx, m.opt.Store.Q(), r.TargetID); err == nil {
			g.TargetSite = t.Owner == store.SiteOwner
		}
		cancel()
	}
	if u, err := url.Parse(r.URL); err == nil {
		// The account is the namespace: a person's, an organisation's, or a group
		// with its subgroups.
		full := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
		g.Account = full[:max(strings.LastIndex(full, "/"), 0)]
	}
	if r.Via == connections.ViaUser && r.CredUserID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// The person is looked up in the space's tenant only: a credential of
		// someone elsewhere (which connecting refuses) shows no name.
		if sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), r.SpaceID); err == nil { // the space being viewed, by id
			if u, err := store.GetUser(ctx, m.opt.Store.Q(), store.InTenant(sp.TenantID), r.CredUserID); err == nil {
				g.Username = u.Username
				if m.githubProvider(r.Provider) || r.Provider == "" {
					prov := r.Provider
					if prov == "" {
						prov = store.ProviderGitHub
					}
					if a, err := store.GetRepoLink(ctx, m.opt.Store.Q(), prov, r.CredUserID); err == nil {
						g.Login = a.Login
					}
				} else if p, ok := m.opt.Connections.Get(r.Provider); ok {
					if c, ok := p.(connections.Connected); ok {
						g.Login = c.Login(ctx, r.CredUserID)
					}
				}
			}
		}
	}
	return g
}

// Remote returns the remote of the space, or ErrNoRemote when it is local.
func (m *Manager) Remote(ctx context.Context, h *Handle) (*RemoteView, error) {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), h.Info.ID, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !r.Connected()) {
		return nil, ErrNoRemote
	}
	if err != nil {
		return nil, err
	}
	return m.viewOf(h, r), nil
}

// SSHKey makes (or returns) the SSH key pair of the space. rotate replaces it,
// only while the space is local.
func (m *Manager) SSHKey(ctx context.Context, h *Handle, rotate bool) (publicKey, fingerprint string, err error) {
	if m.single != nil {
		return "", "", ErrNotFound
	}
	box, err := m.box()
	if err != nil {
		return "", "", err
	}
	id := h.Info.ID
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", "", err
	}
	if err == nil && r.PubKey != "" && !rotate {
		fp, _ := gitstore.Fingerprint(r.PubKey)
		return r.PubKey, fp, nil
	}
	if err == nil && r.Connected() {
		return "", "", ErrConnected
	}
	k, err := gitstore.GenerateSSHKey("petalbook-" + id)
	if err != nil {
		return "", "", err
	}
	enc, err := box.Seal(id, "ssh-key", k.Private)
	if err != nil {
		return "", "", err
	}
	row := store.Remote{SpaceID: id, Branch: "main", CredType: CredSSH, PrivKeyEnc: enc, PubKey: k.Public, State: store.RemoteLocal, Updated: m.opt.Now()}
	if err := store.PutRemote(ctx, m.opt.Store.Q(), row); err != nil {
		return "", "", err
	}
	return k.Public, k.Fingerprint, nil
}

// sameTenant refuses a via "user" credential of someone outside an
// organization's space: a person's connection syncs only spaces of their own
// tenant. A space of the personal home is anybody's who manages it, a member of
// an organization too (whom the home's scope does not reach); that right is
// asked by the callers, their routes or their jobs.
func (m *Manager) sameTenant(ctx context.Context, provider, tenantID, userID string) error {
	scope := store.InTenant(tenantID)
	if tenantID == store.DefaultTenantID {
		scope = store.AllTenants()
	}
	_, err := store.GetUser(ctx, m.opt.Store.Q(), scope, userID)
	if errors.Is(err, store.ErrNotFound) {
		return &connections.Error{Provider: provider, Code: connections.CodeForbidden, Status: http.StatusForbidden,
			Msg: "A connection syncs only spaces of its own tenant: use the App (via app), or let someone of the space's tenant connect it."}
	}
	return err
}

// spaceTenant is the tenant a space belongs to.
func (m *Manager) spaceTenant(ctx context.Context, id string) (string, error) {
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the caller has open, by id
	if err != nil {
		return "", err
	}
	return sp.TenantID, nil
}

// providerOf is the provider a connect request goes through: its own for a
// connection, "git" for a plain address.
func providerOf(req ConnectRequest) string {
	if req.CredType == CredConnection {
		return req.Provider
	}
	return store.ProviderGit
}

// Connect makes the space follow a remote repository. It does not return
// until the space and the remote agree (see space.Connect), or the connection
// has failed; a client that leaves does not end it (connectjob.go).
func (m *Manager) Connect(ctx context.Context, h *Handle, req ConnectRequest) (*RemoteView, error) {
	_, done, err := m.StartConnect(ctx, h, req)
	if err != nil {
		return nil, err
	}
	return m.ConnectOutcome(context.WithoutCancel(ctx), <-done)
}

// connectTarget is where a connect request leads.
type connectTarget struct {
	remote gitstore.Remote
	cred   *connections.Cred // CredType "connection"
	branch string
}

func (t connectTarget) repoID() int64 {
	if t.cred == nil {
		return 0
	}
	return t.cred.RepoID
}

// connectPolicy asks what the server's own settings say of a connect request;
// nothing of it uses the network. It returns the address of a plain remote.
func (m *Manager) connectPolicy(ctx context.Context, id string, req ConnectRequest) (gitstore.Remote, error) {
	var none gitstore.Remote
	if err := m.CheckCredential(ctx, id, req.CredType, providerOf(req)); err != nil {
		return none, err
	}
	tenant, err := m.spaceTenant(ctx, id)
	if err != nil {
		return none, err
	}
	old, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) {
		old = nil
	} else if err != nil {
		return none, err
	}
	if req.CredType == CredConnection {
		if !m.staysOnProvider(old, req.Provider) {
			if err := m.CheckPartial(ctx, tenant, req.Provider); err != nil {
				return none, err
			}
		}
		if req.Via == connections.ViaUser {
			return none, m.sameTenant(ctx, req.Provider, tenant, req.UserID)
		}
		return none, nil
	}
	remote, err := gitstore.ParseURL(req.URL, m.hostPolicy())
	if err != nil {
		return none, err
	}
	if staysOnHost(old, remote.URL) {
		return remote, nil
	}
	return remote, m.CheckPartialHost(ctx, tenant, remote)
}

// staysOnProvider is staysOnHost for a request that names a provider and no
// address yet.
func (m *Manager) staysOnProvider(old *store.Remote, id string) bool {
	if old == nil || !old.Connected() {
		return false
	}
	p, err := m.provider(id)
	if err != nil {
		return false
	}
	d := p.Descriptor()
	return old.Provider == d.ID || d.Host != "" && remotehosts.Key(old.URL) == remotehosts.ProviderKey("", d.Host)
}

// connectTarget checks that the credential and the address may be used for the
// space, and resolves a connection.
func (m *Manager) connectTarget(ctx context.Context, id string, req ConnectRequest) (connectTarget, error) {
	var t connectTarget
	remote, err := m.connectPolicy(ctx, id, req)
	if err != nil {
		return t, err
	}
	t.remote = remote
	if req.CredType == CredConnection {
		sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the caller has open, by id
		if err != nil {
			return t, err
		}
		if t.remote, t.cred, err = m.resolveConnection(ctx, connections.ScopeOfSpace(sp.TenantID, sp.Personal), req); err != nil {
			return t, err
		}
	}
	t.branch = strings.TrimSpace(req.Branch)
	if t.branch == "" {
		t.branch = "main"
	}
	if err := gitstore.ValidBranch(t.branch); err != nil {
		return t, fmt.Errorf("%w: %s is not a usable branch name", ErrInvalid, t.branch)
	}
	return t, nil
}

// connectAttempt is what a connection is about to store, from the remote row as
// it is now.
type connectAttempt struct {
	row store.Remote
	old *store.Remote // the row before this request
	// stored is the row as this request leaves it: a new SSH key is in it
	// before the space is connected.
	stored *store.Remote
	// assets is the attachment repository the space gets with it, nil for none.
	assets *store.Remote
	// begun is the first commit of the new history when the space began again
	// ("" when it did not); toBegin says that the space itself still has to
	// change to it. by is the person who asked.
	begun, by string
	toBegin   bool
	// leavesSite: the space goes from the site's organization to a repository of
	// its own.
	leavesSite bool
	// onAgain is space.RemoteOptions.OnAgain.
	onAgain func(commit string) error
}

func (m *Manager) lockedAttempt(ctx context.Context, id string, req ConnectRequest, to connectTarget, box sealer) (*connectAttempt, error) {
	lk := m.remoteLock(id)
	if err := lk.LockContext(ctx); err != nil {
		return nil, err
	}
	defer lk.Unlock()
	return m.connectAttempt(ctx, id, req, to, box)
}

// targetFree asks checkRepoFree of the repository the request leads to.
func (m *Manager) targetFree(ctx context.Context, id string, req ConnectRequest, to connectTarget) error {
	prov := store.ProviderGit
	if to.cred != nil {
		prov = req.Provider
	}
	return m.checkRepoFree(ctx, id, store.RoleContent, prov, to.repoID(), to.remote.URL)
}

// checkTarget repeats what of connectTarget needs no network: it was asked
// before the lock was waited for.
func (m *Manager) checkTarget(ctx context.Context, id string, req ConnectRequest, to connectTarget) error {
	if _, err := m.connectPolicy(ctx, id, req); err != nil {
		return err
	}
	if req.CredType == CredConnection {
		p, err := m.provider(req.Provider)
		if err != nil {
			return err
		}
		if err := m.hostAllowed(p); err != nil {
			return err
		}
	}
	return m.targetFree(ctx, id, req, to)
}

// claimRepo keeps the address for the space just before its history is pushed
// there: not earlier, so that nobody is kept off an address by a connection
// that has pushed nothing yet.
func (m *Manager) claimRepo(ctx context.Context, id string, req ConnectRequest, to connectTarget) error {
	if err := m.claimMu.LockContext(ctx); err != nil {
		return err
	}
	defer m.claimMu.Unlock()
	if err := m.checkTarget(ctx, id, req, to); err != nil {
		return err
	}
	return m.reserveRepo(id, to.remote.URL)
}

// connectAttempt checks that the repository may be taken and builds the row.
// What it says holds only for a caller that holds the space's remote lock.
func (m *Manager) connectAttempt(ctx context.Context, id string, req ConnectRequest, to connectTarget, box sealer) (*connectAttempt, error) {
	remote, ghCred, branch := to.remote, to.cred, to.branch
	if err := m.checkTarget(ctx, id, req, to); err != nil {
		return nil, err
	}
	old, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	row := store.Remote{SpaceID: id, URL: remote.URL, Branch: branch, State: store.RemoteOK}
	leaves := false
	if old != nil {
		row.PrivKeyEnc, row.PubKey, row.TokenEnc, row.Username = old.PrivKeyEnc, old.PubKey, old.TokenEnc, old.Username
		if old.TargetID != "" {
			// A space made at the organisation's target stays at it: the same
			// repository may be connected again, never another. One in the site's
			// organization may leave it for a repository of its own.
			switch {
			case old.URL == remote.URL && req.CredType == CredConnection && req.Via != connections.ViaUser:
				row.TargetID = old.TargetID
			default:
				if old.URL == remote.URL {
					return nil, ErrTargetBound
				}
				if err := m.mayLeaveTarget(ctx, id, old); err != nil {
					return nil, err
				}
				leaves = true
			}
		}
	}
	switch req.CredType {
	case CredToken:
		if remote.Scheme != "https" && remote.Scheme != "http" && remote.Scheme != "file" { // http and file only exist in tests
			return nil, fmt.Errorf("%w: a token goes with an https address; use an ssh key for %s", ErrInvalid, remote.URL)
		}
		row.CredType = CredToken
		if u := strings.TrimSpace(req.Username); u != "" {
			row.Username = u
		} else if row.Username == "" {
			row.Username = "x-access-token"
		}
		if strings.ContainsAny(row.Username, " \t\r\n:\x00") {
			return nil, fmt.Errorf("%w: the user name is not usable", ErrInvalid)
		}
		if req.Token != "" {
			if strings.ContainsAny(req.Token, "\r\n\x00") || len(req.Token) > 4096 {
				return nil, fmt.Errorf("%w: the token is not usable", ErrInvalid)
			}
			if row.TokenEnc, err = box.Seal(id, "token", []byte(req.Token)); err != nil {
				return nil, err
			}
		} else if old == nil || old.TokenEnc == "" {
			return nil, fmt.Errorf("%w: a token is required", ErrInvalid)
		} else if prev, perr := gitstore.ParseURL(old.URL, m.hostPolicy()); perr != nil || prev.Scheme != remote.Scheme || prev.Host != remote.Host || gitstore.CredentialScope(prev.URL) != gitstore.CredentialScope(remote.URL) {
			// A stored token was given for one host and port. It is not sent to
			// another because the address was edited.
			return nil, fmt.Errorf("%w: the address is on another host now; enter the token for it", ErrInvalid)
		}
	case CredSSH:
		if remote.Scheme != "ssh" {
			return nil, fmt.Errorf("%w: an ssh key goes with an ssh address (git@host:path); use a token for %s", ErrInvalid, remote.URL)
		}
		row.CredType = CredSSH
		if row.PrivKeyEnc == "" {
			if err := m.firstKey(ctx, id, &row, box); err != nil {
				return nil, err
			}
		}
	case CredConnection:
		// The credential holds no secret of its own: whatever the space had
		// before (a deploy key, a token) goes, once the new connection works.
		row.CredType, row.Username, row.Provider = CredConnection, "", req.Provider
		row.PrivKeyEnc, row.PubKey, row.TokenEnc = "", "", ""
		row.Via, row.InstallationID, row.RepoID, row.CredUserID = ghCred.Via, ghCred.InstallationID, ghCred.RepoID, ghCred.UserID
	default:
		return nil, fmt.Errorf("%w: credential.type must be ssh, token or connection", ErrInvalid)
	}
	row.Updated = m.opt.Now()
	stored, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) {
		stored = nil
	} else if err != nil {
		return nil, err
	}
	return &connectAttempt{row: row, old: old, stored: stored, leavesSite: leaves}, nil
}

// mayLeaveTarget: a space in the site's organization may go to a repository of
// its own, one at its organization's target stays there.
func (m *Manager) mayLeaveTarget(ctx context.Context, id string, old *store.Remote) error {
	t, err := store.GetStorageTarget(ctx, m.opt.Store.Q(), old.TargetID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil || t.Owner != store.SiteOwner {
		return ErrTargetBound
	}
	return m.attachmentsMayLeave(ctx, id)
}

// attachmentsMayLeave refuses a space whose attachments are in a repository of the
// site's organization. One that has a repository for them there and all of them on
// the server's disk still, as after a move that failed, leaves nothing behind.
func (m *Manager) attachmentsMayLeave(ctx context.Context, id string) error {
	a, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || err == nil && (a.URL == "" || a.MovedBack()) {
		return nil
	}
	if err != nil {
		return errPlaceUnknown(err)
	}
	if on, err := m.onDisk(ctx, id); err != nil {
		return err
	} else if !on {
		return errSiteAttachments
	}
	if m.moveActive(ctx, a) {
		return assetsConflict("The attachments are being moved.")
	}
	return nil
}

// errSiteAttachments: the attachments would be left in a repository that is about
// to be deleted.
var errSiteAttachments = connectConflict("its attachments are in a repository of the site's storage organization; move them back into the space first (POST …/remote/assets/move-back), then connect it")

// auditLeftSite writes the row of a space that went from the site's organization
// to a repository of its own.
func (m *Manager) auditLeftSite(ctx context.Context, q store.Q, id, tenant, by string, kept bool) error {
	d := map[string]any{"space": id, "from": ModeSite, "to": ModeOwn}
	if kept {
		d["repositoryKept"] = true
	}
	detail, err := json.Marshal(d)
	if err != nil {
		return err
	}
	now := m.opt.Now()
	return store.InsertAudit(ctx, q, []store.AuditRow{{ID: store.NewAuditID(now), At: now.UTC(), Kind: "space_storage_moved", Actor: by, Detail: string(detail), TenantID: tenant}})
}

// tookAll reports that everything on the branch of old is in the space's history:
// only then may that repository be deleted. Asked after the space has left it, so
// that what somebody pushed there at the last moment counts.
func (m *Manager) tookAll(ctx context.Context, id string, old *store.Remote) bool {
	if old == nil || !old.Connected() {
		return false
	}
	tip, err := m.remoteTip(ctx, id, old, m.credential(id, old))
	if err != nil || tip == "" {
		return false
	}
	root, _ := m.paths(id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	in, err := repo.IsAncestor(ctx, tip, repo.Head(ctx))
	return err == nil && in // a commit the clone does not know is an error
}

// leaveSite records that the space left the site's organization: its
// repositories there are deleted recycle.days later, but for one that holds, or
// may hold, what the space has not (keep).
func (m *Manager) leaveSite(ctx context.Context, q store.Q, id string, keep bool) error {
	if keep {
		if err := store.KeepSiteRepo(ctx, q, id); err != nil {
			return err
		}
		m.log.Warn("a repository in the site's organization is kept: it may hold what the space that left it does not have", "space", id)
	}
	_, err := store.LeaveSiteReposBehind(ctx, q, id, m.opt.Now())
	return err
}

// firstKey gives row the space's SSH key, making one when it has none yet.
func (m *Manager) firstKey(ctx context.Context, id string, row *store.Remote, box sealer) error {
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	// Another request may have made it since the row was read.
	cur, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && cur.PrivKeyEnc != "" {
		row.PrivKeyEnc, row.PubKey = cur.PrivKeyEnc, cur.PubKey
		return nil
	}
	k, err := gitstore.GenerateSSHKey("petalbook-" + id)
	if err != nil {
		return err
	}
	if row.PrivKeyEnc, err = box.Seal(id, "ssh-key", k.Private); err != nil {
		return err
	}
	row.PubKey = k.Public
	// Kept even if connecting fails, so the public key can be added to the
	// repository. For a space that is connected already (it is changing from a
	// token to a key) only the key is added to its row: the row keeps saying
	// what the space follows until the new connection works.
	keyOnly := *row
	keyOnly.URL, keyOnly.State, keyOnly.Updated = "", store.RemoteLocal, m.opt.Now()
	if err == nil && cur.Connected() {
		keyOnly = *cur
		keyOnly.PrivKeyEnc, keyOnly.PubKey = row.PrivKeyEnc, row.PubKey
	}
	return store.PutRemote(ctx, m.opt.Store.Q(), keyOnly)
}

// finishConnect switches the space to the remote of the attempt. uploaded is
// the known_hosts file the history was uploaded with, "" when nothing was
// uploaded ahead. The caller holds the space's remote lock.
func (m *Manager) finishConnect(ctx context.Context, h *Handle, a *connectAttempt, uploaded string) (*RemoteView, error) {
	id, row, old := h.Info.ID, a.row, a.old
	defer m.unsettle(id)()
	// From the switch on the space takes nothing of a guest, and none is half way in.
	defer m.guests.keepOut(id)()
	restoreHosts, dropOldHosts := func() {}, func() {}
	kh := m.knownHosts(id)
	moved := old == nil || old.URL != row.URL
	switch {
	case row.CredType == CredSSH && old != nil && moved:
		// Host keys are trusted per connection: a changed address starts afresh.
		// The old file is set aside, not deleted, until the new connection works:
		// if it fails the space keeps following the old remote with the host key
		// it trusted. One set aside by a switch that was cut is that key: it is
		// not written over.
		if _, err := os.Stat(kh + ".old"); errors.Is(err, os.ErrNotExist) {
			os.Rename(kh, kh+".old")
		}
		restoreHosts = func() { os.Rename(kh+".old", kh) }
		dropOldHosts = func() { os.Remove(kh + ".old") }
	case row.CredType == CredConnection && old != nil && old.CredType == CredSSH:
		dropOldHosts = func() { os.Remove(kh) }
	}
	if row.CredType == CredSSH && moved {
		// The host key the job asked the repository with is the one the switch is
		// held to. It is copied: a later run needs it when this switch fails.
		b, err := os.ReadFile(kh + ".new")
		if err == nil {
			err = os.WriteFile(kh, b, 0o600)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			restoreHosts()
			return nil, err
		}
	}
	// The row names the old remote until it is stored: what the engine reports
	// of the new one is held back until then.
	g := &gatedStatus{persist: m.persistStatus(id)}
	// After an upload the clone has everything: it stays a full one.
	connect := func(ro space.RemoteOptions) error {
		ro.OnStatus = g.note
		if uploaded != "" {
			ro.Partial = false
		}
		if a.toBegin {
			ro.Partial, ro.Again, ro.OnAgain = false, a.begun, a.onAgain
		}
		return h.Space.Connect(ctx, ro)
	}
	tenant, err := m.spaceTenant(ctx, id)
	if err != nil {
		restoreHosts()
		return nil, err
	}
	filtered, err := m.requireFilter(ctx, tenant, old, &row, m.credential(id, &row))
	if err == nil {
		err = m.connectRemote(ctx, id, &row, uploaded == "" && !a.toBegin, filtered, connect)
	}
	if err != nil {
		restoreHosts()
		return nil, m.plainConnectError(id, err)
	}
	st, _ := h.Space.Remote()
	row.State, row.LastGood, row.LastSync = st.State, st.LastGood, st.LastSync
	err = m.moveHook(ctx, id, "connect:switched")
	if errors.Is(err, ErrMoveCrash) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err == nil {
		// The space follows the new remote by now: the row is stored whatever
		// has become of the request.
		keep := a.leavesSite && (a.begun != "" || !m.tookAll(ctx, id, old))
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		sent := false // see recordMade
		err = m.opt.Store.Tx(sctx, func(q store.Q) error {
			if err := store.LockSpace(sctx, q, id); err != nil { // see recordMade
				return err
			}
			if a.leavesSite {
				if err := m.leaveSite(sctx, q, id, keep); err != nil {
					return err
				}
				// Attachments that came back from a repository there left its row.
				if err := store.DeleteRemote(sctx, q, id, store.RoleAssets); err != nil {
					return err
				}
				if err := m.auditLeftSite(sctx, q, id, tenant, a.by, keep); err != nil {
					return err
				}
			}
			if a.assets != nil {
				if err := store.PutRemote(sctx, q, *a.assets); err != nil {
					return err
				}
			}
			if a.begun != "" {
				if err := m.auditBegun(sctx, q, id, tenant, a.by); err != nil {
					return err
				}
			}
			if err := store.PutRemote(sctx, q, row); err != nil {
				return err
			}
			sent = true
			return nil
		})
		cancel()
		if err == nil {
			err = m.moveHook(ctx, id, "connect:recorded")
		}
		if err != nil {
			made, uerr := m.recordMade(ctx, id, err, sent, func(ctx context.Context, q store.Q) (bool, error) {
				cur, err := store.GetRemote(ctx, q, id, store.RoleContent)
				if errors.Is(err, store.ErrNotFound) {
					return false, nil
				}
				// PutRemote fills in what row leaves out: only what says which switch it is.
				return err == nil && cur.URL == row.URL && cur.Branch == row.Branch && cur.CredType == row.CredType && cur.TokenEnc == row.TokenEnc &&
					cur.PrivKeyEnc == row.PrivKeyEnc && cur.RepoID == row.RepoID && cur.TargetID == row.TargetID && cur.LastGood == row.LastGood, err
			})
			if uerr != nil {
				return nil, uerr
			}
			if made {
				err = nil
			}
		}
	}
	if err != nil {
		restoreHosts() // before the old remote is connected again
		if berr := m.followBefore(ctx, id, h.Space, old); berr != nil {
			m.log.Error("a space could not follow what it followed after its new remote could not be stored", "space", id, "error", berr)
			berr = m.plainConnectError(id, berr)
			return nil, finalError{errors.Join(err, fmt.Errorf("the space could not be put back on its old remote (it still has everything, and the next start follows the old remote): %w", berr))}
		}
		return nil, finalError{err}
	}
	if err := m.moveHook(ctx, id, "connect:stored"); errors.Is(err, ErrMoveCrash) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	g.release()
	dropOldHosts()
	m.setSync(id, row.State)
	if a.leavesSite {
		m.removeAssetsDir(id)
	}
	m.markCache(id, h.Space)
	m.schedulePull(id)
	// The hook of the remote it followed goes, and the new one gets its own.
	m.dropHook(ctx, old)
	m.ensureHook(ctx, &row, true)
	m.keepOutOnDisk(ctx, id, h.Space)
	return m.viewOf(h, &row), nil
}

// keepOutOnDisk has the repository a space with attachments on the disk follows now leave
// /assets/ out. After the switch, never before: a commit of its own would make a space
// nobody has written in one that cannot take over what a repository has.
func (m *Manager) keepOutOnDisk(ctx context.Context, id string, sp *space.Space) {
	if on, err := m.onDisk(ctx, id); err == nil && on {
		m.ignoreAssets(ctx, id, sp)
	}
}

// followBefore puts the space back on what it followed before its switch: the
// remote of old, or nothing.
func (m *Manager) followBefore(ctx context.Context, id string, sp *space.Space, old *store.Remote) error {
	if old == nil || !old.Connected() {
		return sp.Disconnect()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	return m.connectRetry(ctx, sp, *m.remoteOptions(id, old))
}

// schedulePull makes an open space due for its first pull one interval from
// now (it has just been synced by connecting).
func (m *Manager) schedulePull(id string) {
	m.mu.Lock()
	if e := m.open[id]; e != nil && m.opt.PullInterval > 0 {
		e.nextPull = m.opt.Now().Add(jittered(m.opt.PullInterval))
	}
	m.mu.Unlock()
}

// Disconnect makes the space local again. Nothing is changed on the remote;
// the credential is deleted.
func (m *Manager) Disconnect(ctx context.Context, h *Handle) error {
	if m.single != nil {
		return ErrNotFound
	}
	id := h.Info.ID
	if err := m.refuseWhileMoving(id); err != nil {
		return err
	}
	if err := m.CheckRemoval(ctx, id); err != nil {
		return err
	}
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	if err := m.refuseWhileMoving(id); err != nil {
		return err // a connection was asked for while the lock was waited for
	}
	// An attachment repository that has the attachments stays connected.
	if row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err != nil && !errors.Is(err, store.ErrNotFound) {
		return errPlaceUnknown(err)
	} else if err == nil && row.URL != "" {
		if m.moveActive(ctx, row) {
			return assetsConflict("The attachments are being moved.")
		}
		if on, perr := m.onDisk(ctx, id); perr != nil {
			return perr
		} else if on {
			// They were to move there and are all on the server's disk: it goes too.
			if err := m.dropAssets(ctx, id); err != nil {
				return err
			}
		}
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return err
	} else if sb != nil {
		return assetsConflict("The space keeps its attachments in the bucket; move them back into the space first (POST …/remote/assets/move-back).")
	}
	// A local space is the complete copy: a partial clone is made whole first
	// (it waits for the fetch like any restore, and fails with the space still
	// following its remote).
	if err := h.Space.MakeFull(ctx); err != nil {
		return err
	}
	defer m.unsettle(id)()
	if err := m.disconnectClone(id, h.Space); err != nil {
		return err
	}
	if old, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent); err == nil {
		m.dropHook(ctx, old)
	}
	if err := store.DeleteRemote(ctx, m.opt.Store.Q(), id, store.RoleContent); err != nil {
		return err
	}
	// The token of a connection that failed is a credential too.
	if err := store.ForgetRemoteAttempt(ctx, m.opt.Store.Q(), id); err != nil {
		return err
	}
	os.Remove(m.knownHosts(id))
	m.setSync(id, "")
	return nil
}

// Sync fetches the remote now.
func (m *Manager) Sync(ctx context.Context, h *Handle) (*RemoteView, error) {
	r, err := m.stored(ctx, h)
	if err != nil {
		return nil, err
	}
	h.Space.ClearNotice()
	// An unreachable remote is not an error of this call: the view says so.
	var ue *space.UnavailableError
	if err = m.pullFollowing(ctx, h.Info.ID, h.Space, true); err == nil {
		if r, err = m.stored(ctx, h); err != nil { // at another address, perhaps
			return nil, err
		}
	}
	m.refreshIcon(ctx, h.Info.ID, h.Space) // what the pull brought
	m.refreshName(ctx, h.Info.ID, h.Space)
	m.refreshInbox(ctx, h.Info.ID, h.Space)
	if err != nil && !errors.As(err, &ue) {
		return nil, err
	}
	return m.viewOf(h, r), nil
}

// Accept accepts a rewritten remote history.
func (m *Manager) Accept(ctx context.Context, h *Handle, commit string) (*RemoteView, error) {
	if err := m.refuseWhileMoving(h.Info.ID); err != nil {
		return nil, err
	}
	r, err := m.stored(ctx, h)
	if err != nil {
		return nil, err
	}
	if err := h.Space.Accept(ctx, commit); err != nil {
		return nil, err
	}
	return m.viewOf(h, r), nil
}

func (m *Manager) stored(ctx context.Context, h *Handle) (*store.Remote, error) {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), h.Info.ID, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !r.Connected()) {
		return nil, ErrNoRemote
	}
	return r, err
}

// --- the puller -------------------------------------------------------------------

// RunPull pulls the open spaces that follow a remote, every PullInterval each
// (about: it is jittered), until ctx ends. It does nothing when the interval is
// not positive.
func (m *Manager) RunPull(ctx context.Context) {
	if m.single != nil || m.opt.PullInterval <= 0 {
		return
	}
	// A restored site syncs nothing and makes no hook by itself while it is held.
	if !m.opt.Store.WaitReleased(ctx) {
		return
	}
	tick := m.opt.PullInterval / 4
	if tick > 5*time.Second {
		tick = 5 * time.Second
	}
	if tick < 20*time.Millisecond {
		tick = 20 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.pullWake:
		case <-t.C:
		}
		m.pullDue(ctx)
	}
}

func (m *Manager) wakePull() {
	select {
	case m.pullWake <- struct{}{}:
	default:
	}
}

// jittered is d plus or minus 20 percent.
func jittered(d time.Duration) time.Duration {
	return d - d/5 + time.Duration(rand.Int64N(int64(d)*2/5+1))
}

// pullDue pulls the spaces whose turn has come. The spaces are pinned while
// it works, so none is closed under it, but their last-use time is left alone.
func (m *Manager) pullDue(ctx context.Context) {
	now := m.opt.Now()
	var due []*opening
	ids := map[*opening]string{}
	sched := map[*opening]bool{}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	for id, e := range m.open {
		if e.closing != nil || e.nextPull.IsZero() || now.Before(e.nextPull) {
			continue
		}
		select {
		case <-e.done: // still being opened otherwise: e.sp is not settled
		default:
			continue
		}
		if e.sp == nil {
			continue
		}
		if _, ok := e.sp.Remote(); !ok {
			e.nextPull = time.Time{}
			continue
		}
		e.nextPull = now.Add(jittered(m.opt.PullInterval)) // until this pull says when the next is due
		e.pushed = false
		sched[e] = e.scheduled
		e.scheduled = false
		e.refs++
		due = append(due, e)
		ids[e] = id
	}
	m.mu.Unlock()
	if len(due) == 0 {
		return
	}
	sem := make(chan struct{}, pullWorkers)
	var wg sync.WaitGroup
	for _, e := range due {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() {
				<-sem
				m.mu.Lock()
				e.refs--
				m.mu.Unlock()
				wg.Done()
			}()
			if ctx.Err() != nil {
				return
			}
			var ue *space.UnavailableError
			before, _ := e.sp.Remote()
			err := m.pullFollowing(ctx, ids[e], e.sp, false)
			if err != nil && !errors.As(err, &ue) && ctx.Err() == nil && !errors.Is(err, space.ErrClosed) {
				m.log.Warn("pulling a remote failed", "error", err)
			}
			// A pull the interval asked for that finds commits no delivery had
			// announced: the notifications of this space cannot be trusted.
			if after, ok := e.sp.Remote(); ok && sched[e] && after.LastGood != "" && after.LastGood != before.LastGood && !m.ownPush(ids[e], after.LastGood) {
				m.noteMissed(ctx, ids[e])
			}
			m.refreshIcon(ctx, ids[e], e.sp)
			m.refreshName(ctx, ids[e], e.sp)
			m.refreshInbox(ctx, ids[e], e.sp)
			if e.sp.Assets() != nil {
				m.refreshAssets(ids[e], e.sp)
			}
			// A space told of pushes is pulled again only as a safety net.
			iv := m.pullIntervalOf(ctx, ids[e])
			m.mu.Lock()
			if !e.pushed {
				e.nextPull, e.scheduled = m.opt.Now().Add(jittered(iv)), true
			}
			m.mu.Unlock()
			// A space whose connection does not work is looked at again
			// only now and then; fixing the cause wakes it (ConnectionFixed).
			if st, ok := e.sp.Remote(); ok && st.State == space.RemoteError && space.IsConnectionKind(st.Kind) {
				m.mu.Lock()
				if !e.pushed {
					e.nextPull = m.opt.Now().Add(jittered(m.opt.ConnectionRetry))
				}
				m.mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

// PullNow pulls one open space immediately (tests, and "sync now").
func (m *Manager) PullNow(ctx context.Context, id string) error {
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	err = m.pullFollowing(ctx, id, sp, true)
	m.refreshIcon(ctx, id, sp)
	m.refreshName(ctx, id, sp)
	m.refreshInbox(ctx, id, sp)
	return err
}
