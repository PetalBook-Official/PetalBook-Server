package api

import (
	"net/http"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/space"
)

// fixCheck makes one of the two fixes of the check page, as a save does.
func (s *server) fixCheck(c *call) {
	var req struct {
		Kind    string `json:"kind"`
		Path    string `json:"path"`
		BaseRev string `json:"baseRev"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Kind != index.KindNoID && req.Kind != index.KindNotInType {
		writeJSON(c.w, http.StatusBadRequest, errorBody{Error: "not_fixable", Message: "Only problems of the kinds no_id and not_in_type can be fixed here."})
		return
	}
	if req.Path == "" || req.BaseRev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A fix needs path and baseRev, the rev of the page's file as it was listed.")
		return
	}
	var p *space.Page
	var err error
	switch req.Kind {
	case index.KindNoID:
		p, err = c.sp.Space.FixNoID(s.author(c), req.Path, req.BaseRev)
	default:
		id, ok := c.sp.Space.PageIDByPath(req.Path)
		if !ok {
			err = space.ErrNotFound
			break
		}
		p, err = s.drafts.FixNotInType(c.r.Context(), c.sp.Space, c.sp.Info.ID, c.user().ID, id, req.BaseRev)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPage(p))
}
