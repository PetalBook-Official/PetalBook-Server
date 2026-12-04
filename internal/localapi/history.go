package localapi

import (
	"net/http"
	"strconv"

	"petalbook.app/server/internal/page"
)

type HistoryItemResp struct {
	Commit string `json:"commit"`
	Time   string `json:"time"`
	Author string `json:"author"`
	Path   string `json:"path"`
	Rev    string `json:"rev,omitempty"`
	Change string `json:"change"`
	// Via is "token" or "mcp" for a change made with an API token or through MCP.
	Via string `json:"via,omitempty"`
}

func (h *Handlers) GetHistory(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	h.host.Opened(c, Read{Kind: ViewPage, Subject: id})
	limit := 30
	if l := c.R.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 100 {
			WriteError(c.W, http.StatusBadRequest, "invalid", "Limit must be a number from 1 to 100.")
			return
		}
		limit = n
	}
	items, next, err := c.Space.Space.History(c.R.Context(), id, limit, c.R.URL.Query().Get("cursor"))
	if err != nil {
		h.fail(c.W, err)
		return
	}
	out := make([]HistoryItemResp, len(items))
	for i, it := range items {
		out[i] = HistoryItemResp{Commit: it.Commit, Time: RFC3339(it.Time), Author: it.Author, Path: it.Path, Rev: it.Rev, Change: it.Change, Via: it.Via}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Items []HistoryItemResp `json:"items"`
		Next  string            `json:"next"`
	}{out, next})
}

func (h *Handlers) GetVersion(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	h.host.Opened(c, Read{Kind: ViewPage, Subject: id})
	v, err := c.Space.Space.Version(c.R.Context(), id, c.R.PathValue("commit"))
	if err != nil {
		h.fail(c.W, err)
		return
	}
	meta := v.Meta
	if meta == nil {
		meta = page.Meta{}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Commit string    `json:"commit"`
		Time   string    `json:"time"`
		Author string    `json:"author"`
		Path   string    `json:"path"`
		Rev    string    `json:"rev"`
		Meta   page.Meta `json:"meta"`
		Body   string    `json:"body"`
	}{v.Commit, RFC3339(v.Time), v.Author, v.Path, v.Rev, meta, v.Body})
}
