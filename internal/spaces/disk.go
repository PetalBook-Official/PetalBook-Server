package spaces

// The folder of attachments on the server's own disk, DATA/attachments (Core's
// docs/api.md, "Attachments on the server's disk"): which one it is, and what is done
// with the spaces that keep their attachments there. The space's side of it is
// disk_backend.go, the files themselves internal/attachstore, and deleting them the
// sweeper's (sweep.go).
//
// The folder belongs to one database: both have its id. Where they differ, or the folder
// is not there (a disk that is not mounted), nothing is read, written or deleted, and the
// answer is 503.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

// ErrAttachmentLost: the space has the attachment and its file is not on the disk, or
// is not whole. It is the Err of a *space.UnavailableError (503): the same contents
// uploaded again put it back.
var ErrAttachmentLost = errors.New("the file of the attachment is missing")

// ErrAttachmentsFull: the disk has no room for more attachments and the server's reserve
// (507 insufficient_storage).
var ErrAttachmentsFull = errors.New("the server has no room for attachments now")

// attachmentsDir is the folder in the data directory.
const attachmentsDir = "attachments"

// diskState is what the manager keeps for the attachments on the disk.
type diskState struct {
	making sync.Mutex // one folder is made at a time

	mu   sync.Mutex
	st   *attachstore.Store
	lost lostFiles
}

// maxLost is how many of the files found missing are named.
const maxLost = 100

// LostAttachment is an attachment whose file was asked for and not found.
type LostAttachment struct{ SpaceID, Path string }

type lostFiles struct {
	seen  map[string]bool // by object
	first []LostAttachment
}

// LostAttachments are the attachments on the disk that were asked for since the server
// started and whose file was not found: how many, and the first of them.
func (m *Manager) LostAttachments() (n int, first []LostAttachment) {
	m.dk.mu.Lock()
	defer m.dk.mu.Unlock()
	return len(m.dk.lost.seen), slices.Clone(m.dk.lost.first)
}

func (m *Manager) noteLost(a store.Attachment, why error) {
	m.dk.mu.Lock()
	l := &m.dk.lost
	known := l.seen[a.Object]
	if !known {
		if l.seen == nil {
			l.seen = map[string]bool{}
		}
		l.seen[a.Object] = true
		if len(l.first) < maxLost {
			l.first = append(l.first, LostAttachment{a.SpaceID, a.Path})
		}
	}
	m.dk.mu.Unlock()
	if !known {
		m.log.Error("the file of an attachment is missing on the server's disk", "space", a.SpaceID, "path", a.Path, "object", a.Object, "error", why)
	}
}

// errNoFolder: the database has no folder of attachments yet.
var errNoFolder = errors.New("the database has no folder of attachments")

// diskUnavailable is how a failure of the folder reaches a space (503).
func diskUnavailable(err error) error {
	return &space.UnavailableError{Msg: "The attachments of this space cannot be read or written at the moment. " + diskReason(err), Err: err}
}

// diskReason says what is wrong in words that name no path of the server.
func diskReason(err error) string {
	switch {
	case errors.Is(err, attachstore.ErrWrongStore), errors.Is(err, errNoFolder):
		return "Their folder on the server is not there, or belongs to another database."
	case errors.Is(err, attachstore.ErrFull):
		return "The server's disk is full."
	case errors.Is(err, attachstore.ErrFlush):
		return "The server's disk did not take the file."
	}
	return "The server's disk did not answer."
}

// attachStore is the folder of the attachments, which has to be there and the
// database's.
func (m *Manager) attachStore(ctx context.Context) (*attachstore.Store, error) {
	m.dk.mu.Lock()
	st := m.dk.st
	m.dk.mu.Unlock()
	if st != nil {
		return st, nil // each call looks at the id itself
	}
	id, err := store.AttachmentStoreID(ctx, m.opt.Store.Q())
	if errors.Is(err, store.ErrNotFound) {
		return nil, diskUnavailable(errNoFolder)
	}
	if err != nil {
		return nil, errPlaceUnknown(err)
	}
	st, err = attachstore.Open(filepath.Join(m.opt.DataDir, attachmentsDir), attachstore.Options{StoreID: id, Room: m.attachmentsRoom})
	if err != nil {
		return nil, diskUnavailable(err)
	}
	m.dk.mu.Lock()
	defer m.dk.mu.Unlock()
	if m.dk.st == nil {
		m.dk.st = st
	}
	return m.dk.st, nil
}

// makeAttachStore is attachStore for the first attachment of a database: it makes the
// folder when the database says that there is none.
func (m *Manager) makeAttachStore(ctx context.Context) (*attachstore.Store, error) {
	st, err := m.attachStore(ctx)
	if !errors.Is(err, errNoFolder) {
		return st, err
	}
	m.dk.making.Lock()
	defer m.dk.making.Unlock()
	if st, err = m.attachStore(ctx); !errors.Is(err, errNoFolder) {
		return st, err
	}
	q := m.opt.Store.Q()
	if there, err := store.AnyOnDisk(ctx, q); err != nil {
		return nil, errPlaceUnknown(err)
	} else if there {
		// The record of the folder was lost: a new one would hide the old one's files.
		return nil, diskUnavailable(errNoFolder)
	}
	made, err := attachstore.Open(filepath.Join(m.opt.DataDir, attachmentsDir), attachstore.Options{New: true})
	if err != nil {
		if errors.Is(err, attachstore.ErrFull) {
			return nil, ErrAttachmentsFull
		}
		return nil, diskUnavailable(err)
	}
	m.at("disk-folder")
	if _, err := store.SetAttachmentStoreID(ctx, q, made.ID()); err != nil {
		return nil, errPlaceUnknown(err)
	}
	return m.attachStore(ctx)
}

// attachmentsRoom says whether the disk has room for more bytes and still keeps the
// reserve: deleting needs some, in the database.
func (m *Manager) attachmentsRoom(more int64) bool {
	_, free, ok := m.diskUsage()
	return !ok || int64(free)-more >= m.ReserveBytes()
}

// onDisk reports whether the space keeps its attachments on the server's disk.
func (m *Manager) onDisk(ctx context.Context, id string) (bool, error) {
	place, err := m.placeOf(ctx, id)
	return place == store.AttachmentsDisk, err
}

// keptApart reports whether the attachments of the space are kept outside its own files
// and repository: on the server's disk or in the bucket.
func (m *Manager) keptApart(ctx context.Context, id string) (bool, error) {
	place, err := m.placeOf(ctx, id)
	return err == nil && place != store.AttachmentsGit, err
}

// refuseOnDisk refuses what would move the attachments of a space that are on the
// server's disk, or make them another place.
func (m *Manager) refuseOnDisk(ctx context.Context, id string) error {
	if on, err := m.onDisk(ctx, id); err != nil {
		return err
	} else if on {
		return assetsConflict("The attachments of this space are kept on the server's disk, and stay there.")
	}
	return nil
}

// newPlace is where a space made on the server without a remote keeps its attachments: on
// the server's disk. One that was made before that keeps those it has, and what is added to
// it, in its own files until they move to a repository.
func (m *Manager) newPlace() string {
	if m.opt.ownFiles {
		return store.AttachmentsGit
	}
	return store.AttachmentsDisk
}

// purgeAttachments is what the purge of a space does for its attachments in the bucket
// and on the disk: their rows say that they are to be deleted, and the sweeper does it. It
// asks nothing of the places: the rows say what is there.
func (m *Manager) purgeAttachments(ctx context.Context, id string) error {
	if m.single != nil {
		return nil
	}
	n, err := store.PurgeAttachments(ctx, m.opt.Store.Q(), id, m.opt.Now())
	if err != nil {
		return err
	}
	m.at("purged")
	m.forgetPlace(id)
	// The cache kept the copies of missing files past the space; those given up with
	// rows that waited for them are due again.
	if c := m.AssetCache(); c != nil {
		c.DropSpace(id)
	}
	m.kickSweeper()
	if n > 0 {
		return nil
	}
	// Nothing is left for the sweeper, which removes the folder with the last file.
	if _, err := os.Lstat(filepath.Join(m.opt.DataDir, attachmentsDir, id)); err == nil {
		if st, err := m.attachStore(ctx); err == nil {
			m.removeFolders(ctx, st, []string{id})
		}
	}
	return nil
}
