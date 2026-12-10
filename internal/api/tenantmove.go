package api

// Moving spaces and organisations (5.14 part 3, docs/api.md "Moving spaces and
// organisations"): a space to another organisation or to or from the personal
// home, and a whole organisation into another. Both are jobs on the runner. The
// database part of moving a space is one transaction (store.MoveSpaceTenant),
// with the audit row and the notices in it; what follows (publishing turned off,
// the webhook made again, a move of the files to a place the target allows) is
// decided from the rows as they are, so a job taken up again after a crash does
// what was left and nothing twice. A merge goes in phases that each look at what
// is left to do: memberships are copied, groups moved, spaces moved, the source's
// people taken out one by one (each with their notice), and last one transaction
// writes the audit row, tells the target's administrators and puts the source in
// the recycle bin.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

var tenantMoveRoutes = []route{
	// The administrators of the space's organisation who also administer the target, and the site's.
	{"POST", "/api/admin/spaces/{space}/move-tenant", needs(authz.TenantSpacesManage).always(), true, false, false, (*server).adminMoveSpaceTenant},
	{"POST", "/api/admin/tenants/{id}/merge-into", needs(authz.SiteTenantsManage).always(), true, false, false, (*server).adminMergeTenant},
}

func init() { routeTable = append(routeTable, tenantMoveRoutes...) }

// tenantJobParams is what a job of either kind keeps of its request.
type tenantJobParams struct {
	Space string `json:"space,omitempty"`
	From  string `json:"from"`
	To    string `json:"to"`
	Owner string `json:"owner,omitempty"`
	IP    string `json:"ip,omitempty"`
}

func tenantParamsOf(j *store.Job) (p tenantJobParams) {
	_ = json.Unmarshal(j.Params, &p)
	return p
}

// tenantMoveKind runs the jobs of both kinds.
type tenantMoveKind struct {
	s     *server
	merge bool
}

func (tenantMoveKind) Class() jobs.Class { return jobs.Bulk }

// Recover: a job taken up again goes on from the rows, which say what is done.
func (tenantMoveKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

// Queues takes the slot of both organisations.
func (tenantMoveKind) Queues(j *store.Job) []string {
	p := tenantParamsOf(j)
	return []string{p.From, p.To}
}

func (k tenantMoveKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	ctx = auditlog.WithCapacity(ctx, j.Capacity)
	if k.merge {
		return k.s.runMerge(ctx, j, p)
	}
	return k.s.runSpaceMove(ctx, j, p)
}

// tenantName is how a tenant is told of: its name ("" when it is gone).
func (s *server) tenantName(id string) string {
	if r, ok := s.opt.Store.TenantRefOf(id); ok {
		return r.Name
	}
	return ""
}

// --- the dry run's and the routes' shapes ------------------------------------------------

type tenantRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Personal bool   `json:"personal,omitempty"`
}

func (s *server) tenantRefOf(id string) tenantRef {
	return tenantRef{ID: id, Name: s.tenantName(id), Personal: id == store.DefaultTenantID}
}

type movePersonResp struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Role     string `json:"role"`
}

type moveQuotaResp struct {
	OK    bool   `json:"ok"`
	Quota string `json:"quota,omitempty"`
	Scope string `json:"scope,omitempty"`
	Limit *int64 `json:"limit,omitempty"`
	Used  *int64 `json:"used,omitempty"`
}

func quotaResp(qe *spaces.QuotaError) moveQuotaResp {
	if qe == nil {
		return moveQuotaResp{OK: true}
	}
	lim, used := qe.Limit, qe.Used
	return moveQuotaResp{Quota: qe.Quota, Scope: qe.Scope(), Limit: &lim, Used: &used}
}

// answerQuota answers a refusal over the target's total: 507 quota_exceeded.
func (s *server) answerQuota(c *call, qe *spaces.QuotaError) {
	lim, used := qe.Limit, qe.Used
	writeJSON(c.w, http.StatusInsufficientStorage, errorBody{Error: "quota_exceeded", Message: qe.Error(), Quota: qe.Quota, Scope: qe.Scope(), Limit: &lim, Used: &used})
}

// --- a space to another organisation ------------------------------------------------------

// adminMoveSpaceTenant answers POST /api/admin/spaces/{space}/move-tenant.
func (s *server) adminMoveSpaceTenant(c *call) {
	var req struct {
		Tenant string `json:"tenant"`
		Owner  string `json:"owner"`
		DryRun bool   `json:"dryRun"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if s.single {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	to := req.Tenant
	if to == "personal" {
		to = store.DefaultTenantID
	}
	if to == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Tenant is the id of an organization, or \"personal\".")
		return
	}
	ctx := c.r.Context()
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), c.adminReach(), c.r.PathValue("space"))
	if err != nil {
		s.fail(c.w, mapNotFound(err))
		return
	}
	if !s.knownTenant(to) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such tenant.")
		return
	}
	from := row.TenantID
	if !c.siteWide(authz.TenantSpacesManage) && !(c.p.Access.Can(authz.TenantSpacesManage, from) && c.p.Access.Can(authz.TenantSpacesManage, to)) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Moving a space to another organization is for the site's administrators, or for someone who administers both organizations.")
		return
	}
	if s.opt.Store.TenantDisabled(to) {
		writeError(c.w, http.StatusConflict, "conflict", "The organization the space would go to is disabled.")
		return
	}
	if req.Owner != "" {
		if ok, err := store.IsTenantPerson(ctx, s.opt.Store.Q(), to, req.Owner); err != nil {
			s.fail(c.w, err)
			return
		} else if !ok {
			writeError(c.w, http.StatusBadRequest, "invalid", "The owner is not a member of the target.")
			return
		}
	}
	pl, err := s.spaces.PlanTenantMove(ctx, row.ID, to, req.Owner)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if req.DryRun {
		writeJSON(c.w, http.StatusOK, s.movePlanResp(pl))
		return
	}
	if pl.Preview.OwnerRequired {
		s.fail(c.w, store.ErrMoveOwnerRequired)
		return
	}
	if pl.Quota != nil {
		s.answerQuota(c, pl.Quota)
		return
	}
	params, _ := json.Marshal(tenantJobParams{Space: row.ID, From: from, To: to, Owner: req.Owner, IP: s.auth.ClientAddr(c.r)})
	job, err := s.jobs.Enqueue(ctx, store.Job{ID: page.NewID(s.now()), TenantID: from, Kind: store.JobTenantMove, Subject: row.ID, LockKey: spaces.SpaceLock(row.ID),
		MadeBy: c.user().ID, MadeByName: c.user().Username, Capacity: c.scope.capacity, SiteOnly: c.siteWide(authz.TenantSpacesManage), Params: params, Total: tenantMoveSteps})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{jobOf(job)})
}

// tenantMoveSteps is how many steps a move reports: the rows, publishing, the webhook, the storage.
const tenantMoveSteps = 4

func (s *server) movePlanResp(pl *spaces.TenantMovePlan) map[string]any {
	removed := make([]movePersonResp, 0, len(pl.Preview.Removed))
	for _, r := range pl.Preview.Removed {
		removed = append(removed, movePersonResp{r.ID, r.Username, r.Name, r.Role})
	}
	groups := make([]map[string]string, 0, len(pl.Preview.Groups))
	for _, g := range pl.Preview.Groups {
		groups = append(groups, map[string]string{"id": g.ID, "name": g.Name, "role": g.Role})
	}
	return map[string]any{
		"dryRun": true, "space": map[string]string{"id": pl.SpaceID, "name": pl.Name},
		"from": s.tenantRefOf(pl.From), "to": s.tenantRefOf(pl.To),
		"removed": removed, "removedCount": pl.Preview.RemovedN, "keptCount": pl.Preview.KeptN,
		"groups": groups, "groupCount": pl.Preview.GroupsN,
		"ownerRequired": pl.Preview.OwnerRequired,
		"storage":       map[string]any{"move": pl.Storage.Needed, "from": pl.Storage.From, "to": pl.Storage.To, "blocked": pl.Storage.Blocked, "bytes": pl.Bytes},
		"quota":         quotaResp(pl.Quota),
		"publishing":    map[string]any{"off": pl.PublishSite || pl.PublishGithub, "site": pl.PublishSite, "githubPages": pl.PublishGithub},
	}
}

// moveOne moves one space and does what follows: the one thing a space move and a
// merge share. audit says the move writes its own audit row and tells its people
// (a single move; a merge writes its own).
func (s *server) moveOne(ctx context.Context, j *store.Job, p *jobs.Progress, mp tenantJobParams, space string, audit bool) error {
	now := s.now()
	mv := spaces.TenantMove{SpaceID: space, From: mp.From, To: mp.To, Owner: mp.Owner, KeepGroups: !audit}
	if audit {
		mv.InTx = func(ctx context.Context, q store.Q, moved *store.SpaceMoved) error {
			return s.tellSpaceMoved(ctx, q, j, mp, space, moved, now)
		}
	}
	if audit {
		// The quota is looked at again, as the totals are now.
		if pl, err := s.spaces.PlanTenantMove(ctx, space, mp.To, mp.Owner); err == nil && pl.Quota != nil {
			return pl.Quota
		}
	}
	if _, err := s.spaces.MoveToTenant(ctx, mv); err != nil {
		return err
	}
	s.afterSpaceMoved(ctx, j, p, space, audit)
	return nil
}

// tellSpaceMoved writes the audit row of a space's move and tells its people, in
// the transaction q of the move: the owners and the people who lost their place.
func (s *server) tellSpaceMoved(ctx context.Context, q store.Q, j *store.Job, mp tenantJobParams, space string, moved *store.SpaceMoved, now time.Time) error {
	removed := make([]string, 0, len(moved.Removed))
	for _, r := range moved.Removed {
		if r.ID != j.MadeBy {
			removed = append(removed, r.ID)
		}
	}
	ids := make([]string, 0, 50)
	for _, r := range moved.Removed[:min(len(moved.Removed), 50)] {
		ids = append(ids, r.ID)
	}
	from, to := s.tenantName(mp.From), s.tenantName(mp.To)
	payload := map[string]any{"space": moved.Name, "from": from, "to": to, "removed": true}
	err := notify.WithAudit(ctx, q, notify.SpaceMovedTenant, notify.Entry{
		Actor: j.MadeBy, IP: mp.IP, Tenant: mp.From,
		Detail: map[string]any{"space": space, "name": moved.Name, "from": mp.From, "to": mp.To, "by": j.MadeBy, "removed": ids, "removedCount": len(moved.Removed), "groups": len(moved.Groups), "owner": mp.Owner, "job": j.ID},
		To:     removed, Ref: space, Payload: payload, Now: now,
	})
	if err != nil {
		return err
	}
	// The owners who stay are told too; they lost nothing.
	payload["removed"] = false
	for _, o := range append(slices.Clone(moved.Owners), mp.Owner) {
		if o == "" || o == j.MadeBy || slices.ContainsFunc(moved.Removed, func(r store.MovePerson) bool { return r.ID == o }) {
			continue
		}
		if err := store.NotifyUser(ctx, q, o, store.NotifySpaceMovedTenant, space, payload, now); err != nil {
			return err
		}
	}
	return nil
}

// afterSpaceMoved does what follows a space's move, each part from the rows as
// they are (so a job taken up again does what is left): publishing is turned off
// (its files taken away by the revocation and the sweep that already do that), the
// webhook is made again for the new organisation's address, and the files move to
// a place the target allows. What cannot be done is listed with the job; the
// space is moved all the same and keeps working where it is.
func (s *server) afterSpaceMoved(ctx context.Context, j *store.Job, p *jobs.Progress, space string, steps bool) {
	step := func() {
		if steps {
			p.Step(1, 0)
		}
	}
	step() // the rows
	fail := func(code string, err error) {
		if ctx.Err() == nil {
			p.Fail(store.JobFailure{ID: space, Error: errText(err), Code: code})
		}
	}
	if s.pub != nil {
		by := s.moveAuthor(ctx, j)
		if _, err := s.pub.TurnOff(ctx, space, by); err != nil {
			fail(codeOf(s, err), err)
		}
	}
	step()
	s.spaces.RefreshPush(ctx, space)
	step()
	if err := s.spaces.MoveStep(ctx, space, "tenant:after"); err != nil {
		fail(codeOf(s, err), err)
		return
	}
	need, err := s.spaces.StoragePlanAfter(ctx, space)
	switch {
	case err != nil:
		fail(codeOf(s, err), err)
	case need.Needed && need.To == "":
		fail("no_storage_target", errors.New("the organization allows no storage place the space could go to; it stays where it is and keeps working"))
	case need.Needed:
		if err := s.spaces.RunMove(ctx, spaces.MoveRequest{SpaceID: space, To: need.To, By: j.MadeBy, ByName: j.MadeByName, Capacity: j.Capacity}, j.ID, nil); err != nil {
			fail(codeOf(s, err), err)
		}
	}
	step()
}

// moveAuthor is who the commit that turns publishing off is credited to: the person who asked.
func (s *server) moveAuthor(ctx context.Context, j *store.Job) space.Author {
	if u, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), j.MadeBy); err == nil {
		return s.spaces.AuthorOf(*u)
	}
	return space.Author{Name: "PetalBook", Email: "petalbook@localhost"}
}

// runSpaceMove is the job of a space's move.
func (s *server) runSpaceMove(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	mp := tenantParamsOf(j)
	p.Item(mp.Space)
	if err := s.moveOne(ctx, j, p, mp, mp.Space, true); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New(errText(err))
	}
	return nil
}

// --- an organisation into another ---------------------------------------------------------

type mergeReq struct {
	Target string `json:"target"`
	DryRun bool   `json:"dryRun"`
}

// adminMergeTenant answers POST /api/admin/tenants/{id}/merge-into.
func (s *server) adminMergeTenant(c *call) {
	var req mergeReq
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	src := c.r.PathValue("id")
	if s.single || !s.knownTenant(src) {
		tenantNotFound(c)
		return
	}
	if req.Target == "" || !s.knownTenant(req.Target) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Target is the id of the organization to merge into.")
		return
	}
	if src == store.DefaultTenantID || req.Target == store.DefaultTenantID || src == req.Target {
		writeError(c.w, http.StatusBadRequest, "invalid", "Merging is from one organization into another: not the personal home, and not an organization into itself.")
		return
	}
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	if s.opt.Store.TenantDisabled(req.Target) {
		writeError(c.w, http.StatusConflict, "conflict", "The organization to merge into is disabled.")
		return
	}
	if done, err := store.HasMergedTenantItem(ctx, q, src); err != nil {
		s.fail(c.w, err)
		return
	} else if done {
		writeError(c.w, http.StatusConflict, "conflict", "That organization was merged into another already.")
		return
	}
	counts, err := store.MergeMembers(ctx, q, src, req.Target)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	nsp, nbytes, npages, err := store.TenantCounted(ctx, q, src)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	quota := s.spaces.TenantRoom(ctx, req.Target, nsp, nbytes, npages)
	if req.DryRun {
		nc, err := store.TenantNotCarried(ctx, q, src)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		provs := make([]map[string]string, 0, len(nc.Providers))
		for _, p := range nc.Providers {
			provs = append(provs, map[string]string{"id": p.ID, "name": p.Name})
		}
		writeJSON(c.w, http.StatusOK, map[string]any{
			"dryRun": true, "source": s.tenantRefOf(src), "target": s.tenantRefOf(req.Target),
			"members":     map[string]int{"total": counts.Members, "alsoInTarget": counts.Both, "raised": counts.Raised},
			"groups":      map[string]int{"total": counts.Groups, "renamed": counts.Renamed},
			"spaces":      map[string]int64{"total": nsp, "bytes": nbytes, "pages": npages},
			"invitations": counts.Invites, "requests": counts.Requests,
			"quota": quotaResp(quota),
			"notCarried": map[string]any{"settings": orEmpty(nc.Settings), "providers": provs, "domains": orEmpty(nc.Domains), "hosts": orEmpty(nc.Hosts),
				"roles": nc.Roles, "storageTargets": nc.Targets},
		})
		return
	}
	if quota != nil {
		s.answerQuota(c, quota)
		return
	}
	params, _ := json.Marshal(tenantJobParams{From: src, To: req.Target, IP: s.auth.ClientAddr(c.r)})
	job, err := s.jobs.Enqueue(ctx, store.Job{ID: page.NewID(s.now()), TenantID: src, Kind: store.JobTenantMerge, Subject: src, LockKey: "merge:" + src,
		MadeBy: c.user().ID, MadeByName: c.user().Username, Capacity: c.scope.capacity, SiteOnly: true, Params: params, Total: int64(2*counts.Members) + nsp})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{jobOf(job)})
}

const mergeBatch = 200

// runMerge is the job of a merge. Every phase reads what is left to do from the rows.
func (s *server) runMerge(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	mp := tenantParamsOf(j)
	src, dst := mp.From, mp.To
	st, q := s.opt.Store, s.opt.Store.Q()
	step := func(name string) error { return s.spaces.MoveStep(ctx, src, name) }
	if done, err := store.HasMergedTenantItem(ctx, q, src); err != nil || done {
		return err // the last transaction of an earlier run committed: nothing is left
	}
	now := s.now()
	// Nothing new arrives while it is merged: invitations and requests end, the
	// organisation is switched off, and its emergency marks (which it will never
	// need) go.
	if _, _, err := store.EndTenantArrivals(ctx, q, src, now); err != nil {
		return err
	}
	if err := store.ClearEmergency(ctx, q, src); err != nil {
		return err
	}
	if err := st.SetTenantDisabled(ctx, src, true, now); err != nil {
		return err
	}
	if err := step("merge:opened"); err != nil {
		return err
	}
	// Memberships are copied first, so that the people of the spaces are the target's.
	for after := ""; ; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ms, err := store.MembersToMerge(ctx, q, src, after, mergeBatch)
		if err != nil {
			return err
		}
		for _, m := range ms {
			after = m.UserID
			if _, _, err := store.CopyMembership(ctx, q, m, dst, now); err != nil {
				code, _ := errorCodeOf(s, err)
				p.Fail(store.JobFailure{ID: m.UserID, Error: errText(err), Code: code})
				continue
			}
			s.auth.Forget(m.UserID)
			p.Step(1, 0)
		}
		if err := step("merge:members"); err != nil {
			return err
		}
		if len(ms) < mergeBatch {
			break
		}
	}
	// Groups move, renamed on a clash.
	suffix := s.tenantSlug(src)
	for {
		_, _, more, err := store.MoveGroupsOf(ctx, q, src, dst, suffix, mergeBatch, now)
		if err != nil {
			return err
		}
		if err := step("merge:groups"); err != nil {
			return err
		}
		if !more {
			break
		}
	}
	// Spaces move as a single move does, their groups with them.
	moveParams := tenantJobParams{From: src, To: dst, IP: mp.IP}
	for after := ""; ; {
		ids, err := store.TenantSpaceIDs(ctx, q, src, after, mergeBatch)
		if err != nil {
			return err
		}
		for _, id := range ids {
			after = id
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.Item(id)
			err := s.moveOne(ctx, j, p, moveParams, id, false)
			if err == nil {
				p.Step(1, 0)
			}
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if errors.Is(err, spaces.ErrMoveSameTenant) || errors.Is(err, store.ErrMoveStale) {
					continue
				}
				code, _ := errorCodeOf(s, err)
				p.Fail(store.JobFailure{ID: id, Error: errText(err), Code: code})
				continue
			}
			if err := step("merge:space"); err != nil {
				return err
			}
		}
		if len(ids) < mergeBatch {
			break
		}
	}
	if left, err := store.TenantSpaceIDs(ctx, q, src, "", 1); err != nil {
		return err
	} else if len(left) > 0 {
		return errors.New("some spaces could not be moved; the organization is not merged away yet: ask again once they are dealt with (see the failed list)")
	}
	// The people leave the source, each told in the transaction that takes them out.
	moved := 0
	for {
		ms, err := store.MembersToMerge(ctx, q, src, "", mergeBatch)
		if err != nil {
			return err
		}
		if len(ms) == 0 {
			break
		}
		progress := 0
		for _, m := range ms {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			err := st.Tx(ctx, func(tx store.Q) error {
				if _, err := store.MergedMemberGone(ctx, tx, src, m.UserID, now); err != nil {
					return err
				}
				return store.NotifyUser(ctx, tx, m.UserID, store.NotifyTenantMerged, dst, map[string]any{"from": s.tenantName(src), "to": s.tenantName(dst)}, now)
			})
			if err != nil {
				code, _ := errorCodeOf(s, err)
				p.Fail(store.JobFailure{ID: m.UserID, Error: errText(err), Code: code})
				continue
			}
			s.auth.Forget(m.UserID)
			progress++
			moved++
			p.Step(1, 0)
			if err := step("merge:removed"); err != nil {
				return err
			}
		}
		if progress == 0 {
			return errors.New("some people could not be taken out of the organization; it is not merged away yet: ask again (see the failed list)")
		}
	}
	// The last transaction: the audit row, the target's administrators told, the names let go, the item.
	by := j.MadeBy
	err := st.Tx(ctx, func(tx store.Q) error {
		made, err := store.RecycleMergedTenant(ctx, tx, page.NewID(now), src, s.tenantName(src), by, j.MadeByName, "merged into "+s.tenantName(dst), now)
		if err != nil || !made {
			return err
		}
		admins, _, err := store.TenantAdmins(ctx, tx, store.InTenant(dst), 1000)
		if err != nil {
			return err
		}
		to := make([]string, 0, len(admins))
		for _, a := range admins {
			to = append(to, a.ID)
		}
		if err := store.ReleaseTenantNames(ctx, tx, src); err != nil {
			return err
		}
		if err := store.MoveTenantNotifications(ctx, tx, src, dst); err != nil {
			return err
		}
		return notify.WithAudit(ctx, tx, notify.TenantMerged, notify.Entry{
			Actor: by, IP: mp.IP, Tenant: dst,
			Detail: map[string]any{"from": src, "to": dst, "by": by, "name": s.tenantName(src), "people": moved, "job": j.ID},
			To:     to, Ref: dst, Payload: map[string]any{"from": s.tenantName(src), "to": s.tenantName(dst)}, Now: now,
		})
	})
	if err != nil {
		return err
	}
	if s.hosts != nil {
		if err := s.hosts.Load(ctx); err != nil {
			s.log.Warn("could not read the hosts of the organizations again after a merge", "error", err)
		}
	}
	if s.domains != nil {
		if err := s.domains.Load(ctx); err != nil {
			s.log.Warn("could not read the email domains of the organizations again after a merge", "error", err)
		}
	}
	return nil
}

func (s *server) tenantSlug(id string) string {
	if r, ok := s.opt.Store.TenantRefOf(id); ok && r.Slug != "" {
		return strings.ToLower(r.Slug)
	}
	return "merged"
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprint(err)
}

// codeOf is the code an error would be answered with.
func codeOf(s *server, err error) string {
	code, _ := errorCodeOf(s, err)
	return code
}
