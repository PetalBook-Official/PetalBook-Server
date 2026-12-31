package spaces

// The space's view of its attachments in the bucket: reading through the shared
// attachment cache, writing by streamed PUTs, and the cleanup. The table of what it has
// there is kept.go.

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sort"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

type bucketFlight struct {
	done chan struct{}
	err  error
}

// bucketBackend is the space's view of its attachments in the bucket.
type bucketBackend struct{ keptFiles }

var (
	_ space.AssetCleaner = bucketBackend{}
	_ space.AssetLoser   = bucketBackend{}
)

// give makes the bucket the place the open space keeps its attachments in.
func (b bucketBackend) give(sp *space.Space) {
	b.t.open()
	b.m.tableOf(sp, b.t)
	sp.SetAssets(b)
}

func (m *Manager) bucketBackendOf(ctx context.Context, id string) (bucketBackend, error) {
	t, err := m.keptTableOf(ctx, id)
	return bucketBackend{keptFiles{m, id, t}}, err
}

// Lost says that an upload of a file the table has is to be handed to Put: while the
// table may not be what the database has, and when its object is not there or is not what
// was written.
func (b bucketBackend) Lost(rel string) bool {
	if b.t.doubted() {
		return true
	}
	o, ok := b.t.lookup(rel)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(b.m.closedCtx(), time.Minute)
	defer cancel()
	return b.m.objectDamaged(ctx, o)
}

// objectDamaged reads the object of a and reports whether it is known not to be what was
// written. A bucket that cannot be asked says nothing against it.
func (m *Manager) objectDamaged(ctx context.Context, a store.Attachment) bool {
	client, err := m.bucketClient(ctx)
	if err != nil {
		return false
	}
	body, err := client.Get(ctx, client.Key(a.SpaceID, a.Object), a.Bytes)
	if err == nil {
		defer body.Close()
		_, err = io.Copy(io.Discard, newBlobChecker(body, a.Bytes, a.BlobID))
	}
	if errors.Is(err, errBlobMismatch) {
		return true
	}
	var be *assetbucket.Error
	return errors.As(err, &be) && (be.Kind == assetbucket.KindNotFound || be.Kind == assetbucket.KindChecksum)
}

// Direct: uploads go to the bucket, except while the attachments of the space
// are being copied into it (they go into assets/ of the space then, and the
// switch takes them over).
func (b bucketBackend) Direct() bool {
	b.m.as.mu.Lock()
	defer b.m.as.mu.Unlock()
	return !b.m.as.moving[b.id] || b.m.as.landing[b.id]
}

// idle reports that no move of the space's attachments is queued or running:
// then the table is the whole of them.
func (b bucketBackend) idle() bool {
	b.m.as.mu.Lock()
	defer b.m.as.mu.Unlock()
	return !b.m.as.moving[b.id] && !b.m.as.backing[b.id]
}

func (b bucketBackend) copying() error {
	if b.idle() {
		return nil
	}
	return &space.UnavailableError{Msg: "The attachments of this space are being moved between the space and the bucket; try again when that is done."}
}

// unavailable is how a failure of the bucket reaches the space: the attachment
// is not available now (503 unavailable), whatever the bucket said.
func (b bucketBackend) unavailable(err error, what string) error {
	b.m.noteBucketState(false, err)
	msg := "The attachment bucket could not " + what + ": " + reasonOf(err)
	return &space.UnavailableError{Msg: msg, Err: err}
}

// repository is where the attachments are once they have left the bucket for an
// attachment repository, nil while they have not.
func (b bucketBackend) repository(ctx context.Context) (*backend, error) {
	if place, err := b.m.placeOf(ctx, b.id); err != nil || place != store.AttachmentsGit {
		return nil, err
	}
	r, row, err := b.m.assetRepo(ctx, b.id)
	if err != nil || r == nil || row.MovedBack() {
		return nil, err
	}
	return &backend{b.m, b.id, r}, nil
}

// hold keeps the space in the bucket for one change, which done ends. While a move into
// the attachment repository switches, the change waits; once the space has left, repo is
// where it is to be made.
func (b bucketBackend) hold(ctx context.Context) (done func(), repo *backend, err error) {
	if !b.t.begin() {
		row, err := store.GetRemote(ctx, b.m.opt.Store.Q(), b.id, store.RoleAssets)
		if err == nil && row.URL != "" && !row.MovedBack() {
			b.t.waitOpen(ctx, switchWait)
		}
		if repo, err = b.repository(ctx); err != nil || repo != nil {
			return nil, repo, err
		}
		if !b.t.begin() {
			return nil, nil, &space.UnavailableError{Msg: "The attachments of this space are being moved; try again in a moment."}
		}
	}
	// The space may have left the bucket since this was handed out. Now it does not until
	// the end.
	if repo, err = b.repository(ctx); err != nil || repo != nil {
		b.t.end()
		return nil, repo, err
	}
	return b.t.end, nil, nil
}

// --- reading --------------------------------------------------------------------------

// bucketFetchSlots is how many reads from the bucket run at once on the server.
var bucketFetchSlots = make(chan struct{}, 8)

// Open opens the cached contents of the file at rel, fetching them from the
// bucket first when they are not in the cache. A path the table does not have is
// space.ErrNotFound without asking the bucket. When the bucket does not answer
// the answer is a *space.UnavailableError (503 unavailable): the pages of the
// space are not touched.
func (b bucketBackend) Open(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
	if r, err := b.repository(ctx); err != nil {
		return nil, space.AssetInfo{}, err
	} else if r != nil {
		return r.Open(ctx, rel)
	}
	o, ok := b.t.lookup(rel)
	if !ok {
		if err := b.fresh(ctx); err != nil {
			return nil, space.AssetInfo{}, err
		}
		if o, ok = b.t.lookup(rel); !ok {
			return nil, space.AssetInfo{}, space.ErrNotFound
		}
	}
	info := space.AssetInfo{ID: o.BlobID, Size: o.Bytes}
	if f := b.m.ownCopy(b.id, rel, info); f != nil {
		return f, info, nil
	}
	cache := b.m.AssetCache()
	if cache == nil {
		return nil, info, &space.UnavailableError{Msg: "The attachment cache is not available."}
	}
	if f, fi, err := cache.Open(b.id, o.BlobID); err == nil {
		info.Size = fi.Size()
		return f, info, nil
	}
	if err := b.ensure(ctx, o); err != nil {
		return nil, info, err
	}
	f, fi, err := cache.Open(b.id, o.BlobID)
	if err != nil {
		return nil, info, &space.UnavailableError{Msg: "The attachment could not be kept in the cache.", Err: err}
	}
	info.Size = fi.Size()
	return f, info, nil
}

// ensure fetches the contents and waits for them, up to space.FetchWait; later
// readers of the same file share the fetch.
func (b bucketBackend) ensure(ctx context.Context, o store.Attachment) error {
	t := b.t
	t.mu.Lock()
	f := t.flights[o.BlobID]
	if f == nil {
		f = &bucketFlight{done: make(chan struct{})}
		t.flights[o.BlobID] = f
		started := b.m.goBg(func() {
			f.err = b.fetch(o)
			t.mu.Lock()
			delete(t.flights, o.BlobID)
			t.mu.Unlock()
			close(f.done)
		})
		if !started {
			delete(t.flights, o.BlobID)
			t.mu.Unlock()
			return &space.UnavailableError{Msg: "The server is stopping."}
		}
	}
	t.mu.Unlock()
	wait, waited := assetrepo.FetchWait(ctx, space.FetchWait)
	defer waited()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-f.done:
		return f.err
	case <-timer.C:
		return &space.UnavailableError{Msg: "The attachment is being fetched from the bucket; try again in a moment."}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// fetch copies the object into the cache, checking its size and its content id
// as it streams (nothing is held whole in memory), so that what the cache keeps
// under an id is that content.
func (b bucketBackend) fetch(o store.Attachment) error {
	ctx, cancel := context.WithTimeout(b.m.closedCtx(), 30*time.Minute)
	defer cancel()
	select {
	case bucketFetchSlots <- struct{}{}:
		defer func() { <-bucketFetchSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	client, err := b.m.bucketClient(ctx)
	if err != nil {
		return &space.UnavailableError{Msg: "The attachment bucket is not set up.", Err: err}
	}
	body, err := client.GetRange(ctx, client.Key(b.id, o.Object), o.Bytes, 0, -1, 0)
	if err != nil {
		if assetbucket.KindOf(err) == assetbucket.KindNotFound {
			b.m.log.Error("an attachment the table has is not in the bucket", "space", b.id, "path", o.Path)
		}
		return b.unavailable(err, "give the attachment")
	}
	defer body.Close()
	cache := b.m.AssetCache()
	if _, err := cache.Put(b.id, o.BlobID, newBlobChecker(body, o.Bytes, o.BlobID)); err != nil {
		if errors.Is(err, assetcache.ErrNoRoom) {
			return assetrepo.NoRoom(err)
		}
		var ae *assetbucket.Error
		if errors.As(err, &ae) || errors.Is(err, errBlobMismatch) {
			return &space.UnavailableError{Msg: "The bucket's object is not what was written (" + err.Error() + ").", Err: err}
		}
		return b.unavailable(err, "give the attachment")
	}
	b.m.noteBucketState(true, nil)
	return nil
}

var errBlobMismatch = errors.New("its contents do not match what was written")

// blobChecker passes a body through and fails at its end unless it was size
// bytes with the content id id (Git's: the hash of "blob <size>\0" and the bytes).
type blobChecker struct {
	r    io.Reader
	h    hash.Hash
	left int64
	id   string
}

func newBlobChecker(r io.Reader, size int64, id string) *blobChecker {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", size)
	return &blobChecker{r: r, h: h, left: size, id: id}
}

func (c *blobChecker) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if int64(n) > c.left {
		return 0, errBlobMismatch
	}
	c.left -= int64(n)
	c.h.Write(p[:n])
	if err == io.EOF {
		if c.left != 0 || hex.EncodeToString(c.h.Sum(nil)) != c.id {
			return n, errBlobMismatch
		}
	}
	return n, err
}

// --- writing --------------------------------------------------------------------------

// uploadTimeout bounds the writes of one Put.
const uploadTimeout = 30 * time.Minute

// Put writes the files to the bucket, each one object with a new id: first their
// rows, then the objects, then all of the rows become the space's attachments in one
// step. *space.UnavailableError when the bucket cannot be reached; space.ErrExists
// when a path has other contents already. A failure leaves nothing a space sees: what
// was begun is found by its rows and deleted when their day is over (not before: the
// bucket may still finish a write nobody waits for).
func (b bucketBackend) Put(ctx context.Context, files []space.AssetFile, author, committer gitstore.Identity) error {
	done, repo, err := b.hold(ctx)
	if err != nil {
		return err
	} else if repo != nil {
		return repo.Put(ctx, files, author, committer)
	}
	defer done()
	client, err := b.m.bucketClient(ctx)
	if err != nil {
		return &space.UnavailableError{Msg: "The attachment bucket is not set up.", Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	if err := b.fresh(ctx); err != nil {
		return err
	}
	now := b.m.opt.Now()
	var rows []store.Attachment
	var from []space.AssetFile
	ids, instead := map[string]string{}, map[string]string{}
	for _, f := range files {
		id, size := f.ID, f.Size
		if f.Path == "" {
			id, size = gitstore.BlobID(f.Data), int64(len(f.Data))
		}
		had, ok := ids[f.Rel]
		if ok {
			if had != id {
				return space.ErrExists
			}
			continue
		}
		if cur, there := b.t.lookup(f.Rel); there {
			if cur.BlobID != id {
				return space.ErrExists
			}
			if !b.m.objectDamaged(ctx, cur) {
				continue // the same contents are there already
			}
			instead[f.Rel] = cur.Object
		}
		ids[f.Rel] = id
		rows = append(rows, store.Attachment{Object: attachstore.NewObjectID(), SpaceID: b.id, Path: f.Rel, Bytes: size, BlobID: id, Created: now})
		from = append(from, f)
	}
	if len(rows) == 0 {
		return nil
	}
	first, err := b.m.admitAttachments(ctx, b.id)
	if err != nil {
		return err
	}
	defer b.m.bk.work(rows)()
	if err := store.WriteAttachments(ctx, b.m.opt.Store.Q(), b.id, store.AttachmentsBucket, rows, now); err != nil {
		return putFailed(err)
	}
	for i := range rows {
		if rows[i].SHA256, err = b.write(ctx, client, from[i], rows[i]); err != nil {
			return err
		}
	}
	var live []store.Attachment
	if err := b.changing(ctx, func() (err error) {
		live, err = store.FinishAttachments(ctx, b.m.opt.Store.Q(), b.id, store.AttachmentsBucket, rows, instead, now)
		return err
	}, func() { b.t.set(live) }); err != nil {
		return putFailed(err)
	}
	b.m.noteBucketState(true, nil)
	b.m.gotAttachment(ctx, b.id, first)
	return nil
}

// write sends one file and returns its SHA-256.
func (b bucketBackend) write(ctx context.Context, client *assetbucket.Client, f space.AssetFile, row store.Attachment) (string, error) {
	var src assetbucket.Source
	if f.Path == "" {
		src = assetbucket.MemorySource(f.Data)
	} else {
		file, err := os.Open(f.Path)
		if err != nil {
			return "", err
		}
		defer file.Close()
		if src, err = assetbucket.FileSource(file, row.Bytes); err != nil {
			return "", err
		}
	}
	if err := client.Put(ctx, client.Key(b.id, row.Object), src); err != nil {
		return "", b.unavailable(err, "take the attachment")
	}
	return hex.EncodeToString(src.SHA256[:]), nil
}

// --- cleanup --------------------------------------------------------------------------

// Files lists the files the table has. While the attachments of the space are
// being moved nothing is listed: neither place is the whole.
func (b bucketBackend) Files() []space.AssetListing {
	if !b.idle() {
		return nil
	}
	return b.keptFiles.Files()
}

// Remove is keptFiles.Remove, but not while the attachments are being moved.
func (b bucketBackend) Remove(ctx context.Context, rels []string, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	done, repo, err := b.hold(ctx)
	if err != nil {
		return "", err
	} else if repo != nil {
		return repo.Remove(ctx, rels, message, author, committer)
	}
	defer done()
	return b.keptFiles.Remove(ctx, rels, message, author, committer)
}

// Restore puts removed files back: the objects are still in the bucket (they are not
// looked at: that would be a request for each).
func (b bucketBackend) Restore(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	done, repo, err := b.hold(ctx)
	if err != nil {
		return "", err
	} else if repo != nil {
		return repo.Restore(ctx, files, message, author, committer)
	}
	defer done()
	return "", b.restore(ctx, store.AttachmentsBucket, undoOf(files))
}

// zipBucketAssets adds the files the space has in the bucket to an export,
// fetching each that is not on the server. What cannot be had is listed, and the
// export goes on with a note in the zip.
func (m *Manager) zipBucketAssets(ctx context.Context, zw *zip.Writer, retry *space.Retry, spaceID, folder string, out withheld, written map[string]bool) (notIncluded []export.Lack) {
	bk, err := m.bucketBackendOf(ctx, spaceID)
	if err != nil {
		m.log.Warn("an export could not list the attachments in the bucket", "space", spaceID, "error", err)
		return []export.Lack{{Code: export.LackBucketList}}
	}
	if err := bk.fresh(ctx); err != nil {
		m.log.Warn("an export could not list the attachments in the bucket", "space", spaceID, "error", err)
		return []export.Lack{{Code: export.LackBucketList}}
	}
	files := bk.t.snapshot()
	rels := make([]string, 0, len(files))
	for rel := range files {
		if at := space.AssetsDir + "/" + rel; !out.has(at) && !written[at] {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)
	return m.zipWanted(ctx, zw, retry, folder, rels, bk.Open, export.LackBucket)
}
