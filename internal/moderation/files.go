// Package moderation keeps what a report holds beside its row: the copy of what was reported, cleaned for the
// database, and the images of it in DATA/reports.
package moderation

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/store"
)

// The limits of a copy.
const (
	// MaxText is the most of a page's text a copy holds.
	MaxText = 1 << 20
	// MaxImages and MaxImageBytes are the images one copy keeps.
	MaxImages     = 10
	MaxImageBytes = 20 << 20
	// MaxFiles is how many files a copy names, kept or not.
	MaxFiles = 100
	// MaxStore is what all the files of all reports may take; past it new copies keep no files.
	MaxStore = 2 << 30
)

// Dir is the directory of the files, under the data directory.
const Dir = "reports"

var fileName = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Clean makes a text one the database takes: PostgreSQL refuses invalid UTF-8 and NUL, and a page from a remote
// may hold them. It cuts at MaxText, at a whole character.
func Clean(s string) string {
	if len(s) > MaxText {
		n := MaxText
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "�")
}

// Source is a file of what is reported.
type Source struct {
	Name string
	Open func() (io.ReadCloser, int64, error)
}

// Files are the files of the reports of one data directory.
type Files struct {
	dir   string
	limit int64
	mu    sync.Mutex
	used  int64
	known bool
}

var stores sync.Map // data directory -> *Files

// FilesIn are the report files under a data directory; the same for the same directory.
func FilesIn(dataDir string) *Files {
	f, _ := stores.LoadOrStore(dataDir, &Files{dir: filepath.Join(dataDir, Dir), limit: MaxStore})
	return f.(*Files)
}

// SetLimit changes what the files may take (tests).
func (f *Files) SetLimit(n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limit = n
}

// count reads the directory once; with f.mu held.
func (f *Files) count() {
	if f.known {
		return
	}
	f.used, f.known = 0, true
	entries, _ := os.ReadDir(f.dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			f.used += info.Size()
		}
	}
}

// reserve takes n bytes of the room there is.
func (f *Files) reserve(n int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count()
	if f.used+n > f.limit {
		return false
	}
	f.used += n
	return true
}

func (f *Files) release(n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.known {
		f.used = max(f.used-n, 0)
	}
}

// put writes a file whole (under a temporary name, then renamed) with mode 0600, under a name of the server's own.
func (f *Files) put(b []byte) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	name := hex.EncodeToString(raw[:])
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(f.dir, ".new-*")
	if err != nil {
		return "", err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(f.dir, name))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return name, nil
}

// ImageType is the type of a raster image a copy keeps, by its bytes; "" for anything else.
func ImageType(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// Keep writes the first images of the sources, within the limits, and names every one: the others with their name
// and size only.
func (f *Files) Keep(sources []Source) ([]store.ReportFile, error) {
	var out []store.ReportFile
	images, total := 0, int64(0)
	for _, src := range sources {
		if len(out) >= MaxFiles {
			break
		}
		rc, size, err := src.Open()
		if err != nil {
			continue // a file the page names and the space does not have
		}
		item := store.ReportFile{Name: Clean(path.Base(src.Name)), Bytes: size, Type: mime.TypeByExtension(strings.ToLower(path.Ext(src.Name)))}
		head := make([]byte, 12)
		n, _ := io.ReadFull(rc, head)
		head = head[:n]
		if t := ImageType(head); t != "" {
			item.Type = t
			if images < MaxImages && total+size <= MaxImageBytes && f.reserve(size) {
				b, err := io.ReadAll(io.LimitReader(io.MultiReader(bytes.NewReader(head), rc), size+1))
				if err != nil || int64(len(b)) != size {
					f.release(size)
				} else if item.File, err = f.put(b); err != nil {
					f.release(size)
					_ = rc.Close()
					f.Remove(Named(out)...)
					return nil, err
				} else {
					images, total = images+1, total+size
				}
			}
		}
		_ = rc.Close()
		out = append(out, item)
	}
	return out, nil
}

// Named are the files that were kept.
func Named(files []store.ReportFile) []string {
	var out []string
	for _, x := range files {
		if x.File != "" {
			out = append(out, x.File)
		}
	}
	return out
}

// Read is a kept file.
func (f *Files) Read(name string) ([]byte, error) {
	if !fileName.MatchString(name) {
		return nil, os.ErrNotExist
	}
	return os.ReadFile(filepath.Join(f.dir, name))
}

// Remove deletes files by name (a name the server does not make is left alone).
func (f *Files) Remove(names ...string) {
	for _, n := range names {
		if !fileName.MatchString(n) {
			continue
		}
		p := filepath.Join(f.dir, n)
		info, err := os.Stat(p)
		if err == nil && os.Remove(p) == nil {
			f.release(info.Size())
		}
	}
}

// Sweep deletes the files that keep does not name and that are older than age (one whose row is being written is
// younger), and counts again what is left.
func (f *Files) Sweep(keep map[string]bool, now time.Time, age time.Duration) error {
	entries, err := os.ReadDir(f.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() || keep[e.Name()] || now.Sub(info.ModTime()) < age {
			continue
		}
		_ = os.Remove(filepath.Join(f.dir, e.Name()))
	}
	f.mu.Lock()
	f.known = false
	f.mu.Unlock()
	return nil
}
