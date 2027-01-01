package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Plans (docs/api.md, "Rules for a tenant"): a plan is a bundle of rules, each
// the same thing as a manual rule for one tenant (settings.Rule: a value, a
// lock or a restriction, and no dates). Every write is the site's
// (site.tenants.manage). A tenant that has a plan has its rules as the lowest
// source of its own; the cached settings answer every check, so nothing here
// is on a request's path.

// MaxPlans is how many plans there may be.
const MaxPlans = 100

type planRefResp struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// planIndex is every plan by id, read once for a request.
type planIndex map[string]planRefResp

// planIndexOf reads the plans, one query.
func (s *server) planIndexOf(ctx context.Context) (planIndex, error) {
	all, err := store.ListPlans(ctx, s.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	return indexPlans(all), nil
}

func indexPlans(all []store.Plan) planIndex {
	idx := make(planIndex, len(all))
	for _, p := range all {
		idx[p.ID] = planRefResp{p.Slug, p.Name}
	}
	return idx
}

// refOf is the plan with that id, nil for none.
func (idx planIndex) refOf(id string) *planRefResp {
	if r, ok := idx[id]; ok {
		return &r
	}
	return nil
}

// planRef is the plan a tenant has, nil for none. idx is the plans of the
// request (planIndexOf); nil reads them here, for a request about one tenant.
func (s *server) planRef(ctx context.Context, tenant string, idx planIndex) (*planRefResp, error) {
	ref, ok := s.opt.Store.TenantRefOf(tenant)
	if !ok || ref.PlanID == "" {
		return nil, nil
	}
	if idx == nil {
		var err error
		if idx, err = s.planIndexOf(ctx); err != nil {
			return nil, err
		}
	}
	return idx.refOf(ref.PlanID), nil
}

// evaluateQuotas looks again at the tenants whose limits moved: their totals, so
// an over-quota notice (and its audit row) does not wait for the next write, and
// every person of each (their own limits are layered on the tenant's rules and
// plan), so that a space becomes read only, or stops being, at once. One read of
// the usage rows in pages of 500 for each tenant.
func (s *server) evaluateQuotas(ctx context.Context, tenants []string) {
	if s.quota == nil {
		return
	}
	for _, id := range tenants {
		if err := s.quota.EvaluateScope(ctx, store.InTenant(id)); err != nil {
			s.log.Warn("could not look at the quotas of a tenant again", "tenant", id, "error", err)
		}
	}
}

// ruleBoundaries is told by the settings' timer that the window of a rule
// started or ended: nobody did it, so the audit entry has no actor, and the
// totals the rule moved are looked at again.
func (s *server) ruleBoundaries(ctx context.Context, bs []settings.Boundary) {
	if s.auth == nil {
		return
	}
	var counted []string
	for _, b := range bs {
		kind := "setting_rule_ended"
		if b.Started {
			kind = "setting_rule_started"
		}
		s.auth.Audit(auth.AuditEvent{Kind: kind, Tenant: b.Tenant,
			Detail: map[string]any{"tenant": b.Tenant, "key": b.Key, "source": string(b.Source), "at": rfc3339(b.At)}})
		if strings.HasPrefix(b.Key, "quota.") {
			counted = append(counted, b.Tenant)
		}
	}
	s.evaluateQuotas(ctx, counted)
}

// --- plans ------------------------------------------------------------------------

type planResp struct {
	Slug        string                   `json:"slug"`
	Name        string                   `json:"name"`
	Description string                   `json:"description"`
	Rules       map[string]settings.Rule `json:"rules"`
	Tenants     int                      `json:"tenants"`
}

func (s *server) toPlan(ctx context.Context, p store.Plan) (planResp, error) {
	rules, err := s.settings.PlanRules(ctx, p.ID)
	if err != nil {
		return planResp{}, err
	}
	return planResp{p.Slug, p.Name, p.Description, rules, s.settings.PlanTenants()[p.ID]}, nil
}

func (s *server) adminListPlans(c *call) {
	all, err := store.ListPlans(c.r.Context(), s.opt.Store.Q())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]planResp, 0, len(all))
	for _, p := range all {
		r, err := s.toPlan(c.r.Context(), p)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		out = append(out, r)
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"plans": out})
}

func (s *server) planBySlug(c *call) (*store.Plan, bool) {
	p, err := store.GetPlanBySlug(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("slug"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such plan.")
		return nil, false
	}
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	return p, true
}

func (s *server) adminGetPlan(c *call) {
	p, ok := s.planBySlug(c)
	if !ok {
		return
	}
	r, err := s.toPlan(c.r.Context(), *p)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, r)
}

// planFields checks the name and description of a plan.
func planFields(name, desc *string) (string, string, bool) {
	var n, d string
	if name != nil {
		var ok bool
		if n, ok = cleanTenantName(*name); !ok {
			return "", "", false
		}
	}
	if desc != nil {
		d = strings.TrimSpace(*desc)
		if len([]rune(d)) > 500 {
			return "", "", false
		}
	}
	return n, d, true
}

func (s *server) adminCreatePlan(c *call) {
	var req struct {
		Slug        string                    `json:"slug"`
		Name        *string                   `json:"name"`
		Description *string                   `json:"description"`
		Rules       map[string]*settings.Rule `json:"rules"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	ctx := c.r.Context()
	name, desc, ok := planFields(req.Name, req.Description)
	if !ok || req.Name == nil || !tenantSlugRE.MatchString(req.Slug) {
		writeError(c.w, http.StatusBadRequest, "invalid", "A plan has a slug (2 to 32 characters of a-z, 0-9 and -), a name (1 to 80 characters) and a description of at most 500.")
		return
	}
	if all, err := store.ListPlans(ctx, s.opt.Store.Q()); err != nil {
		s.fail(c.w, err)
		return
	} else if len(all) >= MaxPlans {
		writeError(c.w, http.StatusConflict, "plan_limit", "There are at most 100 plans.")
		return
	}
	p := store.Plan{ID: page.NewID(s.now()), Slug: req.Slug, Name: name, Description: desc}
	if err := store.InsertPlan(ctx, s.opt.Store.Q(), p); errors.Is(err, store.ErrExists) {
		writeError(c.w, http.StatusConflict, "exists", "That slug is taken.")
		return
	} else if err != nil {
		s.fail(c.w, err)
		return
	}
	if err := s.settings.SetPlanRules(ctx, p.ID, c.user().ID, req.Rules); err != nil {
		// A plan with rules that are not valid is not made.
		_ = store.DeletePlan(ctx, s.opt.Store.Q(), p.ID)
		s.failSetting(c, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "plan_created", Actor: c.user().ID, Tenant: "-", Detail: map[string]any{"plan": p.Slug, "rules": req.Rules, "affected": []string{}}})
	c.w.Header().Set("Location", "/api/admin/plans/"+p.Slug)
	r, err := s.toPlan(ctx, p)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusCreated, r)
}

func (s *server) adminPatchPlan(c *call) {
	var req struct {
		Name        *string                   `json:"name"`
		Description *string                   `json:"description"`
		Rules       map[string]*settings.Rule `json:"rules"`
		// Confirm is change_capabilities' token, when the rules switch a feature
		// off for a tenant on the plan that uses it.
		Confirm string `json:"confirm"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	p, ok := s.planBySlug(c)
	if !ok {
		return
	}
	name, desc, valid := planFields(req.Name, req.Description)
	if !valid || req.Name != nil && name == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A plan's name is 1 to 80 characters and its description at most 500.")
		return
	}
	ctx := c.r.Context()
	before, err := s.settings.PlanRules(ctx, p.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if len(req.Rules) > 0 && !s.planGate(c, p.ID, req.Rules, false, "", s.settings.TenantsOfPlan(p.ID), req.Confirm) {
		return
	}
	// The keys given are set; a key with null leaves the plan.
	if err := s.settings.SetPlanRules(ctx, p.ID, c.user().ID, req.Rules); err != nil {
		s.failSetting(c, err)
		return
	}
	s.rulesSettled()
	if req.Name != nil {
		p.Name = name
	}
	if req.Description != nil {
		p.Description = desc
	}
	if err := store.UpdatePlan(ctx, s.opt.Store.Q(), *p); err != nil {
		s.fail(c.w, err)
		return
	}
	after, err := s.settings.PlanRules(ctx, p.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	from, to := map[string]any{}, map[string]any{}
	for k := range req.Rules {
		from[k], to[k] = nilIfMissing(before, k), nilIfMissing(after, k)
	}
	affected := s.settings.TenantsOfPlan(p.ID)
	s.audit(c, auth.AuditEvent{Kind: "plan_changed", Actor: c.user().ID, Tenant: "-", Detail: map[string]any{"plan": p.Slug, "rules": req.Rules, "from": from, "to": to, "affected": affected}})
	s.evaluateQuotas(ctx, affected)
	r, err := s.toPlan(ctx, *p)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// A rule that turns signin.ssoOnly on is not refused for the tenants without an emergency account: the answer
	// names them (their administrators are warned in their console).
	unc, err := s.settings.UncoveredBy(ctx, p.ID, "", settings.TurnsSSOOnlyOn(req.Rules))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		planResp
		Affected         []string           `json:"affected"`
		SSOOnlyUncovered settings.Uncovered `json:"ssoOnlyUncovered"`
	}{r, affected, unc})
}

func nilIfMissing(m map[string]settings.Rule, k string) any {
	if r, ok := m[k]; ok {
		return r
	}
	return nil
}

func (s *server) adminDeletePlan(c *call) {
	p, ok := s.planBySlug(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	if n := s.settings.PlanTenants()[p.ID]; n > 0 {
		writeJSON(c.w, http.StatusConflict, struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Tenants int    `json:"tenants"`
			Request string `json:"request,omitempty"`
		}{"plan_in_use", "Tenants use this plan; give them another first.", n, localapi.RequestNumber(c.w)})
		return
	}
	rules, _ := s.settings.PlanRules(ctx, p.ID)
	if err := store.DeletePlan(ctx, s.opt.Store.Q(), p.ID); err != nil {
		s.fail(c.w, err)
		return
	}
	s.settings.ForgetPlan()
	s.audit(c, auth.AuditEvent{Kind: "plan_deleted", Actor: c.user().ID, Tenant: "-", Detail: map[string]any{"plan": p.Slug, "rules": rules, "affected": []string{}}})
	c.w.WriteHeader(http.StatusNoContent)
}

// adminPutTenantPlan gives a tenant a plan, or none, and clears every manual
// rule of the tenant, dated or not, which were adjustments to the old plan
// (billing's stay). The answer lists what it cleared.
func (s *server) adminPutTenantPlan(c *call) {
	var req struct {
		Plan    *string `json:"plan"`
		Confirm string  `json:"confirm"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	t, ok := s.visibleTenant(c)
	if !ok {
		return
	}
	if err := settings.FollowsSite(t.ID); err != nil {
		s.failSetting(c, err)
		return
	}
	ctx := c.r.Context()
	var plan *store.Plan
	if req.Plan != nil {
		p, err := store.GetPlanBySlug(ctx, s.opt.Store.Q(), *req.Plan)
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusBadRequest, "invalid", "There is no plan "+*req.Plan+".")
			return
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		plan = p
	}
	before, err := s.planRef(ctx, t.ID, nil)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	id := ""
	if plan != nil {
		id = plan.ID
	}
	// A plan without a feature the tenant uses (or the manual rule that held it
	// on, which the change clears) needs the confirmation.
	if !s.planGate(c, id, nil, true, t.ID, []string{t.ID}, req.Confirm) {
		return
	}
	cleared, err := s.settings.SetTenantPlan(ctx, t.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		tenantNotFound(c)
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.rulesSettled()
	var from, to any
	if before != nil {
		from = before.Slug
	}
	if plan != nil {
		to = plan.Slug
	}
	s.audit(c, auth.AuditEvent{Kind: "tenant_plan_changed", Actor: c.user().ID, Tenant: t.ID, Detail: map[string]any{"tenant": t.ID, "from": from, "to": to, "cleared": cleared}})
	s.evaluateQuotas(ctx, []string{t.ID})
	ref, err := s.planRef(ctx, t.ID, nil)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// A plan whose rules turn signin.ssoOnly on is given even to a tenant without an emergency account: the answer
	// says so.
	turns := false
	if id != "" {
		rules, err := s.settings.PlanRules(ctx, id)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if r, ok := rules[settings.SigninSSOOnly]; ok {
			turns = settings.TurnsSSOOnlyOn(map[string]*settings.Rule{settings.SigninSSOOnly: &r})
		}
	}
	unc, err := s.settings.UncoveredBy(ctx, "", t.ID, turns)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"plan": ref, "cleared": cleared, "ssoOnlyUncovered": unc})
}
