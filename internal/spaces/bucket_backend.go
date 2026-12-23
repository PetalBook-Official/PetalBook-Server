package spaces

// The space's view of its attachments in the bucket: the table of what was
// written (in memory, from bucket_objects), reading through the shared
// attachment cache, writing by streamed PUTs, the cleanup, and the queue of
// deletes the bucket owes.

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/store"
)

// bucketTable is what a space has in the bucket, in memory.
type bucketTable struct {
	mu      sync.RWMutex
	files   map[string]store.BucketObject
	flights map[string]*bucketFlight // by content id: the reads in progress
	used    bool                     // the row says something went to the bucket
}

type bucketFlight struct {
	done chan struct{}
	err  error
}

func (t *bucketTable) lookup(rel string) (store.BucketObject, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	o, ok := t.files[rel]
	return o, ok
}

func (t *bucketTable) set(objs []store.BucketObject) {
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

func (t *bucketTable) snapshot() map[string]store.BucketObject {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]store.BucketObject, len(t.files))
	for k, v := range t.files {
		out[k] = v
	}
	return out
}

// bucketTableOf is the space's table, read from the database the first time.
func (m *Manager) bucketTableOf(ctx context.Context, id string) (*bucketTable, error) {
	m.bk.mu.Lock()
	t := m.bk.tables[id]
	m.bk.mu.Unlock()
	if t != nil {
		return t, nil
	}
	objs, err := store.BucketObjects(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return nil, err
	}
	sb, err := store.GetSpaceBucket(ctx, m.opt.Store.Q(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	t = &bucketTable{files: make(map[string]store.BucketObject, len(objs)), flights: map[string]*bucketFlight{}, used: sb != nil && sb.Used != store.AssetsUnused}
	for _, o := range objs {
		t.files[o.Path] = o
	}
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	if cur := m.bk.tables[id]; cur != nil {
		return cur, nil
	}
	if m.bk.tables == nil {
		m.bk.tables = map[string]*bucketTable{}
	}
	m.bk.tables[id] = t
	return t, nil
}

// bucketBackend is the space's view of its attachments in the bucket.
type bucketBackend struct {
	m  *Manager
	id string
	t  *bucketTable
}

var _ space.AssetCleaner = bucketBackend{}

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
	return !b.m.as.moving[b.id]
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
		return nil, space.AssetInfo{}, space.ErrNotFound
	}
	info := space.AssetInfo{ID: o.BlobID, Size: o.Bytes}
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
		// Fetched and trimmed away at once: the budget is smaller than the file.
		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("%w (%v)", assetrepo.ErrOverBudget, err)
		}
		return nil, info, &space.UnavailableError{Msg: "The attachment could not be kept in the cache.", Err: err}
	}
	info.Size = fi.Size()
	return f, info, nil
}

// ensure fetches the contents and waits for them, up to space.FetchWait; later
// readers of the same file share the fetch.
func (b bucketBackend) ensure(ctx context.Context, o store.BucketObject) error {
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
func (b bucketBackend) fetch(o store.BucketObject) error {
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
	body, err := client.Get(ctx, client.Key(b.id, o.Path), o.Bytes)
	if err != nil {
		if assetbucket.KindOf(err) == assetbucket.KindNotFound {
			b.m.log.Error("an attachment the table has is not in the bucket", "space", b.id, "path", o.Path)
		}
		return b.unavailable(err, "give the attachment")
	}
	defer body.Close()
	cache := b.m.AssetCache()
	if _, err := cache.Put(b.id, o.BlobID, newBlobChecker(body, o.Bytes, o.BlobID)); err != nil {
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

// Put writes the files to the bucket, each one object, and records them once all
// are there. *space.UnavailableError when the bucket cannot be reached (what was
// written stays, unrecorded, and is written again by the next try);
// space.ErrExists when a path has other contents already. Nothing is visible as
// an attachment until its row is written, so an upload cut off in the middle
// leaves none.
func (b bucketBackend) Put(ctx context.Context, files []space.AssetFile, author, committer gitstore.Identity) error {
	client, err := b.m.bucketClient(ctx)
	if err != nil {
		return &space.UnavailableError{Msg: "The attachment bucket is not set up.", Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	var objs []store.BucketObject
	for _, f := range files {
		id := f.ID
		size := f.Size
		if f.Path == "" {
			id, size = gitstore.BlobID(f.Data), int64(len(f.Data))
		}
		if cur, ok := b.t.lookup(f.Rel); ok {
			if cur.BlobID != id {
				return space.ErrExists
			}
			continue // the same contents are there already
		}
		if err := b.write(ctx, client, f, size); err != nil {
			return err
		}
		objs = append(objs, store.BucketObject{Path: f.Rel, Bytes: size, BlobID: id})
	}
	if len(objs) == 0 {
		return nil
	}
	now := b.m.opt.Now()
	err = b.m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.PutBucketObjects(ctx, q, b.id, objs, now); err != nil {
			return err
		}
		return store.MarkBucketUsed(ctx, q, b.id)
	})
	if err != nil {
		return err
	}
	b.t.set(objs)
	b.m.noteBucketState(true, nil)
	return nil
}

func (b bucketBackend) write(ctx context.Context, client *assetbucket.Client, f space.AssetFile, size int64) error {
	var src assetbucket.Source
	if f.Path == "" {
		src = assetbucket.MemorySource(f.Data)
	} else {
		file, err := os.Open(f.Path)
		if err != nil {
			return err
		}
		defer file.Close()
		if src, err = assetbucket.FileSource(file, size); err != nil {
			return err
		}
	}
	if err := client.Put(ctx, client.Key(b.id, f.Rel), src); err != nil {
		return b.unavailable(err, "take the attachment")
	}
	return nil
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

// Remove removes the files: their rows move to the removed (bucket_removed) in
// one transaction, so a crash leaves all of them removed or none. They stop
// reading, listing and counting at once, and the objects stay in the bucket for
// the 30 days of the undo; then the sweeper queues their deletes. The "commit" is
// the id of the removal.
func (b bucketBackend) Remove(ctx context.Context, rels []string, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	client, err := b.m.bucketClient(ctx)
	if err != nil {
		return "", &space.UnavailableError{Msg: "The attachment bucket is not set up.", Err: err}
	}
	_ = client
	var paths []string
	for _, r := range rels {
		if _, ok := b.t.lookup(r); ok {
			paths = append(paths, r)
		}
	}
	if len(paths) == 0 {
		return "", nil
	}
	now := b.m.opt.Now()
	removal := page.NewID(now)
	if err := b.m.opt.Store.Tx(ctx, func(q store.Q) error {
		return store.RemoveBucketObjectsKept(ctx, q, b.id, paths, author.Name, removal, now)
	}); err != nil {
		return "", err
	}
	b.t.drop(paths)
	return removal, nil
}

// Removals lists the files removed in the last 30 days, newest first.
func (b bucketBackend) Removals(ctx context.Context) ([]space.AssetRemoval, error) {
	rs, err := store.BucketRemovedSince(ctx, b.m.opt.Store.Q(), b.id, b.m.opt.Now().Add(-space.AttachmentRemovedFor))
	if err != nil {
		return nil, err
	}
	out := make([]space.AssetRemoval, len(rs))
	for i, r := range rs {
		out[i] = space.AssetRemoval{Rel: r.Path, Bytes: r.Bytes, Commit: r.Removal, Time: r.RemovedAt, By: r.RemovedBy}
	}
	return out, nil
}

// Restore puts removed files back: the objects are still in the bucket, so their
// rows return to the table. space.ErrExists when one has a file again,
// space.ErrNotFound for one that is not among the removed.
func (b bucketBackend) Restore(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	if err := b.copying(); err != nil {
		return "", err
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Rel
		if _, ok := b.t.lookup(f.Rel); ok {
			return "", space.ErrExists
		}
	}
	var objs []store.BucketObject
	err := b.m.opt.Store.Tx(ctx, func(q store.Q) error {
		var err error
		objs, err = store.RestoreBucketRemoved(ctx, q, b.id, paths)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return "", space.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	b.t.set(objs)
	return "", nil
}

// --- the deletes owed ------------------------------------------------------------------

// bucketDeleteBatch is how many deletes one pass takes from the queue, and
// bucketPrefixBatch how many objects of a prefix it deletes before it looks at
// the queue again.
const (
	bucketDeleteBatch = 200
	bucketPrefixBatch = 5000
)

// kickBucketDeletes tells the sweeper there is something to do.
func (m *Manager) kickBucketDeletes() {
	select {
	case m.bk.wakeCh() <- struct{}{}:
	default:
	}
}

func (b *bucketState) wakeCh() chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.wake == nil {
		b.wake = make(chan struct{}, 1)
	}
	return b.wake
}

// retryAfter is how long a delete that failed waits for its next try: a minute
// doubling to an hour.
func (m *Manager) bucketRetryAfter(tries int) time.Duration {
	if m.opt.BucketRetry != nil {
		return m.opt.BucketRetry(tries)
	}
	d := time.Minute << min(tries, 6)
	return min(d, time.Hour)
}

// startBucketSweeper starts the loop that works off the queue of deletes.
func (m *Manager) startBucketSweeper() {
	m.bk.mu.Lock()
	if m.bk.started {
		m.bk.mu.Unlock()
		return
	}
	m.bk.started = true
	m.bk.mu.Unlock()
	wake := m.bk.wakeCh()
	m.goBg(func() {
		ctx := m.closedCtx()
		for {
			m.RunBucketDeletes(ctx)
			wait := 10 * time.Minute
			if at, ok, err := store.NextBucketDeleteAt(ctx, m.opt.Store.Q()); err == nil && ok {
				wait = min(max(at.Sub(m.opt.Now()), 20*time.Millisecond), wait)
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-wake:
			case <-t.C:
			}
			t.Stop()
		}
	})
}

// RunBucketDeletes makes the deletes that are due, once; a delete that fails is
// tried again later (a minute, doubling to an hour). It returns how many were
// finished.
func (m *Manager) RunBucketDeletes(ctx context.Context) (finished int) {
	m.expireBucketRemoved(ctx)
	for ctx.Err() == nil {
		due, err := store.DueBucketDeletes(ctx, m.opt.Store.Q(), m.opt.Now(), bucketDeleteBatch)
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("could not read the deletes the bucket owes", "error", err)
			}
			return finished
		}
		if len(due) == 0 {
			return finished
		}
		client, cerr := m.bucketClient(ctx)
		progress := false
		for _, d := range due {
			if ctx.Err() != nil {
				return finished
			}
			err := cerr
			done := false
			if err == nil {
				done, err = m.makeDelete(ctx, client, d)
			}
			switch {
			case err != nil:
				if ctx.Err() != nil {
					return finished
				}
				m.noteBucketState(false, err)
				reason := reasonOf(err)
				if cerr != nil {
					reason = "The bucket is not set up."
				}
				if ferr := store.BucketDeleteFailed(ctx, m.opt.Store.Q(), d.Key, reason, m.opt.Now().Add(m.bucketRetryAfter(d.Tries))); ferr != nil {
					m.log.Warn("could not record a failed delete in the bucket", "error", ferr)
				}
			case done:
				if err := store.BucketDeleteDone(ctx, m.opt.Store.Q(), d.Key); err != nil {
					m.log.Warn("could not record a delete in the bucket as done", "error", err)
					return finished
				}
				finished++
				progress = true
			default:
				progress = true // a prefix with more under it: asked again at once
			}
		}
		if !progress {
			return finished
		}
	}
	return finished
}

// expireBucketRemoved queues the deletes of the objects whose removal is older
// than the days of the undo, and drops their rows from the removed.
func (m *Manager) expireBucketRemoved(ctx context.Context) {
	now := m.opt.Now()
	for ctx.Err() == nil {
		pairs, err := store.ExpiredBucketRemoved(ctx, m.opt.Store.Q(), now.Add(-space.AttachmentRemovedFor), 500)
		if err != nil || len(pairs) == 0 {
			if err != nil && ctx.Err() == nil {
				m.log.Warn("could not read the removed attachments of the bucket", "error", err)
			}
			return
		}
		client, err := m.bucketClient(ctx)
		if err != nil {
			return
		}
		keys := make([]string, len(pairs))
		for i, p := range pairs {
			keys[i] = client.Key(p[0], p[1])
		}
		if err := m.opt.Store.Tx(ctx, func(q store.Q) error { return store.DropBucketRemoved(ctx, q, pairs, keys, now) }); err != nil {
			m.log.Warn("could not queue the deletes of expired removed attachments", "error", err)
			return
		}
	}
}

// makeDelete does one delete; done is false for a prefix that still has objects
// (a batch was deleted).
func (m *Manager) makeDelete(ctx context.Context, client *assetbucket.Client, d store.BucketDelete) (done bool, err error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if d.Kind == "prefix" {
		done, _, err = client.DeletePrefix(dctx, d.Key, bucketPrefixBatch)
		return done, err
	}
	return true, client.Delete(dctx, d.Key)
}

// zipBucketAssets adds the files the space has in the bucket to an export,
// fetching each that is not on the server. What cannot be had is listed, and the
// export goes on with a note in the zip.
func (m *Manager) zipBucketAssets(ctx context.Context, zw *zip.Writer, spaceID, folder string) (notIncluded []string) {
	bk, err := m.bucketBackendOf(ctx, spaceID)
	if err != nil {
		return []string{"the attachments in the bucket could not be listed: " + err.Error()}
	}
	files := bk.t.snapshot()
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		if ctx.Err() != nil {
			return append(notIncluded, "stopped before the attachment "+rel)
		}
		clean := path.Clean(rel)
		if path.IsAbs(clean) || strings.HasPrefix(clean, "../") || clean == ".." {
			continue
		}
		f, _, err := bk.Open(ctx, rel)
		if err != nil {
			notIncluded = append(notIncluded, "assets/"+rel+": "+err.Error())
			continue
		}
		w, werr := zw.CreateHeader(&zip.FileHeader{Name: path.Join(folder, "assets", clean), Method: zip.Deflate})
		if werr == nil {
			_, werr = io.Copy(w, f)
		}
		f.Close()
		if werr != nil {
			notIncluded = append(notIncluded, "assets/"+rel+": "+werr.Error())
		}
	}
	return notIncluded
}
