package backup

// Copying a Git repository while it is in use, by reading its files. See the
// design: refs are captured with git first, then the loose objects, then the
// packs (listed after the loose objects, and again until nothing changes), so
// that every object a captured ref reaches is in what is copied: repack writes
// a new pack before it removes the old one or the loose copies, and nothing
// here ever deletes an unreachable object.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/lowprio"
)

// ZIP methods, as archive/zip names them.
const (
	methodStore   = 0
	methodDeflate = 8
)

// entrySink is where a repository's entries go.
type entrySink interface {
	// put adds an entry whose content fn writes.
	put(name string, method uint16, mode fs.FileMode, fn func(w io.Writer) error) error
}

// copyBufSize is the buffer of a copy; paceEvery the bytes between two rests.
const (
	copyBufSize = 1 << 20
	paceEvery   = 4 << 20
)

// copier copies bytes with one buffer, resting between chunks.
type copier struct {
	ctx   context.Context
	pacer *lowprio.Pacer // nil: no rests
	buf   []byte
	// sink is the first error of writing the output (nil: none is known). It ends the
	// backup, where an error of reading one repository does not.
	sink func() error
}

// fatal is what ends the whole backup, whatever is being copied: a cancelled context,
// or an output that cannot be written.
func (c *copier) fatal() error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.sink != nil {
		return c.sink()
	}
	return nil
}

func newCopier(ctx context.Context, p *lowprio.Pacer) *copier {
	return &copier{ctx: ctx, pacer: p, buf: make([]byte, copyBufSize)}
}

// rest waits between two steps when pacing is on, and reports a cancelled context.
func (c *copier) rest() error {
	if c.pacer != nil {
		return c.pacer.Wait(c.ctx)
	}
	return c.ctx.Err()
}

// from is a function for entrySink.put that copies src.
func (c *copier) from(src io.Reader) func(w io.Writer) error {
	return func(w io.Writer) error { _, err := c.copy(w, src); return err }
}

func (c *copier) copy(dst io.Writer, src io.Reader) (int64, error) {
	var total, acc int64
	for {
		n, rerr := src.Read(c.buf)
		if n > 0 {
			if _, werr := dst.Write(c.buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
			acc += int64(n)
			if acc >= paceEvery {
				acc = 0
				if err := c.rest(); err != nil {
					return total, err
				}
			}
		}
		if rerr == io.EOF {
			return total, c.ctx.Err()
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

// RepoInfo is what the manifest records of one copied repository.
type RepoInfo struct {
	Prefix  string      `json:"prefix"` // the entries' common name, spaces/<id> or recycle/<item>
	Kind    string      `json:"kind"`   // clone, recycled
	ID      string      `json:"id"`
	HeadRef string      `json:"head_ref,omitempty"` // the branch HEAD names, or "" when it is detached
	HeadOID string      `json:"head_oid,omitempty"` // what HEAD resolves to; "" for an unborn branch
	Refs    [][2]string `json:"refs"`               // name, object id
	// Damaged says what is wrong with a repository that is not whole: found when it
	// was copied, or by the restore.
	Damaged string `json:"damaged,omitempty"`

	// empty are the loose objects that are files of no length, as a power cut leaves
	// them, and that no pack holds. They are not copied.
	empty []string
}

// repoHooks lets a test interfere at the moments a live repository can change.
type repoHooks struct {
	// afterRefs is called once the refs are captured, afterLooseDir after a loose
	// fan-out directory was listed and before its first object is opened (once per
	// repository), and beforePack before a pack's files are opened.
	beforeRefs     func()
	afterRefs      func()
	afterLooseList func()
	beforePack     func(idxPath string)
}

var errAlternates = errors.New("the repository borrows objects from another (objects/info/alternates) and cannot be copied alone")

// errRepoGone: the repository moved or changed while it was copied, so what was copied cannot be trusted.
var errRepoGone = errors.New("the repository moved away or changed while it was copied")

// copyRepo copies the repository whose Git directory is gitDir into entries
// named prefix/.... It returns what the manifest records.
func copyRepo(ctx context.Context, out entrySink, cp *copier, gitDir, prefix string, hooks *repoHooks) (*RepoInfo, error) {
	if fi, err := os.Stat(gitDir); err != nil || !fi.IsDir() {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", gitDir, errRepoGone)
		}
		if err == nil {
			err = errors.New("not a directory")
		}
		return nil, fmt.Errorf("%s: %w", gitDir, err)
	}
	// The objects directory as it is now: a different one at the end is another repository.
	first, err := os.Stat(filepath.Join(gitDir, "objects"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", gitDir, errRepoGone)
	}
	same := func() bool {
		now, err := os.Stat(filepath.Join(gitDir, "objects"))
		return err == nil && os.SameFile(first, now)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "objects", "info", "alternates")); err == nil {
		return nil, fmt.Errorf("%s: %w", gitDir, errAlternates)
	}
	// 1. The refs, by git: it copes with a ref that moves, and with packed-refs.
	info := &RepoInfo{Prefix: prefix}
	if hooks != nil && hooks.beforeRefs != nil {
		hooks.beforeRefs()
	}
	if err := captureRefs(ctx, gitDir, info); err != nil {
		if _, serr := os.Stat(gitDir); serr != nil {
			return nil, fmt.Errorf("%s: %w", gitDir, errRepoGone)
		}
		return nil, fmt.Errorf("%s: %w", gitDir, err)
	}
	if hooks != nil && hooks.afterRefs != nil {
		hooks.afterRefs()
	}
	objects := filepath.Join(gitDir, "objects")
	want := map[string]bool{}
	for _, r := range info.Refs {
		want[r[1]] = true
	}
	if info.HeadOID != "" {
		want[info.HeadOID] = true
	}
	found := map[string]bool{}
	gone := func(err error) error {
		if err != nil {
			return err
		}
		if !same() {
			return fmt.Errorf("%s: %w", gitDir, errRepoGone)
		}
		return nil
	}
	// 2. The loose objects, all in one entry.
	var empty []string
	if err := out.put(prefix+"/loose", methodStore, 0o644, func(w io.Writer) error {
		var err error
		empty, err = copyLoose(ctx, w, cp, objects, want, found, nil, hooks)
		return err
	}); err != nil {
		return info, fmt.Errorf("%s: %w", gitDir, err)
	}
	// 3. The packs, listed after the loose objects. A pack may have what an empty file lacks.
	look := maps.Clone(want)
	for _, oid := range empty {
		look[oid] = true
	}
	if err := copyPacks(ctx, out, cp, filepath.Join(objects, "pack"), prefix, look, found, nil, same, hooks); err != nil {
		return info, fmt.Errorf("%s: %w", gitDir, err)
	}
	for _, oid := range empty {
		if !found[oid] && want[oid] {
			return info, fmt.Errorf("the object %s that a ref names is an empty file", oid)
		}
		if !found[oid] {
			info.empty = append(info.empty, oid)
		}
	}
	// Whatever was read, the copy is whole only if every object a ref names is in it.
	if err := gone(nil); err != nil {
		return info, err
	}
	for oid := range want {
		if !found[oid] {
			return info, fmt.Errorf("%s: the object %s that a ref names was not found: %w", gitDir, oid, errRepoGone)
		}
	}
	return info, copyGitFiles(out, gitDir, prefix)
}

// copyGitFiles copies what a restore needs to know about the repository.
func copyGitFiles(out entrySink, gitDir, prefix string) error {
	for _, f := range []struct{ rel, name string }{{"config", "git/config"}, {"info/exclude", "git/info/exclude"}, {"shallow", "git/shallow"}} {
		data, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(f.rel)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := out.put(prefix+"/"+f.name, methodDeflate, 0o644, func(w io.Writer) error {
			_, err := w.Write(data)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// captureRefs reads the refs and HEAD by git (Core's gitstore): it copes with a
// ref that moves, and with packed-refs. HEAD is taken from the refs read, which
// keeps the two the same when a commit lands between the reads.
func captureRefs(ctx context.Context, gitDir string, info *RepoInfo) error {
	snap, err := gitstore.New(gitstore.Options{Dir: gitDir}).SnapshotRefs(ctx)
	if err != nil {
		return err
	}
	info.Refs, info.HeadRef, info.HeadOID = snap.Refs, snap.HeadRef, snap.HeadOID
	return nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// copyLoose writes the loose objects as repeated [uvarint len(name)][name]
// [uvarint len][bytes], name being "ab/cdef...". A file that is gone was packed,
// and the packs have it. An empty file is no object, and its id is returned. With dmg, what
// cannot be read is noted there and passed over.
func copyLoose(ctx context.Context, w io.Writer, cp *copier, objects string, want, found map[string]bool, dmg *damage, hooks *repoHooks) (empty []string, err error) {
	if _, err := os.Stat(objects); err != nil {
		return nil, errRepoGone
	}
	hooked := false
	var hdr [2 * binary.MaxVarintLen64]byte
	for i := 0; i < 256; i++ {
		d := fmt.Sprintf("%02x", i)
		ents, err := os.ReadDir(filepath.Join(objects, d))
		if errors.Is(err, fs.ErrNotExist) {
			if _, serr := os.Stat(objects); serr != nil {
				return nil, errRepoGone // the directory is not empty: it is gone
			}
			continue
		}
		if err != nil && dmg == nil {
			return nil, err
		}
		if err != nil {
			dmg.add("the objects %s/ cannot be read (%v)", d, reason(err))
		}
		if len(ents) > 0 && !hooked {
			hooked = true
			if hooks != nil && hooks.afterLooseList != nil {
				hooks.afterLooseList()
			}
		}
		for _, e := range ents {
			n := e.Name()
			if (len(n) != 38 && len(n) != 62) || !isHex(n) {
				continue // tmp_obj_*, or something that is not an object
			}
			f, err := os.Open(filepath.Join(objects, d, n))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil && dmg != nil {
				dmg.add("the object %s cannot be read (%v)", d+n, reason(err))
				continue
			}
			if err != nil {
				return nil, err
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return nil, err
			}
			if fi.Size() == 0 {
				f.Close()
				empty = append(empty, d+n)
				continue
			}
			name := d + "/" + n
			k := binary.PutUvarint(hdr[:], uint64(len(name)))
			if _, err := w.Write(hdr[:k]); err != nil {
				f.Close()
				return nil, err
			}
			if _, err := io.WriteString(w, name); err != nil {
				f.Close()
				return nil, err
			}
			k = binary.PutUvarint(hdr[:], uint64(fi.Size()))
			if _, err := w.Write(hdr[:k]); err != nil {
				f.Close()
				return nil, err
			}
			var src io.Reader = f
			if dmg != nil {
				src = io.LimitReader(f, fi.Size())
			}
			got, err := cp.copy(w, src)
			f.Close()
			if err == nil && got != fi.Size() {
				err = fmt.Errorf("loose object %s changed while it was copied", name)
			}
			if err != nil {
				if dmg == nil || cp.fatal() != nil {
					return nil, err
				}
				// The length is written: the entry stays readable, the object does not.
				if _, err := io.CopyN(w, zeros{}, fi.Size()-got); err != nil {
					return nil, err
				}
				dmg.add("the object %s cannot be read (%v)", d+n, reason(err))
				continue
			}
			if want[d+n] {
				found[d+n] = true
			}
		}
		if err := cp.rest(); err != nil {
			return nil, err
		}
	}
	return empty, nil
}

// zeros reads as zeros without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// packExts are the files that belong to a pack; the first two are required.
var packExts = []string{".idx", ".pack", ".rev", ".promisor", ".bitmap", ".mtimes"}

// maxPackRounds bounds how often the packs are listed again.
const maxPackRounds = 50

func copyPacks(ctx context.Context, out entrySink, cp *copier, dir, prefix string, want, found map[string]bool, dmg *damage, same func() bool, hooks *repoHooks) error {
	done := map[string]bool{}
	for round := 0; ; round++ {
		if round >= maxPackRounds {
			return fmt.Errorf("%s: the packs kept changing while they were copied", dir)
		}
		if !same() {
			return errRepoGone
		}
		ents, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return errRepoGone // objects/pack exists in every repository
		}
		if err != nil {
			if dmg != nil {
				dmg.add("the packs cannot be read (%v)", reason(err))
				return nil
			}
			return err
		}
		var names []string
		for _, e := range ents {
			if n := e.Name(); strings.HasPrefix(n, "pack-") && strings.HasSuffix(n, ".idx") {
				names = append(names, strings.TrimSuffix(n, ".idx"))
			}
		}
		again := false
		for _, name := range names {
			if done[name] {
				continue
			}
			if hooks != nil && hooks.beforePack != nil {
				hooks.beforePack(filepath.Join(dir, name+".idx"))
			}
			ok, err := copyPack(out, cp, dir, name, prefix, want, found, dmg)
			if !ok && err == nil && dmg != nil && round > 2 {
				dmg.add("the pack %s is not whole", name)
				ok = true
			}
			if err != nil {
				return err
			}
			if !ok {
				again = true // gone: a repack replaced it, so list again
				continue
			}
			done[name] = true
		}
		if !again {
			return nil
		}
		if err := cp.rest(); err != nil {
			return err
		}
	}
}

// copyPack copies one pack's files. It reports false when the pack is gone. With dmg, a
// pack whose index is damaged is copied without it: an index can be made again from it.
func copyPack(out entrySink, cp *copier, dir, name, prefix string, want, found map[string]bool, dmg *damage) (bool, error) {
	type opened struct {
		ext string
		f   *os.File
	}
	var files []opened
	closeAll := func() {
		for _, o := range files {
			o.f.Close()
		}
	}
	for _, ext := range packExts {
		f, err := os.Open(filepath.Join(dir, name+ext))
		if errors.Is(err, fs.ErrNotExist) {
			if ext == ".idx" || ext == ".pack" {
				closeAll()
				return false, nil
			}
			continue
		}
		if err != nil {
			if dmg != nil {
				dmg.add("the pack file %s cannot be read (%v)", name+ext, reason(err))
				if ext == ".idx" || ext == ".pack" {
					closeAll()
					return true, nil
				}
				continue
			}
			closeAll()
			return false, err
		}
		files = append(files, opened{ext, f})
	}
	defer closeAll()
	noIndex := false
	for _, o := range files {
		if noIndex && o.ext != ".pack" {
			continue
		}
		if o.ext == ".idx" {
			err := idxHas(o.f, want, found)
			if err == nil && dmg != nil {
				// Read once before it is written: an entry cut short would not pass for an index.
				if _, err = io.Copy(io.Discard, o.f); err == nil {
					_, err = o.f.Seek(0, io.SeekStart)
				}
			}
			if err != nil && dmg == nil {
				return false, err
			}
			if err != nil {
				dmg.add("the index of the pack %s is damaged (%v)", name, reason(err))
				noIndex = true
				continue
			}
		}
		if err := out.put(prefix+"/pack/"+name+o.ext, methodStore, 0o644, func(w io.Writer) error {
			_, err := cp.copy(w, o.f)
			return err
		}); err != nil {
			if dmg == nil || cp.fatal() != nil {
				return false, err
			}
			dmg.add("the pack file %s cannot be read (%v)", name+o.ext, reason(err))
		}
	}
	return true, nil
}

// idxHas notes which of the wanted objects a pack index (version 2) lists, by
// searching its sorted name table in place.
func idxHas(f *os.File, want, found map[string]bool) error {
	const head = 8 + 256*4
	var h [head]byte
	if _, err := f.ReadAt(h[:], 0); err != nil || string(h[:4]) != "\377tOc" || binary.BigEndian.Uint32(h[4:8]) != 2 {
		return fmt.Errorf("%s is not a version 2 pack index", f.Name())
	}
	n := int64(binary.BigEndian.Uint32(h[head-4:]))
	// Each object has a name (20 bytes or more), a checksum and an offset; two sums end the file.
	if fi, err := f.Stat(); err != nil || fi.Size() < head+n*28+40 {
		return fmt.Errorf("%s is cut short", f.Name())
	}
	buf := make([]byte, 32)
	for oid := range want {
		if found[oid] {
			continue
		}
		raw, err := hex.DecodeString(oid)
		if err != nil || len(raw) == 0 || len(raw) > len(buf) {
			continue
		}
		lo, hi := int64(0), n
		for lo < hi {
			mid := (lo + hi) / 2
			if _, err := f.ReadAt(buf[:len(raw)], head+mid*int64(len(raw))); err != nil {
				return err
			}
			switch c := bytes.Compare(buf[:len(raw)], raw); {
			case c == 0:
				found[oid] = true
				lo, hi = 0, 0
			case c < 0:
				lo = mid + 1
			default:
				hi = mid
			}
		}
	}
	return nil
}
