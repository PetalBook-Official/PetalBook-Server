package assetrepo

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"petalbook.app/core/engine/space"
)

// Fetched is a file of the repository whose contents were put in a file of a
// directory (FetchTo).
type Fetched struct {
	Rel  string
	ID   string // the content id
	Path string // where the contents are
	Size int64
}

// FetchTo puts the contents of the files at rels (below the root of the
// repository) into files of dir, which must exist, in the order of rels: what
// the cache holds is copied from it, the rest is fetched in one request. The
// contents are streamed (never held whole in memory) and do not go through the
// cache, whose budget a large file may be over; a file of the cache is left as
// it is. The caller removes dir. A path the table does not have is
// space.ErrNotFound. The answer is an *space.UnavailableError when the remote
// cannot be reached.
func (r *Repo) FetchTo(ctx context.Context, rels []string, dir string) ([]Fetched, error) {
	out := make([]Fetched, len(rels))
	byID := map[string]string{} // the content id to the file made first for it
	var ids []string
	for i, rel := range rels {
		e, ok := r.lookup(rel)
		if !ok {
			return nil, space.ErrNotFound
		}
		out[i] = Fetched{Rel: rel, ID: e.id, Path: filepath.Join(dir, strconv.Itoa(i))}
		if _, seen := byID[e.id]; seen {
			continue
		}
		byID[e.id] = out[i].Path
		if r.copyFromCache(e.id, out[i].Path) {
			continue
		}
		ids = append(ids, e.id)
	}
	if len(ids) > 0 {
		if err := r.fetchToFiles(ctx, ids, byID); err != nil {
			return nil, err
		}
	}
	for i := range out {
		first := byID[out[i].ID]
		if first != out[i].Path {
			if err := copyFile(first, out[i].Path); err != nil {
				return nil, err
			}
		}
		fi, err := os.Stat(out[i].Path)
		if err != nil {
			return nil, err
		}
		out[i].Size = fi.Size()
	}
	return out, nil
}

// copyFromCache makes the file at path from the cache's, when it has it.
func (r *Repo) copyFromCache(id, path string) bool {
	f, _, err := r.o.Cache.Open(r.o.Space, id)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := writeFrom(f, path); err != nil {
		os.Remove(path)
		return false
	}
	return true
}

// fetchToFiles fetches the contents of ids into a scratch repository and
// writes each to its file in paths.
func (r *Repo) fetchToFiles(ctx context.Context, ids []string, paths map[string]string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	for len(ids) > 0 {
		n := min(len(ids), fetchBatch)
		if err := r.fetchChunkTo(ctx, ids[:n], paths); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

func (r *Repo) fetchChunkTo(ctx context.Context, ids []string, paths map[string]string) error {
	done, err := r.slot(ctx)
	if err != nil {
		return err
	}
	defer done()
	if patient(ctx) { // which has no limit of its own
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, batchLimit)
		defer cancel()
	}
	s, dir, err := r.newScratch(ctx)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := s.FetchBlobs(ctx, ids); err != nil {
		if isNet(err) {
			return r.fail(err)
		}
		return err
	}
	for _, id := range ids {
		f, err := os.OpenFile(paths[id], os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		err = s.CatBlob(ctx, id, f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(paths[id])
			return err
		}
	}
	r.markOK()
	return nil
}

func writeFrom(src io.Reader, path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(struct{ io.Writer }{f}, struct{ io.Reader }{src}, make([]byte, 64<<10))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func copyFile(from, to string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeFrom(f, to)
}
