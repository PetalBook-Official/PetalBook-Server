package localapi

import (
	"encoding/json"
	"net/http"
)

type problemResp struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	ID      string `json:"id,omitempty"`
	Message string `json:"message"`
	// Rev is the current rev of the file the problem is in: the baseRev of a
	// fix (a file without an id has no page to read it from).
	Rev    string          `json:"rev"`
	Detail json.RawMessage `json:"detail,omitempty"`
	Fix    *string         `json:"fix"`
}

// getChecks lists what is wrong in the space, from the index (docs/api.md,
// "Checks").
func (h *Handlers) GetChecks(c *Call) {
	q := c.R.URL.Query()
	counts, items, next, err := c.Space.Space.Checks(q.Get("kind"), q.Get("cursor"))
	if err != nil {
		h.fail(c.W, err)
		return
	}
	out := make([]problemResp, len(items))
	for i, it := range items {
		out[i] = problemResp{Kind: it.Kind, Path: it.Path, ID: it.ID, Message: it.Message, Rev: it.Rev, Detail: it.Detail}
		if it.Fix != "" {
			f := it.Fix
			out[i].Fix = &f
		}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Counts map[string]int `json:"counts"`
		Items  []problemResp  `json:"items"`
		Next   string         `json:"next"`
	}{counts, out, next})
}
