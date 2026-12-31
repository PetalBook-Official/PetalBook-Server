package spaces

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

// A place a copy of an attachment may be in that cannot be asked is not a copy that
// cannot be read. Of the first nothing is known: a move waits for it and leaves no
// file out for it. The second is one file that the place, answering, cannot give: a
// move that gave up on it may be started again without it.

// The places, as messages name them.
const (
	inBucket         = "the storage bucket"
	onAttachmentDisk = "the attachment disk"
	onOwnDisk        = "the server's own disk"
)

func placeOf(place string) string {
	if place == store.AttachmentsBucket {
		return inBucket
	}
	return onAttachmentDisk
}

// placeAway is a place that cannot be asked, or where the copy cannot be written.
// Whatever is not known to be of one file is this.
type placeAway struct {
	place string
	err   error
}

func (e *placeAway) Error() string { return e.place + " cannot be used now: " + e.err.Error() }
func (e *placeAway) Unwrap() error { return e.err }

// copyUnread is one file whose copy is there and cannot be read.
type copyUnread struct {
	rel string
	err error
}

func (e *copyUnread) Error() string {
	return "a copy of an attachment cannot be read: " + e.err.Error()
}
func (e *copyUnread) Unwrap() error { return e.err }

// manyUnread is every file a pass could not read. It is a copyUnread to what asks for
// one: the first of them.
type manyUnread []*copyUnread

func (e manyUnread) Error() string { return e[0].Error() }
func (e manyUnread) Unwrap() error { return e[0] }

// unreadableCopies is the error of a pass that could not read those.
func unreadableCopies(unread []*copyUnread) error {
	if len(unread) == 1 {
		return unread[0]
	}
	return manyUnread(unread)
}

func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// fileFault reports whether the error may be of one file alone.
func fileFault(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EIO)
}

// folderReads reports whether the folder gives its names: what fails in one that does
// is of the file.
func folderReads(dir string) bool {
	d, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer d.Close()
	_, err = d.Readdirnames(1)
	return err == nil || errors.Is(err, io.EOF)
}

// oneDiskFile reports whether what openKept said is of this file, and not of the
// attachment disk or its folder.
func (m *Manager) oneDiskFile(a store.Attachment, err error) bool {
	return fileFault(err) && !errors.Is(err, attachstore.ErrWrongStore) &&
		folderReads(filepath.Join(m.opt.DataDir, attachmentsDir, a.SpaceID))
}

// bucketAnswers reports whether the bucket takes, gives and deletes an object: an
// object it refuses then is refused alone.
func (m *Manager) bucketAnswers(ctx context.Context) bool {
	client, err := m.bucketClient(ctx)
	return err == nil && client.Check(ctx) == nil
}

// neededCopies are the contents on the lists of missing attachments: the cache keeps
// what it has of them.
func (m *Manager) neededCopies() (map[string]map[string]bool, bool) {
	out, err := store.MissingContents(context.Background(), m.opt.Store.Q())
	if err != nil {
		m.log.Warn("the lists of missing attachments could not be read for the cache", "error", err)
	}
	return out, err == nil
}
