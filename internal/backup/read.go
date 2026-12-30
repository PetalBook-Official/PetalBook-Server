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
	"petalbook.app/server/internal/store/upgrade"
)

// ErrInvalid wraps every reason a file is not a whole, readable backup.
var ErrInvalid = errors.New("not a valid PetalBook backup")

// errNewerFormat: the file may be whole, and this build cannot tell.
var errNewerFormat = errors.New("the backup was made by a newer version of PetalBook")

// Unreadable says that err is not about the file, which may be whole, but about this
// build, which cannot check or restore it.
func Unreadable(err error) bool {
	var other *otherSchema
	return errors.Is(err, errNewerFormat) || errors.As(err, &other)
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// otherSchema is the refusal of a backup whose tables this build can neither load nor
// upgrade. It is store's error, whose own words are about a database.
type otherSchema struct {
	m   *Manifest
	c   *store.Schema
	err error
}

func (e *otherSchema) Error() string {
	made := fmt.Sprintf("petalbook %s, database schema %d %s; this build has %d %s", e.m.Petalbook, e.m.Schema, e.m.Baseline, e.c.Version(), e.c.Hash())
	switch {
	case errors.Is(e.err, store.ErrNewer):
		return "the backup was made by a newer version of PetalBook (" + made + "): use that version, or a later one, to check or restore it"
	case errors.Is(e.err, store.ErrTooOld):
		return "the backup was made by a version of PetalBook that this one no longer upgrades (" + made + "): restore it with an earlier version, upgrade that, and make a new backup"
	}
	return "the backup was made by another build of PetalBook, whose database is laid out differently (" + made + "): use the build that made it to check or restore it"
}

func (e *otherSchema) Unwrap() error { return e.err }

// schemaOf is the version of the database a backup holds: the one of c, or an earlier
// one that c upgrades. Any other is refused.
func schemaOf(c *store.Schema, m *Manifest) (int, error) {
	if err := c.Check(m.Schema, m.Baseline); err != nil && !errors.Is(err, store.ErrOlder) {
		return 0, &otherSchema{m, c, err}
	}
	return m.Schema, nil
}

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
	if hdr.Format > FormatVersion {
		return nil, fmt.Errorf("%w (petalbook %s, format %d; this build reads format %d): use that version, or a later one", errNewerFormat, hdr.Petalbook, hdr.Format, FormatVersion)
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
	if m.Schema == 0 {
		m.Schema = upgrade.First // from before backups had the number; the hash still decides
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
