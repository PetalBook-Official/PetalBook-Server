package backup

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/store/storetest"
)

// share makes an attachment that has the file of another, as the server does for the same
// contents in one space.
func (s *attachSite) share(t *testing.T, space, path, contents, with string) string {
	t.Helper()
	id := s.mustAdd(t, space, path, contents)
	if err := os.Remove(s.file(space, id)); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(s.file(space, with), s.file(space, id)); err != nil {
		t.Fatal(err)
	}
	return id
}

func entrySize(t *testing.T, m *Manifest, name string) int64 {
	t.Helper()
	i := slices.IndexFunc(m.Entries, func(e Entry) bool { return e.Name == name })
	if i < 0 {
		t.Fatalf("no entry %s", name)
	}
	return m.Entries[i].Size
}

// Attachments that share a file are in the backup once, and share one again after the
// restore; a file system without links gets a file for each.
func TestSharedAttachmentsAreStoredOnce(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := newAttachSite(t, backend)
			picture := strings.Repeat("a picture ", 300_000) // some chunks
			one := s.mustAdd(t, attA, "1.png", picture)
			two := s.share(t, attA, "2.png", picture, one)
			three := s.share(t, attA, "3.png", picture, one)
			apart := s.mustAdd(t, attA, "4.png", picture) // the same, and a file of its own
			other := s.mustAdd(t, attB, "1.png", picture)
			empty := s.mustAdd(t, attB, "2.png", "")
			s.share(t, attB, "3.png", "", empty)
			file := filepath.Join(t.TempDir(), "site.zip")
			m, err := Create(context.Background(), s.options(file))
			if err != nil {
				t.Fatal(err)
			}
			size := int64(len(picture))
			if a := m.Attachments; a.Files != 7 || a.Bytes != 5*size || a.Missing != 0 || a.Different != 0 {
				t.Errorf("%+v", a)
			}
			if n := entrySize(t, m, "attachments/"+attA); n < 2*size || n > 2*size+500 {
				t.Errorf("four of two files take %d bytes, one has %d", n, size)
			}
			if _, err := Verify(context.Background(), file); err != nil {
				t.Fatal(err)
			}
			for _, noLinks := range []bool{false, true} {
				data, target, err := restoreSite(t, file, backend, RestoreOptions{noLinks: noLinks})
				if err != nil {
					t.Fatal(err)
				}
				if n := checkRestoredAttachments(t, data, target); n != 7 {
					t.Errorf("%d files", n)
				}
				stat := func(space, id string) os.FileInfo {
					fi, err := os.Lstat(filepath.Join(data, "attachments", space, id))
					if err != nil || fi.Mode() != 0o600 {
						t.Fatalf("%v %v", fi, err)
					}
					return fi
				}
				a := stat(attA, one)
				if os.SameFile(a, stat(attA, two)) == noLinks || os.SameFile(a, stat(attA, three)) == noLinks {
					t.Errorf("noLinks %v: shared %v", noLinks, !noLinks)
				}
				if os.SameFile(a, stat(attA, apart)) || os.SameFile(a, stat(attB, other)) {
					t.Error("files that were apart are one")
				}
			}
		})
	}
}

// A damaged file that is shared is in the backup as it is, for each, and named for each.
func TestSharedAttachmentsThatAreDamaged(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, storetest.Backends()[0])
	one := s.mustAdd(t, attA, "1.png", "good")
	two := s.share(t, attA, "2.png", "good", one)
	good := s.mustAdd(t, attA, "3.png", "good")
	if err := os.WriteFile(s.file(attA, one), []byte("bads"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "site.zip")
	m, err := Create(context.Background(), s.options(file))
	if err != nil {
		t.Fatal(err)
	}
	if a := m.Attachments; a.Files != 3 || a.Different != 2 || len(m.Missing) != 2 {
		t.Errorf("%+v %q", a, m.Missing)
	}
	data, target, err := restoreSite(t, file, s.backend, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	checkRestoredAttachments(t, data, target, one, two)
	for id, want := range map[string]string{one: "bads", two: "bads", good: "good"} {
		if b, _ := os.ReadFile(filepath.Join(data, "attachments", attA, id)); string(b) != want {
			t.Errorf("%s is %q, not %q", id, b, want)
		}
	}
}

// A reference to a file that is not before it, whole and of the same space, is refused.
func TestAWrongReferenceIsRefused(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, "sqlite")
	one := s.mustAdd(t, attA, "1.png", "aaaa")
	two := s.share(t, attA, "2.png", "aaaa", one)
	other := s.mustAdd(t, attB, "1.png", "aaaa")
	file := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	ids := []string{one, two}
	slices.Sort(ids)
	raw := func(id string) []byte { b, _ := hex.DecodeString(id); return b }
	first, second := raw(ids[0]), raw(ids[1])
	ref := func(id, to []byte) []byte { return slices.Concat(id, sameHead, to) }
	whole := slices.Concat(first, []byte{4}, []byte("aaaa"), []byte{0})
	for name, entry := range map[string][]byte{
		"itself":           slices.Concat(whole, ref(second, second)),
		"one after it":     slices.Concat(ref(first, second), second, []byte{4}, []byte("aaaa"), []byte{0}),
		"of another space": slices.Concat(whole, ref(second, raw(other))),
		"none":             slices.Concat(whole, ref(second, bytes.Repeat([]byte{9}, 16))),
		"half":             slices.Concat(whole, ref(second, first[:7])),
		"a damaged one":    slices.Concat(first, []byte{4}, []byte("aaab"), []byte{0}, ref(second, first)),
	} {
		p := filepath.Join(t.TempDir(), "bad.zip")
		rewriteWhole(t, file, p, "attachments/"+attA, func(d []byte) []byte {
			if want := slices.Concat(whole, ref(second, first)); !bytes.Equal(d, want) {
				t.Fatalf("the entry is %x, not %x", d, want)
			}
			return entry
		})
		if _, err := Verify(context.Background(), p); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: verify: %v", name, err)
		}
		if _, err := Restore(context.Background(), p, RestoreOptions{Data: filepath.Join(t.TempDir(), "d")}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: restore: %v", name, err)
		}
	}
}
