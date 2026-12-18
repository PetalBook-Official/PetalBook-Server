package spaces

import (
	"context"
	"errors"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// A space's inbox, the folder quick notes go to, is kept in its space.yml
// (`inbox`), which is the truth: a rebuild from the storage organisation, a
// restore, a clone and another server read it there. The row (and so every
// list) keeps a copy. Changing it through the API writes the file first
// (Update), and always writes the key, `Inbox` too. A key in the file wins: a
// pull may bring a file that says another, and refreshInbox makes the row
// follow, as refreshIcon does for the icon. A file with no key has no opinion:
// the row stays as it is (an older space has its inbox only there), and a key
// someone deletes is not a reset. Opening and pulling never write the file.

// refreshInbox makes the row's inbox the one the open space's space.yml says,
// after the space was opened and after a pull. With no key it changes nothing.
// What was last made the same is remembered, so a space whose file did not
// change costs one stat (the engine reads the file again only when it looks
// different); Update keeps the memo in step. An index-only copy has no file and
// changes nothing.
func (m *Manager) refreshInbox(ctx context.Context, id string, sp *space.Space) {
	if m.single != nil || sp == nil || sp.Evicted() {
		return
	}
	want, ok := sp.Inbox()
	if !ok {
		return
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
	m.noteInbox(id, want)
}

// noteInbox remembers that the row and the file say inbox.
func (m *Manager) noteInbox(id, inbox string) {
	m.mu.Lock()
	if m.inboxSeen == nil {
		m.inboxSeen = map[string]string{}
	}
	m.inboxSeen[id] = inbox
	m.mu.Unlock()
}

// settleInbox is the inbox of a staged space, once its files are there: what
// its space.yml says (a repository it was connected to may have one; a key wins
// over what was asked for), else inbox, which is written to space.yml unless it
// is the default.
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
