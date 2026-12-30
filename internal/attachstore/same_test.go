//go:build !windows

package attachstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"petalbook.app/core/engine/page"
)

// like is f, with the object that may have the same contents already.
func like(f File, contents, same string) File {
	sum := sha256.Sum256([]byte(contents))
	f.SHA256, f.Same = hex.EncodeToString(sum[:]), same
	return f
}

// shared reports whether two objects are one file on the disk.
func shared(t *testing.T, s *Store, space, a, b string) bool {
	t.Helper()
	x, err := os.Lstat(filepath.Join(s.dir, space, a))
	if err != nil {
		t.Fatal(err)
	}
	y, err := os.Lstat(filepath.Join(s.dir, space, b))
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(x, y)
}

func TestTheSameContentsAreOneFile(t *testing.T) {
	t.Parallel()
	const contents = "a picture"
	s := newStore(t, nil)
	first := data(contents)
	put(t, s, spaceA, first)
	hashed := like(upload(t, s, contents), contents, first.Object)
	hashed.Hash, hashed.SHA256 = true, "" // a device's, that nobody has hashed
	twin := data(contents)
	files := []File{
		like(data(contents), contents, twin.Object), // made after the one of the same call it names
		like(data(contents), contents, first.Object),
		like(upload(t, s, contents), contents, first.Object),
		hashed,
		twin,
	}
	out := put(t, s, spaceA, files...)
	for i, f := range files[1:4] {
		if !shared(t, s, spaceA, first.Object, f.Object) {
			t.Errorf("file %d is a copy", i+1)
		}
	}
	if !shared(t, s, spaceA, files[0].Object, twin.Object) || shared(t, s, spaceA, twin.Object, first.Object) {
		t.Error("two of one call")
	}
	if out[3].BlobID != page.Rev([]byte(contents)) || out[3].SHA256 != files[1].SHA256 || out[3].Size != int64(len(contents)) {
		t.Errorf("%+v", out[3])
	}
	// Each is deleted alone.
	for _, f := range []File{first, files[2], files[1]} {
		if err := s.Delete(spaceA, f.Object); err != nil {
			t.Fatal(err)
		}
		if got := read(t, s, spaceA, hashed.Object); got != contents {
			t.Fatalf("read %q", got)
		}
	}
	// Not from another space.
	other := like(data(contents), contents, twin.Object)
	put(t, s, "ABCDEFGHJK", other)
	if fi, err := os.Stat(filepath.Join(s.dir, "ABCDEFGHJK", other.Object)); err != nil || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
		t.Errorf("%v %v", fi, err)
	}
}

// What is not the same, or cannot be linked, is written, and the call succeeds.
func TestAFileThatCannotBeSharedIsWritten(t *testing.T) {
	t.Parallel()
	const contents = "a picture"
	var before func(old string) error // of a link within the store
	s := newStore(t, &ops{link: func(old, new string) error {
		if before != nil && filepath.Base(filepath.Dir(old)) == spaceA {
			if err := before(old); err != nil {
				return err
			}
		}
		return os.Link(old, new)
	}})
	for name, c := range map[string]struct {
		damage func(source string) error
		before func(old string) error
	}{
		"another contents": {damage: func(p string) error { return os.WriteFile(p, []byte("b picture"), 0o600) }},
		"cut off":          {damage: func(p string) error { return os.Truncate(p, 3) }},
		"gone":             {damage: os.Remove},
		"a link": {damage: func(p string) error {
			return errors.Join(os.Rename(p, s.dir+".x"), os.Symlink(s.dir+".x", p))
		}},
		"deleted between the look and the link": {before: os.Remove},
		"replaced between the look and the link": {before: func(p string) error {
			return errors.Join(os.Remove(p), os.WriteFile(p, []byte("c picture"), 0o600))
		}},
		"too many links":  {before: func(string) error { return syscall.EMLINK }},
		"no links at all": {before: func(string) error { return syscall.EPERM }},
		"another error":   {before: func(string) error { return errBroken }},
	} {
		for _, kind := range []string{"data", "upload", "hashed"} {
			source := data(contents)
			put(t, s, spaceA, source)
			p := filepath.Join(s.dir, spaceA, source.Object)
			if c.damage != nil {
				if err := c.damage(p); err != nil {
					t.Fatal(name, err)
				}
			}
			f := data(contents)
			if kind != "data" {
				f = upload(t, s, contents)
			}
			f = like(f, contents, source.Object)
			if f.Hash = kind == "hashed"; f.Hash {
				f.SHA256 = ""
			}
			before = c.before
			out, err := s.Put(context.Background(), spaceA, []File{f})
			before = nil
			if err != nil {
				t.Fatalf("%s, %s: %v", name, kind, err)
			}
			if got := read(t, s, spaceA, f.Object); got != contents || f.Hash && out[0].BlobID != page.Rev([]byte(contents)) {
				t.Errorf("%s, %s: %q %+v", name, kind, got, out)
			}
			if fi, err := os.Lstat(p); err == nil {
				now, _ := os.Lstat(filepath.Join(s.dir, spaceA, f.Object))
				if os.SameFile(fi, now) {
					t.Errorf("%s, %s: shared", name, kind)
				}
			}
		}
	}
}

// A link takes no room, and what has to be written after all does.
func TestSharingOnAFullDisk(t *testing.T) {
	t.Parallel()
	const contents = "a picture"
	s := newStore(t, nil)
	source := data(contents)
	put(t, s, spaceA, source)
	s.room = func(more int64) bool { return more <= 0 }
	put(t, s, spaceA, like(data(contents), contents, source.Object))
	_, err := s.Put(context.Background(), spaceA, []File{like(data("b picture"), "b picture", source.Object)})
	is(t, err, ErrFull)
	if n := names(t, s, spaceA); len(n) != 2 {
		t.Errorf("left %v", n)
	}
}

// A shared file is flushed as any other, and one whose flush failed is not left.
func TestASharedFileIsFlushed(t *testing.T) {
	t.Parallel()
	const contents = "a picture"
	flushed, fail := 0, false
	s := newStore(t, &ops{syncFile: func(f *os.File) error {
		if flushed++; fail {
			return errBroken
		}
		return f.Sync()
	}})
	source := data(contents)
	put(t, s, spaceA, source)
	flushed = 0
	put(t, s, spaceA, like(data(contents), contents, source.Object))
	if flushed != 1 {
		t.Errorf("flushed %d times", flushed)
	}
	fail = true
	_, err := s.Put(context.Background(), spaceA, []File{like(data(contents), contents, source.Object)})
	is(t, err, ErrFlush)
	if n := names(t, s, spaceA); len(n) != 2 {
		t.Errorf("left %v", n)
	}
	if got := read(t, s, spaceA, source.Object); got != contents {
		t.Errorf("read %q", got)
	}
}
