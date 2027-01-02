package api

// Moving spaces and organisations (5.14 part 3, docs/api.md "Moving spaces and
// organisations"): a space to another organisation or to or from the personal
// home, and a whole organisation into another. Both are jobs on the runner. The
// database part of moving a space is one transaction (store.MoveSpaceTenant),
// with the audit row and the notices in it; what follows (publishing turned off,
// the webhook made again, a move of the files to a place the target allows) is
// decided from the rows as they are, so a job taken up again after a crash does
// what was left and nothing twice (that a moved space still has those steps to do
// is itself a row, tenant_move_after, written with the move and deleted when they
// are done, so a merge taken up or asked again finds the spaces it moved already).
// A job looks at its target again when it runs, and no merge is asked into or
// out of an organisation another merge is under way for. A merge goes in phases
// that each look at what is left to do: memberships are copied, groups moved,
// spaces moved, the source's people taken out one by one (each with their
// notice), and last one transaction writes the audit row, tells the target's
// administrators and puts the source in the recycle bin.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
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
	// SrcDisabled: a merge's source was switched off already when it was asked
	// (a merge that fails at its start leaves it as it was).
	SrcDisabled bool `json:"srcDisabled,omitempty"`
	// FollowUp: a single move asked again only to finish what followed it. It
	// never moves the space: a space no longer in To (moved on since) ends it.
	FollowUp bool `json:"followUp,omitempty"`
}

// moveConflict is why a move or a merge cannot be made as things are now: the
// request is answered 409 conflict with it, and a job ends failed with it
// before it changes anything.
type moveConflict struct{ msg string }

func (e *moveConflict) Error() string { return e.msg }

// answerMoveErr answers the error of a move's or a merge's enqueue.
func (s *server) answerMoveErr(c *call, err error) {
	if mc := (*moveConflict)(nil); errors.As(err, &mc) {
		writeError(c.w, http.StatusConflict, "conflict", mc.msg)
		return
	}
	s.fail(c.w, err)
}

// activeMerges is what the merges queued or running other than the job self were asked.
func activeMerges(ctx context.Context, q store.Q, self string) ([]tenantJobParams, error) {
	act, err := store.ActiveJobs(ctx, q)
	if err != nil {
		return nil, err
	}
	var out []tenantJobParams
	for _, j := range act {
		if j.Kind == store.JobTenantMerge && j.ID != self {
			out = append(out, tenantParamsOf(j))
		}
	}
	return out, nil
}

// targetProblem is why nothing can go into the tenant now (nil: it can): it is
// gone, merged into another, switched off, or the source of a merge under way
// (other than the job self). It reads the rows, not the caches, through q.
func targetProblem(ctx context.Context, q store.Q, to, self string) error {
	if to == store.DefaultTenantID {
		return nil
	}
	disabled, err := store.TenantDisabledRow(ctx, q, to)
	if errors.Is(err, store.ErrNotFound) {
		return &moveConflict{"The organization it would go to no longer exists."}
	}
	if err != nil {
		return err
	}
	if merged, err := store.HasMergedTenantItem(ctx, q, to); err != nil {
		return err
	} else if merged {
		return &moveConflict{"The organization it would go to was merged into another."}
	}
	if disabled {
		return &moveConflict{"The organization it would go to is disabled."}
	}
	merges, err := activeMerges(ctx, q, self)
	if err != nil {
		return err
	}
	for _, m := range merges {
		if m.From == to {
			return &moveConflict{"The organization it would go to is being merged into another."}
		}
	}
	return nil
}

// mergeProblem is why the source cannot be merged into the target now (nil: it
// can): the target as targetProblem says, or the source being the target of a
// merge under way (no chains, no cycles).
func mergeProblem(ctx context.Context, q store.Q, src, dst, self string) error {
	if err := targetProblem(ctx, q, dst, self); err != nil {
		return err
	}
	merges, err := activeMerges(ctx, q, self)
	if err != nil {
		return err
	}
	for _, m := range merges {
		if m.To == src {
			return &moveConflict{"Another organization is being merged into this one: wait for that merge to end."}
		}
	}
	return nil
}

// lockedCheck runs check in the transaction q holding the rows of both
// tenants: the enqueue of a move or a merge and the start of its job take them
// around what they read of the other jobs, so two of them never both decide on
// what the other has not written yet.
func lockedCheck(ctx context.Context, q store.Q, from, to string, check func() error) error {
	if err := store.LockTenants(ctx, q, from, to); errors.Is(err, store.ErrNotFound) {
		return &moveConflict{"An organization of the move no longer exists."}
	} else if err != nil {
		return err
	}
	return check()
}

// checkTargetNow is the look a job takes at its target when it runs, in the
// same locking as the requests take: the target may have been switched off,
// merged away or put in a merge since the job was asked. (Of two merges asked
// one after the other into each other's organisations before either ran, the
// one that runs first goes on when its target is free, and the other then
// finds its target gone.)
func (s *server) checkTargetNow(ctx context.Context, j *store.Job, mp tenantJobParams) error {
	return s.opt.Store.Tx(ctx, func(q store.Q) error {
		return lockedCheck(ctx, q, mp.From, mp.To, func() error { return targetProblem(ctx, q, mp.To, j.ID) })
	})
}

// checkMergeRoomNow is the look a merge's job takes at the target's totals, and at where the
// attachments of its spaces are, when it starts: either may have changed since the merge was asked. Not once an
// earlier run of it has begun (the source is switched off by then): stopping
// there would leave the source in halves.
func (s *server) checkMergeRoomNow(ctx context.Context, j *store.Job, src, dst string) error {
	q := s.opt.Store.Q()
	if j.Attempt > 1 {
		if off, err := store.TenantDisabledRow(ctx, q, src); err != nil || off {
			return err
		}
	}
	nsp, nbytes, npages, _, err := store.TenantCounted(ctx, q, src)
	if err != nil {
		return err
	}
	if quota := s.spaces.TenantRoom(ctx, dst, nsp, nbytes, npages); quota != nil {
		return quota
	}
	blocked, err := s.spaces.FindMergeBlockers(ctx, src, dst, 0)
	if err != nil {
		return err
	}
	return blocked.Refusal()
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
	if err := targetProblem(ctx, s.opt.Store.Q(), to, ""); err != nil {
		s.answerMoveErr(c, err)
		return
	}
	// A space moved already whose follow-up steps failed (publishing could not be
	// turned off, say): the same move asked again is a job that does only those.
	if row.TenantID == to && !req.DryRun {
		left, ok, err := store.AfterMoveOf(ctx, s.opt.Store.Q(), row.ID)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if ok {
			// The organisation the space left may be gone (purged since): there is nothing left to do in it, and the
			// job (which belongs to an organisation that exists) is the target's.
			if !s.knownTenant(left) {
				left = to
			}
			s.enqueueSpaceMove(c, row.ID, tenantJobParams{Space: row.ID, From: left, To: to, IP: s.auth.ClientAddr(c.r), FollowUp: true})
			return
		}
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
	if pl.Storage.OneWay != nil {
		s.fail(c.w, pl.Storage.OneWay)
		return
	}
	if pl.Quota != nil {
		s.answerQuota(c, pl.Quota)
		return
	}
	if err := pl.Attachments.Refusal(); err != nil {
		s.fail(c.w, err)
		return
	}
	s.enqueueSpaceMove(c, row.ID, tenantJobParams{Space: row.ID, From: from, To: to, Owner: req.Owner, IP: s.auth.ClientAddr(c.r)})
}

// enqueueSpaceMove makes the job of a space's move, its target looked at again
// in the transaction that writes it (lockedCheck), and answers 202 with it.
func (s *server) enqueueSpaceMove(c *call, space string, mp tenantJobParams) {
	ctx := c.r.Context()
	params, _ := json.Marshal(mp)
	id := store.NewJobID(s.now())
	job, _, err := s.jobs.EnqueueWait(ctx, store.Job{ID: id, TenantID: mp.From, Kind: store.JobTenantMove, Subject: space, LockKey: spaces.SpaceLock(space),
		MadeBy: c.user().ID, MadeByName: c.user().Username, Capacity: c.scope.capacity, SiteOnly: c.siteWide(authz.TenantSpacesManage), Params: params, Total: tenantMoveSteps},
		func(q store.Q) error {
			if mp.FollowUp {
				// Looked at again with the job's lock taken: the space may have moved on
				// since the request read it.
				if t, err := store.SpaceTenantAny(ctx, q, space); err != nil {
					return err
				} else if t != mp.To {
					return &moveConflict{"The space has moved since: ask again."}
				}
				if _, ok, err := store.AfterMoveOf(ctx, q, space); err != nil {
					return err
				} else if !ok {
					return &moveConflict{"The space has moved since: ask again."}
				}
			}
			return lockedCheck(ctx, q, mp.From, mp.To, func() error { return targetProblem(ctx, q, mp.To, id) })
		})
	if err != nil {
		s.answerMoveErr(c, err)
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
	storage := map[string]any{"move": pl.Storage.Needed, "from": pl.Storage.From, "to": pl.Storage.To, "blocked": pl.Storage.Blocked, "bytes": pl.Bytes}
	if e := pl.Storage.OneWay; e != nil {
		storage["blocked"], storage["reason"], storage["message"] = true, e.Reason, e.Msg
	}
	return map[string]any{
		"dryRun": true, "space": map[string]string{"id": pl.SpaceID, "name": pl.Name},
		"from": s.tenantRefOf(pl.From), "to": s.tenantRefOf(pl.To),
		"removed": removed, "removedCount": pl.Preview.RemovedN, "keptCount": pl.Preview.KeptN,
		"groups": groups, "groupCount": pl.Preview.GroupsN,
		"ownerRequired": pl.Preview.OwnerRequired,
		"general":       generalOf(pl.Access),
		"storage":       storage,
		"attachments":   attachmentsPlan(map[string]any{"blocked": pl.Attachments.Blocked}, pl.Attachments),
		"quota":         quotaResp(pl.Quota),
		"publishing":    map[string]any{"off": pl.PublishSite || pl.PublishGithub, "site": pl.PublishSite, "githubPages": pl.PublishGithub},
	}
}

// attachmentsPlan adds to out where attachments are, and how many; null for what nobody
// counted.
func attachmentsPlan(out map[string]any, a spaces.TenantAttachments) map[string]any {
	out["place"], out["files"], out["bytes"] = a.Place, any(nil), any(nil)
	if a.Files >= 0 {
		out["files"], out["bytes"] = a.Files, a.Bytes
	} else if a.Bytes > 0 {
		out["bytes"] = a.Bytes
	}
	return out
}

// moveOne moves one space and does what follows: the one thing a space move and a
// merge share. audit says the move writes its own audit row and tells its people
// (a single move; a merge writes its own). A merge was held to the one-way rule for
// all its spaces when it began, and is not stopped halfway by a rule set since.
func (s *server) moveOne(ctx context.Context, j *store.Job, p *jobs.Progress, mp tenantJobParams, space string, audit bool) error {
	now := s.now()
	mv := spaces.TenantMove{SpaceID: space, From: mp.From, To: mp.To, Owner: mp.Owner, KeepGroups: !audit, Job: j.ID}
	mv.InTx = func(ctx context.Context, q store.Q, moved *store.SpaceMoved) error {
		via := "merge"
		if audit {
			via = "move"
			if err := s.tellSpaceMoved(ctx, q, j, mp, space, moved, now); err != nil {
				return err
			}
		}
		return s.auditSpaceLost(ctx, q, j, mp, space, moved, via, now)
	}
	if audit {
		// The quota and the place of the attachments are looked at again, as they are now.
		pl, err := s.spaces.PlanTenantMove(ctx, space, mp.To, mp.Owner)
		switch {
		case errors.Is(err, spaces.ErrMoveSameTenant): // an earlier run moved it: what follows is left
		case err != nil:
			return err
		case pl.Storage.OneWay != nil:
			return pl.Storage.OneWay
		case pl.Quota != nil:
			return pl.Quota
		default:
			if err := pl.Attachments.Refusal(); err != nil {
				return err
			}
		}
	}
	if _, err := s.spaces.MoveToTenant(ctx, mv); err != nil {
		return err
	}
	return s.afterSpaceMoved(ctx, j, p, space, audit)
}

// auditSpaceLost writes, in the transaction of a space's move, the row of the people who lost their place in it
// (space_member_removed, "via": move or merge), in the organisation the space left.
func (s *server) auditSpaceLost(ctx context.Context, q store.Q, j *store.Job, mp tenantJobParams, space string, moved *store.SpaceMoved, via string, now time.Time) error {
	if len(moved.Removed) == 0 {
		return nil
	}
	users := make([]string, len(moved.Removed))
	for i, r := range moved.Removed {
		users[i] = r.ID
	}
	b, err := json.Marshal(auditlog.People(map[string]any{"space": space, "via": via, "to": mp.To}, users))
	if err != nil {
		return err
	}
	return store.InsertAudit(ctx, q, []store.AuditRow{{ID: store.NewAuditID(now), At: now.UTC(), Kind: "space_member_removed", Actor: j.MadeBy, IP: mp.IP,
		Detail: string(b), TenantID: mp.From, Capacity: auditlog.CapacityOf(ctx)}})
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
// they are (so a job taken up again does what is left, and doing a part again
// changes nothing): publishing is turned off (its files taken away by the
// revocation and the sweep that already do that), the webhook is made again for
// the new organisation's address, and the files move to a place the target
// allows. When all is done the space's tenant_move_after row goes.
//
// single says a single move's: it reports its own steps, and a storage move that
// cannot be made is listed with the job, which ends done (the space has moved
// and keeps working where it is). Publishing that could not be turned off is an
// error for both: the job ends failed and the row stays, so the move asked again
// (or the merge) does it. For a merge, a storage move that cannot be made is an
// error too: the source, whose storage target the files may be at, must not be
// merged away before they have left it.
func (s *server) afterSpaceMoved(ctx context.Context, j *store.Job, p *jobs.Progress, space string, single bool) error {
	step := func() {
		if single {
			p.Step(1, 0)
		}
	}
	step() // the rows
	if err := s.spaces.MoveStep(ctx, space, "tenant:publishing"); err != nil {
		return fmt.Errorf("publishing could not be turned off: %w", err)
	}
	if s.pub != nil {
		if _, err := s.pub.TurnOff(ctx, space, s.moveAuthor(ctx, j)); err != nil {
			return fmt.Errorf("publishing could not be turned off: %w", err)
		}
	}
	step()
	s.spaces.RefreshPush(ctx, space)
	step()
	if err := s.spaces.MoveStep(ctx, space, "tenant:after"); err != nil {
		return err
	}
	var serr error
	need, err := s.spaces.StoragePlanAfter(ctx, space)
	switch {
	case err != nil:
		serr = err
	case need.Needed && need.To == "":
		serr = &jobError{"no_storage_target", errors.New("the organization allows no storage place the space could go to; it stays where it is and keeps working")}
	case need.Needed:
		if err := s.spaces.RunMove(ctx, spaces.MoveRequest{SpaceID: space, To: need.To, By: j.MadeBy, ByName: j.MadeByName, Capacity: j.Capacity, Follows: true}, j.ID, nil); err != nil {
			// The job says what people may read; the rest is logged.
			s.log.Warn("moving a space after its organization changed failed", "space", space, "error", gitstore.Scrub(err.Error()))
			f := spaces.MoveFailure(err)
			serr = &jobError{f.Code, f}
		}
	}
	if serr != nil {
		if !single || ctx.Err() != nil {
			return serr
		}
		p.Fail(store.JobFailure{ID: space, Error: errText(serr), Code: jobCode(s, serr)})
	}
	if err := store.AfterMoveDone(ctx, s.opt.Store.Q(), space); err != nil {
		return err
	}
	step()
	return nil
}

// jobError is an error a job lists with a code of its own.
type jobError struct {
	code string
	err  error
}

func (e *jobError) Error() string { return e.err.Error() }
func (e *jobError) Unwrap() error { return e.err }

// jobCode is the code a job lists an error with.
func jobCode(s *server, err error) string {
	if ce := (*jobError)(nil); errors.As(err, &ce) {
		return ce.code
	}
	return codeOf(s, err)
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
	// The target is looked at again, unless the space is in it already (a job
	// taken up again after the rows moved, or a move asked again to finish what
	// follows it: that is still done).
	if t, err := store.SpaceTenantAny(ctx, s.opt.Store.Q(), mp.Space); err == nil && t != mp.To {
		if mp.FollowUp {
			return errors.New("the space has moved since this was asked: nothing was changed")
		}
		if err := s.checkTargetNow(ctx, j, mp); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New(errText(err))
		}
	}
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
	if err := mergeProblem(ctx, q, src, req.Target, ""); err != nil {
		s.answerMoveErr(c, err)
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
	nsp, nbytes, npages, nopen, err := store.TenantCounted(ctx, q, src)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	quota := s.spaces.TenantRoom(ctx, req.Target, nsp, nbytes, npages)
	blocked, err := s.spaces.FindMergeBlockers(ctx, src, req.Target, mergeBlockers)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if req.DryRun {
		blockers := make([]map[string]any, 0, len(blocked.First))
		for _, b := range blocked.First {
			code, msg := errorCodeOf(s, b.Refusal())
			if b.OneWay != nil {
				code = b.OneWay.Reason
			}
			blockers = append(blockers, attachmentsPlan(map[string]any{"space": b.SpaceID, "name": b.Name, "reason": code, "message": msg}, b.TenantAttachments))
		}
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
			"spaces":      map[string]int64{"total": nsp, "bytes": nbytes, "pages": npages, "open": nopen},
			"invitations": counts.Invites, "requests": counts.Requests,
			"quota": quotaResp(quota), "blockers": blockers, "blockerCount": blocked.Count,
			"notCarried": map[string]any{"settings": orEmpty(nc.Settings), "providers": provs, "domains": orEmpty(nc.Domains), "hosts": orEmpty(nc.Hosts),
				"roles": nc.Roles, "storageTargets": nc.Targets},
		})
		return
	}
	if quota != nil {
		s.answerQuota(c, quota)
		return
	}
	if err := blocked.Refusal(); err != nil {
		s.fail(c.w, err)
		return
	}
	params, _ := json.Marshal(tenantJobParams{From: src, To: req.Target, IP: s.auth.ClientAddr(c.r), SrcDisabled: s.opt.Store.TenantDisabled(src)})
	id := store.NewJobID(s.now())
	job, _, err := s.jobs.EnqueueWait(ctx, store.Job{ID: id, TenantID: src, Kind: store.JobTenantMerge, Subject: src, LockKey: "merge:" + src,
		MadeBy: c.user().ID, MadeByName: c.user().Username, Capacity: c.scope.capacity, SiteOnly: true, Params: params, Total: int64(2*counts.Members) + nsp},
		func(q store.Q) error {
			return lockedCheck(ctx, q, src, req.Target, func() error { return mergeProblem(ctx, q, src, req.Target, id) })
		})
	if err != nil {
		s.answerMoveErr(c, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{jobOf(job)})
}

const mergeBatch = 200

// mergeBlockers is how many of the spaces that keep a merge from being made its dry run lists.
const mergeBlockers = 200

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
	// The target is looked at again: it may have been switched off, merged away
	// or put in a merge of its own since this one was asked. Then nothing more is
	// done, and the source is given back as it was: switched on again when an
	// earlier run of this merge (it is taken up again) switched it off.
	if err := s.checkTargetNow(ctx, j, mp); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if mc := (*moveConflict)(nil); errors.As(err, &mc) && !mp.SrcDisabled && j.Attempt > 1 {
			if off, derr := store.TenantDisabledRow(ctx, q, src); derr == nil && off {
				if derr := st.SetTenantDisabled(ctx, src, false, now); derr != nil {
					return errors.Join(err, derr)
				}
			}
		}
		return errors.New(errText(err) + " The merge was not made.")
	}
	if err := s.checkMergeRoomNow(ctx, j, src, dst); err != nil {
		return err
	}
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
	s.rulesSettled()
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
			s.spaces.MembershipChanged(m.UserID)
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
	// Spaces that left the source already (this merge cut short after their rows
	// moved, or an earlier run that failed) have what follows them done first:
	// the list of the source's spaces no longer has them.
	if err := s.finishAfterMoves(ctx, j, p, src); err != nil {
		return err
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
				p.Fail(store.JobFailure{ID: id, Error: errText(err), Code: jobCode(s, err)})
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
	if left, err := store.AfterMovesOf(ctx, q, src, "", 1); err != nil {
		return err
	} else if len(left) > 0 {
		return errors.New("some spaces moved, but what follows their move (publishing turned off, their files moved) could not all be done; the organization is not merged away yet: ask again once they are dealt with (see the failed list)")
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
			var gone store.Removed
			err := st.Tx(ctx, func(tx store.Q) (err error) {
				if gone, err = store.MergedMemberGone(ctx, tx, src, dst, m.UserID, now); err != nil {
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
			s.spaces.MembershipChanged(m.UserID)
			if s.tokens != nil {
				s.tokens.Ended(gone.Tokens)
			}
			if s.oauth != nil {
				s.oauth.Ended(gone.Grants, "the organization was merged into another")
			}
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
		made, err := store.RecycleMergedTenant(ctx, tx, store.NewRowID(now), src, s.tenantName(src), by, j.MadeByName, "merged into "+s.tenantName(dst), now)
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
		if err := store.MoveFeedbackTenant(ctx, tx, src, dst); err != nil {
			return err
		}
		// The files of copies that joining leaves unnamed go with the daily sweep.
		if _, err := store.MoveReportsTenant(ctx, tx, src, dst); err != nil {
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

// finishAfterMoves does what follows the move of each space that left the source
// and still has it to do (tenant_move_after). One that fails is listed; the
// merge then ends failed before the source is merged away.
func (s *server) finishAfterMoves(ctx context.Context, j *store.Job, p *jobs.Progress, src string) error {
	for after := ""; ; {
		ids, err := store.AfterMovesOf(ctx, s.opt.Store.Q(), src, after, mergeBatch)
		if err != nil {
			return err
		}
		for _, id := range ids {
			after = id
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.Item(id)
			if err := s.afterSpaceMoved(ctx, j, p, id, false); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				p.Fail(store.JobFailure{ID: id, Error: errText(err), Code: jobCode(s, err)})
			}
		}
		if len(ids) < mergeBatch {
			return nil
		}
	}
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
