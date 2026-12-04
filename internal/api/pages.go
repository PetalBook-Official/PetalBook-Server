package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"petalbook.app/server/internal/drafts"
	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

func toDraftResp(d *drafts.Draft) *draftResp {
	return &draftResp{Version: d.Version, BaseRev: d.BaseRev, Meta: d.Meta, Body: d.Body, Updated: rfc3339(d.Updated), Stale: d.Stale}
}

// pageWithDraft is a page plus the caller's draft of it, if there is one.
type pageWithDraft struct {
	pageResp
	// Pinned says the page is pinned in the folder it is in; left out otherwise.
	Pinned bool       `json:"pinned,omitempty"`
	Draft  *draftResp `json:"draft,omitempty"`
	// Committed is there when the caller has no draft because the server
	// applied it and the file is still as that left it.
	Committed *committedResp `json:"committed,omitempty"`
}

func (s *server) getPage(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	s.viewedPage(c, id)
	p, err := c.sp.Space.Get(id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.activity(c, "page_read", "page", id)
	out := pageWithDraft{pageResp: toPage(p), Pinned: c.sp.Space.IsPinned(p.Folder, id)}
	if c.viewAs != nil {
		// A view as a person never reads the person's draft.
		writeJSON(c.w, http.StatusOK, out)
		return
	}
	d, err := s.drafts.Get(c.r.Context(), c.sp.Space, c.sp.Info.ID, id, c.user().ID, p.Rev)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if d != nil {
		out.Draft = toDraftResp(d)
	} else {
		out.Committed = toCommittedResp(s.drafts.Committed(c.sp.Info.ID, id, c.user().ID, p.Rev))
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) createPage(c *call) {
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
	if !s.readJSON(c.w, c.r, &req, true) {
		return
	}
	in := space.CreateInput{Folder: req.Folder, Meta: req.Meta, Body: req.Body}
	tz := 0
	if req.TZ != nil {
		if *req.TZ < -840 || *req.TZ > 840 {
			writeError(c.w, http.StatusBadRequest, "invalid", "Tz is minutes east of UTC, from -840 to 840.")
			return
		}
		tz = *req.TZ
	}
	// A page made in the inbox is a quick note.
	if err := c.sp.Space.ApplyTemplate(&in, req.Template, req.Folder != "" && page.NameKey(strings.Trim(req.Folder, "/")) == page.NameKey(c.sp.Info.Inbox), tz); err != nil {
		s.fail(c.w, err)
		return
	}
	p, err := c.sp.Space.Create(s.author(c), in)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Location", "/api/spaces/"+url.PathEscape(c.sp.Info.ID)+"/pages/"+url.PathEscape(p.ID))
	writeJSON(c.w, http.StatusCreated, toPage(p))
}

// saveRequest is the body of a save and of a draft.
type saveRequest struct {
	Prev    string     `json:"prev"` // PUT draft only
	BaseRev string     `json:"baseRev"`
	Meta    *page.Meta `json:"meta"`
	Body    *string    `json:"body"`
}

// readSave reads and checks the body of PUT page and PUT draft, which are
// the same shape with the same rules.
func (s *server) readSave(c *call) (saveRequest, bool) {
	var req saveRequest
	if !s.readJSON(c.w, c.r, &req, false) {
		return req, false
	}
	// A save replaces the whole page, so a request that leaves out the header
	// or the body would silently empty it. Refuse instead of guessing.
	if req.Meta == nil || req.Body == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "A save needs both meta and body; send the page's current values for the part that did not change.")
		return req, false
	}
	// A save without the rev it started from is a malformed request, not a
	// conflict: there is no other version to show the person.
	if req.BaseRev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A save needs baseRev, the rev of the page it started from.")
		return req, false
	}
	return req, true
}

func (s *server) savePage(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	req, ok := s.readSave(c)
	if !ok {
		return
	}
	// The file will hold what the person sent; the draft they had of it is spent.
	p, err := s.drafts.SaveFile(c.r.Context(), c.sp.Space, c.sp.Info.ID, c.user().ID, id, req.BaseRev, *req.Meta, *req.Body)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toSaved(p))
}

// patchProps changes properties of a page's header and nothing else.
func (s *server) patchProps(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	var req struct {
		BaseRev string    `json:"baseRev"`
		Set     page.Meta `json:"set"`
		Unset   []string  `json:"unset"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.BaseRev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A change needs baseRev, the rev of the page it started from.")
		return
	}
	if len(req.Set) == 0 && len(req.Unset) == 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "A change needs set or unset.")
		return
	}
	p, err := s.drafts.PatchProps(c.r.Context(), c.sp.Space, c.sp.Info.ID, c.user().ID, id, req.BaseRev, req.Set, req.Unset)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPage(p))
}

func (s *server) movePage(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	var req struct {
		Folder string `json:"folder"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	p, err := c.sp.Space.Move(s.author(c), id, req.Folder)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPage(p))
}

func (s *server) deletePage(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	if err := s.drafts.DeletePageFile(c.r.Context(), c.sp.Space, c.sp.Info.ID, c.user().ID, id); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) createFolder(c *call) {
	var req struct {
		Path string `json:"path"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	path, err := c.sp.Space.CreateFolder(s.author(c), req.Path)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusCreated, struct {
		Path string `json:"path"`
	}{path})
}

// putTag sets or removes the colour of a tag.
func (s *server) putTag(c *call) {
	tag := c.r.PathValue("tag")
	// Absent and null both take the colour away; anything else must be text.
	var req struct {
		Color json.RawMessage `json:"color"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	color := ""
	if raw := strings.TrimSpace(string(req.Color)); raw != "" && raw != "null" {
		if err := json.Unmarshal(req.Color, &color); err != nil || color == "" {
			writeError(c.w, http.StatusBadRequest, "invalid", "Color must be the name of a colour, a colour written #rrggbb, or null.")
			return
		}
		// Answered and stored in one form: lower case.
		if norm, ok := space.NormalTagColor(color); ok {
			color = norm
		}
	}
	if err := c.sp.Space.SetTagColor(s.author(c), tag, color); err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Tag   string `json:"tag"`
		Color string `json:"color,omitempty"`
	}{tag, color})
}

// batchPages moves or deletes several pages as one change.
func (s *server) batchPages(c *call) {
	var req struct {
		Op  string   `json:"op"`
		IDs []string `json:"ids"`
		// A pointer: a move must say where to, and "" (the root) is a place.
		Folder *string `json:"folder"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	var err error
	switch req.Op {
	case "move":
		if req.Folder == nil {
			writeError(c.w, http.StatusBadRequest, "invalid", "A move needs the folder to move to (\"\" is the top level).")
			return
		}
		err = c.sp.Space.BatchMove(s.author(c), req.IDs, *req.Folder)
	case "delete":
		var gone []string
		gone, err = c.sp.Space.BatchDelete(s.author(c), req.IDs)
		// Also when it failed part way: what is deleted is deleted.
		s.dropDrafts(c, gone)
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "Op must be move or delete.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Pages int `json:"pages"`
	}{len(req.IDs)})
}

// dropDrafts removes every user's drafts of pages that were just deleted. The
// pages are gone: a failure here is logged, not reported as theirs.
func (s *server) dropDrafts(c *call, ids []string) {
	if len(ids) == 0 {
		return
	}
	// Not the request's own context: the pages are deleted whether or not the
	// client is still there, and their drafts must not be left behind. Each
	// page has its own time, so one slow answer does not cost the rest theirs.
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.r.Context()), 5*time.Second)
		err := s.drafts.DeletePage(ctx, c.sp.Info.ID, id)
		cancel()
		if err != nil {
			s.log.Warn("could not discard the drafts of a deleted page", "space", c.sp.Info.ID, "page", id, "error", err)
		}
	}
}

func (s *server) moveFolder(c *call) {
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	// How the folder is spelled on disk: the favourites of it are under that.
	// The move is recorded first, so that the favourites follow it even when
	// what follows the move does not happen (see followFolder).
	// A move onto a folder that is there is refused by MoveFolder, and is not
	// recorded: a recorded move with a folder at both places is taken as made
	// (settleMoves).
	from, _, _ := c.sp.Space.CanonicalFolder(req.From)
	if ct, there, _ := c.sp.Space.CanonicalFolder(req.To); there && ct != from {
		from = ""
	}
	if from != "" && !s.recordFolderMove(c, from, req.To) {
		return
	}
	p, err := c.sp.Space.MoveFolder(s.author(c), req.From, req.To)
	if err != nil {
		// With the folder where it was, nothing moved; else the record is
		// settled later (the move may be finished at recovery).
		if from != "" {
			if _, still, _ := c.sp.Space.CanonicalFolder(from); still {
				s.followFolder(c, from, req.To, "")
			}
		}
		s.fail(c.w, err)
		return
	}
	if from != "" {
		s.followFolder(c, from, req.To, p)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Path string `json:"path"`
	}{p})
}

func (s *server) deleteFolder(c *call) {
	v := c.r.URL.Query()
	recursive := false
	switch v.Get("recursive") {
	case "", "false":
	case "true":
		recursive = true
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "Recursive must be true or false.")
		return
	}
	ids, err := c.sp.Space.DeleteFolder(s.author(c), v.Get("path"), recursive)
	// Also when it failed part way: what is deleted is deleted.
	s.dropDrafts(c, ids)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) reindex(c *call) {
	st, err := c.sp.Space.Reindex()
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Pages int   `json:"pages"`
		Ms    int64 `json:"ms"`
	}{st.Pages, st.Elapsed.Milliseconds()})
}

// --- drafts ------------------------------------------------------------------

func (s *server) putDraft(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	req, ok := s.readSave(c)
	if !ok {
		return
	}
	if err := c.sp.Space.CheckSaveSize(s.author(c), id, *req.Meta, *req.Body); err != nil {
		s.fail(c.w, err)
		return
	}
	st, err := s.drafts.Put(c.r.Context(), c.sp.Space, c.sp.Info.ID, c.user().ID, id, req.Prev, req.BaseRev, *req.Meta, *req.Body)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Version string `json:"version"`
		BaseRev string `json:"baseRev"`
		Updated string `json:"updated"`
		Stale   bool   `json:"stale"`
	}{st.Version, st.BaseRev, rfc3339(st.Updated), st.Stale})
}

func (s *server) deleteDraft(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	if err := s.drafts.Delete(c.r.Context(), c.sp.Space, c.sp.Info.ID, id, c.user().ID, c.r.URL.Query().Get("version"), c.r.URL.Query().Get("rev")); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) commitDraft(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	var req struct {
		Version string `json:"version"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Version == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A commit needs version, the version of the draft to commit.")
		return
	}
	p, err := s.drafts.Commit(c.r.Context(), c.sp.Space, c.sp.Info.ID, c.user().ID, id, req.Version)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toSaved(p))
}
