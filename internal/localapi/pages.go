package localapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

// maxQueryTags is the most different tags a listing or a count may ask for:
// each is a condition in the query.
const maxQueryTags = 10

// queryTags reads the repeated tag parameter without its duplicates, and
// reports false when more than maxQueryTags different tags are given.
func queryTags(v url.Values) ([]string, bool) {
	var out []string
	seen := map[string]bool{}
	for _, t := range v["tag"] {
		if seen[t] {
			continue
		}
		if seen[t] = true; len(out) == maxQueryTags {
			return nil, false
		}
		out = append(out, t)
	}
	return out, true
}

// ParseListQuery reads the parameters of a listing (GET …/pages, and the
// listing tools of /mcp) into a query. body says that the bodies were asked for
// too (body=1).
func ParseListQuery(v url.Values) (q index.Query, body bool, err error) {
	tags, ok := queryTags(v)
	if !ok {
		return q, false, BadQuery(fmt.Sprintf("At most %d different tags.", maxQueryTags))
	}
	q = index.Query{Tags: tags, Text: v.Get("q"), Sort: v.Get("sort"), Cursor: v.Get("cursor")}
	if v.Has("folder") {
		f := v.Get("folder")
		if err := space.ValidFolder(f); err != nil {
			return q, false, err
		}
		q.Folder = &f
	}
	switch rec := v.Get("recursive"); rec {
	case "", "false":
	case "true":
		q.Recursive = true
	default:
		return q, false, BadQuery("Recursive must be true or false.")
	}
	switch in := v.Get("in"); in {
	case "":
	case "title":
		q.TitleOnly = true
	default:
		return q, false, BadQuery("In must be title.")
	}
	// A day in UTC: "from" is its first moment, "to" its last.
	day := func(name string) (t time.Time, set bool, err error) {
		raw := v.Get(name)
		if raw == "" {
			return t, false, nil
		}
		t, perr := time.Parse("2006-01-02", raw)
		// Years the index can compare: file times are kept in nanoseconds
		// since 1970, which run out in 2262. A day outside is refused rather
		// than turned into a bound that means something else.
		if perr != nil || t.Year() < 1970 || t.Year() > 2261 {
			return t, false, BadQuery(name + " must be a day like 2026-11-01, from 1970 to 2261.")
		}
		return t, true, nil
	}
	if t, set, err := day("updatedFrom"); err != nil {
		return q, false, err
	} else if set {
		q.UpdatedFrom = t.UnixNano()
	}
	if t, set, err := day("updatedTo"); err != nil {
		return q, false, err
	} else if set {
		q.UpdatedTo = t.AddDate(0, 0, 1).UnixNano()
	}
	if t, set, err := day("createdFrom"); err != nil {
		return q, false, err
	} else if set {
		q.CreatedFrom = t.Format("2006-01-02")
	}
	if t, set, err := day("createdTo"); err != nil {
		return q, false, err
	} else if set {
		q.CreatedTo = t.Format("2006-01-02")
	}
	switch v.Get("props") {
	case "", "0", "false":
	case "1", "true":
		q.Props = true
	default:
		return q, false, BadQuery("Props must be 1 or 0.")
	}
	switch v.Get("body") {
	case "", "0", "false":
	case "1", "true":
		body = true
	default:
		return q, false, BadQuery("Body must be 1 or 0.")
	}
	if raw := v.Get("filter"); raw != "" {
		fs, err := parseFilters(raw)
		if err != nil {
			return q, false, BadQuery(err.Error())
		}
		q.Filters = fs
	}
	if l := v.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil {
			return q, false, BadQuery("Limit must be a number from 1 to 200.")
		}
		q.Limit = n
		if n == 0 { // 0 means "default" inside the index; over HTTP it is out of range
			q.Limit = -1
		}
	}
	if body {
		// Every body is a file to read: only a few at a time.
		if q.Limit == 0 {
			q.Limit = space.MaxBodies
		}
		if q.Limit > space.MaxBodies {
			return q, false, BadQuery("With body=1 the limit is at most " + strconv.Itoa(space.MaxBodies) + ".")
		}
	}
	return q, body, nil
}

func (h *Handlers) ListPages(c *Call) {
	q, body, err := ParseListQuery(c.R.URL.Query())
	if err != nil {
		h.fail(c.W, err)
		return
	}
	pinsFirst, err := WantsPins(c.R.URL.Query(), q, body)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	if body {
		// A listing with the pages' text reads them all: one row an hour says so.
		h.host.Opened(c, Read{Kind: ViewBodies})
	}
	types := c.Space.Space.TypeResolver()
	var (
		pinned  *[]SummaryResp
		pinsRev string
	)
	if pinsFirst && q.Cursor == "" {
		sums, rev, err := c.Space.Space.PinnedPages(*q.Folder)
		if err != nil {
			h.fail(c.W, err)
			return
		}
		section := make([]SummaryResp, len(sums))
		for i, it := range sums {
			section[i] = ToSummary(it, types)
			section[i].Pinned = true
		}
		pinned, pinsRev = &section, rev
	} else if pinsFirst {
		q.Cursor, pinsRev, err = PinsPage(c.Space.Space, *q.Folder, q.Cursor)
		var moved *ErrPinsMoved
		if errors.As(err, &moved) {
			WriteJSON(c.W, http.StatusConflict, ErrorBody{Error: "conflict", Message: moved.Error(), Current: map[string]string{"pinsRev": moved.Rev}})
			return
		}
		if err != nil {
			h.fail(c.W, err)
			return
		}
	}
	res, err := c.Space.Space.List(q)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	items := make([]SummaryResp, 0, len(res.Items))
	pins := c.Space.Space.PinResolver()
	for _, it := range res.Items {
		isPinned := pins.Pinned(it.Folder, it.ID)
		if isPinned && pinsFirst {
			continue // it is in the pinned section, on the first page
		}
		sm := ToSummary(it, types)
		sm.Pinned = isPinned
		items = append(items, sm)
	}
	if body {
		bodies, err := c.Space.Space.Bodies(res.Items)
		if err != nil {
			h.fail(c.W, err)
			return
		}
		for i := range items {
			items[i].Body = &bodies[i]
		}
	}
	out := struct {
		Items []SummaryResp `json:"items"`
		Next  string        `json:"next"`
		// Pinned and PinsRev are on the first page of a listing with pins=first.
		Pinned  *[]SummaryResp `json:"pinned,omitempty"`
		PinsRev *string        `json:"pinsRev,omitempty"`
	}{Items: items, Next: res.Next}
	if pinsFirst {
		// The next page is checked against the pins of the section (see PinsCursor).
		out.Next = PinsCursor(res.Next, pinsRev)
		if pinned != nil {
			out.Pinned, out.PinsRev = pinned, &pinsRev
		}
	}
	WriteJSON(c.W, http.StatusOK, out)
}

// maxFilterParam is the most a filter parameter may be.
const maxFilterParam = 128 << 10

// parseFilters reads the filter parameter: a JSON array of
// {"key", "op", "values"}. The values keep their JSON types (a number is a
// number, not text).
func parseFilters(raw string) ([]index.Filter, error) {
	const bad = "filter must be a JSON array of {\"key\", \"op\", \"values\"}"
	// Room for a board's "other values" column on a select field with as many
	// options as one may have (500 of 200 bytes), all excluded.
	if len(raw) > maxFilterParam {
		return nil, errors.New("filter is too long")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var in []struct {
		Key    string `json:"key"`
		Op     string `json:"op"`
		Values []any  `json:"values"`
	}
	if err := dec.Decode(&in); err != nil {
		return nil, errors.New(bad)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New(bad)
	}
	out := make([]index.Filter, len(in))
	for i, f := range in {
		out[i] = index.Filter{Key: f.Key, Op: f.Op, Values: f.Values}
	}
	return out, nil
}

func (h *Handlers) GetTree(c *Call) {
	folders, err := c.Space.Space.Tree()
	if err != nil {
		h.fail(c.W, err)
		return
	}
	type folderResp struct {
		Path    string `json:"path"`
		Pages   int    `json:"pages"`
		Updated string `json:"updated,omitempty"` // the newest page in it or below, as a page's updated; none when empty
	}
	out := make([]folderResp, len(folders))
	for i, f := range folders {
		out[i] = folderResp{Path: f.Path, Pages: f.Pages}
		if f.Updated != nil {
			out[i].Updated = RFC3339(*f.Updated)
		}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Folders []folderResp `json:"folders"`
	}{out})
}

func (h *Handlers) GetTags(c *Call) {
	tags, err := c.Space.Space.Tags()
	if err != nil {
		h.fail(c.W, err)
		return
	}
	type tagResp struct {
		index.TagCount
		Color   string `json:"color,omitempty"`
		Updated string `json:"updated,omitempty"`
	}
	colors := c.Space.Space.TagColors()
	out := make([]tagResp, len(tags))
	for i, t := range tags {
		out[i] = tagResp{TagCount: t, Color: colors[t.Tag]}
		if t.Updated != 0 {
			out[i].Updated = RFC3339(time.Unix(0, t.Updated))
		}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Tags []tagResp `json:"tags"`
	}{out})
}

// GetSpaceTenant is GET …/tenant: the tenant the space is in.
func (h *Handlers) GetSpaceTenant(c *Call) {
	WriteJSON(c.W, http.StatusOK, struct {
		Tenant string `json:"tenant"`
	}{c.Space.Tenant})
}

func (h *Handlers) CreatePage(c *Call) {
	var req struct {
		Folder string    `json:"folder"`
		Meta   page.Meta `json:"meta"`
		Body   string    `json:"body"`
		// Template is the template to make the page from: absent for the
		// folder's (or the quick-note) default, "" for none.
		Template *string `json:"template"`
		// TZ is the client's offset in minutes east of UTC, for the variables.
		TZ *int `json:"tz"`
	}
	if !h.readJSON(c.W, c.R, &req, true) {
		return
	}
	in := space.CreateInput{Folder: req.Folder, Meta: req.Meta, Body: req.Body}
	tz := 0
	if req.TZ != nil {
		if *req.TZ < -840 || *req.TZ > 840 {
			WriteError(c.W, http.StatusBadRequest, "invalid", "Tz is minutes east of UTC, from -840 to 840.")
			return
		}
		tz = *req.TZ
	}
	// A page made in the inbox is a quick note.
	if err := c.Space.Space.ApplyTemplate(&in, req.Template, req.Folder != "" && page.NameKey(strings.Trim(req.Folder, "/")) == page.NameKey(c.Space.Inbox), tz); err != nil {
		h.fail(c.W, err)
		return
	}
	p, err := c.Space.Space.Create(h.host.Author(c), in)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	c.W.Header().Set("Location", "/api/spaces/"+url.PathEscape(c.Space.ID)+"/pages/"+url.PathEscape(p.ID))
	WriteJSON(c.W, http.StatusCreated, ToPage(p))
}

func (h *Handlers) MovePage(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	var req struct {
		Folder string `json:"folder"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	p, err := c.Space.Space.Move(h.host.Author(c), id, req.Folder)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToPage(p))
}

func (h *Handlers) CreateFolder(c *Call) {
	var req struct {
		Path string `json:"path"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	path, err := c.Space.Space.CreateFolder(h.host.Author(c), req.Path)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusCreated, struct {
		Path string `json:"path"`
	}{path})
}

// putTag sets or removes the colour of a tag.
func (h *Handlers) PutTag(c *Call) {
	tag := c.R.PathValue("tag")
	// Absent and null both take the colour away; anything else must be text.
	var req struct {
		Color json.RawMessage `json:"color"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	color := ""
	if raw := strings.TrimSpace(string(req.Color)); raw != "" && raw != "null" {
		if err := json.Unmarshal(req.Color, &color); err != nil || color == "" {
			WriteError(c.W, http.StatusBadRequest, "invalid", "Color must be the name of a colour, a colour written #rrggbb, or null.")
			return
		}
		// Answered and stored in one form: lower case.
		if norm, ok := space.NormalTagColor(color); ok {
			color = norm
		}
	}
	if err := c.Space.Space.SetTagColor(h.host.Author(c), tag, color); err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Tag   string `json:"tag"`
		Color string `json:"color,omitempty"`
	}{tag, color})
}

func (h *Handlers) Reindex(c *Call) {
	st, err := c.Space.Space.Reindex()
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Pages int   `json:"pages"`
		Ms    int64 `json:"ms"`
	}{st.Pages, st.Elapsed.Milliseconds()})
}
