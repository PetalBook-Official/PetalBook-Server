package api

import (
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/index"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A person's exports of spaces, made in the background (Core's docs/api.md, "Large
// exports as jobs"): the person who asked is the only one who lists, downloads or
// deletes one. They are jobs of kind export with the capacity store.MemberCapacity,
// which the administration's list and downloads leave out.

const maxMyExports = 50

// The states of a person's export as the API names them: the job's, with expired
// for a ready one whose days are over and that the sweeper has not removed yet.
const exportExpired = "expired"

type myExportSpace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Open bool   `json:"open"`
}

type myExportResp struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// Kind is "space" (an export of a space) or "account" (the person's account data: it has no space).
	Kind     string        `json:"kind"`
	Space    myExportSpace `json:"space"`
	Folder   string        `json:"folder"`
	Format   string        `json:"format"`
	Bytes    int64         `json:"bytes"`
	Created  string        `json:"created"`
	Finished string        `json:"finished,omitempty"`
	Expires  string        `json:"expires"`
	Error    string        `json:"error"`
	// ErrorCode and Lacks say Error and Warnings for a program (docs/api.md, "Why
	// an export failed or lacks something").
	ErrorCode string        `json:"errorCode"`
	Warnings  []string      `json:"warnings"`
	Lacks     []export.Lack `json:"lacks"`
	Missing   int           `json:"missing"`
}

type myExportLimits struct {
	Active    int   `json:"active"`
	Kept      int   `json:"kept"`
	Bytes     int64 `json:"bytes"`
	UsedBytes int64 `json:"usedBytes"`
	// UsedKept counts the ready exports that are not past their days, not the administration's console
	// archives: what the cap of kept exports counts. The limits are the organisation's of the session;
	// the export of a space is held by those of the organisation the space is in.
	UsedKept int `json:"usedKept"`
	// AccountNextAllowed is when the person may ask for their account data again, since one was made within
	// 24 hours (RFC 3339); "" when they may now (as far as the day goes).
	AccountNextAllowed string `json:"accountNextAllowed"`
}

// expiresOf is when the export's days are over: "" while it waits or runs (its days
// start when it ends).
func expiresOf(j *store.Job) string {
	if j.Expires.IsZero() {
		return ""
	}
	return rfc3339(j.Expires)
}

func myExportOf(j *store.Job, open map[string]bool, now time.Time) myExportResp {
	params := store.ExportParamsOf(j)
	out := myExportResp{ID: j.ID, State: exportStateOf(j), Kind: "space", Folder: params.Folder, Format: params.Format, Created: rfc3339(j.Created), Expires: expiresOf(j), ErrorCode: spaces.ExportErrorCode(j), Warnings: []string{}, Lacks: []export.Lack{}}
	if j.Subject == store.ExportSubjectAccount {
		out.Kind, out.Format = "account", "account"
	} else if len(params.Spaces) > 0 {
		src := params.Spaces[0]
		out.Space = myExportSpace{ID: src.SpaceID, Name: src.Name, Open: open[src.SpaceID]}
	}
	switch out.State {
	case exportReady:
		out.Bytes = j.BytesDone
		if !j.Expires.IsZero() && j.Expires.Before(now) {
			out.State = exportExpired
		}
		out.Warnings, out.Lacks, out.Missing = exportLacks(j)
	case exportFailed:
		out.Error = j.Error
		if out.Error == "" {
			out.Error = "The server stopped before the export was made."
		}
	}
	if store.JobEnded(j.State) && !j.Updated.IsZero() {
		out.Finished = rfc3339(j.Updated)
	}
	return out
}

// readableSpaces says which of these spaces the person can read now. Each is asked for by itself: one that is
// open to their organisation need not be in their list.
func (s *server) readableSpaces(c *call, ids ...string) (map[string]spaces.Info, error) {
	out := make(map[string]spaces.Info, len(ids))
	for _, id := range ids {
		in, ok, err := s.spaces.ReadableSpace(c.r.Context(), c.user().ID, id)
		if err != nil {
			return nil, err
		}
		if ok {
			out[id] = in
		}
	}
	return out, nil
}

// postSpaceExport is POST /api/spaces/{space}/exports.
func (s *server) postSpaceExport(c *call) {
	var req struct {
		Folder string `json:"folder"`
		Format string `json:"format"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Format != "md" && req.Format != "site" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the format: md or site.")
		return
	}
	in := c.sp.Info
	// An administrator's view of a space they are not in is a read, not a way to take a copy.
	ok, managersOnly, err := s.exportsOpen(c.r.Context(), in.TenantID, managesExports(in))
	if err == nil && (in.Viewing || !ok) {
		err = &exportForbiddenError{managersOnly: managersOnly && !in.Viewing}
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	folder := strings.Trim(req.Folder, "/")
	// The folder must be there and hold pages; the index says so without reading a page.
	probe := folder
	if folder != "" {
		canon, found, err := c.sp.Space.CanonicalFolder(folder)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if !found {
			writeError(c.w, http.StatusNotFound, "not_found", "No such folder.")
			return
		}
		folder, probe = canon, canon
	}
	res, err := c.sp.Space.List(index.Query{Folder: &probe, Recursive: true, Limit: 1})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if len(res.Items) == 0 {
		writeError(c.w, http.StatusNotFound, "not_found", "There are no pages to export there.")
		return
	}
	j, err := s.spaces.StartExport(c.r.Context(), spaces.ExportRequest{TenantID: in.TenantID, By: c.user().ID, ByName: c.user().Username, Capacity: store.MemberCapacity,
		Sources: []store.ExportSource{{Space: in.ID, SpaceID: in.ID, Name: in.Name}}, Format: req.Format, Folder: folder})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	scope := "space"
	if folder != "" {
		scope = "folder"
	}
	s.auditRow(c, "export_created", in.TenantID, map[string]any{"scope": scope, "folder": folder, "format": req.Format, "space": in.ID, "export": j.ID, "streamed": false})
	writeJSON(c.w, http.StatusAccepted, struct {
		Job myExportResp `json:"job"`
	}{myExportOf(j, map[string]bool{in.ID: true}, s.now())})
}

// listMyExports is GET /api/exports.
func (s *server) listMyExports(c *call) {
	q := s.opt.Store.Q()
	rows, err := store.ListMemberExports(c.r.Context(), q, c.user().ID, maxMyExports)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var ids []string
	for _, j := range rows {
		if p := store.ExportParamsOf(j); len(p.Spaces) == 1 && !slices.Contains(ids, p.Spaces[0].SpaceID) {
			ids = append(ids, p.Spaces[0].SpaceID)
		}
	}
	readable, err := s.readableSpaces(c, ids...)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	open := make(map[string]bool, len(readable))
	for id := range readable {
		open[id] = true
	}
	now := s.now()
	items := make([]myExportResp, 0, len(rows))
	for _, j := range rows {
		if c.p.Restricted && !restrictedSees(j) {
			continue
		}
		items = append(items, myExportOf(j, open, now))
	}
	use, err := store.MemberExportUseOf(c.r.Context(), q, c.user().ID, now)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next, err := s.spaces.AccountExportNextAllowed(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	nextAllowed := ""
	if !next.IsZero() {
		nextAllowed = rfc3339(next)
	}
	caps := s.spaces.ExportCapsOf(c.r.Context(), c.tenant())
	writeJSON(c.w, http.StatusOK, struct {
		Items  []myExportResp `json:"items"`
		Limits myExportLimits `json:"limits"`
	}{items, myExportLimits{Active: caps.ActivePerPerson, Kept: caps.KeptPerPerson, Bytes: caps.BytesPerPerson, UsedBytes: use.Bytes, UsedKept: use.Kept, AccountNextAllowed: nextAllowed}})
}

// myExportFound is the person's own export of the {id}; anybody else's is 404.
func (s *server) myExportFound(c *call) (*store.Job, bool) {
	j, err := store.GetMemberExport(c.r.Context(), s.opt.Store.Q(), c.user().ID, c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such export.")
		return nil, false
	}
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	if c.p.Restricted && !restrictedSees(j) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such export.")
		return nil, false
	}
	return j, true
}

// getMyExport is GET /api/exports/{id}.
func (s *server) getMyExport(c *call) {
	j, ok := s.myExportFound(c)
	if !ok {
		return
	}
	var ids []string
	for _, x := range store.ExportParamsOf(j).Spaces {
		ids = append(ids, x.SpaceID)
	}
	readable, err := s.readableSpaces(c, ids...)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	open := map[string]bool{}
	for id := range readable {
		open[id] = true
	}
	writeJSON(c.w, http.StatusOK, myExportOf(j, open, s.now()))
}

// downloadMyExport is GET /api/exports/{id}/download.
func (s *server) downloadMyExport(c *call) {
	j, ok := s.myExportFound(c)
	if !ok {
		return
	}
	switch {
	case !store.JobEnded(j.State):
		writeError(c.w, http.StatusConflict, "busy", "The export is not ready.")
		return
	case j.State != store.JobDone:
		writeError(c.w, http.StatusNotFound, "not_found", "No such export.")
		return
	case !j.Expires.IsZero() && j.Expires.Before(s.now()):
		writeError(c.w, http.StatusNotFound, "not_found", "This export has expired.")
		return
	}
	if j.Subject == store.ExportSubjectAccount {
		s.serveAccountExport(c, j)
		return
	}
	params := store.ExportParamsOf(j)
	if len(params.Spaces) != 1 {
		writeError(c.w, http.StatusNotFound, "not_found", "No such export.")
		return
	}
	// The rights are asked again: what the person could read when they asked is not what
	// they can read now.
	readable, err := s.readableSpaces(c, params.Spaces[0].SpaceID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	in, found := readable[params.Spaces[0].SpaceID]
	if !found {
		writeError(c.w, http.StatusForbidden, "forbidden", "You can no longer read the space this export is of.")
		return
	}
	// The organisation of the space is entered as it is for the space's own routes: its sign-in
	// rule and its terms are asked now, not only when the export was asked for.
	if !s.enter(c, in.TenantID) {
		return
	}
	if ok, managersOnly, err := s.exportsOpen(c.r.Context(), in.TenantID, managesExports(in)); err != nil || !ok {
		if err == nil {
			err = &exportForbiddenError{managersOnly: managersOnly}
		}
		s.fail(c.w, err)
		return
	}
	file := s.spaces.ExportPath(j)
	if file == "" {
		writeError(c.w, http.StatusNotFound, "not_found", "The file of the export is gone.")
		return
	}
	f, err := os.Open(file)
	if err != nil {
		writeError(c.w, http.StatusNotFound, "not_found", "The file of the export is gone.")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if rg := c.r.Header.Get("Range"); rg == "" || strings.HasPrefix(rg, "bytes=0-") {
		s.auditRow(c, "export_downloaded", in.TenantID, map[string]any{"export": j.ID, "space": in.ID, "bytes": st.Size()})
	}
	name := exportFileName(params, in.Name)
	h := c.w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+asciiName(name)+`"; filename*=UTF-8''`+filenameStar(name))
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(newGuardedResponse(c.w), c.r, "", st.ModTime(), f)
}

// deleteMyExport is DELETE /api/exports/{id}: the file and the row go; one that is
// queued or running is cancelled first.
func (s *server) deleteMyExport(c *call) {
	ctx := c.r.Context()
	j, ok := s.myExportFound(c)
	if !ok {
		return
	}
	if !store.JobEnded(j.State) {
		if err := s.spaces.CancelExport(ctx, j.ID); err != nil && !errors.Is(err, jobs.ErrEnded) && !errors.Is(err, store.ErrNotFound) {
			s.fail(c.w, err)
			return
		}
		// A running job ends once its handler sees the cancel: look again for a moment, then
		// leave the row to the sweeper (it is not listed once cancelled).
		for i := 0; i < 20 && !store.JobEnded(j.State); i++ {
			time.Sleep(50 * time.Millisecond)
			cur, err := store.GetMemberExport(ctx, s.opt.Store.Q(), c.user().ID, j.ID)
			if err != nil {
				break
			}
			j = cur
		}
		if !store.JobEnded(j.State) {
			_ = store.ExpireJobNow(ctx, s.opt.Store.Q(), j.ID, s.now())
			detail := map[string]any{"export": j.ID, "scope": "account"}
			if j.Subject != store.ExportSubjectAccount {
				detail = map[string]any{"export": j.ID, "space": store.ExportParamsOf(j).Spaces[0].SpaceID}
			}
			s.auditRow(c, "export_deleted", j.TenantID, detail)
			c.w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	s.spaces.NoteAccountExportMade(ctx, j) // before the row goes: the day stays counted
	s.spaces.DeleteExportFile(j)
	if err := store.DeleteJob(ctx, s.opt.Store.Q(), j.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(c.w, err)
		return
	}
	space := ""
	if sp := store.ExportParamsOf(j).Spaces; len(sp) > 0 {
		space = sp[0].SpaceID
	}
	if j.Subject == store.ExportSubjectAccount {
		s.auditRow(c, "export_deleted", j.TenantID, map[string]any{"export": j.ID, "scope": "account"})
		c.w.WriteHeader(http.StatusNoContent)
		return
	}
	s.auditRow(c, "export_deleted", j.TenantID, map[string]any{"export": j.ID, "space": space})
	c.w.WriteHeader(http.StatusNoContent)
}

// postAccountExport is POST /api/account/export: the person's account data, made in the background.
func (s *server) postAccountExport(c *call) {
	u := c.user()
	gates, err := s.accountGates(c, u.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	j, err := s.spaces.StartAccountExport(c.r.Context(), u.ID, u.Username, gates)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auditRow(c, "export_created", j.TenantID, map[string]any{"scope": "account", "format": "account", "export": j.ID, "streamed": false})
	writeJSON(c.w, http.StatusAccepted, struct {
		Job myExportResp `json:"job"`
	}{myExportOf(j, nil, s.now())})
}

// serveAccountExport is the download of the person's account data: the file, to its person alone.
func (s *server) serveAccountExport(c *call, j *store.Job) {
	file := s.spaces.ExportPath(j)
	if file == "" {
		writeError(c.w, http.StatusNotFound, "not_found", "The file of the export is gone.")
		return
	}
	f, err := os.Open(file)
	if err != nil {
		writeError(c.w, http.StatusNotFound, "not_found", "The file of the export is gone.")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if rg := c.r.Header.Get("Range"); rg == "" || strings.HasPrefix(rg, "bytes=0-") {
		s.auditRow(c, "export_downloaded", j.TenantID, map[string]any{"export": j.ID, "scope": "account", "bytes": st.Size()})
	}
	h := c.w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="petalbook-account-data.zip"; filename*=UTF-8''petalbook-account-data.zip`)
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(newGuardedResponse(c.w), c.r, "", st.ModTime(), f)
}

// exportFileName is the name the zip is saved as: the space's name (or the folder's),
// and "-site" for a site.
func exportFileName(p store.ExportParams, spaceName string) string {
	base := spaceName
	if p.Folder != "" {
		base = p.Folder[strings.LastIndex(p.Folder, "/")+1:]
	}
	base = export.SafeSegment(base)
	if base == "" {
		base = "export"
	}
	if p.Format == "site" {
		base += "-site"
	}
	return base + ".zip"
}

// accountGates says, for each organisation the person is a member of, whether the session that asks may enter
// it now ("" for yes, else why not): the zip names an organisation that the session may not enter by its slug
// alone, as the lists of spaces and the notifications leave it out.
func (s *server) accountGates(c *call, userID string) (map[string]string, error) {
	ms, err := store.ListMemberships(c.r.Context(), s.opt.Store.Q(), userID)
	if err != nil {
		return nil, err
	}
	gates := map[string]string{}
	for _, mb := range ms {
		if mb.TenantID == store.DefaultTenantID {
			continue
		}
		switch g := s.gateOf(c, mb.TenantID); {
		case g.Code == auth.GateDisabled:
			gates[mb.TenantID] = spaces.AccountOrgDisabled
		case s.closed(c, mb.TenantID):
			gates[mb.TenantID] = spaces.AccountOrgSignIn
		default:
			gates[mb.TenantID] = ""
		}
	}
	return gates, nil
}
