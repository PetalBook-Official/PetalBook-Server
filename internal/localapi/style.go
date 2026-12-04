package localapi

import (
	"net/http"

	"petalbook.app/server/internal/space"
)

// getAppearance answers the icons and colours of the folders and the presets
// of the sources a space chose (null: it chose none, and the client's defaults
// apply).
func (h *Handlers) GetAppearance(c *Call) {
	styles := c.Space.Space.Styles()
	presets, set := c.Space.Space.SourcePresets()
	var sp []string
	if set {
		sp = presets
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Folders       []space.FolderStyle `json:"folders"`
		SourcePresets []string            `json:"sourcePresets"`
		IconColors    []string            `json:"iconColors"`
	}{styles, sp, space.IconColors})
}

// getSources answers the sources the pages use, most used first.
func (h *Handlers) GetSources(c *Call) {
	list, err := c.Space.Space.UsedSources()
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Sources any `json:"sources"`
	}{list})
}

func (h *Handlers) PutFolderStyle(c *Call) {
	var req struct {
		Folder string `json:"folder"`
		Icon   string `json:"icon"`
		Color  string `json:"color"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	folder, err := c.Space.Space.SetFolderStyle(h.host.Author(c), req.Folder, req.Icon, req.Color)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, space.FolderStyle{Folder: folder, Icon: req.Icon, Color: req.Color})
}

func (h *Handlers) PutSourcePresets(c *Call) {
	var req struct {
		Presets *[]string `json:"presets"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	var p []string
	if req.Presets != nil {
		p = append([]string{}, *req.Presets...)
	}
	if err := c.Space.Space.SetSourcePresets(h.host.Author(c), p); err != nil {
		h.fail(c.W, err)
		return
	}
	// What is stored: trimmed, without blanks and repeats; null when the space has chosen none.
	var stored []string
	if cur, set := c.Space.Space.SourcePresets(); set {
		stored = cur
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Presets []string `json:"presets"`
	}{stored})
}

func (h *Handlers) RenameTypeField(c *Call) {
	var req struct {
		BaseRev string `json:"baseRev"`
		From    string `json:"from"`
		To      string `json:"to"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	r, err := c.Space.Space.RenameTypeField(h.host.Author(c), c.R.PathValue("name"), req.BaseRev, req.From, req.To)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Type    TypeResp            `json:"type"`
		Pages   int                 `json:"pages"`
		Skipped []space.SkippedPage `json:"skipped"`
	}{ToType(r.Type), r.Pages, skipped})
}
