package settings

import (
	"context"
	"math"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/store"
)

// anyOn is MayBeOn's answer for one key: current while the generations it
// was worked out at are, and before next (Unix milliseconds; math.MaxInt64:
// no window of a rule ends or starts).
type anyOn struct {
	site, plan, rules uint64
	next              int64
	on                bool
}

// MayBeOn says whether a feature (a boolean setting a tenant has, or an access
// setting, which is on while it is not "off") can be on for anybody: the site's own value is on; or a tenant that follows the site
// may switch it on (off but allowed); or a rule for a tenant (the site's,
// billing's, or its plan's) gives it on, or lets the tenant switch it on.
// While it is false, the feature is off for every tenant and no tenant's
// administrator can change that.
//
// It is worked out over every rule of the key once, and kept until a write of
// the site's layer, of a plan's rules, of a tenant's settings or plan (here or
// in another process, seen through settings_rev), or the start or end of a
// window of one of those rules: warm, a request reads three counters and one
// pointer, with no lock and no query.
func (s *Service) MayBeOn(ctx context.Context, key string) (bool, error) {
	d, ok := s.byK[key]
	if !ok || (d.Kind != Bool && !d.isAccess()) || !d.PerTenant() {
		return false, &Error{Code: CodeNotFound, Msg: "no such feature"}
	}
	v, ok := s.anyOn.Load(key)
	if !ok {
		v, _ = s.anyOn.LoadOrStore(key, new(atomic.Pointer[anyOn]))
	}
	slot := v.(*atomic.Pointer[anyOn])
	now := s.now()
	s.checkRev(ctx, now)
	// Read before the database, as in snapshotOf: a write that commits while
	// this computes moves one of them after its commit.
	site, plan, rules := s.siteGen.Load(), s.planGen.Load(), s.ruleGen.Load()
	if p := slot.Load(); p != nil && p.site == site && p.plan == plan && p.rules == rules && now.UnixMilli() < p.next {
		return p.on, nil
	}
	on, next, err := s.mayBeOn(ctx, d, now)
	if err != nil {
		return false, err
	}
	slot.Store(&anyOn{site: site, plan: plan, rules: rules, next: next, on: on})
	return on, nil
}

// mayBeOn works MayBeOn out from the rows.
func (s *Service) mayBeOn(ctx context.Context, d *Def, now time.Time) (bool, int64, error) {
	sp, err := s.snapshotOf(ctx, "")
	if err != nil {
		return false, 0, err
	}
	// possible: the value in effect is on, or the tenant's layer may hold on.
	possible := func(e *Effective) bool {
		if d.IsOn(e.Value) {
			return true
		}
		if d.Kind == Bool {
			return e.Above.AllowsOver(d, true, e.Floor)
		}
		return e.Above.AllowsOver(d, MachineRead, e.Floor) || e.Above.AllowsOver(d, MachineWrite, e.Floor)
	}
	site := sp.m[d.Key]
	if d.IsOn(site.Value) || possible(sp.follow[d.Key]) {
		return true, math.MaxInt64, nil
	}
	if site.Site.Lower.Mode == Lock {
		return false, math.MaxInt64, nil // the site's lock over everyone beats every rule
	}
	if s.onCompute != nil {
		s.onCompute("") // the rules of every tenant are read
	}
	q := s.st.Q()
	rows, err := store.LayeredOfKey(ctx, q, store.LayeredSite, d.Key)
	if err != nil {
		return false, 0, err
	}
	ps, err := s.planRows(ctx)
	if err != nil {
		return false, 0, err
	}
	// The site's rules for each tenant that still exists: manual, then billing.
	byTenant := map[string]*[2]*store.LayeredRow{}
	for i := range rows {
		r := &rows[i]
		if r.LayerID == "" || r.LayerID == store.DefaultTenantID {
			continue // the site's own row, or a stray one for the default organisation, which follows the site
		}
		if _, ok := s.st.TenantRefOf(r.LayerID); !ok {
			continue
		}
		p := byTenant[r.LayerID]
		if p == nil {
			p = &[2]*store.LayeredRow{}
			byTenant[r.LayerID] = p
		}
		switch sourceOf(r) {
		case store.SourceManual:
			p[0] = r
		case store.SourceBilling:
			p[1] = r
		}
	}
	on, next := false, int64(math.MaxInt64)
	eval := func(rs ...*store.LayeredRow) error {
		views := make([]*RuleView, 0, len(rs))
		for _, r := range rs {
			rv, err := ruleView(d, r)
			if err != nil {
				return err
			}
			views = append(views, rv)
		}
		e, nx := tenantEffective(d, site.Site, views, nil, now)
		on = on || possible(e)
		next = min(next, nx)
		return nil
	}
	// A plan counts through the tenants that have it; one with rules of its own
	// for the key counts with them, the plan's rule under them.
	plans := map[string]bool{}
	for _, id := range s.st.TenantIDs() {
		ref, ok := s.st.TenantRefOf(id)
		if !ok || id == store.DefaultTenantID {
			continue // the default organisation follows the site, which is counted above
		}
		pr := ps.rows[ref.PlanID][d.Key] // nil for no plan, or no rule of the plan for the key
		if mr := byTenant[id]; mr != nil {
			if err := eval(mr[0], mr[1], pr); err != nil {
				return false, 0, err
			}
			continue
		}
		if pr != nil && !plans[ref.PlanID] {
			plans[ref.PlanID] = true
			if err := eval(pr); err != nil {
				return false, 0, err
			}
		}
	}
	return on, next, nil
}
