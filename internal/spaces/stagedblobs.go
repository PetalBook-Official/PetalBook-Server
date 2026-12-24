package spaces

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
)

// The bytes of attachments that a device sent ahead of the change that names them
// (docs/api.md of Core, "Offline copies: the routes of a device"): files of
// DATA/device-blobs, a folder for each person, named by their SHA-256. The time of
// a file is when it was last sent, asked for or used, by the server's clock. A file
// that its owner may not write (stagedUsed) was used by a change that was applied: it
// counts no more, stays for a repeat of that change, and goes when room is needed.

const (
	stagedBlobsDir = "device-blobs"
	// StagedBlobAge is how long staged bytes are kept.
	StagedBlobAge = 24 * time.Hour
	// StagedMaxBytes and StagedMaxFiles are what a person may have staged at once.
	StagedMaxBytes = 1 << 30
	StagedMaxFiles = 10_000

	stagedUsed fs.FileMode = 0o400
	// stagedPeople is how many people's lists are kept in memory while they send
	// nothing.
	stagedPeople = 256
)

var blobSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidBlobSum says whether s is a SHA-256 in the form staged bytes are named by.
func ValidBlobSum(s string) bool { return blobSum.MatchString(s) }

// stagedBlobs is what is staged, in memory: a folder is listed when its person is
// first asked about, not for every upload.
type stagedBlobs struct {
	mu     sync.Mutex
	people map[string]*stagedFolder // by the name of the folder
}

// stagedFolder is the staged bytes of one person.
type stagedFolder struct {
	dir  string
	refs int // who holds it, under stagedBlobs.mu

	mu     sync.Mutex
	listed bool
	files  map[string]*stagedFile
	bytes  int64 // of all of them, the used ones too
	// coming is the room kept for what is on its way.
	coming, comingBytes int64
}

type stagedFile struct {
	size int64
	at   time.Time
	used bool
	held int // changes being applied that read it: it is not taken away
}

// stagedRoot is the folder of everybody's staged bytes; a server for one space keeps
// them where it keeps its state.
func (m *Manager) stagedRoot() string {
	if m.single != nil {
		return filepath.Join(m.single.StateDir(), stagedBlobsDir)
	}
	return filepath.Join(m.opt.DataDir, stagedBlobsDir)
}

// stagedName is the name of a person's folder. It is made from the id, so that no id
// can name another place.
func stagedName(userID string) string {
	sum := sha256.Sum256([]byte(userID))
	return hex.EncodeToString(sum[:16])
}

// stagedIn gives the folder with that name, locked. done unlocks it.
func (m *Manager) stagedIn(name string) (f *stagedFolder, done func()) {
	s := &m.staged
	s.mu.Lock()
	if s.people == nil {
		s.people = map[string]*stagedFolder{}
	}
	f = s.people[name]
	if f == nil {
		if len(s.people) >= stagedPeople {
			for n, o := range s.people {
				if o.refs == 0 {
					delete(s.people, n)
				}
			}
		}
		f = &stagedFolder{dir: filepath.Join(m.stagedRoot(), name)}
		s.people[name] = f
	}
	f.refs++
	s.mu.Unlock()
	f.mu.Lock()
	return f, func() {
		f.mu.Unlock()
		m.stagedDrop(f)
	}
}

func (m *Manager) stagedDrop(f *stagedFolder) {
	m.staged.mu.Lock()
	f.refs--
	m.staged.mu.Unlock()
}

// stagedKeep keeps the folder in memory, beyond done of stagedIn, until stagedDrop.
func (m *Manager) stagedKeep(f *stagedFolder) {
	m.staged.mu.Lock()
	f.refs++
	m.staged.mu.Unlock()
}

// list reads the folder, once.
func (f *stagedFolder) list() error {
	if f.listed {
		return nil
	}
	ents, err := os.ReadDir(f.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f.files, f.bytes = map[string]*stagedFile{}, 0
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && ValidBlobSum(e.Name()) && fi.Mode().IsRegular() {
			f.files[e.Name()] = &stagedFile{size: fi.Size(), at: fi.ModTime(), used: fi.Mode().Perm() == stagedUsed}
			f.bytes += fi.Size()
		}
	}
	f.listed = true
	return nil
}

func (f *stagedFolder) remove(sum string) {
	if b := f.files[sum]; b != nil {
		_ = os.Remove(filepath.Join(f.dir, sum))
		f.bytes -= b.size
		delete(f.files, sum)
	}
}

// expire removes what is too old.
func (f *stagedFolder) expire(now time.Time) {
	for sum, b := range f.files {
		if b.held == 0 && now.Sub(b.at) >= StagedBlobAge {
			f.remove(sum)
		}
	}
}

// touch notes that a file is asked for or used now; false when it is not there.
func (f *stagedFolder) touch(sum string, now time.Time) bool {
	b := f.files[sum]
	if b == nil {
		return false
	}
	if b.held == 0 && now.Sub(b.at) >= StagedBlobAge {
		f.remove(sum)
		return false
	}
	if err := os.Chtimes(filepath.Join(f.dir, sum), now, now); err != nil {
		f.remove(sum)
		return false
	}
	b.at = now
	return true
}

// StagedRoom keeps room for size bytes that a person is about to stage, until release;
// nil when they have as much as they may that no change has used yet. What changes have
// used makes room, the oldest first.
func (m *Manager) StagedRoom(userID string, size int64) (release func(), err error) {
	f, done := m.stagedIn(stagedName(userID))
	defer done()
	if err := f.list(); err != nil {
		return nil, err
	}
	f.expire(m.opt.Now())
	over := func() bool {
		return f.bytes+f.comingBytes+size > StagedMaxBytes || int64(len(f.files))+f.coming+1 > StagedMaxFiles
	}
	if over() {
		var used []string
		bytes, files := f.comingBytes+size, f.coming+1 // without what can go
		for sum, b := range f.files {
			if b.used && b.held == 0 {
				used = append(used, sum)
			} else {
				bytes, files = bytes+b.size, files+1
			}
		}
		if bytes > StagedMaxBytes || files > StagedMaxFiles {
			return nil, nil
		}
		slices.SortFunc(used, func(a, b string) int {
			return cmp.Or(f.files[a].at.Compare(f.files[b].at), cmp.Compare(a, b))
		})
		for _, sum := range used {
			if !over() {
				break
			}
			f.remove(sum)
		}
	}
	f.coming, f.comingBytes = f.coming+1, f.comingBytes+size
	m.stagedKeep(f)
	return sync.OnceFunc(func() {
		f.mu.Lock()
		f.coming, f.comingBytes = f.coming-1, f.comingBytes-size
		f.mu.Unlock()
		m.stagedDrop(f)
	}), nil
}

// StagingFile makes a file in the folder of a person's staged bytes. One that is
// left behind goes with the sweep, as its name is no SHA-256 and it gets old.
func (m *Manager) StagingFile(userID string) (*os.File, error) {
	f, done := m.stagedIn(stagedName(userID))
	defer done()
	if _, err := os.Stat(f.dir); err != nil {
		if err := os.MkdirAll(f.dir, 0o700); err != nil {
			return nil, err
		}
		root := filepath.Dir(f.dir)
		if err := errors.Join(m.syncDir(root), m.syncDir(filepath.Dir(root))); err != nil {
			_ = os.Remove(f.dir) // so that it is flushed when it is made again
			return nil, err
		}
	}
	tmp, err := os.CreateTemp(f.dir, ".up-*")
	if err != nil {
		return nil, err
	}
	now := m.opt.Now()
	_ = os.Chtimes(tmp.Name(), now, now)
	return tmp, nil
}

// KeepStaged makes a file of StagingFile, whose bytes have the SHA-256 sum, one of the
// staged ones, and closes it. When it returns nil they are on the disk, under their
// name.
func (m *Manager) KeepStaged(userID, sum string, tmp *os.File) error {
	fi, err := tmp.Stat()
	if err == nil {
		// The bytes before the name: after a power cut a name stands for all of them.
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	f, done := m.stagedIn(stagedName(userID))
	defer done()
	if err := f.list(); err != nil {
		return err
	}
	now := m.opt.Now()
	if err := os.Chtimes(tmp.Name(), now, now); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(f.dir, sum)); err != nil {
		return err
	}
	b := f.files[sum]
	if b == nil {
		b = &stagedFile{}
		f.files[sum] = b
	}
	f.bytes += fi.Size() - b.size
	b.size, b.at, b.used = fi.Size(), now, false
	if err := m.syncDir(f.dir); err != nil {
		f.remove(sum) // nobody is told that it is there
		return err
	}
	return nil
}

// HasStaged says whether a person has staged these bytes, which are then kept for
// another StagedBlobAge.
func (m *Manager) HasStaged(userID, sum string) (bool, error) {
	f, done := m.stagedIn(stagedName(userID))
	defer done()
	if err := f.list(); err != nil {
		return false, err
	}
	return f.touch(sum, m.opt.Now()), nil
}

// StagedBlob is a file of staged bytes that a change reads.
type StagedBlob struct {
	File string
	Size int64

	m      *Manager
	folder *stagedFolder
	of     *stagedFile
}

// HoldStaged gives the bytes a person staged to a change, until Release; nil when they
// are not there (any more). They are read whole: a file that is not what its name says
// is removed, and is not there.
func (m *Manager) HoldStaged(ctx context.Context, userID, sum string) (*StagedBlob, error) {
	f, done := m.stagedIn(stagedName(userID))
	if err := f.list(); err != nil {
		done()
		return nil, err
	}
	if !f.touch(sum, m.opt.Now()) {
		done()
		return nil, nil
	}
	of := f.files[sum]
	of.held++
	m.stagedKeep(f)
	b := &StagedBlob{File: filepath.Join(f.dir, sum), Size: of.size, m: m, folder: f, of: of}
	done()

	got, n, err := sumOfFile(ctx, b.File)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		b.Release(false)
		return nil, err
	}
	if got != sum || n != b.Size {
		m.log.Warn("staged bytes were not what their name says, and were removed", "file", b.File, "bytes", n)
		f.mu.Lock()
		if f.files[sum] == of {
			f.remove(sum)
		}
		f.mu.Unlock()
		b.Release(false)
		return nil, nil
	}
	return b, nil
}

// Release ends the use; applied says that the change was applied.
func (b *StagedBlob) Release(applied bool) {
	b.folder.mu.Lock()
	b.of.held--
	if applied && !b.of.used {
		b.of.used = true
		// Without the mark on the disk it counts again after a restart.
		_ = os.Chmod(b.File, stagedUsed)
	}
	b.folder.mu.Unlock()
	b.m.stagedDrop(b.folder)
}

func sumOfFile(ctx context.Context, name string) (string, int64, error) {
	in, err := os.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		k, err := in.Read(buf)
		h.Write(buf[:k])
		n += int64(k)
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), n, nil
		}
		if err != nil {
			return "", 0, err
		}
	}
}

// SweepStagedBlobs removes the staged bytes that are too old, of everybody, and what
// uploads that died have left.
func (m *Manager) SweepStagedBlobs(ctx context.Context) error {
	people, err := os.ReadDir(m.stagedRoot())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return err
	}
	for _, p := range people {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !p.IsDir() {
			continue
		}
		if err := m.sweepStaged(p.Name()); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) sweepStaged(name string) error {
	f, done := m.stagedIn(name)
	defer done()
	if err := f.list(); err != nil {
		return err
	}
	now := m.opt.Now()
	f.expire(now)
	ents, err := os.ReadDir(f.dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && f.files[e.Name()] == nil && now.Sub(fi.ModTime()) >= StagedBlobAge {
			_ = os.Remove(filepath.Join(f.dir, e.Name()))
		}
	}
	_ = os.Remove(f.dir) // when it is empty; an upload makes it again
	return nil
}
