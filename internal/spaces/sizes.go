package spaces

// Sizes of spaces. An administrator wants to see how much room each space
// takes, but a space can hold tens of thousands of pages and a server
// thousands of spaces: walking a directory per row of every list is out of the
// question. So sizes are measured in the background, one space at a time, and
// stored with the time they were measured; the list only reads the stored
// value, and a single space can be measured on demand (Resize).
//
// The cost, at the defaults: when a space has never been measured, or was
// measured more than SizeAge (6 hours) ago, the sizer walks
// DataDir/spaces/<id> including its .git: one lstat per file, a few hundred
// milliseconds for tens of thousands of files on a warm disk, with a pause
// after each directory so a walk does not hold the disk. It takes the stale
// spaces one after another, the one measured longest ago first, starting the
// next as soon as a walk is done, so a first round over thousands of spaces
// takes as long as the walks do, not days. At most one walk runs at any time
// (the sizer's and Resize's share a turn, and a waiting Resize gets the next
// one), so the load does not grow with the number of spaces; only how long a
// round lasts does. Once nothing is stale it looks again every SizeEvery (one
// minute): a lookup of two index queries. The size is the sum of the sizes of
// the files (hard links counted each time); the cache directory with the index
// is not counted, it can be rebuilt. What the server keeps of the attachments is
// in it too and is also stored apart (the attachments' part: the space's
// attachment folder, the clone of its attachment repository, and the objects it
// has in the bucket), in the same walk, so that the usage can show it on its own.
//
// A space whose copy on the server is partial or evicted (milestone 3.1) is
// measured for the listing only (SetSpaceSize): the quotas keep its last full
// measurement, so a partial clone or an eviction never shrinks what a person
// uses.
//
// Attachments on the server's disk are no part of the walk: the store keeps what
// their rows weigh with each space (spaces.disk_bytes) and every size has it in.
//
// The same turn also counts the pages of the space (one COUNT on its index: from
// the open space, else from the index file without opening the space) and
// stores both, with the difference added to the usage rows of the space's first
// owner and its tenant in one transaction (see store.RecordMeasurement). That
// is the quotas' only source of bytes and pages: nothing on a request path
// walks files or counts pages.

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/store"
)

// Defaults of the sizer.
const (
	DefaultSizeEvery = time.Minute
	DefaultSizeAge   = 6 * time.Hour
	// walkPause is how long a walk rests after each directory, so it does not
	// compete with requests for the disk.
	walkPause = time.Millisecond
	// roomFresh is how long a walk decides the uploads into a space near its
	// limit (CheckRoom), counting the bytes they were allowed since.
	roomFresh = 30 * time.Second
)

// runSizer measures the stale spaces, one at a time and without waiting
// between them, then looks again every SizeEvery, until ctx ends.
func (m *Manager) runSizer(ctx context.Context) {
	every := m.opt.SizeEvery
	if every == 0 {
		every = DefaultSizeEvery
	}
	if every < 0 {
		return
	}
	age := m.opt.SizeAge
	if age == 0 {
		age = DefaultSizeAge
	}
	work := periodic.Of(m.opt.Store)
	work.Add(periodic.Sizes, every, every)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// A space that cannot be measured is no failure of the work: it goes to the back of the queue.
			_ = work.Run(ctx, periodic.Sizes, func() error {
				for ctx.Err() == nil {
					if more, err := m.measureNext(ctx, age); !more {
						return err
					}
				}
				return nil
			})
		}
	}
}

// measureNext measures the stalest space if it is stale, and reports whether
// it made progress (measured it, or put a failing one at the back of the
// queue), so that the caller goes on to the next.
func (m *Manager) measureNext(ctx context.Context, age time.Duration) (more bool, failed error) {
	id, ok, err := store.NextSpaceToMeasure(ctx, m.opt.Store.Q(), m.opt.Now().Add(-age))
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not choose a space to measure", "error", err)
		}
		return false, err
	}
	if !ok {
		return false, nil
	}
	// A space in the site's organisation is measured there, at the provider.
	handled, err := m.measureSite(ctx, id)
	if !handled {
		_, _, err = m.Resize(ctx, store.AllTenants(), id)
	}
	switch {
	case err == nil:
		return true, nil
	case ctx.Err() != nil:
		return false, nil
	case errors.Is(err, ErrNotFound):
		return true, nil // deleted meanwhile; it is no longer in the queue
	}
	m.log.Warn("could not measure a space", "space", id, "error", err)
	// Back of the queue, so one broken space does not take every turn.
	if err := store.SkipSpaceSize(context.WithoutCancel(ctx), m.opt.Store.Q(), id, m.opt.Now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil // deleted meanwhile: nothing to queue, go on to the next
		}
		m.log.Warn("could not note a failed measurement", "space", id, "error", err)
		return false, err
	}
	return true, nil
}

// QueueSize puts the space first in the queue of the background measurement:
// something changed what it holds (attachments were removed or put back), and
// the next turn measures it, which is where its size and the usage of its owner
// and its organisation are counted.
func (m *Manager) QueueSize(ctx context.Context, id string) error {
	m.RoomFreed(id)
	return store.QueueSizeNow(context.WithoutCancel(ctx), m.opt.Store.Q(), id)
}

// Resize measures the space's directory now and stores the result. It waits for
// a walk that is already running (one at a time), and stops if ctx ends.
func (m *Manager) Resize(ctx context.Context, sc store.Scope, id string) (int64, time.Time, error) {
	if _, err := m.adminSpace(ctx, sc, id); err != nil {
		return 0, time.Time{}, err
	}
	select {
	case m.sizeSem <- struct{}{}:
		defer func() { <-m.sizeSem }()
	case <-ctx.Done():
		return 0, time.Time{}, ctx.Err()
	}
	// What the uploads into the space know of its size follows every walk
	// (CheckRoom), whoever asked for it.
	tok := m.room.walkStarts(id, m.opt.Now())
	n, at, err := m.walkSpace(ctx, sc, id)
	if err == nil {
		m.room.measured(tok, n)
	}
	return n, at, err
}

// RoomFreed says files of the space were removed (a page or a folder deleted,
// attachments cleaned up): what the uploads into it know of its size is
// forgotten, so the next one near the limit measures it again and sees the
// room. It costs nothing when no upload has asked about the space lately.
func (m *Manager) RoomFreed(id string) { m.room.forget(id) }

// walkSpace is Resize's walk and what it stores, with the turn held.
func (m *Manager) walkSpace(ctx context.Context, sc store.Scope, id string) (int64, time.Time, error) {
	root, _ := m.paths(id)
	// Attachments on the server's disk are not in the directory: the rows say what
	// they weigh, and the writes below count them themselves.
	disk, err := store.AttachmentDiskBytes(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return 0, time.Time{}, err
	}
	m.walks.Add(1)
	n, assets, err := dirSizes(ctx, root, space.AssetsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && m.loadEvicted(ctx) == nil && m.isEvicted(id) {
			// An evicted or archived space has no clone: it weighs nothing here.
			at := m.opt.Now()
			if err := store.SetSpaceSize(context.WithoutCancel(ctx), m.opt.Store.Q(), id, 0, at); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return 0, time.Time{}, ErrNotFound
				}
				return 0, time.Time{}, err
			}
			return disk, at, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			// A space deleted while it was being measured has had its directory
			// moved away: that is not a failure to measure.
			if _, aerr := m.adminSpace(ctx, sc, id); errors.Is(aerr, ErrNotFound) {
				return 0, time.Time{}, ErrNotFound
			}
		}
		return 0, time.Time{}, err
	}
	// What the space has in the bucket is counted from the rows kept when each
	// object was written, never by listing the bucket.
	inBucket, err := m.bucketBytes(ctx, id)
	if err != nil {
		return 0, time.Time{}, err
	}
	// The attachment repository's clone on the server is the space's too (it
	// is missing for a space that has none); with the bucket's objects and the
	// space's attachment folder it is the attachments' part.
	repo, err := dirSize(ctx, m.assetsDir(id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, time.Time{}, err
	}
	assets += repo + inBucket
	n += repo + inBucket
	at := m.opt.Now()
	if !m.holdsWhole(id) {
		// A partial clone or an evicted space (milestone 3.1): what the server
		// holds of it is not what the space is, so only the listing's size is
		// written and the quotas keep its last full measurement (see
		// store.RecordMeasurement). Not the request's context, as below.
		if err := store.SetSpaceSize(context.WithoutCancel(ctx), m.opt.Store.Q(), id, n, at); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return 0, time.Time{}, ErrNotFound
			}
			return 0, time.Time{}, err
		}
		return n + disk, at, nil
	}
	pages, havePages := m.pageCount(ctx, id)
	// The clone of an attachment repository that is connected is the provider's to hold.
	inRepo := int64(0)
	switch _, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); {
	case err == nil:
		inRepo = repo
	case !errors.Is(err, store.ErrNotFound):
		return 0, time.Time{}, err
	}
	// Not the request's context: a measurement that was made is kept. One
	// transaction stores the size and adds the difference to the usage rows.
	touched, err := m.opt.Store.RecordMeasurement(context.WithoutCancel(ctx), id, store.Measurement{Bytes: n, AssetBytes: assets, Repository: inRepo, Pages: pages, HavePages: havePages, At: at})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return 0, time.Time{}, ErrNotFound
		}
		return 0, time.Time{}, err
	}
	if m.quota.usage != nil {
		m.quota.usage(context.WithoutCancel(ctx), UsageEvent{Touched: []store.Touched{touched}})
	}
	return n + disk, at, nil
}

// pageCount is the number of pages of a space: a COUNT on its index, from the
// open space when it is open, else straight from the index file (opening the
// space for it would pull its remote and push another space out). ok is false
// when it cannot be known (no index yet): the space keeps its earlier count.
func (m *Manager) pageCount(ctx context.Context, id string) (n int64, ok bool) {
	m.mu.Lock()
	e := m.open[id]
	var sp *space.Space
	if e != nil && e.closing == nil {
		// e.sp and e.err are written by the opener without m.mu and are only
		// settled once done is closed.
		select {
		case <-e.done:
			if e.err == nil && e.sp != nil {
				sp = e.sp
				e.refs++
			}
		default:
		}
	}
	m.mu.Unlock()
	if sp != nil {
		defer func() { m.mu.Lock(); e.refs--; m.mu.Unlock() }()
		c, err := sp.PageCount()
		if err != nil {
			m.log.Warn("could not count the pages of a space", "space", id, "error", err)
			return 0, false
		}
		return int64(c), true
	}
	_, state := m.paths(id)
	c, found, err := index.CountFile(filepath.Join(state, "index.db"))
	if err != nil {
		m.log.Warn("could not count the pages of a space's index", "space", id, "error", err)
		return 0, false
	}
	return int64(c), found
}

// dirSize adds up the sizes of the files under root. A file that disappears
// during the walk (a commit rewrites Git's files all the time) is skipped.
func dirSize(ctx context.Context, root string) (int64, error) {
	total, _, err := dirSizes(ctx, root, "")
	return total, err
}

// dirSizes is dirSize that also says how much of the total lies under the
// folder part of root (a path relative to it; "" for none), in the same walk.
func dirSizes(ctx context.Context, root, part string) (total, inPart int64, err error) {
	var partRoot string
	if part != "" {
		partRoot = filepath.Join(root, part) + string(filepath.Separator)
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case <-time.After(walkPause):
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		total += info.Size()
		if partRoot != "" && strings.HasPrefix(p, partRoot) {
			inPart += info.Size()
		}
		return nil
	})
	return total, inPart, err
}

// roomState is what the uploads into local spaces under a limit know of each
// space's size between two walks (CheckRoom). Within 10 % of the limit every
// upload used to walk the whole space, one walk at a time for the whole server:
// about half a second on a space of 50,000 files, and the uploads queued behind
// each other's walks. Now an upload waits for a walk of its space that is
// already running instead of making another, and a walk decides the uploads for
// roomFresh after it started, counting the bytes allowed since (an upload that
// failed is counted all the same: the error is on the safe side, and the next
// walk puts it right). Removing attachments forgets the space's walk
// (QueueSize), so their room is seen by the next upload.
type roomState struct {
	mu sync.Mutex
	by map[string]*roomEntry
}

type roomEntry struct {
	bytes int64     // what the last walk found
	at    time.Time // when it started (zero: no walk to go by)
	added int64     // bytes allowed since it started
	gen   uint64    // moved by forget: a walk under way then is not kept
	walk  chan struct{}
}

// roomToken is a walk under way, as walkStarts saw it.
type roomToken struct {
	e     *roomEntry
	gen   uint64
	at    time.Time
	added int64
}

func (r *roomState) entry(id string) *roomEntry {
	if r.by == nil {
		r.by = map[string]*roomEntry{}
	}
	e := r.by[id]
	if e == nil {
		e = &roomEntry{}
		r.by[id] = e
	}
	return e
}

// walkStarts notes that a walk of the space begins now. Only a space that
// uploads near its limit have asked about is followed (an entry is made by lead):
// the background measurement of every other space is not kept here.
func (r *roomState) walkStarts(id string, now time.Time) roomToken {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.by[id]
	if e == nil {
		return roomToken{}
	}
	return roomToken{e: e, gen: e.gen, at: now, added: e.added}
}

// measured keeps what the walk found. The bytes allowed while it ran may or
// may not be in it: they stay counted.
func (r *roomState) measured(t roomToken, n int64) {
	if t.e == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.e.gen != t.gen {
		return
	}
	t.e.bytes, t.e.at, t.e.added = n, t.at, t.e.added-t.added
}

// forget drops what is known of the space's size.
func (r *roomState) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.by[id]
	if e == nil {
		return
	}
	if e.walk == nil {
		delete(r.by, id)
		return
	}
	e.gen++
	e.at, e.bytes, e.added = time.Time{}, 0, 0
}

// roomVerdict is what a recent walk says of an upload.
type roomVerdict int

const (
	roomUnknown roomVerdict = iota // no recent walk
	roomFits                       // allowed, and counted
	roomFull                       // refused by a walk that nothing was allowed after
	roomOver                       // over with what was allowed since the walk: walk again to say no
)

// try decides an upload of extra bytes from the space's recent walk, if any.
// It refuses only on what a walk found: when bytes were allowed since, it says
// roomOver, and the space is walked again before the upload is refused.
func (r *roomState) try(id string, now time.Time, extra, limit int64) (roomVerdict, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.by[id]
	if e == nil {
		return roomUnknown, 0
	}
	if !e.fresh(now) {
		if e.walk == nil {
			delete(r.by, id) // stale: what is kept is only the spaces being written to
		}
		return roomUnknown, 0
	}
	size := e.bytes + e.added
	switch {
	case size+extra <= limit:
		e.added += extra
		return roomFits, size
	case e.added == 0:
		return roomFull, size
	}
	return roomOver, size
}

// closedCh is a channel that is closed: no walk to wait for.
var closedCh = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// fresh says whether a walk of e is recent enough to go by at now.
func (e *roomEntry) fresh(now time.Time) bool {
	return !e.at.IsZero() && !now.Before(e.at) && now.Sub(e.at) < roomFresh
}

// lead makes the caller the one to walk the space (done must be called after),
// or returns a channel closed when the walk under way ends (already closed
// when a walk that ended since the caller's last look decides the upload, so
// try says yes or no without another).
func (r *roomState) lead(id string, now time.Time, extra, limit int64) (wait <-chan struct{}, done func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entry(id)
	if e.walk != nil {
		return e.walk, nil
	}
	if e.fresh(now) && (e.bytes+e.added+extra <= limit || e.added == 0) {
		return closedCh, nil
	}
	ch := make(chan struct{})
	e.walk = ch
	return nil, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		e.walk = nil
		close(ch)
		if e.at.IsZero() && r.by[id] == e {
			delete(r.by, id) // nothing to go by: not kept
		}
	}
}

// --- uploads to the disk and the limits ------------------------------------------

// What a space holds and what a person uses follow an upload when its rows turn
// live, so two that are under way together each see the room the other is about
// to take. diskUploads keeps what each one may add from its admission to its end,
// and admissions are made one at a time. It is in memory: an upload that a crash
// ends leaves nothing that refuses the next.

type diskUploads struct {
	mu    sync.Mutex
	under map[*diskUpload]struct{}
}

type diskUpload struct {
	space, user, tenant string
	bytes               int64
}

// admitUpload refuses bytes of attachments that do not fit, with what the other
// uploads under way may add: the limit of a space without a remote
// (SpaceFullError), then the byte quotas of the person it counts for and of its
// tenant (QuotaError). done is called when the upload is over, however it ended.
func (m *Manager) admitUpload(ctx context.Context, spaceID string, bytes int64) (done func(), err error) {
	done = func() {}
	if m.single != nil || bytes <= 0 {
		return done, nil
	}
	m.du.mu.Lock()
	defer m.du.mu.Unlock()
	q := m.opt.Store.Q()
	t, err := store.SpaceCountedFor(ctx, q, spaceID)
	if err != nil {
		return done, err
	}
	up := &diskUpload{space: spaceID, user: t.UserID, tenant: t.TenantID, bytes: bytes}
	sameSpace, under := m.du.others(up)
	if limit := m.Storage().LocalSpaces.MaxBytes; limit != nil {
		row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), spaceID)
		if err != nil {
			return done, err
		}
		r, err := store.GetRemote(ctx, q, spaceID, store.RoleContent)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return done, err
		}
		if r == nil || !r.Connected() {
			size := row.Storage.DiskBytes
			if row.SizeBytes != nil {
				size = *row.SizeBytes
			}
			if size+sameSpace+bytes > *limit {
				return done, &SpaceFullError{Limit: *limit, Size: size + sameSpace}
			}
		}
	}
	if m.readOnlyHooks.Room != nil {
		ro, err := m.readOnlyHooks.Room(ctx, spaceID, t.TenantID, bytes, true, 100, under)
		if err != nil {
			return done, err
		}
		if ro != nil {
			return done, ReadOnlyError(ro)
		}
	}
	return m.du.add(up), nil
}

// others is what everything under way but up may still add: to up's space, and to a
// person and the tenant. The caller holds mu.
func (d *diskUploads) others(up *diskUpload) (inSpace int64, under func(userID string) (person, total int64)) {
	var samePerson, sameTenant int64
	for u := range d.under {
		if u == up {
			continue
		}
		if u.space == up.space {
			inSpace += u.bytes
		}
		if u.tenant == up.tenant {
			sameTenant += u.bytes
			if u.user == up.user {
				samePerson += u.bytes
			}
		}
	}
	return inSpace, func(userID string) (person, total int64) {
		if userID != up.user {
			return 0, sameTenant
		}
		return samePerson, sameTenant
	}
}

// add counts up as under way until done is called. The caller holds mu.
func (d *diskUploads) add(up *diskUpload) (done func()) {
	if d.under == nil {
		d.under = map[*diskUpload]struct{}{}
	}
	d.under[up] = struct{}{}
	return func() {
		d.mu.Lock()
		delete(d.under, up)
		d.mu.Unlock()
	}
}

// admitArrivals refuses the attachments of a repository that are on their way to the disk
// (bytes: all of them, since none counts before the switch) when refuse does, which is
// given what everything else under way may add. From here to done they are under way
// themselves, once, however often this is asked. The answer may take a walk of the space,
// so it is not waited for by others: of two that fit only alone, both may be refused.
func (m *Manager) admitArrivals(ctx context.Context, spaceID string, bytes int64, refuse func(ctx context.Context, bytes int64, under func(userID string) (person, total int64)) error) (done func(), err error) {
	done = func() {}
	if m.single != nil || bytes <= 0 {
		return done, nil
	}
	t, err := store.SpaceCountedFor(ctx, m.opt.Store.Q(), spaceID)
	if err != nil {
		return done, err
	}
	up := &diskUpload{space: spaceID, user: t.UserID, tenant: t.TenantID, bytes: bytes}
	m.du.mu.Lock()
	_, under := m.du.others(up)
	over := m.du.add(up)
	m.du.mu.Unlock()
	if err := refuse(ctx, bytes, under); err != nil {
		over()
		return done, err
	}
	return over, nil
}
