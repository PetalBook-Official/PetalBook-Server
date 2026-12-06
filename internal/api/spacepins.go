package api

import (
	"errors"
	"net/http"
	"time"

	"petalbook.app/server/internal/spaces"
)

// Pinned and recent spaces (docs/api.md, "Pinned and recent spaces"): the
// Space object of every list and answer carries the caller's own pin and last
// visit (toSpaces fills Core's fields from spaces.Info, which the list reads
// with one query), and a person pins and unpins a space for their own switcher.

// pinnedAtOf is the time of a pin with milliseconds, so that pins made in one
// second keep their order; null when not pinned.
func pinnedAtOf(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := t.UTC().Format("2006-01-02T15:04:05.000Z")
	return &v
}

// pinSpace is PUT /api/spaces/{space}/pin: it pins the space for the caller;
// at the limit, 409 pin_limit.
func (s *server) pinSpace(c *call) {
	err := s.spaces.Pin(c.r.Context(), c.user().ID, c.sp.Info.ID)
	if errors.Is(err, spaces.ErrPinLimit) {
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "pin_limit", Message: "You have as many spaces pinned as you may; unpin one first.", Current: map[string]int{"max": spaces.MaxPins}})
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// unpinSpace is DELETE /api/spaces/{space}/pin; also when it was not pinned.
func (s *server) unpinSpace(c *call) {
	if err := s.spaces.Unpin(c.r.Context(), c.user().ID, c.sp.Info.ID); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}
