package attachstore

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// AtOnce is how many files a Store makes and flushes at once, for all its
// callers together.
const AtOnce = 8

// File is one file for Put: the contents of a finished upload, or Data.
type File struct {
	Object string // a new object id
	// Path, when not empty, is a finished upload of Size bytes, on the disk
	// already. It becomes a hard link, or is copied where it cannot be linked.
	// It may be removed afterwards, but never written to again; after ErrFlush
	// it is not to be handed over again.
	Path string
	Size int64
	Data []byte // the contents when Path is empty
	// Hash asks for the two hashes of the contents.
	Hash bool
	// Same, when not empty, is an object of the space, or of the same call, that is
	// thought to have the same contents: when it does, the new object is a hard link to
	// its file, and the contents take room once. It is read and compared with SHA256
	// first (with Hash, the contents' own); where it is not the same, or cannot be
	// linked, the file is made as without Same.
	Same   string
	SHA256 string // of the contents, in hex; needed with Same, unless Hash is set
}

// Stored is what Put made of a File, in the same order. It is all zero for a
// file whose hashes were not asked for, but for the size.
type Stored struct {
	Size   int64
	BlobID string // Git's id of the contents
	SHA256 string // in hex
}

// Put makes the files in the folder of the space, flushes each and then the
// folder once (and the store's folder when the space's is new). It succeeds
// for all files or fails for all: what a failed call had made is removed as
// far as it can be. A name that is taken is fs.ErrExist and is left as it is.
func (s *Store) Put(ctx context.Context, space string, files []File) ([]Stored, error) {
	dir, err := s.spaceDir(space)
	if err != nil {
		return nil, err
	}
	var size int64
	for _, f := range files {
		if !ValidObjectID(f.Object) {
			return nil, fmt.Errorf("%w: object %q", ErrName, f.Object)
		}
		if f.Same != "" && !ValidObjectID(f.Same) {
			return nil, fmt.Errorf("%w: object %q", ErrName, f.Same)
		}
		// One that may be shared is counted when it has to be written.
		if f.Path == "" && f.Same == "" {
			size += int64(len(f.Data))
		}
	}
	if len(files) == 0 {
		return nil, ctx.Err()
	}
	if err := s.Check(); err != nil {
		return nil, err
	}
	need := &atomic.Int64{}
	need.Store(size)
	if size > 0 && s.room != nil && !s.room(size) {
		return nil, ErrFull
	}

	done := s.use(space)
	defer done()
	if err := s.place(space, dir); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	out := make([]Stored, len(files))
	made := make([]bool, len(files))
	var wg sync.WaitGroup
	// Those that share a file of this call come after it.
	own := make(map[string]bool, len(files))
	for _, f := range files {
		own[f.Object] = true
	}
	var order, after []int
	for i, f := range files {
		if own[f.Same] {
			after = append(after, i)
		} else {
			order = append(order, i)
		}
	}
	firsts := len(order)
loop:
	for n, i := range append(order, after...) {
		if n == firsts {
			wg.Wait()
		}
		select {
		case s.slots <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		if ctx.Err() != nil {
			<-s.slots
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.slots }()
			var err error
			out[i], made[i], err = s.file(dir, files[i], need)
			if err != nil {
				cancel(classify(err))
			}
		}()
	}
	wg.Wait()

	err = context.Cause(ctx)
	if err == nil {
		err = s.flushDir(dir)
	}
	if err == nil {
		err = s.Check()
	}
	if err != nil {
		for i, f := range files {
			if made[i] {
				os.Remove(filepath.Join(dir, f.Object))
			}
		}
		return nil, err
	}
	return out, nil
}

// use marks the space's folder as being written, so that RemoveSpace leaves it.
func (s *Store) use(space string) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writing[space]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.writing[space]--; s.writing[space] == 0 {
			delete(s.writing, space)
		}
	}
}

// place makes the space's folder and puts its entry on the disk, once for each
// folder while the Store is open: one found there may be from a run that
// stopped before the flush.
func (s *Store) place(space, dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Mkdir(dir, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return classify(err)
	}
	if err := isFolder(dir); err != nil {
		return err
	}
	if s.placed[space] {
		return nil
	}
	if err := s.flushDir(s.dir); err != nil {
		os.Remove(dir) // only when empty: made anew rather than flushed again
		return err
	}
	s.placed[space] = true
	return nil
}

// file makes one file. made says that target was made by this call, also when
// it failed after that.
func (s *Store) file(dir string, in File, need *atomic.Int64) (out Stored, made bool, err error) {
	target := filepath.Join(dir, in.Object)
	if in.Same != "" {
		if out, made, err = s.share(filepath.Join(dir, in.Same), target, in); made || err != nil {
			return out, made, err
		}
		if in.Path == "" && s.room != nil && !s.room(need.Add(int64(len(in.Data)))) {
			return out, false, ErrFull
		}
	}
	if in.Path == "" {
		out, made, err = s.create(target, in.Hash, int64(len(in.Data)), bytes.NewReader(in.Data))
		return out, made, err
	}
	src, err := os.Lstat(in.Path)
	if err != nil {
		return out, false, err
	}
	if !src.Mode().IsRegular() {
		return out, false, fmt.Errorf("%w: %s", ErrNotRegular, in.Path)
	}
	if src.Size() != in.Size {
		return out, false, fmt.Errorf("attachstore: the upload %s has %d bytes, not %d", in.Path, src.Size(), in.Size)
	}
	err = s.ops.link(in.Path, target)
	switch {
	case err == nil:
		out, err = s.linked(target, src, in)
		return out, true, err
	case !cannotLink(err):
		return out, false, err
	}
	if s.room != nil && !s.room(need.Add(in.Size)) {
		return out, false, ErrFull
	}
	f, _, err := openRegular(in.Path)
	if err != nil {
		return out, false, err
	}
	defer f.Close()
	return s.create(target, in.Hash, in.Size, f)
}

// share makes target a hard link to source when that has the contents of in. made is
// false, without an error, when the file has to be made in another way: source is not
// there (any more), is not the same, or cannot be linked.
func (s *Store) share(source, target string, in File) (out Stored, made bool, err error) {
	out.Size = in.Size
	if in.Path == "" {
		out.Size = int64(len(in.Data))
	}
	want := in.SHA256
	if in.Hash {
		if out, err = hashFile(in, out.Size); err != nil {
			return out, false, nil // making the file says what is wrong
		}
		want = out.SHA256
	}
	f, src, err := openRegular(source)
	if err != nil {
		return out, false, nil
	}
	defer f.Close()
	if src.Size() != out.Size {
		return out, false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil || hex.EncodeToString(h.Sum(nil)) != want {
		return out, false, nil
	}
	if err := s.ops.link(source, target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return out, false, err
		}
		return out, false, nil
	}
	// The file that was read, and no other that came to its name since.
	if now, err := os.Lstat(target); err != nil || !os.SameFile(src, now) {
		if err := os.Remove(target); err != nil {
			return out, true, err
		}
		return out, false, nil
	}
	_, err = s.linked(target, src, File{Path: source, Size: out.Size})
	return out, true, err
}

// hashFile hashes the contents of a file that is to be made.
func hashFile(in File, size int64) (Stored, error) {
	out := Stored{Size: size}
	var r io.Reader = bytes.NewReader(in.Data)
	if in.Path != "" {
		f, _, err := openRegular(in.Path)
		if err != nil {
			return out, err
		}
		defer f.Close()
		r = f
	}
	h := newHashes(size)
	if n, err := io.Copy(h, r); err != nil {
		return out, err
	} else if n != size {
		return out, fmt.Errorf("attachstore: read %d bytes of %d", n, size)
	}
	h.sum(&out)
	return out, nil
}

// linked looks at, flushes and hashes a file that was made as a hard link.
func (s *Store) linked(target string, src fs.FileInfo, in File) (Stored, error) {
	out := Stored{Size: in.Size}
	f, err := openToFlush(target)
	if err != nil {
		return out, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return out, err
	}
	// Some systems link what a link points to.
	if !os.SameFile(src, fi) {
		return out, fmt.Errorf("%w: %s changed while it was linked", ErrNotRegular, in.Path)
	}
	if err := f.Chmod(fileMode); err != nil {
		return out, err
	}
	if err := s.flush(f); err != nil {
		return out, err
	}
	if in.Hash {
		h := newHashes(in.Size)
		n, err := io.Copy(h, f)
		if err != nil {
			return out, err
		}
		if n != in.Size {
			return out, fmt.Errorf("attachstore: the upload %s changed while it was read", in.Path)
		}
		h.sum(&out)
	}
	return out, nil
}

// create writes a new file of size bytes from r, and flushes it.
func (s *Store) create(target string, hashed bool, size int64, r io.Reader) (out Stored, made bool, err error) {
	out.Size = size
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return out, false, err
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("%w: %w", ErrFlush, cerr)
		}
	}()
	var h *hashes
	if hashed {
		h = newHashes(size)
		r = io.TeeReader(r, h)
	}
	n, err := s.ops.write(f, r)
	if err != nil {
		return out, true, err
	}
	if n != size {
		return out, true, fmt.Errorf("attachstore: wrote %d bytes of %d", n, size)
	}
	if err := s.flush(f); err != nil {
		return out, true, err
	}
	if h != nil {
		h.sum(&out)
	}
	return out, true, nil
}

// hashes takes the contents once for both hashes.
type hashes struct{ blob, sha hash.Hash }

func newHashes(size int64) *hashes {
	h := &hashes{sha1.New(), sha256.New()}
	fmt.Fprintf(h.blob, "blob %d\x00", size)
	return h
}

func (h *hashes) Write(p []byte) (int, error) {
	h.blob.Write(p)
	return h.sha.Write(p)
}

func (h *hashes) sum(out *Stored) {
	out.BlobID = hex.EncodeToString(h.blob.Sum(nil))
	out.SHA256 = hex.EncodeToString(h.sha.Sum(nil))
}
