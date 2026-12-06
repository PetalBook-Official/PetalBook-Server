package assetcache

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func id(c byte) string { return strings.Repeat(string(rune(c)), 40) }

// blob is n bytes of c and their content id, as Git names them.
func blob(c byte, n int) (string, []byte) {
	data := bytes.Repeat([]byte{c}, n)
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", n)
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil)), data
}

func TestPutOpenTrimOrder(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	budget := int64(1000)
	c, err := Open(Options{Dir: dir, Budget: func() int64 { return budget }, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[byte]string{}
	for _, ch := range []byte("abc") {
		ids[ch], _ = blob(ch, 40)
	}
	id := func(c byte) string { return ids[c] }
	for i, ch := range []byte("abc") {
		_, data := blob(ch, 40)
		if _, err := c.Put("s1", id(ch), bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		// a is the oldest read, then b, then c
		old := now.Add(time.Duration(i-10) * time.Hour)
		os.Chtimes(filepath.Join(dir, "s1", id(ch)), old, old)
	}
	budget = 100 // three files of 40 bytes are over it now
	if got := c.Total(); got != 120 {
		t.Fatalf("total %d", got)
	}
	// Reading a moves it to the front.
	f, _, err := c.Open("s1", id('a'))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, f)
	f.Close()
	c.Trim()
	if c.Has("s1", id('b')) || !c.Has("s1", id('a')) || !c.Has("s1", id('c')) {
		t.Fatalf("trim kept the wrong files: a=%v b=%v c=%v", c.Has("s1", id('a')), c.Has("s1", id('b')), c.Has("s1", id('c')))
	}
	if c.Total() != 80 || c.SpaceBytes("s1") != 80 {
		t.Fatalf("total after trim %d", c.Total())
	}
	// A new instance counts the same from disk, and removes a cut-short write.
	os.WriteFile(filepath.Join(dir, "s1", ".tmp-x"), []byte("half"), 0o644)
	c2, err := Open(Options{Dir: dir, Budget: func() int64 { return budget }})
	if err != nil || c2.Total() != 80 {
		t.Fatalf("reopen: %v total %d", err, c2.Total())
	}
	if _, err := os.Stat(filepath.Join(dir, "s1", ".tmp-x")); err == nil {
		t.Fatal("a half written file survived the start")
	}
}

func TestPinnedSpaceIsKeptAndNotCounted(t *testing.T) {
	dir := t.TempDir()
	c, _ := Open(Options{Dir: dir, Budget: func() int64 { return 50 }, Pinned: func(s string) bool { return s == "keep" }})
	c.Put("keep", id('a'), bytes.NewReader(make([]byte, 80)))
	c.Put("other", id('b'), bytes.NewReader(make([]byte, 40)))
	if !c.Has("keep", id('a')) || !c.Has("other", id('b')) {
		t.Fatal("a pinned space's file counted against the budget")
	}
	c.Put("other", id('c'), bytes.NewReader(make([]byte, 40)))
	if !c.Has("keep", id('a')) {
		t.Fatal("a pinned space's file was removed")
	}
	if c.Counted() > 50 {
		t.Fatalf("counted %d", c.Counted())
	}
	if err := c.DropSpace("other"); err != nil || c.SpaceBytes("other") != 0 {
		t.Fatalf("drop: %v", err)
	}
}

// A file whose contents are not those its name says (a write the disk lost
// part of) is removed when the cache is opened, and not counted.
// Open answers at once: the contents are read in the background, and a file is
// served only after its own check, whether that is made on its first read or by
// the background pass.
func TestOpenDoesNotWaitForTheCheckAndNeverServesADamagedFile(t *testing.T) {
	dir := t.TempDir()
	good, data := blob('g', 100)
	bad, _ := blob('b', 100)
	os.MkdirAll(filepath.Join(dir, "s1"), 0o755)
	os.WriteFile(filepath.Join(dir, "s1", good), data, 0o644)
	os.WriteFile(filepath.Join(dir, "s1", bad), bytes.Repeat([]byte{'x'}, 100), 0o644)

	release := make(chan struct{})
	var mu sync.Mutex
	checked := map[string]int{}
	verify := func(p, id string, size int64) bool {
		<-release // the background pass is held up
		mu.Lock()
		checked[id]++
		mu.Unlock()
		return matches(p, id, size)
	}
	opened := make(chan *Cache)
	go func() {
		c, err := Open(Options{Dir: dir, Budget: func() int64 { return 1 << 20 }, Verify: verify})
		if err != nil {
			t.Error(err)
		}
		opened <- c
	}()
	var c *Cache
	select {
	case c = <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("Open waited for the files to be checked")
	}
	if c.Total() != 200 {
		t.Fatalf("the files are counted by size at once: %d", c.Total())
	}
	// A good file is served during the check (its own check runs on its read);
	// a damaged one is not, and goes.
	close(release)
	f, _, err := c.Open("s1", good)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if f, _, err := c.Open("s1", bad); err == nil {
		f.Close()
		t.Fatal("a damaged file was served")
	}
	c.Wait()
	if f, _, err := c.Open("s1", bad); err == nil {
		f.Close()
		t.Fatal("a damaged file was served after the check")
	}
	if c.Has("s1", bad) || !c.Has("s1", good) || c.Total() != 100 {
		t.Fatalf("total %d", c.Total())
	}
	mu.Lock()
	defer mu.Unlock()
	if checked[good] != 1 || checked[bad] != 1 {
		t.Fatalf("each file is checked once: %v", checked)
	}
}

// A damaged file that is asked for while the background pass is held up is not
// served either.
func TestADamagedFileIsNotServedWhileTheCheckIsHeldUp(t *testing.T) {
	dir := t.TempDir()
	bad, _ := blob('b', 100)
	os.MkdirAll(filepath.Join(dir, "s1"), 0o755)
	os.WriteFile(filepath.Join(dir, "s1", bad), bytes.Repeat([]byte{'x'}, 100), 0o644)
	hold := make(chan struct{})
	c, err := Open(Options{Dir: dir, Budget: func() int64 { return 1 << 20 }, Verify: func(p, id string, size int64) bool {
		if id != bad {
			return true
		}
		<-hold
		return matches(p, id, size)
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		f, _, err := c.Open("s1", bad)
		if err == nil {
			f.Close()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("answered before the check was made: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(hold)
	if err := <-got; err == nil {
		t.Fatal("a damaged file was served")
	}
}

func TestOpenRemovesFilesWhoseContentsDoNotMatchTheirID(t *testing.T) {
	dir := t.TempDir()
	good, data := blob('g', 100)
	short, _ := blob('s', 100)
	other, _ := blob('o', 100)
	os.MkdirAll(filepath.Join(dir, "s1"), 0o755)
	os.WriteFile(filepath.Join(dir, "s1", good), data, 0o644)
	os.WriteFile(filepath.Join(dir, "s1", short), bytes.Repeat([]byte{'s'}, 60), 0o644)
	os.WriteFile(filepath.Join(dir, "s1", other), bytes.Repeat([]byte{'x'}, 100), 0o644)
	c, err := Open(Options{Dir: dir, Budget: func() int64 { return 1 << 20 }})
	if err != nil {
		t.Fatal(err)
	}
	c.Wait() // the contents are read after Open has returned
	if c.Total() != 100 || c.SpaceBytes("s1") != 100 {
		t.Fatalf("total %d", c.Total())
	}
	if !c.Has("s1", good) || c.Has("s1", short) || c.Has("s1", other) {
		t.Fatalf("good %v short %v other %v", c.Has("s1", good), c.Has("s1", short), c.Has("s1", other))
	}
}
