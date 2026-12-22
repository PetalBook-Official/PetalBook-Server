package spaces

import (
	"context"
	"errors"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// What the to-dos' scheduler and routes ask of the spaces (docs/design/milestones/todo-reminders.md, section 4).

// ReadableSpace says whether the person can read the space, by the check GET /api/spaces makes (a member directly or
// through a group, their membership of the organisation not suspended, the space not deleted), and gives their view of
// it. It is a lookup in the person's cached list. An administrator's way into spaces they are not a member of does not
// count: a to-do is the person's own.
func (m *Manager) ReadableSpace(ctx context.Context, userID, spaceID string) (Info, bool, error) {
	if m.single != nil {
		return Info{}, false, nil
	}
	in, ok, err := m.infoOf(ctx, userID, spaceID)
	if errors.Is(err, ErrNotFound) {
		return Info{}, false, nil // deleted since
	}
	if err != nil || !ok || !in.Perms.Has(perm.Read) {
		return Info{}, false, err
	}
	return in, true, nil
}

// PageTitles reads, from the index of the space when it is open, the titles of the pages with these ids (at most 500):
// one query. A page the index does not have is not in the answer. open is false for a space that is not open (it is not
// opened for this: a closed space's titles are the ones last stored).
func (m *Manager) PageTitles(spaceID string, ids []string) (titles map[string]string, open bool, err error) {
	if len(ids) == 0 {
		return nil, true, nil
	}
	sp, release, ok := m.peekOpen(spaceID)
	if !ok {
		return nil, false, nil
	}
	defer release()
	sums, err := sp.Summaries(ids)
	if err != nil {
		return nil, true, err
	}
	titles = make(map[string]string, len(sums))
	for id, s := range sums {
		t := s.Title
		if t == "" {
			t = s.Label
		}
		titles[id] = t
	}
	return titles, true, nil
}

// SweepTodos is the daily cleanup of the to-dos: the rows whose space the person could not read for longer than
// store.TodoLostKeep are deleted (a range of todos_lost).
func (m *Manager) SweepTodos(ctx context.Context) error {
	n, err := store.PurgeLostTodos(ctx, m.opt.Store.Q(), m.opt.Now().Add(-store.TodoLostKeep))
	if err == nil && n > 0 {
		m.log.Info("deleted the to-dos of spaces their people could no longer read", "count", n)
	}
	return err
}
