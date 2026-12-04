package localapi

import (
	"context"
	"net/http"
	"time"

	"petalbook.app/server/internal/drafts"
	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

// The routes of a page that go through the drafts: a page read with the
// caller's draft, a save, a header change and a deletion of a page (which the
// drafts keep out of each other's way), the draft endpoints, and the
// deletions of several pages and of a folder, whose drafts go with them.

// ToDraftResp is a draft as the API shows it.
func ToDraftResp(d *drafts.Draft) *DraftResp {
	return &DraftResp{Version: d.Version, BaseRev: d.BaseRev, Meta: d.Meta, Body: d.Body, Updated: RFC3339(d.Updated), Stale: d.Stale}
}

// ToCommittedResp is a draft the server applied, as the API shows it.
func ToCommittedResp(c *drafts.Committed) *CommittedResp {
	if c == nil {
		return nil
	}
	r := &CommittedResp{Version: c.Version, Rev: c.Rev, TextRev: c.TextRev}
	if r.TextRev == "" {
		r.TextRev = c.Rev
	}
	return r
}

// pageWithDraft is a page plus the caller's draft of it, if there is one.
type pageWithDraft struct {
	PageResp
	// Pinned says the page is pinned in the folder it is in; left out otherwise.
	Pinned bool       `json:"pinned,omitempty"`
	Draft  *DraftResp `json:"draft,omitempty"`
	// Committed is there when the caller has no draft because the server
	// applied it and the file is still as that left it.
	Committed *CommittedResp `json:"committed,omitempty"`
}

// GetPage is GET …/pages/{id}: the page, with the caller's draft of it.
func (h *Handlers) GetPage(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	// An administrator's view of the page is noted whether or not it is
	// there; the read itself only once it is found.
	h.host.Opened(c, Read{Kind: ViewPage, Subject: id})
	p, err := c.Space.Space.Get(id)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	h.host.Opened(c, Read{Kind: ReadPage, Subject: id})
	out := pageWithDraft{PageResp: ToPage(p), Pinned: c.Space.Space.IsPinned(p.Folder, id)}
	if c.ViewAs {
		// A view as a person never reads the person's draft.
		WriteJSON(c.W, http.StatusOK, out)
		return
	}
	d, err := h.drafts.Get(c.R.Context(), c.Space.Space, c.Space.ID, id, c.UserID, p.Rev)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	if d != nil {
		out.Draft = ToDraftResp(d)
	} else {
		out.Committed = ToCommittedResp(h.drafts.Committed(c.Space.ID, id, c.UserID, p.Rev))
	}
	WriteJSON(c.W, http.StatusOK, out)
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
func (h *Handlers) readSave(c *Call) (saveRequest, bool) {
	var req saveRequest
	if !h.readJSON(c.W, c.R, &req, false) {
		return req, false
	}
	// A save replaces the whole page, so a request that leaves out the header
	// or the body would silently empty it. Refuse instead of guessing.
	if req.Meta == nil || req.Body == nil {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A save needs both meta and body; send the page's current values for the part that did not change.")
		return req, false
	}
	// A save without the rev it started from is a malformed request, not a
	// conflict: there is no other version to show the person.
	if req.BaseRev == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A save needs baseRev, the rev of the page it started from.")
		return req, false
	}
	return req, true
}

// SavePage is PUT …/pages/{id}.
func (h *Handlers) SavePage(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	req, ok := h.readSave(c)
	if !ok {
		return
	}
	// The file will hold what the person sent; the draft they had of it is spent.
	p, err := h.drafts.SaveFile(c.R.Context(), c.Space.Space, c.Space.ID, c.UserID, id, req.BaseRev, *req.Meta, *req.Body)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToSaved(p))
}

// PatchProps is PATCH …/pages/{id}/props: it changes properties of a page's
// header and nothing else.
func (h *Handlers) PatchProps(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	var req struct {
		BaseRev string    `json:"baseRev"`
		Set     page.Meta `json:"set"`
		Unset   []string  `json:"unset"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	if req.BaseRev == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A change needs baseRev, the rev of the page it started from.")
		return
	}
	if len(req.Set) == 0 && len(req.Unset) == 0 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A change needs set or unset.")
		return
	}
	p, err := h.drafts.PatchProps(c.R.Context(), c.Space.Space, c.Space.ID, c.UserID, id, req.BaseRev, req.Set, req.Unset)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToPage(p))
}

// DeletePage is DELETE …/pages/{id}.
func (h *Handlers) DeletePage(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	if err := h.drafts.DeletePageFile(c.R.Context(), c.Space.Space, c.Space.ID, c.UserID, id); err != nil {
		h.fail(c.W, err)
		return
	}
	c.W.WriteHeader(http.StatusNoContent)
}

// BatchPages is POST …/pages/batch: it moves or deletes several pages as one
// change.
func (h *Handlers) BatchPages(c *Call) {
	var req struct {
		Op  string   `json:"op"`
		IDs []string `json:"ids"`
		// A pointer: a move must say where to, and "" (the root) is a place.
		Folder *string `json:"folder"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	var err error
	switch req.Op {
	case "move":
		if req.Folder == nil {
			WriteError(c.W, http.StatusBadRequest, "invalid", "A move needs the folder to move to (\"\" is the top level).")
			return
		}
		err = c.Space.Space.BatchMove(h.host.Author(c), req.IDs, *req.Folder)
	case "delete":
		var gone []string
		gone, err = c.Space.Space.BatchDelete(h.host.Author(c), req.IDs)
		// Also when it failed part way: what is deleted is deleted.
		h.dropDrafts(c, gone)
	default:
		WriteError(c.W, http.StatusBadRequest, "invalid", "Op must be move or delete.")
		return
	}
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Pages int `json:"pages"`
	}{len(req.IDs)})
}

// dropDrafts removes every user's drafts of pages that were just deleted. The
// pages are gone: a failure here is logged, not reported as theirs.
func (h *Handlers) dropDrafts(c *Call, ids []string) {
	if len(ids) == 0 {
		return
	}
	// Not the request's own context: the pages are deleted whether or not the
	// client is still there, and their drafts must not be left behind. Each
	// page has its own time, so one slow answer does not cost the rest theirs.
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.R.Context()), 5*time.Second)
		err := h.drafts.DeletePage(ctx, c.Space.ID, id)
		cancel()
		if err != nil {
			h.log.Warn("could not discard the drafts of a deleted page", "space", c.Space.ID, "page", id, "error", err)
		}
	}
}

// DeleteFolder is DELETE …/folders: an empty folder, or with recursive=true
// one and everything in it.
func (h *Handlers) DeleteFolder(c *Call) {
	v := c.R.URL.Query()
	recursive := false
	switch v.Get("recursive") {
	case "", "false":
	case "true":
		recursive = true
	default:
		WriteError(c.W, http.StatusBadRequest, "invalid", "Recursive must be true or false.")
		return
	}
	ids, err := c.Space.Space.DeleteFolder(h.host.Author(c), v.Get("path"), recursive)
	// Also when it failed part way: what is deleted is deleted.
	h.dropDrafts(c, ids)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	c.W.WriteHeader(http.StatusNoContent)
}

// PutDraft is PUT …/pages/{id}/draft: it stores the caller's draft of a page.
func (h *Handlers) PutDraft(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	req, ok := h.readSave(c)
	if !ok {
		return
	}
	if err := c.Space.Space.CheckSaveSize(h.host.Author(c), id, *req.Meta, *req.Body); err != nil {
		h.fail(c.W, err)
		return
	}
	st, err := h.drafts.Put(c.R.Context(), c.Space.Space, c.Space.ID, c.UserID, id, req.Prev, req.BaseRev, *req.Meta, *req.Body)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Version string `json:"version"`
		BaseRev string `json:"baseRev"`
		Updated string `json:"updated"`
		Stale   bool   `json:"stale"`
	}{st.Version, st.BaseRev, RFC3339(st.Updated), st.Stale})
}

// DeleteDraft is DELETE …/pages/{id}/draft: it discards the caller's draft.
func (h *Handlers) DeleteDraft(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	q := c.R.URL.Query()
	if err := h.drafts.Delete(c.R.Context(), c.Space.Space, c.Space.ID, id, c.UserID, q.Get("version"), q.Get("rev")); err != nil {
		h.fail(c.W, err)
		return
	}
	c.W.WriteHeader(http.StatusNoContent)
}

// CommitDraft is POST …/pages/{id}/commit: the caller's draft becomes the file.
func (h *Handlers) CommitDraft(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	var req struct {
		Version string `json:"version"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	if req.Version == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A commit needs version, the version of the draft to commit.")
		return
	}
	p, err := h.drafts.Commit(c.R.Context(), c.Space.Space, c.Space.ID, c.UserID, id, req.Version)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToSaved(p))
}

// FixCheck is POST …/checks/fix: one of the two fixes of the check page, made
// as a save is.
func (h *Handlers) FixCheck(c *Call) {
	var req struct {
		Kind    string `json:"kind"`
		Path    string `json:"path"`
		BaseRev string `json:"baseRev"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	if req.Kind != index.KindNoID && req.Kind != index.KindNotInType {
		WriteJSON(c.W, http.StatusBadRequest, ErrorBody{Error: "not_fixable", Message: "Only problems of the kinds no_id and not_in_type can be fixed here."})
		return
	}
	if req.Path == "" || req.BaseRev == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A fix needs path and baseRev, the rev of the page's file as it was listed.")
		return
	}
	var p *space.Page
	var err error
	switch req.Kind {
	case index.KindNoID:
		p, err = c.Space.Space.FixNoID(h.host.Author(c), req.Path, req.BaseRev)
	default:
		id, ok := c.Space.Space.PageIDByPath(req.Path)
		if !ok {
			err = space.ErrNotFound
			break
		}
		p, err = h.drafts.FixNotInType(c.R.Context(), c.Space.Space, c.Space.ID, c.UserID, id, req.BaseRev)
	}
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, ToPage(p))
}
