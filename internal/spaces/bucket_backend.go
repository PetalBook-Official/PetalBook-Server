package spaces

// The space's view of its attachments in the bucket: the table of what it has
// there (in memory, from the live rows of attachments), reading through the shared
// attachment cache, writing by streamed PUTs, and the cleanup.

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
	"sync"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

// bucketTable is what a space has in the bucket, in memory.
type bucketTable struct {
	mu      sync.RWMutex
	files   map[string]store.Attachment
	flights map[string]*bucketFlight // by content id: the reads in progress
	stale   bool                     // a change may or may not have been made: read again first
	puts    int                      // the uploads under way
	closed  bool                     // the space is leaving the bucket: no upload starts
	idle    chan struct{}            // closed when the last upload ends, while closed

	// change is held from a change in the database until files has it.
	change sync.Mutex
}

type bucketFlight struct {
	done chan struct{}
	err  error
}

func (t *bucketTable) lookup(rel string) (store.Attachment, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	o, ok := t.files[rel]
	return o, ok
}

func (t *bucketTable) set(objs []store.Attachment) {
	t.mu.Lock()
	for _, o := range objs {
		t.files[o.Path] = o
	}
	t.mu.Unlock()
}

func (t *bucketTable) drop(rels []string) {
	t.mu.Lock()
	for _, r := range rels {
		delete(t.files, r)
	}
	t.mu.Unlock()
}

func (t *bucketTable) snapshot() map[string]store.Attachment {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]store.Attachment, len(t.files))
	for k, v := range t.files {
		out[k] = v
	}
	return out
}

func (t *bucketTable) doubt() {
	t.mu.Lock()
	t.stale = true
	t.mu.Unlock()
}

// begin starts an upload; false when the space is leaving the bucket.
func (t *bucketTable) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.puts++
	return true
}

func (t *bucketTable) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.puts--
	if t.puts == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
}

// shut lets no upload start any more and waits for those under way: afterwards the
// table has all that the space will ever have in the bucket, until open.
func (t *bucketTable) shut(ctx context.Context) error {
	t.mu.Lock()
	t.closed = true
	if t.puts > 0 && t.idle == nil {
		t.idle = make(chan struct{})
	}
	idle := t.idle
	t.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *bucketTable) open() {
	t.mu.Lock()
	t.closed = false
	t.mu.Unlock()
}

// bucketTableOf is the space's table, read from the database the first time.
func (m *Manager) bucketTableOf(ctx context.Context, id string) (*bucketTable, error) {
	m.bk.mu.Lock()
	t := m.bk.tables[id]
	if t == nil {
		if m.bk.tables == nil {
			m.bk.tables = map[string]*bucketTable{}
		}
		t = &bucketTable{files: map[string]store.Attachment{}, flights: map[string]*bucketFlight{}, stale: true}
		m.bk.tables[id] = t
	}
	m.bk.mu.Unlock()
	return t, bucketBackend{m, id, t}.fresh(ctx)
}

// readTable reads the table again; t.change is held. Doubts that come while it is
// read stay.
func (m *Manager) readTable(ctx context.Context, id string, t *bucketTable) error {
	t.mu.Lock()
	t.stale = false
	t.mu.Unlock()
	objs, err := store.LiveAttachments(ctx, m.opt.Store.Q(), id)
	if err != nil {
		t.doubt()
		return errPlaceUnknown(err)
	}
	files := make(map[string]store.Attachment, len(objs))
	for _, o := range objs {
		files[o.Path] = o
	}
	t.mu.Lock()
	t.files = files
	t.mu.Unlock()
	return nil
}

// bucketBackend is the space's view of its attachments in the bucket.
type bucketBackend struct {
	m  *Manager
	id string
	t  *bucketTable
}

var _ space.AssetCleaner = bucketBackend{}

// give makes the bucket the place the open space keeps its attachments in.
func (b bucketBackend) give(sp *space.Space) {
	b.t.open()
	sp.SetAssets(b)
}

// fresh reads the table again when it may not be what the database has: before
// anything is decided by it.
func (b bucketBackend) fresh(ctx context.Context) error {
	b.t.mu.RLock()
	stale := b.t.stale
	b.t.mu.RUnlock()
	if !stale {
		return nil
	}
	b.t.change.Lock()
	defer b.t.change.Unlock()
	b.t.mu.RLock()
	stale = b.t.stale
	b.t.mu.RUnlock()
	if !stale {
		return nil // another has read it meanwhile
	}
	return b.m.readTable(ctx, b.id, b.t)
}

// changing makes a change of the space's rows with do and then has the table take
// it. A change that failed may have been made all the same (the answer to a commit
// can be lost): then the table is read again.
func (b bucketBackend) changing(ctx context.Context, do func() error, take func()) error {
	b.t.change.Lock()
	defer b.t.change.Unlock()
	err := do()
	if err == nil {
		take()
	} else {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = b.m.readTable(rctx, b.id, b.t) // else fresh does, later
	}
	// The space may have been given another table since this one was handed out.
	b.m.bk.mu.Lock()
	cur := b.m.bk.tables[b.id]
	b.m.bk.mu.Unlock()
	if cur != nil && cur != b.t {
		cur.doubt()
	}
	return err
}

func (m *Manager) bucketBackendOf(ctx context.Context, id string) (bucketBackend, error) {
	t, err := m.bucketTableOf(ctx, id)
	return bucketBackend{m, id, t}, err
}

func (b bucketBackend) Lookup(rel string) (space.AssetInfo, bool) {
	o, ok := b.t.lookup(rel)
	if !ok {
		return space.AssetInfo{}, false
	}
	return space.AssetInfo{ID: o.BlobID, Size: o.Bytes}, true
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

// --- reading --------------------------------------------------------------------------

// bucketFetchSlots is how many reads from the bucket run at once on the server.
var bucketFetchSlots = make(chan struct{}, 8)

// Open opens the cached contents of the file at rel, fetching them from the
// bucket first when they are not in the cache. A path the table does not have is
// space.ErrNotFound without asking the bucket. When the bucket does not answer
// the answer is a *space.UnavailableError (503 unavailable): the pages of the
// space are not touched.
func (b bucketBackend) Open(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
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
	if !b.t.begin() {
		return &space.UnavailableError{Msg: "The attachments of this space are being moved; try again in a moment."}
	}
	defer b.t.end()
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
	ids := map[string]string{}
	for _, f := range files {
		id, size := f.ID, f.Size
		if f.Path == "" {
			id, size = gitstore.BlobID(f.Data), int64(len(f.Data))
		}
		had, ok := ids[f.Rel]
		if cur, there := b.t.lookup(f.Rel); there {
			had, ok = cur.BlobID, true
		}
		if ok {
			if had != id {
				return space.ErrExists
			}
			continue // the same contents are there already
		}
		ids[f.Rel] = id
		rows = append(rows, store.Attachment{Object: attachstore.NewObjectID(), SpaceID: b.id, Path: f.Rel, Bytes: size, BlobID: id, Created: now})
		from = append(from, f)
	}
	if len(rows) == 0 {
		return nil
	}
	defer b.m.bk.work(rows)()
	if err := store.WriteBucketAttachments(ctx, b.m.opt.Store.Q(), b.id, rows, now); err != nil {
		return putFailed(err)
	}
	for i := range rows {
		if rows[i].SHA256, err = b.write(ctx, client, from[i], rows[i]); err != nil {
			return err
		}
	}
	var live []store.Attachment
	if err := b.changing(ctx, func() (err error) {
		live, err = store.FinishBucketAttachments(ctx, b.m.opt.Store.Q(), b.id, rows)
		return err
	}, func() { b.t.set(live) }); err != nil {
		return putFailed(err)
	}
	b.m.noteBucketState(true, nil)
	return nil
}

// putFailed is how a refusal of the table reaches the space.
func putFailed(err error) error {
	switch {
	case errors.Is(err, store.ErrAttachmentExists):
		return space.ErrExists
	case errors.Is(err, store.ErrPlaceLeft):
		return &space.UnavailableError{Msg: "The attachments of this space were moved meanwhile; try again.", Err: err}
	case errors.Is(err, store.ErrAttachmentState):
		return &space.UnavailableError{Msg: "The upload took too long; try again.", Err: err}
	}
	return err
}

// work registers the objects an upload is at until the returned function is called.
func (b *bucketState) work(rows []store.Attachment) (done func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.working == nil {
		b.working = map[string]bool{}
	}
	for _, r := range rows {
		b.working[r.Object] = true
	}
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, r := range rows {
			delete(b.working, r.Object)
		}
	}
}

func (b *bucketState) worksOn(object string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.working[object]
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
	snap := b.t.snapshot()
	out := make([]space.AssetListing, 0, len(snap))
	for p, o := range snap {
		out = append(out, space.AssetListing{Rel: p, Bytes: max(o.Bytes, 0)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// Added is when each file was written.
func (b bucketBackend) Added(ctx context.Context) (map[string]time.Time, error) {
	snap := b.t.snapshot()
	out := make(map[string]time.Time, len(snap))
	for p, o := range snap {
		out[p] = o.Created
	}
	return out, nil
}

// Remove removes the files: their rows say removed, in one transaction, so a crash
// leaves all of them removed or none. They stop reading, listing and counting at
// once, and the objects stay in the bucket for the 30 days of the undo; then the
// sweeper deletes them. The "commit" is the id of the removal.
func (b bucketBackend) Remove(ctx context.Context, rels []string, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	if err := b.fresh(ctx); err != nil {
		return "", err
	}
	var paths, objects []string
	for _, r := range rels {
		if o, ok := b.t.lookup(r); ok {
			paths, objects = append(paths, r), append(objects, o.Object)
		}
	}
	if len(paths) == 0 {
		return "", nil
	}
	now := b.m.opt.Now()
	removal := page.NewID(now)
	if err := b.changing(ctx, func() error {
		return store.RemoveAttachments(ctx, b.m.opt.Store.Q(), b.id, objects, author.Name, removal, now)
	}, func() { b.t.drop(paths) }); err != nil {
		return "", err
	}
	return removal, nil
}

// Removals lists the files removed in the last 30 days, newest first. The space
// leaves out those whose path has a file again.
func (b bucketBackend) Removals(ctx context.Context) ([]space.AssetRemoval, error) {
	rs, err := store.RemovedAttachments(ctx, b.m.opt.Store.Q(), b.id, b.m.opt.Now().Add(-space.AttachmentRemovedFor))
	if err != nil {
		return nil, err
	}
	out := make([]space.AssetRemoval, len(rs))
	for i, r := range rs {
		out[i] = space.AssetRemoval{Rel: r.Path, Bytes: r.Bytes, Commit: r.Removal, Time: r.RemovedAt, By: r.RemovedBy}
	}
	return out, nil
}

// Restore puts removed files back: the objects are still in the bucket, and their
// rows say live again. space.ErrExists when one has a file again,
// space.ErrNotFound for one that is not among the removed.
func (b bucketBackend) Restore(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	undo := make([]store.AttachmentUndo, len(files))
	for i, f := range files {
		undo[i] = store.AttachmentUndo{Path: f.Rel, Removal: f.Commit}
	}
	var back []store.Attachment
	err := b.changing(ctx, func() (err error) {
		back, err = store.RestoreAttachments(ctx, b.m.opt.Store.Q(), b.id, undo)
		return err
	}, func() { b.t.set(back) })
	switch {
	case errors.Is(err, store.ErrAttachmentExists):
		return "", space.ErrExists
	case errors.Is(err, store.ErrNotFound):
		return "", space.ErrNotFound
	}
	return "", err
}

// zipBucketAssets adds the files the space has in the bucket to an export,
// fetching each that is not on the server. What cannot be had is listed, and the
// export goes on with a note in the zip.
func (m *Manager) zipBucketAssets(ctx context.Context, zw *zip.Writer, retry *space.Retry, spaceID, folder string, out withheld) (notIncluded []export.Lack) {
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
		if !out.has(space.AssetsDir + "/" + rel) {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)
	return m.zipWanted(ctx, zw, retry, folder, rels, bk.Open, export.LackBucket)
}
