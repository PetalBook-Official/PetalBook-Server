package api

import (
	"context"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/quota"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The administration's home (GET /api/admin/dashboard) answers, in this order,
// is there anything to act on now, will capacity become a problem, is the
// server used, were there sensitive actions lately, and (for the site) how is
// the server itself. Every number comes from a counter (a usage row), an
// indexed range cut at store.DashCap rows, a primary-key read, or memory:
// nothing here is O(spaces) or O(people), and it does not call adminStatus or
// the storage summary. A block the caller may not read is absent from the
// answer, not empty: each is gated by the key of the list it summarises.

const (
	dashDays         = 30 // the days of a chart
	dashSample       = 5  // the rows an attention card and a list show
	dashJobsSince    = 7 * 24 * time.Hour
	dashTokensWithin = 7 * 24 * time.Hour
	dashCertWithin   = 30 * 24 * time.Hour
	dashMailWithin   = 24 * time.Hour
	dashSiteCache    = time.Minute // how long the site-wide sums are kept
	dashMinBasis     = 14          // days with a value that a projection needs
	dashHorizon      = 365         // days beyond which no date is promised
)

// The kinds of the attention block. The web names a place for each.
const (
	attSyncFailed   = "syncFailed"
	attOffline      = "remoteOffline"
	attSetAside     = "contentSetAside"
	attDeadline     = "pastDeadline"
	attMail         = "mailNotSent"
	attCertificate  = "certificateExpiring"
	attRepoProvider = "repoProviderFailing"
	attToken        = "tokenExpiring"
	attDomain       = "domainTrouble"
	attJobs         = "jobsFailed"
	attTenantsOver  = "tenantsOver"
	attOrgOver      = "orgOver"
	attJoins        = "joinRequests"
)

type dashRef struct {
	ID     string      `json:"id"`
	Name   string      `json:"name"`
	Tenant *dashTenant `json:"tenant,omitempty"`
	Detail string      `json:"detail,omitempty"`
	At     *string     `json:"at,omitempty"`
}

type dashTenant struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type dashItem struct {
	Kind   string    `json:"kind"`
	Count  int64     `json:"count"`
	More   bool      `json:"more"`
	Sample []dashRef `json:"sample"`
}

type dashAttention struct {
	Checked []string   `json:"checked"`
	Items   []dashItem `json:"items"`
}

type dashLimit struct {
	Key   string `json:"key"`
	Used  int64  `json:"used"`
	Limit *int64 `json:"limit"`
	State string `json:"state"`
}

type dashPinned struct {
	Used  *int64 `json:"used"`
	Limit int64  `json:"limit"`
}

type dashPerson struct {
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
	Tenant string   `json:"tenant"`
	Over   []string `json:"over"`
	Near   []string `json:"near"`
}

type dashPeople struct {
	Count  int          `json:"count"`
	More   bool         `json:"more"`
	Sample []dashPerson `json:"sample"`
}

type dashSeries struct {
	Days   []string `json:"days"`
	Bytes  []*int64 `json:"bytes"`
	Spaces []*int64 `json:"spaces"`
	People []*int64 `json:"people"`
}

type dashProjection struct {
	Key       string `json:"key"`
	ReachOn   string `json:"reachOn"`
	BasisDays int    `json:"basisDays"`
}

type dashCapacity struct {
	Limits     []dashLimit     `json:"limits"`
	Pinned     *dashPinned     `json:"pinned,omitempty"`
	People     *dashPeople     `json:"people,omitempty"`
	Series     *dashSeries     `json:"series,omitempty"`
	Projection *dashProjection `json:"projection"`
	MeasuredAt *string         `json:"measuredAt"`
	// DiskFreeBytes is the site's: the room left on the disk of the data directory.
	DiskFreeBytes *uint64 `json:"diskFreeBytes,omitempty"`
}

type dashActivity struct {
	Days         []string `json:"days"`
	ActivePeople []*int64 `json:"activePeople"`
	Edits        []*int64 `json:"edits"`
	APIRequests7 int64    `json:"apiRequests7d"`
	MCPRequests7 int64    `json:"mcpRequests7d"`
}

type dashSensitiveItem struct {
	ID       string `json:"id"`
	At       string `json:"at"`
	Kind     string `json:"kind"`
	Category string `json:"category"`
	Capacity any    `json:"capacity"`
	Actor    any    `json:"actor"`
	Username string `json:"username"`
}

type dashSensitive struct {
	Items []dashSensitiveItem `json:"items"`
	More  bool                `json:"more"`
}

type dashServer struct {
	Version       string    `json:"version"`
	Build         buildInfo `json:"build"`
	Database      string    `json:"database"`
	StartedAt     string    `json:"startedAt"`
	UptimeSeconds int64     `json:"uptimeSeconds"`
	OpenSpaces    int       `json:"openSpaces"`
	Memory        struct {
		Used   int64 `json:"used"`
		Budget int64 `json:"budget"`
	} `json:"memory"`
	Restores struct {
		Running int `json:"running"`
		Waiting int `json:"waiting"`
	} `json:"restores"`
	Rebuilds struct {
		Running int `json:"running"`
		Waiting int `json:"waiting"`
		Slots   int `json:"slots"`
	} `json:"rebuilds"`
	DiskFreeBytes *uint64 `json:"diskFreeBytes,omitempty"`
}

type dashResp struct {
	Scope     string         `json:"scope"`
	Tenant    *dashTenant    `json:"tenant,omitempty"`
	At        string         `json:"at"`
	Attention dashAttention  `json:"attention"`
	Capacity  *dashCapacity  `json:"capacity,omitempty"`
	Activity  *dashActivity  `json:"activity,omitempty"`
	Sensitive *dashSensitive `json:"sensitive,omitempty"`
	Server    *dashServer    `json:"server,omitempty"`
}

// dashCall is what the blocks of one answer share.
type dashCall struct {
	s      *server
	c      *call
	ctx    context.Context
	q      store.Q
	now    time.Time
	site   bool
	tenant string      // the tenant of a tenant scope
	sc     store.Scope // what the lists of spaces, jobs and rows reach

	// The stored counts, read once for the blocks that show them: the tenant's
	// usage row, or the site's sums (and when a space was last measured).
	tenantFacts store.TenantFacts
	siteFacts   store.SiteFacts
	siteOverdue int64 // spaces of the site past their last day
	siteOver    store.Capped
	measured    time.Time
}

// dashCan is whether the caller may read what the list behind key shows: the
// key's own decision (it holds the key in the tenant, and the key's feature is
// on there unless it is held across the site), and, across the site, a tenant
// key only when it is held site-wide: a tenant administrator's key never opens
// the whole server's numbers.
func (s *server) dashCan(c *call, k authz.Key, tenant string) bool {
	if c.p == nil {
		return false
	}
	if k.Scope() == authz.ScopeTenant && c.adminReach().All() && !c.siteWide(k) {
		return false
	}
	return s.allow(c, k, tenant) == nil
}

// dashFeature is whether a feature is on in the tenant (always, where the
// settings do not run).
func (s *server) dashFeature(ctx context.Context, tenant, feature string) bool {
	if s.features() == nil {
		return true
	}
	on, err := s.featureOn(ctx, tenant, feature)
	return err == nil && on
}

// siteFacts are the sums over every tenant's usage row, kept for a minute: the
// one part of the answer that is O(tenants), so a dashboard open on many
// screens costs one such read a minute.
type siteFacts struct {
	mu    sync.Mutex
	at    time.Time
	facts store.SiteFacts
	over  store.Capped
	meas  time.Time
	// overdue is how many spaces are past their last day.
	overdue int64
}

func (f *siteFacts) get(ctx context.Context, q store.Q, now time.Time, ps ...store.RemotePolicy) (store.SiteFacts, int64, store.Capped, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if age := now.Sub(f.at); !f.at.IsZero() && age >= 0 && age < dashSiteCache {
		return f.facts, f.overdue, f.over, f.meas, nil
	}
	facts, err := store.GetSiteFacts(ctx, q)
	if err != nil {
		return facts, 0, store.Capped{}, time.Time{}, err
	}
	past, err := store.CountDays(ctx, q, "", ps...)
	if err != nil {
		return facts, 0, store.Capped{}, time.Time{}, err
	}
	over, err := store.TenantsOver(ctx, q, dashSample)
	if err != nil {
		return facts, past.Overdue, over, time.Time{}, err
	}
	meas, err := store.LastMeasured(ctx, q, store.AllTenants())
	if err != nil {
		return facts, past.Overdue, over, meas, err
	}
	f.at, f.facts, f.overdue, f.over, f.meas = now, facts, past.Overdue, over, meas
	return facts, past.Overdue, over, meas, nil
}

// adminDashboard is GET /api/admin/dashboard.
func (s *server) adminDashboard(c *call) {
	ctx := c.r.Context()
	d := &dashCall{s: s, c: c, ctx: ctx, q: s.opt.Store.Q(), now: s.now(), sc: c.adminReach()}
	d.site = d.sc.All()
	d.tenant = c.tenant()
	if err := d.loadFacts(); err != nil {
		s.fail(c.w, err)
		return
	}
	out := dashResp{Scope: "tenant", At: rfc3339(d.now), Attention: dashAttention{Checked: []string{}, Items: []dashItem{}}}
	if d.site {
		out.Scope = "site"
	} else {
		ref, _ := s.opt.Store.TenantRefOf(d.tenant)
		out.Tenant = &dashTenant{d.tenant, ref.Name}
	}
	// The days of the charts: one read of a range of the primary key serves the
	// capacity and the activity blocks.
	days := dashWindow(d.now)
	var series map[string][]*int64
	needSeries := false
	if d.site {
		needSeries = s.dashCan(c, authz.TenantUsageRead, d.tenant)
	} else {
		needSeries = s.dashCan(c, authz.TenantUsageRead, d.tenant) || s.dashCan(c, authz.TenantStorageRead, d.tenant)
	}
	if needSeries {
		var err error
		if series, err = d.series(days); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	var err error
	if out.Attention, err = d.attention(); err != nil {
		s.fail(c.w, err)
		return
	}
	if out.Capacity, err = d.capacity(days, series); err != nil {
		s.fail(c.w, err)
		return
	}
	if s.dashCan(c, authz.TenantUsageRead, d.tenant) {
		out.Activity = d.activity(days, series)
	}
	if out.Sensitive, err = d.sensitive(); err != nil {
		s.fail(c.w, err)
		return
	}
	if d.site && s.dashCan(c, authz.SiteStatusRead, "") {
		out.Server = d.server()
	}
	writeJSON(c.w, http.StatusOK, out)
}

// loadFacts reads the stored counts when a block the caller may read shows
// them: the tenant's usage row (one primary-key read), or the site's sums (one
// aggregate over the tenants' rows, kept for a minute).
func (d *dashCall) loadFacts() error {
	s, c := d.s, d.c
	need := s.dashCan(c, authz.TenantStorageRead, d.tenant) || s.dashCan(c, authz.TenantUsageRead, d.tenant)
	if d.site {
		need = need || s.dashCan(c, authz.SiteTenantsManage, "") || s.dashCan(c, authz.SiteStorageManage, "")
	}
	if !need {
		return nil
	}
	var err error
	if d.site {
		d.siteFacts, d.siteOverdue, d.siteOver, d.measured, err = s.siteAgg.get(d.ctx, d.q, d.now, s.spaces.RemotePolicy(), s.spaces.AttachmentsPolicy())
	} else {
		d.tenantFacts, err = store.GetTenantFacts(d.ctx, d.q, d.tenant)
	}
	return err
}

// dashWindow is the dashDays days ending today (UTC), oldest first.
func dashWindow(now time.Time) []string {
	days := make([]string, dashDays)
	for i := range days {
		days[i] = store.UsageDay(now.AddDate(0, 0, i-dashDays+1))
	}
	return days
}

// series reads the daily rows of the window (the tenant's, or the server's)
// and lays each key out by day. A total (people, spaces, bytes, pinned bytes)
// is what was stored: a day without its row is nil. A counter (dashCounters)
// gets a row only on a day something was counted, so a day without one is 0
// from the day counting began for the scope (its first daily row of any key)
// up to today, and nil before it. That day is known from the rows read when the
// window's first day has one; otherwise it is one lookup of the start of the
// primary key.
func (d *dashCall) series(days []string) (map[string][]*int64, error) {
	var rows []store.UsageDailyRow
	var err error
	if d.site {
		rows, err = store.ListSiteUsageDaily(d.ctx, d.q, days[0], days[len(days)-1])
	} else {
		rows, err = store.ListUsageDaily(d.ctx, d.q, d.tenant, days[0], days[len(days)-1])
	}
	if err != nil {
		return nil, err
	}
	at := make(map[string]int, len(days))
	for i, day := range days {
		at[day] = i
	}
	out := map[string][]*int64{}
	first := ""
	for _, r := range rows {
		i, ok := at[r.Day]
		if !ok {
			continue
		}
		if out[r.Key] == nil {
			out[r.Key] = make([]*int64, len(days))
		}
		v := r.Value
		out[r.Key][i] = &v
		if first == "" || r.Day < first {
			first = r.Day
		}
	}
	if first != days[0] {
		var before string
		if d.site {
			before, err = store.FirstSiteUsageDay(d.ctx, d.q)
		} else {
			before, err = store.FirstUsageDay(d.ctx, d.q, d.tenant)
		}
		if err != nil {
			return nil, err
		}
		if before != "" && (first == "" || before < first) {
			first = before
		}
	}
	if first == "" {
		return out, nil
	}
	for _, key := range dashCounters(d.site) {
		v := out[key]
		if v == nil {
			v = make([]*int64, len(days))
			out[key] = v
		}
		for i, day := range days {
			if v[i] == nil && day >= first {
				v[i] = new(int64)
			}
		}
	}
	return out, nil
}

// dashCounters are the keys of the daily rows the home shows that are counted
// as they happen (a row only on a day with something), not set as totals.
func dashCounters(site bool) []string {
	people := store.UsageKeyActivePeople
	if site {
		people = store.SiteKeyActiveAccounts
	}
	return []string{people, store.UsageKeyEdits, store.UsageKeyAPIRequests, store.UsageKeyMCPRequests}
}

func seriesOf(m map[string][]*int64, key string, n int) []*int64 {
	if v := m[key]; v != nil {
		return v
	}
	return make([]*int64, n)
}

func (d *dashCall) refTenant(id string) *dashTenant {
	if !d.site || id == "" {
		return nil
	}
	ref, _ := d.s.opt.Store.TenantRefOf(id)
	return &dashTenant{id, ref.Name}
}

func atText(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := rfc3339(t)
	return &v
}

// item makes an attention item from a capped list.
func (d *dashCall) item(kind string, c store.Capped) dashItem {
	it := dashItem{Kind: kind, Count: int64(c.Count), More: c.More, Sample: make([]dashRef, 0, len(c.Items))}
	for _, r := range c.Items {
		name := r.Name
		if name == "" {
			name = r.ID
		}
		it.Sample = append(it.Sample, dashRef{ID: r.ID, Name: name, Tenant: d.refTenant(r.TenantID), Detail: r.Detail, At: atText(r.At)})
	}
	return it
}

// attention gathers what needs acting on: each kind the caller may check is
// looked at, and only the ones with something are items. checked lists every
// kind looked at, so that "nothing needs attention" never claims more than was.
func (d *dashCall) attention() (dashAttention, error) {
	s, c := d.s, d.c
	out := dashAttention{Checked: []string{}, Items: []dashItem{}}
	checked := func(kind string) { out.Checked = append(out.Checked, kind) }
	add := func(it dashItem) {
		if it.Count > 0 {
			out.Items = append(out.Items, it)
		}
	}
	// The spaces: the same key and the same personal-space rule as the list.
	if s.dashCan(c, authz.TenantSpacesRead, d.tenant) {
		sc := d.sc
		if d.site && !c.can(authz.SiteSpacesPersonalMeta) {
			sc = sc.WithoutPersonal()
		}
		failing, err := store.FailingRemotes(d.ctx, d.q, sc, []string{"error", "rewritten"}, dashSample)
		if err != nil {
			return out, err
		}
		offline, err := store.FailingRemotes(d.ctx, d.q, sc, []string{"offline"}, dashSample)
		if err != nil {
			return out, err
		}
		aside, err := store.RescuedRemotes(d.ctx, d.q, sc, dashSample)
		if err != nil {
			return out, err
		}
		checked(attSyncFailed)
		checked(attOffline)
		checked(attSetAside)
		add(d.item(attSyncFailed, failing))
		add(d.item(attOffline, offline))
		add(d.item(attSetAside, aside))
	}
	// Spaces past the remote deadline: counted by the day, the site's with its
	// other sums.
	if s.dashCan(c, authz.TenantStorageRead, d.tenant) {
		checked(attDeadline)
		past := d.siteOverdue
		if !d.site {
			n, err := store.CountDays(d.ctx, d.q, d.tenant, s.spaces.RemotePolicy(), s.spaces.AttachmentsPolicy())
			if err != nil {
				return out, err
			}
			past = n.Overdue
		}
		add(dashItem{Kind: attDeadline, Count: past, Sample: []dashRef{}})
	}
	// Mail.
	if err := d.mail(&out, checked, add); err != nil {
		return out, err
	}
	// Sign-in certificates, and repository providers (the site's).
	if s.auth != nil {
		owner, key := d.tenant, authz.TenantSigninManage
		if d.site {
			owner, key = store.ProviderSite, authz.SiteSigninManage
		}
		if s.dashCan(c, key, d.tenant) {
			checked(attCertificate)
			add(d.providers(attCertificate, s.auth.ExpiringCertificates(owner, d.now.Add(dashCertWithin))))
		}
		if d.site && s.dashCan(c, authz.SiteConnectionsManage, "") {
			checked(attRepoProvider)
			add(d.providers(attRepoProvider, s.auth.FailingRepoProviders()))
		}
	}
	// Tokens about to expire (the site's: there is no page of an organisation's).
	if d.site && s.dashCan(c, authz.TenantTokensRead, d.tenant) {
		tk, err := store.ExpiringTokens(d.ctx, d.q, d.sc, d.now, d.now.Add(dashTokensWithin), dashSample)
		if err != nil {
			return out, err
		}
		checked(attToken)
		add(d.item(attToken, tk))
	}
	// Domains.
	domainKey := authz.TenantDomainsManage
	if d.site {
		domainKey = authz.SiteTenantsManage
	}
	if s.dashCan(c, domainKey, d.tenant) {
		dm, err := store.TroubleDomains(d.ctx, d.q, d.sc, dashSample)
		if err != nil {
			return out, err
		}
		checked(attDomain)
		add(d.item(attDomain, dm))
	}
	// Jobs: the kinds the caller may follow, as the jobs list narrows them. A
	// purge of the audit is the site's job (site_only): only the site's scope
	// lists it, so only there is it looked for.
	var kinds []string
	for _, k := range jobKinds {
		if k == store.JobAuditPurge && !d.site {
			continue
		}
		if s.dashCan(c, jobKeyOf(k), d.tenant) {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) > 0 {
		jobs, err := store.TroubleJobs(d.ctx, d.q, c.reach(), kinds, d.now.Add(-dashJobsSince), dashSample)
		if err != nil {
			return out, err
		}
		checked(attJobs)
		add(d.item(attJobs, jobs))
	}
	// Totals that are over.
	if d.site {
		if s.dashCan(c, authz.SiteTenantsManage, "") {
			checked(attTenantsOver)
			// The cached list is shared by every caller of the minute: the names go
			// on a copy of it.
			over := d.siteOver
			over.Items = slices.Clone(over.Items)
			for i := range over.Items {
				over.Items[i].Name = d.tenantName(over.Items[i].ID)
			}
			add(d.item(attTenantsOver, over))
		}
	} else if s.dashCan(c, authz.TenantUsageRead, d.tenant) {
		checked(attOrgOver)
		var refs []store.Ref
		for _, q := range d.tenantFacts.Over {
			refs = append(refs, store.Ref{ID: q, Name: q})
		}
		add(d.item(attOrgOver, store.Capped{Items: refs[:min(len(refs), dashSample)], Count: len(refs)}))
	}
	// Requests to join, waiting (an organisation's).
	if !d.site && s.dashCan(c, authz.TenantUsersManage, d.tenant) && (s.dashFeature(d.ctx, d.tenant, settings.FeatureDomains) || s.auth != nil && s.auth.ApprovalOn(d.ctx, d.tenant)) {
		jr, err := store.PendingJoins(d.ctx, d.q, d.tenant, d.now, dashSample)
		if err != nil {
			return out, err
		}
		checked(attJoins)
		add(d.item(attJoins, jr))
	}
	return out, nil
}

func (d *dashCall) tenantName(id string) string {
	ref, _ := d.s.opt.Store.TenantRefOf(id)
	return ref.Name
}

func (d *dashCall) providers(kind string, l []auth.ProviderRef) dashItem {
	it := dashItem{Kind: kind, Count: int64(len(l)), Sample: []dashRef{}}
	for _, p := range l[:min(len(l), dashSample)] {
		name := p.Name
		if name == "" {
			name = p.Slug
		}
		it.Sample = append(it.Sample, dashRef{ID: p.ID, Name: name, Detail: p.Message, At: atText(p.At)})
	}
	return it
}

// mail is whether messages are going out: the site's sender from the mail
// service's memory; an organisation's own sender likewise, and the newest row
// of the audit saying a message could not be sent for it (one indexed read).
func (d *dashCall) mail(out *dashAttention, checked func(string), add func(dashItem)) error {
	s, c := d.s, d.c
	if s.auth == nil {
		return nil
	}
	it := dashItem{Kind: attMail, Sample: []dashRef{}}
	look := false
	if d.site {
		if s.dashCan(c, authz.SiteMailManage, "") {
			look = true
			if h := s.auth.SiteMailHealth(); h.Failing {
				it.Sample = append(it.Sample, dashRef{ID: "site", Name: "site", Detail: h.Message, At: atText(h.At)})
			}
		}
	} else {
		if s.dashCan(c, authz.TenantMailManage, d.tenant) {
			look = true
			if h, own := s.auth.TenantMailHealth(d.tenant); own && h.Failing {
				it.Sample = append(it.Sample, dashRef{ID: "sender", Name: "sender", Detail: h.Message, At: atText(h.At)})
			}
		}
		if s.dashCan(c, authz.TenantAuditRead, d.tenant) {
			look = true
			rows, _, err := s.auth.ListAudit(d.ctx, store.InTenant(d.tenant), store.AuditFilter{Kind: "mail_not_sent", From: d.now.Add(-dashMailWithin), HideSite: !c.siteWide(authz.TenantAuditRead)}, 1)
			if err != nil {
				return err
			}
			if len(rows) > 0 {
				it.Sample = append(it.Sample, dashRef{ID: rows[0].ID, Name: "mail_not_sent", Detail: "mail_not_sent", At: atText(rows[0].At)})
			}
		}
	}
	if look {
		checked(attMail)
		it.Count = int64(len(it.Sample))
		add(it)
	}
	return nil
}

// capacity is whether a limit will become a problem: the meters of the
// tenant's totals, its pinned disk, the people near a limit, 30 days of growth
// and, when it is steady and there is a limit, the day it would be reached. A
// site has no limit of its own to project against.
func (d *dashCall) capacity(days []string, series map[string][]*int64) (*dashCapacity, error) {
	s, c := d.s, d.c
	usageOK := s.dashCan(c, authz.TenantUsageRead, d.tenant)
	storageOK := s.dashCan(c, authz.TenantStorageRead, d.tenant)
	siteStorage := d.site && s.dashCan(c, authz.SiteStorageManage, "")
	if !usageOK && !siteStorage && !(storageOK && !d.site) {
		return nil, nil
	}
	cap := &dashCapacity{Limits: []dashLimit{}}
	if d.site {
		if usageOK {
			f := d.siteFacts
			cap.Limits = append(cap.Limits,
				dashLimit{Key: "people", Used: f.People, State: "ok"},
				dashLimit{Key: "spaces", Used: f.Spaces, State: "ok"},
				dashLimit{Key: "bytes", Used: f.Bytes, State: "ok"})
			if t := d.measured; !t.IsZero() {
				cap.MeasuredAt = atText(t)
			}
		}
		if siteStorage {
			held := dashLimit{Key: "heldBytes", Used: d.siteFacts.HeldBytes, State: "ok"} // no limit of its own: the site's budget covers all that is used
			held.State = meterState(held.Used, held.Limit)
			cap.Limits = append(cap.Limits, held)
			total, budget := s.spaces.AssetTotals()
			assets := dashLimit{Key: "assetCache", Used: total, State: "ok"}
			if budget > 0 {
				assets.Limit = &budget
			}
			assets.State = meterState(assets.Used, assets.Limit)
			cap.Limits = append(cap.Limits, assets)
			if free, ok := diskFree(s.spaces.DataDir()); ok {
				cap.DiskFreeBytes = &free
			}
		}
	} else {
		if usageOK {
			f := d.tenantFacts
			var lim quota.Tenant
			if s.quota != nil {
				lim = s.quota.Totals(d.ctx, d.tenant)
			}
			u := store.Usage{People: f.People, Spaces: f.Spaces, Bytes: f.Bytes, Pages: f.Pages}
			over, near := quota.OverTenant(u, lim), quota.NearTenant(u, lim)
			for _, m := range []struct {
				key   string
				used  int64
				limit *int64
			}{{quota.People, f.People, lim.People}, {quota.Spaces, f.Spaces, lim.Spaces}, {quota.Bytes, f.Bytes, lim.Bytes}, {quota.Pages, f.Pages, lim.Pages}} {
				st := "ok"
				if slices.Contains(over, m.key) {
					st = "over"
				} else if slices.Contains(near, m.key) {
					st = "near"
				}
				cap.Limits = append(cap.Limits, dashLimit{Key: m.key, Used: m.used, Limit: m.limit, State: st})
			}
			m, err := store.LastMeasured(d.ctx, d.q, store.InTenant(d.tenant))
			if err != nil {
				return nil, err
			}
			cap.MeasuredAt = atText(m)
		}
		if storageOK && s.settings != nil {
			limit, _ := s.settings.LimitOf(d.ctx, d.tenant, settings.StoragePinnedBytes)
			p := &dashPinned{Limit: limit}
			if v := series["pinnedBytes"]; v != nil {
				for i := len(v) - 1; i >= 0; i-- {
					if v[i] != nil {
						p.Used = v[i]
						break
					}
				}
			}
			if limit > 0 || (p.Used != nil && *p.Used > 0) {
				cap.Pinned = p
			}
		}
	}
	if usageOK {
		var ppl []store.MarkedUser
		var n int
		var more bool
		var err error
		ppl, n, more, err = store.MarkedUsers(d.ctx, d.q, d.sc, dashSample)
		if err != nil {
			return nil, err
		}
		people := &dashPeople{Count: n, More: more, Sample: []dashPerson{}}
		for _, m := range ppl {
			p := dashPerson{Tenant: m.TenantID, Over: orEmpty(m.Over), Near: orEmpty(m.Near)}
			p.User.ID, p.User.Username, p.User.Name = m.ID, m.Username, m.Name
			people.Sample = append(people.Sample, p)
		}
		cap.People = people
		cap.Series = &dashSeries{Days: days, Bytes: seriesOf(series, store.UsageKeyBytes, len(days)), Spaces: seriesOf(series, store.UsageKeySpaces, len(days)), People: seriesOf(series, store.UsageKeyPeople, len(days))}
		if !d.site {
			cap.Projection = d.projection(days, series, cap.Limits)
		}
	}
	return cap, nil
}

// meterState is how full a meter is: over above the limit, near from 90 % of it.
func meterState(used int64, limit *int64) string {
	switch {
	case limit == nil || *limit <= 0:
		return "ok"
	case used > *limit:
		return "over"
	case used*10 >= *limit*9:
		return "near"
	}
	return "ok"
}

// projection picks the soonest of the dates the steady totals reach their
// limits, or nil when none is worth saying.
func (d *dashCall) projection(days []string, series map[string][]*int64, limits []dashLimit) *dashProjection {
	var best *dashProjection
	for _, l := range limits {
		if l.Limit == nil || (l.Key != quota.Bytes && l.Key != quota.Spaces && l.Key != quota.People) {
			continue
		}
		p := project(days, series[l.Key], *l.Limit, d.now)
		if p == nil {
			continue
		}
		p.Key = l.Key
		if best == nil || p.ReachOn < best.ReachOn {
			best = p
		}
	}
	return best
}

// project says when a total that grows at the pace of its last days would reach
// its limit: only with at least dashMinBasis days that have a value, a slope
// above zero (a least-squares line through them), a total below the limit, and
// a date within a year. Anything else is nil: nothing is promised.
func project(days []string, vals []*int64, limit int64, now time.Time) *dashProjection {
	var n, sx, sy, sxx, sxy float64
	var last int64
	lastIdx := -1
	for i, v := range vals {
		if v == nil {
			continue
		}
		x, y := float64(i), float64(*v)
		n++
		sx, sy, sxx, sxy = sx+x, sy+y, sxx+x*x, sxy+x*y
		last, lastIdx = *v, i
	}
	if int(n) < dashMinBasis || limit <= 0 || last >= limit {
		return nil
	}
	den := n*sxx - sx*sx
	if den == 0 {
		return nil
	}
	slope := (n*sxy - sx*sy) / den
	if slope <= 0 {
		return nil
	}
	away := int(math.Ceil(float64(limit-last) / slope)) // days after the last day with a value
	if away < 0 || away > dashHorizon {
		return nil
	}
	lastDay, err := time.Parse(time.DateOnly, days[lastIdx])
	if err != nil {
		return nil
	}
	reach := lastDay.AddDate(0, 0, away)
	if reach.Sub(now) > dashHorizon*24*time.Hour {
		return nil
	}
	return &dashProjection{ReachOn: reach.Format(time.DateOnly), BasisDays: int(n)}
}

// activity is whether the server is used: people active and changes saved
// each day, and the calls of the last week.
func (d *dashCall) activity(days []string, series map[string][]*int64) *dashActivity {
	a := &dashActivity{Days: days}
	people := store.UsageKeyActivePeople
	if d.site {
		people = store.SiteKeyActiveAccounts
	}
	a.ActivePeople = seriesOf(series, people, len(days))
	a.Edits = seriesOf(series, store.UsageKeyEdits, len(days))
	sum := func(v []*int64) (n int64) {
		for _, x := range v[len(v)-7:] {
			if x != nil {
				n += *x
			}
		}
		return n
	}
	a.APIRequests7 = sum(seriesOf(series, store.UsageKeyAPIRequests, len(days)))
	a.MCPRequests7 = sum(seriesOf(series, store.UsageKeyMCPRequests, len(days)))
	return a
}

// sensitive is the newest sensitive actions of the audit: one range of a
// partial index, with the kinds only the server's administrators see left out
// for an organisation's.
func (d *dashCall) sensitive() (*dashSensitive, error) {
	s, c := d.s, d.c
	if s.auth == nil || !s.dashCan(c, authz.TenantAuditRead, d.tenant) {
		return nil, nil
	}
	sc := store.InTenant(d.tenant)
	if d.site {
		sc = store.AllTenants()
	}
	// ListAudit reads one row beyond the limit and cuts it: next says it was there.
	rows, next, err := s.auth.ListAudit(d.ctx, sc, store.AuditFilter{Sensitive: true, HideSite: !c.siteWide(authz.TenantAuditRead)}, dashSample)
	if err != nil {
		return nil, err
	}
	out := &dashSensitive{Items: []dashSensitiveItem{}, More: next != ""}
	for _, r := range rows {
		out.Items = append(out.Items, dashSensitiveItem{r.ID, rfc3339(r.At), r.Kind, r.Category, nullableStr(r.Capacity), nullableStr(r.Actor), r.Username})
	}
	return out, nil
}

// server is the process itself, all of it in memory: what adminStatus tells
// without its counts of spaces and people (those are walks of tables).
func (d *dashCall) server() *dashServer {
	s := d.s
	out := &dashServer{Version: s.opt.Version, Build: readBuild(s.opt.BuildTime), Database: string(s.opt.Store.Dialect()),
		StartedAt: rfc3339(s.started), UptimeSeconds: int64(time.Since(s.started) / time.Second), OpenSpaces: s.spaces.OpenCount()}
	out.Memory.Used, out.Memory.Budget = s.spaces.MemoryGauge()
	out.Restores.Running, out.Restores.Waiting = s.spaces.RestoreCounts()
	slots := index.BigSyncs()
	out.Rebuilds.Running, out.Rebuilds.Waiting, out.Rebuilds.Slots = slots.Running(), slots.Waiting(), slots.Slots()
	if free, ok := diskFree(s.spaces.DataDir()); ok {
		out.DiskFreeBytes = &free
	}
	return out
}
