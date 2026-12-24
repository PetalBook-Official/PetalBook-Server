package assetcache

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// onDisk is what the files below dir take, by whether they are temporary.
func onDisk(t *testing.T, dir string) (kept, held int64) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return nil
		}
		if rel, _ := filepath.Rel(dir, p); filepath.HasPrefix(rel, heldDir) {
			held += fi.Size()
		} else {
			kept += fi.Size()
		}
		return nil
	})
	return
}

func readAll(t *testing.T, c *Cache, id string) []byte {
	t.Helper()
	f, _, err := c.Open("s", id)
	if err != nil {
		t.Fatalf("open %s: %v", id, err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	return b
}

// What the cache does not keep is still there to be read, in a temporary file
// that goes ten minutes after the last read.
func TestWhatIsNotKeptIsHeldForAWhile(t *testing.T) {
	for name, r := range map[string]Rule{"too large": {Mode: ModeSmall, MaxFile: 100}, "an eighth": {Mode: ModeSmall, MaxFile: 1 << 20}, "nothing": {Mode: ModeNone, MaxFile: 1 << 20}, "over the cap": {Mode: ModeAll}} {
		t.Run(name, func(t *testing.T) {
			clk := &clock{t: time.Now()}
			dir := t.TempDir()
			c, err := Open(Options{Dir: dir, Budget: func() int64 { return 1000 }, Rule: func() Rule { return r }, Now: clk.now})
			if err != nil {
				t.Fatal(err)
			}
			id, data := blob('a', 1200)
			if _, err := c.Put("s", id, bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			if c.Total() != 0 || c.HeldBytes() != 1200 {
				t.Fatalf("total %d held %d", c.Total(), c.HeldBytes())
			}
			clk.add(8 * time.Minute)
			c.Sweep()
			if !bytes.Equal(readAll(t, c, id), data) {
				t.Fatal("other contents")
			}
			clk.add(8 * time.Minute) // since the read
			c.Sweep()
			if n, ok := c.Size("s", id); !ok || n != 1200 {
				t.Fatal("gone before its time")
			}
			clk.add(3 * time.Minute)
			c.Sweep()
			if kept, held := onDisk(t, dir); c.Has("s", id) || kept+held != 0 || c.HeldBytes() != 0 {
				t.Fatalf("still there: %d %d", kept, held)
			}
		})
	}
}

func TestSmallFilesAreKeptByTheSmallerOfTheSizeAndAnEighth(t *testing.T) {
	budget := int64(16 << 20)
	c, _ := Open(Options{Dir: t.TempDir(), Budget: func() int64 { return budget }, Rule: func() Rule { return Rule{Mode: ModeSmall, MaxFile: 5 << 20} }})
	if !c.Keeps("s", 2<<20) || c.Keeps("s", 2<<20+1) {
		t.Fatal("an eighth of 16 MiB is 2 MiB")
	}
	budget = 1 << 30
	if !c.Keeps("s", 5<<20) || c.Keeps("s", 5<<20+1) {
		t.Fatal("the size set by the administrator")
	}
}

// Writers at the same time never take the cache over its cap, not for a
// moment, and what they wrote can all be read.
func TestTheCapHoldsWithWritersAtOnce(t *testing.T) {
	dir := t.TempDir()
	c, _ := Open(Options{Dir: dir, Budget: func() int64 { return 1000 }, Rule: func() Rule { return Rule{Mode: ModeSmall, MaxFile: 1000} }})
	stop, seen := make(chan struct{}), make(chan int64, 1)
	go func() {
		var most int64
		for {
			select {
			case <-stop:
				seen <- most
				return
			default:
				kept, _ := onDisk(t, dir)
				most = max(most, kept, c.Total())
			}
		}
	}()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, data := blob(byte('A'+i), 100)
			if _, err := c.Put("s", id, bytes.NewReader(data)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for i := 0; i < 50; i++ {
		id, data := blob(byte('A'+i), 100)
		if !bytes.Equal(readAll(t, c, id), data) {
			t.Fatal("other contents")
		}
	}
	close(stop)
	if most := <-seen; most > 1000 {
		t.Fatalf("the cache held %d", most)
	}
}

func TestAFileNotReadForItsDaysLeaves(t *testing.T) {
	clk := &clock{t: time.Now()}
	r := Rule{Mode: ModeSmall, MaxFile: 100, Days: 7}
	c, _ := Open(Options{Dir: t.TempDir(), Budget: func() int64 { return 1000 }, Rule: func() Rule { return r }, Now: clk.now,
		Pinned: func(s string) bool { return s == "pinned" }})
	a, da := blob('a', 50)
	b, db := blob('b', 50)
	c.Put("s", a, bytes.NewReader(da))
	c.Put("s", b, bytes.NewReader(db))
	c.Put("pinned", a, bytes.NewReader(da))
	clk.add(6 * 24 * time.Hour)
	readAll(t, c, a)
	clk.add(2 * 24 * time.Hour)
	c.Sweep()
	if !c.Has("s", a) || c.Has("s", b) || !c.Has("pinned", a) {
		t.Fatalf("a %v b %v pinned %v", c.Has("s", a), c.Has("s", b), c.Has("pinned", a))
	}
	// A rule that no longer keeps the file takes it out as well.
	r.Mode = ModeNone
	c.Sweep()
	if c.Has("s", a) || !c.Has("pinned", a) || c.Total() != 50 {
		t.Fatal("kept against the rule")
	}
}

func TestNoRoomForATemporaryFile(t *testing.T) {
	room := int64(500)
	dir := t.TempDir()
	c, _ := Open(Options{Dir: dir, Budget: func() int64 { return 100 }, Rule: func() Rule { return Rule{Mode: ModeNone} },
		Room: func(_, more int64) bool { return more <= room }})
	id, data := blob('a', 1200)
	if _, err := c.Put("s", id, bytes.NewReader(data)); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("put: %v", err)
	}
	if _, err := c.Hold("s", id, 1200); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("hold: %v", err)
	}
	// What is promised to one is not there for another.
	h, err := c.Hold("s", id, 400)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Hold("s", id, 400); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("a second: %v", err)
	}
	h.Abort()
	if h, err = c.Hold("s", id, 400); err != nil {
		t.Fatal(err)
	}
	h.Abort()
	if kept, held := onDisk(t, dir); kept+held != 0 || c.HeldBytes() != 0 {
		t.Fatalf("left on the disk: %d %d", kept, held)
	}
}

// Temporary files do not outlive the server.
func TestTemporaryFilesGoAtTheStart(t *testing.T) {
	dir := t.TempDir()
	o := Options{Dir: dir, Budget: func() int64 { return 100 }, Rule: func() Rule { return Rule{Mode: ModeNone} }}
	c, _ := Open(o)
	id, data := blob('a', 1200)
	c.Put("s", id, bytes.NewReader(data))
	c, err := Open(o)
	if err != nil || c.Has("s", id) || c.Total() != 0 || len(c.Spaces()) != 0 {
		t.Fatalf("%v %v", err, c.Spaces())
	}
	if kept, held := onDisk(t, dir); kept+held != 0 {
		t.Fatal("left on the disk")
	}
	c.Put("s", id, bytes.NewReader(data))
	c.DropSpace("s")
	if c.Has("s", id) || c.HeldBytes() != 0 {
		t.Fatal("a dropped space's temporary file stayed")
	}
}

// Files that were read already give way to the next one when the disk has no
// more room: a job that reads many large files in turn gets them all. One that
// nobody has opened yet stays.
func TestTemporaryFilesGiveWay(t *testing.T) {
	var c *Cache
	const disk = 100
	c, err := Open(Options{Dir: t.TempDir(), Budget: func() int64 { return 10 }, Rule: func() Rule { return Rule{Mode: ModeNone} },
		Room: func(_, more int64) bool {
			var n int64
			for _, h := range c.held {
				n += h.size
			}
			return n+more <= disk
		}})
	if err != nil {
		t.Fatal(err)
	}
	put := func(i int) (string, error) {
		id, body := blob(byte('a'+i), 20)
		h, err := c.Hold("S", id, 20)
		if err != nil {
			return id, err
		}
		defer h.File().Close()
		h.Write(body)
		return id, h.Commit()
	}
	for i := 0; i < 12; i++ {
		id, err := put(i)
		if err != nil {
			t.Fatalf("file %d: %v", i, err)
		}
		f, _, err := c.Open("S", id)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	c.DropSpace("S")
	for i := 0; i < 5; i++ {
		if _, err := put(i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := put(9); err != ErrNoRoom {
		t.Fatalf("a file nobody has read yet was taken away: %v", err)
	}
}

// Days are looked at once an hour, a changed rule at once, and a file that was
// read again since stays.
func TestSweepLooksAtTheFilesSeldom(t *testing.T) {
	clk := &clock{t: time.Now()}
	rule := Rule{Mode: ModeAll, Days: 1}
	c, err := Open(Options{Dir: t.TempDir(), Budget: func() int64 { return 1000 }, Now: clk.now, Rule: func() Rule { return rule }})
	if err != nil {
		t.Fatal(err)
	}
	old, b := blob('a', 100)
	if _, err := c.Put("S", old, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	clk.add(24*time.Hour - 30*time.Minute)
	c.Sweep()
	clk.add(31 * time.Minute)
	c.Sweep()
	if !c.Has("S", old) {
		t.Fatal("the files were looked at again within the hour")
	}
	clk.add(30 * time.Minute)
	c.Sweep()
	if c.Has("S", old) || c.Total() != 0 {
		t.Fatalf("an old file stayed, %d bytes", c.Total())
	}
	if _, err := c.Put("S", old, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Minute)
	rule = Rule{Mode: ModeNone}
	c.Sweep()
	if c.Has("S", old) {
		t.Fatal("a changed rule waited")
	}
}

// While KeepAll is on, nothing of the space goes, whatever the rule, the budget
// and the time say; afterwards the rule holds again.
func TestKeepAllKeepsEveryFileUntilItsEnd(t *testing.T) {
	clk := &clock{t: time.Now()}
	c, err := Open(Options{Dir: t.TempDir(), Now: clk.now, Budget: func() int64 { return 1000 }, Rule: func() Rule { return Rule{Mode: ModeNone} }})
	if err != nil {
		t.Fatal(err)
	}
	put := func(ch byte) string {
		id, b := blob(ch, 900)
		if _, err := c.Put("s", id, strings.NewReader(string(b))); err != nil {
			t.Fatal(err)
		}
		return id
	}
	before := put('a') // held already when the work starts
	end := c.KeepAll("s")
	other := c.KeepAll("s")
	ids := []string{before, put('b'), put('c')}
	clk.add(2 * HeldFor)
	c.Sweep()
	other()
	c.Sweep()
	for _, id := range ids {
		if !c.Has("s", id) {
			t.Fatalf("%s went", id[:4])
		}
	}
	end()
	end()
	clk.add(2 * HeldFor)
	c.Sweep()
	for _, id := range ids {
		if c.Has("s", id) {
			t.Fatalf("%s stays", id[:4])
		}
	}
	if c.Total() != 0 || c.HeldBytes() != 0 {
		t.Fatalf("%d and %d bytes stay", c.Total(), c.HeldBytes())
	}
}
