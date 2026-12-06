package spaces

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// A space's name is kept in its space.yml, which is the truth: a rebuild from
// the storage organisation and a move read it there. The row (and so every
// list) keeps a copy. Renaming through the server writes the file first
// (Update); a pull may bring a file with another name, and refreshName makes
// the row follow, as refreshIcon does for the icon.

// fileStamp is what tells that space.yml may have changed since it was read.
type fileStamp struct {
	size int64
	mod  time.Time
}

// spaceFileName is the name space.yml at root records ("" when there is no
// file, it cannot be read or it names nothing). Whoever can push to the space's
// remote decides what is in it, so neither .petalbook nor space.yml is
// followed when it is a link (the name of a file outside the space must never
// become the space's), and at most maxSpaceFile bytes are read.
func spaceFileName(root string) (string, fileStamp) {
	st, ok := spaceFileStamp(root)
	if !ok {
		return "", fileStamp{}
	}
	f, err := openNoFollow(filepath.Join(root, ".petalbook", "space.yml"))
	if err != nil {
		return "", st
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", st
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSpaceFile))
	if err != nil {
		return "", st
	}
	var cfg struct {
		Name string `yaml:"name"`
	}
	if yaml.Unmarshal(data, &cfg) != nil {
		return "", st
	}
	return cfg.Name, st
}

// maxSpaceFile is the most of space.yml read for its name.
const maxSpaceFile = 64 << 10

// spaceFileStamp is the size and time of space.yml at root, when .petalbook is
// a directory and space.yml a regular file, neither of them a link.
func spaceFileStamp(root string) (fileStamp, bool) {
	dir := filepath.Join(root, ".petalbook")
	if di, err := os.Lstat(dir); err != nil || !di.IsDir() {
		return fileStamp{}, false
	}
	fi, err := os.Lstat(filepath.Join(dir, "space.yml"))
	if err != nil || !fi.Mode().IsRegular() {
		return fileStamp{}, false
	}
	return fileStamp{fi.Size(), fi.ModTime()}, true
}

// refreshName brings the row's name in line with the name in the open space's
// space.yml, after it was opened and after a pull. A file that did not change
// since it was last looked at costs one stat; an index-only copy has none.
func (m *Manager) refreshName(ctx context.Context, id string, sp *space.Space) {
	if m.single != nil || sp == nil || sp.Evicted() {
		return
	}
	if fs, ok := spaceFileStamp(sp.Root()); ok {
		m.mu.Lock()
		same := m.nameSeen[id] == fs
		m.mu.Unlock()
		if same {
			return
		}
	}
	file, st := spaceFileName(sp.Root())
	name, err := ValidName(file)
	if err != nil {
		return // no name, or one the server would not take: the row stays
	}
	row, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return
	}
	if row.Name != name {
		err = m.opt.Store.Tx(ctx, func(q store.Q) error { return store.RenameSpace(ctx, q, id, name) })
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				m.log.Warn("could not keep the name of a space", "space", id, "error", err)
			}
			return
		}
		m.spaceChanged(id)
	}
	m.mu.Lock()
	if m.nameSeen == nil {
		m.nameSeen = map[string]fileStamp{}
	}
	m.nameSeen[id] = st
	m.mu.Unlock()
}
