package localapi

import (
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
