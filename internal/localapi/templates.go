package localapi

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

type TemplateDefaultsResp struct {
	Folders   map[string]string `json:"folders"`
	QuickNote string            `json:"quickNote"`
}

func ToTemplateDefaults(d space.TemplateDefaults) TemplateDefaultsResp {
	f := d.Folders
	if f == nil {
		f = map[string]string{}
	}
	return TemplateDefaultsResp{Folders: f, QuickNote: d.QuickNote}
}

func (h *Handlers) GetTemplates(c *Call) {
	list, defaults, err := c.Space.Space.Templates()
	if err != nil {
		h.fail(c.W, err)
		return
	}
	out := make([]TemplateResp, len(list))
	for i, t := range list {
		out[i] = ToTemplate(t, false)
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Templates []TemplateResp       `json:"templates"`
		Defaults  TemplateDefaultsResp `json:"defaults"`
	}{out, ToTemplateDefaults(defaults)})
}

func (h *Handlers) GetTemplate(c *Call) {
	t, err := c.Space.Space.Template(c.R.PathValue("name"))
	if errors.Is(err, space.ErrNotFound) {
		WriteError(c.W, http.StatusNotFound, "not_found", "No such template.")
		return
	}
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToTemplate(*t, true))
}

func (h *Handlers) PutTemplate(c *Call) {
	var req struct {
		BaseRev string     `json:"baseRev"`
		Meta    *page.Meta `json:"meta"`
		Body    *string    `json:"body"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	var meta page.Meta
	if req.Meta != nil {
		meta = *req.Meta
	}
	body := ""
	if req.Body != nil {
		body = *req.Body
	}
	t, err := c.Space.Space.PutTemplate(h.host.Author(c), c.R.PathValue("name"), req.BaseRev, meta, body)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToTemplate(*t, true))
}

func (h *Handlers) DeleteTemplate(c *Call) {
	err := c.Space.Space.DeleteTemplate(h.host.Author(c), c.R.PathValue("name"), c.R.URL.Query().Get("baseRev"))
	if errors.Is(err, space.ErrNotFound) {
		WriteError(c.W, http.StatusNotFound, "not_found", "No such template.")
		return
	}
	if err != nil {
		h.fail(c.W, err)
		return
	}
	c.W.WriteHeader(http.StatusNoContent)
}

// putTemplateDefaults sets the default template of a folder, or the quick-note one.
func (h *Handlers) PutTemplateDefaults(c *Call) {
	var req struct {
		Folder    *string `json:"folder"`
		Template  *string `json:"template"`
		QuickNote *string `json:"quickNote"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	var (
		d   space.TemplateDefaults
		err error
	)
	switch {
	case req.Folder != nil && req.QuickNote == nil && req.Template != nil:
		d, err = c.Space.Space.SetFolderTemplate(h.host.Author(c), *req.Folder, *req.Template)
	case req.QuickNote != nil && req.Folder == nil && req.Template == nil:
		d, err = c.Space.Space.SetQuickNoteTemplate(h.host.Author(c), *req.QuickNote)
	default:
		WriteError(c.W, http.StatusBadRequest, "invalid", `Send {"folder": …, "template": …} or {"quickNote": …}.`)
		return
	}
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToTemplateDefaults(d))
}
