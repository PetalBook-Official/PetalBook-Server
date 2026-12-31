package assetcache

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// What the cache keeps, and the temporary files of what it does not keep: a
// file that somebody waits for can always be read, also with a cache too small
// for it or none. Temporary files are not part of the cache: they do not count
// against its budget, they need room on the disk, and they go HeldFor after
// their last read.

// What the cache keeps (Rule.Mode).
const (
	ModeSmall = "small" // files up to MaxFile, and an eighth of the budget
	ModeAll   = "all"   // every file that fits
	ModeNone  = "none"  // nothing
)

// Rule says what is kept. The zero value keeps every file that fits.
type Rule struct {
	Mode    string
	MaxFile int64
	// Days is how long a file stays without being read; 0: as long as there is room.
	Days int
}

// HeldFor is how long a temporary file stays after its last read.
const HeldFor = 10 * time.Minute

const (
	// heldDir is the folder of the temporary files, beside those of the spaces.
	heldDir = ".held"
	// roomStep is how many bytes of a file whose size is not known are asked
	// room for at a time.
	roomStep = 4 << 20
	// freshFor is how long a file just written is spared when room is made for
	// another: whoever asked for it is about to open it.
	freshFor = time.Minute
)

// ErrNoRoom: the disk has no room for a temporary file.
var ErrNoRoom = errors.New("there is no room on the disk to hold the file")

type heldFile struct {
	size int64
	last time.Time
	read bool // somebody has opened it
}

func (c *Cache) rule() Rule {
	if c.o.Rule == nil {
		return Rule{Mode: ModeAll}
	}
	return c.o.Rule()
}

// Small reports whether a file of size bytes is a small one: up to the size of
// the rule and an eighth of the budget, whatever the mode.
func (c *Cache) Small(size int64) bool {
	limit := c.rule().MaxFile
	if b := c.Budget(); b > 0 {
		limit = min(limit, b/8)
	}
	return size <= limit
}

// Keeps reports whether the cache keeps a file of size bytes of the space.
func (c *Cache) Keeps(space string, size int64) bool {
	if c.pinned(space) {
		return true
	}
	if b := c.Budget(); b > 0 && size > b {
		return false
	}
	switch c.rule().Mode {
	case ModeNone:
		return false
	case ModeSmall:
		return c.Small(size)
	}
	return true
}

// KeepAll makes the space keep every file that is fetched, as a pinned space
// does, whatever the rule and the budget say, until the function it returns is
// called: for work that reads all the files more than once and must not fetch
// them again (a move to the server). What the rule does not keep goes at the
// next Sweep after that.
func (c *Cache) KeepAll(space string) (end func()) {
	c.kmu.Lock()
	c.kept[space]++
	c.kmu.Unlock()
	return sync.OnceFunc(func() {
		c.kmu.Lock()
		if c.kept[space]--; c.kept[space] <= 0 {
			delete(c.kept, space)
		}
		c.kmu.Unlock()
		c.mu.Lock()
		c.swept = time.Time{}
		c.mu.Unlock()
		c.Trim()
	})
}

func (c *Cache) isKept(space string) bool {
	c.kmu.Lock()
	defer c.kmu.Unlock()
	return c.kept[space] > 0
}

// spaceOf is the space of the temporary file at p.
func spaceOf(p string) string { return filepath.Base(filepath.Dir(p)) }

// Hold is a file on its way to the disk.
type Hold struct {
	c         *Cache
	space, id string
	f         *os.File
	n         int64 // written
	promised  int64 // room asked for and not written yet
	over      bool
}

// Hold begins a file of the space of size bytes, or -1 when that is not known,
// for which there must be room. The caller writes it and ends it with Commit
// or Abort.
func (c *Cache) Hold(space, id string, size int64) (*Hold, error) {
	if !okSpace(space) || !ValidID(id) {
		return nil, errors.New("not a cache entry")
	}
	h := &Hold{c: c, space: space, id: id}
	if err := h.room(max(size, 1)); err != nil {
		return nil, err
	}
	dir := filepath.Join(c.dir, heldDir, space)
	err := os.MkdirAll(dir, 0o755)
	if err == nil {
		h.f, err = os.CreateTemp(dir, ".tmp-")
	}
	if err != nil {
		h.release()
		return nil, err
	}
	return h, nil
}

// room asks for n more bytes.
func (h *Hold) room(n int64) error {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.c.o.Room != nil {
		for !h.c.o.Room(h.n+h.promised+n, h.c.promised+n) {
			if !h.c.giveWay() {
				return ErrNoRoom
			}
		}
	}
	h.c.promised += n
	h.promised += n
	return nil
}

// giveWay removes the temporary file read longest ago; false when there is
// none. One that was just written and not read yet is spared: whoever asked for
// it is about to open it. Callers hold c.mu.
func (c *Cache) giveWay() bool {
	now, old := c.now(), ""
	for p, h := range c.held {
		if !h.read && now.Sub(h.last) < freshFor || c.isKept(spaceOf(p)) {
			continue
		}
		if old == "" || h.last.Before(c.held[old].last) {
			old = p
		}
	}
	if old == "" {
		return false
	}
	os.Remove(old)
	delete(c.held, old)
	return true
}

func (h *Hold) release() {
	h.c.mu.Lock()
	h.c.promised -= h.promised
	h.c.mu.Unlock()
	h.promised = 0
}

// File is the file being written: a reader may read what Write has written.
// It stays readable after Commit, until it is closed (Commit does not close it).
func (h *Hold) File() *os.File { return h.f }

func (h *Hold) Write(p []byte) (int, error) {
	if need := int64(len(p)) - h.promised; need > 0 {
		if err := h.room(max(need, roomStep)); err != nil {
			return 0, err
		}
	}
	n, err := h.f.Write(p)
	h.n += int64(n)
	h.promised -= int64(n)
	h.c.mu.Lock()
	h.c.promised -= int64(n)
	h.c.writing += int64(n)
	h.c.mu.Unlock()
	return n, err
}

// end gives back what the file was counted for while it was written.
func (h *Hold) end() {
	h.release()
	h.c.mu.Lock()
	h.c.writing -= h.n
	h.c.mu.Unlock()
}

// Abort closes the file and takes it away. Nothing happens after Commit.
func (h *Hold) Abort() {
	if !h.over {
		h.f.Close()
	}
	h.Drop()
}

// Drop takes the file away and leaves File open for who still reads it.
// Nothing happens after Commit.
func (h *Hold) Drop() {
	if h.over {
		return
	}
	h.over = true
	os.Remove(h.f.Name())
	h.end()
}

// Commit puts the file in its place, the cache's when the cache keeps it. The
// file stays open (File).
func (h *Hold) Commit() error {
	if h.over {
		return errors.New("the file is over")
	}
	c := h.c
	keep := c.Keeps(h.space, h.n)
	if keep {
		// On the disk before it has its name: a crash never leaves a file
		// under a content id that is not all there.
		if err := h.f.Sync(); err != nil {
			h.Abort()
			return err
		}
	}
	h.over = true
	defer h.end()
	tmp := h.f.Name()
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.path(h.space, h.id)
	var old int64
	if fi, err := os.Lstat(p); err == nil {
		old = fi.Size()
	}
	if keep && c.makeRoom(h.space, h.id, h.n-old) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			os.Remove(tmp)
			return err
		}
		now := c.now()
		_ = os.Chtimes(p, now, now)
		delete(c.unchecked, p) // the server wrote it: nothing to check
		c.fresh[p] = now
		c.space[h.space] += h.n - old
		c.total += h.n - old
		return nil
	}
	hp := c.heldPath(h.space, h.id)
	if err := os.Rename(tmp, hp); err != nil {
		os.Remove(tmp)
		return err
	}
	c.held[hp] = heldFile{size: h.n, last: c.now()}
	return nil
}

func (c *Cache) heldPath(space, id string) string { return filepath.Join(c.dir, heldDir, space, id) }

// openHeld opens a temporary file, which then stays for HeldFor again.
func (c *Cache) openHeld(space, id string) (*os.File, fs.FileInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.heldPath(space, id)
	h, ok := c.held[p]
	if !ok {
		return nil, nil, fs.ErrNotExist
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	h.last, h.read = c.now(), true
	c.held[p] = h
	return f, fi, nil
}

func (c *Cache) heldSize(space, id string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.held[c.heldPath(space, id)]
	return h.size, ok
}

// HeldBytes is what the temporary files take, those being written included.
func (c *Cache) HeldBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.writing
	for _, h := range c.held {
		n += h.size
	}
	return n
}

// dropHeld removes the temporary files of a space, but those needed. Callers hold c.mu.
func (c *Cache) dropHeld(space string, needed map[string]bool) {
	for p := range c.held {
		if filepath.Dir(p) == filepath.Join(c.dir, heldDir, space) && !needed[filepath.Base(p)] {
			os.Remove(p)
			delete(c.held, p)
		}
	}
}

// makeRoom removes the files read least recently until need more bytes of the
// space fit the budget; false, with nothing removed, when that cannot be done.
// Callers hold c.mu.
func (c *Cache) makeRoom(space, id string, need int64) bool {
	limit := c.Budget()
	if limit <= 0 || c.pinned(space) || c.counted()+need <= limit {
		return true
	}
	now := c.now()
	for p, at := range c.fresh {
		if now.Sub(at) >= freshFor {
			delete(c.fresh, p)
		}
	}
	var all []entry
	var may int64
	for _, e := range c.entries() {
		p := c.path(e.space, e.id)
		if _, fresh := c.fresh[p]; fresh || e.space == space && e.id == id {
			continue
		}
		all = append(all, e)
		may += e.size
	}
	if c.counted()-may+need > limit {
		return false
	}
	target := int64(float64(limit) * trimTo)
	for _, e := range all {
		if c.counted()+need <= target {
			break
		}
		c.remove(e)
	}
	return c.counted()+need <= limit
}

// entries are the files that may be removed, the one read least recently
// first. Callers hold c.mu.
func (c *Cache) entries() []entry { return c.entriesOf(c.unpinned()) }

// unpinned are the spaces whose files may be removed. Callers hold c.mu.
func (c *Cache) unpinned() []string {
	var out []string
	for sp := range c.space {
		if !c.pinned(sp) {
			out = append(out, sp)
		}
	}
	return out
}

// entriesOf is entries for some spaces; it needs no lock.
func (c *Cache) entriesOf(spaces []string) []entry {
	var all []entry
	for _, sp := range spaces {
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
	return all
}

// remove takes a file out of the cache. Callers hold c.mu.
func (c *Cache) remove(e entry) {
	p := c.path(e.space, e.id)
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	delete(c.fresh, p)
	delete(c.unchecked, p)
	c.space[e.space] -= e.size
	c.total -= e.size
}

// sweepEvery is how often Sweep looks at every file of the cache while the rule
// stays the same: days are counted, not minutes.
const sweepEvery = time.Hour

// Sweep removes the temporary files whose time is over, and the files of the
// cache that were not read for the days of the rule or that it no longer
// keeps, and brings the cache under its budget. The server runs it every
// minute. The files are looked at without the lock, which every read needs.
func (c *Cache) Sweep() {
	rule, budget, now := c.rule(), c.Budget(), c.now()
	needed, known := c.needed()
	if !known {
		return
	}
	c.mu.Lock()
	for p, h := range c.held {
		if now.Sub(h.last) >= HeldFor && !c.isKept(spaceOf(p)) && !needed[spaceOf(p)][filepath.Base(p)] {
			os.Remove(p)
			delete(c.held, p)
		}
	}
	for p, at := range c.fresh {
		if now.Sub(at) >= freshFor {
			delete(c.fresh, p)
		}
	}
	due := c.swept.IsZero() || c.sweptFor != rule || c.sweptBudget != budget || now.Sub(c.swept) >= sweepEvery
	if due {
		c.swept, c.sweptFor, c.sweptBudget = now, rule, budget
	}
	spaces := c.unpinned()
	c.mu.Unlock()
	if due {
		over := func(e entry) bool {
			if needed[e.space][e.id] {
				return false
			}
			return rule.Days > 0 && now.Sub(e.mtime) >= time.Duration(rule.Days)*24*time.Hour || !c.Keeps(e.space, e.size)
		}
		for _, e := range c.entriesOf(spaces) {
			if over(e) {
				c.removeIf(e, over)
			}
		}
	}
	c.Trim()
}

// removeIf takes a file out of the cache if it is still what over was asked
// about: it may have been read, or written again, since it was looked at.
func (c *Cache) removeIf(e entry, over func(entry) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.path(e.space, e.id)
	fi, err := os.Lstat(p)
	if _, fresh := c.fresh[p]; err != nil || fresh {
		return
	}
	if e.size, e.mtime = fi.Size(), fi.ModTime(); over(e) {
		c.remove(e)
	}
}

// Put stores what r reads as the file id of the space, where the rule says: in
// the cache or, when it does not keep the file, in a temporary file. A reader
// sees all of it or none. It returns the size.
func (c *Cache) Put(space, id string, r io.Reader) (int64, error) {
	h, err := c.Hold(space, id, -1)
	if err != nil {
		return 0, err
	}
	defer h.f.Close()
	if _, err := io.CopyBuffer(struct{ io.Writer }{h}, struct{ io.Reader }{r}, make([]byte, 64<<10)); err != nil {
		h.Abort()
		return 0, err
	}
	n := h.n
	return n, h.Commit()
}
