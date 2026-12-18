package spaces

import (
	"context"
	"errors"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// A space's inbox, the folder quick notes go to, is kept in its space.yml
// (`inbox`, left out when it is the default), which is the truth: a rebuild
// from the storage organisation, a restore, a clone and another server read it
// there. The row (and so every list) keeps a copy. Changing it through the API
// writes the file first (Update); a pull may bring a file that says another,
// and refreshInbox makes the row follow, as refreshIcon does for the icon.

// refreshInbox brings the row's inbox in line with the open space's space.yml,
// after it was opened and after a pull. A file that says nothing is the
// default, except on open (adopt) for a space whose file does not say and whose
// row does: the row's inbox is written to the file (see below), because a pull
// that takes the key away is a change, but a file that never had one is not.
// What was last made the same is remembered, so a space whose file did
// not change costs one stat (the engine reads the file again only when it looks
// different); an index-only copy has none and changes nothing.
func (m *Manager) refreshInbox(ctx context.Context, id string, sp *space.Space, adopt bool) {
	if m.single != nil || sp == nil || sp.Evicted() {
		return
	}
	want, ok := sp.Inbox()
	if !ok {
		want = store.DefaultInbox
	}
	m.mu.Lock()
	seen, known := m.inboxSeen[id]
	m.mu.Unlock()
	if known && seen == want {
		return
	}
	row, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return
	}
	if adopt && !ok && row.Inbox != store.DefaultInbox {
		// A space made before the inbox was kept in space.yml has it only in
		// the row: the file is made to say it, nothing is reset. Where the
		// file cannot be written the row stays as it is, and the open goes on.
		if err := sp.SetInbox(space.Author{}, row.Inbox); err != nil {
			m.log.Warn("could not write the inbox of a space to its space.yml", "space", id, "error", err)
			return
		}
		want = row.Inbox
	}
	if row.Inbox != want {
		err = m.opt.Store.Tx(ctx, func(q store.Q) error { return store.SetSpaceInbox(ctx, q, id, want) })
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				m.log.Warn("could not keep the inbox of a space", "space", id, "error", err)
			}
			return
		}
		m.spaceChanged(id)
	}
	m.mu.Lock()
	if m.inboxSeen == nil {
		m.inboxSeen = map[string]string{}
	}
	m.inboxSeen[id] = want
	m.mu.Unlock()
}

// settleInbox is the inbox of a staged space, once its files are there: what
// its space.yml says (a repository it was connected to may have one), else
// inbox, which is written to space.yml unless it is the default.
func (s *Staged) settleInbox(inbox string) (string, error) {
	if own, ok := s.sp.Inbox(); ok {
		return own, nil
	}
	if inbox == store.DefaultInbox {
		return inbox, nil
	}
	if err := s.sp.SetInbox(space.Author{}, inbox); err != nil {
		return "", err
	}
	return inbox, nil
}
