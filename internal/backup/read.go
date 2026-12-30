package backup

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"strings"

	"petalbook.app/server/internal/store"
)

// ErrInvalid wraps every reason a file is not a whole, readable backup.
var ErrInvalid = errors.New("not a valid PetalBook backup")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// otherBaseline is the refusal of a backup whose tables are not this build's. It is
// store.ErrOtherBaseline, whose own words are about a database to be deleted.
type otherBaseline struct{ m *Manifest }

func (e *otherBaseline) Error() string {
	return fmt.Sprintf("the backup was made by another build of PetalBook, whose database is laid out differently (petalbook %s, schema baseline %s; this build has %s): use the build that made it to check or restore it",
		e.m.Petalbook, e.m.Baseline, store.BaselineHash())
}

func (e *otherBaseline) Unwrap() error { return store.ErrOtherBaseline }

// archive is a backup file opened for reading: its structure is checked, its
// entries are not read yet.
type archive struct {
	f       *os.File
	zr      *zip.Reader
	files   map[string]*zip.File
	entries map[string]Entry
	m       *Manifest
}

func (a *archive) Close() error { return a.f.Close() }

// maxJSON bounds the description entries a reader will load.
const maxJSON = 512 << 20

// openArchive opens a backup file and checks its structure: the end of the ZIP
// is there (a cut-off file has none), the first entry is the header and names a
// format this build reads, the last is the manifest, and the manifest lists every
// entry of the ZIP, once, and nothing else.
func openArchive(path string) (*archive, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		f.Close()
		return nil, invalid("%v", err)
	}
	a := &archive{f: f, zr: zr, files: map[string]*zip.File{}, entries: map[string]Entry{}}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	if len(zr.File) < 2 || zr.File[0].Name != HeaderName {
		return nil, invalid("the first entry is not %s", HeaderName)
	}
	if zr.File[len(zr.File)-1].Name != ManifestName {
		return nil, invalid("the last entry is not %s: the file is cut off or damaged", ManifestName)
	}
	for _, zf := range zr.File {
		if _, dup := a.files[zf.Name]; dup {
			return nil, invalid("entry %s appears twice", zf.Name)
		}
		a.files[zf.Name] = zf
	}
	var hdr Header
	if err := a.readJSON(HeaderName, &hdr); err != nil {
		return nil, err
	}
	if hdr.Format != FormatVersion {
		return nil, fmt.Errorf("this backup has format %d; this build reads format %d", hdr.Format, FormatVersion)
	}
	var m Manifest
	if err := a.readJSON(ManifestName, &m); err != nil {
		return nil, err
	}
	if m.Header != hdr {
		return nil, invalid("the header and the manifest disagree")
	}
	for _, e := range m.Entries {
		if _, dup := a.entries[e.Name]; dup {
			return nil, invalid("the manifest lists %s twice", e.Name)
		}
		if a.files[e.Name] == nil {
			return nil, invalid("the manifest lists %s, which is not in the file", e.Name)
		}
		a.entries[e.Name] = e
	}
	for name := range a.files {
		if name == ManifestName {
			continue
		}
		if _, ok := a.entries[name]; !ok {
			return nil, invalid("%s is in the file but not in the manifest", name)
		}
	}
	a.m = &m
	ok = true
	return a, nil
}

// readJSON reads a description entry. The manifest vouches for the other entries, and
// nothing vouches for it but the ZIP's own checksum, which the reader checks.
func (a *archive) readJSON(name string, v any) error {
	zf := a.files[name]
	if zf.UncompressedSize64 > maxJSON {
		return invalid("%s is too large", name)
	}
	rc, err := zf.Open()
	if err != nil {
		return invalid("%s: %v", name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return invalid("%s: %v", name, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return invalid("%s: %v", name, err)
	}
	return nil
}

// open returns an entry's content. Reading it to the end checks its size and
// SHA-256 against the manifest: a mismatch is an error instead of the end.
func (a *archive) open(name string) (io.ReadCloser, error) {
	e, ok := a.entries[name]
	if !ok {
		return nil, invalid("no entry %s", name)
	}
	rc, err := a.files[name].Open()
	if err != nil {
		return nil, invalid("%s: %v", name, err)
	}
	return &checked{rc: rc, h: sha256.New(), want: e}, nil
}

type checked struct {
	rc   io.ReadCloser
	h    hash.Hash
	want Entry
	n    int64
	done bool
}

func (c *checked) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	c.h.Write(p[:n])
	c.n += int64(n)
	if err == io.EOF && !c.done {
		c.done = true
		if c.n != c.want.Size {
			return n, invalid("%s: %d bytes, the manifest says %d", c.want.Name, c.n, c.want.Size)
		}
		if got := hex.EncodeToString(c.h.Sum(nil)); got != c.want.SHA256 {
			return n, invalid("%s: its SHA-256 does not match the manifest", c.want.Name)
		}
	} else if err != nil && err != io.EOF {
		err = invalid("%s: %v", c.want.Name, err)
	}
	return n, err
}

func (c *checked) Close() error { return c.rc.Close() }

// repoNames are the entry names under a repository's prefix, without it.
func (a *archive) repoSource(prefix string) repoSource {
	var names []string
	for _, e := range a.m.Entries {
		if rest, ok := strings.CutPrefix(e.Name, prefix+"/"); ok && rest != "index.db" {
			names = append(names, rest)
		}
	}
	return repoSource{names: names, open: func(rel string) (io.ReadCloser, error) { return a.open(prefix + "/" + rel) }}
}
