package settings

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/store"
)

// A tenant's settings come from these rows per key, each optional:
//
//   - the site's row (layer site, layer_id ""): the site's value and lower for
//     everyone;
//   - the site's rules for this tenant (layer site, layer_id the tenant): at
//     most one per source, manual, billing, and the tenant's plan's (layer plan);
//     each may have a window. ruleOf picks the one in effect now: the first
//     active one, in that order. A whole rule replaces the one below it;
//   - the tenant's row (layer tenant): its own value and lower.
//
// Strongest first: the site's lock over everyone > the rule in effect for the
// tenant (a lock forces its value, a restriction bounds the tenant's) > the
// tenant's value > the rule's value > the site's value. The value in effect is
// then held to the restriction the tenant's layer meets (Lower.Nearest), so
// "at most 10" for a tenant is at most 10 whatever the site's value is.

// ruleView is a rule from its row; nil when the row holds neither a value nor a
// lower.
func ruleView(d *Def, r *store.LayeredRow) (*RuleView, error) {
	if r == nil || (r.Value == "" && r.Lower == "") {
		return nil, nil
	}
	rv := &RuleView{Source: Source(sourceOf(r)), SetBy: r.SetBy}
	rv.From, rv.Until = r.Starts, r.Ends
	if r.Value != "" {
		v, err := decode(r.Value)
		if err != nil {
			return nil, err
		}
		if d.Kind != Doc && v != nil {
			if nv, err := d.Value(v); err == nil {
				v = nv
			}
		}
		rv.Value = v
	}
	if r.Lower != "" {
		var l Lower
		if err := json.Unmarshal([]byte(r.Lower), &l); err != nil {
			return nil, err
		}
		if l.Mode != Allow {
			l.Note = r.Note
		}
		rv.Lower = &l
	}
	return rv, nil
}

func sourceOf(r *store.LayeredRow) string {
	if r.Source == "" {
		return store.SourceManual
	}
	return r.Source
}

// ruleOf marks, among a tenant's rules for one key in the order manual,
// billing, plan, the one in effect at now (the first whose window holds now,
// InEffect unless the site's lock over everyone beats it) and the one under it
// (Underlying), and answers the earliest start or end of a window after now in
// Unix milliseconds (math.MaxInt64 when none). The views are copied.
func ruleOf(rules []*RuleView, siteLocked bool, now time.Time) (out []RuleView, chosen *RuleView, next int64) {
	next = math.MaxInt64
	out = make([]RuleView, 0, len(rules))
	for _, r := range rules {
		if r != nil {
			out = append(out, *r)
		}
	}
	seen := 0
	for i := range out {
		r := &out[i]
		r.InEffect, r.Underlying = false, false
		for _, b := range [2]time.Time{r.From, r.Until} {
			if !b.IsZero() && b.After(now) && b.UnixMilli() < next {
				next = b.UnixMilli()
			}
		}
		if !r.active(now) {
			continue
		}
		switch seen {
		case 0:
			r.InEffect, chosen = !siteLocked, r
		case 1:
			r.Underlying = true
		}
		seen++
	}
	return out, chosen, next
}

func tenantViewOf(d *Def, r *store.LayeredRow) (*TenantView, error) {
	tv := &TenantView{InEffect: true}
	if r == nil || !d.Has(Tenant) {
		return tv, nil
	}
	if r.Value != "" {
		v, err := decode(r.Value)
		if err != nil {
			return nil, err
		}
		if d.Kind != Doc && v != nil {
			if nv, err := d.Value(v); err == nil {
				v = nv
			}
		}
		tv.Value = v
	}
	if r.Lower != "" {
		var l Lower
		if err := json.Unmarshal([]byte(r.Lower), &l); err != nil {
			return nil, err
		}
		if l.Mode != Allow {
			l.Note = r.Note
		}
		tv.Lower = &l
	}
	return tv, nil
}

// rulesByKey groups the site's rules for one tenant by key: the manual rule at
// index 0, the billing rule at index 1.
func rulesByKey(rows []store.LayeredRow) map[string]*[2]*store.LayeredRow {
	m := make(map[string]*[2]*store.LayeredRow, len(rows))
	for i := range rows {
		r := &rows[i]
		p := m[r.Key]
		if p == nil {
			p = &[2]*store.LayeredRow{}
			m[r.Key] = p
		}
		switch sourceOf(r) {
		case store.SourceManual:
			p[0] = r
		case store.SourceBilling:
			p[1] = r
		}
	}
	return m
}

// computeTenant reads the tenant's rows over the site's snapshot and the
// tenant's plan. A setting the tenant has no row of, and the site no rule for
// it, is the entry the site's snapshot computed for every such tenant; a tenant
// with no rows at all shares the site's map, or its plan's. It also answers
// the earliest start or end of a window after now (Unix milliseconds).
func (s *Service) computeTenant(ctx context.Context, tenant string, now time.Time) (map[string]*Effective, int64, error) {
	sp, err := s.snapshotOf(ctx, "")
	if err != nil {
		return nil, 0, err
	}
	q := s.st.Q()
	ruleRows, err := store.ListLayered(ctx, q, string(Site), tenant)
	if err != nil {
		return nil, 0, err
	}
	ownRows, err := store.ListLayered(ctx, q, string(Tenant), tenant)
	if err != nil {
		return nil, 0, err
	}
	var plan map[string]*store.LayeredRow
	var planID string
	var planGen uint64
	if ref, ok := s.st.TenantRefOf(tenant); ok && ref.PlanID != "" {
		ps, err := s.planRows(ctx)
		if err != nil {
			return nil, 0, err
		}
		planID, plan, planGen = ref.PlanID, ps.rows[ref.PlanID], ps.gen
		if s.afterPlanRows != nil {
			s.afterPlanRows()
		}
	}
	if len(ruleRows) == 0 && len(ownRows) == 0 {
		if len(plan) == 0 {
			return sp.all, math.MaxInt64, nil
		}
		m, err := s.sharedPlan(ctx, sp, planID, planGen, plan, now)
		return m, math.MaxInt64, err
	}
	rules, own := rulesByKey(ruleRows), rowsByKey(ownRows)
	out := make(map[string]*Effective, len(s.defs))
	next := int64(math.MaxInt64)
	for _, d := range s.defs {
		if !d.PerTenant() {
			out[d.Key] = sp.m[d.Key]
			continue
		}
		mr, pr, tr := rules[d.Key], plan[d.Key], own[d.Key]
		if mr == nil && pr == nil && (tr == nil || !d.Has(Tenant)) {
			out[d.Key] = sp.follow[d.Key]
			continue
		}
		var views []*RuleView
		if mr != nil {
			for _, r := range mr {
				v, err := ruleView(d, r)
				if err != nil {
					return nil, 0, err
				}
				views = append(views, v)
			}
		}
		pv, err := ruleView(d, pr)
		if err != nil {
			return nil, 0, err
		}
		views = append(views, pv)
		tv, err := tenantViewOf(d, tr)
		if err != nil {
			return nil, 0, err
		}
		e, nx := tenantEffective(d, sp.m[d.Key].Site, views, tv, now)
		out[d.Key] = e
		next = min(next, nx)
	}
	return out, next, nil
}

// sharedPlan is the map of every tenant that has the plan and no rows of its
// own: built once for the site's snapshot and the plan's generation. gen is
// the generation the rows plan were read at (planSnapshot.gen), not the one
// now: a plan written since then must not find its old rows under its new
// generation.
func (s *Service) sharedPlan(ctx context.Context, sp *snapshot, planID string, gen uint64, plan map[string]*store.LayeredRow, now time.Time) (map[string]*Effective, error) {
	if v, ok := sp.plans.Load(planID); ok && v.(*sharedPlanMap).gen == gen {
		return v.(*sharedPlanMap).m, nil
	}
	out := make(map[string]*Effective, len(s.defs))
	for _, d := range s.defs {
		pr := plan[d.Key]
		if !d.PerTenant() || pr == nil {
			out[d.Key] = sp.all[d.Key]
			continue
		}
		pv, err := ruleView(d, pr)
		if err != nil {
			return nil, err
		}
		out[d.Key], _ = tenantEffective(d, sp.m[d.Key].Site, []*RuleView{pv}, nil, now)
	}
	sp.plans.Store(planID, &sharedPlanMap{gen: gen, m: out})
	return out, nil
}

type sharedPlanMap struct {
	gen uint64
	m   map[string]*Effective
}

// tenantEffective is a setting as a tenant sees it, from the site's layer, the
// rules for the tenant (manual, billing, plan; nil entries are none) and the
// tenant's own layer (nil when it has no row). It also answers the earliest
// start or end of a rule's window after now, in Unix milliseconds.
func tenantEffective(d *Def, site SiteView, rules []*RuleView, tv *TenantView, now time.Time) (*Effective, int64) {
	if tv == nil {
		tv = &TenantView{InEffect: true}
	}
	if d.TenantDefault != nil {
		// The site's own value governs its own people only: it holds no tenant.
		site.Value, site.Lower = d.TenantDefault, Lower{Mode: Allow}
	}
	e := &Effective{Def: d, Site: site, Value: site.Value, Above: site.Lower, Source: Site, Tenant: tv}
	views, chosen, next := ruleOf(rules, site.Lower.Mode == Lock, now)
	if len(views) > 0 {
		tv.Rules = views
		if next != math.MaxInt64 {
			tv.Next = time.UnixMilli(next).UTC()
		}
	}
	if chosen != nil {
		tv.SiteRule = chosen
		tv.SiteLocked = chosen.Lower != nil && chosen.Lower.Mode == Lock
	}
	// The one place that says what the tenant's layer is held to and sits on:
	// the read, the write check and the count of affected tenants all use it.
	e.Above, e.Floor, e.ByRule = d.heldTo(site, chosen)
	e.Value = e.Floor
	if tv.Value != nil {
		tv.InEffect = e.Above.AllowsOver(d, tv.Value, e.Floor)
		if tv.InEffect {
			e.Value, e.Source = tv.Value, Tenant
		}
	}
	// A restriction bounds the value in effect too: the site's value (or its
	// value for the tenant) outside it gives way to the nearest it allows.
	e.Value = e.Above.Nearest(d, e.Value)
	// The two lists of apps are read together: what is in effect, and what a
	// lock writes down, is what both leave.
	if d.Key == ThirdPartyApps && tv.Value != nil && tv.InEffect {
		e.Value = appsTogether(e.Floor, e.Value)
	}
	e.Below = e.Above
	if tv.Lower != nil && e.Above.Mode != Lock {
		e.Below = e.Above.Combine(d, *tv.Lower)
	}
	switch {
	case e.Above.Mode == Lock:
		e.LockedBy = Site
	case e.Below.Mode == Lock:
		e.LockedBy = Tenant
	}
	return e, next
}

// TenantResult is what SetTenant did besides writing.
type TenantResult struct {
	// UndatedReplaced is true when a dated manual rule replaced an undated one of
	// the same key: there is one manual rule per tenant and key, so when the
	// window ends the value is not the undated one but what is below it
	// (billing, the plan, the site).
	UndatedReplaced bool
}

// SetTenant changes a tenant's layer, or the site's rule for the tenant.
func (s *Service) SetTenant(ctx context.Context, tenant, key string, ch Change) error {
	_, err := s.SetTenantResult(ctx, tenant, key, ch)
	return err
}

// ruleRow checks a rule and makes its row of the layer, layer id and source.
func (s *Service) ruleRow(ctx context.Context, d *Def, layer, layerID, tenant, source, by string, r *Rule) (*store.LayeredRow, error) {
	if err := d.refuseGeneric(); err != nil {
		return nil, err
	}
	row := &store.LayeredRow{Layer: layer, LayerID: layerID, Key: d.Key, Source: source, SetBy: by, Updated: s.now()}
	if r == nil {
		return row, nil
	}
	if !r.From.IsZero() && !r.Until.IsZero() && !r.Until.After(r.From) {
		return nil, bad("%s: until is not after from", d.Key)
	}
	if !r.Until.IsZero() && !r.Until.After(s.now()) {
		return nil, &Error{Code: CodeUntilPast, Msg: "The rule for " + d.Key + " ends at " + r.Until.UTC().Format(time.RFC3339) +
			", which has already passed: give a later until, or none."}
	}
	row.Starts, row.Ends = r.From.UTC(), r.Until.UTC()
	if r.Value != nil {
		check := s.check
		if layer == store.LayeredPlan {
			// A plan is no tenant's: its value is checked for each tenant on it
			// (checkPlanFor), never as the site's.
			check = s.checkShape
		}
		v, err := check(ctx, d, tenant, r.Value)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		row.Value = string(raw)
	}
	if r.Lower != nil {
		l, err := d.CheckLower(*r.Lower)
		if err != nil {
			return nil, err
		}
		note, set, err := noteOf(r.Lower)
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(l)
		row.Lower = string(raw)
		row.Note, row.NoteSet = note, set
	} else {
		// A rule without a lower has no note to show.
		row.NoteSet = true
	}
	return row, nil
}

// SetTenantResult is SetTenant with what else it did.
//
// The tenant's layer is held to Effective.Above: locked is setting_locked (for
// a site administrator too: lift the lock first), a value or rule outside it is
// setting_restricted. The site's rule for the tenant (Change.SiteRule, or its
// short form SiteLock) is a site administrator's only, and is not held to the
// site's lower for tenants: it is the site's own choice for that tenant. It is
// the tenant's manual rule: the rules of billing and of the plan are not
// changed here. A setting with no tenant layer (ForTenant) has only the rule; a
// value given for it is the site's value for that tenant.
func (s *Service) SetTenantResult(ctx context.Context, tenant, key string, ch Change) (TenantResult, error) {
	res, _, err := s.setTenant(ctx, tenant, key, ch, false)
	return res, err
}

// setTenant is SetTenantResult, or with preview the inputs of the tenant's value
// as the change would leave them, instead of the write (TenantSwitchesOff).
func (s *Service) setTenant(ctx context.Context, tenant, key string, ch Change, preview bool) (TenantResult, *inputs, error) {
	var res TenantResult
	if err := FollowsSite(tenant); err != nil {
		return res, nil, err
	}
	d, ok := s.byK[key]
	if !ok || !d.PerTenant() {
		return res, nil, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	if err := d.refuseGeneric(); err != nil {
		return res, nil, err
	}
	eff, err := s.Get(ctx, tenant, key)
	if err != nil {
		return res, nil, err
	}
	// The manual rule now, and the rules as they are.
	var cur *Rule
	var others []*RuleView
	if eff.Tenant != nil {
		for i := range eff.Tenant.Rules {
			rv := &eff.Tenant.Rules[i]
			if rv.Source == FromManual {
				r := rv.Rule
				cur = &r
			} else {
				others = append(others, rv)
			}
		}
	}
	if (ch.HasSiteLock || ch.HasSiteRule) && !ch.Site {
		return res, nil, &Error{Code: CodeLocked, Msg: key + ": only the site's administrators set a rule for a tenant"}
	}
	if ch.HasSiteLock && ch.HasSiteRule {
		return res, nil, bad("%s: give siteRule or siteLock, not both", key)
	}
	siteOnly := !d.Has(Tenant)
	if siteOnly {
		if !ch.Site {
			return res, nil, &Error{Code: CodeLocked, Msg: key + " is the site's: only its administrators set it for a tenant"}
		}
		if ch.HasLower {
			return res, nil, bad("%s has no tenant layer: give the rule for the tenant as siteRule", key)
		}
	}
	// siteLock is the short form of a rule: true locks the value given, or
	// without one the value in effect now (the tenant's own, the rule's, or
	// the site's as a restriction bounds it), so a lock never changes what the
	// tenant sees; false removes the manual rule. Without a tenant layer a value
	// is the site's value for the tenant.
	if ch.HasSiteLock {
		ch.HasSiteRule = true
		ch.SiteRule = nil
		if ch.SiteLock {
			r := &Rule{Lower: &Lower{Mode: Lock}, Value: eff.Value}
			if ch.HasValue {
				r.Value, ch.HasValue, ch.Value = ch.Value, false, nil
			}
			ch.SiteRule = r
		}
	}
	if siteOnly && ch.HasValue {
		r := &Rule{Value: ch.Value}
		if ch.HasSiteRule && ch.SiteRule != nil {
			r.Lower, r.From, r.Until = ch.SiteRule.Lower, ch.SiteRule.From, ch.SiteRule.Until
		} else if cur != nil {
			r.Lower, r.From, r.Until = cur.Lower, cur.From, cur.Until
		}
		ch.HasSiteRule, ch.SiteRule, ch.HasValue, ch.Value = true, r, false, nil
	}
	if !ch.Site && eff.Tenant != nil && eff.Tenant.SiteLocked && eff.Tenant.SiteRule.InEffect {
		return res, nil, &Error{Code: CodeLocked, Msg: key + " is locked for this tenant by the site's administrators"}
	}

	// The site's manual rule for the tenant.
	var ruleRow *store.LayeredRow
	if ch.HasSiteRule {
		if ruleRow, err = s.ruleRow(ctx, d, store.LayeredSite, tenant, tenant, store.SourceManual, ch.By, ch.SiteRule); err != nil {
			return res, nil, err
		}
	}

	// The tenant's own layer, held to the rule above it as it will be.
	above := eff.Above
	// aboveValue is the value the tenant's layer sits on (the site's, or its
	// rule's for the tenant): what a tighten rule holds a value to.
	aboveValue := eff.Floor
	if ch.HasSiteRule {
		var nv *RuleView
		if ruleRow.Value != "" || ruleRow.Lower != "" {
			if nv, err = ruleView(d, ruleRow); err != nil {
				return res, nil, err
			}
		}
		views := append([]*RuleView{nv}, others...)
		e, _ := tenantEffective(d, eff.Site, views, nil, s.now())
		above, aboveValue = e.Above, e.Floor
		// The rule's value is held to the restriction it sets for the tenant.
		if nv != nil && nv.Value != nil {
			lim := above
			if nv.Lower != nil {
				lim = *nv.Lower
			}
			if err := aboveMax(d, lim, nv.Value); err != nil {
				return res, nil, err
			}
		}
	}
	var rawValue, rawLower, rowNote string
	var rowNoteSet bool
	if ch.HasValue && ch.Value != nil {
		if above.Mode == Lock {
			return res, nil, &Error{Code: CodeLocked, Msg: key + " is locked by the site's administrators"}
		}
		val, err := s.checkShape(ctx, d, tenant, ch.Value)
		if err != nil {
			return res, nil, err
		}
		if v, _ := val.(string); d.OwnChoices != nil && !slices.Contains(d.OwnChoices, v) {
			return res, nil, &Error{Code: CodeRestricted, Msg: key + ": an organization sets " + strings.Join(d.OwnChoices, " or ") + ", or nothing"}
		}
		if val, err = s.checkBound(ctx, d, tenant, val); err != nil {
			return res, nil, err
		}
		if !above.AllowsOver(d, val, aboveValue) {
			return res, nil, &Error{Code: CodeRestricted, Msg: key + ": " + describe(d, above)}
		}
		if d.Key == ThirdPartyApps {
			// New is what the document it was made from does not have; one that is not the
			// organization's any more is refused as such in the write (checkBase).
			own := ch.Base
			if !ch.HasBase && eff.Tenant != nil {
				own = eff.Tenant.Value
			}
			if err := addsNoRefusedApp(aboveValue, own, val); err != nil {
				return res, nil, err
			}
		}
		raw, err := json.Marshal(val)
		if err != nil {
			return res, nil, err
		}
		rawValue = string(raw)
	}
	if ch.HasLower && ch.Lower != nil {
		l, err := d.CheckLower(*ch.Lower)
		if err != nil {
			return res, nil, err
		}
		if above.Mode == Lock && l.Mode != Lock {
			return res, nil, &Error{Code: CodeLocked, Msg: key + " is locked by the site's administrators"}
		}
		if !l.Tightens(d, above) {
			return res, nil, &Error{Code: CodeRestricted, Msg: key + ": the tenant's rule must be at least as strict as the site's"}
		}
		if rowNote, rowNoteSet, err = noteOf(ch.Lower); err != nil {
			return res, nil, err
		}
		raw, _ := json.Marshal(l)
		rawLower = string(raw)
	} else if ch.HasLower {
		rowNote, rowNoteSet = "", true
	}

	if preview {
		views := make([]*RuleView, 0, 3)
		if ruleRow != nil {
			var nv *RuleView
			if ruleRow.Value != "" || ruleRow.Lower != "" {
				if nv, err = ruleView(d, ruleRow); err != nil {
					return res, nil, err
				}
			}
			views = append(append(views, nv), others...)
		} else if eff.Tenant != nil {
			for i := range eff.Tenant.Rules {
				r := eff.Tenant.Rules[i]
				views = append(views, &r)
			}
		}
		var tv *TenantView
		if d.Has(Tenant) && eff.Tenant != nil {
			tv = &TenantView{InEffect: true, Value: eff.Tenant.Value, Lower: eff.Tenant.Lower}
			if ch.HasValue {
				tv.Value = nil
				if rawValue != "" {
					if tv.Value, err = decode(rawValue); err != nil {
						return res, nil, err
					}
					if nv, err := d.Value(tv.Value); err == nil {
						tv.Value = nv
					}
				}
			}
			if ch.HasLower {
				tv.Lower = nil
				if rawLower != "" {
					var l Lower
					if err := json.Unmarshal([]byte(rawLower), &l); err != nil {
						return res, nil, err
					}
					tv.Lower = &l
				}
			}
		}
		return res, &inputs{site: eff.Site, rules: views, own: tv}, nil
	}
	err = s.write(ctx, func(q store.Q) error {
		if s.beforeTenantWrite != nil && !ch.Site {
			s.beforeTenantWrite()
		}
		// What the binding checks of a value that stands in the same transaction as its write
		// (the tenant's lock is taken there): the tenant's own value, and the value of the
		// site's rule for it.
		if b, ok := s.binding(key); ok && b.InTenantWrite != nil {
			for _, raw := range []string{rawValue, ruleValue(ruleRow)} {
				if raw == "" {
					continue
				}
				v, err := decode(raw)
				if err != nil {
					return err
				}
				if err := b.InTenantWrite(ctx, q, tenant, v); err != nil {
					return err
				}
			}
		}
		if ch.HasBase {
			if err := s.checkBase(ctx, q, d, tenant, ch.Base); err != nil {
				return err
			}
		}
		if ch.HasValue || ch.HasLower {
			// The tenant's row and the site's rule are separate rows: a write of
			// one never changes the other, whatever the cache said.
			if err := store.PutLayeredFields(ctx, q, store.LayeredRow{Layer: string(Tenant), LayerID: tenant, Key: key,
				Value: rawValue, Lower: rawLower, SetBy: ch.By, Updated: s.now(), Note: rowNote, NoteSet: rowNoteSet}, ch.HasValue, ch.HasLower); err != nil {
				return err
			}
		}
		if ruleRow != nil {
			if ruleRow.Value == "" && ruleRow.Lower == "" {
				// No rule: no row, as for a tenant the site never had one for.
				return store.DeleteLayered(ctx, q, string(Site), tenant, key, store.SourceManual)
			}
			if !ruleRow.Starts.IsZero() || !ruleRow.Ends.IsZero() {
				old, err := store.GetLayered(ctx, q, string(Site), tenant, key, store.SourceManual)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				res.UndatedReplaced = err == nil && old.Starts.IsZero() && old.Ends.IsZero()
			}
			return store.PutLayered(ctx, q, *ruleRow)
		}
		return nil
	})
	s.InvalidateTenant(tenant)
	if ruleRow != nil {
		s.rearm(ctx)
	}
	return res, nil, err
}

// ruleValue is the stored value of a rule's row ("" for none).
func ruleValue(r *store.LayeredRow) string {
	if r == nil {
		return ""
	}
	return r.Value
}
