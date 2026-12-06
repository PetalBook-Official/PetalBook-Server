package spaces

import (
	"context"
	"errors"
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
// file, it cannot be read or it names nothing).
func spaceFileName(root string) (string, fileStamp) {
	p := filepath.Join(root, ".petalbook", "space.yml")
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return "", fileStamp{}
	}
	st := fileStamp{fi.Size(), fi.ModTime()}
	data, err := os.ReadFile(p)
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

// refreshName brings the row's name in line with the name in the open space's
// space.yml, after it was opened and after a pull. A file that did not change
// since it was last looked at costs one stat; an index-only copy has none.
func (m *Manager) refreshName(ctx context.Context, id string, sp *space.Space) {
	if m.single != nil || sp == nil || sp.Evicted() {
		return
	}
	p := filepath.Join(sp.Root(), ".petalbook", "space.yml")
	if fi, err := os.Stat(p); err == nil {
		m.mu.Lock()
		same := m.nameSeen[id] == fileStamp{fi.Size(), fi.ModTime()}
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
