package api

import (
	"net/http"

	"petalbook.app/server/internal/space"
)

func (s *server) putFolderStyle(c *call) {
	var req struct {
		Folder string `json:"folder"`
		Icon   string `json:"icon"`
		Color  string `json:"color"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	folder, err := c.sp.Space.SetFolderStyle(s.author(c), req.Folder, req.Icon, req.Color)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, space.FolderStyle{Folder: folder, Icon: req.Icon, Color: req.Color})
}

func (s *server) putSourcePresets(c *call) {
	var req struct {
		Presets *[]string `json:"presets"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	var p []string
	if req.Presets != nil {
		p = append([]string{}, *req.Presets...)
	}
	if err := c.sp.Space.SetSourcePresets(s.author(c), p); err != nil {
		s.fail(c.w, err)
		return
	}
	// What is stored: trimmed, without blanks and repeats; null when the space has chosen none.
	var stored []string
	if cur, set := c.sp.Space.SourcePresets(); set {
		stored = cur
	}
	writeJSON(c.w, http.StatusOK, struct {
		Presets []string `json:"presets"`
	}{stored})
}

func (s *server) renameTypeField(c *call) {
	var req struct {
		BaseRev string `json:"baseRev"`
		From    string `json:"from"`
		To      string `json:"to"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	r, err := c.sp.Space.RenameTypeField(s.author(c), c.r.PathValue("name"), req.BaseRev, req.From, req.To)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Type    typeResp            `json:"type"`
		Pages   int                 `json:"pages"`
		Skipped []space.SkippedPage `json:"skipped"`
	}{toType(r.Type), r.Pages, skipped})
}
