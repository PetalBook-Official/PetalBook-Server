package spaces

// Moving the attachments of a space from its attachment repository into another one
// (docs/api.md "Another attachment repository"), a move of the kind assets.move with
// the direction across. The new repository is filled in a directory of its own, and
// the space goes on with the old one until one change puts the new one in its place.
// Nothing of the old repository is written, emptied or deleted.
//
// The old repository is taken to be gone only when its platform said so: a failure
// that may pass never counts (lookOld).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// MoveAcross is the direction of a move from one attachment repository to another.
const MoveAcross = "across"

// probeAgain is how long a refusal by the old repository waits to be asked again.
const probeAgain = 2 * time.Second

// acrossGroup is how many files of unknown size are fetched at once.
const acrossGroup = 16

// acrossTo is the repository a move across goes to, as its row will be.
type acrossTo struct {
	URL            string `json:"url"`
	Branch         string `json:"branch"`
	CredType       string `json:"credType"`
	Username       string `json:"username,omitempty"`
	TokenEnc       string `json:"tokenEnc,omitempty"`
	PrivKeyEnc     string `json:"privKeyEnc,omitempty"`
	PubKey         string `json:"pubKey,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Via            string `json:"via,omitempty"`
	InstallationID int64  `json:"installationId,omitempty"`
	RepoID         int64  `json:"repoId,omitempty"`
	CredUserID     string `json:"credUserId,omitempty"`
	TargetID       string `json:"targetId,omitempty"`
}

func toAcross(r store.Remote) *acrossTo {
	return &acrossTo{r.URL, r.Branch, r.CredType, r.Username, r.TokenEnc, r.PrivKeyEnc, r.PubKey, r.Provider, r.Via, r.InstallationID, r.RepoID, r.CredUserID, r.TargetID}
}

func (t *acrossTo) row(id string) store.Remote {
	return store.Remote{SpaceID: id, Role: store.RoleAssets, URL: t.URL, Branch: t.Branch, CredType: t.CredType, Username: t.Username, TokenEnc: t.TokenEnc,
		PrivKeyEnc: t.PrivKeyEnc, PubKey: t.PubKey, Provider: t.Provider, Via: t.Via, InstallationID: t.InstallationID, RepoID: t.RepoID,
		CredUserID: t.CredUserID, TargetID: t.TargetID, State: store.RemoteOK}
}

// AssetsUnreachableError refuses to move the attachments of a space whose attachment
// repository is gone, or refuses its credential, without startAgain. Files is how many
// files the server has no copy of and Bytes their size; -1 is not known.
type AssetsUnreachableError struct{ Files, Bytes int64 }

// Code is what the refusal is called.
func (e *AssetsUnreachableError) Code() string { return codeAttachmentsUnreachable }

func (e *AssetsUnreachableError) Error() string {
	return "The attachment repository the space has is gone or refuses its credential. Send startAgain to take the new one with the files the server has a copy of."
}

// --- the look at the old repository ---------------------------------------------------

// oldAway is the answer while nothing can be said of the old repository.
func oldAway(cause error) error {
	return &space.UnavailableError{Msg: "The attachment repository the space has cannot be reached now; nothing was changed. Try again.", Err: cause}
}

// refusedRemote reports that the platform answered that the repository is not there
// or that the credential is refused, and not that it could not be asked.
func refusedRemote(err error) bool {
	var ce *gitstore.CredentialError
	if errors.As(err, &ce) {
		return !ce.Offline && ce.Code != connections.CodeNotConfigured
	}
	if gitstore.KindOf(err) == gitstore.KindAuth {
		return true
	}
	var ge *gitstore.GitError
	if !errors.As(err, &ge) {
		return false
	}
	low := strings.ToLower(ge.Stderr)
	return strings.Contains(low, "fatal: repository '") && strings.Contains(low, "' not found")
}

// lookOld reads the attachment repository the space has. gone is true when its platform
// says that it is not there or refuses the credential, twice with a pause, and the
// platform, asked by the repository's id where it gives one, does not have it either.
// An error is anything else that keeps it from being read: nothing is known then.
func (m *Manager) lookOld(ctx context.Context, id string) (gone bool, err error) {
	r, row, err := m.assetRepo(ctx, id)
	if err != nil {
		return false, oldAway(err)
	}
	if r == nil {
		return false, ErrNoAssets
	}
	for try := 0; ; try++ {
		if _, _, err = r.Refresh(ctx, true); err == nil {
			return false, nil
		}
		if !refusedRemote(err) || ctx.Err() != nil {
			return false, oldAway(err)
		}
		if try > 0 {
			break
		}
		wait := m.opt.ProbeAgain
		if wait <= 0 {
			wait = probeAgain
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return false, oldAway(ctx.Err())
		}
	}
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, repo, to, lerr := m.locate(lctx, row)
	var ce *connections.Error
	var cred *gitstore.CredentialError
	switch {
	case errors.Is(lerr, errNoLocator):
		return true, nil
	case lerr == nil:
		// The platform has it. Where it is at another address the space follows it.
		if to == "" {
			return false, oldAway(err)
		}
		if ferr := m.followAssets(ctx, id, p, row, repo, to); ferr != nil {
			return false, oldAway(ferr)
		}
		if r, _, err = m.assetRepo(ctx, id); err == nil && r != nil {
			_, _, err = r.Refresh(ctx, true)
		}
		if err != nil {
			return false, oldAway(err)
		}
		return false, nil
	case errors.As(lerr, &cred):
		if refusedRemote(cred) {
			return true, nil
		}
	case errors.As(lerr, &ce):
		if ce.Code != connections.CodeUnavailable && ce.Code != connections.CodeRateLimited && ce.Code != connections.CodeNotConfigured {
			return true, nil
		}
	}
	return false, oldAway(lerr)
}

// followAssets gives the attachment repository of the space the address its platform
// has it at now.
func (m *Manager) followAssets(ctx context.Context, id string, p connections.Provider, row *store.Remote, repo *connections.Repo, to string) error {
	if err := m.mayFollowTo(ctx, id, store.RoleAssets, p, row, repo, to); err != nil {
		return err
	}
	l := m.assetOpenLock(id)
	if err := l.LockContext(ctx); err != nil {
		return err
	}
	defer l.Unlock()
	m.forgetAssetRepo(id)
	clone := gitstore.New(gitstore.Options{Dir: m.assetsDir(id), Runner: m.gitRunner()})
	if err := clone.SetRemote(ctx, to); err != nil {
		return err
	}
	if err := store.SetRemoteURL(ctx, m.opt.Store.Q(), id, store.RoleAssets, row.URL, to); err != nil {
		return errors.Join(err, clone.SetRemote(context.WithoutCancel(ctx), row.URL))
	}
	return nil
}

// --- the copies the server has --------------------------------------------------------

// copies is where the server may have files of a space.
type copies struct {
	m    *Manager
	id   string
	sp   *space.Space
	rows map[string][]store.AttachmentCopy
}

func (m *Manager) copiesOf(ctx context.Context, id string, sp *space.Space) (*copies, error) {
	rows, err := store.AttachmentCopies(ctx, m.opt.Store.Q(), id)
	return &copies{m, id, sp, rows}, err
}

func isBlob(path, blob string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	sum, err := gitstore.BlobIDFrom(f, fi.Size())
	return err == nil && sum == blob
}

func writeTo(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := write(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// has reports whether the server has a copy of the file at rel with the content id.
func (c *copies) has(ctx context.Context, rel, blob string) bool {
	if cache := c.m.AssetCache(); cache != nil && cache.Has(c.id, blob) {
		return true
	}
	if isBlob(c.m.ownPath(c.id, rel), blob) {
		return true
	}
	for _, r := range c.rows[blob] {
		if r.Place == store.AttachmentsBucket {
			return true
		}
		if f, err := c.m.openKept(ctx, r.Attachment); err == nil {
			f.Close()
			return true
		}
	}
	return c.history().CatBlob(ctx, blob, io.Discard) == nil
}

// history is the space's own repository, which may have held the files once.
func (c *copies) history() *gitstore.Repo {
	return gitstore.New(gitstore.Options{Dir: c.sp.Root(), Runner: c.m.gitRunner()})
}

// write puts a copy of the file into path; dir is scratch for what has to be fetched
// from the bucket. false: the server has none.
func (c *copies) write(ctx context.Context, rel, blob, path, dir string) bool {
	from := func(open func() (io.ReadCloser, error)) bool {
		r, err := open()
		if err != nil {
			return false
		}
		defer r.Close()
		return writeTo(path, func(w io.Writer) error { _, err := io.Copy(w, r); return err }) == nil && isBlob(path, blob)
	}
	if cache := c.m.AssetCache(); cache != nil && from(func() (io.ReadCloser, error) {
		f, _, err := cache.Open(c.id, blob)
		return f, err
	}) {
		return true
	}
	if from(func() (io.ReadCloser, error) { return os.Open(c.m.ownPath(c.id, rel)) }) {
		return true
	}
	for _, r := range c.rows[blob] {
		if from(func() (io.ReadCloser, error) {
			p, err := c.m.keptPath(ctx, r.Place, r.Attachment, dir)
			if err != nil {
				return nil, err
			}
			return os.Open(p)
		}) {
			return true
		}
	}
	err := writeTo(path, func(w io.Writer) error { return c.history().CatBlob(ctx, blob, w) })
	return err == nil && isBlob(path, blob)
}

// unreachable is the refusal for an old repository that is gone.
func (m *Manager) unreachable(ctx context.Context, id string, sp *space.Space) error {
	c, err := m.copiesOf(ctx, id, sp)
	if err != nil {
		return err
	}
	r, _, err := m.assetRepo(ctx, id)
	if err != nil || r == nil || !r.Known() {
		_, none, err := c.namedFiles(ctx, nil)
		if err != nil {
			return err
		}
		return &AssetsUnreachableError{int64(len(none)), -1}
	}
	e := &AssetsUnreachableError{}
	for rel, blob := range r.Files() {
		if c.has(ctx, rel, blob) {
			continue
		}
		e.Files++
		if info, _ := r.Lookup(rel); info.Size >= 0 && e.Bytes >= 0 {
			e.Bytes += info.Size
		} else {
			e.Bytes = -1
		}
	}
	return e
}

// --- the request ----------------------------------------------------------------------

func (m *Manager) acrossDir(id string) string { return m.assetsDir(id) + ".across" }

// acrossKeep is how long the clone of the repository a move across was to go to
// stays after the move ended without the change.
const acrossKeep = 24 * time.Hour

// sweepAcross deletes the clones that moves across left behind.
func (m *Manager) sweepAcross(ctx context.Context) error {
	dirs, err := filepath.Glob(filepath.Join(filepath.Dir(m.assetsDir("_")), "*.across"))
	if err != nil || len(dirs) == 0 {
		return err
	}
	jobs, err := store.JobsUnderWay(ctx, m.opt.Store.Q(), MoveKind)
	if err != nil {
		return err
	}
	under := map[string]bool{}
	for _, j := range jobs {
		under[m.acrossDir(j.Subject)] = true
	}
	for _, dir := range dirs {
		if fi, err := os.Stat(dir); err != nil || under[dir] || m.opt.Now().Sub(fi.ModTime()) < acrossKeep {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

// openAcross opens the repository a move across goes to, and reads it.
func (m *Manager) openAcross(ctx context.Context, id string, row store.Remote) (*assetrepo.Repo, error) {
	cache := m.AssetCache()
	if cache == nil {
		return nil, errors.New("the attachment cache is not available")
	}
	repo, err := assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: m.acrossDir(id), URL: row.URL, Branch: row.Branch, Cred: m.credential(id, &row), Cache: cache,
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe, NetTimeout: m.opt.NetTimeout, FetchFresh: time.Nanosecond,
	})
	if err != nil {
		return nil, err
	}
	if _, _, err := repo.Refresh(ctx, true); err != nil {
		repo.Close()
		return nil, err
	}
	return repo, nil
}

// emptyForAcross refuses a repository that has files, other than those an earlier try
// of the space's move put there.
func (m *Manager) emptyForAcross(ctx context.Context, id string, repo *assetrepo.Repo) error {
	have := repo.Files()
	if len(have) == 0 {
		return nil
	}
	d := &diskMove{m: m, id: id, repo: repo}
	if err := d.byServer(ctx); err != nil {
		return err
	}
	for rel, blob := range have {
		if !d.mine[madeFile{rel, blob}] {
			return assetsConflict("That repository has files. The attachments can only be moved to an empty one.")
		}
	}
	return nil
}

// startAcross starts the move of the space's attachments from the repository old names
// into the one row names. The caller holds the space's remote lock.
func (m *Manager) startAcross(ctx context.Context, h *Handle, old *store.Remote, row store.Remote, userID string, startAgain bool) (*AssetsView, error) {
	id := h.Info.ID
	gone, err := m.lookOld(ctx, id)
	if err != nil {
		return nil, err
	}
	switch {
	case gone && !startAgain:
		return nil, m.unreachable(ctx, id, h.Space)
	case !gone && startAgain:
		return nil, assetsConflict("The attachment repository the space has can be read; move to the new one without startAgain.")
	}
	// The look may have followed it to another address.
	if old, err = store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err != nil {
		return nil, err
	}
	_ = m.settleMove(ctx, h.Space, old)
	if m.endedLanding(ctx, old) && !old.Moved() {
		return nil, assetsConflict("The move of the space's attachments into its repository has not ended; start it again first.")
	}
	dest, err := m.openAcross(ctx, id, row)
	if err != nil {
		return nil, err
	}
	err = m.emptyForAcross(ctx, id, dest)
	dest.Close()
	if err != nil {
		os.RemoveAll(m.acrossDir(id))
		return nil, err
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the caller's space, by id
	if err != nil {
		return nil, err
	}
	hours, err := m.cooldownHours(ctx)
	if err != nil {
		return nil, err
	}
	params, err := json.Marshal(assetMoveParams{Direction: MoveAcross, Exempt: gone, CooldownHours: hours, From: old.URL, To: toAcross(row), StartAgain: startAgain})
	if err != nil {
		return nil, err
	}
	var files, bytes int64
	if r, _, err := m.assetRepo(ctx, id); err == nil && r != nil {
		for _, f := range r.Listing() {
			files, bytes = files+1, bytes+f.Bytes
		}
	}
	if err := m.enqueueMove(ctx, sp.TenantID, old, params, files, bytes, userID, m.nameOf(ctx, userID)); err != nil {
		os.RemoveAll(m.acrossDir(id))
		return nil, err
	}
	return m.assetsView(ctx, h, old), nil
}

// --- the job --------------------------------------------------------------------------

// across is a run of a move across.
type across struct {
	m         *Manager
	id        string
	old, dest *assetrepo.Repo
	have      *copies
	limit     int64
	gone      bool
	// listed is what the old repository is taken to have held where the server no
	// longer knows (see namedFiles), else nil.
	listed map[string]string
	// lost are the files of an old repository that is gone that the server has no copy of.
	lost map[string]store.MissingAttachment
	prog *moveProgress
}

func (m *Manager) doAcross(ctx context.Context, id string, j *store.Job, prog *moveProgress) (err error) {
	p := paramsOf(j)
	if p.To == nil {
		return said(codeSpaceChanged, nil, "The repository the attachments were to be moved to is not recorded.")
	}
	to := p.To.row(id)
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	q := m.opt.Store.Q()
	row, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return said(codeSpaceChanged, nil, "The space has no attachment repository any more.")
	case err != nil:
		return err
	case row.URL == to.URL:
		// The change was made by a run a stop cut short.
		m.cameAcross(ctx, id, sp)
		return nil
	case row.URL != p.From:
		return said(codeSpaceChanged, nil, "The attachment repository of the space has changed.")
	}
	if j.Stalled > maxFruitless {
		return said(codeStalled, nil, movedNowhere)
	}
	// Who asked, the rule, and the repository are asked again.
	info, err := store.GetSpace(ctx, q, store.AllTenants(), id)
	if err != nil {
		return err
	}
	allowed := func() error {
		if err := m.stillMayMove(ctx, j); err != nil {
			return err
		}
		if to.CredType != CredConnection {
			return nil
		}
		if err := m.ownInstallation(&Handle{Info: Info{Personal: info.Personal, TenantID: info.TenantID}}, to.Via); err != nil {
			return err
		}
		if to.Via == connections.ViaUser {
			return m.sameTenant(ctx, to.Provider, info.TenantID, to.CredUserID)
		}
		return nil
	}
	if err := allowed(); err != nil {
		return err
	}
	if err := m.claimAssetsRepo(ctx, id, roleProvider(to), to.RepoID, to.URL); err != nil {
		return err
	}
	defer m.releaseRepo(id, to.URL)
	gone, err := m.lookOld(ctx, id)
	if err != nil {
		return err
	}
	if gone && !p.StartAgain {
		return said(codeAttachmentsUnreachable, nil, "The attachment repository the space has is gone or refuses its credential. Nothing was changed.")
	}
	old, _, err := m.assetRepo(ctx, id)
	if err != nil || old == nil {
		return oldAway(err)
	}
	dest, err := m.openAcross(ctx, id, to)
	if err != nil {
		return err
	}
	have, err := m.copiesOf(ctx, id, sp)
	if err != nil {
		dest.Close()
		return err
	}
	a := &across{m: m, id: id, old: old, dest: dest, have: have, limit: platformFileLimit(to.Provider, to.URL), gone: gone, lost: map[string]store.MissingAttachment{}, prog: prog}
	swapped := false
	defer func() {
		if !swapped {
			dest.Close()
		}
	}()
	if err := m.emptyForAcross(ctx, id, dest); err != nil {
		return err
	}
	if gone && !old.Known() {
		m.log.Warn("what an attachment repository that is gone had is not known: the space's pages say what is wanted", "space", id)
		var none []string
		if a.listed, none, err = have.namedFiles(ctx, dest.Files()); err != nil {
			return err
		}
		for _, rel := range none {
			a.lost[rel] = store.MissingAttachment{Path: rel, Bytes: -1}
		}
	}
	// Without holding anything until nearly nothing is left to copy.
	for pass := 0; pass < 3; pass++ {
		n, err := a.copy(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
	}
	if err := m.assetsHook("copied-all"); err != nil {
		return errCrash{err}
	}
	m.setPhase(id, MoveSwitching)
	if err := m.assetsHook("switching"); err != nil {
		return errCrash{err}
	}
	// No change of the attachments from here to the end of the switch.
	g := m.repoGate(id)
	defer g.open()
	if err := g.shut(ctx); err != nil {
		return err
	}
	if _, err := a.copy(ctx); err != nil {
		return err
	}
	if !gone {
		if err := a.carry(ctx); err != nil {
			return err
		}
	}
	want, err := a.check(ctx)
	if err != nil {
		return err
	}
	if err := m.assetsHook("checked"); err != nil {
		return errCrash{err}
	}
	if err := allowed(); err != nil {
		return err
	}
	missing, err := store.MissingAttachments(ctx, q, id, "", 0)
	if err != nil {
		return err
	}
	missing = slices.DeleteFunc(missing, func(f store.MissingAttachment) bool {
		_, had := want[f.Path]
		_, lost := a.lost[f.Path]
		return had || lost
	})
	for _, f := range a.lost {
		missing = append(missing, f)
	}
	to.Used, to.JobID = max(row.Used, store.AssetsUsed), j.ID
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	swapped = true
	r, _, err := m.swapAssetRepo(wctx, id, m.acrossDir(id), dest, to, func(q store.Q) error {
		return store.SetMissingAttachments(wctx, q, id, missing)
	})
	if err != nil || r == nil {
		// The old one is in its place again, or the change was made all the same.
		if now, gerr := store.GetRemote(wctx, q, id, store.RoleAssets); gerr != nil || now.URL != to.URL {
			m.reattach(id, sp)
			return errors.Join(err, gerr, errors.New("the new attachment repository could not be put in place"))
		}
	}
	if err := m.assetsHook("switched"); err != nil {
		return errCrash{err}
	}
	if err := store.SetAssetsFoundEmpty(wctx, q, id, len(want) == 0); err != nil {
		m.log.Warn("could not record what an attachment repository holds", "space", id, "error", err)
	}
	m.cameAcross(ctx, id, sp)
	prog.add(prog.files-prog.filesDone, prog.bytes-prog.bytesDone)
	return nil
}

func roleProvider(r store.Remote) string {
	if r.Provider == "" {
		return store.ProviderGit
	}
	return r.Provider
}

// cameAcross is what follows the change that put the new repository in place.
func (m *Manager) cameAcross(ctx context.Context, id string, sp *space.Space) {
	ctx = context.WithoutCancel(ctx)
	os.RemoveAll(m.acrossDir(id))
	m.reattach(id, sp)
	m.QueueSize(ctx, id)
}

// reattach gives the space the repository its row names.
func (m *Manager) reattach(id string, sp *space.Space) {
	r, _, err := m.assetRepo(context.Background(), id)
	if err != nil {
		m.log.Warn("could not open the attachment repository of a space", "space", id, "error", gitstore.Scrub(err.Error()))
	}
	sp.SetAssets(backend{m, id, r})
}

// want is what the old repository has, by path below assets/, with the content ids.
func (a *across) want() map[string]string {
	if a.listed != nil {
		return maps.Clone(a.listed)
	}
	return a.old.Files()
}

// copy brings the new repository up to the old one. It answers how many files it
// found to copy.
func (a *across) copy(ctx context.Context) (int, error) {
	m := a.m
	if !a.gone {
		if _, _, err := a.old.Refresh(ctx, true); err != nil {
			return 0, err
		}
	}
	if _, _, err := a.dest.Refresh(ctx, true); err != nil {
		return 0, err
	}
	want, there := a.want(), a.dest.Files()
	var todo, stale []string
	var done, doneBytes, total int64
	size := func(rel string) int64 {
		info, _ := a.old.Lookup(rel)
		return max(info.Size, 0)
	}
	for rel, blob := range want {
		total += size(rel)
		cur, ok := there[rel]
		switch {
		case ok && cur == blob:
			done++
			doneBytes += size(rel)
			continue
		case ok:
			stale = append(stale, rel)
		}
		if _, lost := a.lost[rel]; !lost {
			todo = append(todo, rel)
		}
	}
	a.prog.set(int64(len(want)), total, done, doneBytes)
	d := &diskMove{m: m, id: a.id, repo: a.dest}
	if err := d.takeOut(ctx, stale, true); err != nil {
		return 0, err
	}
	slices.Sort(todo)
	found := len(todo)
	for len(todo) > 0 {
		n, err := a.send(ctx, todo, want)
		if err != nil {
			return 0, err
		}
		todo = todo[n:]
		a.prog.further()
		if err := m.assetsHook("copied"); err != nil {
			return 0, errCrash{err}
		}
	}
	return found, nil
}

// send pushes the first files of todo in one commit and says how many it dealt with.
func (a *across) send(ctx context.Context, todo []string, want map[string]string) (int, error) {
	m := a.m
	dir, err := a.dest.TempDir()
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	var files []assetrepo.File
	var bytes int64
	n := 0
	add := func(rel, path string) error {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if a.limit > 0 && fi.Size() > a.limit {
			return saidOf(rel, fi.Size(), codeAttachmentTooLarge, nil, "The attachment %s (%s) is larger than the repository's platform takes. All attachments stay where they are. Remove it, or put a smaller file in its place, and start the move again.", rel, sizeText(fi.Size()))
		}
		files, bytes = append(files, assetrepo.File{Rel: rel, Path: path, ID: want[rel], Size: fi.Size()}), bytes+fi.Size()
		return nil
	}
	for part := 0; n < len(todo) && len(files) < diskCommitFiles && bytes < backGroupBytes; part++ {
		if !m.attachmentsRoom(2 * backGroupBytes) {
			return 0, ErrAttachmentsFull
		}
		group := todo[n:min(n+acrossGroup, len(todo))]
		sub := filepath.Join(dir, strconv.Itoa(part))
		if err := os.Mkdir(sub, 0o700); err != nil {
			return 0, err
		}
		var fetch []string
		for i, rel := range group {
			path := filepath.Join(sub, "c"+strconv.Itoa(i))
			if a.have.write(ctx, rel, want[rel], path, sub) {
				if err := add(rel, path); err != nil {
					return 0, err
				}
				continue
			}
			info, ok := a.old.Lookup(rel)
			if !a.gone {
				fetch = append(fetch, rel)
				continue
			}
			lost := store.MissingAttachment{Path: rel, Bytes: -1}
			if ok && info.Size >= 0 {
				lost.Bytes = info.Size
			}
			a.lost[rel] = lost
		}
		if len(fetch) > 0 {
			got, err := a.old.FetchTo(ctx, fetch, sub)
			if err != nil {
				return 0, err
			}
			for _, f := range got {
				if err := add(f.Rel, f.Path); err != nil {
					return 0, err
				}
			}
		}
		n += len(group)
	}
	if len(files) == 0 {
		return n, nil
	}
	svc := m.serviceIdentity()
	err = a.dest.Put(ctx, files, svc, svc, "Move attachments\n\n"+moveTrailer+": "+a.id)
	if errors.Is(err, assetrepo.ErrNameTaken) {
		return 0, said(codeAttachmentsDiffer, err, "The new attachment repository has a different file at a name of the space's attachments.")
	}
	if err != nil {
		return 0, err
	}
	var sent int64
	for _, f := range files {
		sent += f.Size
	}
	a.prog.add(int64(len(files)), sent)
	return n, nil
}

// carry puts what a cleanup removed in the last 30 days into the new repository and
// removes it again, so that it can be put back from there.
func (a *across) carry(ctx context.Context) error {
	rs, err := a.old.Removals(ctx)
	if err != nil {
		return err
	}
	old := a.old.Files()
	seen := map[string]bool{}
	done, err := a.dest.Removals(ctx)
	if err != nil {
		return err
	}
	for _, x := range done {
		seen[x.Rel] = true
	}
	var want []space.AssetRestore
	since := a.m.opt.Now().Add(-space.AttachmentRemovedFor)
	for _, x := range rs {
		if _, there := old[x.Rel]; !there && !seen[x.Rel] && x.Time.After(since) {
			want = append(want, space.AssetRestore{Rel: x.Rel, Commit: x.Commit})
		}
		seen[x.Rel] = true // of each path only the last removal
	}
	if len(want) == 0 {
		return nil
	}
	dir, err := a.dest.TempDir()
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	svc := a.m.serviceIdentity()
	for part := 0; len(want) > 0; part++ {
		if !a.m.attachmentsRoom(2 * backGroupBytes) {
			return ErrAttachmentsFull
		}
		group := want[:min(acrossGroup, len(want))]
		want = want[len(group):]
		sub := filepath.Join(dir, strconv.Itoa(part))
		if err := os.Mkdir(sub, 0o700); err != nil {
			return err
		}
		got, err := a.old.FetchRemoved(ctx, group, sub)
		if errors.Is(err, space.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			continue // a history that no longer has them
		} else if err != nil {
			return err
		}
		files := make([]assetrepo.File, len(got))
		rels := make([]string, len(got))
		for i, f := range got {
			files[i], rels[i] = assetrepo.File{Rel: f.Rel, Path: f.Path, ID: f.ID, Size: f.Size}, f.Rel
		}
		if err := a.dest.Put(ctx, files, svc, svc, "Move attachments removed earlier\n\n"+moveTrailer+": "+a.id); err != nil {
			return err
		}
		if _, err := a.dest.RemoveFiles(ctx, rels, "Remove attachments removed before the move\n\n"+space.RemovedMarker+": "+strconv.Itoa(len(rels)), svc, svc); err != nil {
			return err
		}
	}
	return nil
}

// check holds the new repository's remote to what the space is to have, and returns it.
func (a *across) check(ctx context.Context) (map[string]string, error) {
	want := a.want()
	for rel := range a.lost {
		delete(want, rel)
	}
	var extra []string
	for rel := range a.dest.Files() {
		if _, ok := want[rel]; !ok {
			extra = append(extra, rel)
		}
	}
	d := &diskMove{m: a.m, id: a.id, repo: a.dest}
	if err := d.takeOut(ctx, extra, false); err != nil {
		return nil, err
	}
	miss, err := a.dest.Missing(ctx, want)
	if err != nil {
		return nil, err
	}
	if len(miss) > 0 {
		return nil, said(codeAttachmentsDiffer, nil, "%d attachments are not in the new attachment repository on its remote (the first is %s).", len(miss), miss[0])
	}
	return want, nil
}

// --- the missing ones -----------------------------------------------------------------

// MissingAssets lists at most limit of the attachments of the space that are missing,
// by path after cursor. next is the cursor of the rest, "" at the end. One whose file
// is there again leaves the list.
func (m *Manager) MissingAssets(ctx context.Context, h *Handle, cursor string, limit int) (items []store.MissingAttachment, next string, err error) {
	id, q := h.Info.ID, m.opt.Store.Q()
	there := func(rel string) bool {
		if b := h.Space.Assets(); b != nil {
			if _, ok := b.Lookup(rel); ok {
				return true
			}
		}
		_, err := os.Lstat(m.ownPath(id, rel))
		return err == nil
	}
	for len(items) <= limit {
		page, err := store.MissingAttachments(ctx, q, id, cursor, limit+1)
		if err != nil {
			return nil, "", err
		}
		if len(page) == 0 {
			break
		}
		var back []string
		for _, f := range page {
			cursor = f.Path
			if there(f.Path) {
				back = append(back, f.Path)
				continue
			}
			items = append(items, f)
		}
		if err := store.DropMissingAttachments(ctx, q, id, back); err != nil {
			return nil, "", err
		}
	}
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1].Path
	}
	return items, next, nil
}
