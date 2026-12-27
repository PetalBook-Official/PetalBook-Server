package connections

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/store"
)

// ErrHeld: the authorisation came with a backup to a restored site that is held
// (store.Hold), and is not renewed there.
var ErrHeld = errors.New("a restored site does not renew the connections of the backup before it is released")

// heldBack says whether a renewal of the link waits for the release of a restored site: a
// refresh token is good once, so renewing a link that came with the backup would end it for
// the server the backup was made from, which may still run. A link the person made since the
// restore is this server's own.
func (t *Tokens) heldBack(l *store.RepoLink) bool {
	h, held := t.opt.Store.Held()
	return held && l.Connected.Before(h.Since)
}

func errHeld(providerID string) *Error {
	e := Errorf(providerID, http.StatusServiceUnavailable, CodeUnavailable,
		"This server was restored from a backup and has not been released, so it does not renew connections that came with the backup. Try again after an administrator has released it, or connect the account again.")
	e.Err = ErrHeld
	return e
}
