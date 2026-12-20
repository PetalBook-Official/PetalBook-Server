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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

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
}

// repoHooks lets a test interfere at the moments a live repository can change.
type repoHooks struct {
	// beforePack is called before a pack's files are opened.
	beforePack func(idxPath string)
}

var errAlternates = errors.New("the repository borrows objects from another (objects/info/alternates) and cannot be copied alone")

// copyRepo copies the repository whose Git directory is gitDir into entries
// named prefix/.... It returns what the manifest records.
func copyRepo(ctx context.Context, out entrySink, cp *copier, gitDir, prefix string, hooks *repoHooks) (*RepoInfo, error) {
	if fi, err := os.Stat(gitDir); err != nil || !fi.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return nil, fmt.Errorf("%s: %w", gitDir, err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "objects", "info", "alternates")); err == nil {
		return nil, fmt.Errorf("%s: %w", gitDir, errAlternates)
	}
	// 1. The refs, by git: it copes with a ref that moves, and with packed-refs.
	info := &RepoInfo{Prefix: prefix}
	if err := captureRefs(ctx, gitDir, info); err != nil {
		return nil, fmt.Errorf("%s: %w", gitDir, err)
	}
	// 2. The loose objects, all in one entry.
	if err := out.put(prefix+"/loose", methodStore, 0o644, func(w io.Writer) error {
		return copyLoose(ctx, w, cp, filepath.Join(gitDir, "objects"))
	}); err != nil {
		return nil, err
	}
	// 3. The packs, listed after the loose objects.
	if err := copyPacks(ctx, out, cp, filepath.Join(gitDir, "objects", "pack"), prefix, hooks); err != nil {
		return nil, err
	}
	// 4. What a restore needs to know about the repository.
	for _, f := range []struct{ rel, name string }{{"config", "git/config"}, {"info/exclude", "git/info/exclude"}, {"shallow", "git/shallow"}} {
		data, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(f.rel)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := out.put(prefix+"/"+f.name, methodDeflate, 0o644, func(w io.Writer) error {
			_, err := w.Write(data)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return info, nil
}

// git runs git on a Git directory and returns what it printed.
func git(ctx context.Context, gitDir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", gitDir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func captureRefs(ctx context.Context, gitDir string, info *RepoInfo) error {
	out, err := git(ctx, gitDir, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok {
			return fmt.Errorf("unexpected line from for-each-ref: %q", line)
		}
		info.Refs = append(info.Refs, [2]string{name, oid})
	}
	sort.Slice(info.Refs, func(i, j int) bool { return info.Refs[i][0] < info.Refs[j][0] })
	// HEAD: the branch it names (and what the refs just read say it is), or else
	// the commit it points to. Taking it from the refs keeps the two the same
	// when a commit lands between the reads.
	if out, err := git(ctx, gitDir, "symbolic-ref", "-q", "HEAD"); err == nil {
		info.HeadRef = strings.TrimSpace(string(out))
		for _, r := range info.Refs {
			if r[0] == info.HeadRef {
				info.HeadOID = r[1]
			}
		}
		return nil
	}
	out, err = git(ctx, gitDir, "rev-parse", "-q", "--verify", "HEAD")
	if err != nil {
		return fmt.Errorf("HEAD names nothing: %w", err)
	}
	info.HeadOID = strings.TrimSpace(string(out))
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
// and the packs have it.
func copyLoose(ctx context.Context, w io.Writer, cp *copier, objects string) error {
	var hdr [2 * binary.MaxVarintLen64]byte
	for i := 0; i < 256; i++ {
		d := fmt.Sprintf("%02x", i)
		ents, err := os.ReadDir(filepath.Join(objects, d))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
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
			if err != nil {
				return err
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			name := d + "/" + n
			k := binary.PutUvarint(hdr[:], uint64(len(name)))
			if _, err := w.Write(hdr[:k]); err != nil {
				f.Close()
				return err
			}
			if _, err := io.WriteString(w, name); err != nil {
				f.Close()
				return err
			}
			k = binary.PutUvarint(hdr[:], uint64(fi.Size()))
			if _, err := w.Write(hdr[:k]); err != nil {
				f.Close()
				return err
			}
			got, err := cp.copy(w, f)
			f.Close()
			if err != nil {
				return err
			}
			if got != fi.Size() {
				return fmt.Errorf("loose object %s changed while it was copied", name)
			}
		}
		if err := cp.rest(); err != nil {
			return err
		}
	}
	return nil
}

// packExts are the files that belong to a pack; the first two are required.
var packExts = []string{".idx", ".pack", ".rev", ".promisor", ".bitmap", ".mtimes"}

// maxPackRounds bounds how often the packs are listed again.
const maxPackRounds = 50

func copyPacks(ctx context.Context, out entrySink, cp *copier, dir, prefix string, hooks *repoHooks) error {
	done := map[string]bool{}
	for round := 0; ; round++ {
		if round >= maxPackRounds {
			return fmt.Errorf("%s: the packs kept changing while they were copied", dir)
		}
		ents, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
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
			ok, err := copyPack(ctx, out, cp, dir, name, prefix)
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

// copyPack copies one pack's files. It reports false when the pack is gone.
func copyPack(ctx context.Context, out entrySink, cp *copier, dir, name, prefix string) (bool, error) {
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
			closeAll()
			return false, err
		}
		files = append(files, opened{ext, f})
	}
	defer closeAll()
	for _, o := range files {
		if err := out.put(prefix+"/pack/"+name+o.ext, methodStore, 0o644, func(w io.Writer) error {
			_, err := cp.copy(w, o.f)
			return err
		}); err != nil {
			return false, err
		}
	}
	return true, nil
}
