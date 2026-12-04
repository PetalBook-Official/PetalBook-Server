package localapi

import (
	"net/http"
	"strconv"

	"petalbook.app/server/internal/space"
)

// deleteTag takes a tag from every page that has it, and its colour and saved
// views with it.
func (h *Handlers) DeleteTag(c *Call) {
	v := c.R.URL.Query()
	pages, err := strconv.Atoi(v.Get("pages"))
	if err != nil || pages < 0 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Pages is the number of pages the tag is on, as you were shown it.")
		return
	}
	r, err := c.Space.Space.ChangeTag(h.host.Author(c), space.TagChange{From: v.Get("tag"), Pages: pages})
	if err != nil {
		h.fail(c.W, err)
		return
	}
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Tag     string              `json:"tag"`
		Pages   int                 `json:"pages"`
		Skipped []space.SkippedPage `json:"skipped"`
	}{r.From, r.Pages, skipped})
}
