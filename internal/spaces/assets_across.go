package spaces

// Moving the attachments of a space from its attachment repository into another one
// (docs/api.md "Another attachment repository"), a move of the kind assets.move with
// the direction across. The new repository is filled in a directory of its own, and
// the space goes on with the old one until one change puts the new one in its place.
// Nothing of the old repository is written, emptied or deleted.
//
// The old repository is taken to be gone only when its platform said so: a failure
// that may pass never counts (lookOld).
//
// The old repository's own history says what it lacks: a file its owner deleted by a
// commit was deleted, and the files a replaced history took with it are on the space's
// list of missing ones from the moment the server sees the replacement (assetsListed).
// What a move accounts for is what the old repository has and that list, and it ends
// done only when each of those files is in the new repository or still listed. A
// space with files lacking is moved only with startAgain.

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
	"petalbook.app/server/internal/assetbucket"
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

// acrossSecret is the sealed credential of the repository a move across goes to. It
// is kept with the files of the move (store.PutAssetsMove), never in the job's row, and
// is gone when the job ends.
type acrossSecret struct {
	Token string `json:"token,omitempty"`
	Key   string `json:"key,omitempty"`
}

// AssetsUnreachableError refuses to move the attachments of a space whose attachment
// repository is gone, or refuses its credential, without startAgain. Files is how many
// files the server has no copy of and Bytes their size; -1 is not known.
type AssetsUnreachableError struct {
	Files, Bytes int64
	// Replaced: another repository is at the address of the one the space has.
	Replaced bool
}

// Code is what the refusal is called.
func (e *AssetsUnreachableError) Code() string { return codeAttachmentsUnreachable }

func (e *AssetsUnreachableError) Error() string {
	if e.Replaced {
		return "Another repository is at the address of the space's attachment repository. Files only the earlier one has come back when the repositories are renamed back, if it still exists, best before starting again. Send startAgain to take the new one with the files it and the server have; only files the server knows of are counted."
	}
	return "The attachment repository the space has is gone or refuses its credential, or its history was replaced and files are lacking. Send startAgain to take the new one with the files the server has a copy of."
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
	if errors.Is(err, gitstore.ErrCredentialUnusable) {
		return false // the remote was not asked
	}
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
	return m.whereOld(ctx, id, row, err)
}

// whereOld asks the platform, by the repository's id where it gives one, what became
// of the old repository; cause is why it is asked. Where it has it at another address
// the space follows it.
func (m *Manager) whereOld(ctx context.Context, id string, row *store.Remote, cause error) (gone bool, err error) {
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, repo, to, lerr := m.locate(lctx, row)
	var ce *connections.Error
	var cred *gitstore.CredentialError
	switch {
	case errors.Is(lerr, errNoLocator):
		return true, nil
	case lerr == nil:
		if to == "" {
			return false, oldAway(cause)
		}
		if ferr := m.followAssets(ctx, id, p, row, repo, to); ferr != nil {
			return false, oldAway(ferr)
		}
		r, _, err := m.assetRepo(ctx, id)
		if err == nil && r != nil {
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
	// inHistory, once asked (lookUp), says which contents the space's history has.
	inHistory map[string]bool
}

func (m *Manager) copiesOf(ctx context.Context, id string, sp *space.Space) (*copies, error) {
	rows, err := store.AttachmentCopies(ctx, m.opt.Store.Q(), id)
	return &copies{m: m, id: id, sp: sp, rows: rows}, err
}

// isBlob reports whether the file just written at path has the content id blob. An
// error says that it cannot be read back, and nothing of what it was written from.
func isBlob(path, blob string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	sum, err := gitstore.BlobIDFrom(f, fi.Size())
	return err == nil && sum == blob, err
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

// history is the space's own repository, which may have held the files once.
func (c *copies) history() *gitstore.Repo {
	return gitstore.New(gitstore.Options{Dir: c.sp.Root(), Runner: c.m.gitRunner()})
}

// has reports whether a place the server may have the file at rel in, with the content
// id, says it has it. Nothing of the contents is read: a move reads them, and one that
// is there and cannot be read counts as had. An error is a placeAway: no place said it
// has the file, and one that may have it cannot be asked.
func (c *copies) has(ctx context.Context, rel, blob string) (bool, error) {
	if blob == "" {
		return false, nil
	}
	if cache := c.m.AssetCache(); cache != nil && cache.Has(c.id, blob) {
		return true, nil
	}
	var away *placeAway
	switch fi, err := os.Lstat(c.m.ownPath(c.id, rel)); {
	case err == nil && fi.Mode().IsRegular():
		return true, nil
	case err != nil && !notThere(err):
		away = &placeAway{onOwnDisk, err}
	}
	for _, r := range c.rows[blob] {
		ok, err := c.m.keptThere(ctx, r.Place, r.Attachment)
		if ok {
			return true, nil
		}
		if err != nil {
			away = &placeAway{placeOf(r.Place), err}
		}
	}
	var missing []string
	var err error
	if inHistory, asked := c.inHistory[blob]; !asked {
		missing, err = c.history().MissingBlobs(ctx, []string{blob})
	} else if !inHistory {
		missing = []string{blob}
	}
	switch {
	case err != nil:
		away = &placeAway{onOwnDisk, err}
	case len(missing) == 0:
		return true, nil
	}
	if away != nil {
		return false, away
	}
	return false, nil
}

// keptThere reports whether the place of an attachment's row has a file of its size,
// or has one that cannot be read. An error is a place that cannot be asked.
func (m *Manager) keptThere(ctx context.Context, place string, a store.Attachment) (bool, error) {
	if place != store.AttachmentsBucket {
		f, err := m.openKept(ctx, a)
		switch {
		case err == nil:
			f.Close()
			return true, nil
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, ErrAttachmentLost):
			return false, nil
		case m.oneDiskFile(a, err):
			return true, nil
		}
		return false, err
	}
	client, err := m.bucketClient(ctx)
	if err != nil {
		return false, err
	}
	key := client.Key(a.SpaceID, a.Object)
	n, err := client.Head(ctx, key)
	switch {
	case err == nil:
		return n == a.Bytes, nil
	case assetbucket.KindOf(err) == assetbucket.KindNotFound:
		// The answer to a HEAD has no body: a bucket that is not there looks the
		// same, so a GET says which it is.
		body, err := client.Get(ctx, key, a.Bytes)
		if err == nil {
			body.Close()
			return true, nil
		}
		if k := assetbucket.KindOf(err); k == assetbucket.KindNotFound || k == assetbucket.KindChecksum {
			return false, nil
		}
		return false, err
	case assetbucket.KindOf(err) == assetbucket.KindRefused && client.Check(ctx) == nil:
		return true, nil
	}
	return false, err
}

// writeErr remembers whether writing failed, and not reading.
type writeErr struct {
	w   io.Writer
	err error
}

func (w *writeErr) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}

// write puts a copy of the file into path; dir is scratch for what has to be fetched
// from the bucket. false without an error: the server has none. The error is a
// placeAway where no copy was read and a place cannot be asked or the copy cannot be
// written, and else a copyUnread where a place has one that cannot be read.
func (c *copies) write(ctx context.Context, rel, blob, path, dir string) (bool, error) {
	if blob == "" {
		return false, nil
	}
	var away *placeAway
	var unread error
	// put writes what r reads and reports whether that is the file.
	put := func(r io.Reader, place string, oneFile func(error) bool) bool {
		var read error
		err := c.m.assetsHook("write-copy")
		if err == nil {
			err = writeTo(path, func(w io.Writer) error {
				out := &writeErr{w: w}
				_, err := io.Copy(out, r)
				if out.err == nil {
					read = err
				}
				return err
			})
		}
		same := false
		if err == nil {
			err = c.m.assetsHook("copy-written")
		}
		if err == nil {
			same, err = isBlob(path, blob)
		}
		switch {
		case err == nil && same:
			return true
		case err == nil:
			unread = errBlobMismatch
		case read == nil:
			away = &placeAway{onOwnDisk, err}
		case oneFile(read):
			unread = err
		default:
			away = &placeAway{place, err}
		}
		return false
	}
	// file takes the file at p, which a folder of the server's disk holds.
	file := func(f *os.File, p string, err error) bool {
		switch {
		case err == nil:
			defer f.Close()
			return put(f, onOwnDisk, fileFault)
		case notThere(err):
		case fileFault(err) && folderReads(filepath.Dir(p)):
			unread = err
		default:
			away = &placeAway{onOwnDisk, err}
		}
		return false
	}
	if cache := c.m.AssetCache(); cache != nil {
		f, _, err := cache.Open(c.id, blob)
		var pe *fs.PathError
		p := ""
		if errors.As(err, &pe) {
			p = pe.Path
		}
		if file(f, p, err) {
			return true, nil
		}
	}
	own := c.m.ownPath(c.id, rel)
	f, err := os.Open(own)
	if file(f, own, err) {
		return true, nil
	}
	for _, r := range c.rows[blob] {
		if r.Place != store.AttachmentsBucket {
			f, err := c.m.openKept(ctx, r.Attachment)
			switch {
			case err == nil:
				ok := put(f, onAttachmentDisk, fileFault)
				f.Close()
				if ok {
					return true, nil
				}
			case errors.Is(err, fs.ErrNotExist):
			case errors.Is(err, ErrAttachmentLost), c.m.oneDiskFile(r.Attachment, err):
				unread = err
			default:
				away = &placeAway{onAttachmentDisk, err}
			}
			continue
		}
		p, err := c.m.keptPath(ctx, r.Place, r.Attachment, dir)
		var be *assetbucket.Error
		switch {
		case err == nil:
			// What was just fetched: nothing of it is the bucket's if it does not open.
			if f, err := os.Open(p); err != nil {
				away = &placeAway{onOwnDisk, err}
			} else if file(f, p, nil) {
				return true, nil
			}
		case errors.Is(err, errBlobMismatch):
			unread = err
		case noRoom(err) && !errors.As(err, &be):
			away = &placeAway{onOwnDisk, err}
		case errors.As(err, &be) && be.Kind == assetbucket.KindNotFound:
		case errors.As(err, &be) && be.Kind == assetbucket.KindChecksum:
			unread = err
		case errors.As(err, &be) && be.Kind == assetbucket.KindRefused && c.m.bucketAnswers(ctx):
			unread = err
		default:
			var pe *fs.PathError
			if errors.As(err, &pe) {
				away = &placeAway{onOwnDisk, err}
			} else {
				away = &placeAway{inBucket, err}
			}
		}
	}
	var out *writeErr
	err = writeTo(path, func(w io.Writer) error {
		out = &writeErr{w: w}
		return c.history().CatBlob(ctx, blob, out)
	})
	same := false
	wrote := err == nil
	if wrote {
		same, err = isBlob(path, blob)
	}
	switch {
	case err == nil && same:
		return true, nil
	case err == nil:
		unread = errBlobMismatch
	case wrote || out == nil || out.err != nil || ctx.Err() != nil:
		away = &placeAway{onOwnDisk, errors.Join(err, ctx.Err())}
	default:
		// git failed: only "there is no such object" says the history has none.
		missing, lerr := c.history().MissingBlobs(ctx, []string{blob})
		if lerr != nil || len(missing) == 0 {
			away = &placeAway{onOwnDisk, errors.Join(err, lerr)}
		}
	}
	switch {
	case away != nil:
		return false, away
	case unread != nil:
		return false, &copyUnread{rel, unread}
	}
	return false, nil
}

// --- what the old repository held -----------------------------------------------------

// oldLook is what is known of the old repository when a move across is asked for.
type oldLook struct {
	row *store.Remote
	// gone: it cannot be read and never will be. short: it can, and files are on the
	// space's list of missing ones. ask: a move from it wants startAgain, for it is
	// gone or nobody has gone on knowing of one of those. replaced: another
	// repository is at its address.
	gone, short, ask, replaced bool
	// held is what a move would have to account for, and cur what the repository has
	// now, both by path. listed is false where the server never knew what it held.
	held   map[string]store.MissingAttachment
	cur    map[string]string
	listed bool
}

// asListed adds the file at rel as the repository's table has it.
func asListed(files map[string]store.MissingAttachment, r *assetrepo.Repo, rel, blob string) {
	info, _ := r.Lookup(rel)
	files[rel] = store.MissingAttachment{Path: rel, BlobID: blob, Bytes: info.Size}
}

// lookAcross reads the old repository and the space's list of missing files. replaced
// says that the repository to move to is at its address and is another one. The
// caller holds the space's remote lock.
func (m *Manager) lookAcross(ctx context.Context, h *Handle, replaced bool) (*oldLook, error) {
	id := h.Info.ID
	r, _, err := m.assetRepo(ctx, id)
	if err != nil {
		return nil, oldAway(err)
	}
	if r == nil {
		return nil, ErrNoAssets
	}
	if err := m.nameBaseline(ctx, id, h.Space); err != nil {
		return nil, oldAway(err)
	}
	// Another repository at its address is what the address gives from now on, and
	// where the space's uploads go: the one it was is not followed, read or written.
	l := &oldLook{replaced: replaced, gone: replaced, held: map[string]store.MissingAttachment{}, cur: map[string]string{}, listed: true}
	if !l.gone {
		if l.gone, err = m.lookOld(ctx, id); err != nil {
			return nil, err
		}
	}
	if r, l.row, err = m.assetRepo(ctx, id); err != nil || r == nil {
		return nil, oldAway(err)
	}
	q := m.opt.Store.Q()
	head, err := store.AssetsListingHead(ctx, q, id)
	if err != nil {
		return nil, err
	}
	l.listed, l.ask = head != store.ListingNamed, l.gone
	if l.gone {
		// What it was last known to hold, with or without a clone.
		if l.held, err = store.AssetsListing(ctx, q, id); err != nil {
			return nil, err
		}
		for rel, blob := range r.Files() {
			asListed(l.held, r, rel, blob)
		}
	} else {
		l.cur = r.Files()
		for rel, blob := range l.cur {
			asListed(l.held, r, rel, blob)
		}
	}
	rows, err := store.MissingAttachments(ctx, q, id, "", 0)
	if err != nil {
		return nil, err
	}
	for _, f := range rows {
		if _, there := l.cur[f.Path]; there {
			continue
		}
		l.held[f.Path] = f
		if !l.gone {
			l.short, l.ask = true, l.ask || f.Untold
		}
	}
	return l, nil
}

// refuseAcross is the answer to a move that may not start from the old repository as
// it is. An old one that is not all there is left only with startAgain.
func (m *Manager) refuseAcross(ctx context.Context, h *Handle, l *oldLook, startAgain bool) error {
	switch {
	case !l.gone && !l.short && startAgain:
		return assetsConflict("The attachment repository the space has can be read; move to the new one without startAgain.")
	case !l.ask && !startAgain:
		return nil
	}
	e, err := m.lostOf(ctx, h, l)
	var away *placeAway
	switch {
	case errors.As(err, &away) && startAgain:
		// A place that cannot be asked may have what would be left out.
		return &space.UnavailableError{Msg: "The server cannot reach " + away.place + " now; nothing was changed. Try again.", Err: err}
	case errors.As(err, &away):
		return &AssetsUnreachableError{Files: -1, Bytes: -1, Replaced: l.replaced}
	case err != nil:
		return err
	case startAgain:
		return nil
	}
	e.Replaced = l.replaced
	return e
}

// lostOf counts the files the move would leave without: those neither the old
// repository nor the server has.
func (m *Manager) lostOf(ctx context.Context, h *Handle, l *oldLook) (*AssetsUnreachableError, error) {
	c, err := m.copiesOf(ctx, h.Info.ID, h.Space)
	if err != nil {
		return nil, err
	}
	e := &AssetsUnreachableError{}
	if !l.listed {
		e.Bytes = -1
	}
	for rel, f := range l.held {
		if _, there := l.cur[rel]; there {
			continue
		}
		if ok, err := c.has(ctx, rel, f.BlobID); err != nil {
			return nil, err
		} else if ok {
			continue
		}
		e.Files++
		if f.Bytes >= 0 && e.Bytes >= 0 {
			e.Bytes += f.Bytes
		} else {
			e.Bytes = -1
		}
	}
	return e, nil
}

// --- the request ----------------------------------------------------------------------

func (m *Manager) acrossDir(id string) string { return m.assetsDir(id) + ".across" }

// acrossKeep is how long the clone of the repository a move across was to go to
// stays after the move ended without the change.
const acrossKeep = 24 * time.Hour

// movesAcross are the queued and running moves from one attachment repository to
// another.
func (m *Manager) movesAcross(ctx context.Context) ([]*store.Job, error) {
	return store.JobsActiveWith(ctx, m.opt.Store.Q(), MoveKind, `%"direction":"`+MoveAcross+`"%`)
}

// sweepAcross deletes the clones that moves across left behind.
func (m *Manager) sweepAcross(ctx context.Context) error {
	dirs, err := filepath.Glob(filepath.Join(filepath.Dir(m.assetsDir("_")), "*.across"))
	if err != nil || len(dirs) == 0 {
		return err
	}
	jobs, err := m.movesAcross(ctx)
	if err != nil {
		return err
	}
	under := map[string]bool{}
	own, err := store.JobsUnderWay(ctx, m.opt.Store.Q(), store.JobStorageOwn)
	if err != nil {
		return err
	}
	for _, j := range append(jobs, own...) {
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
// of the space's move put there and those uploaded to the space: uploads went there
// when it was at the address of the space's repository, or was that repository.
func (m *Manager) emptyForAcross(ctx context.Context, id string, repo *assetrepo.Repo) error {
	have := repo.Files()
	if len(have) == 0 {
		return nil
	}
	d := &diskMove{m: m, id: id, repo: repo}
	if err := d.byServer(ctx); err != nil {
		return err
	}
	added, err := d.committedWith(ctx, addedTrailer)
	if err != nil {
		return err
	}
	for rel, blob := range have {
		if f := (madeFile{rel, blob}); !d.mine[f] && !added[f] {
			return assetsConflict("That repository has files. The attachments can only be moved to an empty one.")
		}
	}
	return nil
}

// startAcross starts the move of the space's attachments from the repository old names
// into the one row names. The caller holds the space's remote lock.
func (m *Manager) startAcross(ctx context.Context, h *Handle, old *store.Remote, row store.Remote, userID string, startAgain bool) (*AssetsView, error) {
	id := h.Info.ID
	l, err := m.lookAcross(ctx, h, replacedBy(old, row))
	if err != nil {
		return nil, err
	}
	if err := m.refuseAcross(ctx, h, l, startAgain); err != nil {
		return nil, err
	}
	// The look may have followed it to another address.
	old = l.row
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
	to, secret := toAcross(row), acrossSecret{row.TokenEnc, row.PrivKeyEnc}
	to.TokenEnc, to.PrivKeyEnc = "", ""
	var held []store.MissingAttachment
	var files, bytes int64
	for _, f := range l.held {
		held, files, bytes = append(held, f), files+1, bytes+max(f.Bytes, 0)
	}
	var unreadable []string
	if startAgain {
		if unreadable, err = m.gaveUpOn(ctx, id); err != nil {
			return nil, err
		}
	}
	params, err := json.Marshal(assetMoveParams{Direction: MoveAcross, Exempt: startAgain, CooldownHours: hours, From: old.URL, FromRepoID: old.RepoID,
		To: to, StartAgain: startAgain, Replaced: l.replaced, Unreadable: unreadable})
	if err != nil {
		return nil, err
	}
	enc, err := json.Marshal(secret)
	if err != nil {
		return nil, err
	}
	now := m.opt.Now()
	keep := func(jobID string) func(store.Q) error {
		return func(q store.Q) error {
			if startAgain {
				if err := store.TellMissingAttachments(ctx, q, id); err != nil {
					return err
				}
			}
			return store.PutAssetsMove(ctx, q, id, jobID, string(enc), now, held)
		}
	}
	if err := m.enqueueMoveWith(ctx, sp.TenantID, old, params, files, bytes, userID, m.nameOf(ctx, userID), keep); err != nil {
		os.RemoveAll(m.acrossDir(id))
		return nil, err
	}
	return m.assetsView(ctx, h, old), nil
}

// gaveUpOn are the files the space's moves across gave up on one after another, each
// for a copy that could not be read, by path below assets/.
func (m *Manager) gaveUpOn(ctx context.Context, id string) ([]string, error) {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), MoveKind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	p := paramsOf(j)
	if p.Direction != MoveAcross || j.State != store.JobFailed {
		return nil, nil
	}
	out := p.Unreadable
	for _, f := range j.Failed {
		if f.Code == codeStalled && f.Path != "" {
			out = append(out, strings.TrimPrefix(f.Path, space.AssetsDir+"/"))
		}
	}
	return out, nil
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
	// startAgain: the person took the new repository knowing files are lacking.
	startAgain bool
	// held is what the move has to account for, by path (store.AssetsMove).
	held map[string]store.MissingAttachment
	// unreadable are the files an earlier move gave up on, its copy unreadable: one
	// that still cannot be read is taken for lacking.
	unreadable map[string]bool
	sp         *space.Space
	// lost are the files lacking that the server has no copy of; unread those whose
	// copy this pass could not read.
	lost   map[string]store.MissingAttachment
	unread []*copyUnread
	prog   *moveProgress
}

func (m *Manager) doAcross(ctx context.Context, id string, j *store.Job, prog *moveProgress) (err error) {
	p := paramsOf(j)
	if p.To == nil {
		return said(codeSpaceChanged, nil, "The repository the attachments were to be moved to is not recorded.")
	}
	to := p.To.row(id)
	enc, held, err := store.AssetsMove(ctx, m.opt.Store.Q(), id, j.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var secret acrossSecret
	if err == nil {
		if err := json.Unmarshal([]byte(enc), &secret); err != nil {
			return err
		}
		to.TokenEnc, to.PrivKeyEnc = secret.Token, secret.Key
	}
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
	case cameTo(row, to):
		// The change was made by a run a stop cut short.
		m.cameAcross(ctx, id, sp)
		return nil
	case row.URL != p.From && (p.FromRepoID == 0 || row.RepoID != p.FromRepoID):
		return said(codeSpaceChanged, nil, "The attachment repository of the space has changed.")
	case to.CredType != CredConnection && to.TokenEnc == "" && to.PrivKeyEnc == "":
		return said(codeSpaceChanged, nil, "The credential of the new repository is no longer kept; start the move again.")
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
	if err := m.nameBaseline(ctx, id, sp); err != nil {
		return oldAway(err)
	}
	gone := p.Replaced
	if !gone {
		was := row.URL
		if gone, err = m.lookOld(ctx, id); err != nil {
			return err
		}
		if now, err := store.GetRemote(ctx, q, id, store.RoleAssets); err != nil {
			return err
		} else if now.URL != was {
			m.reattach(id, sp)
		}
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
	a := &across{m: m, id: id, sp: sp, old: old, dest: dest, have: have, limit: m.fileLimit(to.Provider, to.URL), gone: gone, startAgain: p.StartAgain,
		held: map[string]store.MissingAttachment{}, lost: map[string]store.MissingAttachment{}, unreadable: map[string]bool{}, prog: prog}
	for _, rel := range p.Unreadable {
		a.unreadable[rel] = true
	}
	for _, f := range held {
		a.held[f.Path] = f
	}
	swapped := false
	defer func() {
		if !swapped {
			dest.Close()
		}
	}()
	if err := m.emptyForAcross(ctx, id, dest); err != nil {
		return err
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
	if !a.gone {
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
	if err := m.stillThere(ctx, to); err != nil {
		return err
	}
	if to.Used = max(row.Used, store.AssetsUsed); !p.Part {
		to.JobID = j.ID
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), assetsRecordTime)
	defer cancel()
	// The new repository's listing is the record from now on.
	change, err := m.listingOf(wctx, id, dest)
	if err != nil {
		return err
	}
	swapped = true
	r, _, err := m.swapAssetRepo(wctx, id, m.acrossDir(id), dest, to, func(q store.Q) error {
		if err := change.Make(wctx, q); err != nil {
			return err
		}
		if err := store.DropMissingAttachments(wctx, q, id, slices.Collect(maps.Keys(want))); err != nil {
			return err
		}
		if err := store.AddMissingAttachments(wctx, q, id, slices.Collect(maps.Values(a.lost))); err != nil {
			return err
		}
		if !p.StartAgain {
			return nil
		}
		return store.TellMissingAttachments(wctx, q, id)
	})
	if err != nil || r == nil {
		// The old one is in its place again, or the change was made all the same.
		if now, gerr := store.GetRemote(wctx, q, id, store.RoleAssets); gerr != nil || !cameTo(now, to) {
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

// stillThere refuses to switch to a repository that is not there any more, where
// its platform can be asked for it by its id. At which address it is does not matter.
func (m *Manager) stillThere(ctx context.Context, to store.Remote) error {
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _, _, err := m.locate(lctx, &to)
	var ce *connections.Error
	switch {
	case err == nil, errors.Is(err, errNoLocator):
		return nil
	case networkAway(err) || errors.As(err, &ce) && ce.Code == connections.CodeNotConfigured:
		return &space.UnavailableError{Msg: "The repository the attachments are to be moved to cannot be reached now; nothing was changed. Try again.", Err: err}
	}
	return said(codeSpaceChanged, err, "The repository the attachments were to be moved to is not there any more; start the move again.")
}

// cameTo reports that row names the repository a move across goes to. The address alone
// does not say so: one that was deleted and made again is at the address of the one before.
func cameTo(row *store.Remote, to store.Remote) bool {
	return row.URL == to.URL && (to.RepoID == 0 || row.RepoID == to.RepoID)
}

// replacedBy reports that the repository of row is at the address of old and is
// another one.
func replacedBy(old *store.Remote, row store.Remote) bool {
	return old.URL == row.URL && old.RepoID != 0 && row.RepoID != 0 && old.RepoID != row.RepoID
}

// forgetAcross deletes what a move across kept: the new credential and its files.
func (m *Manager) forgetAcross(ctx context.Context, j *store.Job) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := store.DeleteAssetsMove(ctx, m.opt.Store.Q(), j.Subject, j.ID); err != nil {
		m.log.Warn("could not forget what a move of attachments kept", "space", j.Subject, "error", err)
	}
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

// refresh reads the old repository again. One that was renamed meanwhile is followed.
func (a *across) refresh(ctx context.Context) error {
	_, _, err := a.old.Refresh(ctx, true)
	if err == nil || !refusedRemote(err) || ctx.Err() != nil {
		return err
	}
	gone, err := a.m.lookOld(ctx, a.id)
	if err != nil {
		return err
	}
	if gone {
		if !a.startAgain {
			return said(codeAttachmentsUnreachable, nil, "The attachment repository the space has is gone or refuses its credential. Nothing was changed.")
		}
		a.gone = true
		return nil
	}
	r, _, err := a.m.assetRepo(ctx, a.id)
	if err != nil || r == nil {
		return oldAway(err)
	}
	a.old = r
	a.m.reattach(a.id, a.sp)
	return nil
}

// want is what the new repository is to have, by path below assets/, with the content
// ids: what the old one has, and the files on the space's list of missing ones. Of one
// that is gone, everything the move has to account for. A file that left the old one
// by a commit is neither. Files lacking end a move without startAgain.
func (a *across) want(ctx context.Context) (map[string]string, error) {
	want := map[string]string{}
	q := a.m.opt.Store.Q()
	// checked: the listing read was held to the one recorded before it, so that a
	// file it lacks and the list of missing ones does not have left it by a commit.
	checked := false
	if !a.gone {
		for rel, blob := range a.old.Files() {
			want[rel] = blob
			asListed(a.held, a.old, rel, blob)
		}
		head, err := store.AssetsListingHead(ctx, q, a.id)
		if err != nil {
			return nil, err
		}
		tip := a.old.Tip()
		if tip == "" {
			tip = assetrepo.NoBranch
		}
		checked = head == tip
	}
	rows, err := store.MissingAttachments(ctx, q, a.id, "", 0)
	if err != nil {
		return nil, err
	}
	listed := map[string]store.MissingAttachment{}
	for _, f := range rows {
		listed[f.Path] = f
		if _, there := want[f.Path]; !there {
			if f.BlobID == "" {
				f.BlobID = a.held[f.Path].BlobID
			}
			a.held[f.Path] = f
		}
	}
	var lacking, untold, deleted []string
	for rel, f := range a.held {
		if _, there := want[rel]; there {
			continue
		}
		row, is := listed[rel]
		if !is && checked {
			deleted = append(deleted, rel)
			delete(a.held, rel)
			delete(a.lost, rel)
			continue
		}
		lacking = append(lacking, rel)
		if !is || row.Untold {
			untold = append(untold, rel)
		}
		want[rel] = f.BlobID
	}
	if err := store.DropAssetsMoveFiles(ctx, q, a.id, deleted); err != nil {
		return nil, err
	}
	if len(untold) > 0 && !a.startAgain {
		return nil, said(codeAttachmentsUnreachable, nil, "The attachment repository the space has no longer has %d of the attachments it had (the first is %s). Nothing was changed, and nothing was taken out of the new repository.", len(untold), slices.Min(untold))
	}
	// Of those, what an earlier run put there is what there is of a file.
	there := a.dest.Files()
	for _, rel := range lacking {
		if blob, ok := there[rel]; ok {
			want[rel] = blob
			delete(a.lost, rel)
		}
	}
	return want, nil
}

// size is the size of the file at rel, 0 where it is not known.
func (a *across) size(rel string) int64 {
	n := a.held[rel].Bytes
	if !a.gone {
		if info, ok := a.old.Lookup(rel); ok {
			n = info.Size
		}
	}
	return max(n, 0)
}

// copy brings the new repository up to the old one. It answers how many files it
// found to copy.
func (a *across) copy(ctx context.Context) (int, error) {
	m := a.m
	if !a.gone {
		if err := a.refresh(ctx); err != nil {
			return 0, err
		}
	}
	if _, _, err := a.dest.Refresh(ctx, true); err != nil {
		return 0, err
	}
	want, err := a.want(ctx)
	if err != nil {
		return 0, err
	}
	there := a.dest.Files()
	var todo, stale []string
	var done, doneBytes, total int64
	for rel, blob := range want {
		total += a.size(rel)
		cur, ok := there[rel]
		switch {
		case ok && cur == blob:
			done++
			doneBytes += a.size(rel)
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
	a.unread = nil
	for len(todo) > 0 {
		n, err := a.send(ctx, todo, want)
		if err != nil {
			return 0, err
		}
		todo = todo[n:]
		if err := m.assetsHook("copied"); err != nil {
			return 0, errCrash{err}
		}
	}
	// Every file has been tried: those that cannot be read are all named at once.
	if len(a.unread) > 0 {
		return 0, unreadableCopies(a.unread)
	}
	return found, nil
}

// put pushes the files in one commit. Where the platform refuses it for a file's size,
// they are sent one by one and those it refuses are returned.
func (a *across) put(ctx context.Context, files []assetrepo.File, message string) (refused []assetrepo.File, err error) {
	svc := a.m.serviceIdentity()
	msg := message + "\n\n" + moveTrailer + ": " + a.id
	err = a.dest.Put(ctx, files, svc, svc, msg)
	if err == nil || !tooLarge(err) && !refusedLarge(err) {
		return nil, err
	}
	if f, ok := refusedFile(err, files); ok && len(files) == 1 {
		return []assetrepo.File{f}, nil
	}
	for _, f := range files {
		switch err := a.dest.Put(ctx, []assetrepo.File{f}, svc, svc, msg); {
		case err == nil:
		case tooLarge(err) || refusedLarge(err):
			refused = append(refused, f)
		default:
			return nil, err
		}
	}
	return refused, nil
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
		var there map[string]string // what the old repository has to give
		if !a.gone {
			there = a.old.Files()
		}
		for i, rel := range group {
			path := filepath.Join(sub, "c"+strconv.Itoa(i))
			ok, err := a.have.write(ctx, rel, want[rel], path, sub)
			_, readable := there[rel]
			switch {
			case ok:
				if err := add(rel, path); err != nil {
					return 0, err
				}
			case readable:
				fetch = append(fetch, rel)
			case err != nil:
				// A place that is away ends the pass at once. One file that cannot
				// be read is noted, and taken as lost where an earlier move gave up
				// on it.
				var unread *copyUnread
				if !errors.As(err, &unread) {
					return 0, err
				}
				if !a.unreadable[rel] {
					a.unread = append(a.unread, unread)
					break
				}
				fallthrough
			default:
				lost := store.MissingAttachment{Path: rel, Bytes: -1, BlobID: want[rel]}
				if n := a.held[rel].Bytes; n >= 0 {
					lost.Bytes = n
				}
				a.lost[rel] = lost
			}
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
	refused, err := a.put(ctx, files, "Move attachments")
	if errors.Is(err, assetrepo.ErrNameTaken) {
		return 0, said(codeAttachmentsDiffer, err, "The new attachment repository has a different file at a name of the space's attachments.")
	}
	if err != nil {
		return 0, err
	}
	if len(refused) > 0 {
		f := refused[0]
		return 0, saidOf(f.Rel, f.Size, codeAttachmentTooLarge, nil, "The new attachment repository refused %s (%s) for its size. All attachments stay where they are. Remove that attachment, or put a smaller file in its place, and start the move again.", f.Rel, sizeText(f.Size))
	}
	var sent int64
	for _, f := range files {
		sent += f.Size
	}
	a.prog.add(int64(len(files)), sent)
	// Only what reached the repository is further than a run before: a pass that
	// reads nothing new counts towards giving up.
	a.prog.further()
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
		// One the move accounts for is not removed again: it is to be there.
		_, held := a.held[x.Rel]
		if _, there := old[x.Rel]; !there && !held && !seen[x.Rel] && x.Time.After(since) {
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
		got, err := eachRemoved(ctx, a.old.FetchRemoved, group, sub)
		if err != nil {
			return err
		}
		var files []assetrepo.File
		for _, f := range got {
			// One the new repository cannot take is left behind: it cannot be put back.
			if a.limit <= 0 || f.Size <= a.limit {
				files = append(files, assetrepo.File{Rel: f.Rel, Path: f.Path, ID: f.ID, Size: f.Size})
			}
		}
		if len(files) == 0 {
			continue
		}
		refused, err := a.put(ctx, files, "Move attachments removed earlier")
		if err != nil {
			return err
		}
		var rels []string
		for _, f := range files {
			if !slices.ContainsFunc(refused, func(r assetrepo.File) bool { return r.Rel == f.Rel }) {
				rels = append(rels, f.Rel)
			}
		}
		if len(rels) == 0 {
			continue
		}
		if _, err := a.dest.RemoveFiles(ctx, rels, "Remove attachments removed before the move\n\n"+space.RemovedMarker+": "+strconv.Itoa(len(rels)), svc, svc); err != nil {
			return err
		}
	}
	return nil
}

// eachRemoved fetches the removed files into sub; where the history no longer has one
// of them, each is asked for alone and those it has are returned.
func eachRemoved(ctx context.Context, fetch func(context.Context, []space.AssetRestore, string) ([]assetrepo.Fetched, error), group []space.AssetRestore, sub string) ([]assetrepo.Fetched, error) {
	gone := func(err error) bool { return errors.Is(err, space.ErrNotFound) || errors.Is(err, fs.ErrNotExist) }
	got, err := fetch(ctx, group, sub)
	if !gone(err) {
		return got, err
	}
	got = nil
	for i, x := range group {
		alone := filepath.Join(sub, strconv.Itoa(i))
		if err := os.Mkdir(alone, 0o700); err != nil {
			return nil, err
		}
		one, err := fetch(ctx, []space.AssetRestore{x}, alone)
		if err != nil && !gone(err) {
			return nil, err
		}
		got = append(got, one...)
	}
	return got, nil
}

// check holds the new repository's remote to what the space is to have, and returns it.
func (a *across) check(ctx context.Context) (map[string]string, error) {
	want, err := a.want(ctx)
	if err != nil {
		return nil, err
	}
	for rel := range a.lost {
		delete(want, rel)
	}
	var extra []string
	for rel := range a.dest.Files() {
		if _, ok := want[rel]; !ok && !a.gone {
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
// is there again is not listed; the list itself is changed by what changes the files.
func (m *Manager) MissingAssets(ctx context.Context, h *Handle, cursor string, limit int) (items []store.MissingAttachment, next string, err error) {
	id, q := h.Info.ID, m.opt.Store.Q()
	there := func(rel string) bool {
		if b := h.Space.Assets(); b != nil {
			if _, ok := b.Lookup(rel); ok {
				return true
			}
		}
		// One that cannot be read is not there.
		f, err := os.Open(m.ownPath(id, rel))
		if err != nil {
			return false
		}
		f.Close()
		return true
	}
	for len(items) <= limit {
		page, err := store.MissingAttachments(ctx, q, id, cursor, limit+1)
		if err != nil {
			return nil, "", err
		}
		if len(page) == 0 {
			break
		}
		for _, f := range page {
			cursor = f.Path
			if !there(f.Path) {
				items = append(items, f)
			}
		}
	}
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1].Path
	}
	return items, next, nil
}

// DismissMissing takes off the space's list of missing attachments those of the
// paths below assets/, or with all of every one, that the server has no copy of, and
// does nothing else. One it has a copy of stays, and the next move takes it along.
// kept counts those; bytes is the size of those taken off.
func (m *Manager) DismissMissing(ctx context.Context, h *Handle, paths []string, all bool) (removed, kept, bytes int64, err error) {
	id := h.Info.ID
	lk := m.remoteLock(id)
	if err := lk.LockContext(ctx); err != nil {
		return 0, 0, 0, err
	}
	defer lk.Unlock()
	q := m.opt.Store.Q()
	row, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return 0, 0, 0, err
	case m.moveActive(ctx, row):
		return 0, 0, 0, assetsConflict("The attachments are being moved.")
	}
	rows, err := store.MissingAttachments(ctx, q, id, "", 0)
	if err != nil {
		return 0, 0, 0, err
	}
	asked := map[string]bool{}
	for _, p := range paths {
		asked[p] = true
	}
	rows = slices.DeleteFunc(rows, func(f store.MissingAttachment) bool { return !all && !asked[f.Path] })
	if len(rows) == 0 {
		return 0, 0, 0, nil
	}
	c, err := m.copiesOf(ctx, id, h.Space)
	if err != nil {
		return 0, 0, 0, err
	}
	c.lookUp(ctx, rows)
	var drop []string
	for _, f := range rows {
		// A place that cannot be asked may have it.
		ok, err := c.has(ctx, f.Path, f.BlobID)
		var away *placeAway
		if errors.As(err, &away) {
			// Nothing is dropped from the list on the word of a place that was not
			// asked.
			return 0, 0, 0, &space.UnavailableError{Msg: "The server cannot reach " + away.place + " now; nothing was changed. Try again.", Err: err}
		}
		if err != nil {
			return 0, 0, 0, err
		}
		if ok {
			kept++
			continue
		}
		drop = append(drop, f.Path)
		removed, bytes = removed+1, bytes+max(f.Bytes, 0)
	}
	if err := store.DropMissingAttachments(ctx, q, id, drop); err != nil {
		return 0, 0, 0, err
	}
	return removed, kept, bytes, nil
}

// lookUp asks the space's history once for all of the files' contents (has). Where it
// cannot, each is asked for by itself.
func (c *copies) lookUp(ctx context.Context, files []store.MissingAttachment) {
	var ids []string
	for _, f := range files {
		if f.BlobID != "" {
			ids = append(ids, f.BlobID)
		}
	}
	missing, err := c.history().MissingBlobs(ctx, ids)
	if err != nil {
		return
	}
	c.inHistory = make(map[string]bool, len(ids))
	for _, id := range ids {
		c.inHistory[id] = true
	}
	for _, id := range missing {
		c.inHistory[id] = false
	}
}
