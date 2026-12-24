package api

import (
	"context"
	"sync"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/export"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
)

// Exports of a page, a folder or a space are streamed to the person who asks
// (Core's docs/api.md, "Exports and downloads"). They are the server's lowest
// priority: few and small, one at a time for a person and two on the whole
// server, and what is larger is not streamed at all.
const (
	// DefaultExportFiles and DefaultExportBytes are the most an export may hold
	// to be streamed.
	DefaultExportFiles = 2000
	DefaultExportBytes = 64 << 20
	// DefaultExportPerPerson and DefaultExportServerWide are how many exports are
	// sent at once.
	DefaultExportPerPerson  = 1
	DefaultExportServerWide = 2
	// DefaultExportPlansPerPerson and DefaultExportPlansServerWide are how many plans
	// are worked out at once: a plan reads the pages (up to the limits), so it has a
	// small place of its own, beside the downloads.
	DefaultExportPlansPerPerson  = 2
	DefaultExportPlansServerWide = 4
)

// ExportLimits are the limits of streamed exports; a field of zero is the default.
type ExportLimits struct {
	Files      int
	Bytes      int64
	PerPerson  int
	ServerWide int
	// PlansPerPerson and PlansServerWide are the same for plans.
	PlansPerPerson  int
	PlansServerWide int
}

func (l ExportLimits) withDefaults() ExportLimits {
	if l.Files <= 0 {
		l.Files = DefaultExportFiles
	}
	if l.Bytes <= 0 {
		l.Bytes = DefaultExportBytes
	}
	if l.PerPerson <= 0 {
		l.PerPerson = DefaultExportPerPerson
	}
	if l.ServerWide <= 0 {
		l.ServerWide = DefaultExportServerWide
	}
	if l.PlansPerPerson <= 0 {
		l.PlansPerPerson = DefaultExportPlansPerPerson
	}
	if l.PlansServerWide <= 0 {
		l.PlansServerWide = DefaultExportPlansServerWide
	}
	return l
}

// exportSlots counts the exports being sent, by person and on the whole server.
type exportSlots struct {
	mu     sync.Mutex
	byUser map[string]int
	total  int
}

// take reserves a place for the person; release gives it back.
func (e *exportSlots) take(user string, perPerson, serverWide int) (release func(), ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.byUser == nil {
		e.byUser = map[string]int{}
	}
	if e.total >= serverWide || e.byUser[user] >= perPerson {
		return nil, false
	}
	e.total++
	e.byUser[user]++
	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.total--
			if e.byUser[user]--; e.byUser[user] <= 0 {
				delete(e.byUser, user)
			}
		})
	}, true
}

// exportForbiddenError is a refusal of the policy exports.members.
type exportForbiddenError struct{ managersOnly bool }

func (e *exportForbiddenError) Error() string { return "exports are not allowed here" }

// exportsOpen says whether a person with this standing in a space of the tenant
// may download exports from it (exports.members). A setting that cannot be read
// is a refusal.
func (s *server) exportsOpen(ctx context.Context, tenant string, canManage bool) (ok, managersOnly bool, err error) {
	mode, err := s.settings.ExportsMembers(ctx, tenant)
	if err != nil {
		return false, false, err
	}
	switch mode {
	case settings.ExportReaders:
		return true, false, nil
	case settings.ExportManagers:
		return canManage, true, nil
	}
	return false, false, nil
}

// managesExports is whether the person counts as a manager of the space for
// exports.members. An administrator who is not a member does not: they have the
// text of a space open to its organisation as everyone there does. A job asks
// the same as it starts (spaces.mayStillExport, by ReadableSpace).
func managesExports(in spaces.Info) bool { return in.Perms.Has(perm.Manage) && !in.ViaAdmin }

// canExport is whether the person may download an export of the space, as the
// list of spaces says it.
func (s *server) canExport(ctx context.Context, in spaces.Info) bool {
	if s.single {
		return true
	}
	if !in.Perms.Has(perm.Read) || in.ViaAdmin && in.Viewing {
		return false // an administrator's view is a read, not a way to take a copy
	}
	ok, _, err := s.exportsOpen(ctx, in.TenantID, managesExports(in))
	return err == nil && ok
}

// ExportAllowed is the policy, for the plan and the download alike. A single-user
// server has no policy and no limits (it is the one person's own).
func (h serverHost) ExportAllowed(c *localapi.Call) (export.Limits, error) {
	if h.s.single {
		return export.Limits{}, nil
	}
	if callOf(c).viewAs != nil {
		// The route is not viewable, so this is not reached; a view as a person never exports.
		return export.Limits{}, &exportForbiddenError{}
	}
	sp := callOf(c).sp
	if sp == nil || sp.Info.Viewing {
		// An administrator's view of a space they are not in is a read, not a way to take a
		// copy, and a copy would leave no row: the administrators' exports are for that.
		return export.Limits{}, &exportForbiddenError{}
	}
	ok, managersOnly, err := h.s.exportsOpen(c.R.Context(), exportTenant(c), managesExports(sp.Info))
	if err != nil {
		return export.Limits{}, err
	}
	if !ok {
		return export.Limits{}, &exportForbiddenError{managersOnly: managersOnly}
	}
	l := h.s.exportLimits
	return export.Limits{MaxFiles: l.Files, MaxBytes: l.Bytes}, nil
}

// ExportDays (localapi.ExportKeeper) is exports.days of the organisation the space is in, the one a job
// of it is held by and whose value dates its expiry. A single-user server makes
// no jobs, so it says none.
func (h serverHost) ExportDays(c *localapi.Call) int {
	if h.s.single {
		return 0
	}
	return h.s.spaces.ExportDaysOf(c.R.Context(), exportTenant(c))
}

// exportTenant is the organisation an export of the call's space belongs to.
func exportTenant(c *localapi.Call) string {
	if c.Space.Tenant != "" {
		return c.Space.Tenant
	}
	return c.Tenant
}

// ExportSlot reserves the person's place among the exports being sent, or among
// the plans being worked out.
func (h serverHost) ExportSlot(c *localapi.Call, plan bool) (func(), bool) {
	if h.s.single {
		return func() {}, true
	}
	l := h.s.exportLimits
	if plan {
		return h.s.planSlots.take(c.UserID, l.PlansPerPerson, l.PlansServerWide)
	}
	return h.s.exportSlots.take(c.UserID, l.PerPerson, l.ServerWide)
}

// Exported writes the audit row of a download: one for a page (the downloads
// category, which is off unless a tenant turns it on), one for a folder or a
// space (the data category, which is always written).
func (h serverHost) Exported(c *localapi.Call, ev localapi.ExportEvent) {
	s := h.s
	sc := callOf(c)
	if s.auth == nil || sc.p == nil || sc.sp == nil {
		return
	}
	info := &sc.sp.Info
	if info.Viewing {
		return // refused before: ExportAllowed
	}
	tenant := info.TenantID
	if tenant == "" {
		tenant = sc.tenant()
	}
	kind := "export_created"
	detail := map[string]any{"space": info.ID, "scope": ev.Scope, "folder": ev.Folder, "format": ev.Format, "files": ev.Files, "bytes": ev.Bytes, "sent": ev.Sent, "outcome": ev.Outcome, "streamed": true}
	if ev.Missing > 0 {
		detail["missing"] = ev.Missing
	}
	if ev.Scope == "page" {
		kind = "page_downloaded"
		detail = map[string]any{"space": info.ID, "page": ev.Page, "format": ev.Format, "sent": ev.Sent, "outcome": ev.Outcome}
	}
	if !s.auth.AuditWanted(tenant, kind) {
		return
	}
	s.auth.AuditIn(sc.r.Context(), auth.AuditEvent{Kind: kind, Actor: sc.p.User.ID, User: sc.p.User.ID, Tenant: tenant, IP: s.auth.ClientAddr(sc.r), Detail: detail})
}
