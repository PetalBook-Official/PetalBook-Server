package localapi

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/space"
)

func (h *Handlers) GetTypes(c *Call) {
	types, bindings, err := c.Space.Space.Types()
	if err != nil {
		h.fail(c.W, err)
		return
	}
	out := make([]TypeResp, len(types))
	for i, t := range types {
		out[i] = ToType(t)
	}
	if bindings == nil {
		bindings = []space.Binding{}
	}
	// What the server did about a settings file it could not use is for those
	// who look after the space.
	var notices []space.SettingsNotice
	if c.Space.CanManage {
		notices = c.Space.Space.SettingsNotices()
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Types           []TypeResp             `json:"types"`
		Bindings        []space.Binding        `json:"bindings"`
		SettingsNotices []space.SettingsNotice `json:"settingsNotices,omitempty"`
	}{out, bindings, notices})
}

// putType makes a type or changes one.
func (h *Handlers) PutType(c *Call) {
	var req struct {
		BaseRev string  `json:"baseRev"`
		Title   string  `json:"title"`
		Icon    *string `json:"icon"`
		Color   *string `json:"color"`
		Fields  []struct {
			Key     string   `json:"key"`
			Title   string   `json:"title"`
			Kind    string   `json:"kind"`
			Options []string `json:"options"`
		} `json:"fields"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	in := space.TypeInput{Title: req.Title, Icon: req.Icon, Color: req.Color}
	for _, f := range req.Fields {
		in.Fields = append(in.Fields, space.FieldInput{Key: f.Key, Title: f.Title, Kind: f.Kind, Options: f.Options})
	}
	t, err := c.Space.Space.PutType(h.host.Author(c), c.R.PathValue("name"), req.BaseRev, in)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToType(t))
}

// deleteType removes a type and the bindings to it.
func (h *Handlers) DeleteType(c *Call) {
	if err := c.Space.Space.DeleteType(h.host.Author(c), c.R.PathValue("name"), c.R.URL.Query().Get("baseRev")); err != nil {
		if errors.Is(err, space.ErrNotFound) {
			WriteError(c.W, http.StatusNotFound, "not_found", "No such type.")
			return
		}
		h.fail(c.W, err)
		return
	}
	c.W.WriteHeader(http.StatusNoContent)
}

// putFolderType binds a folder to a type, or unbinds it ("type": "").
func (h *Handlers) PutFolderType(c *Call) {
	var req struct {
		Folder string `json:"folder"`
		Type   string `json:"type"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	folder, err := c.Space.Space.BindFolder(h.host.Author(c), req.Folder, req.Type)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Folder string `json:"folder"`
		Type   string `json:"type"`
	}{folder, req.Type})
}
