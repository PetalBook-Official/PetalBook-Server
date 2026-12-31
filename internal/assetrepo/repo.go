// Package assetrepo is a space's attachment repository (milestone 3.1,
// docs/api.md "Attachment repository"): a second Git repository that holds the
// files of the space's assets/ folder, read through a cache of bounded size.
//
// The server keeps a clone with every commit and tree and no contents (the
// "meta" repository). From it comes the table of the repository's current
// files: path, content id and, where known, size. A read looks the path up in
// the table (a path that is not in it is not found, without asking the
// remote), then serves the content from the attachment cache, fetching it by
// its id first when it is not there. New files are pushed before a request is
// answered, from a scratch repository that borrows the meta one's objects
// (gitstore.Repo.Scratch), so contents never stay in the meta repository.
package assetrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetcache"
)

// MaxCommitBytes is how much one commit may add: GitHub refuses a push over
// 2 GB, so the files of a move go in commits of at most this much.
var MaxCommitBytes int64 = 500 << 20

// How many fetches by id run at once: for one space, and for the server.
const (
	fetchesPerSpace = 4
	fetchesOverall  = 16
)

// fetchSlots bounds the fetches by id of every space together.
var fetchSlots = make(chan struct{}, fetchesOverall)

// fetchBatch is how many files a pinned space fetches in one request: the
// scratch repository holds a batch at a time.
const fetchBatch = 1000

// batchWindow is how long the first read of a file that is not cached waits
// for the reads that come with it (the images of a page are asked for
// together) so that they are fetched in one request.
var batchWindow = 10 * time.Millisecond

// A batch of reads takes at most readBatch files, and stops adding files once
// those whose size the table knows add up to readBatchBytes: one request has
// one network timeout, and a page should not regularly run into it.
const (
	readBatch      = 100
	readBatchBytes = 32 << 20
)

// batchLimit is how long one batch of reads may take in all, its fetches by
// one file included.
var batchLimit = 30 * time.Minute

// Options configures Open.
type Options struct {
	Space  string // the id of the space: the cache's folder for it
	Dir    string // the meta repository
	URL    string
	Branch string
	Cred   gitstore.Credential
	Cache  *assetcache.Cache
	// Status is what was stored of the repository's state.
	Status space.RemoteStatus
	// OnStatus is told when the state changes; it persists it.
	OnStatus func(space.RemoteStatus)
	// OnUsed is told when the first file has gone to the repository; when it
	// fails it is told again at the next push.
	OnUsed func() error
	// OnFailure is told when a refresh or a fetch failed, for whatever reason;
	// it must not wait for the repository.
	OnFailure func()
	// OnFiles, if set, is told whether the repository has files, after each
	// refresh that worked and before a push; an error fails that operation.
	OnFiles func(files bool) error
	// Before is what an earlier clone knew, for a directory that does not say.
	Before *Seen
	// OnListed, if set, is told of a listing before it is taken over: the files of
	// the history known before that a replaced one lacks, and what there is now,
	// content ids by path. An error keeps the old listing.
	OnListed func(lost []Lost, now map[string]string) error
	// Looks, if set, holds a place for each look for damage under way.
	Looks chan struct{}
	// Runner and AllowUnsafe are for tests.
	Runner      gitstore.Runner
	AllowUnsafe bool
	NetTimeout  time.Duration
	// FetchFresh: a refresh is skipped when one succeeded this recently (default 5 s).
	FetchFresh time.Duration
	Logger     *slog.Logger
	// ClearStaleLocks says no other process uses the repository (the server
	// holds the data directory's serve.lock): Open removes the lock files git
	// left there longer ago than gitstore.StaleLockAge.
	ClearStaleLocks bool
}

type entry struct {
	id   string
	size int64 // -1 when not known
}

// Repo is safe for concurrent use.
type Repo struct {
	seen *Seen // what the clone knows the remote holds (under opMu)
	o    Options
	meta *gitstore.Repo
	// slow is meta for the fetches of a Patient caller: they end when the
	// remote goes silent, not after NetTimeout.
	slow *gitstore.Repo
	log  *slog.Logger
	ctx  context.Context
	stop context.CancelFunc

	// opMu serialises the operations that change the repository or move the
	// table: a refresh and a push.
	opMu      sync.Mutex
	lastFresh time.Time

	mu    sync.RWMutex
	table map[string]entry
	sizes sync.Map // content id to size (int64), as it becomes known
	tip   string   // the commit the table is of
	st    space.RemoteStatus

	fmu      sync.Mutex
	flights  map[string]*flight
	pending  []pendingFile // flights no request has taken yet
	batching bool          // a batch is gathering pending
	slots    chan struct{} // bounds the fetches by id of this space
	alone    chan struct{} // one openAlone at a time

	// known: the table is what the branch holds, or held when last fetched:
	// read from a fetched commit, or the remote answered. While it is not, a
	// path the table does not have may well be in the repository.
	lookWaits func() // a test is told that a look waits for a place
	known     atomic.Bool

	used atomic.Bool
	seq  atomic.Int64

	drain sync.Once // CloseWait takes the fetch slots once
}

type pendingFile struct {
	id   string
	size int64 // -1 when not known
}

type flight struct {
	done chan struct{}
	err  error
	// shared: fetched in a request with other files, whose contents may have
	// pushed this one out of a small cache again before its reader opened it.
	shared bool
}

// Open prepares the meta repository and reads the table from what it has.
// No network is used: the first Refresh brings it up to date.
func Open(ctx context.Context, o Options) (*Repo, error) {
	if o.Branch == "" {
		o.Branch = "main"
	}
	if o.FetchFresh <= 0 {
		o.FetchFresh = 5 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	gopt := gitstore.Options{Dir: o.Dir, Runner: o.Runner, Cred: o.Cred, NetTimeout: o.NetTimeout, AllowUnsafe: o.AllowUnsafe}
	meta := gitstore.New(gopt)
	gopt.StallTimeout = stallTimeout
	if o.ClearStaleLocks {
		// The meta repository's own Git directory (isOwnRepo), before
		// anything here takes a lock.
		if gd := filepath.Join(o.Dir, ".git"); isDir(gd) {
			removed, err := gitstore.RemoveStaleLocks(gd, gitstore.StaleLockAge, time.Now())
			for _, l := range removed {
				o.Logger.Warn("removed a lock file an earlier run of git left behind", "gitDir", gd, "lock", l.Path, "age", l.Age.Round(time.Second))
			}
			if err != nil {
				o.Logger.Error("could not remove the lock files an earlier run of git left behind", "gitDir", gd, "error", err)
			}
		}
	}
	// Before any command of Git that writes: with such a HEAD it takes the
	// directory for none, and would act on a repository above it.
	head := readHead(o.Dir)
	if head == headBroken {
		return nil, fmt.Errorf("%w: its HEAD is empty or not a reference", ErrDamaged)
	}
	if head == headOK && meta.IsRepo(ctx) && isOwnRepo(o.Dir) {
		// A clone of another repository (a crash in the middle of a swap left
		// it here) is not this one: what it knows of its remote would be read
		// as this repository's files. It holds nothing of its own (every
		// attachment is pushed before it counts), so it starts afresh.
		if was := meta.RemoteURL(ctx); was != "" && was != o.URL {
			o.Logger.Warn("the directory of an attachment repository held a clone of another repository; starting afresh", "dir", o.Dir)
			if err := os.RemoveAll(o.Dir); err != nil {
				return nil, err
			}
		}
	}
	if head == headMissing || !meta.IsRepo(ctx) || !isOwnRepo(o.Dir) {
		if err := os.MkdirAll(o.Dir, 0o755); err != nil {
			return nil, err
		}
		if err := meta.Init(ctx, o.Branch); err != nil {
			return nil, err
		}
	}
	if meta.RemoteURL(ctx) != o.URL {
		if err := meta.SetRemote(ctx, o.URL); err != nil {
			return nil, err
		}
	}
	r := &Repo{o: o, meta: meta, slow: gitstore.New(gopt), log: o.Logger, table: map[string]entry{}, flights: map[string]*flight{}, slots: make(chan struct{}, fetchesPerSpace), alone: make(chan struct{}, 1), st: o.Status}
	if r.st.State == "" {
		r.st.State = space.RemoteOK
	}
	r.ctx, r.stop = context.WithCancel(context.Background())
	r.removeScratch()
	if r.seen = ReadSeen(o.Dir); r.seen == nil && o.Before != nil {
		r.seen = o.Before
		r.saveSeen()
	}
	switch tip := meta.RemoteTip(ctx, o.Branch); {
	case r.seen != nil && r.seen.Head == "":
		r.known.Store(true) // the branch was gone when last looked at
	case tip != "":
		table, err := r.listTable(ctx, tip)
		if err != nil {
			return nil, err
		}
		r.table, r.tip = table, tip
		if r.seen == nil {
			r.seen = r.seenOf(tip, table)
			r.saveSeen()
		}
		r.known.Store(true)
	}
	return r, nil
}

// isDir: p is a directory (not a link to one).
func isDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// isOwnRepo: the directory has its own .git (not one found in a parent).
func isOwnRepo(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// Close ends fetches that are under way. It does not wait: what was under way
// may still be unwinding in the directory when it returns. Use it where the
// directory is left alone afterwards (the server stopping); use CloseWait
// where the directory is removed or replaced.
func (r *Repo) Close() { r.stop() }

// errClosed is what an operation that starts on a closed repository answers.
func errClosed() error {
	return &space.UnavailableError{Msg: "The attachment repository was just replaced or taken away; try again."}
}

// CloseWait closes the repository and waits until no push, refresh or fetch
// of it is under way, so that nothing writes in its directory afterwards: an
// operation that starts later answers *space.UnavailableError without
// touching it. It must not be called by a caller that an operation of this
// repository waits for.
func (r *Repo) CloseWait() {
	r.stop()
	r.opMu.Lock()
	r.opMu.Unlock() //nolint:staticcheck // waits for the operation under way
	r.drain.Do(func() {
		// Taken and never given back: a fetch that starts now waits for r.ctx,
		// which is done.
		for i := 0; i < cap(r.slots); i++ {
			r.slots <- struct{}{}
		}
	})
}

// Dir is the meta repository's directory.
func (r *Repo) Dir() string { return r.o.Dir }

func (r *Repo) scratchDir() string { return filepath.Join(r.o.Dir, ".git", "petalbook-scratch") }

// removeScratch removes what an earlier run left of its scratch repositories:
// they hold nothing that is not on the remote (a push is made before anything
// is answered, and what a move still has to copy is read from the space again).
func (r *Repo) removeScratch() { os.RemoveAll(r.scratchDir()) }

func (r *Repo) newScratch(ctx context.Context) (*gitstore.Repo, string, error) {
	dir := filepath.Join(r.scratchDir(), strconv.FormatInt(r.seq.Add(1), 10)+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.MkdirAll(r.scratchDir(), 0o755); err != nil {
		return nil, "", err
	}
	from := r.meta
	if patient(ctx) {
		from = r.slow
	}
	s, err := from.Scratch(ctx, dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, "", err
	}
	return s, dir, nil
}

// --- the table ----------------------------------------------------------------------

func (r *Repo) listTable(ctx context.Context, tip string) (map[string]entry, error) {
	es, err := r.meta.ListTree(ctx, tip)
	if err != nil {
		return nil, err
	}
	t := make(map[string]entry, len(es))
	for _, e := range es {
		if e.Type == "blob" {
			t[e.Path] = entry{e.ID, -1}
		}
	}
	return t, nil
}

// tableAt is the listing of tip: the table of old with the difference applied, or the
// whole tree where the two cannot be compared.
func (r *Repo) tableAt(ctx context.Context, old, tip string) (map[string]entry, error) {
	if old != "" {
		if changes, err := r.meta.DiffRaw(ctx, old, tip); err == nil {
			r.mu.RLock()
			t := maps.Clone(r.table)
			r.mu.RUnlock()
			for _, c := range changes {
				if c.Status == 'D' {
					delete(t, c.Old)
				} else if c.Status == 'A' || c.Status == 'M' || c.Status == 'T' {
					t[c.New] = entry{c.NewID, -1}
				}
			}
			return t, nil
		}
	}
	return r.listTable(ctx, tip)
}

// Info is what the table says of a file.
func (r *Repo) lookup(rel string) (entry, bool) {
	r.mu.RLock()
	e, ok := r.table[rel]
	r.mu.RUnlock()
	return e, ok
}

// Lookup is the content id and size (-1 when not known) of the file at rel
// (below the root of the repository), from the table in memory.
func (r *Repo) Lookup(rel string) (space.AssetInfo, bool) {
	e, ok := r.lookup(rel)
	if ok && e.size < 0 {
		// The table has no sizes; the cache has the size of what it holds.
		if n := r.sizeOf(e); n >= 0 {
			e.size = n
			r.mu.Lock()
			if cur, ok := r.table[rel]; ok && cur.id == e.id {
				r.table[rel] = e
			}
			r.mu.Unlock()
		}
	}
	return space.AssetInfo{ID: e.id, Size: e.size}, ok
}

// Learn records the size of the contents with an id: the table has none.
func (r *Repo) Learn(id string, size int64) { r.sizes.Store(id, size) }

// Forget takes back what Learn was told of the contents with an id.
func (r *Repo) Forget(id string) {
	r.sizes.Delete(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	for rel, e := range r.table {
		if e.id == id {
			e.size = -1
			r.table[rel] = e
		}
	}
}

// Ref is the file at rel as a host's interface names it: its content id and
// size (-1 when not known), and the commit the table is of.
func (r *Repo) Ref(rel string) (id string, size int64, commit string, ok bool) {
	r.mu.RLock()
	e, ok := r.table[rel]
	commit = r.tip
	r.mu.RUnlock()
	if !ok {
		return "", -1, "", false
	}
	return e.id, r.sizeOf(e), commit, true
}

// Mismatch records that the repository's host gave other contents than the
// table's id names.
func (r *Repo) Mismatch() {
	r.setStatus(func(st *space.RemoteStatus) {
		st.State, st.Kind, st.Error = space.RemoteError, "", "the host of the attachment repository sent a file with other contents than the repository has"
	})
}

// Count is how many files the table has.
func (r *Repo) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.table)
}

// Tip is the commit the table is of.
func (r *Repo) Tip() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.tip
}

// Files returns a copy of the table: path to content id.
func (r *Repo) Files() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.table))
	for p, e := range r.table {
		out[p] = e.id
	}
	return out
}

// Status is what the server knows of the repository right now.
func (r *Repo) Status() space.RemoteStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.st
}

func (r *Repo) setStatus(f func(*space.RemoteStatus)) {
	r.mu.Lock()
	before := r.st
	f(&r.st)
	st := r.st
	r.mu.Unlock()
	// Once closed (replaced by a new connect, or the server stopping), what its
	// cancelled commands say is not the state of the remote, and the row may
	// already describe the repository that replaced this one.
	if r.ctx.Err() != nil {
		return
	}
	if r.o.OnStatus != nil && (st.State != before.State || st.Kind != before.Kind || st.Error != before.Error || before.LastSync.IsZero() || st.LastSync.Sub(before.LastSync) > 30*time.Second) {
		r.o.OnStatus(st)
	}
}

func (r *Repo) markOK() {
	r.setStatus(func(st *space.RemoteStatus) {
		st.State, st.Kind, st.Error, st.LastSync = space.RemoteOK, "", "", time.Now().UTC()
	})
}

// netMsg is what a failed network command says, safe to show.
func netMsg(err error) string {
	var ne *gitstore.NetError
	msg := "could not reach the attachment repository"
	if errors.As(err, &ne) {
		msg = ne.Msg
	}
	return gitstore.Scrub(msg)
}

// fail records what a failed network command says about the repository and
// returns the error a caller passes on.
func (r *Repo) fail(err error) error {
	msg := netMsg(err)
	var ce *gitstore.CredentialError
	switch {
	case errors.Is(err, context.Canceled):
		// Stopped by its caller or by Close: nothing is known of the remote.
	case errors.As(err, &ce) && ce.Code != "" && !ce.Offline:
		r.setStatus(func(st *space.RemoteStatus) { st.State, st.Kind, st.Error = space.RemoteError, ce.Code, msg })
	case gitstore.KindOf(err) == gitstore.KindAuth:
		r.setStatus(func(st *space.RemoteStatus) { st.State, st.Kind, st.Error = space.RemoteError, space.KindAuth, msg })
	case gitstore.KindOf(err) == gitstore.KindHostKey:
		r.setStatus(func(st *space.RemoteStatus) { st.State, st.Kind, st.Error = space.RemoteError, space.KindHostKey, msg })
	default:
		r.setStatus(func(st *space.RemoteStatus) { st.State, st.Kind, st.Error = space.RemoteOffline, "", msg })
	}
	return &space.UnavailableError{Msg: "The attachment repository: " + msg + ".", Err: err}
}

func isNet(err error) bool {
	return gitstore.KindOf(err) != gitstore.KindOther || errors.Is(err, context.Canceled)
}

// Refresh brings the table up to date with the remote: it fetches the commits
// and trees (not the contents), and applies the difference. It returns the
// paths that are new, or whose contents changed, and those that are gone.
// force fetches even when a fetch succeeded a moment ago.
func (r *Repo) Refresh(ctx context.Context, force bool) (added, removed []string, err error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return nil, nil, errClosed()
	}
	return r.refreshLocked(ctx, force)
}

func (r *Repo) refreshLocked(ctx context.Context, force bool) (added, removed []string, err error) {
	defer func() { r.failed(err) }()
	if !force && !r.lastFresh.IsZero() && time.Since(r.lastFresh) < r.o.FetchFresh {
		return nil, nil, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	// One request: the fetch itself says when the remote has no such branch,
	// so the remote is not asked first (an ls-remote is a connection of its own).
	old := r.Tip()
	if err := r.meta.FetchFiltered(ctx, r.o.Branch, old == ""); err != nil {
		if !gitstore.IsNoBranch(err) {
			if isNet(err) {
				return nil, nil, r.fail(err)
			}
			return nil, nil, err
		}
		// A new repository with nothing in it, or one whose branch is gone
		// (deleted, or the repository made again, empty): it has no files, so
		// the table has none either, whatever it had before.
		for p := range r.Files() {
			removed = append(removed, p)
		}
		sort.Strings(removed)
		if r.seen == nil || r.seen.Head != "" || r.Tip() != "" {
			if err := r.take(ctx, "", map[string]entry{}); err != nil {
				return nil, nil, err
			}
		}
		r.lastFresh = time.Now()
		if err := r.refreshed(); err != nil {
			return nil, removed, err
		}
		r.markOK()
		return nil, removed, nil
	}
	tip := r.meta.RemoteTip(ctx, r.o.Branch)
	if tip == "" && ctx.Err() == nil {
		return nil, nil, errors.New("the fetched branch of the attachment repository cannot be read from its clone")
	}
	if tip == "" {
		return nil, nil, nil // the caller's context ended
	}
	r.markOK()
	if tip == old && r.seen != nil && r.seen.Head == tip {
		r.lastFresh = time.Now()
		return nil, nil, r.refreshed()
	}
	table, err := r.tableAt(ctx, old, tip)
	if err != nil {
		return nil, nil, err
	}
	was := r.Files()
	if err := r.take(ctx, tip, table); err != nil {
		return nil, nil, err
	}
	r.lastFresh = time.Now()
	for p, e := range table {
		if id, ok := was[p]; !ok || id != e.id {
			added = append(added, p)
		}
	}
	for p := range was {
		if _, ok := table[p]; !ok {
			removed = append(removed, p)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed, r.refreshed()
}

// refreshed is the end of a refresh that worked: the table can be believed.
func (r *Repo) refreshed() error {
	if r.o.OnFiles != nil {
		if err := r.o.OnFiles(r.Count() > 0); err != nil {
			return err
		}
	}
	r.known.Store(true)
	return nil
}

// Known reports whether the table can be believed when it does not have a path.
func (r *Repo) Known() bool { return r.known.Load() }

// Distrust makes the table not Known until the next refresh that works.
func (r *Repo) Distrust() { r.known.Store(false) }

// --- reading ------------------------------------------------------------------------

// Open opens the cached contents of the file at rel, fetching them by their id
// first when they are not in the cache. A path the table does not have is
// space.ErrNotFound without asking the remote. When the contents cannot be had
// the answer is a *space.NotCachedError.
func (r *Repo) Open(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
	e, ok := r.lookup(rel)
	if !ok {
		return nil, space.AssetInfo{}, space.ErrNotFound
	}
	info := space.AssetInfo{ID: e.id, Size: e.size}
	if f, fi, err := r.o.Cache.Open(r.o.Space, e.id); err == nil {
		info.Size = fi.Size()
		return f, info, nil
	}
	if patient(ctx) {
		f, fi, err := r.openAlone(ctx, e.id)
		if err != nil {
			return nil, info, err
		}
		info.Size = fi.Size()
		return f, info, nil
	}
	shared, err := r.ensure(ctx, e.id, e.size)
	if err != nil {
		return nil, info, err
	}
	f, fi, err := r.o.Cache.Open(r.o.Space, e.id)
	if err != nil && shared {
		// The other files of its request pushed it out of a cache smaller
		// than them together: once more, on its own.
		if f, fi, err = r.openAlone(ctx, e.id); err != nil {
			return nil, info, err
		}
	}
	if err != nil {
		return nil, info, notCached(err)
	}
	info.Size = fi.Size()
	return f, info, nil
}

// notCached is the answer when the contents could not be had.
func notCached(err error) error {
	if errors.Is(err, assetcache.ErrNoRoom) {
		return NoRoom(err)
	}
	return &space.NotCachedError{Err: err}
}

// NoRoom is the answer when the disk has no room to hold a file.
func NoRoom(err error) error {
	return &space.NotCachedError{Err: err, RetryAfter: time.Minute, Msg: "The server has no room to hold this attachment at the moment. Try again shortly."}
}

// errWaitOver ends a fetch whose reader has no time left to wait.
var errWaitOver = errors.New("assetrepo: the reader's wait is over")

// openAlone fetches one file's contents on its own and opens them, one such
// read of the space at a time, so that reads that push each other out of a
// cache too small for them together are each served in turn. A Patient caller,
// whose fetch may take long, does not hold the readers up: it takes no turn.
func (r *Repo) openAlone(caller context.Context, id string) (*os.File, fs.FileInfo, error) {
	// The wait for its turn is part of the wait.
	wait, waited := FetchWait(caller, batchLimit)
	defer waited()
	if at, ok := caller.Deadline(); ok {
		// A little before the caller's own end, which would read as a remote
		// that does not answer.
		wait = min(wait, time.Until(at)-50*time.Millisecond)
	}
	ctx, cancel := context.WithTimeoutCause(caller, wait, errWaitOver)
	defer cancel()
	if !patient(caller) {
		select {
		case r.alone <- struct{}{}:
		case <-ctx.Done():
			if err := caller.Err(); err != nil {
				return nil, nil, err
			}
			return nil, nil, &space.NotCachedError{Fetching: true}
		}
		defer func() { <-r.alone }()
	}
	if f, fi, err := r.o.Cache.Open(r.o.Space, id); err == nil {
		return f, fi, nil
	}
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	if err := r.fetchIDs(ctx, []string{id}); err != nil {
		if context.Cause(ctx) == errWaitOver {
			return nil, nil, &space.NotCachedError{Fetching: true}
		}
		return nil, nil, notCached(err)
	}
	f, fi, err := r.o.Cache.Open(r.o.Space, id)
	if err != nil {
		return nil, nil, notCached(err)
	}
	return f, fi, nil
}

// Cached reports whether the contents of the file at rel are in the cache.
func (r *Repo) Cached(rel string) bool {
	e, ok := r.lookup(rel)
	return ok && r.o.Cache.Has(r.o.Space, e.id)
}

// ensure fetches the contents by id and waits for them, up to space.FetchWait;
// later readers of the same file share the fetch, and the files asked for
// within batchWindow of each other (or while the space waits for a fetch slot)
// are fetched in one request. shared says the request had other files too.
func (r *Repo) ensure(ctx context.Context, id string, size int64) (shared bool, err error) {
	r.fmu.Lock()
	f := r.flights[id]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		r.flights[id] = f
		r.pending = append(r.pending, pendingFile{id, size})
		if !r.batching {
			r.batching = true
			go r.runBatch()
		}
	}
	r.fmu.Unlock()
	wait, waited := FetchWait(ctx, space.FetchWait)
	defer waited()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-f.done:
		if f.err != nil {
			return false, notCached(f.err)
		}
		return f.shared, nil
	case <-timer.C:
		return false, &space.NotCachedError{Fetching: true}
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// runBatch waits batchWindow, then for a fetch slot, takes what is pending by
// then (up to readBatch files and readBatchBytes) and fetches it in one
// request. What is left, or a later read, starts the next batch.
func (r *Repo) runBatch() {
	ctx, cancel := context.WithTimeout(r.ctx, batchLimit)
	defer cancel()
	t := time.NewTimer(batchWindow)
	select {
	case <-t.C:
	case <-ctx.Done():
		t.Stop()
	}
	done, err := r.slot(ctx)
	r.fmu.Lock()
	var ids []string
	var bytes int64
	n := 0
	for ; n < len(r.pending) && n < readBatch; n++ {
		if p := r.pending[n]; p.size > 0 {
			if n > 0 && bytes+p.size > readBatchBytes {
				break
			}
			bytes += p.size
		}
		ids = append(ids, r.pending[n].id)
	}
	r.pending = append(r.pending[:0:0], r.pending[n:]...)
	if len(r.pending) > 0 {
		go r.runBatch()
	} else {
		r.batching = false
	}
	r.fmu.Unlock()
	if len(ids) == 0 {
		if err == nil {
			done()
		}
		return
	}
	// A flight is ended once: early by fetchHeld for a file it has cached
	// already, or here when the request is over.
	var endMu sync.Mutex
	ended := map[string]bool{}
	end := func(id string, err error) {
		endMu.Lock()
		if ended[id] {
			endMu.Unlock()
			return
		}
		ended[id] = true
		endMu.Unlock()
		r.fmu.Lock()
		f := r.flights[id]
		delete(r.flights, id)
		r.fmu.Unlock()
		f.shared = len(ids) > 1
		f.err = err
		close(f.done)
	}
	var errs map[string]error
	if err == nil {
		errs = r.fetchHeld(ctx, ids, end)
		done()
	}
	for _, id := range ids {
		if err != nil {
			end(id, err)
		} else {
			end(id, errs[id])
		}
	}
}

// slot waits for a fetch to be allowed: one of the space's, then one of the
// server's. The answer gives them back.
func (r *Repo) slot(ctx context.Context) (func(), error) {
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.ctx.Done():
		return nil, errClosed()
	}
	select {
	case fetchSlots <- struct{}{}:
	case <-ctx.Done():
		<-r.slots
		return nil, ctx.Err()
	}
	return func() { <-fetchSlots; <-r.slots }, nil
}

// fetchIDs fetches these contents in one request into a scratch repository
// and copies them into the cache. The answer is the first file's error (in the
// order of ids) when some could not be had; the others are cached.
func (r *Repo) fetchIDs(ctx context.Context, ids []string) error {
	done, err := r.slot(ctx)
	if err != nil {
		return err
	}
	defer done()
	errs := r.fetchHeld(ctx, ids, nil)
	for _, id := range ids {
		if err := errs[id]; err != nil {
			return err
		}
	}
	return nil
}

// fetchHeld is fetchIDs for a caller that holds a slot: the error of each file
// that could not be had (none when the map is empty). A request the remote
// refuses for a reason that is not the network (a file whose contents are no
// longer on it) is split in two and each half asked again, so that one
// missing file does not fail the others: k missing files of n cost about
// 2k·log2(n) more requests, and none when nothing is missing. A request for
// several files that runs out of the time one request has (Options.NetTimeout,
// for all of them together) says nothing of the remote but that they are
// large or it is slow: they are asked for one at a time, each with that time
// of its own. Each of those is cached as soon as it arrives, and finish (when
// not nil) is told of it then, so that what was fetched is kept when the rest
// is not. A single file that runs out of the time fails only itself (it may be
// too large for it) and the others are still tried, so a dead remote costs one
// timeout per file, bounded by batchLimit; the state is offline unless some
// file of the request arrived.
func (r *Repo) fetchHeld(ctx context.Context, ids []string, finish func(id string, err error)) map[string]error {
	errs := map[string]error{}
	settled := map[string]bool{} // told to finish already
	all := func(err error) map[string]error {
		for _, id := range ids {
			if !settled[id] {
				errs[id] = err
			}
		}
		return errs
	}
	s, dir, err := r.newScratch(ctx)
	if err != nil {
		return all(err)
	}
	defer os.RemoveAll(dir)
	ok := false
	cache := func(id string) error {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(s.CatBlob(ctx, id, pw)) }()
		n, err := r.o.Cache.Put(r.o.Space, id, pr)
		pr.CloseWithError(err)
		if err == nil {
			r.Learn(id, n)
			ok = true
		}
		return err
	}
	timedOut := func(err error) bool { return errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil }
	oneByOne := false
	var get func(ids []string) error
	get = func(ids []string) error {
		err := s.FetchBlobs(ctx, ids)
		switch {
		case err == nil:
			if oneByOne && len(ids) == 1 {
				id := ids[0]
				if err := cache(id); err != nil {
					errs[id] = err
				}
				settled[id] = true
				if finish != nil {
					finish(id, errs[id])
				}
			}
			return nil
		case context.Cause(ctx) == errWaitOver:
			return errWaitOver // says nothing of the remote
		case len(ids) > 1 && timedOut(err):
			oneByOne = true
			for _, id := range ids {
				if err := get([]string{id}); err != nil {
					return err
				}
			}
			return nil
		case len(ids) == 1 && timedOut(err):
			errs[ids[0]] = r.fail(err) // the others may still come
			return nil
		case isNet(err) && !NotOurRef(err):
			return r.fail(err)
		case len(ids) == 1:
			errs[ids[0]] = err
			return nil
		}
		h := len(ids) / 2
		if err := get(ids[:h]); err != nil {
			return err
		}
		return get(ids[h:])
	}
	if err := get(ids); err != nil {
		all(err)
	}
	for _, id := range ids {
		if settled[id] || errs[id] != nil {
			continue
		}
		if err := cache(id); err != nil {
			errs[id] = err
		}
	}
	if ok {
		r.markOK()
	}
	for _, err := range errs {
		if context.Cause(ctx) == errWaitOver {
			break
		}
		r.failed(err)
		break
	}
	return errs
}

// --- writing ------------------------------------------------------------------------

// ErrNameTaken: the repository has a file at the path with other contents.
var ErrNameTaken = space.ErrExists

// ContentError: the file to put is not the one its ID says. Nothing was pushed.
type ContentError struct{ Rel string }

func (e *ContentError) Error() string {
	return "the contents of " + e.Rel + " are not those they were said to be"
}

// File is a file to put in the repository: Data is its contents, or Path the
// file they are in (the files of a move are not read into memory).
type File struct {
	Rel  string
	Data []byte
	Path string
	// ID is the content id when the caller knows it (Path files): the contents have to be
	// that (ContentError).
	ID   string
	Size int64
	// Upload says the file is an upload held in a file (Path) only until Put
	// returns, not one of a move: its contents go into the cache once pushed,
	// as the contents of an upload held in memory do.
	Upload bool
}

// Put commits the files to the repository and pushes them: one commit, on the
// latest state of the remote, tried again on top of a newer one when the push
// was not accepted. A file already there with the same contents is left as it
// is; with other contents the answer is ErrNameTaken and nothing is pushed.
// The answer is an *space.UnavailableError when the remote cannot be reached;
// nothing is then kept.
func (r *Repo) Put(ctx context.Context, files []File, author, committer gitstore.Identity, message string) error {
	if len(files) == 0 {
		return nil
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return errClosed()
	}
	for attempt := 0; attempt < 4; attempt++ {
		if _, _, err := r.refreshLocked(ctx, true); err != nil {
			return err
		}
		// Said before the push: what the repository holds is never less than
		// what is known of it.
		if r.o.OnFiles != nil {
			if err := r.o.OnFiles(true); err != nil {
				return err
			}
		}
		pushed, err := r.putOnce(ctx, files, author, committer, message)
		if err == nil {
			if !pushed {
				return nil
			}
			if _, _, err := r.refreshLocked(ctx, true); err != nil {
				// Pushed: the files are safe. The table catches up at the next refresh.
				r.log.Warn("could not refresh the attachment table after a push", "error", err)
			}
			return nil
		}
		if declined(err) {
			return &space.UnavailableError{Msg: "The attachment repository refused the files.", Err: err}
		}
		if gitstore.KindOf(err) == gitstore.KindRejected {
			continue // the remote moved: build it again on the new tip
		}
		return err
	}
	return &space.UnavailableError{Msg: "The attachment repository keeps changing; try again in a moment."}
}

// declined reports whether the host itself refused what was pushed (a file larger than it
// takes, a rule of its own): sending it again changes nothing.
func declined(err error) bool {
	var ge *gitstore.GitError
	return errors.As(err, &ge) && strings.Contains(strings.ToLower(ge.Stderr), "hook declined")
}

func (r *Repo) putOnce(ctx context.Context, files []File, author, committer gitstore.Identity, message string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	tip := r.Tip()
	s, dir, err := r.newScratch(ctx)
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	// What has to go: not the files that are there with the same contents.
	var paths []string
	var todo []File
	for _, f := range files {
		if !gitstore.AssetPath(f.Rel) {
			return false, fmt.Errorf("%w: %q is not a path an attachment can have", space.ErrNotFound, f.Rel)
		}
		id := f.ID
		if id == "" && f.Data != nil {
			id = gitstore.BlobID(f.Data)
		}
		if id == "" {
			return false, fmt.Errorf("the content id of %s is not known", f.Rel)
		}
		if e, ok := r.lookup(f.Rel); ok {
			if e.id == id {
				continue
			}
			return false, ErrNameTaken
		}
		todo = append(todo, f)
		paths = append(paths, "")
	}
	if len(todo) == 0 {
		return false, nil
	}
	for i := range todo {
		f := &todo[i]
		if f.Data != nil {
			p := filepath.Join(dir, ".data-"+strconv.Itoa(i))
			if err := os.WriteFile(p, f.Data, 0o600); err != nil {
				return false, err
			}
			paths[i] = p
		} else {
			fi, err := os.Lstat(f.Path)
			if err != nil || !fi.Mode().IsRegular() {
				return false, fmt.Errorf("%s is not a regular file", f.Rel)
			}
			paths[i] = f.Path
		}
	}
	ids, err := s.HashFiles(ctx, paths)
	if err != nil {
		return false, err
	}
	put := map[string]string{}
	for i, f := range todo {
		if f.ID != "" && f.ID != ids[i] {
			return false, &ContentError{Rel: f.Rel}
		}
		put[f.Rel] = ids[i]
	}
	if len(put) == 0 {
		return false, nil
	}
	if tip != "" {
		if err := s.SetHead(ctx, tip); err != nil {
			return false, err
		}
	}
	tree, _, err := s.EditTree(ctx, s.TreeOf(ctx, tip), gitstore.TreeEdit{Put: put})
	if err != nil {
		return false, err
	}
	commit, err := s.CommitTree(ctx, tree, tip, message, author, committer)
	if err != nil {
		return false, err
	}
	if err := s.Push(ctx, r.o.Branch); err != nil {
		if isNet(err) && gitstore.KindOf(err) != gitstore.KindRejected {
			return false, r.fail(err)
		}
		return false, err
	}
	// Under opMu: one push at a time records it.
	if !r.used.Load() {
		if r.o.OnUsed == nil {
			r.used.Store(true)
		} else if err := r.o.OnUsed(); err != nil {
			r.log.Warn("could not record that a file went to the attachment repository; it is tried again at the next push", "error", err)
		} else {
			r.used.Store(true)
		}
	}
	// What was uploaded is in the cache from the start.
	for i, f := range todo {
		if f.Data == nil {
			r.Learn(ids[i], f.Size)
		}
		switch {
		case f.Data != nil:
			r.Learn(ids[i], int64(len(f.Data)))
			if _, err := r.o.Cache.Put(r.o.Space, ids[i], bytesReader(f.Data)); err != nil {
				r.log.Warn("could not cache an uploaded attachment", "error", err)
			}
		case f.Upload && f.Path != "":
			if err := r.cacheFile(ids[i], f.Path); err != nil {
				r.log.Warn("could not cache an uploaded attachment", "error", err)
			}
		}
	}
	r.pushed(commit, put, nil)
	return true, nil
}

// Contains reports which of the files (path to content id) the table has with
// exactly those contents, after a refresh from the remote: what a move checks
// before the space's own copy is taken away.
// The check reads the tree of the commit the remote's branch is at, fetched
// just now, not the table: the table is kept up to date by differences and
// must not be what lets the space's own copy go.
func (r *Repo) Missing(ctx context.Context, want map[string]string) ([]string, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if _, _, err := r.refreshLocked(ctx, true); err != nil {
		return nil, err
	}
	have := map[string]string{}
	if tip := r.Tip(); tip != "" {
		if remote := r.meta.RemoteTip(ctx, r.o.Branch); remote != tip {
			return nil, fmt.Errorf("the attachment repository's branch is at %s, the table at %s", remote, tip)
		}
		es, err := r.meta.ListTree(ctx, tip)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			if e.Type == "blob" {
				have[e.Path] = e.ID
			}
		}
	}
	var miss []string
	for p, id := range want {
		if have[p] != id {
			miss = append(miss, p)
		}
	}
	sort.Strings(miss)
	return miss, nil
}

// Remove deletes the meta repository and the cached contents of the space: it
// is not the repository's remote that is touched, never.
func (r *Repo) Remove() error {
	r.Close()
	err := os.RemoveAll(r.o.Dir)
	if cerr := r.o.Cache.DropSpace(r.o.Space); err == nil {
		err = cerr
	}
	return err
}

// Rel converts the path of a file of the space (assets/<rest>) to the path in
// the repository; ok is false for a path outside assets/.
func Rel(p string) (string, bool) {
	rest, ok := strings.CutPrefix(path.Clean(p), space.AssetsDir+"/")
	return rest, ok && rest != ""
}

var _ = fs.ErrNotExist

// FetchAll fetches the contents of every file of the table that is not in the
// cache: a pinned space keeps all its attachments.
// They are fetched in batches of fetchBatch, one request each.
func (r *Repo) FetchAll(ctx context.Context) error {
	seen := map[string]bool{}
	var todo []string
	for _, id := range r.Files() {
		if !seen[id] && !r.o.Cache.Has(r.o.Space, id) {
			seen[id] = true
			todo = append(todo, id)
		}
	}
	sort.Strings(todo)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	for len(todo) > 0 {
		n := min(len(todo), fetchBatch)
		if err := r.fetchIDs(ctx, todo[:n]); err != nil {
			return err
		}
		todo = todo[n:]
	}
	return nil
}

// CheckClean says why the repository cannot be said to hold nothing that is
// not on its remote ("" when it can): an upload or a move is pushing right now,
// or a scratch repository of an earlier one is left. An error means the remote
// cannot be reached, so what is there cannot be checked. What is pushed is
// pushed before anything is answered, so nothing else can be waiting.
func (r *Repo) CheckClean(ctx context.Context) (string, error) {
	if !r.opMu.TryLock() {
		return "attachments are being pushed to its attachment repository", nil
	}
	defer r.opMu.Unlock()
	if es, err := os.ReadDir(r.scratchDir()); err == nil && len(es) > 0 {
		return "an upload to its attachment repository is not finished", nil
	}
	if _, _, err := r.refreshLocked(ctx, true); err != nil {
		return "", err
	}
	return "", nil
}

// cacheFile puts the file at path in the cache as id, read as a stream.
func (r *Repo) cacheFile(id, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := r.o.Cache.Put(r.o.Space, id, f)
	if err == nil {
		r.Learn(id, n)
	}
	return err
}

// NotOurRef reports whether a fetch failed because the remote no longer has
// what was asked for.
func NotOurRef(err error) bool {
	var ge *gitstore.GitError
	return errors.As(err, &ge) && strings.Contains(ge.Stderr, "not our ref")
}
