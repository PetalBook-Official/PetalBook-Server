package spaces

// The attachment repository of a space (milestone 3.1, docs/api.md
// "Attachment repository"): connecting it, serving and storing attachments
// through it, moving the attachments of the space into it in the background,
// and what eviction has to ask of it.
//
// The pieces: internal/assetcache (the contents, shared bounded cache),
// internal/assetrepo (the meta clone, the table of files, the pushes), and
// here the rows in the state database, the credential, the move and the
// hooks into opening, pulling and evicting a space.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/assetpass"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// ErrNoAssets: the space has no attachment repository (404).
var ErrNoAssets = errors.New("this space has no attachment repository")

// ErrAssetsConflict: the attachment repository cannot be changed now (409 conflict).
var ErrAssetsConflict = errors.New("the attachment repository cannot be changed now")

// ErrAssetsLocked: the settings leave attachments in a repository of their own,
// so they cannot be moved back (409 conflict, current
// {"setting": "storage.assets"}).
var ErrAssetsLocked = errors.New("the administrators keep attachments in a repository of their own")

func assetsConflict(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrAssetsConflict, fmt.Sprintf(format, a...))
}

// assetState is what the manager keeps for attachment repositories.
type assetState struct {
	once  sync.Once
	cache *assetcache.Cache
	// passer passes what the cache does not keep through (assets_pass.go).
	passer *assetpass.Passer
	err    error

	mu        sync.Mutex
	repos     map[string]*assetrepo.Repo
	moving    map[string]bool   // spaces whose uploads go into assets/: a move is queued, or copying
	backing   map[string]bool   // spaces whose attachments are being moved back into assets/: queued, or running (uploads still go to the repository)
	landing   map[string]bool   // of those in moving, the ones whose switch may have reached the remote: uploads go to the new place (assets_move.go)
	phase     map[string]string // the phase of each move queued or running here (MoveCopying, MoveSwitching)
	pinned    map[string]bool
	tenants   map[string]string // the tenant of each space the cache named, remembered (AssetBytesOfTenant)
	connected map[string]bool   // spaces that have an attachment repository; nil until first needed
	// opening holds a lock per space, taken to open its repository from its
	// row and to replace or remove its directory: an open in the middle of a
	// swap would make the directory again, from the row before it.
	opening map[string]*waitLock
	// gates count what each space changes in its repository (disk_back.go).
	gates map[string]*gate
	// heals is what is known of the rebuilding of a damaged clone, per space,
	// and looks bounds how many clones are looked at for damage at once.
	heals map[string]*assetHeal
	looks chan struct{}
}

func (m *Manager) assetsDir(id string) string { return filepath.Join(m.opt.DataDir, "assetrepos", id) }

// AssetCache is the cache of attachment contents.
func (m *Manager) AssetCache() *assetcache.Cache {
	m.as.once.Do(func() {
		m.as.repos = map[string]*assetrepo.Repo{}
		m.as.moving = map[string]bool{}
		m.as.backing = map[string]bool{}
		m.as.landing = map[string]bool{}
		m.as.phase = map[string]string{}
		m.as.pinned = map[string]bool{}
		m.as.looks = make(chan struct{}, 2)
		c, err := assetcache.Open(assetcache.Options{
			Dir:    filepath.Join(m.opt.DataDir, "assetcache"),
			Budget: m.attachmentCap,
			Rule:   m.attachmentRule,
			Room:   m.attachmentRoom,
			Needed: m.neededCopies,
			Pinned: func(id string) bool {
				m.as.mu.Lock()
				defer m.as.mu.Unlock()
				return m.as.pinned[id]
			},
			Now: m.opt.Now,
		})
		if err != nil {
			m.as.err = err
			m.log.Error("could not open the attachment cache", "error", err)
			return
		}
		m.as.cache = c
		m.as.passer = assetpass.New(m.closedCtx(), assetpass.Options{Cache: c, Now: m.opt.Now, Logger: m.log})
		if ids, err := store.PinnedSpaceIDs(context.Background(), m.opt.Store.Q()); err == nil {
			for _, id := range ids {
				m.as.pinned[id] = true
			}
		}
	})
	return m.as.cache
}

func (m *Manager) notePinned(id string, pinned bool) {
	m.AssetCache()
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	if pinned {
		m.as.pinned[id] = true
	} else {
		delete(m.as.pinned, id)
	}
}

// AssetBytes is what the space's attachments take in the cache.
func (m *Manager) AssetBytes(id string) int64 {
	if m.single != nil {
		return 0
	}
	if c := m.AssetCache(); c != nil {
		return c.SpaceBytes(id)
	}
	return 0
}

// AssetBytesOfTenant is what the attachments of one tenant's spaces take in the
// cache: the cache's per-space map in memory, and the tenant of each space it
// names, which is remembered (one query for all the spaces not seen before,
// none after).
func (m *Manager) AssetBytesOfTenant(ctx context.Context, tenant string) (int64, error) {
	if m.single != nil {
		return 0, nil
	}
	c := m.AssetCache()
	if c == nil {
		return 0, nil
	}
	cached := c.Spaces()
	// The tenants are copied out for this call: another may clear the memory
	// (at its bound) between the lookup and the sum, which must not undercount.
	tenants := make(map[string]string, len(cached))
	var unknown []string
	m.as.mu.Lock()
	for id := range cached {
		if t, ok := m.as.tenants[id]; ok {
			tenants[id] = t
		} else {
			unknown = append(unknown, id)
		}
	}
	m.as.mu.Unlock()
	if len(unknown) > 0 {
		if testHookTenantLookup != nil {
			testHookTenantLookup()
		}
		found, err := store.SpaceTenants(ctx, m.opt.Store.Q(), unknown) // a space that is gone is not there: its files are dropped with it
		if err != nil {
			return 0, err
		}
		m.as.mu.Lock()
		if m.as.tenants == nil || len(m.as.tenants)+len(unknown) >= 50_000 {
			m.as.tenants = map[string]string{}
		}
		for _, id := range unknown {
			t, ok := found[id]
			if !ok {
				t = goneTenant // remembered too, so it is not asked about on every call
			}
			m.as.tenants[id] = t // a space never changes tenant
			tenants[id] = t
		}
		m.as.mu.Unlock()
	}
	var total int64
	for id, b := range cached {
		if t := tenants[id]; t != goneTenant && t == tenant {
			total += b
		}
	}
	return total, nil
}

// goneTenant is the tenant remembered for a cached space the database no longer
// has: no tenant's id.
const goneTenant = "\x00gone"

// testHookTenantLookup is called before each lookup of the tenants of cached
// spaces in the database (a test counts them).
var testHookTenantLookup func()

// AssetTotals are the bytes of the attachment cache and its budget.
func (m *Manager) AssetTotals() (total, budget int64) {
	if m.single != nil {
		return 0, 0
	}
	if c := m.AssetCache(); c != nil {
		return c.Total(), c.Budget()
	}
	return 0, m.attachmentCap()
}

// AssetsMode is what the Space object's storage.assets says: "repository" when
// the space has an attachment repository, "bucket" when they are in the site's
// bucket, "disk" when they are on the server's disk, else "space"; *space.UnavailableError when that cannot be read.
func (m *Manager) AssetsMode(ctx context.Context, id string) (string, error) {
	if m.single != nil {
		return "space", nil
	}
	// The place first: a space on the disk may have the repository it is moving to.
	switch place, err := m.placeOf(ctx, id); {
	case err != nil:
		return "", err
	case place == store.AttachmentsBucket:
		return "bucket", nil
	case place == store.AttachmentsDisk:
		return "disk", nil
	}
	m.AssetCache()
	m.as.mu.Lock()
	if m.as.connected == nil {
		m.as.mu.Unlock()
		set, err := store.AssetRepositories(ctx, m.opt.Store.Q())
		if err != nil {
			return "", errPlaceUnknown(err)
		}
		m.as.mu.Lock()
		if m.as.connected == nil {
			m.as.connected = set
		}
	}
	_, ok := m.as.connected[id]
	m.as.mu.Unlock()
	if ok {
		return "repository", nil
	}
	return "space", nil
}

// AssetsModes is AssetsMode for many spaces, by id, with one query for those that
// are not known yet.
func (m *Manager) AssetsModes(ctx context.Context, ids []string) (map[string]string, error) {
	if err := m.readPlaces(ctx, ids); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		mode, err := m.AssetsMode(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = mode
	}
	return out, nil
}

func (m *Manager) noteConnected(id string, on bool) {
	m.AssetCache()
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	if m.as.connected == nil {
		return // read from the database when first needed
	}
	if on {
		m.as.connected[id] = false
	} else {
		delete(m.as.connected, id)
	}
}

// --- the repository of a space ---------------------------------------------------------

func assetStatusOf(r *store.Remote) space.RemoteStatus { return statusOf(r) }

func (m *Manager) persistAssetStatus(id string) func(space.RemoteStatus) {
	return func(st space.RemoteStatus) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := store.UpdateRemoteStatus(ctx, m.opt.Store.Q(), id, store.RoleAssets, store.RemoteStatus{
			State: st.State, ErrorKind: st.Kind, LastError: st.Error, LastGood: st.LastGood, RemoteTip: st.RemoteTip, LastSync: st.LastSync,
		}, m.opt.Now())
		if err != nil {
			m.log.Warn("could not store the state of an attachment repository", "space", id, "error", err)
		}
	}
}

// restoreOldAssets puts the clone a swap set aside back in its place when the row
// still names its repository: a stop came before the row was written. It alone says
// what that repository held. The new one's clone goes where a move across keeps it.
func (m *Manager) restoreOldAssets(ctx context.Context, id, url string) error {
	dir := m.assetsDir(id)
	remoteOf := func(d string) string {
		if _, err := os.Stat(filepath.Join(d, ".git")); err != nil {
			return ""
		}
		return gitstore.New(gitstore.Options{Dir: d, Runner: m.gitRunner()}).RemoteURL(ctx)
	}
	if remoteOf(dir+".old") != url || remoteOf(dir) == url {
		return nil
	}
	if _, err := os.Lstat(dir); err == nil {
		if err := os.RemoveAll(m.acrossDir(id)); err != nil {
			return err
		}
		if err := os.Rename(dir, m.acrossDir(id)); err != nil {
			return err
		}
	}
	return os.Rename(dir+".old", dir)
}

func (m *Manager) openAssetRepo(ctx context.Context, id string, row *store.Remote) (*assetrepo.Repo, error) {
	cache := m.AssetCache()
	if cache == nil {
		return nil, errors.New("the attachment cache is not available")
	}
	// What a swap cut short by a crash left aside (the caller holds the
	// space's open lock, as a swap does).
	if err := m.restoreOldAssets(ctx, id, row.URL); err != nil {
		return nil, err
	}
	m.dropOldAssets(id)
	return assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: m.assetsDir(id), URL: row.URL, Branch: row.Branch,
		Cred: m.credential(id, row), Cache: cache, Status: assetStatusOf(row),
		OnStatus: m.persistAssetStatus(id),
		OnUsed: func() error {
			// Tried a few times here; the repository tries again at its next
			// push when it still fails.
			var err error
			for try := 0; try < 3; try++ {
				if try > 0 {
					time.Sleep(time.Duration(try) * 200 * time.Millisecond)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err = store.MarkAssetsUsed(ctx, m.opt.Store.Q(), id)
				cancel()
				if err == nil {
					return nil
				}
			}
			m.log.Warn("could not record that an attachment went to the attachment repository", "space", id, "error", err)
			return err
		},
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe,
		NetTimeout: m.opt.NetTimeout, FetchFresh: m.opt.FetchFresh, Logger: m.log.With("space", id, "repository", "assets"),
		ClearStaleLocks: m.opt.Serve, // the server holds serve.lock
		OnFailure:       func() { m.healAssets(id) },
		Looks:           m.as.looks,
		OnFiles:         func(files bool) error { return m.assetsRefreshed(id, files) },
		Record:          assetsRecord{m, id},
	})
}

// noteAttachments records files that came into the attachment repository, or were
// removed from it. A failure is logged: the files are where they are either way.
func (b backend) noteAttachments(ctx context.Context, added []store.MissingAttachment, removed []string) {
	if err := store.NoteAttachments(context.WithoutCancel(ctx), b.m.opt.Store.Q(), b.id, added, removed); err != nil {
		b.m.log.Warn("could not record a change of a space's attachments", "space", b.id, "error", err)
	}
}

// assetOpenLock is the lock of the space's repository directory (assetState.opening).
func (m *Manager) assetOpenLock(id string) *waitLock {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	if m.as.opening == nil {
		m.as.opening = map[string]*waitLock{}
	}
	l := m.as.opening[id]
	if l == nil {
		l = &waitLock{}
		m.as.opening[id] = l
	}
	return l
}

// assetRepo returns the attachment repository of the space, opened from its
// row (no network), or nil when the space has none.
func (m *Manager) assetRepo(ctx context.Context, id string) (*assetrepo.Repo, *store.Remote, error) {
	if m.single != nil {
		return nil, nil, nil
	}
	m.AssetCache()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, errPlaceUnknown(err)
	}
	m.as.mu.Lock()
	r := m.as.repos[id]
	m.as.mu.Unlock()
	if r != nil {
		return r, row, nil
	}
	l := m.assetOpenLock(id)
	if err := l.LockContext(ctx); err != nil {
		return nil, nil, err
	}
	defer l.Unlock()
	return m.assetRepoLocked(ctx, id)
}

// assetRepoLocked is assetRepo for a caller that holds the space's open lock:
// the row is read again under it, as a swap may have changed it.
func (m *Manager) assetRepoLocked(ctx context.Context, id string) (*assetrepo.Repo, *store.Remote, error) {
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, errPlaceUnknown(err)
	}
	m.as.mu.Lock()
	r := m.as.repos[id]
	m.as.mu.Unlock()
	if r != nil {
		return r, row, nil
	}
	r, err = m.openAssetRepo(ctx, id, row)
	if err != nil {
		return nil, nil, m.assetOpenFailed(ctx, id, err)
	}
	m.as.mu.Lock()
	if cur := m.as.repos[id]; cur != nil {
		m.as.mu.Unlock()
		r.Close()
		return cur, row, nil
	}
	m.as.repos[id] = r
	m.as.mu.Unlock()
	return r, row, nil
}

// forgetAssetRepo drops the repository of the space and closes it, after the
// operations under way on it have ended: the callers replace or remove its
// directory next, and a push still running would write in it. It returns the
// repository it closed (nil for none). The caller holds the space's open lock
// (assetOpenLock) and not m.as.mu; no operation of the repository takes
// either, so the wait cannot be waited for by what it waits for.
func (m *Manager) forgetAssetRepo(id string) *assetrepo.Repo {
	m.as.mu.Lock()
	r := m.as.repos[id]
	delete(m.as.repos, id)
	m.as.mu.Unlock()
	if r != nil {
		r.CloseWait()
	}
	return r
}

// backend is the space's view of its attachment repository. r is the one the
// space was given (nil when the clone was too damaged to open); what is used is
// the one open for the space now (repo), which a rebuild or a new connection
// changes.
type backend struct {
	m  *Manager
	id string
	r  *assetrepo.Repo
}

// repo is the repository open for the space, nil while there is none.
func (b backend) repo() *assetrepo.Repo {
	b.m.as.mu.Lock()
	defer b.m.as.mu.Unlock()
	return b.m.as.repos[b.id]
}

// none is the answer of a request that found no repository open. A look is
// started, which makes a damaged clone again or opens a whole one.
func (b backend) none() error {
	b.m.healAssets(b.id)
	if b.m.assetsDamaged(b.id) {
		return errAssetsRebuilding()
	}
	return &space.UnavailableError{Msg: "The attachment repository was just replaced or taken away; try again."}
}

// Unknown: a file the table does not have may well be there.
func (b backend) Unknown(string) bool {
	if d := b.cameNow(); d != nil {
		return d.t.doubted()
	}
	r := b.repo()
	return r == nil || !r.Known() || b.m.assetsDamaged(b.id)
}

func (b backend) Lookup(rel string) (space.AssetInfo, bool) {
	if d := b.cameNow(); d != nil {
		return d.Lookup(rel)
	}
	if r := b.repo(); r != nil {
		return r.Lookup(rel)
	}
	return space.AssetInfo{}, false
}

func (b backend) Open(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
	if d, err := b.came(ctx); err != nil {
		return nil, space.AssetInfo{}, err
	} else if d != nil {
		return d.Open(ctx, rel)
	}
	r := b.repo()
	if r == nil {
		return nil, space.AssetInfo{}, b.none()
	}
	if info, ok := b.Lookup(rel); ok {
		if f := b.m.ownCopy(b.id, rel, info); f != nil {
			return f, info, nil
		}
	}
	f, info, err := r.Open(ctx, rel)
	if errors.Is(err, space.ErrNotFound) && b.Unknown(rel) {
		err = errAssetsUnknown()
		if b.m.assetsDamaged(b.id) {
			err = errAssetsRebuilding()
		}
	}
	return f, info, err
}

// ownCopy opens the space's own file of an attachment while it is not known
// whether the switch of its move landed: when it did not, the file is still
// there, and is read without the network, which is what the move waits for. nil
// when it is not there with the contents the new place has.
func (m *Manager) ownCopy(id, rel string, info space.AssetInfo) *os.File {
	if !m.hasOwnCopy(id, rel) {
		return nil
	}
	f, err := os.Open(m.ownPath(id, rel))
	if err != nil {
		return nil
	}
	if fi, err := f.Stat(); err == nil && (info.Size < 0 || fi.Size() == info.Size) {
		if sum, err := gitstore.BlobIDFrom(f, fi.Size()); err == nil && sum == info.ID {
			if _, err := f.Seek(0, io.SeekStart); err == nil {
				return f
			}
		}
	}
	f.Close()
	return nil
}

func (m *Manager) ownPath(id, rel string) string {
	root, _ := m.paths(id)
	return filepath.Join(root, space.AssetsDir, filepath.FromSlash(rel))
}

// hasOwnCopy reports whether ownCopy has a file to look at.
func (m *Manager) hasOwnCopy(id, rel string) bool {
	m.as.mu.Lock()
	landing := m.as.landing[id]
	m.as.mu.Unlock()
	if !landing {
		return false
	}
	fi, err := os.Lstat(m.ownPath(id, rel))
	return err == nil && fi.Mode().IsRegular()
}

// Direct: uploads go to the repository, except while the attachments of the
// space are being copied (they go into assets/ of the space then, and the
// switch takes them over).
func (b backend) Direct() bool {
	b.m.as.mu.Lock()
	defer b.m.as.mu.Unlock()
	return !b.m.as.moving[b.id] || b.m.as.landing[b.id]
}

func (b backend) Put(ctx context.Context, files []space.AssetFile, author, committer gitstore.Identity) error {
	done, disk, err := b.change(ctx)
	if err != nil {
		return err
	} else if disk != nil {
		return disk.Put(ctx, files, author, committer)
	}
	defer done()
	first, err := b.m.admitAttachments(ctx, b.id)
	if err != nil {
		return err
	}
	fs := make([]assetrepo.File, len(files))
	for i, f := range files {
		fs[i] = assetrepo.File{Rel: f.Rel, Data: f.Data, Path: f.Path, ID: f.ID, Size: f.Size, Upload: f.Path != ""}
	}
	msg := "Add an attachment"
	if len(files) > 1 {
		msg = fmt.Sprintf("Add %d attachments", len(files))
	}
	msg += "\n\n" + addedTrailer + ": " + b.id
	r := b.repo()
	if r == nil {
		return b.none()
	}
	if err := r.Put(ctx, fs, author, committer, msg); err != nil {
		return err
	}
	b.m.gotAttachment(ctx, b.id, first)
	added := make([]store.MissingAttachment, len(files))
	for i, f := range files {
		a := store.MissingAttachment{Path: f.Rel, BlobID: f.ID, Bytes: f.Size}
		if f.Data != nil {
			a.BlobID, a.Bytes = gitstore.BlobID(f.Data), int64(len(f.Data))
		} else if info, ok := r.Lookup(f.Rel); a.BlobID == "" && ok {
			a.BlobID, a.Bytes = info.ID, info.Size
		}
		added[i] = a
	}
	b.noteAttachments(ctx, added, nil)
	return nil
}

// The attachment repository takes part in the removal of attachments no page
// refers to (space.AssetCleaner). While the attachments of the space are being
// copied into it, the space's own assets/ and the repository both hold files
// and neither is the whole: nothing is listed and nothing is removed or put
// back then.

var _ space.AssetCleaner = backend{}

func (b backend) Files() []space.AssetListing {
	if d := b.cameNow(); d != nil {
		return d.Files()
	}
	r := b.repo()
	if !b.idle() || r == nil {
		return nil
	}
	return r.Listing()
}

func (b backend) Added(ctx context.Context) (map[string]time.Time, error) {
	if d, err := b.came(ctx); err != nil {
		return nil, err
	} else if d != nil {
		return d.Added(ctx)
	}
	r := b.repo()
	if r == nil {
		return nil, b.none()
	}
	return r.Added(ctx)
}

// idle reports that no move of the space's attachments is queued or running:
// then the attachment repository holds the whole of them.
func (b backend) idle() bool {
	b.m.as.mu.Lock()
	defer b.m.as.mu.Unlock()
	return !b.m.as.moving[b.id] && !b.m.as.backing[b.id]
}

func (b backend) copying() error {
	if b.idle() {
		return nil
	}
	return &space.UnavailableError{Msg: "The attachments of this space are being moved between the space and the attachment repository; try again when that is done."}
}

func (b backend) Remove(ctx context.Context, rels []string, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	done, disk, err := b.change(ctx)
	if err != nil {
		return "", err
	} else if disk != nil {
		return disk.Remove(ctx, rels, message, author, committer)
	}
	defer done()
	r := b.repo()
	if r == nil {
		return "", b.none()
	}
	commit, err := r.RemoveFiles(ctx, rels, message, author, committer)
	if err == nil {
		b.noteAttachments(ctx, nil, rels)
	}
	return commit, err
}

func (b backend) Removals(ctx context.Context) ([]space.AssetRemoval, error) {
	if d, err := b.came(ctx); err != nil {
		return nil, err
	} else if d != nil {
		return d.Removals(ctx)
	}
	r := b.repo()
	if r == nil {
		return nil, b.none()
	}
	rs, err := r.Removals(ctx)
	if err != nil {
		return nil, err
	}
	return b.m.withDiskRemovals(ctx, b.id, rs)
}

func (b backend) Restore(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	done, disk, err := b.change(ctx)
	if err != nil {
		return "", err
	} else if disk != nil {
		return disk.Restore(ctx, files, message, author, committer)
	}
	defer done()
	r := b.repo()
	if r == nil {
		return "", b.none()
	}
	message += "\n\n" + addedTrailer + ": " + b.id
	// What was removed while the space was on the server's disk has no commit, and is
	// there still. It goes first: the network can stop either, and of the other the
	// repository keeps the contents.
	var kept, own []space.AssetRestore
	var last map[string]string // the last removal of each path, asked for when one names none
	for _, f := range files {
		if f.Commit == "" && f.Removal == "" {
			if last == nil {
				rs, err := b.Removals(ctx)
				if err != nil {
					return "", err
				}
				last = make(map[string]string, len(rs))
				for _, x := range rs {
					last[x.Rel] = x.Removal
				}
			}
			f.Removal = last[f.Rel]
		}
		if f.Commit == "" && f.Removal != "" {
			kept = append(kept, f)
		} else {
			own = append(own, f)
		}
	}
	if len(kept) > 0 {
		if err := b.m.restoreKept(ctx, b.id, r, kept, message, author, committer); err != nil {
			return "", err
		}
	}
	return r.RestoreFiles(ctx, own, message, author, committer)
}

// openAssets is the place of the attachments of a space that is being opened, when that
// is the bucket or the server's disk (nil: neither). It is given to space.Open, so that
// the space knows it from its first step. opened is called with the space, or with nil
// when it could not be opened.
func (m *Manager) openAssets(ctx context.Context, id string) (b space.AssetBackend, opened func(*space.Space), err error) {
	place, err := m.placeOf(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if place == store.AttachmentsGit {
		return nil, func(*space.Space) {}, nil
	}
	t, err := m.openTable(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	kept := keptFiles{m, id, t}
	if b = (diskBackend{kept}); place == store.AttachmentsBucket {
		m.AssetCache()
		b = bucketBackend{kept}
	}
	return b, func(sp *space.Space) {
		if sp != nil {
			m.tableOf(sp, t)
		}
		m.dropTable(t)
	}, nil
}

// attachAssets gives a space that was just opened its attachment repository.
// Nothing here touches the network: the table is what the last refresh left,
// and a refresh follows in the background (on a restored site that is held only once a
// person uses the space, see acquireAs).
//
// While the database does not say whether the attachments are in the bucket, and
// which, the space must not be used: it would commit an upload to its own
// repository.
func (m *Manager) attachAssets(ctx context.Context, id string, sp *space.Space) error {
	if on, err := m.onDisk(ctx, id); err != nil || on {
		return err // given it as it was opened
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return err
	} else if sb != nil {
		bk, err := m.bucketBackendOf(ctx, id)
		if err != nil {
			return err
		}
		m.settleSwitch(ctx, id, sp)
		bk.give(sp)
		return nil
	}
	r, row, err := m.assetRepo(ctx, id)
	if err != nil {
		// It has the repository all the same, so that nothing is stored in the
		// space instead: a request starts the look that opens it, or makes a
		// damaged clone again. Whether it has one must be known.
		row, rerr := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
		if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			return errPlaceUnknown(rerr)
		}
		if rerr == nil && row.URL != "" && !row.MovedBack() {
			sp.SetAssets(backend{m, id, nil})
		}
		if !errors.Is(err, assetrepo.ErrDamaged) {
			m.log.Error("could not open the attachment repository of a space; its attachments are not available", "space", id, "error", err)
		}
		return nil
	}
	if r == nil || row.MovedBack() {
		return nil // the attachments were moved back: the space keeps them in assets/ itself
	}
	m.settleSwitch(ctx, id, sp)
	sp.SetAssets(backend{m, id, r})
	if _, held := m.opt.Store.Held(); held {
		return nil
	}
	m.goBg(func() { m.refreshAssets(id, sp) })
	return nil
}

// refreshAssets brings the table up to date with the remote (the fetch of a
// pull), and the checks that said an attachment was missing with it.
func (m *Manager) refreshAssets(id string, sp *space.Space) {
	ctx, cancel := context.WithTimeout(m.closedCtx(), 2*time.Minute)
	defer cancel()
	r, _, err := m.assetRepo(ctx, id)
	if err != nil || r == nil {
		return
	}
	if err := m.nameBaseline(ctx, id, sp); err != nil {
		m.log.Warn("could not list the attachments the pages of a space name", "space", id, "error", err)
	}
	added, _, err := r.Refresh(ctx, false)
	if err != nil {
		var ue *space.UnavailableError
		if !errors.As(err, &ue) {
			m.log.Warn("could not refresh the attachment table", "space", id, "error", err)
		}
		return
	}
	if len(added) > 0 && len(added) <= 5000 {
		sp.AssetsAppeared(added)
	}
}

// --- the views --------------------------------------------------------------------------

// MoveView is how far moving the attachments has come.
type MoveView struct {
	Direction        string // MoveIn or MoveBack
	State            string
	Files, FilesDone int64
	Bytes, BytesDone int64
	Error            string
	Code             string    // why it failed
	Path             string    // the attachment it failed for, when it was one
	PathBytes        int64     // and its size
	NotBefore        time.Time // when it is tried again, zero while it does not wait for that
}

// AssetsView is the attachment repository as the API shows it.
type AssetsView struct {
	RemoteView
	Move *MoveView
}

// assetsView is what is shown of the attachment repository in row after a change that
// was made: it has an answer even when the row cannot be read again, which then
// leaves the move out.
func (m *Manager) assetsView(ctx context.Context, h *Handle, row *store.Remote) *AssetsView {
	if now, j, err := m.rowWithMove(ctx, row); err == nil {
		return m.assetsViewOf(now, j)
	}
	return m.assetsViewOf(row, nil)
}

// assetsViewOf shows row with its last move j, nil when there is none.
func (m *Manager) assetsViewOf(row *store.Remote, j *store.Job) *AssetsView {
	v := &AssetsView{RemoteView: RemoteView{URL: row.URL, Branch: row.Branch, CredType: row.CredType, Username: row.Username,
		State: row.State, LastSync: row.LastSync, Error: row.LastError}}
	if row.State == store.RemoteError {
		v.ErrorCode = row.ErrorKind
	}
	if r, _, _ := m.assetRepo(context.Background(), row.SpaceID); r != nil {
		st := r.Status()
		v.State, v.LastSync, v.Error, v.ErrorCode = st.State, st.LastSync, st.Error, ""
		if st.State == space.RemoteError {
			v.ErrorCode = st.Kind
		}
	}
	v.Provider = row.Provider
	if v.Provider == "" {
		v.Provider = store.ProviderGit
	}
	switch row.CredType {
	case CredConnection:
		v.Connection = m.connectionView(row)
	case CredSSH:
		v.PublicKey = row.PubKey
		v.Fingerprint, _ = gitstore.Fingerprint(row.PubKey)
		v.HostKey = gitstore.HostKeyFingerprint(m.knownHosts(row.SpaceID))
	}
	v.Move = m.moveViewOf(row, j)
	return v
}

// AssetsRemote returns the attachment repository of the space, or ErrNoRemote
// when it has none.
func (m *Manager) AssetsRemote(ctx context.Context, h *Handle) (*AssetsView, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), h.Info.ID, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		if sb, err := m.bucketPlacement(ctx, h.Info.ID); err != nil {
			return nil, err
		} else if sb != nil {
			_ = m.settleBucketMove(ctx, h.Space, sb)
			return m.bucketView2(ctx, sb), nil // in the bucket (or moved back from it): the last move is shown
		}
		return nil, ErrNoAssets
	}
	if err != nil {
		return nil, err
	}
	_ = m.settleMove(ctx, h.Space, row)
	row, j, err := m.rowWithMove(ctx, row)
	if errors.Is(err, store.ErrNotFound) {
		return m.AssetsRemote(ctx, h) // disconnected meanwhile
	}
	if err != nil {
		return nil, err
	}
	return m.assetsViewOf(row, j), nil
}

// --- connecting --------------------------------------------------------------------------

func (m *Manager) needSpaceRemote(ctx context.Context, id string) (*store.Remote, error) {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !r.Connected()) {
		return nil, &RequiredError{Require: m.Storage().Remotes.Require, Msg: "The space has to follow a remote repository before it can have an attachment repository."}
	}
	return r, err
}

// spaceRemote is the remote of the space's notes, or an empty row for a space that
// follows none: it has an attachment repository like any other.
func (m *Manager) spaceRemote(ctx context.Context, id string) (*store.Remote, error) {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !r.Connected()) {
		return &store.Remote{}, nil
	}
	return r, err
}

// ownInstallation refuses a member's own connection for an organization's space:
// its attachments go through the organization's installation.
func (m *Manager) ownInstallation(h *Handle, via string) error {
	if h.Info.Personal || h.Info.TenantID == store.DefaultTenantID || via != connections.ViaUser {
		return nil
	}
	return &RequiredError{Reason: ReasonNotAccepted, About: AboutAssets, Require: "any",
		Msg: "An organization's attachments go to a repository through the organization's own installation, not through a member's connection."}
}

// ConnectAssets connects the attachment repository of the space, or replaces
// its address and credential. The repository is looked at before anything is
// stored: an unreachable one, or one the space cannot take, changes nothing.
func (m *Manager) ConnectAssets(ctx context.Context, h *Handle, req ConnectRequest) (*AssetsView, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if _, err := m.box(); err != nil {
		return nil, err
	}
	id := h.Info.ID
	if err := m.refuseWhileMoving(id); err != nil {
		return nil, err
	}
	if err := m.refuseHalfInBucket(ctx, h); err != nil {
		return nil, err
	}
	var remote gitstore.Remote
	var ghCred *connections.Cred
	var err error
	if req.CredType == CredConnection {
		// As for the space's own repository (Connect): an organization's space
		// takes only its own people's connection (sameTenant).
		sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the caller has open, by id
		if err != nil {
			return nil, err
		}
		if req.Via == connections.ViaUser {
			if err := m.sameTenant(ctx, req.Provider, sp.TenantID, req.UserID); err != nil {
				return nil, err
			}
		}
		if remote, ghCred, err = m.resolveConnection(ctx, connections.ScopeOfSpace(sp.TenantID, sp.Personal), req); err != nil {
			return nil, err
		}
	} else if remote, err = gitstore.ParseURL(req.URL, m.hostPolicy()); err != nil {
		return nil, err
	}
	return m.connectAssetsWith(ctx, h, req, remote, ghCred, false)
}

// connectAssetsWith is ConnectAssets once the address and credential are known;
// onProvider says the repository was made or looked up for the person
// (ConnectAssetsSync).
func (m *Manager) connectAssetsWith(ctx context.Context, h *Handle, req ConnectRequest, remote gitstore.Remote, ghCred *connections.Cred, onProvider bool) (*AssetsView, error) {
	box, err := m.box()
	if err != nil {
		return nil, err
	}
	id := h.Info.ID
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = "main"
	}
	if err := gitstore.ValidBranch(branch); err != nil {
		return nil, fmt.Errorf("%w: %s is not a usable branch name", ErrInvalid, branch)
	}
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	// Asked again: the platform was waited for, and a move may have run meanwhile.
	if err := m.refuseButOwn(ctx, id); err != nil {
		return nil, err
	}
	if err := m.refuseHalfInBucket(ctx, h); err != nil {
		return nil, err
	}
	if req.CredType == CredConnection && ghCred != nil {
		if err := m.ownInstallation(h, ghCred.Via); err != nil {
			return nil, err
		}
	}
	spaceRow, err := m.spaceRemote(ctx, id)
	if err != nil {
		return nil, err
	}
	if onProvider && spaceRow.TargetID != "" {
		return nil, ErrTargetBound
	}
	{
		var repoID int64
		prov := store.ProviderGit
		if ghCred != nil {
			repoID, prov = ghCred.RepoID, req.Provider
		}
		if err := m.claimAssetsRepo(ctx, id, prov, repoID, remote.URL); err != nil {
			return nil, err
		}
		defer m.releaseRepo(id, remote.URL)
	}
	old, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if old != nil && old.URL == "" {
		old = nil
	}
	if spaceRow.TargetID != "" {
		if err := m.checkTargetAssets(ctx, spaceRow.TargetID, old, req, remote, ghCred); err != nil {
			return nil, err
		}
	}
	if old != nil && m.moveActive(ctx, old) {
		return nil, assetsConflict("The attachments are being moved.")
	}
	{
		prov := ""
		if ghCred != nil {
			prov = req.Provider
		}
		if err := m.checkFileLimit(ctx, h, prov, remote.URL); err != nil {
			return nil, err
		}
	}
	apart, err := m.keptApart(ctx, id)
	if err != nil {
		return nil, err
	}
	// While the attachments are on the server's disk or in the bucket, nothing the
	// repository has is needed. A repository the space uses, or may refer to files
	// of, is left only by moving them to the new one.
	across := false
	var repoID int64
	if req.CredType == CredConnection {
		repoID = ghCred.RepoID
	}
	other := old != nil && (old.URL != remote.URL || replacedBy(old, store.Remote{URL: remote.URL, RepoID: repoID}))
	if other && !apart && !old.MovedBack() {
		if across = old.HasAssets(); !across {
			// Files it had when it was connected (or that went to it without being
			// recorded): the space may refer to them.
			r, err := m.assetsToLetGo(ctx, id, old)
			if err != nil {
				return nil, err
			}
			across = r != nil && r.Count() > 0
		}
	}
	row := store.Remote{SpaceID: id, URL: remote.URL, Branch: branch, State: store.RemoteOK, Updated: m.opt.Now(), TargetID: spaceRow.TargetID}
	switch req.CredType {
	case CredToken:
		if remote.Scheme != "https" && remote.Scheme != "http" && remote.Scheme != "file" {
			return nil, fmt.Errorf("%w: a token goes with an https address; use an ssh key for %s", ErrInvalid, remote.URL)
		}
		row.CredType = CredToken
		row.Username = strings.TrimSpace(req.Username)
		if row.Username == "" && old != nil {
			row.Username = old.Username
		}
		if row.Username == "" {
			row.Username = "x-access-token"
		}
		if strings.ContainsAny(row.Username, " \t\r\n:\x00") {
			return nil, fmt.Errorf("%w: the user name is not usable", ErrInvalid)
		}
		switch {
		case req.Token != "":
			if strings.ContainsAny(req.Token, "\r\n\x00") || len(req.Token) > 4096 {
				return nil, fmt.Errorf("%w: the token is not usable", ErrInvalid)
			}
			if row.TokenEnc, err = box.Seal(id, "token", []byte(req.Token)); err != nil {
				return nil, err
			}
		case old != nil && old.TokenEnc != "" && old.URL == remote.URL:
			row.TokenEnc = old.TokenEnc
		default:
			return nil, fmt.Errorf("%w: a token is required", ErrInvalid)
		}
	case CredSSH:
		// The key pair of the space is the attachment repository's too: add its
		// public key to that repository as well.
		if remote.Scheme != "ssh" {
			return nil, fmt.Errorf("%w: an ssh key goes with an ssh address (git@host:path); use a token for %s", ErrInvalid, remote.URL)
		}
		if spaceRow.PrivKeyEnc == "" {
			return nil, fmt.Errorf("%w: the space has no ssh key; connect the attachment repository with a token, or generate the space's key first", ErrInvalid)
		}
		row.CredType, row.PrivKeyEnc, row.PubKey = CredSSH, spaceRow.PrivKeyEnc, spaceRow.PubKey
	case CredConnection:
		row.CredType, row.Provider = CredConnection, req.Provider
		row.Via, row.InstallationID, row.RepoID, row.CredUserID = ghCred.Via, ghCred.InstallationID, ghCred.RepoID, ghCred.UserID
	default:
		return nil, fmt.Errorf("%w: credential.type must be ssh, token or connection", ErrInvalid)
	}
	if across {
		return m.startAcross(ctx, h, old, row, req.UserID, req.StartAgain)
	}
	return m.finishConnectAssets(ctx, h, old, row, req.UserID, req.StartAgain)
}

// finishConnectAssets opens the repository in a directory of its own, looks at
// it (the fetch also proves the credential), applies the rules about what it
// may hold, and only then stores the row. userID is who asks.
func (m *Manager) finishConnectAssets(ctx context.Context, h *Handle, old *store.Remote, row store.Remote, userID string, startAgain bool) (*AssetsView, error) {
	id := h.Info.ID
	cache := m.AssetCache()
	if cache == nil {
		return nil, errors.New("the attachment cache is not available")
	}
	// A repository tried out is a directory of its own until it is accepted.
	trial := m.assetsDir(id) + ".new"
	os.RemoveAll(trial)
	defer os.RemoveAll(trial)
	apart, err := m.keptApart(ctx, id)
	if err != nil {
		return nil, err
	}
	// The same repository connected again: its history is held to the one known.
	again := !apart && old != nil && old.URL == row.URL && !old.MovedBack()
	trialOf := &trialRecord{assetsRecord: assetsRecord{m, id}}
	var record assetrepo.Record
	if again {
		if err := m.nameBaseline(ctx, id, h.Space); err != nil {
			return nil, oldAway(err)
		}
		record = trialOf
	}
	repo, err := assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: trial, URL: row.URL, Branch: row.Branch, Cred: m.credential(id, &row), Cache: cache,
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe, NetTimeout: m.opt.NetTimeout,
		FetchFresh: time.Nanosecond, Record: record,
	})
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	// The fetch is held to the head recorded before it; one recorded while it ran, by
	// an upload, has it done again.
	var lost []store.MissingAttachment
	for try := 0; ; try++ {
		var before string
		if again {
			if before, err = store.AssetsListingHead(ctx, m.opt.Store.Q(), id); err != nil {
				return nil, err
			}
			trialOf.before, trialOf.taken = &before, nil
		}
		if _, _, err := repo.Refresh(ctx, true); err != nil {
			return nil, err
		}
		if !again {
			break
		}
		if lost, err = trialOf.lost(ctx); err != nil {
			return nil, err
		}
		now, err := store.AssetsListingHead(ctx, m.opt.Store.Q(), id)
		if err != nil {
			return nil, err
		}
		if now == before {
			break
		}
		if try == 4 {
			return nil, assetsConflict("The attachments keep changing; try again.")
		}
	}
	if again && !startAgain {
		if err := m.refuseReplaced(ctx, h, lost, repo.Files()); err != nil {
			return nil, err
		}
	}
	own := false // the space has files in its own assets/
	if _, follows := h.Space.Remote(); !follows && !apart && (old == nil || old.URL != row.URL) {
		if own, err = hasOwnAssets(h.Space); err != nil {
			return nil, err
		}
	}
	// A new credential for the repository the attachments came back from: they stay.
	// One made again at its address is another repository, and they go to it.
	cameBack := apart && old != nil && old.URL == row.URL && !replacedBy(old, row) && old.MovedBack()
	if cameBack {
		// What it has does not matter.
	} else if apart {
		if err := m.fitsDisk(ctx, id, repo); err != nil {
			return nil, err
		}
	} else if repo.Count() > 0 && (old == nil || old.URL != row.URL) {
		// A repository with content is taken only while the space has never used
		// one and has no attachments of its own: it takes the space's files.
		if old != nil && old.HasAssets() {
			return nil, assetsConflict("The attachment repository has files of its own, and the space has used another one.")
		}
		if _, follows := h.Space.Remote(); follows {
			files, err := h.Space.AssetsAtHead(ctx)
			if err != nil {
				return nil, err
			}
			own = len(files) > 0
		}
		if own {
			return nil, assetsConflict("That repository has files, and the space has attachments of its own in assets/.")
		}
	}
	// Accepted: the trial directory becomes the repository's. Nothing opens the
	// repository until the row is the new one and it is open again.
	// The listing of the repository accepted is recorded with its row, worked out
	// before the transaction.
	var change *store.ListingChange
	if t := trialOf.taken; again && t != nil {
		change, err = store.PlanAssetsListing(ctx, m.opt.Store.Q(), id, t.from, t.head, t.files, t.replaced)
	} else if !again {
		head, files := repo.Recorded()
		var from string
		if from, err = store.AssetsListingHead(ctx, m.opt.Store.Q(), id); err == nil {
			change, err = store.PlanAssetsListing(ctx, m.opt.Store.Q(), id, from, head, listedRows(files), false)
		}
	}
	if err != nil && !errors.Is(err, store.ErrListingMoved) {
		return nil, err
	}
	err = nil
	var with []func(store.Q) error
	if change != nil {
		with = append(with, func(q store.Q) error {
			if !again {
				return change.Make(ctx, q)
			}
			// A listing recorded since is newer than the one tried out: it stays.
			if err := change.Write(ctx, q); !errors.Is(err, store.ErrListingMoved) {
				return err
			}
			return nil
		})
	}
	if again && startAgain {
		with = append(with, func(q store.Q) error { return store.TellMissingAttachments(ctx, q, id) })
	}
	r, arow, err := m.swapAssetRepo(ctx, id, trial, repo, row, with...)
	if err != nil || r == nil {
		if old != nil && !apart {
			m.reattachAssets(h, id)
		}
		return nil, errors.Join(err, errors.New("the attachment repository could not be opened"))
	}
	// The row is the new one now.
	// An upload that landed after the trial looked is in it all the same.
	landed := arow.Used == store.AssetsUsed && (old == nil || old.Used == store.AssetsUnused)
	if err := store.SetAssetsFoundEmpty(ctx, m.opt.Store.Q(), id, repo.Count() == 0 && !landed); err != nil {
		m.log.Warn("could not record what an attachment repository holds", "space", id, "error", err)
	}
	if cameBack {
		return m.assetsView(ctx, h, arow), nil
	}
	if apart {
		if repo.Count() == 0 {
			// ErrAttachmentState: it has some since a moment ago, whose move is a job.
			if moved, err := m.leaveEmptyDisk(ctx, h, arow.URL); err != nil && !errors.Is(err, store.ErrAttachmentState) {
				return nil, err
			} else if moved != nil {
				return m.assetsView(ctx, h, moved), nil
			}
		}
		// The space keeps them where they are until the move that starts now has ended.
		m.at("move-pending")
		if err := m.startDiskMove(ctx, arow, userID, m.nameOf(ctx, userID), ExemptFromCooldown); err != nil {
			m.log.Warn("the move of a space's attachments into the repository just connected could not be started", "space", id, "error", err)
		}
		return m.assetsView(ctx, h, arow), nil
	}
	h.Space.SetAssets(backend{m, id, r})
	m.goBg(func() { m.refreshAssets(id, h.Space) })
	return m.assetsView(ctx, h, arow), nil
}

// refuseReplaced refuses the attachment repository of the space, connected again,
// when its history was replaced and files are lacking that nobody has gone on knowing
// of: those the trial found lost, and those listed so, that have does not have.
func (m *Manager) refuseReplaced(ctx context.Context, h *Handle, lost []store.MissingAttachment, have map[string]string) error {
	rows, err := store.MissingAttachments(ctx, m.opt.Store.Q(), h.Info.ID, "", 0)
	if err != nil {
		return err
	}
	l := &oldLook{held: map[string]store.MissingAttachment{}, listed: true, ask: true}
	for _, f := range append(rows, lost...) {
		if _, there := have[f.Path]; !there && f.Untold {
			l.held[f.Path] = f
		}
	}
	if len(l.held) == 0 {
		return nil
	}
	e, err := m.lostOf(ctx, h, l)
	var away *placeAway
	switch {
	case errors.As(err, &away):
		return &AssetsUnreachableError{Files: -1, Bytes: -1}
	case err != nil:
		return err
	}
	return e
}

// hasOwnAssets reports whether the space has files in its own assets/.
func hasOwnAssets(sp *space.Space) (bool, error) {
	found := false
	err := filepath.WalkDir(filepath.Join(sp.Root(), space.AssetsDir), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasPrefix(d.Name(), ".") {
			found = true
			return fs.SkipAll
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return found, err
}

// fitsDisk refuses an attachment repository that has other files than the space, whose
// attachments are on the server's disk or in the bucket and are to go there: a space with none takes over
// what the repository has.
func (m *Manager) fitsDisk(ctx context.Context, id string, repo *assetrepo.Repo) error {
	have := repo.Files()
	if len(have) == 0 {
		return nil
	}
	files, err := store.LiveAttachments(ctx, m.opt.Store.Q(), id)
	if err != nil || len(files) == 0 {
		return err
	}
	same := 0
	for _, f := range files {
		if have[f.Path] == f.BlobID {
			same++
		}
	}
	if same < len(have) {
		return assetsConflict("That repository has files, and the space has attachments of its own.")
	}
	return nil
}

// reattachAssets gives the space the repository the row names after a swap
// that failed: the swap has put the old directory back, and the repository
// the space held was closed for it. When it cannot be opened, there is none for
// the space to use (an upload then answers that the repository is unavailable)
// and the row says so.
func (m *Manager) reattachAssets(h *Handle, id string) {
	ctx := context.WithoutCancel(context.Background())
	r, _, err := m.assetRepo(ctx, id)
	if err == nil && r != nil {
		h.Space.SetAssets(backend{m, id, r})
		return
	}
	msg := "The attachment repository could not be opened again after it was replaced; connect it again."
	if err != nil {
		msg += " " + err.Error()
	}
	m.log.Error("the attachment repository of a space could not be restored after a failed replacement", "space", id, "error", err)
	m.persistAssetStatus(id)(space.RemoteStatus{State: space.RemoteError, Error: msg})
}

// dropOldAssets removes the directory a replacement set aside, once that is on the
// disk: a power cut could otherwise bring it back in place with files missing. It
// stays until the next open when it cannot be. The caller holds the space's open
// lock.
func (m *Manager) dropOldAssets(id string) {
	aside := m.assetsDir(id) + ".old"
	if !pathExists(aside) {
		return
	}
	err := m.syncDir(filepath.Dir(aside))
	if err == nil {
		err = os.RemoveAll(aside)
	}
	if err != nil {
		m.log.Warn("could not remove the old directory of an attachment repository", "space", id, "error", err)
	}
}

// swapAssetRepo puts the repository tried out in the place of the space's
// directory. The new one is put on the disk first: it holds nothing that is not
// on its remote, but one a power cut left with empty files does not open again.
// The old directory is moved aside, not removed: the new one goes in, that is put
// on the disk, the row is written, and only then is the old one deleted. When any step
// fails, the old directory is put back (the caller opens the old repository
// again from it), so a failure leaves what there was.
func (m *Manager) swapAssetRepo(ctx context.Context, id, trial string, repo *assetrepo.Repo, row store.Remote, with ...func(store.Q) error) (*assetrepo.Repo, *store.Remote, error) {
	l := m.assetOpenLock(id)
	l.Lock()
	defer l.Unlock()
	// Closed after the operations on it have ended: a push still running would
	// write in the directory that is moved here.
	m.forgetAssetRepo(id)
	repo.CloseWait()
	if err := m.flushClone(ctx, trial); err != nil {
		return nil, nil, err
	}
	err := m.exchangeAssetsDir(id, trial, func() error {
		m.at("assets-swap-row")
		row.State, row.LastSync, row.Updated = store.RemoteOK, m.opt.Now(), m.opt.Now()
		row.Role = store.RoleAssets
		if len(with) == 0 {
			return store.PutRemote(ctx, m.opt.Store.Q(), row)
		}
		// The row and what goes with it are one change.
		return m.opt.Store.Tx(ctx, func(q store.Q) error {
			if err := store.PutRemote(ctx, q, row); err != nil {
				return err
			}
			for _, f := range with {
				if err := f(q); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		return nil, nil, err
	}
	m.clearAssetsDamaged(id) // another clone is in place
	m.noteConnected(id, true)
	return m.assetRepoLocked(ctx, id)
}

// exchangeAssetsDir puts the directory trial, which is on the disk, in the
// place of the space's, and calls commit (nil for none) once that is on the
// disk too. The caller holds the space's open lock and has closed the
// repositories of both.
func (m *Manager) exchangeAssetsDir(id, trial string, commit func() error) error {
	dir := m.assetsDir(id)
	aside := dir + ".old"
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if m.dropOldAssets(id); pathExists(aside) {
		return errors.New("what an earlier replacement set aside could not be removed")
	}
	hadOld := true
	if err := os.Rename(dir, aside); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		hadOld = false
	}
	// Back to what there was; the caller opens it again.
	rollback := func(moved bool, cause error) error {
		if moved {
			os.Rename(dir, trial) // not deleted in place: a stop would leave a part of it there
		}
		if hadOld {
			if err := os.Rename(aside, dir); err != nil {
				m.log.Error("could not put back the directory of an attachment repository", "space", id, "error", err)
				return errors.Join(cause, err)
			}
		}
		return cause
	}
	m.at("assets-swap")
	if err := os.Rename(trial, dir); err != nil {
		return rollback(false, err)
	}
	if err := m.syncDir(filepath.Dir(dir)); err != nil {
		return rollback(true, err)
	}
	if commit != nil {
		if err := commit(); err != nil {
			return rollback(true, err)
		}
	}
	m.dropOldAssets(id)
	return nil
}

// checkTargetAssets holds the attachment repository of a space made at a target
// to the target: only a repository in the target's organisation, through the
// target's installation, and the one it has already when it has one. old is the
// row there is (nil for none).
func (m *Manager) checkTargetAssets(ctx context.Context, targetID string, old *store.Remote, req ConnectRequest, remote gitstore.Remote, cred *connections.Cred) error {
	if old != nil && (old.TargetID != targetID || old.URL != remote.URL) {
		return ErrTargetBound
	}
	if req.CredType != CredConnection || cred == nil || cred.Via != connections.ViaApp {
		return ErrTargetBound
	}
	t, err := store.GetStorageTarget(ctx, m.opt.Store.Q(), targetID)
	if err != nil {
		return err
	}
	p, err := m.provider(req.Provider)
	if err != nil {
		return err
	}
	owner, _, ok := p.ParseRepoURL(remote.URL)
	if !ok || !strings.EqualFold(owner, t.Namespace) || cred.InstallationID != t.InstallationID {
		return ErrTargetBound
	}
	return nil
}

// DisconnectAssets takes the attachment repository away from the space, while
// nothing has gone to it.
func (m *Manager) DisconnectAssets(ctx context.Context, h *Handle) error {
	if m.single != nil {
		return ErrNotFound
	}
	if err := m.refuseWhileMoving(h.Info.ID); err != nil {
		return err
	}
	lk := m.remoteLock(h.Info.ID)
	lk.Lock()
	defer lk.Unlock()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), h.Info.ID, store.RoleAssets)
	if err == nil && row.URL != "" && row.TargetID != "" {
		return ErrTargetBound
	}
	// Once used, it is refused while the attachments may not leave it.
	if err == nil && row.URL != "" && row.HasAssets() {
		if err := m.checkAttachmentsOneWay(ctx, h.Info.ID); err != nil {
			return err
		}
	}
	return m.disconnectAssetsOf(ctx, h.Info.ID, h.Space)
}

// disconnectAssetsOf is DisconnectAssets for a caller that holds the space's remote lock and
// has settled whether the repository may leave its target (a move off the target
// takes it along).
func (m *Manager) disconnectAssetsOf(ctx context.Context, id string, sp *space.Space) error {
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		return ErrNoAssets
	}
	if err != nil {
		return err
	}
	if m.moveActive(ctx, row) {
		return assetsConflict("The attachments are being moved.")
	}
	if apart, err := m.keptApart(ctx, id); err != nil {
		return err
	} else if apart {
		return m.dropAssets(ctx, id) // the space has all of them where they were
	}
	if row.HasAssets() {
		return assetsConflict("Attachments have gone to the attachment repository; move them back first (POST …/remote/assets/move-back), then disconnect it.")
	}
	// Nothing has gone to it, but what it holds may be in the table from before
	// (an empty one cannot be told from a used one by the rows alone). After a
	// move back it holds what the space has too.
	r, err := m.assetsToLetGo(ctx, id, row)
	if err != nil {
		return err
	}
	if r != nil && r.Count() > 0 && !row.MovedBack() {
		return assetsConflict("The attachment repository has files; the space may refer to them.")
	}
	m.at("assets-disconnect")
	// Detached first: new uploads go into the space's own assets/. One that
	// took the repository before this still runs on it, and is waited for; if
	// it, or one that landed since the check above, left a file there, the
	// repository stays.
	sp.SetAssets(nil)
	l := m.assetOpenLock(id)
	l.Lock()
	defer l.Unlock()
	closed := m.forgetAssetRepo(id)
	var held error
	cur, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	switch {
	case err != nil:
		held = err
	case cur.HasAssets() || (closed != nil && closed.Count() > 0 && !cur.MovedBack()):
		held = assetsConflict("The attachment repository has files; the space may refer to them.")
	case !cur.MovedBack() && !cur.FoundEmpty && (m.assetsDamaged(id) || closed != nil && !closed.Known()):
		held = errAssetsUnknown()
	}
	if held != nil {
		// Put back as it was: the repository is opened again from its row.
		if r, _, rerr := m.assetRepoLocked(context.WithoutCancel(ctx), id); rerr == nil && r != nil {
			sp.SetAssets(backend{m, id, r})
		} else if rerr != nil {
			sp.SetAssets(backend{m, id, nil})
			m.log.Error("could not open the attachment repository again after a disconnect that did not go through", "space", id, "error", rerr)
		}
		return held
	}
	return m.dropAssetsLocked(ctx, id)
}

// dropAssets takes the attachment repository from a space that reads nothing of it.
func (m *Manager) dropAssets(ctx context.Context, id string) error {
	l := m.assetOpenLock(id)
	l.Lock()
	defer l.Unlock()
	m.forgetAssetRepo(id)
	return m.dropAssetsLocked(ctx, id)
}

// dropAssetsLocked removes the row and what the server has of the repository. The caller
// holds the space's open lock, and has closed the repository.
func (m *Manager) dropAssetsLocked(ctx context.Context, id string) error {
	if err := store.DeleteRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err != nil {
		return err
	}
	m.noteConnected(id, false)
	m.clearAssetsDamaged(id)
	if r := os.RemoveAll(m.assetsDir(id)); r != nil {
		m.log.Warn("could not remove the files of an attachment repository", "space", id, "error", r)
	}
	if c := m.AssetCache(); c != nil {
		c.DropSpace(id)
	}
	return nil
}

// moveRunning reports whether a move of the space's attachments, in either
// direction, is queued or running here.
func (m *Manager) moveRunning(id string) bool {
	m.AssetCache()
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	return m.as.moving[id] || m.as.backing[id]
}

// assetsGone cleans up after a space that is deleted.
func (m *Manager) assetsGone(id string) {
	if m.single != nil {
		return
	}
	l := m.assetOpenLock(id)
	l.Lock()
	m.forgetAssetRepo(id)
	os.RemoveAll(m.assetsDir(id))
	os.RemoveAll(m.assetsDir(id) + ".back")
	os.RemoveAll(m.assetsDir(id) + ".old")
	os.RemoveAll(m.assetsDir(id) + ".heal")
	os.RemoveAll(m.acrossDir(id))
	l.Unlock()
	m.as.mu.Lock()
	delete(m.as.gates, id)
	m.as.mu.Unlock()
	if c := m.AssetCache(); c != nil {
		c.DropSpace(id)
	}
}

// hostOf names the host an attachment repository's address is on (for logs).
func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Host
	}
	return ""
}

func (m *Manager) closeAssetRepos() {
	m.as.mu.Lock()
	repos := m.as.repos
	m.as.repos = map[string]*assetrepo.Repo{}
	m.as.mu.Unlock()
	for _, r := range repos {
		r.Close()
	}
}

// verifyAssets is the part of the checks before an eviction that concerns the
// attachment repository (docs/api.md "Eviction"): nothing the space holds in
// its attachments may be lost with the clone.
//
//   - A move is not under way (until it ends, the space's own assets/ is the
//     only complete copy in one place).
//   - Nothing is being pushed to the attachment repository, no upload of an
//     earlier run is left, and its remote can be reached.
func (m *Manager) verifyAssets(ctx context.Context, id string) error {
	if m.single != nil {
		return nil
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return err
	} else if sb != nil {
		// The bucket takes writes before it answers them: nothing is pending. A move
		// under way is not let go.
		if m.moveActive(ctx, bucketRow(sb)) {
			return busyf("Its attachments are being moved into the bucket.")
		}
		row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
		if err == nil && row.URL != "" && m.moveActive(ctx, row) {
			return busyf("Its attachments are being moved into the attachment repository.")
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	}
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		return nil
	}
	if err != nil {
		return err
	}
	if m.moveActive(ctx, row) {
		return busyf("Its attachments are being moved into the attachment repository.")
	}
	if on, err := m.onDisk(ctx, id); err != nil || on {
		return err // the disk has them all, whatever the repository has already
	}
	if row.State != store.RemoteOK {
		return busyf("Its attachment repository is %s, so what it holds cannot be checked against it.", row.State)
	}
	repo, _, err := m.assetRepo(ctx, id)
	if err != nil {
		return err
	}
	if repo == nil {
		return nil
	}
	reason, err := repo.CheckClean(ctx)
	if err != nil {
		return m.evictUnreachable(err)
	}
	if reason != "" {
		return busyf("%s.", reason)
	}
	return nil
}

// ConnectAssetsSync connects the attachment repository to a repository on a
// provider, made on the spot when g.Create is set (the same plan, credential
// and checks as for a space: docs/api.md "Creating a space with a
// repository"), or one that is there. A repository that was made and could
// not be connected is named in the error, and remembered for the person as an
// empty leftover.
func (m *Manager) ConnectAssetsSync(ctx context.Context, h *Handle, userID, via string, g SyncCreate) (*AssetsView, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if err := m.refuseButOwn(ctx, h.Info.ID); err != nil {
		return nil, err
	}
	if err := m.refuseHalfInBucket(ctx, h); err != nil {
		return nil, err
	}
	spaceRow, err := m.spaceRemote(ctx, h.Info.ID)
	if err != nil {
		return nil, err
	}
	if spaceRow.TargetID != "" {
		// A space made at the target gets its attachment repository there (a
		// repository that exists, with the target's installation), never one
		// the person's own token makes.
		return nil, ErrTargetBound
	}
	gh, err := m.provider(g.Provider)
	if err != nil {
		return nil, err
	}
	if err := m.hostAllowed(gh); err != nil {
		return nil, err
	}
	if !gh.ValidRepoName(g.Name) {
		return nil, invalidAt(gh.Descriptor().ID, "sync.name is 1 to 100 characters of letters, digits, '.', '_' and '-', not '.' or '..' and not ending in .git")
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), h.Info.ID) // the space the caller has open, by id
	if err != nil {
		return nil, err
	}
	if err := m.ownInstallation(h, via); err != nil {
		return nil, err
	}
	// Before a repository is made for them: the old one is looked at, so that a
	// refusal leaves none behind.
	if g.Create {
		if err := m.beforeAnotherAssets(ctx, h, g.StartAgain); err != nil {
			return nil, err
		}
	}
	if err := m.checkFileLimit(ctx, h, gh.Descriptor().ID, ""); err != nil {
		return nil, err
	}
	if via == connections.ViaUser {
		if err := m.sameTenant(ctx, g.Provider, sp.TenantID, userID); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	var cred *connections.Cred
	var repo *connections.Repo
	created := false
	if g.Create {
		plan, err := planCreate(ctx, gh, connections.ScopeOfSpace(sp.TenantID, sp.Personal), userID, g.Owner)
		if err != nil {
			return nil, err
		}
		if repo, err = gh.CreateRepo(ctx, plan, connections.NewRepoSpec{Name: g.Name, Private: g.Private, Description: g.Description}); err != nil {
			return nil, err
		}
		created = true
		if cred, err = gh.ChooseCredential(ctx, plan, repo); err != nil {
			return nil, m.markRepo(ctx, gh, userID, h.Info.Name, err, repo, created)
		}
	} else if cred, repo, err = resolveExisting(ctx, gh, connections.ScopeOfSpace(sp.TenantID, sp.Personal), userID, g.Owner, g.Name, via); err != nil {
		return nil, err
	}
	u := gh.RepoURL(repo.Owner, repo.Name)
	scheme := "https"
	if strings.HasPrefix(u, "http://") {
		scheme = "http"
	}
	remote := gitstore.Remote{URL: u, Scheme: scheme, Host: strings.ToLower(gh.Descriptor().Host)}
	v, err := m.connectAssetsWith(ctx, h, ConnectRequest{URL: u, CredType: CredConnection, Provider: g.Provider, UserID: userID, Via: cred.Via, StartAgain: g.StartAgain}, remote, cred, true)
	if err != nil {
		return nil, m.markRepo(ctx, gh, userID, h.Info.Name, err, repo, created)
	}
	return v, nil
}

// beforeAnotherAssets refuses, as startAcross would, a move away from the attachment
// repository the space has.
func (m *Manager) beforeAnotherAssets(ctx context.Context, h *Handle, startAgain bool) error {
	lk := m.remoteLock(h.Info.ID)
	if err := lk.LockContext(ctx); err != nil {
		return err
	}
	defer lk.Unlock()
	old, err := store.GetRemote(ctx, m.opt.Store.Q(), h.Info.ID, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || err == nil && (old.URL == "" || old.MovedBack() || !old.HasAssets()) {
		return nil
	}
	if err != nil {
		return err
	}
	if apart, err := m.keptApart(ctx, h.Info.ID); err != nil || apart {
		return err
	}
	l, err := m.lookAcross(ctx, h, false)
	if err != nil {
		return err
	}
	return m.refuseAcross(ctx, h, l, startAgain)
}

// markRepo names a repository that was made on the provider in the error of a
// later step, so that the same request with create false can use it, and
// remembers it for the person as an empty leftover.
func (m *Manager) markRepo(ctx context.Context, p connections.Provider, userID, spaceName string, err error, repo *connections.Repo, created bool) error {
	if !created || repo == nil {
		return err
	}
	if rerr := p.RecordLeftover(ctx, userID, repo, spaceName); rerr != nil {
		m.log.Warn("could not remember a repository left empty by a failed attachment repository", "repo", repo.FullName, "error", rerr)
	}
	var he *connections.Error
	if errors.As(err, &he) {
		c := *he
		c.Repo = repo.Ref()
		return &c
	}
	return &connections.Error{Provider: p.Descriptor().ID, Code: connections.CodePushFailed, Status: http.StatusBadGateway, Msg: err.Error(), Repo: repo.Ref(), Err: err}
}

func (m *Manager) assetsModeOf(has bool) string {
	if has {
		return "repository"
	}
	return "space"
}

// probeAssetsRepo opens a new attachment repository's meta clone in its place
// under the data directory and fetches it once: the credential works and the
// address is a repository. A failure leaves nothing behind.
func (m *Manager) probeAssetsRepo(ctx context.Context, id string, row *store.Remote) error {
	cache := m.AssetCache()
	if cache == nil {
		return errors.New("the attachment cache is not available")
	}
	os.RemoveAll(m.assetsDir(id))
	repo, err := assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: m.assetsDir(id), URL: row.URL, Branch: row.Branch, Cred: m.credential(id, row), Cache: cache,
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe, NetTimeout: m.opt.NetTimeout, FetchFresh: time.Nanosecond,
	})
	if err != nil {
		return err
	}
	defer repo.Close()
	_, _, err = m.refreshProbe(ctx, repo)
	return err
}

func (m *Manager) refreshProbe(ctx context.Context, repo *assetrepo.Repo) ([]string, []string, error) {
	// The first fetch of a repository the GitHub has just made is sometimes not
	// found for a few seconds: it is tried again as pushes are.
	var err error
	delays := append([]time.Duration{0}, m.opt.PushRetry...)
	deadline := time.Now().Add(m.opt.PushDeadline)
	for _, d := range delays {
		if d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		var a, r []string
		if a, r, err = repo.Refresh(ctx, true); err == nil {
			return a, r, nil
		}
		if !retryable(err) || time.Now().After(deadline) {
			break
		}
	}
	return nil, nil, err
}
