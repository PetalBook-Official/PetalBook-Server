package spaces

// What the server knows of the attachments of a space it keeps outside the space's
// repository, in the site's bucket or on its own disk: a table in memory of the live
// rows of attachments (internal/store/attachments.go), and what is the same for both
// places. The bucket's own side is bucket_backend.go, the disk's disk_backend.go.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// keptFile is one attachment in the table: small, for a space may have many.
type keptFile struct {
	object  [16]byte
	blob    [20]byte
	bytes   int64
	created int64 // unix milliseconds
}

// keptFileCost is about what a file of the table takes in memory beside its path
// (TestTheTableOfManyFilesIsSmallAndGoes measures it).
const keptFileCost = 130

func keep(a store.Attachment) (keptFile, error) {
	f := keptFile{bytes: a.Bytes, created: a.Created.UnixMilli()}
	if n, err := hex.Decode(f.object[:], []byte(a.Object)); err != nil || n != len(f.object) || len(a.Object) != 2*n {
		return f, fmt.Errorf("the attachment %s has no usable object id", a.Path)
	}
	if n, err := hex.Decode(f.blob[:], []byte(a.BlobID)); err != nil || n != len(f.blob) || len(a.BlobID) != 2*n {
		return f, fmt.Errorf("the attachment %s has no usable content id", a.Path)
	}
	return f, nil
}

// row is the file as the table of the database has it, without its SHA-256.
func (f keptFile) row(space, path string) store.Attachment {
	return store.Attachment{Object: hex.EncodeToString(f.object[:]), SpaceID: space, Path: path, Bytes: f.bytes,
		BlobID: hex.EncodeToString(f.blob[:]), Created: time.UnixMilli(f.created)}
}

// keptTable is what a space has in the bucket or on the disk, in memory.
type keptTable struct {
	space string

	mu      sync.RWMutex
	files   map[string]keptFile
	paths   int64                    // the bytes of the paths
	flights map[string]*bucketFlight // by content id: the reads from the bucket in progress
	stale   bool                     // a change may or may not have been made: read again first
	puts    int                      // the uploads under way
	closed  bool                     // the space is leaving the place: no upload starts
	idle    chan struct{}            // closed when the last upload ends, while closed
	opened  chan struct{}            // closed when uploads start again, while closed
	// gone are the removed files on the server's disk, by their contents, for uploads of
	// the same; nil until the first upload asks (sameAs). It is a hint: one that was
	// deleted since is not found, and the upload is written.
	gone map[contents][16]byte

	// change is held from a change in the database until files has it.
	change sync.Mutex

	// Under Manager.bk.mu: how many open spaces have the table, and whether it was
	// asked for since the last look at those that none has (dropIdleTables).
	users  int
	unused bool
}

// contents tells files with the same contents, as far as the table knows.
type contents struct {
	blob  [20]byte
	bytes int64
}

// goneCost is about what an entry of gone takes in memory.
const goneCost = 90

func (t *keptTable) lookup(rel string) (store.Attachment, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	f, ok := t.files[rel]
	if !ok {
		return store.Attachment{}, false
	}
	return f.row(t.space, rel), true
}

func (t *keptTable) set(objs []store.Attachment) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, o := range objs {
		f, err := keep(o)
		if err != nil {
			t.stale = true // reading it says what is wrong
			continue
		}
		if _, ok := t.files[o.Path]; !ok {
			t.paths += int64(len(o.Path))
		}
		t.files[o.Path] = f
	}
}

func (t *keptTable) drop(rels []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range rels {
		if _, ok := t.files[r]; ok {
			t.paths -= int64(len(r))
			if f := t.files[r]; t.gone != nil {
				t.gone[contents{f.blob, f.bytes}] = f.object
			}
			delete(t.files, r)
		}
	}
}

func (t *keptTable) snapshot() map[string]store.Attachment {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]store.Attachment, len(t.files))
	for p, f := range t.files {
		out[p] = f.row(t.space, p)
	}
	return out
}

// cost is about the memory it takes.
func (t *keptTable) cost() int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return int64(len(t.files))*keptFileCost + t.paths + int64(len(t.gone))*goneCost
}

func (t *keptTable) doubt() {
	t.mu.Lock()
	t.stale = true
	t.mu.Unlock()
}

func (t *keptTable) doubted() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.stale
}

// begin starts an upload; false when the space is leaving the place.
func (t *keptTable) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.puts++
	return true
}

func (t *keptTable) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.puts--
	if t.puts == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
}

// shut lets no upload start any more and waits for those under way: afterwards the
// table has all that the space will ever have in the place, until open.
func (t *keptTable) shut(ctx context.Context) error {
	t.mu.Lock()
	if !t.closed {
		t.closed, t.opened = true, make(chan struct{})
	}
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

func (t *keptTable) open() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		t.closed = false
		close(t.opened)
	}
}

// waitOpen waits until uploads may start, at most for d.
func (t *keptTable) waitOpen(ctx context.Context, d time.Duration) {
	t.mu.RLock()
	closed, opened := t.closed, t.opened
	t.mu.RUnlock()
	if !closed {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-opened:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// --- the tables the manager has -------------------------------------------------------

// keptTableOf is the space's table, read from the database the first time.
func (m *Manager) keptTableOf(ctx context.Context, id string) (*keptTable, error) {
	t := m.bk.tableFor(id, false)
	return t, keptFiles{m, id, t}.fresh(ctx)
}

// openTable is keptTableOf for a space that is being opened: the table stays in memory
// until dropTable, or closeSpace for a space that was given it (tableOf).
func (m *Manager) openTable(ctx context.Context, id string) (*keptTable, error) {
	t := m.bk.tableFor(id, true)
	if err := (keptFiles{m, id, t}).fresh(ctx); err != nil {
		m.dropTable(t)
		return nil, err
	}
	return t, nil
}

func (b *bucketState) tableFor(id string, hold bool) *keptTable {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tables[id]
	if t == nil {
		if b.tables == nil {
			b.tables = map[string]*keptTable{}
		}
		t = &keptTable{space: id, files: map[string]keptFile{}, flights: map[string]*bucketFlight{}, stale: true}
		b.tables[id] = t
	}
	t.unused = false
	if hold {
		t.users++
	}
	return t
}

// readTable reads the table again; t.change is held. Doubts that come while it is
// read stay.
func (m *Manager) readTable(ctx context.Context, id string, t *keptTable) error {
	t.mu.Lock()
	t.stale = false
	n := len(t.files)
	t.mu.Unlock()
	files, paths := make(map[string]keptFile, n), int64(0)
	var bad error
	err := store.EachLiveAttachment(ctx, m.opt.Store.Q(), id, func(a store.Attachment) {
		f, err := keep(a)
		if err != nil {
			bad = err
			return
		}
		files[a.Path] = f
		paths += int64(len(a.Path))
	})
	if err = errors.Join(err, bad); err != nil {
		t.doubt()
		return errPlaceUnknown(err)
	}
	t.mu.Lock()
	t.files, t.paths, t.gone = files, paths, nil
	t.mu.Unlock()
	return nil
}

// dropTable ends a hold of openTable.
func (m *Manager) dropTable(t *keptTable) {
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	if t.users--; t.users <= 0 && m.bk.tables[t.space] == t {
		delete(m.bk.tables, t.space)
	}
}

// tableOf notes which table an open space has: it stays until the space is closed. The
// one it had is given back.
func (m *Manager) tableOf(sp *space.Space, t *keptTable) {
	m.bk.mu.Lock()
	had := m.bk.held[sp]
	if had == t {
		m.bk.mu.Unlock()
		return
	}
	if m.bk.held == nil {
		m.bk.held = map[*space.Space]*keptTable{}
	}
	m.bk.held[sp] = t
	t.users++
	if cur := m.bk.tables[t.space]; cur != t && (cur == nil || cur.users == 0) {
		// It was let go of since it was asked for.
		if m.bk.tables == nil {
			m.bk.tables = map[string]*keptTable{}
		}
		m.bk.tables[t.space] = t
		t.doubt()
	}
	m.bk.mu.Unlock()
	if had != nil {
		m.dropTable(had)
	}
}

// closeSpace closes a space and lets go of the table of its attachments. Every open
// space is closed by it.
func (m *Manager) closeSpace(sp *space.Space) error {
	err := sp.Close()
	m.bk.mu.Lock()
	t := m.bk.held[sp]
	delete(m.bk.held, sp)
	m.bk.mu.Unlock()
	if t != nil {
		m.dropTable(t)
	}
	return err
}

// tableCost is what the table of an open space takes in memory.
func (m *Manager) tableCost(sp *space.Space) int64 {
	m.bk.mu.Lock()
	t := m.bk.held[sp]
	m.bk.mu.Unlock()
	if t == nil {
		return 0
	}
	return t.cost()
}

// dropIdleTables lets go of the tables no open space has (a reader of public pages, a
// purge) and nobody has asked for since the last time.
func (m *Manager) dropIdleTables() {
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	for id, t := range m.bk.tables {
		if t.users > 0 {
			continue
		}
		t.mu.RLock()
		busy := t.puts > 0 || len(t.flights) > 0
		t.mu.RUnlock()
		if t.unused && !busy {
			delete(m.bk.tables, id)
		}
		t.unused = true
	}
}

// --- what is the same for both places -------------------------------------------------

// keptFiles is a space's attachments by the table: what does not depend on where the
// files are.
type keptFiles struct {
	m  *Manager
	id string
	t  *keptTable
}

// fresh reads the table again when it may not be what the database has: before
// anything is decided by it.
func (b keptFiles) fresh(ctx context.Context) error {
	if !b.t.doubted() {
		return nil
	}
	b.t.change.Lock()
	defer b.t.change.Unlock()
	if !b.t.doubted() {
		return nil // another has read it meanwhile
	}
	return b.m.readTable(ctx, b.id, b.t)
}

// sameAs finds, for these files, one of the space on the server's disk that has the same
// contents, live or removed: its object by theirs. The last written is taken, since that
// is one that was put back where an older file was damaged. except are objects whose
// file is missing.
func (b keptFiles) sameAs(ctx context.Context, rows []store.Attachment, except map[string]string) (map[string]string, error) {
	if err := b.readGone(ctx); err != nil {
		return nil, err
	}
	type found struct {
		object  [16]byte
		created int64
	}
	want, of := make(map[contents]*found, len(rows)), make([]contents, len(rows))
	for i, r := range rows {
		f, err := keep(r)
		if err != nil {
			return nil, err
		}
		of[i] = contents{f.blob, f.bytes}
		want[of[i]] = nil
	}
	b.t.mu.RLock()
	for p, f := range b.t.files {
		c := contents{f.blob, f.bytes}
		best, ok := want[c]
		if !ok || best != nil && best.created >= f.created {
			continue
		}
		if _, lost := except[p]; !lost {
			want[c] = &found{f.object, f.created}
		}
	}
	for c, best := range want {
		if object, ok := b.t.gone[c]; ok && best == nil {
			want[c] = &found{object: object}
		}
	}
	b.t.mu.RUnlock()
	out := map[string]string{}
	first := map[contents]string{}
	for i, r := range rows {
		if other, ok := first[of[i]]; ok {
			out[r.Object] = other // of the same call
			continue
		}
		first[of[i]] = r.Object
		if f := want[of[i]]; f != nil {
			out[r.Object] = hex.EncodeToString(f.object[:])
		}
	}
	return out, nil
}

// readGone reads which removed files are still there, once for a table.
func (b keptFiles) readGone(ctx context.Context) error {
	has := func() bool {
		b.t.mu.RLock()
		defer b.t.mu.RUnlock()
		return b.t.gone != nil
	}
	if has() {
		return nil
	}
	b.t.change.Lock()
	defer b.t.change.Unlock()
	if has() {
		return nil
	}
	gone := map[contents][16]byte{}
	if err := store.EachRemovedOnDisk(ctx, b.m.opt.Store.Q(), b.id, func(a store.Attachment) {
		if f, err := keep(a); err == nil {
			gone[contents{f.blob, f.bytes}] = f.object
		}
	}); err != nil {
		return errPlaceUnknown(err)
	}
	b.t.mu.Lock()
	b.t.gone = gone
	b.t.mu.Unlock()
	return nil
}

// changing makes a change of the space's rows with do and then has the table take
// it. A change that failed may have been made all the same (the answer to a commit
// can be lost): then the table is read again.
func (b keptFiles) changing(ctx context.Context, do func() error, take func()) error {
	b.t.change.Lock()
	defer b.t.change.Unlock()
	err := do()
	if err == nil {
		take()
	} else {
		b.t.doubt()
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

// Lookup finds the file at rel in the table.
func (b keptFiles) Lookup(rel string) (space.AssetInfo, bool) {
	o, ok := b.t.lookup(rel)
	if !ok {
		return space.AssetInfo{}, false
	}
	return space.AssetInfo{ID: o.BlobID, Size: o.Bytes}, true
}

// Files lists the files the table has.
func (b keptFiles) Files() []space.AssetListing {
	b.t.mu.RLock()
	out := make([]space.AssetListing, 0, len(b.t.files))
	for p, f := range b.t.files {
		out = append(out, space.AssetListing{Rel: p, Bytes: max(f.bytes, 0)})
	}
	b.t.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// Added is when each file was written.
func (b keptFiles) Added(ctx context.Context) (map[string]time.Time, error) {
	b.t.mu.RLock()
	defer b.t.mu.RUnlock()
	out := make(map[string]time.Time, len(b.t.files))
	for p, f := range b.t.files {
		out[p] = time.UnixMilli(f.created)
	}
	return out, nil
}

// Remove removes the files: their rows say removed, in one transaction, so a crash
// leaves all of them removed or none. They stop reading, listing and counting at
// once, and the files stay where they are for the 30 days of the undo; then the
// sweeper deletes them. No commit is made.
func (b keptFiles) Remove(ctx context.Context, rels []string, message string, author, committer gitstore.Identity) (string, error) {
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
	err := b.changing(ctx, func() error {
		err := store.RemoveAttachments(ctx, b.m.opt.Store.Q(), b.id, objects, author.Name, page.NewID(now), now)
		b.m.at("kept-removed")
		return err
	}, func() { b.t.drop(paths) })
	return "", putFailed(err)
}

// Removals lists the files removed in the last 30 days, newest first. The space
// leaves out those whose path has a file again.
func (b keptFiles) Removals(ctx context.Context) ([]space.AssetRemoval, error) {
	rs, err := store.RemovedAttachments(ctx, b.m.opt.Store.Q(), b.id, b.m.opt.Now().Add(-space.AttachmentRemovedFor))
	if err != nil {
		return nil, err
	}
	out := make([]space.AssetRemoval, len(rs))
	for i, r := range rs {
		out[i] = space.AssetRemoval{Rel: r.Path, Bytes: r.Bytes, Removal: r.Removal, Time: r.RemovedAt, By: r.RemovedBy}
	}
	return out, nil
}

func undoOf(files []space.AssetRestore) []store.AttachmentUndo {
	undo := make([]store.AttachmentUndo, len(files))
	for i, f := range files {
		undo[i] = store.AttachmentUndo{Path: f.Rel, Removal: f.Removal}
	}
	return undo
}

// restore puts removed files back: their rows say live again. space.ErrExists when
// one has a file again, space.ErrNotFound for one that is not among the removed.
func (b keptFiles) restore(ctx context.Context, place string, undo []store.AttachmentUndo) error {
	var back []store.Attachment
	err := b.changing(ctx, func() (err error) {
		back, err = store.RestoreAttachments(ctx, b.m.opt.Store.Q(), b.id, place, undo)
		b.m.at("kept-restored")
		return err
	}, func() { b.t.set(back) })
	return restoreFailed(err)
}

func restoreFailed(err error) error {
	switch {
	case errors.Is(err, store.ErrAttachmentExists):
		return space.ErrExists
	case errors.Is(err, store.ErrNotFound):
		return space.ErrNotFound
	case errors.Is(err, store.ErrPlaceLeft):
		return putFailed(err)
	}
	return err
}

// putFailed is how a refusal of the table reaches the space.
func putFailed(err error) error {
	switch {
	case errors.Is(err, store.ErrAttachmentExists):
		return space.ErrExists
	case errors.Is(err, store.ErrPlaceLeft):
		return &space.UnavailableError{Msg: "The attachments of this space were moved meanwhile; try again.", Err: err}
	case errors.Is(err, store.ErrAttachmentState):
		return &space.UnavailableError{Msg: "The attachments of this space changed meanwhile; try again.", Err: err}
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
