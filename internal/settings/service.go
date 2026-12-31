package settings

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"petalbook.app/server/internal/store"
)

// SiteBinding lets a setting's site value live somewhere else than
// layered_settings: the daily text's switches are in its own record, and
// "the same record" is what keeps /api/admin/daily and this API one thing. Its
// Lower still lives here.
type SiteBinding struct {
	// Get reads the site value; Set writes it (inside the transaction q). Both
	// nil: the value is stored in layered_settings as usual, and the binding
	// only checks it (Check) and follows it (After).
	Get func(ctx context.Context, q store.Q) (any, error)
	Set func(ctx context.Context, q store.Q, v any) error
	// After runs inside the transaction of a change of the site's value, once
	// the value is written: old is the value in effect before, new the one
	// written (nil for a limit that was set to none). The code that keeps
	// something in step with a setting (the storage policy's "since", a secret
	// that belongs to a provider) does it here, in the same transaction.
	After func(ctx context.Context, q store.Q, old, new any) error
	// Check validates a value of any layer beyond its shape; it may read the
	// database. tenant is the layer's tenant ("" for the site).
	Check func(ctx context.Context, tenant string, v any) (any, error)
	// InTenantWrite runs inside the transaction of a write of a tenant's own value or of
	// the site's rule for the tenant, before the row is written, for each value the write
	// sets (v, as the setting's kind decodes it). A check that must hold under a lock the
	// write holds too (a count of other rows) belongs here, not in Check, which reads
	// before the transaction. It never reads the settings.
	InTenantWrite func(ctx context.Context, q store.Q, tenant string, v any) error
	// ReadOnly, when it returns true, makes the site value one a flag set: it
	// cannot be written (409 conflict).
	ReadOnly func() bool
	// Lock, when set, is held across a site write's Check, the write and the
	// drop of the cache. Settings whose checks look at each other share one, so
	// that two writes, each fine alone, cannot both pass checks the other
	// would fail (the sign-in policy's lockout checks).
	Lock *sync.Mutex
}

// Service reads and writes the layered settings.
type Service struct {
	st   *store.Store
	defs []*Def
	byK  map[string]*Def
	bmu  sync.RWMutex // the bindings are set while the servers of one store start, and read at any time
	bind map[string]SiteBinding
	// clock is the time, held atomically: tests set it (SetClock) while a
	// background reader of the settings may be running.
	clock atomic.Pointer[func() time.Time]

	// guard is the check of a billing rule that would switch a feature off (UseGuard).
	guard atomic.Pointer[func(ctx context.Context, tenant, key string) error]

	// beforeTenantWrite, set by tests only, runs in a tenant administrator's
	// transaction just before its write.
	beforeTenantWrite func()

	// onCompute, set by tests only, runs each time a tenant's settings are read
	// from the database.
	onCompute func(tenant string)

	// afterPlanRows, set by tests only, runs when a tenant's computation has
	// read the plans' rules, before it uses them.
	afterPlanRows func()

	// boundaryFault, set by tests only, makes the timer's reads fail while it
	// answers true.
	boundaryFault func() bool

	// The cache. A site write bumps siteGen, which every snapshot is checked
	// against; a tenant write bumps only that tenant's slot; a write of a plan's
	// rules bumps planGen. A snapshot is current while the generations it was
	// computed at are, and while now is before its next: the start or end of a
	// window of one of its rules.
	siteGen atomic.Uint64
	planGen atomic.Uint64
	// ruleGen moves with every tenant's generation (InvalidateTenant, Forget):
	// what is worked out over every tenant's rules (MayBeOn) is current while
	// it, siteGen and planGen are.
	ruleGen atomic.Uint64
	anyOn   sync.Map      // key -> *atomic.Pointer[anyOn], see MayBeOn
	serials atomic.Uint64 // numbers the snapshots (see Site, Version)
	// The spaces' own values of thirdParty.access, read again when spaceGen moves.
	spaceGen  atomic.Uint64
	spaceMu   sync.Mutex
	spaceSnap atomic.Pointer[spaceRows]
	// The spaces closed while they travel (HoldSpace).
	holdMu sync.RWMutex
	held   map[string]int
	boot   string   // names this process, so that a Version of another one never matches
	slots  sync.Map // tenant id ("" for the site alone) -> *slot

	// plans is every rule of every plan, read again when planGen moves.
	planMu   sync.Mutex
	planSnap atomic.Pointer[planSnapshot]

	// Changes made by another process (the command line, a standby server) are
	// seen through settings_rev, read at most once per RevCheck, on a request.
	revCheck  time.Duration
	lastCheck atomic.Int64 // Unix ms of the last read
	seenRev   atomic.Int64

	// places is audit.places as last read (PlacesOf).
	places atomic.Pointer[placesSnapshot]

	// Who is told when cached values are dropped (see OnInvalidate).
	lmu       sync.Mutex
	listeners []func(tenant string)

	// The timer of the windows' starts and ends (see Watch).
	tmu       sync.Mutex
	watching  bool
	onBound   func(context.Context, []Boundary)
	handled   time.Time
	armed     stopper
	afterFunc func(d time.Duration, f func()) stopper
}

type stopper interface{ Stop() bool }

// RevCheck is how often a busy process reads settings_rev.
const RevCheck = 60 * time.Second

// planSnapshot is the rules of the plans, by plan id and key.
type planSnapshot struct {
	gen  uint64
	rows map[string]map[string]*store.LayeredRow
}

// slot is one tenant's cache entry. It lives as long as the service (about a
// hundred bytes a tenant with the map's own); its snapshot is replaced, never
// changed.
type slot struct {
	gen  atomic.Uint64
	snap atomic.Pointer[snapshot]
}

type snapshot struct {
	site, tenant, plan uint64
	serial             uint64
	// next is the earliest start or end of a window of a rule in m after the
	// snapshot was made, in Unix milliseconds (math.MaxInt64: none): the
	// snapshot is current only before it.
	next int64
	m    map[string]*Effective
	// In the site's snapshot only: follow is what a tenant with no row for a
	// setting sees of it, shared by every such tenant; all is the whole map of a
	// tenant with no rows at all; plans are the maps of the tenants that have a
	// plan and no rows of their own, by plan id.
	follow, all map[string]*Effective
	plans       sync.Map
	// In the site's snapshot only: the site's links as the app and as the pages before it read them.
	appLinks, publicLinks []PublicLink
}

// Of returns the settings of a store: one for every package that reads them, so
// that a change made through any of them drops the one cache. Tests of the
// package make their own with New.
func Of(st *store.Store) *Service {
	return st.Shared("settings", func() any { return New(st) }).(*Service)
}

// New makes the service over the Definitions.
func New(st *store.Store) *Service {
	s := &Service{st: st, byK: map[string]*Def{}, bind: map[string]SiteBinding{}, revCheck: RevCheck, boot: strconv.FormatInt(time.Now().UnixNano(), 36),
		afterFunc: func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) }}
	clock := time.Now
	s.clock.Store(&clock)
	s.defs = Definitions()
	for _, d := range s.defs {
		s.byK[d.Key] = d
	}
	return s
}

// FileLimit is files.maxBytes in effect for a tenant, read from the cache (one
// map lookup): 0 when it cannot be read.
func (s *Service) FileLimit(ctx context.Context, tenant string) int64 {
	n, _ := s.LimitOf(ctx, tenant, FilesMaxBytes)
	return n
}

// LimitOf is a limit setting in effect for a tenant, read from the cache (one
// map lookup, no query): ok is false when the setting has no limit (null) or
// cannot be read.
func (s *Service) LimitOf(ctx context.Context, tenant, key string) (n int64, ok bool) {
	e, err := s.Get(ctx, tenant, key)
	if err != nil {
		return 0, false
	}
	n, ok = e.Value.(int64)
	return n, ok
}

// Defs lists the definitions in order.
func (s *Service) Defs() []*Def { return s.defs }

// Def returns the definition of a key.
func (s *Service) Def(key string) (*Def, bool) { d, ok := s.byK[key]; return d, ok }

func (s *Service) binding(key string) (SiteBinding, bool) {
	s.bmu.RLock()
	b, ok := s.bind[key]
	s.bmu.RUnlock()
	return b, ok
}

// Bind attaches a site binding to a key; values read before it are dropped.
func (s *Service) Bind(key string, b SiteBinding) {
	if _, ok := s.byK[key]; !ok {
		panic("settings: no setting " + key)
	}
	s.bmu.Lock()
	s.bind[key] = b
	s.bmu.Unlock()
	s.Invalidate() // what was read before did not go through b
}

// SetDefault makes v the value of a setting until a site administrator sets one
// (a value the server was started with, such as the session lifetimes). v is
// checked like any value; it panics on a key or value that is not one, since
// that is a mistake of the program.
func (s *Service) SetDefault(key string, v any) {
	d, ok := s.byK[key]
	if !ok {
		panic("settings: no setting " + key)
	}
	nv, err := d.Value(v)
	if err != nil {
		panic("settings: default of " + key + ": " + err.Error())
	}
	// A second server of the same store starts with the same defaults: then nothing is written, so the value stays
	// safe to read from that store's running jobs without a lock (a default changes only while servers start).
	if reflect.DeepEqual(d.Default, nv) {
		return
	}
	d.Default = nv
	s.Invalidate()
}

// Site is the site's own settings (as For does for "") with a number that is
// different for every set of values the service has made: the code that works
// something out from them (the sign-in policy, the storage policy) keeps its
// result with the number, and works it out again only when the number moves.
func (s *Service) Site(ctx context.Context) (map[string]*Effective, uint64, error) {
	p, err := s.snapshotOf(ctx, "")
	if err != nil {
		return nil, 0, err
	}
	return p.m, p.serial, nil
}

// now is the service's clock.
func (s *Service) now() time.Time { return (*s.clock.Load())() }

// SetClock sets the clock (tests).
func (s *Service) SetClock(now func() time.Time) {
	s.clock.Store(&now)
	s.lastCheck.Store(0) // the revision is looked at again, by the new clock
}

// Invalidate drops every cached effective value; the code that changes a bound
// site value (or anything the settings read) calls it after the change.
func (s *Service) Invalidate() { s.siteGen.Add(1); s.told("") }

// InvalidateTenant drops the cached effective values of one tenant; the
// others keep theirs.
func (s *Service) InvalidateTenant(tenant string) {
	if v, ok := s.slots.Load(tenant); ok {
		v.(*slot).gen.Add(1)
	}
	s.ruleGen.Add(1)
	s.told(tenant)
}

// OnInvalidate registers f to be told whenever cached values are dropped: the tenant's, or "" for every
// tenant's. What a person holds depends on a feature (a tenant's custom roles), and the session cache keeps it:
// it is told to read it again. f runs on the caller's goroutine, holding no lock of the settings, and is quick.
func (s *Service) OnInvalidate(f func(tenant string)) {
	s.lmu.Lock()
	s.listeners = append(s.listeners, f)
	s.lmu.Unlock()
}

func (s *Service) told(tenant string) {
	s.lmu.Lock()
	l := s.listeners
	s.lmu.Unlock()
	for _, f := range l {
		f(tenant)
	}
}

// Forget drops the cache entry of a tenant that was deleted.
func (s *Service) Forget(tenant string) { s.slots.Delete(tenant); s.ruleGen.Add(1) }

// SiteView is the site's layer of a setting.
type SiteView struct {
	Value    any   `json:"value"`
	Lower    Lower `json:"lower"`
	FromFlag bool  `json:"fromFlag,omitempty"`
	// Set says that somebody chose the value, an administrator or the server's flags: it is not the default.
	Set bool `json:"-"`
}

// TenantView is a tenant's layer of a setting.
type TenantView struct {
	// Value is nil when the tenant follows the site.
	Value any `json:"value"`
	// Lower is what the tenant lets spaces and people do; nil follows the site's.
	Lower *Lower `json:"lower"`
	// InEffect is false while the site's lock or restriction forbids the value
	// (kept, and in effect again when the rule is lifted).
	InEffect bool `json:"inEffect"`
	// SiteLocked is true when the site's rule for this tenant (SiteRule) is a
	// lock: the tenant's administrators cannot change the value or the rule
	// below it.
	SiteLocked bool `json:"siteLocked"`
	// SiteRule is the rule in effect for this one tenant (the first of Rules
	// whose window holds now); nil when none is.
	SiteRule *RuleView `json:"-"`
	// Rules are the tenant's rules for the setting, in the order manual, billing,
	// plan: at most three, one per source.
	Rules []RuleView `json:"rules,omitempty"`
	// Next is the earliest start or end of a window of one of Rules after now.
	Next time.Time `json:"next,omitzero"`
}

// The sources of a rule, strongest first.
const (
	FromManual  Source = "manual"
	FromBilling Source = "billing"
	FromPlan    Source = "plan"
)

// Source says where a rule for a tenant comes from.
type Source string

// Rule is the site's layer for one tenant: a value the site gives this tenant
// in place of its own (nil: the site's), and the rule the tenant's layer is
// held to in place of the site's lower (nil: the site's). A lock is how the
// site forces a value for one tenant ("this organisation does not have Y" is
// Y locked off for it), a restriction how it bounds one ("at most 10 spaces").
// It is the site's choice for that tenant, so it is not held to the site's
// lower for tenants; only the site's lock over everyone beats it.
//
// A rule may have a window: it counts from From up to, not including, Until
// (the zero time is none).
type Rule struct {
	Value any       `json:"value"`
	Lower *Lower    `json:"lower"`
	From  time.Time `json:"from,omitzero"`
	Until time.Time `json:"until,omitzero"`
}

// RuleView is a Rule as a tenant sees it, with its source. InEffect is true for
// the rule applied; it is false for a rule the window of which does not hold
// now, for one an earlier rule covers, and while the site's lock over everyone
// beats it (kept, and back when that lock is lifted). Underlying is the rule
// that applies when the one in effect ends or is removed.
type RuleView struct {
	Rule
	Source     Source `json:"source"`
	SetBy      string `json:"setBy,omitempty"`
	InEffect   bool   `json:"inEffect"`
	Underlying bool   `json:"underlying,omitempty"`
}

// active says whether the rule's window holds at now.
func (r *RuleView) active(now time.Time) bool {
	return (r.From.IsZero() || !now.Before(r.From)) && (r.Until.IsZero() || now.Before(r.Until))
}

// Effective is a setting as one tenant sees it.
type Effective struct {
	Def    *Def
	Site   SiteView
	Tenant *TenantView // nil when the setting has no tenant layer
	// Value is the value in effect for the tenant.
	Value any
	// Below is what the layers under the tenant (space, person) may do: the
	// stricter of the site's and the tenant's rules.
	Below Lower
	// Source is the layer the value in effect comes from (site or tenant), and
	// LockedBy the layer whose lock keeps the layers below from changing it (""
	// when none does): what a client names when it greys a control out.
	Source, LockedBy Layer
	// Above is the rule the tenant's layer is held to: the site's lower, or the
	// site's rule for this tenant when it has one in effect.
	Above Lower
	// Floor is the value the tenant's layer sits on: the site's, or its rule's
	// for this tenant. Under Above.Mode tighten the tenant's value is in effect
	// only while it is not looser than Floor.
	Floor any
	// ByRule says Above and Floor come from the site's rule for this tenant
	// (in effect), not from the site's own layer.
	ByRule bool
}

// For returns every setting as the tenant sees it ("" for the site alone; the default organisation, which follows the
// site, sees the same). It
// is cached per tenant: warm, a request reads one map and two counters, with
// no lock and no query. The map is shared; callers do not change it.
func (s *Service) For(ctx context.Context, tenant string) (map[string]*Effective, error) {
	p, err := s.snapshotOf(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return p.m, nil
}

// Version names what For answers for a tenant now: it changes whenever the
// tenant's settings are computed again (a write, a rule's window, another
// process's change), and it is never the same in another process. A client
// that holds an answer made from it asks again only when it differs (the ETag
// of GET /api/settings). One read of the cache.
func (s *Service) Version(ctx context.Context, tenant string) (string, error) {
	p, err := s.snapshotOf(ctx, tenant)
	if err != nil {
		return "", err
	}
	return s.boot + "." + strconv.FormatUint(p.serial, 36), nil
}

func (s *Service) snapshotOf(ctx context.Context, tenant string) (*snapshot, error) {
	if tenant == store.DefaultTenantID {
		// The default organisation has no layer of its own: it follows the site (docs/api.md, "Settings by layer").
		tenant = ""
	}
	v, ok := s.slots.Load(tenant)
	if !ok {
		v, _ = s.slots.LoadOrStore(tenant, &slot{})
	}
	sl := v.(*slot)
	now := s.now()
	s.checkRev(ctx, now)
	site, gen := s.siteGen.Load(), sl.gen.Load()
	var plan uint64 // the site's own snapshot does not depend on the plans
	if tenant != "" {
		plan = s.planGen.Load()
	}
	if p := sl.snap.Load(); p != nil && p.site == site && p.tenant == gen && p.plan == plan && (p.next == math.MaxInt64 || now.UnixMilli() < p.next) {
		return p, nil
	}
	// The generations are read before the database: a write that commits while
	// this computes bumps one of them after its commit, so what is stored here
	// is then never taken for current (at worst it costs the next request a
	// computation).
	if s.onCompute != nil {
		s.onCompute(tenant)
	}

	if tenant == "" {
		p, err := s.computeSite(ctx, now)
		if err != nil {
			return nil, err
		}
		p.site, p.tenant, p.plan, p.next = site, gen, plan, math.MaxInt64
		p.serial = s.serials.Add(1)
		sl.keep(p)
		return p, nil
	}
	m, next, err := s.computeTenant(ctx, tenant, now)
	if err != nil {
		return nil, err
	}
	p := &snapshot{site: site, tenant: gen, plan: plan, next: next, m: m, serial: s.serials.Add(1)}
	sl.keep(p)
	return p, nil
}

// keep caches p unless the slot holds a snapshot computed from later
// generations: a computation that read them before a write and finishes after
// a request made since has cached the write's values would otherwise put back
// a snapshot that is never current, and the next request would read the
// database again (and see there what another process wrote, before
// settings_rev says so). The generations only grow, and each computation reads
// all three before the database, so one snapshot's are all at least another's
// when it was begun later.
func (sl *slot) keep(p *snapshot) {
	for {
		cur := sl.snap.Load()
		if cur != nil && cur != p && cur.site >= p.site && cur.tenant >= p.tenant && cur.plan >= p.plan &&
			(cur.site > p.site || cur.tenant > p.tenant || cur.plan > p.plan) {
			return
		}
		if sl.snap.CompareAndSwap(cur, p) {
			return
		}
	}
}

// checkRev reads settings_rev when RevCheck has passed since the last time, one
// request paying for it, and drops every cached value when a write of another
// process moved it: the site's and the tenants' (siteGen), the plans' rules
// (planGen), and the tenants in memory, whose PlanID a change of plan there
// moved (read again before the generations move, so a recomputation sees it).
func (s *Service) checkRev(ctx context.Context, now time.Time) {
	t, last := now.UnixMilli(), s.lastCheck.Load()
	if t-last < s.revCheck.Milliseconds() || !s.lastCheck.CompareAndSwap(last, t) {
		return
	}
	rev, err := store.SettingsRev(ctx, s.st.Q())
	if err != nil {
		return
	}
	if old := s.seenRev.Swap(rev); old != rev && last != 0 {
		if err := s.st.TenantStateReload(ctx); err != nil {
			s.seenRev.CompareAndSwap(rev, old) // seen at the next check instead
		}
		s.planGen.Add(1)
		s.spaceGen.Add(1)
		s.siteGen.Add(1)
		s.told("")
	}
}

// write runs a change of layered_settings in a transaction that also counts it
// in settings_rev, which is how another process sees it.
func (s *Service) write(ctx context.Context, fn func(q store.Q) error) error {
	var rev int64
	err := s.st.Tx(ctx, func(q store.Q) error {
		if err := fn(q); err != nil {
			return err
		}
		var err error
		rev, err = store.BumpSettingsRev(ctx, q)
		return err
	})
	if err == nil {
		// Our own count is not a change by another process (unless one slipped in
		// between: then the revision is further on and the next check sees it).
		s.seenRev.CompareAndSwap(rev-1, rev)
	}
	return err
}

// planRows is every plan's rules, read when a plan changed.
func (s *Service) planRows(ctx context.Context) (*planSnapshot, error) {
	gen := s.planGen.Load()
	if p := s.planSnap.Load(); p != nil && p.gen == gen {
		return p, nil
	}
	s.planMu.Lock()
	defer s.planMu.Unlock()
	if p := s.planSnap.Load(); p != nil && p.gen == gen {
		return p, nil
	}
	rows, err := store.ListLayeredLayer(ctx, s.st.Q(), store.LayeredPlan)
	if err != nil {
		return nil, err
	}
	p := &planSnapshot{gen: gen, rows: map[string]map[string]*store.LayeredRow{}}
	for i := range rows {
		r := &rows[i]
		if p.rows[r.LayerID] == nil {
			p.rows[r.LayerID] = map[string]*store.LayeredRow{}
		}
		p.rows[r.LayerID][r.Key] = r
	}
	// Under planMu, as in slot.keep: one read with a later generation, made
	// while this one waited for the lock, stays.
	if cur := s.planSnap.Load(); cur == nil || cur.gen < gen {
		s.planSnap.Store(p)
	}
	return p, nil
}

// Get is For for one key.
func (s *Service) Get(ctx context.Context, tenant, key string) (*Effective, error) {
	m, err := s.For(ctx, tenant)
	if err != nil {
		return nil, err
	}
	e := m[key]
	if e == nil {
		return nil, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	return e, nil
}

// computeSite reads the site's layer: the site's own map (no tenant views),
// and for each setting a tenant may have, what a tenant that has no row for
// it sees. Those are shared by every such tenant, so a tenant's map holds
// entries of its own only for the settings it has rows of.
func (s *Service) computeSite(ctx context.Context, now time.Time) (*snapshot, error) {
	q := s.st.Q()
	rows, err := store.ListLayered(ctx, q, string(Site), "")
	if err != nil {
		return nil, err
	}
	site := rowsByKey(rows)
	p := &snapshot{m: make(map[string]*Effective, len(s.defs)), follow: map[string]*Effective{}, all: make(map[string]*Effective, len(s.defs))}
	for _, d := range s.defs {
		e := &Effective{Def: d}
		if e.Site, err = s.siteView(ctx, q, d, site[d.Key]); err != nil {
			return nil, err
		}
		e.Value, e.Below, e.Above, e.Source = e.Site.Value, e.Site.Lower, e.Site.Lower, Site
		if e.Site.Lower.Mode == Lock {
			e.LockedBy = Site
		}
		p.m[d.Key] = e
		if d.PerTenant() {
			p.follow[d.Key], _ = tenantEffective(d, e.Site, nil, nil, now)
			p.all[d.Key] = p.follow[d.Key]
		} else {
			p.all[d.Key] = e
		}
	}
	links, _, err := readLinks(ctx, q)
	if err != nil {
		return nil, err
	}
	p.appLinks, p.publicLinks = publicLinks(links, true), publicLinks(links, false)
	return p, nil
}

func rowsByKey(rows []store.LayeredRow) map[string]*store.LayeredRow {
	m := make(map[string]*store.LayeredRow, len(rows))
	for i := range rows {
		m[rows[i].Key] = &rows[i]
	}
	return m
}

func (s *Service) siteView(ctx context.Context, q store.Q, d *Def, r *store.LayeredRow) (SiteView, error) {
	v := SiteView{Value: d.Default, Lower: d.Lower}
	b, bound := s.binding(d.Key)
	bound = bound && b.Get != nil
	switch {
	case bound:
		val, err := b.Get(ctx, q)
		if err != nil {
			return v, err
		}
		v.Value = val
		v.FromFlag = b.ReadOnly != nil && b.ReadOnly()
		v.Set = true
	case r != nil && r.Value != "":
		v.Set = true
		val, err := decode(r.Value)
		if err != nil {
			return v, err
		}
		if d.Kind == Doc {
			v.Value = val
		} else if val, err = d.Value(val); err == nil {
			v.Value = val
		}
	}
	if r != nil && r.Lower != "" {
		// Into a value of its own: v.Lower starts as a copy of d.Lower, whose
		// Max and Options point at memory every request shares.
		var l Lower
		if err := json.Unmarshal([]byte(r.Lower), &l); err != nil {
			return v, err
		}
		if l.Mode != Allow {
			l.Note = r.Note
		}
		v.Lower = l
	}
	return v, nil
}

// --- writing -------------------------------------------------------------------------

// Change is a request to set a layer: Set says a field is given.
type Change struct {
	HasValue bool
	Value    any
	HasLower bool
	Lower    *Lower // nil: back to the default (site) or to following (tenant)
	// Site says a site administrator makes the change to a tenant's layer;
	// without it the change is a tenant administrator's. HasSiteLock and
	// SiteLock are the short form of a site rule that locks (or of removing the
	// site's rule): with SiteLock, Value is the value locked for the tenant.
	Site, HasSiteLock, SiteLock bool
	// HasSiteRule and SiteRule set (nil: remove) the site's rule for the
	// tenant. Only a site administrator may.
	HasSiteRule bool
	SiteRule    *Rule
	// By is who makes the change (a user id), kept with the rows it writes.
	By string
	// HasBase says the value was made from the layer's document Base (nil: a
	// layer that had none): the write is refused when that is not the document
	// any more.
	HasBase bool
	Base    any
}

func (s *Service) check(ctx context.Context, d *Def, tenant string, v any) (any, error) {
	v, err := s.checkShape(ctx, d, tenant, v)
	if err != nil {
		return nil, err
	}
	return s.checkBound(ctx, d, tenant, v)
}

// checkShape checks a value against the kind and range of the definition,
// without the binding's check.
func (s *Service) checkShape(_ context.Context, d *Def, _ string, v any) (any, error) {
	if v == nil && d.Kind != Limit && d.Kind != Doc {
		return nil, bad("%s needs a value", d.Key)
	}
	if v != nil && (d.Kind != Doc || d.Check != nil) {
		return d.Value(v)
	}
	return v, nil
}

// checkBound is the binding's check of a value for the tenant.
func (s *Service) checkBound(ctx context.Context, d *Def, tenant string, v any) (any, error) {
	if b, ok := s.binding(d.Key); ok && b.Check != nil && v != nil {
		return b.Check(ctx, tenant, v)
	}
	return v, nil
}

// SetSite changes the site's layer. affected is how many tenants hold a value
// the new rule makes ineffective (0 when lower was not given).
func (s *Service) SetSite(ctx context.Context, key string, ch Change) (affected int, err error) {
	d, ok := s.byK[key]
	if r, gone := RemovedKey(key); gone && !ok {
		return 0, &Error{Code: CodeInvalid, Msg: key + " no longer exists; use " + r + "."}
	}
	if !ok {
		return 0, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	if err := d.refuseGeneric(); err != nil {
		return 0, err
	}
	if b, _ := s.binding(key); b.Lock != nil {
		b.Lock.Lock()
		defer b.Lock.Unlock()
	}
	var val any
	if ch.HasValue {
		b, bound := s.binding(key)
		if bound && b.ReadOnly != nil && b.ReadOnly() {
			return 0, &Error{Code: CodeConflict, Msg: key + " is set by a command-line flag; change the flag"}
		}
		if val, err = s.check(ctx, d, "", ch.Value); err != nil {
			return 0, err
		}
	}
	var lower *Lower
	if ch.HasLower && ch.Lower != nil {
		l, err := d.CheckLower(*ch.Lower)
		if err != nil {
			return 0, err
		}
		if d.TenantDefault != nil && l.Mode != Allow {
			return 0, bad("%s: the site's own value governs the site's own people only and holds no organisation; set a rule for the organisation instead", key)
		}
		lower = &l
	}
	if ch.HasLower {
		if _, _, err := noteOf(ch.Lower); err != nil {
			return 0, err
		}
	}
	err = s.write(ctx, func(q store.Q) error {
		if ch.HasBase {
			if err := s.checkBase(ctx, q, d, "", ch.Base); err != nil {
				return err
			}
		}
		_, err := s.putSite(ctx, q, d, ch, val, lower, false)
		if err == nil && ch.HasLower {
			affected, err = s.affected(ctx, q, d, lower)
		}
		return err
	})
	s.Invalidate()
	return affected, err
}

// Value is one setting and the value a write of several gives it.
type Value struct {
	Key   string
	Value any
}

// SetSiteTogether writes the site's value of several settings in one
// transaction, all or nothing, in the order given. The bindings' Check is not
// asked: the caller has judged the state they end in. A setting a flag set
// refuses the whole.
func (s *Service) SetSiteTogether(ctx context.Context, by string, values []Value) error {
	type one struct {
		d *Def
		v any
	}
	var all []one
	locked := map[*sync.Mutex]bool{}
	for _, x := range values {
		d, ok := s.byK[x.Key]
		if !ok {
			return &Error{Code: CodeNotFound, Msg: "no such setting", Key: x.Key}
		}
		if err := d.refuseGeneric(); err != nil {
			return err
		}
		b, bound := s.binding(x.Key)
		if b.Lock != nil && !locked[b.Lock] {
			locked[b.Lock] = true
			b.Lock.Lock()
			defer b.Lock.Unlock()
		}
		if bound && b.ReadOnly != nil && b.ReadOnly() {
			return &Error{Code: CodeConflict, Msg: x.Key + " is set by a command-line flag; change the flag", Key: x.Key}
		}
		v, err := s.checkShape(ctx, d, "", x.Value)
		if err != nil {
			return err
		}
		all = append(all, one{d, v})
	}
	err := s.write(ctx, func(q store.Q) error {
		for _, o := range all {
			if _, err := s.putSite(ctx, q, o.d, Change{HasValue: true, Value: o.v, By: by}, o.v, nil, false); err != nil {
				var se *Error
				if errors.As(err, &se) {
					se.Key = o.d.Key
				}
				return err
			}
		}
		return nil
	})
	s.Invalidate()
	return err
}

// CheckValue checks a value against the kind and range of the setting, without
// its binding's check, and answers it as it would be kept.
func (s *Service) CheckValue(ctx context.Context, key string, v any) (any, error) {
	d, ok := s.byK[key]
	if !ok {
		return nil, &Error{Code: CodeNotFound, Msg: "no such setting", Key: key}
	}
	return s.checkShape(ctx, d, "", v)
}

// putSite writes the site's row of a setting in the transaction q: the value
// (already checked) when ch.HasValue, through the binding's Set and After when
// it has them, and the rule when ch.HasLower. before is the value in effect
// before, read when wantBefore or when the binding follows changes (After).
func (s *Service) putSite(ctx context.Context, q store.Q, d *Def, ch Change, val any, lower *Lower, wantBefore bool) (before any, err error) {
	key := d.Key
	row, err := store.GetLayered(ctx, q, string(Site), "", key, store.SourceManual)
	if errors.Is(err, store.ErrNotFound) {
		row, err = &store.LayeredRow{Layer: string(Site), Key: key}, nil
	}
	if err != nil {
		return nil, err
	}
	b, bound := s.binding(key)
	// The value is held to the site's own restriction as it will be.
	if ch.HasValue {
		l := d.Lower
		switch {
		case ch.HasLower && lower != nil:
			l = *lower
		case !ch.HasLower && row.Lower != "":
			// Into a value of its own, as in siteView: d.Lower's Max is shared.
			var rl Lower
			if err := json.Unmarshal([]byte(row.Lower), &rl); err != nil {
				return nil, err
			}
			l = rl
		}
		// null is no limit where a limit may be none, else the default.
		cmp := val
		if cmp == nil && !d.Nullable {
			cmp = d.Default
		}
		if err := aboveMax(d, l, cmp); err != nil {
			return nil, err
		}
		if wantBefore || bound && b.After != nil {
			v, err := s.siteView(ctx, q, d, row)
			if err != nil {
				return nil, err
			}
			before = v.Value
		}
		if bound && b.Set != nil {
			if err := b.Set(ctx, q, val); err != nil {
				return nil, err
			}
		} else {
			raw, err := json.Marshal(val)
			if err != nil {
				return nil, err
			}
			row.Value = string(raw)
		}
	}
	if ch.HasLower {
		row.Lower = ""
		if lower != nil {
			raw, _ := json.Marshal(lower)
			row.Lower = string(raw)
		}
		note, set, err := noteOf(ch.Lower)
		if err != nil {
			return nil, err
		}
		if set {
			row.Note, row.NoteSet = note, true
		}
	}
	row.Updated, row.SetBy = s.now(), ch.By
	if err := store.PutLayered(ctx, q, *row); err != nil {
		return nil, err
	}
	if ch.HasValue && bound && b.After != nil {
		if err := b.After(ctx, q, before, val); err != nil {
			return nil, err
		}
	}
	return before, nil
}

// KeyValue is a site value ForceSite writes.
type KeyValue struct {
	Key   string
	Value any
	// Lower, when set, is the site's rule for the layers below, written with
	// the value.
	Lower *Lower
}

// Changed is a site value ForceSite changed: what it was and what it is.
type Changed struct {
	Key      string
	From, To any
}

// ForceSite writes site values in one transaction, all or none, counted in
// settings_rev so that a running server sees them: the rescue of a sign-in
// policy that keeps everyone out ("petalbook security reset"). The values are
// held to their shape, but not to the bindings' checks, which look at other
// values to refuse a change that would lock people out; so it is only for
// values that let people in. The bindings' Set and After run as in SetSite,
// and their locks are held. It answers the values that changed.
func (s *Service) ForceSite(ctx context.Context, by string, vals []KeyValue) ([]Changed, error) {
	type item struct {
		d     *Def
		val   any
		lower *Lower
	}
	items := make([]item, 0, len(vals))
	var locks []*sync.Mutex
	for _, kv := range vals {
		d, ok := s.byK[kv.Key]
		if !ok {
			return nil, &Error{Code: CodeNotFound, Msg: "no such setting"}
		}
		b, bound := s.binding(kv.Key)
		if bound && b.ReadOnly != nil && b.ReadOnly() {
			return nil, &Error{Code: CodeConflict, Msg: kv.Key + " is set by a command-line flag; change the flag"}
		}
		val := kv.Value
		if d.Kind != Doc {
			var err error
			if val, err = d.Value(val); err != nil {
				return nil, err
			}
		}
		items = append(items, item{d, val, kv.Lower})
		if b.Lock != nil && !slices.Contains(locks, b.Lock) {
			locks = append(locks, b.Lock)
		}
	}
	// Always in one order, so that two of these cannot wait on each other.
	slices.SortFunc(locks, func(a, b *sync.Mutex) int {
		return cmp.Compare(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
	})
	for _, l := range locks {
		l.Lock()
		defer l.Unlock()
	}
	var changed []Changed
	err := s.write(ctx, func(q store.Q) error {
		changed = changed[:0]
		for _, it := range items {
			before, err := s.putSite(ctx, q, it.d, Change{HasValue: true, Value: it.val, By: by, HasLower: it.lower != nil, Lower: it.lower}, it.val, it.lower, true)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(normal(before), normal(it.val)) {
				changed = append(changed, Changed{Key: it.d.Key, From: before, To: it.val})
			}
		}
		return nil
	})
	s.Invalidate()
	if err != nil {
		return nil, err
	}
	return changed, nil
}

// normal is a value as JSON has it, so that values of one meaning compare equal
// whatever Go type holds them.
func normal(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return v
	}
	return out
}

// affected counts the tenants whose own value the site's new rule forbids, or
// whose own rule is looser than it.
func (s *Service) affected(ctx context.Context, q store.Q, d *Def, lower *Lower) (int, error) {
	if !d.Has(Tenant) {
		return 0, nil
	}
	l := d.Lower
	if lower != nil {
		l = *lower
	}
	// What a tighten rule holds the tenants' values to: the site's own value, now.
	var floor any
	if l.Mode == Tighten {
		row, err := store.GetLayered(ctx, q, string(Site), "", d.Key, store.SourceManual)
		if err != nil && !isNotFound(err) {
			return 0, err
		}
		sv, err := s.siteView(ctx, q, d, row)
		if err != nil {
			return 0, err
		}
		_, floor, _ = d.heldTo(sv, nil)
	}
	rows, err := store.LayeredOfKey(ctx, q, string(Tenant), d.Key)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		if r.LayerID == store.DefaultTenantID {
			continue // a stray row: the default organisation follows the site
		}
		hit := false
		if r.Value != "" {
			if v, err := decode(r.Value); err == nil && v != nil && !l.AllowsOver(d, v, floor) {
				hit = true
			}
		}
		if !hit && r.Lower != "" {
			var tl Lower
			if json.Unmarshal([]byte(r.Lower), &tl) == nil && !tl.Tightens(d, l) {
				hit = true
			}
		}
		if hit {
			n++
		}
	}
	return n, nil
}

func describe(d *Def, l Lower) string {
	switch {
	case l.Mode == Restrict && d.Kind == Limit && l.Max != nil:
		return "at most " + itoa(*l.Max)
	case l.Mode == Tighten:
		return "at least as strict as the site's value"
	case l.Mode == Restrict && d.Kind == Bool:
		return "it can only be turned off"
	case l.Mode == Restrict:
		return "one of the site's options"
	}
	return "not allowed"
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }

func jsonOf(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
