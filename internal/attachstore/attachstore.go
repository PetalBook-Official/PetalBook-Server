// Package attachstore manages the files of the attachments the server keeps on
// its own disk: DATA/attachments/<space id>/<object id>, one file each, in
// folders of mode 0700 with files of mode 0600. It knows no database. What a
// file is, and whether it may be read or deleted, is the rows' to say: a row
// is there before its file and goes after it, so this package never lists the
// disk to find what to delete (List is for the check command alone).
//
// The folder belongs to one database, told by DATA/attachments/store-id. A
// disk that is not mounted must not look like an empty store, so the folder is
// made only for a database that has none, and everything that writes, deletes
// or finds a file missing looks at the id first.
//
// A file is written at its final name, which is used once and never again: a
// hard link to a finished upload, a new file, or, when the space has the same
// contents already, a hard link to the file of that object (File.Same). So a file
// is never changed, and the file system frees its room with the last object that
// has it. It is flushed, and its folder,
// before Put returns. A failed flush is never tried again on the same file:
// what it left is removed, and another try makes a new one.
//
// Deletes are held off by a lock on DATA/attachments/deletes.lock, which a
// backup shares and a batch of deletes takes alone (see ShareDeletes).
package attachstore

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"petalbook.app/core/engine/page"
)

// The errors, to be told apart with errors.Is. A file that is not there is
// fs.ErrNotExist, and a name that is taken fs.ErrExist. ErrNotMounted,
// ErrNoID and ErrOtherID are each also ErrWrongStore.
var (
	// ErrFull: the disk, or the server's share of it, has no room.
	ErrFull = errors.New("attachstore: no room on the disk")
	// ErrWrongStore: the folder is not the one the database's rows belong to.
	ErrWrongStore = errors.New("attachstore: not the folder of this database")
	// ErrNotMounted: the folder is not there, or has nothing in it.
	ErrNotMounted = fmt.Errorf("%w: the folder is missing or empty (is the disk mounted?)", ErrWrongStore)
	// ErrNoID: the folder has no store-id, or one that is none.
	ErrNoID = fmt.Errorf("%w: it has no usable store-id", ErrWrongStore)
	// ErrOtherID: the folder's store-id is another.
	ErrOtherID = fmt.Errorf("%w: its store-id is another", ErrWrongStore)
	// ErrName: not the name of a space or of an object.
	ErrName = errors.New("attachstore: not a valid name")
	// ErrNotRegular: a link, or something else that is not a plain file, or not
	// a plain folder where one belongs.
	ErrNotRegular = errors.New("attachstore: a link or a special file")
	// ErrFlush: something could not be put on the disk.
	ErrFlush = errors.New("attachstore: could not flush to the disk")
	// ErrNotEmpty: a space's folder that still has files, or is being written.
	ErrNotEmpty = errors.New("attachstore: the folder is in use")
	// ErrLocked: the lock for deletes was not to be had in time.
	ErrLocked = errors.New("attachstore: the lock for deletes is held")
)

const (
	idFile   = "store-id"
	lockFile = "deletes.lock"
	turnFile = "deletes.next" // who takes lockFile next (lock.go)

	dirMode  fs.FileMode = 0o700
	fileMode fs.FileMode = 0o600
)

var objectID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// NewObjectID is the name for a new file: 32 hex digits of crypto/rand.
func NewObjectID() string {
	var b [16]byte
	rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

// ValidObjectID says whether s has the shape of an object id.
func ValidObjectID(s string) bool { return objectID.MatchString(s) }

// Options says which folder is expected.
type Options struct {
	// StoreID is the database's attachment_store.store_id.
	StoreID string
	// New says that the database has no attachment_store row: a folder is made,
	// or the id of the one that is there is taken over, and the caller writes
	// Store.ID into the row. Exactly one of StoreID and New is given, so that a
	// row that could not be read never passes for none.
	New bool
	// Room says whether the disk has room for more bytes and still keeps the
	// server's reserve; nil asks nothing. A hard link takes no room.
	Room func(more int64) bool

	ops *ops // the tests'
}

// ops is what a test may break. A nil field is the system's.
type ops struct {
	link     func(old, new string) error
	write    func(*os.File, io.Reader) (int64, error)
	syncFile func(*os.File) error
	syncDir  func(string) error
}

func (o *ops) withDefaults() ops {
	var out ops
	if o != nil {
		out = *o
	}
	if out.link == nil {
		out.link = os.Link
	}
	if out.write == nil {
		out.write = func(f *os.File, r io.Reader) (int64, error) { return io.Copy(f, r) }
	}
	if out.syncFile == nil {
		out.syncFile = (*os.File).Sync
	}
	if out.syncDir == nil {
		out.syncDir = syncDir
	}
	return out
}

// Store is the folder, opened. It is safe for concurrent use. The server's
// process holds DATA/serve.lock, so it alone writes there.
type Store struct {
	dir  string
	id   string
	room func(int64) bool
	ops  ops

	slots chan struct{} // the files being made, at most AtOnce

	mu sync.Mutex
	// placed is the space folders whose entry in dir is on the disk.
	placed map[string]bool
	// writing counts the calls of Put at work in a space folder.
	writing map[string]int
}

// Open opens the folder at dir, DATA/attachments. With a StoreID the folder
// must be there and have that id: ErrNotMounted, ErrNoID or ErrOtherID
// otherwise, and nothing is made or changed.
func Open(dir string, o Options) (*Store, error) {
	if o.New == (o.StoreID != "") {
		return nil, errors.New("attachstore: give either the store's id or that there is none")
	}
	s := &Store{
		dir: filepath.Clean(dir), id: o.StoreID, room: o.Room, ops: o.ops.withDefaults(),
		slots: make(chan struct{}, AtOnce), placed: map[string]bool{}, writing: map[string]int{},
	}
	if o.New {
		if err := s.make(); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err := s.Check(); err != nil {
		return nil, err
	}
	return s, nil
}

// MakeRestored makes the folder for a database that was restored from a backup and
// names a folder already: a new one, with that id, for the files that come with the
// backup. A folder that is there is fs.ErrExist and is left as it is; after another
// error nothing is left.
func MakeRestored(dir, storeID string) (*Store, error) {
	if !ValidObjectID(storeID) {
		return nil, fmt.Errorf("%w: store-id %q", ErrName, storeID)
	}
	dir = filepath.Clean(dir)
	if err := os.Mkdir(dir, dirMode); err != nil {
		return nil, classify(err)
	}
	s := &Store{
		dir: dir, id: storeID, ops: (*ops)(nil).withDefaults(),
		slots: make(chan struct{}, AtOnce), placed: map[string]bool{}, writing: map[string]int{},
	}
	err := s.writeID(storeID)
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if err == nil {
			err = s.flushDir(d)
		}
	}
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	s.makeLockFiles()
	return s, nil
}

// ID is the store's id.
func (s *Store) ID() string { return s.id }

// Check looks that the folder is still the database's: a disk can go away
// while the server runs.
func (s *Store) Check() error {
	fi, err := os.Lstat(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotMounted
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %w: %s", ErrWrongStore, ErrNotRegular, s.dir)
	}
	id, err := s.readID()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		empty, err := isEmpty(s.dir)
		if err != nil {
			return err
		}
		if empty {
			return ErrNotMounted
		}
		return ErrNoID
	case err != nil:
		return err
	case id != s.id:
		return ErrOtherID
	}
	return nil
}

func isEmpty(dir string) (bool, error) {
	d, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer d.Close()
	if _, err := d.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return false, nil
}

func (s *Store) readID() (string, error) {
	f, fi, err := openRegular(filepath.Join(s.dir, idFile))
	if errors.Is(err, ErrNotRegular) {
		return "", fmt.Errorf("%w: %w", ErrNoID, err)
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if fi.Size() > 64 {
		return "", ErrNoID
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if !ValidObjectID(id) {
		return "", ErrNoID
	}
	return id, nil
}

// make makes the folder for a database that has none. The id is written under
// another name, flushed and renamed, so that a stop leaves no half of it. A
// folder that has an id already (a stop before the row was written) keeps it.
func (s *Store) make() error {
	err := os.Mkdir(s.dir, dirMode)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return classify(err)
	}
	newFolder := err == nil
	if err := isFolder(s.dir); err != nil {
		return err
	}
	if err := os.Chmod(s.dir, dirMode); err != nil {
		return err
	}
	id, err := s.readID()
	made := errors.Is(err, fs.ErrNotExist)
	switch {
	case made:
		id = NewObjectID()
		if err := s.writeID(id); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	s.id = id
	// Also for a folder that was there: the stop may have come before this.
	for _, d := range []string{s.dir, filepath.Dir(s.dir)} {
		if err := s.flushDir(d); err != nil {
			if made {
				// Written again next time rather than flushed again.
				os.Remove(filepath.Join(s.dir, idFile))
			}
			if newFolder {
				os.Remove(s.dir)
			}
			return err
		}
	}
	s.makeLockFiles()
	return nil
}

func (s *Store) writeID(id string) error {
	tmp := filepath.Join(s.dir, idFile+"."+NewObjectID()+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return classify(err)
	}
	_, err = s.ops.write(f, strings.NewReader(id+"\n"))
	if err == nil {
		err = s.flush(f)
	}
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("%w: %w", ErrFlush, cerr)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(s.dir, idFile))
	}
	if err != nil {
		os.Remove(tmp)
		return classify(err)
	}
	return nil
}

func (s *Store) flush(f *os.File) error {
	if err := s.ops.syncFile(f); err != nil {
		return classify(fmt.Errorf("%w: %w", ErrFlush, err))
	}
	return nil
}

func (s *Store) flushDir(dir string) error {
	if err := s.ops.syncDir(dir); err != nil {
		return classify(fmt.Errorf("%w: %w", ErrFlush, err))
	}
	return nil
}

// classify adds ErrFull to an error that a full disk made.
func classify(err error) error {
	if err != nil && !errors.Is(err, ErrFull) && noRoom(err) {
		return fmt.Errorf("%w: %w", ErrFull, err)
	}
	return err
}

// isFolder is nil for a folder that is no link.
func isFolder(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s", ErrNotRegular, dir)
	}
	return nil
}

// openRegular opens a plain file for reading, without following a link and
// without waiting for a pipe.
func openRegular(name string) (*os.File, fs.FileInfo, error) {
	f, err := openNoFollow(name)
	if err != nil {
		if fi, lerr := os.Lstat(name); lerr == nil && !fi.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, name)
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%w: %s", ErrNotRegular, name)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// spaceDir is the folder of a space.
func (s *Store) spaceDir(space string) (string, error) {
	if !page.ValidID(space) {
		return "", fmt.Errorf("%w: space %q", ErrName, space)
	}
	return filepath.Join(s.dir, space), nil
}
