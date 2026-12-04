package api

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/space"
)

func (s *server) getTypes(c *call) {
	types, bindings, err := c.sp.Space.Types()
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]typeResp, len(types))
	for i, t := range types {
		out[i] = toType(t)
	}
	if bindings == nil {
		bindings = []space.Binding{}
	}
	// What the server did about a settings file it could not use is for those
	// who look after the space.
	var notices []space.SettingsNotice
	if c.sp.Info.Perms.Has(perm.Manage) {
		notices = c.sp.Space.SettingsNotices()
	}
	writeJSON(c.w, http.StatusOK, struct {
		Types           []typeResp             `json:"types"`
		Bindings        []space.Binding        `json:"bindings"`
		SettingsNotices []space.SettingsNotice `json:"settingsNotices,omitempty"`
	}{out, bindings, notices})
}

// putType makes a type or changes one.
func (s *server) putType(c *call) {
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
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	in := space.TypeInput{Title: req.Title, Icon: req.Icon, Color: req.Color}
	for _, f := range req.Fields {
		in.Fields = append(in.Fields, space.FieldInput{Key: f.Key, Title: f.Title, Kind: f.Kind, Options: f.Options})
	}
	t, err := c.sp.Space.PutType(s.author(c), c.r.PathValue("name"), req.BaseRev, in)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toType(t))
}

// deleteType removes a type and the bindings to it.
func (s *server) deleteType(c *call) {
	if err := c.sp.Space.DeleteType(s.author(c), c.r.PathValue("name"), c.r.URL.Query().Get("baseRev")); err != nil {
		if errors.Is(err, space.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such type.")
			return
		}
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// putFolderType binds a folder to a type, or unbinds it ("type": "").
func (s *server) putFolderType(c *call) {
	var req struct {
		Folder string `json:"folder"`
		Type   string `json:"type"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	folder, err := c.sp.Space.BindFolder(s.author(c), req.Folder, req.Type)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Folder string `json:"folder"`
		Type   string `json:"type"`
	}{folder, req.Type})
}
