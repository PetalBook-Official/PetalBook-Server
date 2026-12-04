package api

import (
	"net/http"

	"petalbook.app/server/internal/space"
)

// pinPage pins a page at the end of a folder's pins (or ahead of one that is
// pinned), or takes one off them. Both are idempotent.
func (s *server) pinPage(c *call) {
	var req struct {
		Folder string `json:"folder"`
		Pin    string `json:"pin"`
		Before string `json:"before"`
		Unpin  string `json:"unpin"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	var (
		l   space.PinList
		err error
	)
	switch {
	case (req.Pin == "") == (req.Unpin == ""):
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the id of one page to pin or to unpin.")
		return
	case req.Pin != "":
		l, err = c.sp.Space.PinPage(s.author(c), req.Folder, req.Pin, req.Before)
	case req.Before != "":
		writeError(c.w, http.StatusBadRequest, "invalid", "Before is for pinning a page.")
		return
	default:
		l, err = c.sp.Space.UnpinPage(s.author(c), req.Folder, req.Unpin)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPins(req.Folder, l))
}

// putPins puts the pinned pages of a folder in a new order. It takes as many
// as the folder has pinned, also more than MaxFolderPins written by hand: the
// limit is on adding a pin, and a reorder adds none. OrderPins refuses a list
// that is not the pins as they are, before it looks at the ids one by one.
func (s *server) putPins(c *call) {
	var req struct {
		Folder  string   `json:"folder"`
		BaseRev string   `json:"baseRev"`
		Pins    []string `json:"pins"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	l, err := c.sp.Space.OrderPins(s.author(c), req.Folder, req.BaseRev, req.Pins)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPins(req.Folder, l))
}
