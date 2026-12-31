package spaces

// The space's view of its attachments on the server's disk: each is a file with a name
// of its own (internal/attachstore) and a row that is there before it and goes after it
// (internal/store/attachments.go). Reading opens the file: nothing is cached or fetched.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

type diskBackend struct{ keptFiles }

var (
	_ space.AssetCleaner = diskBackend{}
	_ space.AssetLoser   = diskBackend{}
)

func (m *Manager) diskBackendOf(ctx context.Context, id string) (diskBackend, error) {
	t, err := m.keptTableOf(ctx, id)
	return diskBackend{keptFiles{m, id, t}}, err
}

// give makes the disk the place the open space keeps its attachments in.
func (b diskBackend) give(sp *space.Space) {
	b.m.tableOf(sp, b.t)
	sp.SetAssets(b)
}

// Direct: every upload goes to the disk.
func (b diskBackend) Direct() bool { return true }

// --- reading --------------------------------------------------------------------------

// Open opens the file at rel. One the space has and whose file is not there is a
// *space.UnavailableError, never space.ErrNotFound.
func (b diskBackend) Open(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
	o, ok := b.t.lookup(rel)
	if !ok {
		if err := b.fresh(ctx); err != nil {
			return nil, space.AssetInfo{}, err
		}
		if o, ok = b.t.lookup(rel); !ok {
			return b.elsewhere(ctx, rel)
		}
	}
	f, now, err := b.m.openAttachment(ctx, o)
	if now.Object != o.Object {
		b.t.doubt() // it was replaced, or removed, and the table has not heard of it
	}
	if errors.Is(err, space.ErrNotFound) {
		return b.elsewhere(ctx, rel)
	}
	if err != nil {
		return nil, space.AssetInfo{}, err
	}
	return f, space.AssetInfo{ID: now.BlobID, Size: now.Bytes}, nil
}

// elsewhere answers for a file that is not on the disk: a request that was given the disk
// before the attachments went to the space's repository finds it there.
func (b diskBackend) elsewhere(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
	r, err := b.repository(ctx)
	if err != nil {
		return nil, space.AssetInfo{}, err
	}
	if r == nil {
		return nil, space.AssetInfo{}, space.ErrNotFound
	}
	return r.Open(ctx, rel)
}

// repository is where the attachments are once they have left the disk, nil while they are
// on it.
func (b diskBackend) repository(ctx context.Context) (*backend, error) {
	if on, err := b.m.onDisk(ctx, b.id); err != nil || on {
		return nil, err
	}
	r, row, err := b.m.assetRepo(ctx, b.id)
	if err != nil || r == nil || row.MovedBack() {
		return nil, err
	}
	return &backend{b.m, b.id, r}, nil
}

// openAttachment opens the file of a row that was live. Where it is missing the row is
// asked for again first: it may have been replaced since it was read. now is the row whose
// file it is, the zero one when the space has none at the path any more.
func (m *Manager) openAttachment(ctx context.Context, a store.Attachment) (f *os.File, now store.Attachment, err error) {
	f, err = m.openKept(ctx, a)
	if !errors.Is(err, ErrAttachmentLost) {
		return f, a, err
	}
	cur, qerr := store.AttachmentAt(ctx, m.opt.Store.Q(), a.SpaceID, a.Path)
	switch {
	case errors.Is(qerr, store.ErrNotFound):
		return nil, now, space.ErrNotFound
	case qerr != nil:
		return nil, a, errPlaceUnknown(qerr)
	case cur.Object != a.Object:
		a = *cur
		f, err = m.openKept(ctx, a)
	}
	if errors.Is(err, ErrAttachmentLost) {
		m.noteLost(a, errors.Unwrap(err))
	}
	return f, a, err
}

// lostError is ErrAttachmentLost and what the disk said.
type lostError struct{ why error }

func (e *lostError) Error() string   { return ErrAttachmentLost.Error() + ": " + e.why.Error() }
func (e *lostError) Unwrap() []error { return []error{ErrAttachmentLost, e.why} }

func lost(why error) error {
	return &space.UnavailableError{Msg: "The file of this attachment is missing on the server. Uploading it again under its name puts it back.", Err: &lostError{why}}
}

// openKept opens the file of a row: ErrAttachmentLost when it is not there or has another
// size.
func (m *Manager) openKept(ctx context.Context, a store.Attachment) (*os.File, error) {
	st, err := m.attachStore(ctx)
	if err != nil {
		return nil, err
	}
	f, fi, err := st.Open(a.SpaceID, a.Object)
	switch {
	case errors.Is(err, attachstore.ErrWrongStore):
		return nil, diskUnavailable(err)
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, attachstore.ErrNotRegular):
		return nil, lost(err)
	case err != nil:
		return nil, diskUnavailable(err)
	case fi.Size() != a.Bytes:
		f.Close()
		return nil, lost(fmt.Errorf("it has %d bytes, not %d", fi.Size(), a.Bytes))
	}
	return f, nil
}

// checkKept is nil when the file of a row is there with its size and contents:
// ErrAttachmentLost when it is not.
func (m *Manager) checkKept(ctx context.Context, a store.Attachment) error {
	f, err := m.openKept(ctx, a)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(io.Discard, newBlobChecker(f, a.Bytes, a.BlobID)); errors.Is(err, errBlobMismatch) {
		return lost(err)
	} else if err != nil {
		return diskUnavailable(err)
	}
	return nil
}

// Lost reports whether an upload of the file is to be handed to Put though the table
// has it: its file is not there or is another, or nothing can be said. Put says what is
// wrong then.
func (b diskBackend) Lost(rel string) bool {
	if b.t.doubted() {
		return true
	}
	o, ok := b.t.lookup(rel)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(b.m.closedCtx(), 10*time.Second)
	defer cancel()
	return b.m.checkKept(ctx, o) != nil
}

// --- writing --------------------------------------------------------------------------

// Put writes the files, each under a new name: first their rows, then the files, flushed,
// then all of the rows become the space's attachments in one step. space.ErrExists when a
// path has other contents already; ErrAttachmentsFull when the disk has no room. A file
// that is there already is not written again, and one that is missing is replaced. The
// same contents at another path of the space, removed ones too, are shared (a hard link):
// they take room once. What a failure leaves is deleted by the sweeper. While the space is
// leaving the disk it waits a while, and then goes where the attachments are.
func (b diskBackend) Put(ctx context.Context, files []space.AssetFile, author, committer gitstore.Identity) error {
	return b.putAnd(ctx, files, author, committer, nil)
}

// putAnd is Put with removed files of the disk put back in the same change.
func (b diskBackend) putAnd(ctx context.Context, files []space.AssetFile, author, committer gitstore.Identity, back []store.AttachmentUndo) error {
	moved := func(r space.AssetBackend) error {
		if len(back) > 0 {
			return &space.UnavailableError{Msg: "The attachments of this space were moved meanwhile; try again."}
		}
		return r.Put(ctx, files, author, committer)
	}
	if !b.t.begin() {
		b.t.waitOpen(ctx, switchWait)
		if r, err := b.repository(ctx); err != nil {
			return err
		} else if r != nil {
			return moved(r)
		}
		if !b.t.begin() {
			return &space.UnavailableError{Msg: "The attachments of this space are being moved; try again in a moment."}
		}
	}
	defer b.t.end()
	// The space may have left the disk since this was handed out. Now it does not until the end.
	if r, err := b.repository(ctx); err != nil {
		return err
	} else if r != nil {
		return moved(r)
	}
	return b.put(ctx, files, back)
}

// switchWait is how long an upload waits for the end of a move's switch.
const switchWait = 30 * time.Second

func (b diskBackend) put(ctx context.Context, files []space.AssetFile, back []store.AttachmentUndo) (err error) {
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	if err := b.fresh(ctx); err != nil {
		return err
	}
	first, err := b.m.admitAttachments(ctx, b.id)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			b.m.gotAttachment(ctx, b.id, first)
		}
	}()
	st, err := b.m.makeAttachStore(ctx)
	if err != nil {
		return err
	}
	now := b.m.opt.Now()
	var rows []store.Attachment
	var from []attachstore.File
	var bytes, added int64 // what is written, and what the space comes to hold more
	ids := map[string]string{}
	instead := map[string]string{}
	for _, f := range files {
		id, size := f.ID, f.Size
		if f.Path == "" {
			id, size = gitstore.BlobID(f.Data), int64(len(f.Data))
		}
		if had, ok := ids[f.Rel]; ok {
			if had != id {
				return space.ErrExists
			}
			continue
		}
		ids[f.Rel] = id
		if cur, there := b.t.lookup(f.Rel); there {
			if cur.BlobID != id {
				return space.ErrExists
			}
			err := b.m.checkKept(ctx, cur)
			if err == nil {
				continue // the same contents are there already
			}
			if !errors.Is(err, ErrAttachmentLost) {
				return err
			}
			b.m.noteLost(cur, errors.Unwrap(err))
			instead[f.Rel] = cur.Object
		}
		if _, replaces := instead[f.Rel]; !replaces {
			added += size
		}
		row := store.Attachment{Object: attachstore.NewObjectID(), SpaceID: b.id, Path: f.Rel, Bytes: size, BlobID: id, SHA256: f.SHA256, Created: now}
		file := attachstore.File{Object: row.Object, Path: f.Path, Size: size, Data: f.Data}
		if f.Path == "" {
			sum := sha256.Sum256(f.Data)
			row.SHA256 = hex.EncodeToString(sum[:])
		} else {
			file.Hash = f.SHA256 == ""
		}
		file.SHA256 = row.SHA256
		rows, from = append(rows, row), append(from, file)
	}
	if len(rows) == 0 {
		if len(back) == 0 {
			return nil
		}
		return b.restore(ctx, store.AttachmentsDisk, back)
	}
	same, err := b.sameAs(ctx, rows, instead)
	if err != nil {
		return err
	}
	for i := range from {
		if from[i].Same = same[from[i].Object]; from[i].Same == "" && from[i].Path == "" {
			bytes += rows[i].Bytes
		}
	}
	if err := st.Check(); err != nil {
		return diskUnavailable(err)
	}
	if !b.m.attachmentsRoom(bytes) {
		return ErrAttachmentsFull
	}
	// Before a row or a byte: the limits, together with the other uploads under way.
	over, err := b.m.admitUpload(ctx, b.id, added)
	if err != nil {
		return err
	}
	defer over()

	unused := make(map[string]bool, len(rows)) // what does not become an attachment
	for _, r := range rows {
		unused[r.Object] = true
	}
	done := b.m.bk.work(rows)
	defer func() {
		// From here on the sweeper may take them, so not before the files are done with.
		done()
		b.giveUp(ctx, unused)
	}()
	if err := store.WriteAttachments(ctx, b.m.opt.Store.Q(), b.id, store.AttachmentsDisk, rows, now); err != nil {
		return putFailed(err)
	}
	b.m.at("disk-rows")
	made, err := st.Put(ctx, b.id, from)
	if errors.Is(err, attachstore.ErrFull) {
		return fmt.Errorf("%w: %w", ErrAttachmentsFull, err)
	} else if err != nil {
		if ctx.Err() != nil {
			return err
		}
		b.m.log.Error("attachments could not be written to the server's disk", "space", b.id, "files", len(rows), "error", err)
		return diskUnavailable(err)
	}
	for i := range rows {
		if !from[i].Hash {
			continue
		}
		if made[i].BlobID != rows[i].BlobID || made[i].Size != rows[i].Bytes {
			return fmt.Errorf("the upload of %s is not the file it was said to be", rows[i].Path)
		}
		rows[i].SHA256 = made[i].SHA256
	}
	b.m.at("disk-files")
	var live, returned []store.Attachment
	var refused error // of what is put back
	if err := b.changing(ctx, func() error {
		err := b.m.opt.Store.Tx(ctx, func(q store.Q) (err error) {
			if live, err = store.FinishAttachments(ctx, q, b.id, store.AttachmentsDisk, rows, instead, now); err != nil || len(back) == 0 {
				return err
			}
			returned, refused = store.RestoreAttachments(ctx, q, b.id, store.AttachmentsDisk, back)
			return refused
		})
		if err == nil {
			b.m.at("disk-live")
		}
		return err
	}, func() { b.t.set(append(slices.Clone(live), returned...)) }); err != nil {
		if refused != nil {
			return restoreFailed(err)
		}
		return putFailed(err)
	}
	for _, r := range live {
		delete(unused, r.Object)
	}
	if len(instead) > 0 {
		b.m.kickSweeper() // the rows of the missing files
	}
	return nil
}

// giveUp has files of an upload that did not become attachments deleted: now, not after
// their day. Those that did become ones, though nobody heard of it, stay.
func (b diskBackend) giveUp(ctx context.Context, unused map[string]bool) {
	if len(unused) == 0 {
		return
	}
	objects := make([]string, 0, len(unused))
	for o := range unused {
		objects = append(objects, o)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := store.AttachmentsUnwritten(ctx, b.m.opt.Store.Q(), objects, b.m.opt.Now()); err != nil {
		b.m.log.Warn("the files of an upload that failed are deleted when their day is over", "space", b.id, "files", len(objects), "error", err)
		return
	}
	b.m.kickSweeper()
}

// Restore puts removed files back, all or none, when their files are there: they are
// looked at first. A file removed while the space was in the bucket is read from there,
// written to the disk and checked, and only then is it an attachment again.
func (b diskBackend) Restore(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	// What was removed in the repository the attachments came back from has a commit. It
	// goes first: the network can stop it, and what is on the disk stays there.
	files, own, err := b.whichRemovals(ctx, files)
	if err != nil {
		return "", err
	}
	var away []space.AssetFile // what is elsewhere, fetched
	if len(own) > 0 {
		got, done, err := b.fetchRemoved(ctx, own)
		if err != nil {
			return "", err
		}
		defer done()
		away = got
	}
	rs, err := store.FindRemoved(ctx, b.m.opt.Store.Q(), b.id, undoOf(files))
	if err != nil {
		return "", restoreFailed(err)
	}
	if err := b.fresh(ctx); err != nil {
		return "", err
	}
	var here []store.AttachmentUndo
	var added int64
	var left []string // the objects of what is in another place
	scratch := ""
	defer func() {
		if scratch != "" {
			os.RemoveAll(scratch)
			os.Remove(filepath.Dir(scratch)) // when nothing else is in it
		}
	}()
	for i, r := range rs {
		if r.Place == store.AttachmentsDisk {
			f, err := b.m.openKept(ctx, r.Attachment)
			if errors.Is(err, ErrAttachmentLost) {
				b.m.noteLost(r.Attachment, errors.Unwrap(err))
				return "", &space.UnavailableError{Msg: "The file of a removed attachment is missing on the server; it cannot be put back.", Err: err}
			} else if err != nil {
				return "", err
			}
			f.Close()
			here = append(here, store.AttachmentUndo{Path: r.Path, Removal: files[i].Removal, Object: r.Object})
			added += r.Bytes
			continue
		}
		if _, there := b.t.lookup(r.Path); there {
			return "", space.ErrExists
		}
		if scratch == "" {
			// Where a move back keeps what it fetched, and gone with it.
			dir := b.m.assetsDir(b.id) + ".back"
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return "", diskUnavailable(err)
			}
			if scratch, err = os.MkdirTemp(dir, "undo-"); err != nil {
				return "", diskUnavailable(err)
			}
		}
		path, err := b.m.keptPath(ctx, r.Place, r.Attachment, scratch)
		if errors.Is(err, ErrAttachmentLost) {
			return "", &space.UnavailableError{Msg: "The file of a removed attachment is missing or damaged in the bucket; it cannot be put back.", Err: err}
		} else if err != nil {
			return "", &space.UnavailableError{Msg: "The file of a removed attachment cannot be read now; try again.", Err: err}
		}
		away = append(away, space.AssetFile{Rel: r.Path, Path: path, ID: r.BlobID, Size: r.Bytes})
		left = append(left, r.Object)
	}
	// Those on the disk count again from here: as an upload, with the others under way.
	// They are admitted before anything is written.
	over, err := b.m.admitUpload(ctx, b.id, added)
	if err != nil {
		return "", err
	}
	defer over()
	if len(away) > 0 {
		// As an upload, which writes and checks them; their old objects then go. Those
		// on the disk come back in the same change.
		if err := b.putAnd(ctx, away, author, committer, here); err != nil {
			return "", err
		}
		if err := store.GiveUpRemoved(context.WithoutCancel(ctx), b.m.opt.Store.Q(), left, b.m.opt.Now()); err != nil {
			b.m.log.Warn("the old files of attachments that were put back are deleted when their days are over", "space", b.id, "files", len(left), "error", err)
		}
		b.m.kickSweeper()
		return "", nil
	}
	if len(here) == 0 {
		return "", nil
	}
	return "", b.restore(ctx, store.AttachmentsDisk, here)
}
