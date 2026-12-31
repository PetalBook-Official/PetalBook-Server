package api

// Moving spaces between storage modes (3.6, docs/api.md "When the mode
// changes"): the list of the spaces that are not where the organisation's rules
// now put a new one, and the move of one space (a job), by its owners, its
// tenant's administrators and the site's. Many at once are 3.5's bulk action
// move_storage (bulk.go), with a confirmation.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

var storageMoveRoutes = []route{
	{"GET", "/api/admin/tenants/{tenant}/storage/moves", needs(authz.TenantStorageRead).always(), true, false, false, (*server).tenantStorageMoves},
	// Owners, and administrators who need not be members: judged in the handler.
	{"POST", "/api/spaces/{space}/storage/move", signedIn.always(), true, false, false, (*server).moveSpaceStorage},
	{"GET", "/api/spaces/{space}/storage/move", signedIn.always(), true, false, false, (*server).spaceStorageMove},
}

func init() { routeTable = append(routeTable, storageMoveRoutes...) }

type moveItem struct {
	Space struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"space"`
	// Mode and Target are where the space is now; To is where the organisation
	// would put it (the effective mode).
	Mode     string `json:"mode"`
	Target   string `json:"target"`
	To       string `json:"to"`
	Disabled bool   `json:"disabled"`
}

// tenantStorageMoves answers GET /api/admin/tenants/{tenant}/storage/moves
// ?mode=&cursor=&limit=: a page of the spaces whose mode or target is not the
// effective one, by id; one query over the index (tenant, mode, target, id).
// mode narrows it to the spaces that are in that mode now. While the effective
// mode cannot be used (the organisation's default is "tenant" and its target is
// missing or broken) nothing is offered.
func (s *server) tenantStorageMoves(c *call) {
	id := c.r.PathValue("tenant")
	if !c.p.Access.Can(authz.TenantStorageRead, id) || !s.knownTenant(id) {
		tenantNotFound(c)
		return
	}
	q := c.r.URL.Query()
	from := q.Get("mode")
	switch from {
	case "", spaces.ModeServer, spaces.ModeOwn, spaces.ModeTenant, spaces.ModeSite:
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "Mode is server, own, tenant or site.")
		return
	}
	limit, ok := listLimit(c, defaultAdminLimit, maxAdminLimit)
	if !ok {
		return
	}
	ctx := c.r.Context()
	eff, err := s.spaces.EffectiveStorage(ctx, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := struct {
		Effective struct {
			Mode   string `json:"mode"`
			Target string `json:"target"`
			Usable bool   `json:"usable"`
		} `json:"effective"`
		Items []moveItem `json:"items"`
		Next  string     `json:"next"`
	}{Items: []moveItem{}}
	out.Effective.Mode, out.Effective.Target, out.Effective.Usable = eff.Mode, eff.Target, eff.Usable
	if eff.Usable {
		rows, next, err := store.ListStorageMoves(ctx, s.opt.Store.Q(), store.StorageMoveFilter{Tenant: id, Mode: eff.Mode, Target: eff.Target, From: from, After: q.Get("cursor"), Limit: limit,
			Personal: id == store.DefaultTenantID && c.siteWide(authz.TenantSpacesManage)})
		if errors.Is(err, store.ErrBadCursor) {
			writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
			return
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		for _, r := range rows {
			var it moveItem
			it.Space.ID, it.Space.Name = r.SpaceID, r.Name
			it.Mode, it.Target, it.To, it.Disabled = r.Mode, r.Target, eff.Mode, r.Disabled
			out.Items = append(out.Items, it)
		}
		out.Next = next
	}
	writeJSON(c.w, http.StatusOK, out)
}

// moveSpaceStorage answers POST /api/spaces/{space}/storage/move
// {"mode": "tenant" | "site" | "server" | "own"}: 202 with the job (GET
// /api/admin/jobs/{id}) for "tenant", "site" and "server"; for "own" nothing moves, and
// the answer (200) points at the connect flow the owner goes through. Who may:
// the space's owners, its tenant's administrators (tenant.spaces.manage) and the
// site's; a member who is none of them is refused, anyone else is told there is
// no such space.
func (s *server) moveSpaceStorage(c *call) {
	id := c.r.PathValue("space")
	var req struct {
		Mode string `json:"mode"`
		// Attachments "stay": those on the server's disk may stay there when the target has
		// no place for them.
		Attachments string `json:"attachments"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if s.single {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	ctx := c.r.Context()
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), store.AllTenants(), id) // who may reach it is judged below
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
			return
		}
		s.fail(c.w, err)
		return
	}
	admin, ok := s.mayMove(c, row.TenantID, id, row.Personal)
	if !ok {
		return
	}
	switch req.Mode {
	case spaces.ModeTenant, spaces.ModeSite, spaces.ModeServer, spaces.ModeOwn:
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "Mode is server, own, tenant or site.")
		return
	}
	if !attachmentsWord(c, req.Attachments) {
		return
	}
	if req.Mode == spaces.ModeOwn {
		// Nothing moves until the owner connects: the answer is the way in.
		pl, err := s.spaces.PlanMove(ctx, id, req.Mode)
		if err != nil {
			s.failMove(c, err)
			return
		}
		out := map[string]any{"space": id, "mode": spaces.ModeOwn, "moved": false, "by": "owner", "connect": "/api/spaces/" + id + "/remote"}
		if pl.Files > 0 {
			out["files"], out["bytes"] = pl.Files, pl.FileBytes // what the connection asks about
		}
		writeJSON(c.w, http.StatusOK, out)
		return
	}
	capacity := ""
	if admin {
		capacity = capacityIn(c.p.Access, authz.TenantSpacesManage, row.TenantID)
	}
	job, err := s.spaces.StartStorageMove(ctx, spaces.MoveRequest{SpaceID: id, To: req.Mode, By: c.user().ID, ByName: c.user().Username, Capacity: capacity, SiteOnly: admin && c.siteWide(authz.TenantSpacesManage),
		Exempt: s.actsForSomebody(c, admin, id), Stay: req.Attachments == attachmentsStay})
	if err != nil {
		s.failMove(c, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{jobOf(job)})
}

// attachmentsWord refuses another word than "stay" for attachments, and reports whether it
// did not.
func attachmentsWord(c *call, word string) bool {
	if word == "" || word == attachmentsStay {
		return true
	}
	writeError(c.w, http.StatusBadRequest, "invalid", `Attachments is "stay" or not given.`)
	return false
}

// mayMove is who may move a space or follow its move: its owners, its tenant's
// administrators and the site's. A member who is not an owner is 403; anyone
// else learns nothing of the space (404).
// A person's own space is theirs and the site's administrators' alone.
func (s *server) mayMove(c *call, tenant, id string, personal bool) (admin, ok bool) {
	admin = c.p.Access.Can(authz.TenantSpacesManage, tenant)
	if personal {
		admin = c.siteWide(authz.TenantSpacesManage)
	}
	role, member := s.spaces.MemberRole(c.r.Context(), c.user().ID, id)
	switch {
	case admin || (member && role == perm.Owner):
	case member:
		s.fail(c.w, spaces.ErrForbidden)
		return false, false
	default:
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return false, false
	}
	if !s.enter(c, tenant) {
		return false, false
	}
	return admin, true
}

// actsForSomebody says that an administrator moves a space they do not own: no
// cooldown holds that, and it starts none.
func (s *server) actsForSomebody(c *call, admin bool, id string) bool {
	role, member := s.spaces.MemberRole(c.r.Context(), c.user().ID, id)
	return admin && !(member && role == perm.Owner)
}

// mayStillMove is mayMove, and the attachment routes' rule, for a person who
// asked for a move that has not ended: somebody disabled, deleted or no longer
// in the space's organisation may not.
func (s *server) mayStillMove(ctx context.Context, person, id string, attachments bool) (bool, error) {
	q := s.opt.Store.Q()
	u, err := store.GetUser(ctx, q, store.AllTenants(), person)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || u.Disabled {
		return false, err
	}
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id)
	if err != nil {
		return false, err
	}
	access, err := s.subjectOf(ctx, *u)
	if err != nil {
		return false, err
	}
	if !access.Active(row.TenantID) && !access.SiteWide(authz.TenantSpacesManage) {
		return false, nil
	}
	// Nothing goes on for a disabled organization but what the site's
	// administrators ask.
	if s.opt.Store.TenantDisabled(row.TenantID) && !u.IsSiteAdmin() && !access.SiteWide(authz.TenantSpacesManage) {
		return false, nil
	}
	if attachments {
		return s.spaces.Manages(ctx, person, id)
	}
	admin := access.Can(authz.TenantSpacesManage, row.TenantID)
	if row.Personal {
		admin = access.SiteWide(authz.TenantSpacesManage)
	}
	if admin {
		return true, nil
	}
	role, member, err := s.spaces.RoleIn(ctx, person, id)
	return member && role == perm.Owner, err
}

// retryAt is the time a cooldown is said to end: whole seconds, never early.
func retryAt(t time.Time) time.Time { return t.UTC().Add(time.Second - 1).Truncate(time.Second) }

// spaceStorageMove answers GET /api/spaces/{space}/storage/move: the latest
// move of the space, for its owners (who cannot read
// the administration's jobs): how far it came and, when it failed, why. 404
// no_move when there is none.
func (s *server) spaceStorageMove(c *call) {
	id := c.r.PathValue("space")
	if s.single {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	ctx := c.r.Context()
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
			return
		}
		s.fail(c.w, err)
		return
	}
	if _, ok := s.mayMove(c, row.TenantID, id, row.Personal); !ok {
		return
	}
	job, err := s.spaces.LastStorageMove(ctx, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if job == nil {
		writeError(c.w, http.StatusNotFound, "no_move", "The space has not been moved.")
		return
	}
	out := struct {
		Job     jobResp    `json:"job"`
		RetryAt *time.Time `json:"retryAt,omitempty"`
	}{Job: jobOf(job)}
	until, err := s.spaces.MoveRetryAt(ctx, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !until.IsZero() {
		at := retryAt(until)
		out.RetryAt = &at
	}
	writeJSON(c.w, http.StatusOK, out)
}

type moveLine struct {
	line    map[string]any
	bytes   int64
	blocker map[string]any
	// state is what the plan hash keeps of it: the mode it is in, or why it
	// cannot be moved, so a change of either makes the confirmation stale.
	state string
}

// planMoveLine is the plan of move_storage for one space: where it is, where it
// would go, and, when the move would be refused now, why (a blocker; the bulk
// action lists the space as failed then).
func (s *server) planMoveLine(c *call, sc store.Scope, req confirmRequest, id string) (moveLine, bool) {
	if req.Mode != spaces.ModeTenant && req.Mode != spaces.ModeSite && req.Mode != spaces.ModeServer {
		writeError(c.w, http.StatusBadRequest, "invalid", "Mode is tenant, site or server: a space moves to a remote of its own by its owner connecting it.")
		return moveLine{}, false
	}
	if !attachmentsWord(c, req.Attachments) {
		return moveLine{}, false
	}
	if !c.can(authz.TenantSpacesManage) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Moving spaces to another storage place is for the administrators of their organization.")
		return moveLine{}, false
	}
	ctx := c.r.Context()
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), sc, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		} else {
			s.fail(c.w, err)
		}
		return moveLine{}, false
	}
	if row.Personal && !c.siteWide(authz.TenantSpacesManage) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return moveLine{}, false
	}
	from, target, err := store.GetSpaceMode(ctx, s.opt.Store.Q(), id)
	if err != nil {
		s.fail(c.w, err)
		return moveLine{}, false
	}
	out := moveLine{line: map[string]any{"space": map[string]any{"id": row.ID, "name": row.Name}, "action": "move_storage", "from": from, "target": target, "to": req.Mode}, state: from + "|" + target}
	if row.SizeBytes != nil {
		out.bytes = *row.SizeBytes
	}
	pl, err := s.spaces.PlanMove(ctx, id, req.Mode)
	// The wait holds the space's own people only, as the move itself does.
	if err == nil && !pl.RetryAt.IsZero() && !s.actsForSomebody(c, true, id) {
		err = &spaces.CooldownError{Until: pl.RetryAt}
	}
	if err == nil && pl.Files > 0 {
		out.line["attachments"], out.line["files"], out.line["bytes"] = pl.Attachments, pl.Files, pl.FileBytes
		out.state += "|" + pl.Attachments
		if pl.Attachments == spaces.AttachmentsStay && req.Attachments != attachmentsStay {
			err = &spaces.AttachmentsStayError{Files: pl.Files, Bytes: pl.FileBytes}
		}
	}
	if err != nil {
		code, msg := errorCodeOf(s, err)
		out.blocker = map[string]any{"space": id, "reason": code, "message": msg}
		out.state += "|" + code
		var ce *spaces.CooldownError
		if errors.As(err, &ce) {
			out.blocker["retryAt"] = retryAt(ce.Until)
		}
		var stay *spaces.AttachmentsStayError
		if errors.As(err, &stay) {
			out.blocker["files"], out.blocker["bytes"] = stay.Files, stay.Bytes
		}
	}
	return out, true
}

// failMove answers the refusals a move has of its own: a quota (409, as the
// contract says, where a new space's is 403), the rest as everywhere.
func (s *server) failMove(c *call, err error) {
	var qe *spaces.QuotaError
	if errors.As(err, &qe) {
		lim, used := qe.Limit, qe.Used
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "quota_exceeded", Message: qe.Error(), Quota: qe.Quota, Limit: &lim, Used: &used})
		return
	}
	s.fail(c.w, err)
}
