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
