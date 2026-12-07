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
// in the cache itself.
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
	"sort"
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
	// Verify says whether the file at p has the content id id and size bytes;
	// nil reads it and hashes it as Git does. It is a hook for tests.
	Verify func(p, id string, size int64) bool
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
	c := &Cache{dir: o.Dir, budget: o.Budget, pinned: o.Pinned, now: o.Now, verify: o.Verify,
		space: map[string]int64{}, unchecked: map[string]*check{}, done: make(chan struct{})}
	if c.now == nil {
		c.now = time.Now
	}
	if c.verify == nil {
		c.verify = matches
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
	return space != "" && !strings.ContainsAny(space, `/\`) && space != "." && space != ".."
}

// Open opens the cached file for reading. fs.ErrNotExist when it is not there.
// A read moves the file to the front of the queue (at most once an hour).
func (c *Cache) Open(space, id string) (*os.File, fs.FileInfo, error) {
	if !okSpace(space) || !ValidID(id) {
		return nil, nil, fs.ErrNotExist
	}
	p := c.path(space, id)
	c.ensure(p) // a file not checked yet is, before it is served
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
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
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

// Size is the size of the cached file, without counting as a read and without
// checking its contents; false when it is not there.
func (c *Cache) Size(space, id string) (int64, bool) {
	if !okSpace(space) || !ValidID(id) {
		return 0, false
	}
	fi, err := os.Lstat(c.path(space, id))
	if err != nil || !fi.Mode().IsRegular() {
		return 0, false
	}
	return fi.Size(), true
}

// Put stores what r reads as the file id of the space: written beside its
// place and renamed into it, so a reader sees all of it or none. It returns the
// size. A file that is there already is replaced by the same bytes.
func (c *Cache) Put(space, id string, r io.Reader) (int64, error) {
	if !okSpace(space) || !ValidID(id) {
		return 0, fmt.Errorf("not a cache entry: %q %q", space, id)
	}
	dir := filepath.Join(c.dir, space)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(tmp, r)
	if err == nil {
		// On the disk before it has its name: a crash never leaves a file
		// under a content id that is not all there.
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	p := c.path(space, id)
	c.mu.Lock()
	var old int64
	if fi, err := os.Lstat(p); err == nil {
		old = fi.Size()
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		c.mu.Unlock()
		os.Remove(tmp.Name())
		return 0, err
	}
	delete(c.unchecked, p) // the server wrote it: nothing to check
	c.space[space] += n - old
	c.total += n - old
	c.mu.Unlock()
	c.Trim()
	return n, nil
}

// counted is what counts against the budget: the files of the spaces that are
// not pinned. Callers hold c.mu.
func (c *Cache) counted() int64 {
	n := c.total
	if c.pinned != nil {
		for sp, b := range c.space {
			if c.pinned(sp) {
				n -= b
			}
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

// DropSpace removes every file of a space (it was evicted, or deleted).
func (c *Cache) DropSpace(space string) error {
	if !okSpace(space) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.RemoveAll(filepath.Join(c.dir, space)); err != nil {
		return err
	}
	c.total -= c.space[space]
	delete(c.space, space)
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
	if c.counted() <= limit {
		c.mu.Unlock()
		return
	}
	defer c.mu.Unlock()
	var all []entry
	for sp := range c.space {
		if c.pinned != nil && c.pinned(sp) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(c.dir, sp))
		if err != nil {
			continue
		}
		for _, f := range files {
			if !ValidID(f.Name()) {
				continue
			}
			if fi, err := f.Info(); err == nil && fi.Mode().IsRegular() {
				all = append(all, entry{sp, f.Name(), fi.Size(), fi.ModTime()})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mtime.Before(all[j].mtime) })
	target := int64(float64(limit) * trimTo)
	for _, e := range all {
		if c.counted() <= target {
			break
		}
		if err := os.Remove(c.path(e.space, e.id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		c.space[e.space] -= e.size
		c.total -= e.size
	}
}
