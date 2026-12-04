package localapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/space"
)

// getViews lists the views of a folder or a tag.
func (h *Handlers) GetViews(c *Call) {
	v := c.R.URL.Query()
	scope := space.ViewScope{Tag: v.Get("tag")}
	if v.Has("folder") {
		f := v.Get("folder")
		scope.Folder = &f
	}
	l, err := c.Space.Space.Views(scope)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToViews(l))
}

// ViewList is the views of a request. It reads the list entry by entry and
// stops at the first one beyond the most a folder or tag may have, before it
// builds the rest: a body of empty objects would otherwise be turned into
// millions of views before any limit is looked at.
type ViewList []space.View

// getGroups counts the pages of a folder or a tag by the values of a property.
func (h *Handlers) GetGroups(c *Call) {
	v := c.R.URL.Query()
	tags, ok := queryTags(v)
	if !ok {
		WriteError(c.W, http.StatusBadRequest, "invalid", fmt.Sprintf("At most %d different tags.", maxQueryTags))
		return
	}
	q := index.GroupQuery{Tags: tags, Key: v.Get("key")}
	if q.Key == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Key is the property to count by.")
		return
	}
	if v.Has("folder") {
		f := v.Get("folder")
		if err := space.ValidFolder(f); err != nil {
			h.fail(c.W, err)
			return
		}
		q.Folder = &f
	}
	switch v.Get("recursive") {
	case "", "false":
	case "true":
		q.Recursive = true
	default:
		WriteError(c.W, http.StatusBadRequest, "invalid", "Recursive must be true or false.")
		return
	}
	if q.Folder == nil && len(q.Tags) == 0 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Give a folder or a tag to count the pages of.")
		return
	}
	if raw := v.Get("filter"); raw != "" {
		fs, err := parseFilters(raw)
		if err != nil {
			WriteError(c.W, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		q.Filters = fs
	}
	res, err := c.Space.Space.Groups(q)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, res)
}

func (l *ViewList) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil // null: as if views was left out
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("views must be a list")
	}
	out := ViewList{}
	for dec.More() {
		if len(out) == space.MaxViews {
			return fmt.Errorf("a folder or a tag has at most %d views", space.MaxViews)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var v space.View
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		out = append(out, v)
	}
	*l = out
	return nil
}

// putViews replaces the views of a folder or a tag.
func (h *Handlers) PutViews(c *Call) {
	var req struct {
		Folder  *string   `json:"folder"`
		Tag     string    `json:"tag"`
		BaseRev string    `json:"baseRev"`
		Views   *ViewList `json:"views"`
	}
	if !h.readJSONMax(c.W, c.R, &req, false, space.MaxViewsBody) {
		return
	}
	if req.BaseRev == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A change needs baseRev, the rev of the views it started from.")
		return
	}
	if req.Views == nil {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A change needs views, the whole list the folder or tag is to have.")
		return
	}
	l, err := c.Space.Space.PutViews(h.host.Author(c), space.ViewScope{Folder: req.Folder, Tag: req.Tag}, req.BaseRev, []space.View(*req.Views))
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToViews(l))
}
