// Package backup writes, checks and restores a whole-site backup of a PetalBook
// data directory: one ZIP with the state database as a logical dump, the
// repositories of the spaces, the secret key and the few plain files that belong
// to people's data. The format is described in the README.
package backup

import (
	"archive/zip"
	"compress/flate"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// FormatVersion is the version of the backup's format. The database has a version of its
// own (Header.Schema): a change of a table is none of the format.
const FormatVersion = 1

// Names of the two entries that carry the description.
const (
	HeaderName   = "petalbook-backup.json"
	ManifestName = "manifest.json"
)

// Header is the first entry of a backup: enough to refuse one the program cannot
// read before anything else is looked at.
type Header struct {
	Format    int    `json:"format"`
	Petalbook string `json:"petalbook"` // the version of the program that wrote it
	Created   string `json:"created"`
	DB        string `json:"db"`       // sqlite or postgres: what the dump was read from
	Baseline  string `json:"baseline"` // the hash of the state database's schema
	Schema    int    `json:"schema"`   // and its number (internal/store/upgrade)
	Mode      string `json:"mode"`     // live or offline
}

// Entry is a file of the ZIP as the manifest knows it.
type Entry struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode"`
}

// TableInfo is what the manifest records of one table.
type TableInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Rows    int64    `json:"rows"`
}

// KeyInfo says where the server's key was read from and what it was.
type KeyInfo struct {
	Source      string `json:"source"` // file, env or none
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Totals are the counts of the summary.
type Totals struct {
	Spaces     int   `json:"spaces"`     // repositories copied for spaces
	Recycled   int   `json:"recycled"`   // repositories copied from the recycle bin
	Evicted    int   `json:"evicted"`    // spaces kept as their index alone
	Referenced int   `json:"referenced"` // spaces that live on their remote only
	Files      int   `json:"files"`
	Rows       int64 `json:"rows"`
	Bytes      int64 `json:"bytes"` // of the uncompressed entries
}

// Manifest is the last entry of a backup: every entry with its SHA-256, every
// table with its columns and count, every repository with its refs.
type Manifest struct {
	Header
	Entries    []Entry     `json:"entries"`
	Tables     []TableInfo `json:"tables"`
	Repos      []*RepoInfo `json:"repos"`
	Evicted    []string    `json:"evicted,omitempty"`    // ids of spaces whose index is in the backup
	Referenced []string    `json:"referenced,omitempty"` // ids of spaces whose content is on their remote only
	Missing    []string    `json:"missing,omitempty"`    // what the database names and the backup does not hold
	Warnings   []string    `json:"warnings,omitempty"`   // what the person making the backup should know (the key)
	Notes      []string    `json:"notes,omitempty"`      // what changed while the backup was made, and lost nothing, and what is kept elsewhere
	// Uncommitted are the spaces with changes that were saved and not yet committed
	// when they were copied: those changes are not in the backup.
	Uncommitted []string `json:"uncommitted,omitempty"`
	// RecycleCaches are the recycle items whose rows name a cache directory. The
	// index in it is rebuilt, but an item is only brought back with its directories.
	RecycleCaches []string `json:"recycle_caches,omitempty"`
	// Attachments are the files the server keeps on its own disk.
	Attachments AttachmentInfo `json:"attachments"`
	Totals      Totals         `json:"totals"`
	Key         KeyInfo        `json:"key"`
	Started     string         `json:"started"`
	Finished    string         `json:"finished"`
}

// Damaged are the repositories that are not whole.
func (m *Manifest) Damaged() []*RepoInfo {
	var out []*RepoInfo
	for _, r := range m.Repos {
		if r.Damaged != "" {
			out = append(out, r)
		}
	}
	return out
}

// Incomplete says whether something the database names is not in the backup, or not whole.
func (m *Manifest) Incomplete() bool { return len(m.Missing) > 0 || len(m.Damaged()) > 0 }

// Problems are the lines everyone who handles the backup is shown: what is missing or
// damaged, and the warnings.
func (m *Manifest) Problems() []string {
	var out []string
	for _, s := range m.Missing {
		out = append(out, "missing: "+s)
	}
	for _, r := range m.Damaged() {
		out = append(out, "damaged: "+r.problem())
	}
	for _, s := range m.Warnings {
		out = append(out, "warning: "+s)
	}
	return out
}

// problem names a damaged repository and what is wrong with it.
func (r *RepoInfo) problem() string {
	what := "space "
	if r.Kind == "recycled" {
		what = "recycle item "
	}
	return what + r.ID + ": " + r.Damaged
}

// zipOut writes the entries, hashing each while it streams.
type zipOut struct {
	zw      *zip.Writer
	stamp   time.Time
	entries []Entry
	bytes   int64
}

func newZipOut(w io.Writer, stamp time.Time) *zipOut {
	zw := zip.NewWriter(w)
	zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, flate.BestSpeed) })
	return &zipOut{zw: zw, stamp: stamp}
}

// put adds an entry whose content fn writes; the entry's size and SHA-256 are
// those of what fn wrote.
func (z *zipOut) put(name string, method uint16, mode fs.FileMode, fn func(w io.Writer) error) error {
	hdr := &zip.FileHeader{Name: name, Method: method, Modified: z.stamp}
	hdr.SetMode(mode.Perm())
	w, err := z.zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(w, h)}
	// An entry that fn failed to finish is still in the ZIP, whole as far as it goes:
	// it is listed with what was written, so the file stays consistent (the caller
	// decides what the failure means).
	err = fn(cw)
	z.entries = append(z.entries, Entry{Name: name, Size: cw.n, SHA256: hex.EncodeToString(h.Sum(nil)), Mode: uint32(mode.Perm())})
	z.bytes += cw.n
	return err
}

func (z *zipOut) putJSON(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return z.put(name, methodDeflate, 0o644, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))
		return err
	})
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// output is where the ZIP goes: stdout, or a file that is made whole beside its
// final name and moved into place when it is complete.
type output struct {
	w         io.Writer
	f         *os.File // nil for a stream
	tmp       string
	final     string
	overwrite bool
}

// openOutput prepares the output. out is "-" (the stream given), a directory (a
// file named for the time is made in it) or a path.
func openOutput(out string, stream io.Writer, overwrite bool, now time.Time) (*output, error) {
	if out == "-" {
		if stream == nil {
			stream = os.Stdout
		}
		return &output{w: stream}, nil
	}
	final := out
	if fi, err := os.Stat(out); err == nil && fi.IsDir() {
		final = filepath.Join(out, "petalbook-backup-"+now.UTC().Format("20060102T150405Z")+".zip")
	}
	if _, err := os.Lstat(final); err == nil && !overwrite {
		return nil, fmt.Errorf("%s exists: use --overwrite to replace it", final)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	dir, name := filepath.Split(final)
	if dir == "" {
		dir = "."
	}
	var r [6]byte
	if _, err := rand.Read(r[:]); err != nil {
		return nil, err
	}
	tmp := filepath.Join(dir, "."+name+".partial-"+hex.EncodeToString(r[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	return &output{w: f, f: f, tmp: tmp, final: final, overwrite: overwrite}, nil
}

// commit makes the file whole and puts it at its final name.
func (o *output) commit() error {
	if o.f == nil {
		return nil
	}
	if err := o.f.Sync(); err != nil {
		return err
	}
	if err := o.f.Close(); err != nil {
		return err
	}
	o.f = nil
	if !o.overwrite {
		// Not replacing: a file that appeared meanwhile is kept.
		if err := os.Link(o.tmp, o.final); err == nil {
			os.Remove(o.tmp)
		} else if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s exists: use --overwrite to replace it", o.final)
		} else if err := os.Rename(o.tmp, o.final); err != nil { // no hard links here
			return err
		}
	} else if err := os.Rename(o.tmp, o.final); err != nil {
		return err
	}
	o.tmp = ""
	if d, err := os.Open(filepath.Dir(o.final)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// abort removes what was made.
func (o *output) abort() {
	if o.f != nil {
		o.f.Close()
		o.f = nil
	}
	if o.tmp != "" {
		os.Remove(o.tmp)
		o.tmp = ""
	}
}

// Path is where the backup is, once it is committed ("" for a stream).
func (o *output) path() string { return o.final }
