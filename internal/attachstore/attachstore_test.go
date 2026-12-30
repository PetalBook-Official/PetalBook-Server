package attachstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"petalbook.app/core/engine/page"
)

const spaceA, spaceB = "0123456789", "ABCDEFGHJK"

var errBroken = errors.New("broken")

// newStore is a store made in a new data directory, with what the test
// injects.
func newStore(t *testing.T, o *ops) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "attachments"), Options{New: true, ops: o})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// upload is a finished upload beside the store, as the engine leaves one.
func upload(t *testing.T, s *Store, contents string) File {
	t.Helper()
	p := filepath.Join(filepath.Dir(s.dir), "upload-"+NewObjectID())
	if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return File{Object: NewObjectID(), Path: p, Size: int64(len(contents))}
}

func data(contents string) File { return File{Object: NewObjectID(), Data: []byte(contents)} }

func put(t *testing.T, s *Store, space string, files ...File) []Stored {
	t.Helper()
	out, err := s.Put(context.Background(), space, files)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func read(t *testing.T, s *Store, space, object string) string {
	t.Helper()
	f, _, err := s.Open(space, object)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// names are the files of a space's folder.
func names(t *testing.T, s *Store, space string) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(s.dir, space))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func is(t *testing.T, err error, want ...error) {
	t.Helper()
	for _, w := range want {
		if !errors.Is(err, w) {
			t.Fatalf("error %v, want %v", err, w)
		}
	}
}

func link(t *testing.T, to, name string) {
	t.Helper()
	if err := os.Symlink(to, name); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
}

func TestNewObjectID(t *testing.T) {
	t.Parallel()
	a, b := NewObjectID(), NewObjectID()
	if a == b || !ValidObjectID(a) || len(a) != 32 {
		t.Fatalf("ids %q and %q", a, b)
	}
	for _, bad := range []string{"", "..", a[1:], a + "0", strings.ToUpper(a), a[:31] + "/", a[:31] + "g"} {
		if ValidObjectID(bad) {
			t.Fatalf("%q was taken", bad)
		}
	}
}

func TestOpenMakesAFolderOnlyForANewDatabase(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "attachments")
	_, err := Open(dir, Options{StoreID: NewObjectID()})
	is(t, err, ErrNotMounted, ErrWrongStore)
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the folder was made: %v", err)
	}
	// Neither said nor both: the caller does not know what the database has.
	if _, err := Open(dir, Options{}); err == nil {
		t.Fatal("opened without an id and not new")
	}
	if _, err := Open(dir, Options{New: true, StoreID: NewObjectID()}); err == nil {
		t.Fatal("opened as new with an id")
	}

	s, err := Open(dir, Options{New: true})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	if !ValidObjectID(id) {
		t.Fatalf("store id %q", id)
	}
	if runtime.GOOS != "windows" {
		for p, mode := range map[string]fs.FileMode{dir: fs.ModeDir | 0o700, filepath.Join(dir, "store-id"): 0o600} {
			if fi, err := os.Lstat(p); err != nil || fi.Mode() != mode {
				t.Fatalf("%s: %v %v, want %v", p, fi.Mode(), err, mode)
			}
		}
	}
	// The right folder, and one whose database row was never written.
	for _, o := range []Options{{StoreID: id}, {New: true}} {
		s, err := Open(dir, o)
		if err != nil || s.ID() != id {
			t.Fatalf("%+v: %v", o, err)
		}
	}
}

func TestOpenRefusesAnotherFolder(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	dir, id := s.dir, s.ID()
	_, err := Open(dir, Options{StoreID: NewObjectID()})
	is(t, err, ErrOtherID, ErrWrongStore)

	put(t, s, spaceA, data("x"))
	if err := os.Remove(filepath.Join(dir, "store-id")); err != nil {
		t.Fatal(err)
	}
	_, err = Open(dir, Options{StoreID: id})
	is(t, err, ErrNoID, ErrWrongStore)

	// An empty folder is a disk that is not mounted.
	empty := t.TempDir()
	_, err = Open(empty, Options{StoreID: id})
	is(t, err, ErrNotMounted, ErrWrongStore)
	if es, _ := os.ReadDir(empty); len(es) != 0 {
		t.Fatal("something was written")
	}

	if err := os.WriteFile(filepath.Join(dir, "store-id"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, o := range []Options{{StoreID: id}, {New: true}} {
		_, err = Open(dir, o)
		is(t, err, ErrNoID, ErrWrongStore)
	}
}

func TestAStoreThatWentAwayDoesNothing(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	f := data("x")
	put(t, s, spaceA, f)
	// The disk is taken away: an empty folder is left in its place.
	if err := os.Rename(s.dir, s.dir+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	is(t, s.Check(), ErrNotMounted)
	_, err := s.Put(ctx, spaceA, []File{data("y")})
	is(t, err, ErrWrongStore)
	_, _, err = s.Open(spaceA, f.Object)
	is(t, err, ErrWrongStore)
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatal("taken for a file that is not there")
	}
	// Above all, a delete does not say the file is gone.
	is(t, s.Delete(spaceA, f.Object), ErrWrongStore)
	is(t, s.DeleteBatch([]Ref{{spaceA, f.Object}})[0], ErrWrongStore)
	_, _, err = s.SpaceSize(ctx, spaceA)
	is(t, err, ErrWrongStore)
	is(t, s.RemoveSpace(spaceA), ErrWrongStore)
	is(t, s.List(ctx, func(Entry) error { return nil }), ErrWrongStore)
	_, err = s.ShareDeletes(ctx)
	is(t, err, ErrWrongStore)
	if es, _ := os.ReadDir(s.dir); len(es) != 0 {
		t.Fatal("something was written")
	}
}

func TestAStopWhileTheFolderIsMade(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "attachments")
	// Stopped with the folder made and the id half written.
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "store-id.0123.tmp"), []byte("ab"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, Options{New: true})
	if err != nil {
		t.Fatal(err)
	}
	var seen int
	if err := s.List(context.Background(), func(Entry) error { seen++; return nil }); err != nil || seen != 0 {
		t.Fatalf("listed %d: %v", seen, err)
	}
}

func TestAFlushThatFailsWhileTheFolderIsMade(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]*ops{
		"the id":     {syncFile: func(*os.File) error { return errBroken }},
		"the folder": {syncDir: func(string) error { return errBroken }},
	} {
		dir := filepath.Join(t.TempDir(), "attachments")
		_, err := Open(dir, Options{New: true, ops: o})
		is(t, err, ErrFlush, errBroken)
		// What was made is taken away again, so that it is made anew.
		if es, _ := os.ReadDir(dir); len(es) != 0 {
			t.Fatalf("%s: left %v", name, es)
		}
		if _, err := Open(dir, Options{New: true}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestLinkedFolders(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	other := newStore(t, nil)
	dir := filepath.Join(t.TempDir(), "attachments")
	link(t, s.dir, dir)
	for _, o := range []Options{{StoreID: s.ID()}, {New: true}} {
		_, err := Open(dir, o)
		is(t, err, ErrNotRegular)
	}

	f := data("x")
	put(t, other, spaceA, f)
	link(t, filepath.Join(other.dir, spaceA), filepath.Join(s.dir, spaceA))
	ctx := context.Background()
	_, err := s.Put(ctx, spaceA, []File{data("y")})
	is(t, err, ErrNotRegular)
	_, _, err = s.Open(spaceA, f.Object)
	is(t, err, ErrNotRegular)
	is(t, s.Delete(spaceA, f.Object), ErrNotRegular)
	is(t, s.DeleteBatch([]Ref{{spaceA, f.Object}})[0], ErrNotRegular)
	_, _, err = s.SpaceSize(ctx, spaceA)
	is(t, err, ErrNotRegular)
	is(t, s.RemoveSpace(spaceA), ErrNotRegular)
	is(t, s.ListSpace(ctx, spaceA, func(Entry) error { return nil }), ErrNotRegular)
	if got := read(t, other, spaceA, f.Object); got != "x" || len(names(t, other, spaceA)) != 1 {
		t.Fatal("the other store was touched")
	}
}

func TestOnlyRegularFiles(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	f := data("x")
	put(t, s, spaceA, f)
	linked, folder := NewObjectID(), NewObjectID()
	link(t, f.Object, filepath.Join(s.dir, spaceA, linked))
	if err := os.Mkdir(filepath.Join(s.dir, spaceA, folder), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{linked, folder} {
		_, _, err := s.Open(spaceA, name)
		is(t, err, ErrNotRegular)
		is(t, s.Delete(spaceA, name), ErrNotRegular)
	}
	// An upload that is a link is not taken either.
	up := upload(t, s, "secret")
	at := up.Path + ".link"
	link(t, up.Path, at)
	up.Path = at
	_, err := s.Put(context.Background(), spaceB, []File{up})
	is(t, err, ErrNotRegular)
	if n := names(t, s, spaceB); len(n) != 0 {
		t.Fatalf("left %v", n)
	}
}

func TestNames(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	ctx := context.Background()
	id := NewObjectID()
	for _, r := range []Ref{{"..", id}, {"", id}, {"0123456789/..", id}, {"abcdefghjk", id}, {spaceA, ".."}, {spaceA, "../" + id}, {spaceA, ""}} {
		_, err := s.Put(ctx, r.Space, []File{{Object: r.Object}})
		is(t, err, ErrName)
		_, _, err = s.Open(r.Space, r.Object)
		is(t, err, ErrName)
		is(t, s.Delete(r.Space, r.Object), ErrName)
		is(t, s.DeleteBatch([]Ref{r})[0], ErrName)
	}
	is(t, s.RemoveSpace(".."), ErrName)
	_, _, err := s.SpaceSize(ctx, "..")
	is(t, err, ErrName)
	if !page.ValidID(spaceA) || !page.ValidID(spaceB) {
		t.Fatal("the test's spaces are not ids")
	}
}

func TestPutAndOpen(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	linked, small := upload(t, s, "from an upload"), data("from memory")
	linked.Hash, small.Hash = true, true
	empty := data("")
	out := put(t, s, spaceA, linked, small, empty)

	sum := sha256.Sum256([]byte("from memory"))
	want := Stored{Size: 11, SHA256: hex.EncodeToString(sum[:]), BlobID: page.Rev([]byte("from memory"))}
	if out[1] != want {
		t.Fatalf("%+v, want %+v", out[1], want)
	}
	sum = sha256.Sum256([]byte("from an upload"))
	want = Stored{Size: 14, SHA256: hex.EncodeToString(sum[:]), BlobID: page.Rev([]byte("from an upload"))}
	if out[0] != want {
		t.Fatalf("%+v, want %+v", out[0], want)
	}
	if out[2] != (Stored{}) {
		t.Fatalf("not asked to hash: %+v", out[2])
	}
	if read(t, s, spaceA, linked.Object) != "from an upload" || read(t, s, spaceA, small.Object) != "from memory" || read(t, s, spaceA, empty.Object) != "" {
		t.Fatal("other contents")
	}
	a, _ := os.Stat(linked.Path)
	b, err := os.Stat(filepath.Join(s.dir, spaceA, linked.Object))
	if err != nil || !os.SameFile(a, b) {
		t.Fatalf("the upload was not linked: %v", err)
	}
	if runtime.GOOS != "windows" {
		for p, mode := range map[string]fs.FileMode{spaceA: fs.ModeDir | 0o700, spaceA + "/" + linked.Object: 0o600, spaceA + "/" + small.Object: 0o600} {
			if fi, err := os.Lstat(filepath.Join(s.dir, p)); err != nil || fi.Mode() != mode {
				t.Fatalf("%s: %v %v, want %v", p, fi.Mode(), err, mode)
			}
		}
	}
	_, _, err = s.Open(spaceA, NewObjectID())
	is(t, err, fs.ErrNotExist)
	_, _, err = s.Open(spaceB, small.Object)
	is(t, err, fs.ErrNotExist)

	// A name is written once, and what is there stays.
	for _, f := range []File{{Object: small.Object, Data: []byte("other")}, {Object: small.Object, Path: linked.Path, Size: 14}} {
		_, err = s.Put(context.Background(), spaceA, []File{f})
		is(t, err, fs.ErrExist)
	}
	if read(t, s, spaceA, small.Object) != "from memory" {
		t.Fatal("overwritten")
	}
	// An upload that is not what was said.
	short := upload(t, s, "abc")
	short.Size = 4
	if _, err = s.Put(context.Background(), spaceA, []File{short}); err == nil {
		t.Fatal("took an upload of another size")
	}
	if len(names(t, s, spaceA)) != 3 {
		t.Fatal(names(t, s, spaceA))
	}
}

func TestARefusedLinkIsCopied(t *testing.T) {
	t.Parallel()
	for _, errno := range []syscall.Errno{syscall.EXDEV, syscall.EPERM, syscall.EMLINK} {
		s := newStore(t, &ops{link: func(old, new string) error {
			return &os.LinkError{Op: "link", Old: old, New: new, Err: errno}
		}})
		f := upload(t, s, "copied")
		f.Hash = true
		out := put(t, s, spaceA, f)
		if out[0].BlobID != page.Rev([]byte("copied")) || read(t, s, spaceA, f.Object) != "copied" {
			t.Fatalf("%v: %+v", errno, out)
		}
		a, _ := os.Stat(f.Path)
		b, _ := os.Stat(filepath.Join(s.dir, spaceA, f.Object))
		if os.SameFile(a, b) {
			t.Fatal("linked")
		}
	}
	// Any other refusal of a link is an error.
	s := newStore(t, &ops{link: func(string, string) error { return errBroken }})
	_, err := s.Put(context.Background(), spaceA, []File{upload(t, s, "x")})
	is(t, err, errBroken)
	if n := names(t, s, spaceA); len(n) != 0 {
		t.Fatalf("left %v", n)
	}
}

func TestAFullDisk(t *testing.T) {
	t.Parallel()
	var full atomic.Bool
	s := newStore(t, &ops{
		write: func(f *os.File, r io.Reader) (int64, error) {
			if full.Load() {
				f.Write([]byte("ha"))
				return 2, &fs.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
			}
			return io.Copy(f, r)
		},
		link: func(string, string) error { return syscall.EXDEV },
	})
	full.Store(true)
	for _, f := range []File{data("half"), upload(t, s, "half")} {
		_, err := s.Put(context.Background(), spaceA, []File{f})
		is(t, err, ErrFull, syscall.ENOSPC)
		if n := names(t, s, spaceA); len(n) != 0 {
			t.Fatalf("left %v", n)
		}
	}
}

func TestNoRoom(t *testing.T) {
	t.Parallel()
	var asked []int64
	s := newStore(t, &ops{link: func(string, string) error { return syscall.EXDEV }})
	s.room = func(more int64) bool { asked = append(asked, more); return more <= 5 }
	_, err := s.Put(context.Background(), spaceA, []File{data("abc"), data("def")})
	is(t, err, ErrFull)
	if n := names(t, s, spaceA); len(n) != 0 {
		t.Fatalf("left %v", n)
	}
	// A copy needs room too.
	_, err = s.Put(context.Background(), spaceA, []File{upload(t, s, "abcdef")})
	is(t, err, ErrFull)
	if !slices.Equal(asked, []int64{6, 6}) {
		t.Fatalf("asked %v", asked)
	}
}

func TestAFailedFlushIsNotTriedAgain(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	flushed := map[string]int{}
	var failing atomic.Bool
	s := newStore(t, &ops{syncFile: func(f *os.File) error {
		mu.Lock()
		flushed[f.Name()]++
		mu.Unlock()
		if failing.Load() {
			return errBroken
		}
		return f.Sync()
	}})
	failing.Store(true)
	clear(flushed)
	for _, f := range []File{data("x"), upload(t, s, "y")} {
		_, err := s.Put(context.Background(), spaceA, []File{f})
		is(t, err, ErrFlush, errBroken)
		if n := names(t, s, spaceA); len(n) != 0 {
			t.Fatalf("left %v", n)
		}
	}
	for name, n := range flushed {
		if n != 1 {
			t.Fatalf("%s flushed %d times", name, n)
		}
	}
}

func TestFoldersAreFlushedOnce(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var dirs []string
	var fail atomic.Value
	fail.Store("")
	s := newStore(t, &ops{syncDir: func(dir string) error {
		mu.Lock()
		defer mu.Unlock()
		dirs = append(dirs, dir)
		if fail.Load() == dir {
			return errBroken
		}
		return nil
	}})
	folder := filepath.Join(s.dir, spaceA)
	flushes := func(f ...File) []string {
		dirs = nil
		put(t, s, spaceA, f...)
		return dirs
	}
	if got := flushes(data("a"), data("b"), data("c")); !slices.Equal(got, []string{s.dir, folder}) {
		t.Fatalf("a new folder: %v", got)
	}
	if got := flushes(data("d"), data("e")); !slices.Equal(got, []string{folder}) {
		t.Fatalf("the same folder: %v", got)
	}

	fail.Store(folder)
	_, err := s.Put(context.Background(), spaceA, []File{data("f")})
	is(t, err, ErrFlush, errBroken)
	if len(names(t, s, spaceA)) != 5 {
		t.Fatal(names(t, s, spaceA))
	}

	// A new folder whose place was not flushed is made anew.
	fail.Store(s.dir)
	_, err = s.Put(context.Background(), spaceB, []File{data("g")})
	is(t, err, ErrFlush, errBroken)
	if _, err := os.Lstat(filepath.Join(s.dir, spaceB)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the folder is left: %v", err)
	}
}

func TestAStopWhileFilesAreMade(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	// Left: a folder whose place was never flushed, and half a file.
	half := NewObjectID()
	if err := os.Mkdir(filepath.Join(s.dir, spaceA), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, spaceA, half), []byte("ha"), 0o600); err != nil {
		t.Fatal(err)
	}
	var dirs []string
	again, err := Open(s.dir, Options{StoreID: s.ID(), ops: &ops{syncDir: func(d string) error { dirs = append(dirs, d); return nil }}})
	if err != nil {
		t.Fatal(err)
	}
	put(t, again, spaceA, data("whole"))
	if !slices.Contains(dirs, s.dir) {
		t.Fatal("the folder's place was not flushed")
	}
	if err := again.Delete(spaceA, half); err != nil {
		t.Fatal(err)
	}
}

func TestACancelledPutLeavesNothing(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	s := newStore(t, &ops{write: func(f *os.File, r io.Reader) (int64, error) {
		if !strings.HasSuffix(f.Name(), ".tmp") { // not the store's id
			cancel()
		}
		return io.Copy(f, r)
	}})
	var files []File
	for range 40 {
		files = append(files, data("x"))
	}
	_, err := s.Put(ctx, spaceA, files)
	is(t, err, context.Canceled)
	if n := names(t, s, spaceA); len(n) != 0 {
		t.Fatalf("left %v", n)
	}
}

func TestManyFilesAtOnce(t *testing.T) {
	t.Parallel()
	var now, most atomic.Int32
	s := newStore(t, &ops{syncFile: func(f *os.File) error {
		n := now.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		err := f.Sync()
		now.Add(-1)
		return err
	}})
	var wg sync.WaitGroup
	for range 4 {
		var files []File
		for i := range 50 {
			if i%2 == 0 {
				files = append(files, data("abc"))
			} else {
				files = append(files, upload(t, s, "abc"))
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Put(context.Background(), spaceA, files); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := most.Load(); got > AtOnce {
		t.Fatalf("%d flushes at once", got)
	}
	n, size, err := s.SpaceSize(context.Background(), spaceA)
	if err != nil || n != 200 || size != 600 {
		t.Fatalf("%d files, %d bytes: %v", n, size, err)
	}
}

func TestDeleteAndRemoveSpace(t *testing.T) {
	t.Parallel()
	var dirs []string
	var fail string
	s := newStore(t, &ops{syncDir: func(d string) error {
		dirs = append(dirs, d)
		if d == fail {
			return errBroken
		}
		return nil
	}})
	a, b, c := data("a"), data("b"), data("c")
	put(t, s, spaceA, a, b)
	put(t, s, spaceB, c)
	is(t, s.RemoveSpace(spaceA), ErrNotEmpty)

	dirs = nil
	gone := NewObjectID()
	for _, err := range s.DeleteBatch([]Ref{{spaceA, a.Object}, {spaceA, gone}, {spaceB, c.Object}, {spaceA, b.Object}, {"ZZZZZZZZZZ", gone}}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(dirs)
	if !slices.Equal(dirs, []string{filepath.Join(s.dir, spaceA), filepath.Join(s.dir, spaceB)}) {
		t.Fatalf("flushed %v", dirs)
	}
	if len(names(t, s, spaceA))+len(names(t, s, spaceB)) != 0 {
		t.Fatal("files are left")
	}
	// Again, as after a stop between the delete and the row.
	if err := s.Delete(spaceA, a.Object); err != nil {
		t.Fatal(err)
	}

	fail = filepath.Join(s.dir, spaceA)
	errs := s.DeleteBatch([]Ref{{spaceA, a.Object}, {spaceB, c.Object}})
	is(t, errs[0], ErrFlush, errBroken)
	if errs[1] != nil {
		t.Fatal(errs[1])
	}
	is(t, s.Delete(spaceA, a.Object), ErrFlush)

	fail = ""
	dirs = nil
	for range 2 {
		if err := s.RemoveSpace(spaceA); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Contains(dirs, s.dir) {
		t.Fatal("the removal was not flushed")
	}
	// A folder that comes back is flushed as a new one.
	dirs = nil
	put(t, s, spaceA, data("x"))
	if !slices.Contains(dirs, s.dir) {
		t.Fatal("not flushed")
	}
	n, size, err := s.SpaceSize(context.Background(), "ZZZZZZZZZZ")
	if n != 0 || size != 0 || err != nil {
		t.Fatal(n, size, err)
	}
}

func TestAFolderInUseIsNotRemoved(t *testing.T) {
	t.Parallel()
	var s *Store
	var during error
	s = newStore(t, &ops{write: func(f *os.File, r io.Reader) (int64, error) {
		if s != nil { // not the store's id
			os.Remove(f.Name())
			during = s.RemoveSpace(spaceA)
		}
		return io.Copy(f, r)
	}})
	put(t, s, spaceA, data("x"))
	is(t, during, ErrNotEmpty)
}

func TestList(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	ctx := context.Background()
	var want []string
	for _, space := range []string{spaceA, spaceB} {
		var files []File
		for range 300 {
			files = append(files, data("ab"))
		}
		put(t, s, space, files...)
		for _, f := range files {
			want = append(want, space+"/"+f.Object)
		}
	}
	odd := map[string]error{
		spaceA + "/notes.txt":  ErrName,
		"stray":                ErrName,
		"ZZZZZZZZZZ":           ErrNotRegular,
		spaceB + "/" + aFolder: ErrNotRegular,
	}
	for _, name := range []string{spaceA + "/notes.txt", "stray", "ZZZZZZZZZZ"} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte("?"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{spaceB + "/" + aFolder, "lost+found"} {
		if err := os.Mkdir(filepath.Join(s.dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := s.LockDeletes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lock.Release()

	var got []string
	problems := map[string]error{}
	if err := s.List(ctx, func(e Entry) error {
		name := e.Space
		if e.Name != "" {
			name += "/" + e.Name
		}
		if e.Problem != nil {
			problems[name] = e.Problem
			return nil
		}
		if e.Size != 2 {
			t.Errorf("%s: %d bytes", name, e.Size)
		}
		got = append(got, name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%d files, want %d", len(got), len(want))
	}
	if len(problems) != len(odd) {
		t.Fatal(problems)
	}
	for name, e := range odd {
		is(t, problems[name], e)
	}

	var n int
	is(t, s.ListSpace(ctx, spaceA, func(Entry) error { n++; return errBroken }), errBroken)
	if n != 1 {
		t.Fatalf("went on after an error: %d", n)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	is(t, s.List(cancelled, func(Entry) error { return nil }), context.Canceled)
}

// One folder that cannot be read does not hide the others.
func TestListGoesOnPastAFolderItCannotRead(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	s := newStore(t, nil)
	put(t, s, spaceA, data("x"))
	put(t, s, spaceB, data("y"))
	locked := filepath.Join(s.dir, spaceA)
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	files, unread := 0, 0
	if err := s.List(context.Background(), func(e Entry) error {
		switch {
		case e.Space == spaceB && e.Name != "" && e.Problem == nil:
			files++
		case e.Space == spaceA && e.Name == "" && errors.Is(e.Problem, fs.ErrPermission):
			unread++
		default:
			t.Errorf("%+v", e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if files != 1 || unread != 1 {
		t.Fatalf("%d files, %d folders that could not be read", files, unread)
	}
}

var aFolder = strings.Repeat("a", 32)

// The folder for a restored database has its id, and never replaces one.
func TestMakeRestored(t *testing.T) {
	t.Parallel()
	dir, id := filepath.Join(t.TempDir(), "attachments"), NewObjectID()
	made, err := MakeRestored(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	f := data("contents")
	put(t, made, spaceA, f)
	s, err := Open(dir, Options{StoreID: id})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, spaceA, f.Object); got != "contents" {
		t.Errorf("read %q", got)
	}
	for name, want := range map[string]fs.FileMode{"": 0o700, idFile: 0o600} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%q: %v, %v", name, fi, err)
		}
	}
	if _, err := MakeRestored(dir, NewObjectID()); !errors.Is(err, fs.ErrExist) {
		t.Errorf("over a folder: %v", err)
	}
	if err := s.Check(); err != nil {
		t.Errorf("the folder that was there: %v", err)
	}
	if _, err := MakeRestored(dir+"2", "no id"); !errors.Is(err, ErrName) {
		t.Errorf("an id that is none: %v", err)
	}
	if _, err := os.Stat(dir + "2"); err == nil {
		t.Error("a folder without an id was left")
	}
}
