// Package quota is what limits mean (docs/api.md "Quotas"): which limit
// applies to a person or a tenant, whether a row of the usage table is over it,
// and noticing, once per crossing, that one is. A new space is refused over the
// person's or the tenant's number of spaces, bytes or pages (by the space
// manager, with the limits from here), and a space is read only while the
// person it counts for, or its tenant, is over bytes or pages: the service keeps
// those marks in memory, set in the step that stores the row's own, so a request
// reads them with no query (ReadOnly). The tenant's people only warn.
//
// Costs: the limits of a person are the tenant's effective settings (cached by
// the settings service, one map read) and the person's own JSON; whether a row
// is over is arithmetic on the row. Looking at everyone (after a limit changed,
// and after the daily recount) reads the usage rows of the scope once, in pages
// of 500 by key, and the people who have limits of their own in one more query.
package quota

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The quotas, as the API names them.
const (
	Spaces = "spaces"
	Bytes  = "bytes"
	Pages  = "pages"
	People = "people"
	// FileBytes is the largest file the person may write (files.maxBytes), a
	// limit of each write and not of what is used in all: it has no usage.
	FileBytes = "fileBytes"
)

// Person is what one person may use; nil is no limit.
type Person struct {
	Spaces, Bytes, Pages, FileBytes *int64
}

// Tenant is what a tenant may use in all; nil is no limit.
type Tenant struct {
	People, Spaces, Bytes, Pages *int64
}

// Own is a person's own limits (users.quota): a nil field follows the tenant.
// The BySite flags say a site administrator set the field: such a value answers
// to the site's rule (lock or restriction) alone; one a tenant administrator set
// answers to the stricter of the site's and the tenant's.
type Own struct {
	Spaces *int64 `json:"spaces,omitempty"`
	Bytes  *int64 `json:"bytes,omitempty"`
	Pages  *int64 `json:"pages,omitempty"`

	FileBytes *int64 `json:"fileBytes,omitempty"`

	SpacesBySite bool `json:"spacesBySite,omitempty"`
	BytesBySite  bool `json:"bytesBySite,omitempty"`
	PagesBySite  bool `json:"pagesBySite,omitempty"`

	FileBytesBySite bool `json:"fileBytesBySite,omitempty"`
}

// Set sets one field (spaces, bytes, pages or fileBytes; nil follows the tenant again) and
// remembers who set it.
func (o *Own) Set(k string, v *int64, bySite bool) {
	bySite = bySite && v != nil
	switch k {
	case Spaces:
		o.Spaces, o.SpacesBySite = v, bySite
	case Bytes:
		o.Bytes, o.BytesBySite = v, bySite
	case Pages:
		o.Pages, o.PagesBySite = v, bySite
	case FileBytes:
		o.FileBytes, o.FileBytesBySite = v, bySite
	}
}

// OwnInEffect says, for each of a person's own limits, whether it is the one in
// force: false while a lock or a restriction above forbids it (it is kept, and
// counts again when the rule is lifted). A field with no own value is true.
type OwnInEffect struct {
	Spaces bool `json:"spaces"`
	Bytes  bool `json:"bytes"`
	Pages  bool `json:"pages"`

	FileBytes bool `json:"fileBytes"`
}

// ParseOwn reads a person's stored limits ("" is none).
func ParseOwn(raw string) Own {
	var o Own
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &o)
	}
	return o
}

// Encode is the stored form of a person's own limits ("" for none).
func (o Own) Encode() string {
	if o == (Own{}) {
		return ""
	}
	b, _ := json.Marshal(o)
	return string(b)
}

// TenantFrom reads a tenant's totals from its effective settings (quota.people,
// quota.spaces, quota.bytes and quota.pages): one map read for each.
func TenantFrom(eff map[string]*settings.Effective) Tenant {
	get := func(key string) *int64 {
		if e := eff[key]; e != nil {
			if n, ok := asInt(e.Value); ok {
				return &n
			}
		}
		return nil
	}
	return Tenant{People: get(settings.QuotaPeople), Spaces: get(settings.QuotaSpaces), Bytes: get(settings.QuotaBytes), Pages: get(settings.QuotaPages)}
}

// Audit records that a quota was crossed: the tenant, the person it is about
// ("" for a tenant's total), and the detail (quota, limit, used, scope).
type Audit func(tenant, user string, detail map[string]any)

// Notice is a crossing told to people: Kind is store.NotifyQuotaNear or
// store.NotifyQuotaOver, To the people told (the person, or the tenant's
// enabled administrators), Tenant the organisation's id and Org its name.
type Notice struct {
	Kind, Quota, Scope string
	Limit, Used        int64
	Tenant, Org        string
	To                 []string
}

// Mailer sends a Notice by mail once its notifications are stored.
type Mailer func(ctx context.Context, n Notice)

// Service answers which limits apply and notices crossings.
type Service struct {
	st    *store.Store
	set   *settings.Service
	audit Audit
	log   *slog.Logger
	now   func() time.Time
	// evalMu is one evaluation at a time, so two measurements of one person do
	// not both report the same crossing.
	evalMu sync.Mutex
	marks  readOnlyMarks
	mailer atomic.Pointer[Mailer]
}

// SetMailer sets what sends the mail of a crossing (nil: none).
func (s *Service) SetMailer(m Mailer) {
	if m == nil {
		s.mailer.Store(nil)
		return
	}
	s.mailer.Store(&m)
}

// New returns the service; audit and log may be nil.
func New(st *store.Store, set *settings.Service, audit Audit, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{st: st, set: set, audit: audit, log: log, now: time.Now}
}

// Totals is what a tenant may use in all: its quota.* settings, from the
// cache.
func (s *Service) Totals(ctx context.Context, tenant string) Tenant {
	if s == nil {
		return Tenant{}
	}
	eff, err := s.set.For(ctx, tenant)
	if err != nil {
		return Tenant{}
	}
	return TenantFrom(eff)
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// Limits are the limits of a person of a tenant with their own limits own: the
// person's own over the tenant's setting over the site's (see Layered).
func (s *Service) Limits(ctx context.Context, tenant string, own Own) (Person, error) {
	p, _, err := s.Layered(ctx, tenant, own)
	return p, err
}

// Layered is Limits, and whether each own limit is in effect. An own value
// answers to the rule of the layers above the one that set it (the site's for a
// site administrator's, the stricter of the site's and the tenant's for a tenant
// administrator's): under a lock it is not in effect and the tenant's value
// applies; under a restriction it counts up to the restriction's max (no limit,
// 0 for spaces, is above any max); under tighten, up to the value above it.
func (s *Service) Layered(ctx context.Context, tenant string, own Own) (Person, OwnInEffect, error) {
	eff, err := s.set.For(ctx, tenant)
	if err != nil {
		return Person{}, OwnInEffect{}, err
	}
	pick := func(key string, o *int64, bySite, zeroIsNone bool) (*int64, bool) {
		e := eff[key]
		var above *int64
		if n, ok := asInt(e.Value); ok {
			above = &n
		}
		in := true
		if o != nil {
			rule := e.Below
			if bySite {
				rule = e.Site.Lower
			}
			switch {
			case rule.Mode == settings.Lock:
				o, in = nil, false
			case rule.Mode == settings.Restrict && rule.Max != nil && (zeroIsNone && *o == 0 || *o > *rule.Max):
				m := *rule.Max
				o, in = &m, false
			case rule.Mode == settings.Tighten:
				if n, ok := asInt(HeldTo(e, bySite)); ok && *o > n {
					o, in = &n, false
				}
			}
		}
		if o == nil {
			o = above
		}
		if o != nil && zeroIsNone && *o == 0 {
			return nil, in
		}
		return o, in
	}
	var p Person
	var in OwnInEffect
	p.Spaces, in.Spaces = pick(settings.QuotaSpacesPerPerson, own.Spaces, own.SpacesBySite, true)
	p.Bytes, in.Bytes = pick(settings.QuotaBytesPerPerson, own.Bytes, own.BytesBySite, false)
	p.Pages, in.Pages = pick(settings.QuotaPagesPerPerson, own.Pages, own.PagesBySite, false)
	p.FileBytes, in.FileBytes = pick(settings.FilesMaxBytes, own.FileBytes, own.FileBytesBySite, false)
	return p, in, nil
}

// HeldTo is the value a person's own limit may not be above while the setting
// is only to be tightened: the site's for one a site administrator sets, the
// tenant's for one a tenant administrator does.
func HeldTo(e *settings.Effective, bySite bool) any {
	if bySite {
		return e.Site.Value
	}
	return e.Value
}

// SpaceLimits is what the space manager asks when someone makes a space in a
// tenant: the person's and the tenant's numbers of spaces (0: none), both as
// the tenant's layer says them.
func (s *Service) SpaceLimits(ctx context.Context, u store.User, tenant string) (spaces.SpaceLimits, error) {
	q := s.st.Q()
	raw, err := store.UserQuota(ctx, q, store.AllTenants(), u.ID)
	if err != nil {
		return spaces.SpaceLimits{}, err
	}
	l, err := s.Limits(ctx, tenant, ParseOwn(raw))
	if err != nil {
		return spaces.SpaceLimits{}, err
	}
	var out spaces.SpaceLimits
	if l.Spaces != nil {
		out.Person = *l.Spaces
	}
	if tl := s.Totals(ctx, tenant); tl.Spaces != nil {
		out.Tenant = *tl.Spaces
	}
	return out, nil
}

func over(used int64, limit *int64) bool { return limit != nil && used > *limit }

// near says a row is at 80 % of a limit or more without being over it. A limit
// of 0 is "none or nothing allowed": it has no near.
func near(used int64, limit *int64) bool {
	return limit != nil && *limit > 0 && used <= *limit && used*10 >= *limit*8
}

// full says a row has all the spaces its limit allows and none over it. Spaces
// are few and made one at a time, so a share of the limit says nothing: at a
// limit of 3 it would be told at the third, and that is what is told.
func full(used int64, limit *int64) bool {
	return limit != nil && *limit > 0 && used == *limit
}

// OverPerson lists the quotas a person's row is over.
func OverPerson(u store.Usage, l Person) []string {
	var out []string
	if over(u.Spaces, l.Spaces) {
		out = append(out, Spaces)
	}
	if over(u.Bytes, l.Bytes) {
		out = append(out, Bytes)
	}
	if over(u.Pages, l.Pages) {
		out = append(out, Pages)
	}
	return out
}

// NearPerson lists the quotas a person's row is near (see near; full for spaces).
func NearPerson(u store.Usage, l Person) []string {
	var out []string
	if full(u.Spaces, l.Spaces) {
		out = append(out, Spaces)
	}
	if near(u.Bytes, l.Bytes) {
		out = append(out, Bytes)
	}
	if near(u.Pages, l.Pages) {
		out = append(out, Pages)
	}
	return out
}

// NearTenant lists the quotas a tenant's row is near (see near; full for spaces).
func NearTenant(u store.Usage, l Tenant) []string {
	var out []string
	if near(u.People, l.People) {
		out = append(out, People)
	}
	if full(u.Spaces, l.Spaces) {
		out = append(out, Spaces)
	}
	if near(u.Bytes, l.Bytes) {
		out = append(out, Bytes)
	}
	if near(u.Pages, l.Pages) {
		out = append(out, Pages)
	}
	return out
}

// OverTenant lists the quotas a tenant's row is over.
func OverTenant(u store.Usage, l Tenant) []string {
	var out []string
	if over(u.People, l.People) {
		out = append(out, People)
	}
	if over(u.Spaces, l.Spaces) {
		out = append(out, Spaces)
	}
	if over(u.Bytes, l.Bytes) {
		out = append(out, Bytes)
	}
	if over(u.Pages, l.Pages) {
		out = append(out, Pages)
	}
	return out
}

func used(u store.Usage, quota string) int64 {
	switch quota {
	case Spaces:
		return u.Spaces
	case Bytes:
		return u.Bytes
	case Pages:
		return u.Pages
	}
	return u.People
}

func limitOf(quota string, p Person, t Tenant, tenant bool) int64 {
	var l *int64
	switch {
	case tenant && quota == People:
		l = t.People
	case tenant && quota == Spaces:
		l = t.Spaces
	case tenant && quota == Bytes:
		l = t.Bytes
	case tenant && quota == Pages:
		l = t.Pages
	case quota == Spaces:
		l = p.Spaces
	case quota == Bytes:
		l = p.Bytes
	case quota == Pages:
		l = p.Pages
	}
	if l == nil {
		return 0
	}
	return *l
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !contains(b, x) {
			return false
		}
	}
	return true
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// settle stores which quotas a row is over and which it is near, keeps the marks
// that make spaces read only in memory, and audits and tells each quota it was
// not over before: once per crossing, however often it is looked at. Coming near
// a limit is stored for the home to list and told, and is not audited.
func (s *Service) settle(ctx context.Context, u store.Usage, now, nearNow []string, p Person, t Tenant, tenant bool) error {
	// The marks in memory are made from the row as it is, whether or not the
	// stored ones change: a row that stays over may still have changed whose
	// spaces it makes read only (an owner added) or by how much it is over.
	if err := s.mark(ctx, u, now, p, t, tenant); err != nil {
		return err
	}
	if sameSet(u.Over, now) && sameSet(u.Near, nearNow) {
		return nil // nothing to store: looking at everyone writes only what changed
	}
	var told []Notice
	var changed bool
	err := s.st.Tx(ctx, func(q store.Q) error {
		var err error
		told = told[:0]
		if changed, err = store.SetUsageMarks(ctx, q, u.Kind, u.ID, u.TenantID, now, nearNow); err != nil || !changed {
			return err
		}
		for _, q2 := range told2(u, now, nearNow) {
			n := Notice{Kind: q2.kind, Quota: q2.quota, Scope: "person", Limit: limitOf(q2.quota, p, t, tenant), Used: used(u, q2.quota), Tenant: u.TenantID, To: []string{u.ID}}
			if tenant {
				n.Scope, n.Tenant = "tenant", u.ID
			}
			if err := s.tell(ctx, q, &n); err != nil {
				return err
			}
			told = append(told, n)
		}
		return nil
	})
	if err != nil || !changed {
		return err
	}
	if m := s.mailer.Load(); m != nil {
		for _, n := range told {
			(*m)(context.WithoutCancel(ctx), n)
		}
	}
	if s.audit == nil {
		return nil
	}
	for _, q := range now {
		if contains(u.Over, q) {
			continue
		}
		detail := map[string]any{"quota": q, "limit": limitOf(q, p, t, tenant), "used": used(u, q)}
		if tenant {
			detail["scope"] = "tenant"
			s.audit(u.ID, "", detail)
		} else {
			detail["scope"] = "person"
			s.audit(u.TenantID, u.ID, detail)
		}
	}
	return nil
}

type crossing struct{ kind, quota string }

// told2 lists the crossings of a row that are told: each of spaces, bytes and
// pages (not the tenant's people) that is over now and was not before
// (quota_over), or is near now and was neither near nor over (quota_near). A
// quota that went from below 80 % to over is told as over alone.
func told2(u store.Usage, now, nearNow []string) []crossing {
	var out []crossing
	for _, q := range []string{Spaces, Bytes, Pages} {
		switch {
		case contains(now, q) && !contains(u.Over, q):
			out = append(out, crossing{store.NotifyQuotaOver, q})
		case contains(nearNow, q) && !contains(u.Near, q) && !contains(u.Over, q):
			out = append(out, crossing{store.NotifyQuotaNear, q})
		}
	}
	return out
}

// tell stores the notification of a crossing for each person it is for, in the
// transaction that stores the row's marks, and names the organisation in n.
// A tenant's is told to its enabled administrators.
func (s *Service) tell(ctx context.Context, q store.Q, n *Notice) error {
	if ref, ok := s.st.TenantRefOf(n.Tenant); ok {
		n.Org = ref.Name
	}
	if n.Scope == "tenant" {
		admins, _, err := store.TenantAdmins(ctx, q, store.InTenant(n.Tenant), 200)
		if err != nil {
			return err
		}
		n.To = n.To[:0]
		for _, a := range admins {
			if !a.Disabled {
				n.To = append(n.To, a.ID)
			}
		}
		sort.Strings(n.To)
	}
	payload := map[string]any{"quota": n.Quota, "scope": n.Scope, "limit": n.Limit, "used": n.Used, "tenant": n.Org}
	for _, to := range n.To {
		if err := store.NotifyUserIn(ctx, q, n.Tenant, to, n.Kind, n.Tenant, payload, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// Evaluate looks at the rows of the people and tenants a change reached.
func (s *Service) Evaluate(ctx context.Context, touched []store.Touched) error {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	seenU, seenT := map[[2]string]bool{}, map[string]bool{}
	for _, t := range touched {
		if k := [2]string{t.TenantID, t.UserID}; t.UserID != "" && !seenU[k] {
			seenU[k] = true
			if err := s.person(ctx, t.TenantID, t.UserID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if t.TenantID != "" && !seenT[t.TenantID] {
			seenT[t.TenantID] = true
			if err := s.tenant(ctx, t.TenantID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}

// person looks at one person's row of a tenant (what their spaces there use), or
// at every row of theirs when no tenant is named (their own limits changed).
func (s *Service) person(ctx context.Context, tenant, id string) error {
	q := s.st.Q()
	if tenant == "" {
		ts, err := store.UserUsageTenants(ctx, q, id)
		if err != nil {
			return err
		}
		for _, t := range ts {
			if err := s.person(ctx, t, id); err != nil {
				return err
			}
		}
		return nil
	}
	raw, err := store.UserQuota(ctx, q, store.AllTenants(), id)
	if err != nil {
		return err
	}
	u, err := store.GetUserUsage(ctx, q, tenant, id)
	if err != nil {
		return err
	}
	l, err := s.Limits(ctx, tenant, ParseOwn(raw))
	if err != nil {
		return err
	}
	return s.settle(ctx, u, OverPerson(u, l), NearPerson(u, l), l, Tenant{}, false)
}

func (s *Service) tenant(ctx context.Context, id string) error {
	q := s.st.Q()
	u, err := store.GetUsage(ctx, q, store.UsageTenant, id)
	if err != nil {
		return err
	}
	l := s.Totals(ctx, id)
	return s.settle(ctx, u, OverTenant(u, l), NearTenant(u, l), Person{}, l, true)
}

// EvaluateScope looks at every person in the scope and the tenants in it: after
// a limit changed, and after the daily recount. It reads the usage rows once,
// 500 at a time.
func (s *Service) EvaluateScope(ctx context.Context, sc store.Scope) error {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	q := s.st.Q()
	own, err := store.UsersWithQuota(ctx, q, sc)
	if err != nil {
		return err
	}
	limits := map[string]Person{}
	var after store.UsageRowKey
	for {
		rows, err := store.UserUsageRows(ctx, q, sc, after, 500)
		if err != nil {
			return err
		}
		for _, u := range rows {
			if len(u.Over) == 0 && len(u.Near) == 0 && u.Spaces == 0 && u.Bytes == 0 && u.Pages == 0 {
				continue
			}
			key := u.TenantID
			l, ok := limits[key]
			if !ok || own[u.ID] != "" {
				if l, err = s.Limits(ctx, u.TenantID, ParseOwn(own[u.ID])); err != nil {
					return err
				}
				if own[u.ID] == "" {
					limits[key] = l
				}
			}
			if err := s.settle(ctx, u, OverPerson(u, l), NearPerson(u, l), l, Tenant{}, false); err != nil {
				return err
			}
		}
		if len(rows) < 500 {
			break
		}
		after = store.UsageRowKey{ID: rows[len(rows)-1].ID, Tenant: rows[len(rows)-1].TenantID}
	}
	for _, id := range s.st.TenantIDs() {
		if !sc.All() && sc.Tenant() != id {
			continue
		}
		u, err := store.GetUsage(ctx, q, store.UsageTenant, id)
		if err != nil {
			return err
		}
		l := s.Totals(ctx, id)
		if err := s.settle(ctx, u, OverTenant(u, l), NearTenant(u, l), Person{}, l, true); err != nil {
			return err
		}
	}
	return nil
}

// Handle is what the space manager calls when usage changed in the background.
func (s *Service) Handle(ctx context.Context, ev spaces.UsageEvent) {
	var err error
	if ev.Everyone {
		err = s.EvaluateScope(ctx, store.AllTenants())
	} else {
		err = s.Evaluate(ctx, ev.Touched)
	}
	if err != nil && ctx.Err() == nil {
		s.log.Warn("could not check the quotas", "error", err)
	}
}
