package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"petalbook.app/server/internal/store"
)

// The repositories of a backup: the spaces of the database's snapshot, then its recycle
// items. Copying them takes hours on a large site, and they move meanwhile: a space is
// deleted, brought back, evicted, or its clone is replaced. Each is stored as the snapshot
// has it, wherever it is found when its turn comes.

// copyRepos copies the repositories: spaces first, then the recycle bin.
func (b *builder) copyRepos(ctx context.Context, f *dbFacts) error {
	b.prog.set("spaces", len(f.spaces)+len(f.recycle))
	b.known = map[string]bool{}
	for _, r := range f.recycle {
		b.known[r.id] = true
	}
	for _, s := range f.spaces {
		if err := b.copySpace(ctx, s); err != nil {
			return fmt.Errorf("space %s: %w", s.id, err)
		}
		b.prog.done.Add(1)
		if err := b.copier.rest(); err != nil {
			return err
		}
	}
	for _, r := range f.recycle {
		if err := b.copyRecycled(ctx, r); err != nil {
			return fmt.Errorf("recycle item %s: %w", r.id, err)
		}
		b.prog.done.Add(1)
		if err := b.copier.rest(); err != nil {
			return err
		}
	}
	sort.Strings(b.m.Evicted)
	sort.Strings(b.m.Referenced)
	return nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func (b *builder) spaceGit(id string) string { return filepath.Join(b.o.Data, "spaces", id, ".git") }
func (b *builder) itemGit(id string) string {
	return filepath.Join(b.o.Data, "recycle", id, "space", ".git")
}
func (b *builder) spaceIndex(id string) string {
	return filepath.Join(b.o.Data, "cache", id, "index.db")
}
func (b *builder) itemIndex(id string) string {
	return filepath.Join(b.o.Data, "recycle", id, "cache", "index.db")
}

// liveSpace is what the database says of a space now.
type liveSpace struct {
	state  string   // cache_state, "" also for a space that is gone
	remote bool     // it follows a remote, which has its content
	items  []string // the recycle items that hold it
}

// live asks the database again, for a space that is not where the snapshot has it. id
// goes into the query as it is: it was checked with safeID.
func (b *builder) live(ctx context.Context, id string) (liveSpace, error) {
	var l liveSpace
	snap, err := store.OpenSnapshot(ctx, b.db)
	if err != nil {
		return l, fmt.Errorf("state database: %w", err)
	}
	defer snap.Close()
	for _, q := range []struct {
		text string
		to   func(string)
	}{
		{`SELECT cache_state FROM spaces WHERE id = '` + id + `'`, func(v string) { l.state = v }},
		{`SELECT url FROM remotes WHERE role = 'content' AND space_id = '` + id + `'`, func(v string) { l.remote = v != "" }},
		{`SELECT id FROM recycle_items WHERE space_id = '` + id + `' ORDER BY id`, func(v string) {
			if safeID.MatchString(v) {
				l.items = append(l.items, v)
			}
		}},
	} {
		if err := queryStrings(ctx, snap, q.text, 1, func(v []string) { q.to(v[0]) }); err != nil {
			return l, fmt.Errorf("state database: %w", err)
		}
	}
	return l, nil
}

// firstDir is the first of these that is a directory, "" for none.
func firstDir(paths ...string) string {
	if i := slices.IndexFunc(paths, isDir); i >= 0 {
		return paths[i]
	}
	return ""
}

// copyTries is how often a repository that moves or is replaced while it is copied is
// begun again.
const copyTries = 4

// tryPrefix is the name the entries of a repository have at the nth try. What a failed
// try wrote stays in the file under its own name, unlisted.
func tryPrefix(prefix string, n int) string {
	switch n {
	case 0:
		return prefix
	case 1:
		return prefix + retrySuffix
	}
	return fmt.Sprintf("%s%s%d", prefix, retrySuffix, n)
}

// isTryPrefix says whether a name is one of tryPrefix.
func isTryPrefix(name, prefix string) bool {
	for n := range copyTries + 1 {
		if name == tryPrefix(prefix, n) {
			return true
		}
	}
	return false
}

// copyFound copies the repository find finds, and looks again when it moves or is replaced
// under the copy. find is given what an earlier try read of it. The result is nil when
// there is none. A repository that is not whole is copied as far as it can be read. An
// error ends the backup.
func (b *builder) copyFound(ctx context.Context, prefix string, find func(seen *RepoInfo) (string, error)) (*RepoInfo, error) {
	var seen *RepoInfo
	var last error
	for try := 0; try < copyTries; try++ {
		git, err := find(seen)
		if err != nil {
			return nil, err
		}
		if git == "" {
			return nil, nil
		}
		info, err := copyRepo(ctx, b.z, b.copier, git, tryPrefix(prefix, try), b.o.repoHooks)
		if ferr := b.copier.fatal(); ferr != nil {
			return nil, ferr
		}
		if err == nil {
			if !b.o.NoFsck {
				if info.Damaged, err = checkRepo(ctx, git, info); err != nil {
					return nil, err
				}
			}
			return info, nil
		}
		last = err
		if info != nil {
			seen = info
		}
		if !errors.Is(err, errRepoGone) && (info != nil || try > 0) {
			break // reading it again would find the same
		}
		if err := b.copier.rest(); err != nil {
			return nil, err
		}
	}
	git, err := find(seen)
	if err != nil || git == "" {
		return nil, err
	}
	info, err := copyDamaged(ctx, b.z, b.copier, git, tryPrefix(prefix, copyTries), last)
	if ferr := b.copier.fatal(); ferr != nil {
		return nil, ferr
	}
	if err != nil {
		return nil, nil // it is gone, or has no objects at all
	}
	return info, nil
}

// addRepo lists a repository that was copied.
func (b *builder) addRepo(info *RepoInfo, kind, id string) {
	info.Kind, info.ID = kind, id
	b.m.Repos = append(b.m.Repos, info)
	if kind == "recycled" {
		b.m.Totals.Recycled++
	} else {
		b.m.Totals.Spaces++
	}
	if info.Damaged != "" && b.o.Progress != nil {
		fmt.Fprintln(b.o.Progress, "damaged:", info.problem())
	}
}

func (b *builder) copySpace(ctx context.Context, s spaceRow) error {
	if !safeID.MatchString(s.id) {
		b.warn("space %q has no usable id", s.id)
		return nil
	}
	// Before the copy: what is committed meanwhile is named without need, never the reverse.
	if fi, err := os.Stat(filepath.Join(b.o.Data, "cache", s.id, "pending.journal")); err == nil && fi.Size() > 0 {
		b.m.Uncommitted = append(b.m.Uncommitted, s.id)
	}
	var now *liveSpace // asked for once the space is not in its place
	look := func() error {
		l, err := b.live(ctx, s.id)
		now = &l
		return err
	}
	if s.state != store.CacheArchived && s.state != store.CacheArchiving || isDir(b.spaceGit(s.id)) {
		info, err := b.copyFound(ctx, "spaces/"+s.id, func(seen *RepoInfo) (string, error) {
			// Twice: it may be on its way from one place to the other.
			for range 2 {
				if isDir(b.spaceGit(s.id)) {
					return b.spaceGit(s.id), nil
				}
				if s.state == store.CacheEvicted && fileExists(b.spaceIndex(s.id)) {
					return "", nil // as the snapshot has it
				}
				if err := look(); err != nil {
					return "", err
				}
				for _, item := range now.items {
					if isDir(b.itemGit(item)) {
						b.note("space %s was moved to the recycle bin (item %s) while the backup was made: it is in the backup as the space it was", s.id, item)
						return b.itemGit(item), nil
					}
				}
				if git := b.binWith(ctx, seen); git != "" {
					return git, nil
				}
			}
			return "", nil
		})
		if err != nil {
			return err
		}
		if info != nil {
			b.addRepo(info, "clone", s.id)
			return nil
		}
	}

	// No clone: its index, or what else is known of it.
	if now == nil {
		if s.state == store.CacheEvicted {
			now = &liveSpace{state: s.state, remote: true}
		} else if err := look(); err != nil {
			return err
		}
	}
	state := now.state
	if state == "" {
		state = s.state
	}
	away := state == store.CacheEvicted || state == store.CacheEvicting || state == store.CacheArchived || state == store.CacheArchiving
	indexes := []string{b.spaceIndex(s.id)}
	for _, item := range now.items {
		indexes = append(indexes, b.itemIndex(item))
	}
	if state != store.CacheArchived && state != store.CacheArchiving {
		ok, err := b.putFirstIndex("spaces/"+s.id+"/index.db", indexes)
		if err != nil {
			return err
		}
		if ok {
			b.m.Evicted = append(b.m.Evicted, s.id)
			b.m.Totals.Evicted++
			if !away && !now.remote {
				b.warn("space %s has no clone on disk and no remote: only its index is in the backup", s.id)
			}
			return nil
		}
	}
	if away || now.remote {
		if state != store.CacheArchived && state != store.CacheArchiving {
			b.note("space %s has neither a clone nor an index on this disk: it is fetched from its remote on first use", s.id)
		}
		b.m.Referenced = append(b.m.Referenced, s.id)
		b.m.Totals.Referenced++
		return nil
	}
	b.warn("space %s has no clone on disk: it is not in the backup", s.id)
	return nil
}

// binWith is the repository of a recycle item the snapshot did not know that has the refs
// an earlier try read, "" for none: a space on its way into the bin, whose item the
// database may not show yet.
func (b *builder) binWith(ctx context.Context, want *RepoInfo) string {
	if want == nil {
		return ""
	}
	ents, _ := os.ReadDir(filepath.Join(b.o.Data, "recycle"))
	for _, e := range ents {
		id := e.Name()
		if b.known[id] || !safeID.MatchString(id) || !isDir(b.itemGit(id)) {
			continue
		}
		var have RepoInfo
		if err := captureRefs(ctx, b.itemGit(id), &have); err == nil && have.HeadOID == want.HeadOID && slices.Equal(have.Refs, want.Refs) {
			return b.itemGit(id)
		}
	}
	return ""
}

func (b *builder) copyRecycled(ctx context.Context, r recycleRow) error {
	if !safeID.MatchString(r.id) {
		b.warn("recycle item %q has no usable id", r.id)
		return nil
	}
	var dirs []string
	if err := json.Unmarshal([]byte(r.dirs), &dirs); err != nil {
		dirs = []string{"space", "cache"}
	}
	holds, cached := slices.Contains(dirs, "space"), slices.Contains(dirs, "cache")
	if cached {
		b.m.RecycleCaches = append(b.m.RecycleCaches, r.id)
	}
	hasSpace := r.space != "" && safeID.MatchString(r.space)
	info, err := b.copyFound(ctx, "recycle/"+r.id, func(*RepoInfo) (string, error) {
		if !hasSpace {
			return firstDir(b.itemGit(r.id)), nil
		}
		// Not yet moved into the bin, brought back since, or in the bin again as another item.
		for range 2 {
			if git := firstDir(b.itemGit(r.id), b.spaceGit(r.space)); git != "" || !holds {
				return git, nil
			}
			now, err := b.live(ctx, r.space)
			if err != nil {
				return "", err
			}
			for _, item := range now.items {
				if isDir(b.itemGit(item)) {
					return b.itemGit(item), nil
				}
			}
		}
		return "", nil
	})
	if err != nil {
		return err
	}
	switch {
	case info != nil:
		b.addRepo(info, "recycled", r.id)
	case holds:
		b.warn("recycle item %s should hold a space and its directory is not on disk", r.id)
	case cached:
		// An evicted space: its index is all there is of it here.
		indexes := []string{b.itemIndex(r.id)}
		if hasSpace {
			indexes = append(indexes, b.spaceIndex(r.space))
		}
		ok, err := b.putFirstIndex("recycle/"+r.id+"/index.db", indexes)
		if err != nil {
			return err
		}
		if !ok {
			b.note("recycle item %s is an evicted space without an index: once it is brought back it is fetched from its remote", r.id)
		}
	}
	return nil
}

// putFirstIndex adds the first of these index databases that can be copied; false when none
// can. An index can always be made again, so one that is damaged is passed over.
func (b *builder) putFirstIndex(name string, paths []string) (bool, error) {
	for _, p := range paths {
		if !fileExists(p) {
			continue
		}
		done, err := b.putIndex(name, p)
		if done || err != nil {
			return done, err
		}
		b.note("the index %s cannot be read", filepath.ToSlash(p))
	}
	return false, nil
}

// putIndex adds an index database as a consistent copy (VACUUM INTO), since the
// space's own file may be written while it is read. false: it cannot be read.
func (b *builder) putIndex(name, path string) (bool, error) {
	dir, err := os.MkdirTemp(b.tmpBase, ".petalbook-backup-tmp-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "index.db")
	if err := store.VacuumInto(b.copier.ctx, path, tmp); err != nil {
		if noRoom(err) {
			return false, fmt.Errorf("copying the index %s: %w", path, err)
		}
		return false, b.copier.fatal()
	}
	f, err := os.Open(tmp)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return true, b.z.put(name, methodDeflate, 0o644, b.copier.from(f))
}
