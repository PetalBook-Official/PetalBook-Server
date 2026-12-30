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
		if f.Path == "" {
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
loop:
	for i := range files {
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
			out[i], made[i], err = s.file(filepath.Join(dir, files[i].Object), files[i], need)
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
func (s *Store) file(target string, in File, need *atomic.Int64) (out Stored, made bool, err error) {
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
