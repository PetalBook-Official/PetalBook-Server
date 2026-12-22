package moderation

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func source(name string, b []byte) Source {
	return Source{Name: name, Open: func() (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
	}}
}

func png(n int) []byte { return append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, n-8)...) }

func TestCleanMakesATextTheDatabaseTakes(t *testing.T) {
	t.Parallel()
	got := Clean("a\x00b\xffc")
	if strings.ContainsRune(got, 0) || !utf8.ValidString(got) || got != "a�b�c" {
		t.Fatalf("%q", got)
	}
	long := Clean(strings.Repeat("页", MaxText))
	if len(long) > MaxText || !utf8.ValidString(long) || len(long) < MaxText-3 {
		t.Fatal(len(long))
	}
}

func TestKeepCopiesTheFirstImagesOnly(t *testing.T) {
	t.Parallel()
	f := FilesIn(t.TempDir())
	var srcs []Source
	srcs = append(srcs, source("assets/doc.pdf", []byte("%PDF-1.4")), source("assets/fake.png", []byte("<svg/>")))
	for i := range MaxImages + 2 {
		srcs = append(srcs, source("assets/"+string(rune('a'+i))+".png", png(100)))
	}
	out, err := f.Keep(srcs)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != MaxImages+4 || len(Named(out)) != MaxImages {
		t.Fatalf("%d files, %d kept", len(out), len(Named(out)))
	}
	for _, x := range out[:2] {
		if x.File != "" {
			t.Errorf("%s was kept", x.Name)
		}
	}
	info, err := os.Stat(filepath.Join(f.dir, Named(out)[0]))
	if err != nil || info.Mode().Perm() != 0o600 || info.Size() != 100 {
		t.Fatal(info, err)
	}
	// An image past the bytes of a copy is listed only.
	big, err := f.Keep([]Source{source("big.png", png(MaxImageBytes+1))})
	if err != nil || len(Named(big)) != 0 || len(big) != 1 {
		t.Fatal(big, err)
	}
}

func TestPastTheRoomOfAllReportsNoFileIsKept(t *testing.T) {
	t.Parallel()
	f := FilesIn(t.TempDir())
	f.SetLimit(150)
	first, err := f.Keep([]Source{source("a.png", png(100))})
	if err != nil || len(Named(first)) != 1 {
		t.Fatal(first, err)
	}
	second, err := f.Keep([]Source{source("b.png", png(100))})
	if err != nil || len(Named(second)) != 0 || len(second) != 1 {
		t.Fatal(second, err)
	}
	f.Remove(Named(first)...)
	third, err := f.Keep([]Source{source("c.png", png(100))})
	if err != nil || len(Named(third)) != 1 {
		t.Fatal(third, err)
	}
}

func TestSweepRemovesWhatNoReportNames(t *testing.T) {
	t.Parallel()
	f := FilesIn(t.TempDir())
	out, err := f.Keep([]Source{source("a.png", png(100)), source("b.png", png(100))})
	if err != nil {
		t.Fatal(err)
	}
	names := Named(out)
	keep := map[string]bool{names[0]: true}
	if err := f.Sweep(keep, time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read(names[1]); err != nil {
		t.Fatal("a young file is being written:", err)
	}
	if err := f.Sweep(keep, time.Now().Add(2*time.Hour), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read(names[1]); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := f.Read(names[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read("../x"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
