package spaces

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// The drop area's files and its daily cleanup (Core's docs/api.md, "Drop area" and its "As built"): a file item's bytes
// are DATA/drop/<item id>, never a name the person typed. The sweep deletes the expired items (never a pinned one) in
// batches with their files, and the files no row names once they are an hour old (a crash between the file and its row).

// DropDir is where the files are, under the data directory.
const DropDir = "drop"

// dropBatch is how many rows one statement deletes; dropStrayAge how old a file no row names must be to go (the row of a
// file being stored is written within moments of the file).
const (
	dropBatch    = 500
	dropStrayAge = time.Hour
)

// dropFileName is a name the server gives a file: the item's id (12 hexadecimal digits of time, 6 of sequence).
var dropFileName = regexp.MustCompile(`^[0-9a-f]{18}$`)

// DropFile is the path of an item's file.
func (m *Manager) DropFile(id string) string { return filepath.Join(m.opt.DataDir, DropDir, id) }

// RemoveDropFiles deletes the files of items by id (a name the server does not make is left alone).
func (m *Manager) RemoveDropFiles(ids []string) {
	for _, id := range ids {
		if dropFileName.MatchString(id) {
			_ = os.Remove(m.DropFile(id))
		}
	}
}

// RemoveDropItems deletes the files of the file items among them.
func (m *Manager) RemoveDropItems(items []store.DropItem) {
	for _, it := range items {
		if it.Kind == "file" {
			m.RemoveDropFiles([]string{it.ID})
		}
	}
}

// SetDropSwept gives the manager the function the sweep tells, after each batch, whose items it deleted (the streams of
// those people ask the list again). It is called with at most dropBatch distinct people and must not wait.
func (m *Manager) SetDropSwept(f func(users []string)) {
	if f == nil {
		m.dropSwept.Store(nil)
		return
	}
	m.dropSwept.Store(&f)
}

// SweepDrop is the daily cleanup of the drop area.
func (m *Manager) SweepDrop(ctx context.Context) error {
	q := m.opt.Store.Q()
	for ctx.Err() == nil {
		items, err := store.DeleteExpiredDrop(ctx, q, "", m.opt.Now(), dropBatch)
		if err != nil {
			return err
		}
		m.RemoveDropItems(items)
		if f := m.dropSwept.Load(); f != nil && len(items) > 0 {
			seen := map[string]bool{}
			var users []string
			for _, it := range items {
				if !seen[it.UserID] {
					seen[it.UserID] = true
					users = append(users, it.UserID)
				}
			}
			(*f)(users)
		}
		if len(items) < dropBatch {
			break
		}
	}
	return m.sweepStrayDropFiles(ctx)
}

// sweepStrayDropFiles deletes the files of the directory that no row names and that are an hour old, reading the
// directory in chunks so that its size does not become the memory of the sweep.
func (m *Manager) sweepStrayDropFiles(ctx context.Context) error {
	dir := filepath.Join(m.opt.DataDir, DropDir)
	d, err := os.Open(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer d.Close()
	now := m.opt.Now()
	for ctx.Err() == nil {
		entries, err := d.ReadDir(200)
		var ours []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			info, ierr := e.Info()
			if ierr != nil || now.Sub(info.ModTime()) < dropStrayAge {
				continue
			}
			if dropFileName.MatchString(e.Name()) {
				ours = append(ours, e.Name())
			} else {
				// Not a name of ours: the temporary file of an upload that died.
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
		if len(ours) > 0 {
			known, kerr := store.DropFilesKnown(ctx, m.opt.Store.Q(), ours)
			if kerr != nil {
				return kerr
			}
			for _, f := range ours {
				if !known[f] {
					_ = os.Remove(filepath.Join(dir, f))
				}
			}
		}
		if err != nil { // io.EOF at the end of the directory
			break
		}
	}
	return ctx.Err()
}

// OpenPersonalHome opens the person's own personal space, for a write that is the person's (the inbox of the drop
// area): ErrNoPersonalSpace when they have none, and what opening a space answers otherwise (ErrDisabled, ErrNotFound).
// The caller releases the handle.
func (m *Manager) OpenPersonalHome(ctx context.Context, user store.User) (*Handle, error) {
	l, err := m.list(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	for _, in := range l {
		if in.Personal && in.DirectRole == perm.Owner {
			return m.OpenMember(ctx, user, in.ID)
		}
	}
	return nil, ErrNoPersonalSpace
}
