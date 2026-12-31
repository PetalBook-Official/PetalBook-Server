package attachstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// listStep is how many names of a folder are read at a time.
const listStep = 256

// Ref names one file.
type Ref struct{ Space, Object string }

func (s *Store) path(r Ref) (dir, name string, err error) {
	if dir, err = s.spaceDir(r.Space); err != nil {
		return "", "", err
	}
	if !ValidObjectID(r.Object) {
		return "", "", fmt.Errorf("%w: object %q", ErrName, r.Object)
	}
	return dir, filepath.Join(dir, r.Object), nil
}

// missing is err, or what is wrong with the store when that is why a file is
// not there.
func (s *Store) missing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		if cerr := s.Check(); cerr != nil {
			return cerr
		}
	}
	return err
}

// Open opens a file for reading; the caller closes it. fs.ErrNotExist when it
// is not there, and only when the store is the right one.
func (s *Store) Open(space, object string) (*os.File, fs.FileInfo, error) {
	dir, name, err := s.path(Ref{space, object})
	if err != nil {
		return nil, nil, err
	}
	if err := isFolder(dir); err != nil {
		return nil, nil, s.missing(err)
	}
	f, fi, err := openRegular(name)
	if err != nil {
		return nil, nil, s.missing(err)
	}
	return f, fi, nil
}

// Delete removes a file and flushes its folder. A file that is not there is as
// good as deleted. The caller holds the lock for deletes (LockDeletes).
func (s *Store) Delete(space, object string) error {
	return s.DeleteBatch([]Ref{{space, object}})[0]
}

// DeleteBatch is Delete for many files, flushing each folder once. The answer
// has an entry for each file, in order: nil when it is gone. The caller holds
// the lock for deletes (LockDeletes).
func (s *Store) DeleteBatch(refs []Ref) []error {
	errs := make([]error, len(refs))
	all := func(of []int, err error) {
		for _, i := range of {
			if errs[i] == nil {
				errs[i] = err
			}
		}
	}
	every := make([]int, len(refs))
	for i := range refs {
		every[i] = i
	}
	if err := s.Check(); err != nil {
		all(every, err)
		return errs
	}
	folders := map[string][]int{}
	for i, r := range refs {
		dir, _, err := s.path(r)
		if err != nil {
			errs[i] = err
			continue
		}
		folders[dir] = append(folders[dir], i)
	}
	for dir, of := range folders {
		if err := isFolder(dir); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			all(of, err)
			continue
		}
		for _, i := range of {
			errs[i] = remove(filepath.Join(dir, refs[i].Object))
		}
		// Also when nothing was removed now: a try before may have stopped
		// before the flush.
		if err := s.flushDir(dir); err != nil {
			all(of, err)
		}
	}
	// A disk that went away meanwhile has deleted nothing.
	if err := s.Check(); err != nil {
		for i := range errs {
			errs[i] = err
		}
	}
	return errs
}

// remove removes a plain file; one that is not there is removed.
func remove(name string) error {
	fi, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrNotRegular, name)
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// RemoveSpace removes the folder of a space, if it is empty: ErrNotEmpty
// otherwise. One that is not there is removed.
func (s *Store) RemoveSpace(space string) error {
	dir, err := s.spaceDir(space)
	if err != nil {
		return err
	}
	if err := s.Check(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writing[space] > 0 {
		return ErrNotEmpty
	}
	switch err := isFolder(dir); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if empty, eerr := isEmpty(dir); eerr == nil && !empty {
				return ErrNotEmpty
			}
			return err
		}
	}
	delete(s.placed, space)
	return s.flushDir(s.dir)
}

// SpaceSize counts the files of a space and their bytes, one that several objects
// share for each of them. A space without a
// folder has none.
func (s *Store) SpaceSize(ctx context.Context, space string) (files int, size int64, err error) {
	err = s.ListSpace(ctx, space, func(e Entry) error {
		if e.Problem == nil {
			files++
			size += e.Size
		}
		return nil
	})
	return files, size, err
}

// Entry is what a listing finds.
type Entry struct {
	// Space is the folder, or for something odd beside the folders its name.
	Space string
	// Name is the object id, or the name of something odd in the folder; "" when the
	// entry is Space itself.
	Name string
	Size int64
	// Problem is nil for a file of the store, ErrName for a name that is none
	// of the store's, and ErrNotRegular for a link or a special file. For the folder of a
	// space that could not be read, all of it or the rest of it, it is why (List).
	Problem error
}

// ListSpace calls fn for everything in the folder of a space, in no order. It
// is for the check command: nothing is deleted because it is found here.
func (s *Store) ListSpace(ctx context.Context, space string, fn func(Entry) error) error {
	dir, err := s.spaceDir(space)
	if err != nil {
		return err
	}
	if err := s.Check(); err != nil {
		return err
	}
	if err := isFolder(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return s.listFolder(ctx, space, dir, fn)
}

// List is ListSpace for every folder. Names are read a few at a time, so it
// takes no more memory for many files. A folder that cannot be read is an entry with the
// error as its problem, and the listing goes on with the others.
func (s *Store) List(ctx context.Context, fn func(Entry) error) error {
	if err := s.Check(); err != nil {
		return err
	}
	return eachName(ctx, s.dir, func(e fs.DirEntry) error {
		name := e.Name()
		switch {
		case name == idFile, name == lockFile, name == turnFile, isIDLeftover(name), name == "lost+found" && e.IsDir():
			return nil
		}
		dir, err := s.spaceDir(name)
		if err != nil {
			return fn(Entry{Space: name, Problem: ErrName})
		}
		if !e.IsDir() {
			return fn(Entry{Space: name, Problem: ErrNotRegular})
		}
		var stop error
		err = s.listFolder(ctx, name, dir, func(e Entry) error {
			stop = fn(e)
			return stop
		})
		switch {
		case err == nil, stop != nil, ctx.Err() != nil:
			return err
		case errors.Is(err, fs.ErrNotExist):
			return nil // of a purged space, removed meanwhile
		}
		return fn(Entry{Space: name, Problem: err})
	})
}

// isIDLeftover is the name a stop may leave of the writing of the store's id.
func isIDLeftover(name string) bool {
	ok, _ := filepath.Match(idFile+".*.tmp", name)
	return ok
}

func (s *Store) listFolder(ctx context.Context, space, dir string, fn func(Entry) error) error {
	return eachName(ctx, dir, func(d fs.DirEntry) error {
		e := Entry{Space: space, Name: d.Name()}
		fi, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // deleted meanwhile
		}
		if err != nil {
			return err
		}
		e.Size = fi.Size()
		switch {
		case !fi.Mode().IsRegular():
			e.Problem = ErrNotRegular
		case !ValidObjectID(e.Name):
			e.Problem = ErrName
		}
		return fn(e)
	})
}

func eachName(ctx context.Context, dir string, fn func(fs.DirEntry) error) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(listStep)
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(e); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
	}
}
