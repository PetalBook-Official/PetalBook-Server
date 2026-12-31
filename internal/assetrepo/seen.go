package assetrepo

// What a clone knows its remote holds is kept in it: the head last fetched or pushed
// and the files there. A head that is no ancestor of the next one, or a branch that is
// gone, is a history that was replaced: the files of it the new one lacks were not
// deleted by anybody's commit, and are reported in the step that takes the new listing over.

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"sort"
)

// Seen is what a clone knows its remote holds. Head is "" when it has no branch.
type Seen struct {
	Head  string              `json:"head"`
	Files map[string]SeenFile `json:"files"`
}

// SeenFile is a file of Seen: its content id and its size, -1 when not known.
type SeenFile struct {
	ID   string `json:"i"`
	Size int64  `json:"s"`
}

// Lost is a file of a replaced history that the new one does not have.
type Lost struct {
	Rel, ID string
	Size    int64
}

func seenPath(dir string) string { return filepath.Join(dir, ".git", "petalbook-seen.json") }

// ReadSeen is what the clone in dir knows, nil when it says nothing that can be read.
func ReadSeen(dir string) *Seen {
	data, err := os.ReadFile(seenPath(dir))
	if err != nil {
		return nil
	}
	var s Seen
	if json.Unmarshal(data, &s) != nil || s.Files == nil {
		return nil
	}
	return &s
}

// saveSeen puts r.seen on the disk. A failure is logged: the clone then knows what it
// knew before, and reports the same again.
func (r *Repo) saveSeen() {
	data, err := json.Marshal(r.seen)
	if err == nil {
		tmp := seenPath(r.o.Dir) + ".tmp"
		var f *os.File
		if f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err == nil {
			_, err = f.Write(data)
			if err == nil {
				err = f.Sync()
			}
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = os.Rename(tmp, seenPath(r.o.Dir))
			}
		}
	}
	if err != nil {
		r.log.Warn("could not record what an attachment repository holds", "error", err)
	}
}

func (r *Repo) seenOf(head string, table map[string]entry) *Seen {
	s := &Seen{Head: head, Files: make(map[string]SeenFile, len(table))}
	for rel, e := range table {
		s.Files[rel] = SeenFile{e.id, r.sizeOf(e)}
	}
	return s
}

// lostWith are the files known before that the listing of head lacks, when head is not
// on top of the history they were in.
func (r *Repo) lostWith(ctx context.Context, head string, table map[string]entry) ([]Lost, error) {
	if r.seen == nil || r.seen.Head == "" || r.seen.Head == head {
		return nil, nil
	}
	if head != "" {
		ok, err := r.meta.IsAncestor(ctx, r.seen.Head, head)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil && ok {
			return nil, nil
		}
	}
	var out []Lost
	for rel, f := range r.seen.Files {
		if _, there := table[rel]; !there {
			out = append(out, Lost{rel, f.ID, f.Size})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

// take makes table, the listing of head, the repository's: what it means for what
// is lacking is told first, and when that fails nothing changes.
func (r *Repo) take(ctx context.Context, head string, table map[string]entry) error {
	lost, err := r.lostWith(ctx, head, table)
	if err != nil {
		return err
	}
	if r.o.OnListed != nil {
		files := make(map[string]string, len(table))
		for rel, e := range table {
			files[rel] = e.id
		}
		if err := r.o.OnListed(lost, files); err != nil {
			return err
		}
	}
	r.seen = r.seenOf(head, table)
	r.saveSeen()
	r.mu.Lock()
	r.table, r.tip = table, head
	r.mu.Unlock()
	return nil
}

// pushed records a commit of the server's own before the next fetch: what it added is
// there, and what it removed was removed by the server.
func (r *Repo) pushed(commit string, added map[string]string, removed []string) {
	if r.seen == nil {
		return
	}
	s := &Seen{Head: commit, Files: maps.Clone(r.seen.Files)}
	for rel, id := range added {
		s.Files[rel] = SeenFile{id, r.sizeOf(entry{id, -1})}
	}
	for _, rel := range removed {
		delete(s.Files, rel)
	}
	r.seen = s
	r.saveSeen()
}
