package localapi

import (
	"errors"
	"net/http"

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
