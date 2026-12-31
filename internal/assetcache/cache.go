// Package assetcache is the server's cache of the contents of attachments that
// live in an attachment repository (milestone 3.1, docs/api.md "The attachment
// cache"): DATA/assetcache/<space>/<content id>, one file each, named by the
// content id Git gave the file, so the same file is stored once however many
// times it is referred to.
//
// All spaces share one budget. When it is exceeded the files read least
// recently go first. A file's modification time is its last read (changed at
// most once an hour), so the order survives a restart without a database; the
// total is kept in memory and is exact, because the server writes every file
// in the cache itself: room is made before a file takes its place, so the cache
// is never over its budget. What it does not keep is in hold.go.
package assetcache

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// TouchEvery is the shortest time between two changes of a file's modification
// time by reads.
const TouchEvery = time.Hour

// trimTo is the share of the budget a trim leaves in use, so that a cache that
// is full does not walk its files for every file it adds.
const trimTo = 0.9

var idRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ValidID reports whether id is a Git object id.
func ValidID(id string) bool { return idRe.MatchString(id) }

// CheckWorkers is how many files the check that follows Open reads at once.
const CheckWorkers = 2

// Cache is safe for concurrent use.
type Cache struct {
	o      Options
	dir    string
	budget func() int64
	// Pinned says that a space keeps all its files: they are never removed and
	// do not count against the budget.
	pinned func(space string) bool
	now    func() time.Time
	verify func(p, id string, size int64) bool

	mu    sync.Mutex
	total int64
	space map[string]int64
	// unchecked is the files found at Open whose contents have not been read
	// yet (keyed by path); a file in it is read before it is served.
	unchecked map[string]*check
	done      chan struct{} // closed when the check that follows Open is over

	// The temporary files (hold.go), by path; what is being written, and the
	// room asked for it; the files written a moment ago.
	held              map[string]heldFile
	writing, promised int64
	fresh             map[string]time.Time

	// kept counts the KeepAll of each space.
	kmu  sync.Mutex
	kept map[string]int

	// When Sweep last looked at every file, and for which rule and budget.
	swept       time.Time
	sweptFor    Rule
	sweptBudget int64
}

// check is one file's pending check: done is closed when it has been made.
type check struct {
	running bool
	done    chan struct{}
}

// Options configures Open.
type Options struct {
	Dir string
	// Budget is the most the files of the spaces that are not pinned may take
	// together; read at every trim, so that it can be changed while running.
	Budget func() int64
	Pinned func(space string) bool
	Now    func() time.Time
	// Rule is what is kept, read at each use; nil: every file that fits.
	Rule func() Rule
	// Room says whether the disk has room for a file that will have file bytes,
	// more being what all the files being written still need; nil: always.
	Room func(file, more int64) bool
	// Verify says whether the file at p has the content id id and size bytes;
	// nil reads it and hashes it as Git does. It is a hook for tests.
	Verify func(p, id string, size int64) bool
	// Needed are files that may be the only copy there is, by space and id: they are
	// not removed. It is asked only when something is about to be removed.
	// Where that cannot be told (false), nothing is removed.
	Needed func() (map[string]map[string]bool, bool)
}

// Open prepares the directory and counts what is in it by size (once: the
// total is kept in memory from then on), and returns at once. Files a crash
// left half written are removed. The contents of the files found are read in
// the background, a few at a time, and a file whose contents are not the ones
// its name says is removed (a write the disk lost part of is never served):
// until its turn, a file is read when it is first asked for (Open, Has), before
// it is served, so a damaged one never is. Until the check is over (Wait), the
// totals include files not yet checked.
func Open(o Options) (*Cache, error) {
	if o.Dir == "" {
		return nil, errors.New("the directory of the attachment cache is not given")
	}
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return nil, err
	}
	c := &Cache{o: o, held: map[string]heldFile{}, fresh: map[string]time.Time{}, dir: o.Dir, budget: o.Budget, kept: map[string]int{}, now: o.Now, verify: o.Verify,
		space: map[string]int64{}, unchecked: map[string]*check{}, done: make(chan struct{})}
	c.pinned = func(space string) bool { return c.isKept(space) || o.Pinned != nil && o.Pinned(space) }
	if c.now == nil {
		c.now = time.Now
	}
	if c.verify == nil {
		c.verify = matches
	}
	// Temporary files are nobody's after a start.
	if err := os.RemoveAll(filepath.Join(o.Dir, heldDir)); err != nil {
		return nil, err
	}
	spaces, err := os.ReadDir(o.Dir)
	if err != nil {
		return nil, err
	}
	var todo []string
	for _, sp := range spaces {
		if !sp.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(o.Dir, sp.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			p := filepath.Join(o.Dir, sp.Name(), f.Name())
			if !ValidID(f.Name()) {
				os.RemoveAll(p) // a write that was cut short
				continue
			}
			fi, err := f.Info()
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			c.space[sp.Name()] += fi.Size()
			c.total += fi.Size()
			c.unchecked[p] = &check{done: make(chan struct{})}
			todo = append(todo, p)
		}
	}
	go c.checkAll(todo)
	return c, nil
}

// checkAll reads the files found at Open, CheckWorkers at a time.
func (c *Cache) checkAll(todo []string) {
	defer close(c.done)
	var wg sync.WaitGroup
	ch := make(chan string)
	for i := 0; i < CheckWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range ch {
				c.ensure(p)
			}
		}()
	}
	for _, p := range todo {
		ch <- p
	}
	close(ch)
	wg.Wait()
}

// Wait returns when every file found at Open has been checked.
func (c *Cache) Wait() { <-c.done }

// ensure makes sure the file at p has been checked, checking it (and removing
// it if it is damaged) when no one else is; it returns when that is done.
func (c *Cache) ensure(p string) {
	c.mu.Lock()
	k := c.unchecked[p]
	if k == nil {
		c.mu.Unlock()
		return
	}
	if k.running {
		c.mu.Unlock()
		<-k.done
		return
	}
	k.running = true
	c.mu.Unlock()
	good := true // a file that is not there has nothing to serve
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
		good = c.verify(p, filepath.Base(p), fi.Size())
	}
	c.mu.Lock()
	// A file put since (Put forgets the check) is the server's own and stays.
	if c.unchecked[p] == k {
		if !good {
			if fi, err := os.Lstat(p); err == nil && os.Remove(p) == nil {
				sp := filepath.Base(filepath.Dir(p))
				c.space[sp] -= fi.Size()
				c.total -= fi.Size()
			}
		}
		delete(c.unchecked, p)
	}
	c.mu.Unlock()
	close(k.done)
}

// matches reports whether the file at p, of size bytes, has the content id id
// (Git's: SHA-1 of 40 digits or SHA-256 of 64, over a "blob <size>" header
// and the contents).
func matches(p, id string, size int64) bool {
	var h hash.Hash
	if len(id) == 64 {
		h = sha256.New()
	} else {
		h = sha1.New()
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	fmt.Fprintf(h, "blob %d\x00", size)
	if n, err := io.Copy(h, f); err != nil || n != size {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == id
}

func (c *Cache) path(space, id string) string { return filepath.Join(c.dir, space, id) }

func okSpace(space string) bool {
	return space != "" && !strings.ContainsAny(space, `/\`) && space[0] != '.'
}

// IDs are the contents of the space the cache has, for a caller that does not know
// their ids.
func (c *Cache) IDs(space string) []string {
	if !okSpace(space) {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(c.dir, space))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && ValidID(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// Open opens the cached or temporary file for reading. fs.ErrNotExist when it is not there.
// A read moves the file to the front of the queue (at most once an hour).
func (c *Cache) Open(space, id string) (*os.File, fs.FileInfo, error) {
	if !okSpace(space) || !ValidID(id) {
		return nil, nil, fs.ErrNotExist
	}
	p := c.path(space, id)
	c.ensure(p) // a file not checked yet is, before it is served
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return c.openHeld(space, id)
	}
	if err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	delete(c.fresh, p)
	c.mu.Unlock()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = fs.ErrNotExist
		}
		return nil, nil, err
	}
	if now := c.now(); now.Sub(fi.ModTime()) > TouchEvery {
		_ = os.Chtimes(p, now, now)
	}
	return f, fi, nil
}

// Has reports whether the file is cached, without counting as a read.
func (c *Cache) Has(space, id string) bool {
	if !okSpace(space) || !ValidID(id) {
		return false
	}
	p := c.path(space, id)
	c.ensure(p)
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
		return true
	}
	_, ok := c.heldSize(space, id)
	return ok
}

// Size is the size of the cached file, without counting as a read and without
// checking its contents; false when it is not there.
func (c *Cache) Size(space, id string) (int64, bool) {
	if !okSpace(space) || !ValidID(id) {
		return 0, false
	}
	fi, err := os.Lstat(c.path(space, id))
	if err != nil || !fi.Mode().IsRegular() {
		return c.heldSize(space, id)
	}
	return fi.Size(), true
}

// counted is what counts against the budget: the files of the spaces that are
// not pinned. Callers hold c.mu.
func (c *Cache) counted() int64 {
	n := c.total
	for sp, b := range c.space {
		if c.pinned(sp) {
			n -= b
		}
	}
	return n
}

// Total is the bytes of all files; SpaceBytes those of one space.
func (c *Cache) Total() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// Counted is the bytes that count against the budget.
func (c *Cache) Counted() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counted()
}

// SpaceBytes is what the files of the space take.
func (c *Cache) SpaceBytes(space string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.space[space]
}

// Spaces is a copy of the bytes each space takes, from memory.
func (c *Cache) Spaces() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.space))
	for sp, b := range c.space {
		if b > 0 {
			out[sp] = b
		}
	}
	return out
}

// Budget is the limit now.
func (c *Cache) Budget() int64 {
	if c.budget == nil {
		return 0
	}
	return c.budget()
}

// needed asks which files are not to be removed; false: that cannot be told. Callers
// do not hold c.mu.
func (c *Cache) needed() (map[string]map[string]bool, bool) {
	if c.o.Needed == nil {
		return nil, true
	}
	return c.o.Needed()
}

// DropSpace removes every file of a space (it was evicted, or deleted), but those that
// are needed.
func (c *Cache) DropSpace(space string) error {
	if !okSpace(space) {
		return nil
	}
	all, known := c.needed()
	if !known {
		return nil
	}
	needed := all[space]
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(needed) > 0 {
		c.dropHeld(space, needed)
		for _, e := range c.entriesOf([]string{space}) {
			if !needed[e.id] {
				c.remove(e)
			}
		}
		return nil
	}
	if err := os.RemoveAll(filepath.Join(c.dir, space)); err != nil {
		return err
	}
	c.dropHeld(space, nil)
	c.total -= c.space[space]
	delete(c.space, space)
	for p := range c.fresh {
		if filepath.Dir(p) == filepath.Join(c.dir, space) {
			delete(c.fresh, p)
		}
	}
	for p := range c.unchecked {
		if filepath.Dir(p) == filepath.Join(c.dir, space) {
			delete(c.unchecked, p)
		}
	}
	return nil
}

type entry struct {
	space, id string
	size      int64
	mtime     time.Time
}

// Trim removes the files read least recently until what counts is within the
// budget (a little under it, see trimTo). Files of pinned spaces stay.
func (c *Cache) Trim() {
	if c.budget == nil {
		return
	}
	limit := c.budget()
	if limit <= 0 {
		return
	}
	c.mu.Lock()
	over := c.counted() > limit
	c.mu.Unlock()
	if !over {
		return
	}
	needed, known := c.needed()
	if !known {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	target := int64(float64(limit) * trimTo)
	for _, e := range c.entries() {
		if c.counted() <= target {
			break
		}
		if !needed[e.space][e.id] {
			c.remove(e)
		}
	}
}
