package api

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/spaces"
)

// Pinned and recent spaces (docs/api.md, "Pinned and recent spaces"): the
// Space object of every list and answer gains the caller's own pin and last
// visit, and a person pins and unpins a space for their own switcher.

// spaceOut is a Space with what the caller keeps of it. Core's Space is its
// fields flattened in; Pinned is always there, VisitedAt is null for a space
// never opened.
type spaceOut struct {
	spaceResp
	Pinned bool `json:"pinned"`
	// PinnedAt is when it was pinned, with milliseconds, so clients can order pins; null when not pinned.
	PinnedAt  *string `json:"pinnedAt"`
	VisitedAt *string `json:"visitedAt"`
}

// spaceOuts are spaces as the API shows them to the caller. A view as another
// person shows no pin and no visit: they are the person's own.
func (s *server) spaceOuts(c *call, in []spaces.Info) []spaceOut {
	base := toSpaces(in)
	out := make([]spaceOut, len(in))
	for i := range in {
		out[i].spaceResp = base[i]
		if c.viewAs != nil {
			continue
		}
		out[i].Pinned = !in[i].PinnedAt.IsZero()
		if !in[i].PinnedAt.IsZero() {
			v := in[i].PinnedAt.UTC().Format("2006-01-02T15:04:05.000Z")
			out[i].PinnedAt = &v
		}
		out[i].VisitedAt = timeOrNil(in[i].VisitedAt)
	}
	return out
}

// listSpaces is GET /api/spaces: the caller's spaces.
func (s *server) listSpaces(c *call) {
	l, err := s.visibleSpaces(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Spaces []spaceOut `json:"spaces"`
	}{s.spaceOuts(c, l)})
}

// getMeta is GET /api/meta: the version, the limits of what may be sent and the
// caller's spaces (none for a visitor who is not signed in).
func (s *server) getMeta(c *call) {
	list := []spaceOut{}
	maxUpload := s.opt.MaxUpload
	if c.p != nil && c.p.User.ID != "" {
		l, err := s.visibleSpaces(c)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		list = s.spaceOuts(c, l)
		maxUpload = s.fileLimit(c)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Version   string     `json:"version"`
		MaxUpload int64      `json:"maxUpload"`
		MaxImport int64      `json:"maxImport"`
		Spaces    []spaceOut `json:"spaces"`
	}{s.opt.Version, maxUpload, s.opt.MaxImport, list})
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
