package spaces

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// What public pages (5.11, Core's docs/api.md, "Public pages") ask of the
// manager: to be told what a space commits, to read an attachment for a reader
// without opening the space, and to leave a space with public pages where it is.

// SetOnCommit sets what is told the paths of each commit of every space the
// manager opens (the paths are the commit's, relative to the space root). The
// callback must return quickly.
func (m *Manager) SetOnCommit(f func(spaceID string, paths []string)) {
	if f == nil {
		m.commitHook.Store(nil)
		return
	}
	m.commitHook.Store(&f)
}

// watchCommits gives a space just opened the observer of its commits.
func (m *Manager) watchCommits(id string, sp *space.Space) {
	sp.OnCommitted(func(paths []string) {
		if f := m.commitHook.Load(); f != nil {
			(*f)(id, paths)
		}
	})
}

// OpenPublicAsset opens a file of a space for a reader of its public pages
// without the space being opened (a reader must not cost a space's memory, nor
// restore one): a file of the bucket or the attachment repository is read from
// there, any other from the space's directory on the disk, by the rules of
// space.OpenFile. A space with public pages is never evicted, so its files are
// here. The caller has decided that rel is one a public page refers to.
func (m *Manager) OpenPublicAsset(ctx context.Context, id, rel string) (f *os.File, size int64, tag string, err error) {
	if m.single != nil {
		return nil, 0, "", ErrNotFound
	}
	below, isAsset := strings.CutPrefix(rel, space.AssetsDir+"/")
	var repo *backend // the attachment repository, when the space has one
	if isAsset {
		if on, err := m.onDisk(ctx, id); err != nil {
			return nil, 0, "", err
		} else if on {
			a, err := m.publicOnDisk(ctx, id, below)
			if errors.Is(err, errLeftDisk) {
				return m.OpenPublicAsset(ctx, id, rel)
			}
			var now store.Attachment
			if err == nil {
				f, now, err = m.openAttachment(ctx, *a)
			}
			if errors.Is(err, ErrNotFound) || errors.Is(err, space.ErrNotFound) {
				f, size, err := m.openOwn(id, rel)
				return f, size, "", err
			}
			if err != nil {
				return nil, 0, "", err
			}
			return f, now.Bytes, now.BlobID, nil
		}
		if sb, err := m.bucketActive(ctx, id); err != nil {
			return nil, 0, "", err
		} else if sb != nil {
			b, err := m.bucketBackendOf(ctx, id)
			if err != nil {
				return nil, 0, "", err
			}
			if _, ok := b.Lookup(below); ok {
				return openFrom(b, ctx, below)
			}
		} else if r, row, err := m.assetRepo(ctx, id); err != nil {
			return nil, 0, "", err
		} else if r != nil && !row.MovedBack() {
			if _, ok := r.Lookup(below); ok {
				return openFrom(backend{m, id, r}, ctx, below)
			}
			repo = &backend{m, id, r}
		}
	}
	f, size, err = m.openOwn(id, rel)
	if errors.Is(err, ErrNotFound) {
		if isAsset && m.cameToDiskNow(ctx, id) {
			return m.OpenPublicAsset(ctx, id, rel) // in this very moment
		}
		if repo != nil && repo.Unknown(below) {
			if r := repo.repo(); r != nil {
				m.refreshUnknown(id, r)
			}
			return nil, 0, "", errAssetsUnknown()
		}
	}
	return f, size, "", err
}

// openOwn opens a file of the space's own directory, by the rules of space.OpenFile:
// ErrNotFound when there is none. Somebody may have committed one in assets/ too, wherever
// the attachments are kept.
func (m *Manager) openOwn(id, rel string) (*os.File, int64, error) {
	root, _ := m.paths(id)
	f, st, err := space.OpenFileIn(root, rel)
	// A name longer than a file's can be is the name of no file.
	if errors.Is(err, space.ErrNotFound) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// publicOnDisk is the row of an attachment on the disk, for a reader of public pages:
// from the table when an open space has it, else asked for alone, so that a reader costs
// no table. ErrNotFound when the space has none at the path.
func (m *Manager) publicOnDisk(ctx context.Context, id, below string) (*store.Attachment, error) {
	m.bk.mu.Lock()
	t := m.bk.tables[id]
	m.bk.mu.Unlock()
	if t != nil && !t.doubted() {
		if a, ok := t.lookup(below); ok {
			return &a, nil
		}
		return nil, ErrNotFound
	}
	a, err := store.AttachmentAt(ctx, m.opt.Store.Q(), id, below)
	if errors.Is(err, store.ErrNotFound) {
		// Its files may have moved to its repository in this very moment.
		if place, err := store.SpaceAttachments(ctx, m.opt.Store.Q(), id); err == nil && place != store.AttachmentsDisk {
			m.notePlace(id, place)
			return nil, errLeftDisk
		}
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errPlaceUnknown(err)
	}
	return a, nil
}

// errLeftDisk: the space keeps its attachments elsewhere since it was asked.
var errLeftDisk = errors.New("the attachments of the space are not on the disk any more")

// PublicAssetAtHand reports whether OpenPublicAsset would read the attachment
// without fetching it. Nothing is fetched for the answer.
func (m *Manager) PublicAssetAtHand(ctx context.Context, id, rel string) bool {
	below, isAsset := strings.CutPrefix(rel, space.AssetsDir+"/")
	if m.single != nil || !isAsset {
		return true
	}
	if on, err := m.onDisk(ctx, id); err != nil {
		return false
	} else if on {
		return true
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return false
	} else if sb != nil {
		b, err := m.bucketBackendOf(ctx, id)
		if err != nil {
			return false
		}
		if info, ok := b.Lookup(below); ok {
			return m.AssetCache().Has(id, info.ID)
		}
		return true
	}
	r, row, err := m.assetRepo(ctx, id)
	if err != nil {
		return false
	}
	if r == nil || row.MovedBack() {
		return true
	}
	if _, ok := r.Lookup(below); ok {
		return r.Cached(below)
	}
	return true
}

// PublicAssetID is the content id (Git's name of the blob) and size (-1 when
// not known without fetching) of the
// attachment OpenPublicAsset would read, without fetching it: from the table of
// the bucket or the attachment repository, as last read from it, or else from
// the file in the space. false when that cannot be told: the table cannot be
// had (the clone is not open), or the file cannot be read.
func (m *Manager) PublicAssetID(ctx context.Context, id, rel string) (blob string, size int64, ok bool) {
	if m.single != nil {
		return "", 0, false
	}
	if below, isAsset := strings.CutPrefix(rel, space.AssetsDir+"/"); isAsset {
		if on, err := m.onDisk(ctx, id); err != nil {
			return "", 0, false
		} else if on {
			a, err := m.publicOnDisk(ctx, id, below)
			if errors.Is(err, errLeftDisk) {
				return m.PublicAssetID(ctx, id, rel)
			}
			if errors.Is(err, ErrNotFound) {
				blob, size, err := m.ownID(id, rel)
				return blob, size, err == nil
			}
			if err != nil {
				return "", 0, false
			}
			return a.BlobID, a.Bytes, true
		}
		var backend space.AssetBackend
		if sb, err := m.bucketActive(ctx, id); err != nil {
			return "", 0, false
		} else if sb != nil {
			b, err := m.bucketBackendOf(ctx, id)
			if err != nil {
				return "", 0, false
			}
			backend = b
		} else if r, row, err := m.assetRepo(ctx, id); err != nil {
			return "", 0, false
		} else if r != nil && !row.MovedBack() {
			if info, ok := r.Lookup(below); ok {
				return info.ID, info.Size, true
			}
		}
		if backend != nil {
			if info, ok := backend.Lookup(below); ok {
				return info.ID, info.Size, true
			}
		}
	}
	blob, size, err := m.ownID(id, rel)
	if errors.Is(err, ErrNotFound) && strings.HasPrefix(rel, space.AssetsDir+"/") && m.cameToDiskNow(ctx, id) {
		return m.PublicAssetID(ctx, id, rel)
	}
	return blob, size, err == nil
}

// ownID is the content id and the size of the file openOwn opens.
func (m *Manager) ownID(id, rel string) (blob string, size int64, err error) {
	f, size, err := m.openOwn(id, rel)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha1.New() //nolint:gosec // Git's own object names
	fmt.Fprintf(h, "blob %d\x00", size)
	if n, err := io.Copy(h, f); err != nil {
		return "", 0, err
	} else if n != size {
		return "", 0, fmt.Errorf("%s changed while it was read", rel)
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

func openFrom(b space.AssetBackend, ctx context.Context, below string) (*os.File, int64, string, error) {
	f, info, err := b.Open(ctx, below)
	if err != nil {
		return nil, 0, "", err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, "", err
	}
	return f, st.Size(), info.ID, nil
}

// hasPublicPages says whether the space has made a page public: it is then not
// evicted, so what its public pages show stays on the server.
func (m *Manager) hasPublicPages(ctx context.Context, id string) (bool, error) {
	has, err := store.HasPublicPages(ctx, m.opt.Store.Q(), id)
	if err != nil || has {
		return has, err
	}
	// Nor is one with a page that anyone opened by a link lately: strangers must not make the server restore it.
	return store.HasOpenedPages(ctx, m.opt.Store.Q(), id, m.opt.Now().AddDate(0, 0, -linkHoldDays))
}

// CloseSpace flushes and closes the space if it is open and nobody holds it
// (ErrBusy when requests still do): what the idle close does for one space.
func (m *Manager) CloseSpace(ctx context.Context, id string) error { return m.evict(ctx, id) }
