package spaces

// How soon a space may be moved again. The jobs are the record: a move that
// ended well holds the next of its kind, notes and attachments apart, for
// storage.moveCooldownHours. A move an administrator makes for somebody else is
// marked so in its job, and neither waits nor holds.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// CooldownError refuses a move of a space that was moved a short time ago.
type CooldownError struct {
	// Until is from when it may be moved again.
	Until time.Time
}

func (e *CooldownError) Error() string {
	return "The space was moved a short time ago: it can be moved again after the time given."
}

// MoveOption says something of a move of attachments.
type MoveOption int

// ExemptFromCooldown marks a move an administrator makes for somebody else: it
// is not held back by an earlier move and holds none back.
const ExemptFromCooldown MoveOption = 1

// followsStorage: see assetMoveParams.Follows.
const followsStorage MoveOption = 2

// cooldownHours is how long a move that ended well holds the next (0: not at
// all).
func (m *Manager) cooldownHours(ctx context.Context) (int64, error) {
	m.initStorage(ctx)
	if m.st.set == nil {
		return 0, nil
	}
	site, _, err := m.st.set.Site(ctx)
	if err != nil {
		return 0, err
	}
	if e := site[settings.StorageMoveCooldownHours]; e != nil {
		hours, _ := e.Value.(int64)
		return max(hours, 0), nil
	}
	return 0, nil
}

// movedUntil is from when the space may be moved again by a move of the kind
// (zero: now), with a cooldown of hours. It asks only q.
func (m *Manager) movedUntil(ctx context.Context, q store.Q, kind, space string, hours int64) (time.Time, error) {
	if hours <= 0 {
		return time.Time{}, nil
	}
	done, err := store.LastMoveDone(ctx, q, kind, space)
	if errors.Is(err, store.ErrNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if until := done.Add(time.Duration(hours) * time.Hour); until.After(m.opt.Now()) {
		return until, nil
	}
	return time.Time{}, nil
}

// retryAt is movedUntil with the cooldown as it is now.
func (m *Manager) retryAt(ctx context.Context, kind, space string) (time.Time, error) {
	hours, err := m.cooldownHours(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return m.movedUntil(ctx, m.opt.Store.Q(), kind, space, hours)
}

// MoveRetryAt is from when the space may be moved to another storage place
// again (zero: now).
func (m *Manager) MoveRetryAt(ctx context.Context, id string) (time.Time, error) {
	return m.retryAt(ctx, StorageMoveKind, id)
}

// admitMove refuses a move job while an earlier one holds it back. It runs after
// the job's row is there: of two asked at once the lock key takes one, and the
// other sees what that one ended as. It is inside the insert's transaction,
// where nothing but q may be asked: a second connection of the pool may never
// come. So the job's params carry the hours.
func (m *Manager) admitMove(ctx context.Context, q store.Q, j *store.Job) error {
	var p struct {
		Exempt        bool  `json:"exempt"`
		CooldownHours int64 `json:"cooldownHours"`
	}
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return err
		}
	}
	if p.Exempt {
		return nil
	}
	until, err := m.movedUntil(ctx, q, j.Kind, j.Subject, p.CooldownHours)
	if err != nil {
		return err
	}
	if !until.IsZero() {
		return &CooldownError{Until: until}
	}
	return nil
}

// Admit: see admitMove.
func (k storageMoveKind) Admit(ctx context.Context, q store.Q, j *store.Job) error {
	return k.m.admitMove(ctx, q, j)
}

// Admit: see admitMove.
func (k moveKind) Admit(ctx context.Context, q store.Q, j *store.Job) error {
	return k.m.admitMove(ctx, q, j)
}
