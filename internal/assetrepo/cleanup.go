package assetrepo

// Attachments no page refers to (Core's docs/api.md, "Attachments no page
// refers to"): what the attachment repository gives for listing, removing and
// putting back files. The rules about which files may go are Core's
// (engine/space/cleanup.go); this file only does what it is asked to, and does
// it carefully: it removes a file only when the file is still what the caller
// judged, and a commit is made only on the latest state of the remote.
//
// The meta repository has the history (commits and trees) and no contents, so
// everything here that reads the history asks a scratch repository whose HEAD
// is the commit the table is of (readScratch); nothing here reads a file's
// contents except a restore, which fetches them first.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
)

// emptyTree is the id of the tree with nothing in it, which Git knows without
// having it: the tree of a commit that removed the last file.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

var commitID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// sizeOf is the size of the file a table entry stands for: the size the table
// knows, else the size of the cached contents (what a read or an upload left),
// else -1.
func (r *Repo) sizeOf(e entry) int64 {
	if e.size >= 0 {
		return e.size
	}
	if n, ok := r.sizes.Load(e.id); ok {
		return n.(int64)
	}
	if n, ok := r.o.Cache.Size(r.o.Space, e.id); ok {
		return n
	}
	return -1
}

// Listing is the files the table has, with the sizes that are known (0 for a
// file whose contents are not cached: the table has no sizes, the remote's
// history is not asked for them). From memory; it asks nothing of the remote.
func (r *Repo) Listing() []space.AssetListing {
	r.mu.RLock()
	es := make(map[string]entry, len(r.table))
	for p, e := range r.table {
		es[p] = e
	}
	r.mu.RUnlock()
	out := make([]space.AssetListing, 0, len(es))
	for p, e := range es {
		out = append(out, space.AssetListing{Rel: p, Bytes: max(r.sizeOf(e), 0)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// readScratch makes a scratch repository whose HEAD is the commit the table is
// of, for the reads of the history that gitstore makes from HEAD. The caller
// holds opMu and calls done. tip is "" (and s nil) when the repository has no
// commit.
func (r *Repo) readScratch(ctx context.Context) (s *gitstore.Repo, tip string, done func(), err error) {
	tip = r.Tip()
	if tip == "" {
		return nil, "", func() {}, nil
	}
	s, dir, err := r.newScratch(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	done = func() { os.RemoveAll(dir) }
	if err := s.SetHead(ctx, tip); err != nil {
		done()
		return nil, "", nil, err
	}
	return s, tip, done, nil
}

// Added says when each file of the table came in: the time of the newest commit
// that added it, from the history (one `git log` of the meta repository). A file
// the history does not show is not in the answer; the caller reads that as
// young.
func (r *Repo) Added(ctx context.Context) (map[string]time.Time, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return nil, errClosed()
	}
	s, _, done, err := r.readScratch(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if s == nil {
		return map[string]time.Time{}, nil
	}
	all, err := s.AddedTimes(ctx, ".")
	if err != nil {
		return nil, err
	}
	// Only files that are there now.
	out := make(map[string]time.Time, len(all))
	for p, t := range all {
		if _, ok := r.lookup(p); ok {
			out[p] = t
		}
	}
	return out, nil
}

// Removals lists the files that commits made by a cleanup removed, newest
// first (the commits whose message has the line space.RemovedMarker starts).
// The size of each is known when its contents are still in the cache, else 0.
func (r *Repo) Removals(ctx context.Context) ([]space.AssetRemoval, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return nil, errClosed()
	}
	s, _, done, err := r.readScratch(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if s == nil {
		return nil, nil
	}
	rs, err := s.Removals(ctx, ".", space.RemovedMarker+":")
	if err != nil {
		return nil, err
	}
	out := make([]space.AssetRemoval, 0, len(rs))
	for _, x := range rs {
		n, _ := r.o.Cache.Size(r.o.Space, x.OldID)
		out = append(out, space.AssetRemoval{Rel: x.Path, Bytes: n, Commit: x.Commit, Time: x.Time, By: x.Author})
	}
	return out, nil
}

// RemoveFiles removes the files in one commit and pushes it. Before anything
// is done the repository is brought up to date with the remote, and a file is
// removed only when it is still there with the contents the table had when the
// caller judged it (a file that was replaced in the meantime is a different
// file, and one that nobody judged is not touched). The answer is the commit,
// "" when nothing was left to remove. *space.UnavailableError when the remote
// cannot be reached; nothing was removed then.
func (r *Repo) RemoveFiles(ctx context.Context, rels []string, message string, author, committer gitstore.Identity) (string, error) {
	if len(rels) == 0 {
		return "", nil
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return "", errClosed()
	}
	judged := make(map[string]string, len(rels))
	for _, rel := range rels {
		if e, ok := r.lookup(rel); ok {
			judged[rel] = e.id
		}
	}
	for attempt := 0; attempt < 4; attempt++ {
		if _, _, err := r.refreshLocked(ctx, true); err != nil {
			return "", err
		}
		var del []string
		for _, rel := range rels {
			if e, ok := r.lookup(rel); ok && judged[rel] == e.id {
				del = append(del, rel)
			}
		}
		if len(del) == 0 {
			return "", nil
		}
		commit, err := r.removeOnce(ctx, del, message, author, committer)
		if err == nil {
			if _, _, err := r.refreshLocked(ctx, true); err != nil {
				// Pushed: the files are gone. The table catches up at the next refresh.
				r.log.Warn("could not refresh the attachment table after a removal", "error", err)
			}
			return commit, nil
		}
		if gitstore.KindOf(err) == gitstore.KindRejected {
			continue // the remote moved: judge again on the new tip
		}
		return "", err
	}
	return "", &space.UnavailableError{Msg: "The attachment repository keeps changing; try again in a moment."}
}

func (r *Repo) removeOnce(ctx context.Context, del []string, message string, author, committer gitstore.Identity) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	tip := r.Tip()
	if tip == "" {
		return "", nil
	}
	s, dir, err := r.newScratch(ctx)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := s.SetHead(ctx, tip); err != nil {
		return "", err
	}
	tree, empty, err := s.EditTree(ctx, s.TreeOf(ctx, tip), gitstore.TreeEdit{Remove: del})
	if err != nil {
		return "", err
	}
	if empty {
		tree = emptyTree
	}
	commit, err := s.CommitTree(ctx, tree, tip, message, author, committer)
	if err != nil {
		return "", err
	}
	if err := s.Push(ctx, r.o.Branch); err != nil {
		if isNet(err) && gitstore.KindOf(err) != gitstore.KindRejected {
			return "", r.fail(err)
		}
		return "", err
	}
	r.pushed(ctx, commit, nil, del)
	return commit, nil
}

// RestoreFiles puts files a cleanup removed back, each as it was in the parent
// of the commit that removed it, in one commit that is pushed. space.ErrExists
// when one of them has a file again, space.ErrNotFound when the commit does not
// have it. The contents are fetched first: a commit is made only when every
// one of them can be had, so it never names contents the remote has lost.
func (r *Repo) RestoreFiles(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	if len(files) == 0 {
		return "", nil
	}
	for _, f := range files {
		if !commitID.MatchString(f.Commit) || !gitstore.AssetPath(f.Rel) {
			return "", fmt.Errorf("%w: %q is not a file that was removed", space.ErrNotFound, f.Rel)
		}
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return "", errClosed()
	}
	for attempt := 0; attempt < 4; attempt++ {
		if _, _, err := r.refreshLocked(ctx, true); err != nil {
			return "", err
		}
		commit, err := r.restoreOnce(ctx, files, message, author, committer)
		if err == nil {
			if _, _, err := r.refreshLocked(ctx, true); err != nil {
				r.log.Warn("could not refresh the attachment table after a restore", "error", err)
			}
			return commit, nil
		}
		if gitstore.KindOf(err) == gitstore.KindRejected {
			continue
		}
		return "", err
	}
	return "", &space.UnavailableError{Msg: "The attachment repository keeps changing; try again in a moment."}
}

func (r *Repo) restoreOnce(ctx context.Context, files []space.AssetRestore, message string, author, committer gitstore.Identity) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	tip := r.Tip()
	s, dir, err := r.newScratch(ctx)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if tip != "" {
		if err := s.SetHead(ctx, tip); err != nil {
			return "", err
		}
	}
	put := map[string]string{}
	var ids []string
	for _, f := range files {
		if _, ok := r.lookup(f.Rel); ok {
			return "", space.ErrExists
		}
		parent := s.CommitOf(ctx, f.Commit+"^")
		if parent == "" {
			return "", space.ErrNotFound
		}
		id, err := s.BlobIDAt(ctx, parent, f.Rel)
		if err != nil {
			if errors.Is(err, gitstore.ErrNoSuchFile) {
				return "", space.ErrNotFound
			}
			return "", err
		}
		put[f.Rel] = id
		ids = append(ids, id)
	}
	// The contents come first: the remote still has them (they are in its
	// history), and a commit that names contents it cannot give is not made.
	if err := s.FetchBlobs(ctx, ids); err != nil {
		if isNet(err) {
			return "", r.fail(err)
		}
		return "", err
	}
	tree, _, err := s.EditTree(ctx, s.TreeOf(ctx, tip), gitstore.TreeEdit{Put: put})
	if err != nil {
		return "", err
	}
	commit, err := s.CommitTree(ctx, tree, tip, message, author, committer)
	if err != nil {
		return "", err
	}
	if err := s.Push(ctx, r.o.Branch); err != nil {
		if isNet(err) && gitstore.KindOf(err) != gitstore.KindRejected {
			return "", r.fail(err)
		}
		return "", err
	}
	r.pushed(ctx, commit, put, nil)
	// They are in the scratch repository now: keep them in the cache too, as an
	// upload does.
	for _, id := range ids {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(s.CatBlob(ctx, id, pw)) }()
		_, err := r.o.Cache.Put(r.o.Space, id, pr)
		pr.CloseWithError(err)
		if err != nil {
			r.log.Warn("could not cache a restored attachment", "error", err)
		}
	}
	return commit, nil
}

// TempDir makes a directory for contents on their way elsewhere. The caller removes it; one
// that a stop left goes when the repository is opened again.
func (r *Repo) TempDir() (string, error) {
	if err := os.MkdirAll(r.scratchDir(), 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(r.scratchDir(), "files-")
}

// FetchRemoved puts the contents of files a cleanup removed, each as it was in the parent
// of the commit that removed it, into files of dir. Nothing of the repository is changed.
// space.ErrNotFound when a commit does not have its file.
func (r *Repo) FetchRemoved(ctx context.Context, files []space.AssetRestore, dir string) ([]Fetched, error) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	if r.ctx.Err() != nil {
		return nil, errClosed()
	}
	s, _, done, err := r.readScratch(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if s == nil {
		return nil, space.ErrNotFound
	}
	out, ids := make([]Fetched, len(files)), make([]string, 0, len(files))
	paths := make(map[string]string, len(files))
	for i, f := range files {
		if !commitID.MatchString(f.Commit) || !gitstore.AssetPath(f.Rel) {
			return nil, fmt.Errorf("%w: %q is not a file that was removed", space.ErrNotFound, f.Rel)
		}
		parent := s.CommitOf(ctx, f.Commit+"^")
		if parent == "" {
			return nil, space.ErrNotFound
		}
		id, err := s.BlobIDAt(ctx, parent, f.Rel)
		if errors.Is(err, gitstore.ErrNoSuchFile) {
			return nil, space.ErrNotFound
		} else if err != nil {
			return nil, err
		}
		if paths[id] == "" {
			paths[id] = filepath.Join(dir, strconv.Itoa(i))
			ids = append(ids, id)
		}
		out[i] = Fetched{Rel: f.Rel, ID: id, Path: paths[id]}
	}
	if err := r.fetchToFiles(ctx, ids, paths); err != nil {
		return nil, err
	}
	for i := range out {
		fi, err := os.Stat(out[i].Path)
		if err != nil {
			return nil, err
		}
		out[i].Size = fi.Size()
	}
	return out, nil
}
