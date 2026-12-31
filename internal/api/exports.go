package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"

	"petalbook.app/core/engine/export"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Exports (docs/api.md, "Exports"): a zip of what some spaces hold, made in the
// background by a job of kind "export" (internal/jobs), kept for exports.days,
// audited when it is made and when it is downloaded.

// exportSourceResp is one space an export holds: `space` for a live space and
// `item` for one that was in the recycle bin, `name` as it was, `spaceId` the
// space either way, and `open` whether it exists now and the caller may open it
// (so that the page links to it only then).
type exportSourceResp struct {
	Space   string `json:"space,omitempty"`
	Item    string `json:"item,omitempty"`
	Name    string `json:"name,omitempty"`
	SpaceID string `json:"spaceId"`
	Open    bool   `json:"open"`
}

type exportResp struct {
	ID      string             `json:"id"`
	Tenant  string             `json:"tenant"`
	MadeBy  recycleUserRef     `json:"madeBy"`
	Spaces  []exportSourceResp `json:"spaces"`
	History bool               `json:"history"`
	State   string             `json:"state"`
	Error   string             `json:"error,omitempty"`
	// As myExportResp's.
	ErrorCode string        `json:"errorCode"`
	Warnings  []string      `json:"warnings"`
	Lacks     []export.Lack `json:"lacks"`
	Missing   int           `json:"missing"`
	Bytes     int64         `json:"bytes"`
	Created   string        `json:"created"`
	Expires   string        `json:"expires"`
	// Total, Done and BytesDone are the job's progress: the spaces made into the
	// zip so far, and the bytes written. Progress is for site administrators only
	// (the site's capacity); anyone else is told the state and nothing more, so these
	// are 0 for them, as is Detail.
	Total     int64 `json:"total"`
	Done      int64 `json:"done"`
	BytesDone int64 `json:"bytesDone"`
	// Detail is, for a site administrator, how a queued or running export goes.
	Detail *exportDetail `json:"detail,omitempty"`
}

// exportDetail is what a site administrator is told of an export that is not yet made:
// when it started ("" while queued), when it last wrote progress, which attempt
// it is, and, while queued, why it waits; while running, whether it is held.
type exportDetail struct {
	Started string `json:"started"`
	// Progressed is when the export last wrote progress ("" while queued): what "no progress for N minutes" reads.
	Progressed string `json:"progressed"`
	Attempt    int    `json:"attempt"`
	// Paused is "disk" (the data disk is below its reserve: nothing is written) or "load"
	// (the machine is busier than its processors: the export rests longer), else "".
	Paused string `json:"paused"`
	// Waiting is set while queued: how many exports are ahead of it.
	Waiting *exportWaiting `json:"waiting,omitempty"`
}

type exportWaiting struct {
	Ahead  int    `json:"ahead"`
	Paused string `json:"paused"`
}

// exportView is what one answer needs to tell a site administrator how exports go, read
// once per request: the active jobs (a handful of rows, from jobs_active) when any row
// is queued, and the disk and load state from memory. It is nil for anyone else.
type exportView struct {
	active []*store.Job
	disk   bool
	load   bool
}

// exportViewOf is the view for the caller: nil unless they are a site administrator
// (they hold the export key across the site, also while they look at one tenant).
func (s *server) exportViewOf(c *call, rows []*store.Job) (*exportView, error) {
	if !c.siteAdminView() {
		return nil, nil
	}
	v := &exportView{disk: s.spaces.ExportsPaused()}
	var queued, running bool
	for _, j := range rows {
		queued = queued || j.State == store.JobQueued
		running = running || j.State == store.JobRunning
	}
	if running {
		v.load = lowprio.LoadHigh()
	}
	if queued {
		act, err := store.ActiveJobs(c.r.Context(), s.opt.Store.Q())
		if err != nil {
			return nil, err
		}
		v.active = act
	}
	return v, nil
}

// lane is the queue an export waits in: a person's own exports have a slot (jobs.ExportLow) and the
// administration's another (jobs.ExportLowAdmin), see spaces.exportKind.ClassOf.
func exportLane(j *store.Job) bool { return j.Capacity == store.MemberCapacity }

// ahead counts the exports of j's own lane that were asked before it and are still queued or running.
func (v *exportView) ahead(j *store.Job) int {
	n := 0
	for _, a := range v.active {
		if a.Kind == store.JobExport && exportLane(a) == exportLane(j) && a.ID != j.ID && (a.Created.Before(j.Created) || (a.Created.Equal(j.Created) && a.ID < j.ID)) {
			n++
		}
	}
	return n
}

func (v *exportView) detailOf(j *store.Job) *exportDetail {
	d := &exportDetail{Attempt: j.Attempt}
	if !j.Progressed.IsZero() {
		d.Progressed = rfc3339(j.Progressed)
	}
	if !j.Started.IsZero() {
		d.Started = rfc3339(j.Started)
	}
	switch j.State {
	case store.JobQueued:
		w := &exportWaiting{Ahead: v.ahead(j)}
		if v.disk {
			w.Paused = "disk"
		}
		d.Waiting = w
	case store.JobRunning:
		switch {
		case v.disk:
			d.Paused = "disk"
		case v.load:
			d.Paused = "load"
		}
	}
	return d
}

// The states an export shows: its job's, as they have been since before it was
// one (a job that is done is ready; one that ended any other way is failed).
const (
	exportQueued  = "queued"
	exportRunning = "running"
	exportReady   = "ready"
	exportFailed  = "failed"
)

func exportStateOf(j *store.Job) string {
	switch j.State {
	case store.JobQueued:
		return exportQueued
	case store.JobRunning:
		return exportRunning
	case store.JobDone:
		return exportReady
	}
	return exportFailed
}

// exportsOf is the answer's form of exports: one query for all the spaces they
// hold says which can be opened by the caller.
func (s *server) exportsOf(c *call, rows []*store.Job) ([]exportResp, error) {
	var ids []string
	for _, j := range rows {
		for _, src := range store.ExportParamsOf(j).Spaces {
			ids = append(ids, sourceSpace(src))
		}
	}
	open, err := store.OpenableSpaces(c.r.Context(), s.opt.Store.Q(), c.adminReach(), ids)
	if err != nil {
		return nil, err
	}
	view, err := s.exportViewOf(c, rows)
	if err != nil {
		return nil, err
	}
	out := make([]exportResp, len(rows))
	for i, j := range rows {
		out[i] = exportOf(j, open, view)
	}
	return out, nil
}

// sourceSpace is the space an export source holds.
func sourceSpace(src store.ExportSource) string {
	if src.SpaceID != "" {
		return src.SpaceID
	}
	return src.Space
}

func exportOf(j *store.Job, open map[string]bool, view *exportView) exportResp {
	params := store.ExportParamsOf(j)
	out := exportResp{ID: j.ID, Tenant: j.TenantID, MadeBy: recycleUserRef{j.MadeBy, j.MadeByName}, Spaces: make([]exportSourceResp, len(params.Spaces)), History: params.History,
		State: exportStateOf(j), Created: rfc3339(j.Created), Expires: expiresOf(j),
		ErrorCode: spaces.ExportErrorCode(j), Warnings: []string{}, Lacks: []export.Lack{}}
	for i, src := range params.Spaces {
		id := sourceSpace(src)
		out.Spaces[i] = exportSourceResp{Space: src.Space, Item: src.Item, Name: src.Name, SpaceID: id, Open: open[id]}
	}
	switch out.State {
	case exportQueued, exportRunning:
		if view != nil {
			out.Total, out.Done, out.BytesDone = j.Total, j.Done, j.BytesDone
			out.Detail = view.detailOf(j)
		}
	case exportFailed:
		out.Error = j.Error
		if out.Error == "" {
			out.Error = "The server stopped before the export was made."
		}
	case exportReady:
		out.Bytes = j.BytesDone
		// What a finished export could not include is listed, not hidden.
		out.Warnings, out.Lacks, out.Missing = exportLacks(j)
	}
	return out
}

// exportLacks is what a finished export could not include: a line each (of many,
// the first), the same for a program, and how many attachments.
func exportLacks(j *store.Job) (lines []string, lacks []export.Lack, missing int) {
	res := store.ExportResultOf(j)
	return append([]string{}, splitLines(res.Warnings)...), append([]export.Lack{}, res.Lacks...), res.Missing
}

func (s *server) adminCreateExport(c *call) {
	var req struct {
		Spaces  []string `json:"spaces"`
		Items   []string `json:"items"`
		User    *string  `json:"user"`
		History bool     `json:"history"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	// An export of a person's data may wait for a second administrator (viewrequests.go); the request
	// is found again by what was asked, before the person's spaces are added to it.
	person, personKey := "", ""
	if req.User != nil && *req.User != "" {
		person, personKey = *req.User, exportKey(c, *req.User, req.Spaces, req.Items, req.History)
	}
	if req.User != nil && *req.User != "" && !s.exportUserSources(c, &req.Spaces, &req.Items, *req.User) {
		return
	}
	if n := len(req.Spaces) + len(req.Items); n == 0 || n > maxConfirmIDs {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name from 1 to "+strconv.Itoa(maxConfirmIDs)+" spaces or recycle items to export.")
		return
	}
	if req.History && !c.siteWide(authz.TenantDataExport) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only an administrator of the whole server may export the history.")
		return
	}
	sc := c.adminReach()
	var sources []store.ExportSource
	tenants := map[string]bool{}
	personal := false
	for _, id := range req.Spaces {
		sp, ok := s.adminSpaceFor(c, id)
		if !ok {
			return
		}
		sources = append(sources, store.ExportSource{Space: sp.ID, SpaceID: sp.ID, Name: sp.Name})
		tenants[sp.TenantID] = true
		personal = personal || sp.Personal
	}
	items, err := store.GetRecycleItems(c.r.Context(), s.opt.Store.Q(), sc, req.Items)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	for _, id := range req.Items {
		it, ok := items[id]
		if !ok || it.Kind != store.RecycleSpace || (it.Personal && !c.can(authz.SiteSpacesPersonalContent)) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such item in the recycle bin.")
			return
		}
		sources = append(sources, store.ExportSource{Item: it.ID, SpaceID: it.SpaceID, Name: it.Name})
		tenants[it.TenantID] = true
		personal = personal || it.Personal
	}
	tenant := c.tenant()
	if len(tenants) == 1 {
		for t := range tenants {
			tenant = t
		}
	}
	var approved *store.AccessRequest
	if person != "" {
		var ok bool
		if approved, ok = s.gateExport(c, person, personKey, exportBodyOf(sources, req.History)); !ok {
			return
		}
	}
	e, err := s.spaces.StartExport(c.r.Context(), spaces.ExportRequest{TenantID: tenant, By: c.user().ID, ByName: c.user().Username, Capacity: c.scope.capacity, Sources: sources, History: req.History,
		SiteOnly: exportSiteOnly(c.siteWide(authz.TenantDataExport), req.History, personal, len(tenants))})
	if err != nil {
		if approved != nil {
			// The export did not start: the approval was not used.
			s.giveBackApproval(c, *approved)
		}
		s.fail(c.w, err)
		return
	}
	ids := make([]string, 0, len(sources))
	for _, src := range sources {
		if src.Space != "" {
			ids = append(ids, src.Space)
		} else {
			ids = append(ids, src.Item)
		}
	}
	names := make([]string, 0, len(sources))
	for _, src := range sources {
		names = append(names, src.Name)
	}
	detail := map[string]any{"export": e.ID, "spaces": ids, "names": names, "history": req.History}
	if approved != nil {
		detail["approvedBy"], detail["approval"] = s.userRef(c.r.Context(), approved.Approver), approved.ID
	}
	s.auditRow(c, "export_created", tenant, detail)
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{c.jobOf(e)})
}

// exportSiteOnly says whether an export is the site's: one made by who exports
// across the site (siteWide: a site administrator), and in any case one that
// holds a history bundle, a personal space or the spaces of more than one
// tenant. A tenant administrator never sees such an
// export, whatever tenant its row names (docs/api.md, "Exports": what a tenant
// administrator made is seen by that tenant's administrators and the site's).
func exportSiteOnly(siteWide, history, personal bool, tenants int) bool {
	return siteWide || history || personal || tenants > 1
}

// mayStillExportAsAdmin says whether the administrator who asked for an export may still
// have this space of it, with their rights of the moment (as adminCreateExport asked then):
// a queued export, and one a restart runs again, is not made for somebody who is switched
// off or no longer an administrator. The second factor is not asked again.
func (s *server) mayStillExportAsAdmin(ctx context.Context, j *store.Job, src spaces.AdminExportSource) (bool, error) {
	u, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), j.MadeBy)
	if errors.Is(err, store.ErrNotFound) || (err == nil && u.Disabled) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	access, err := s.subjectOf(ctx, *u)
	if err != nil {
		return false, err
	}
	site, personal := access.SiteWide(authz.TenantDataExport), access.SiteWide(authz.SiteSpacesPersonalContent)
	switch {
	case !access.Can(authz.TenantDataExport, src.Tenant),
		src.History && !site,
		src.Personal && !personal,
		// The site's export (exportSiteOnly) is seen by the site's administrators only.
		j.SiteOnly && !site && !personal:
		return false, nil
	}
	return true, nil
}

func (s *server) adminListExports(c *call) {
	q := c.r.URL.Query()
	limit := defaultAdminLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxAdminLimit {
			writeError(c.w, http.StatusBadRequest, "invalid", "Limit is a number from 1 to "+strconv.Itoa(maxAdminLimit)+".")
			return
		}
		limit = n
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	rows, next, err := store.ListJobs(c.r.Context(), s.opt.Store.Q(), sc, store.JobFilter{Kinds: []string{store.JobExport}, NotCapacity: store.MemberCapacity, After: q.Get("cursor"), Limit: limit})
	if errors.Is(err, store.ErrBadCursor) {
		writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items, err := s.exportsOf(c, rows)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []exportResp `json:"items"`
		Next  string       `json:"next"`
	}{items, next})
}

func (s *server) exportFound(c *call) (*store.Job, bool) {
	e, err := store.GetJob(c.r.Context(), s.opt.Store.Q(), c.reach(), c.r.PathValue("id"))
	if err == nil && (e.Kind != store.JobExport || e.Capacity == store.MemberCapacity) {
		// A person's own export of a space is theirs alone, whoever administers.
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such export.")
		return nil, false
	}
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	return e, true
}

func (s *server) adminDeleteExport(c *call) {
	e, ok := s.exportFound(c)
	if !ok {
		return
	}
	if !store.JobEnded(e.State) {
		writeError(c.w, http.StatusConflict, "busy", "The export is being made.")
		return
	}
	s.spaces.DeleteExportFile(e)
	if err := store.DeleteJob(c.r.Context(), s.opt.Store.Q(), e.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(c.w, err)
		return
	}
	s.auditRow(c, "export_deleted", e.TenantID, map[string]any{"export": e.ID})
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminDownloadExport(c *call) {
	e, ok := s.exportFound(c)
	if !ok {
		return
	}
	if e.State != store.JobDone || s.spaces.ExportPath(e) == "" {
		writeError(c.w, http.StatusConflict, "busy", "The export is not ready.")
		return
	}
	f, err := os.Open(s.spaces.ExportPath(e))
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
	s.auditRow(c, "export_downloaded", e.TenantID, map[string]any{"export": e.ID})
	h := c.w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="petalbook-export-`+e.ID+`.zip"`)
	h.Set("Cache-Control", "private, no-store")
	// The server's write timeout would cut a large export short.
	http.ServeContent(pubsite.Paced(c.w), c.r, "", st.ModTime(), f)
}

// exportUserSources adds what an export of a person holds: their personal space
// and the spaces nobody else is in (rules 1 and 2 of deleting them), or, for a
// person who is in the recycle bin, the items recycled with them. In an
// organisation's scope only that organisation's spaces are held, never another's
// (the person may be in more than one); a personal space is left out for a
// tenant administrator, who never sees one. It answers and reports false for a
// person who is not in the caller's scope (a member of the organisation, in any
// state).
func (s *server) exportUserSources(c *call, spaceIDs, itemIDs *[]string, user string) bool {
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	sc := c.adminReach()
	st, err := store.GetUserState(ctx, q, sc, user)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "user_not_found", "There is no such user.")
		return false
	}
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if st.Deleted {
		children, err := store.UserSpaceItems(ctx, q, st.Item)
		if err != nil {
			s.fail(c.w, err)
			return false
		}
		for _, ch := range children {
			if ch.State == store.RecycleReady && sc.Covers(ch.TenantID) && (!ch.Personal || c.can(authz.SiteSpacesPersonalContent)) {
				*itemIDs = append(*itemIDs, ch.ID)
			}
		}
		return true
	}
	plan, err := store.PlanUserDeletion(ctx, q, sc, user, "", nil)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	for _, r := range plan.Recycle {
		if sc.Covers(r.Tenant()) && (!r.Personal || c.can(authz.SiteSpacesPersonalContent)) {
			*spaceIDs = append(*spaceIDs, r.ID)
		}
	}
	return true
}
