package spaces

// A move waits and runs long after it was asked for, so the person's right to
// make it is asked again: when a run starts and before the space is switched.

import (
	"context"
	"errors"

	"petalbook.app/server/internal/store"
)

var errMoverGone = errors.New("The person who asked for the move may not move this space any more: it stays where it was.")

// SetMoverCheck installs the judge of whether a person may still make a move of
// the space, of its attachments or of the whole of it: the rules are the API's.
// Call it before the jobs run.
func (m *Manager) SetMoverCheck(f func(ctx context.Context, person, space string, attachments bool) (bool, error)) {
	m.moverMay = f
}

// stillMayMove refuses the job's move when whoever asked for it may no longer
// make it. A move the server itself asked for has nobody to ask of.
func (m *Manager) stillMayMove(ctx context.Context, j *store.Job) error {
	if m.moverMay == nil || j.MadeBy == "" {
		return nil
	}
	ok, err := m.moverMay(ctx, j.MadeBy, j.Subject, j.Kind == MoveKind)
	if err == nil && !ok && j.Kind == MoveKind && paramsOf(j).Follows {
		// An administrator who is no member may move the space, and its attachments with it.
		ok, err = m.moverMay(ctx, j.MadeBy, j.Subject, false)
	}
	if err == nil && !ok {
		err = errMoverGone
	}
	return err
}
