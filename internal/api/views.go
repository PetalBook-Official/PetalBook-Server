package api

import (
	"net/http"

	"petalbook.app/server/internal/space"
)

// putViews replaces the views of a folder or a tag.
func (s *server) putViews(c *call) {
	var req struct {
		Folder  *string   `json:"folder"`
		Tag     string    `json:"tag"`
		BaseRev string    `json:"baseRev"`
		Views   *viewList `json:"views"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, space.MaxViewsBody) {
		return
	}
	if req.BaseRev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A change needs baseRev, the rev of the views it started from.")
		return
	}
	if req.Views == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "A change needs views, the whole list the folder or tag is to have.")
		return
	}
	l, err := c.sp.Space.PutViews(s.author(c), space.ViewScope{Folder: req.Folder, Tag: req.Tag}, req.BaseRev, []space.View(*req.Views))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toViews(l))
}
