package spaces

// A person's export of a space, made in the background (Core's docs/api.md,
// "Large exports as jobs"): the same files as a streamed download, written by
// engine/export to a file under DATA/exports, in the server's lowest-priority
// lane: one job at a time, on a thread of its own at the lowest priority, resting
// between pages and chunks. The limits here keep what people ask for, and what
// they keep, small.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// ExportCaps are the limits of exports. Each field that is not zero wins over the
// site's setting of the same limit (exports.queueMax, exports.diskShare and the
// three per person, see SetExportCapSettings), which is read when an export is asked
// for; a field of zero leaves it to the setting, and then to the default.
type ExportCaps struct {
	// ActivePerPerson is how many exports a person may have queued or running (2),
	// KeptPerPerson how many ready ones they keep (5), BytesPerPerson the size of
	// those and of the ones being written (2 GiB; their account data is not held by
	// it). The console's archives are not a person's: ActivePerPerson and
	// KeptPerPerson are, for them, the cap of one organisation, all its
	// administrators together, and the bytes are the server's only.
	ActivePerPerson int
	KeptPerPerson   int
	BytesPerPerson  int64
	// QueuedOnServer is how many exports may wait on the server together (50).
	QueuedOnServer int
	// ServerBytes, when set, is a ceiling of what exports may take together (the
	// site's setting exports.maxBytes is the other, 507 exports_full); FreeShare is
	// the share (a tenth) of the disk's free room, counted with what exports already
	// take, that they may use together. Past either: 507 insufficient_storage.
	ServerBytes int64
	FreeShare   float64
	// Free reports the free room of the data directory's disk; nil means the
	// share is not applied.
	Free func() (uint64, bool)
	// Duty is the share of one processor a job may spend (lowprio.DefaultDuty).
	Duty float64
}

// The defaults of ExportCaps.
const (
	DefaultExportActive      = 2
	DefaultExportKept        = 5
	DefaultExportPersonBytes = 2 << 30
	DefaultExportFreeShare   = 0.10
	DefaultExportQueued      = 50
)

// ExportCapSettings are the limits the site's settings give, as the tenant of an
// export has them: zero for one that could not be read.
type ExportCapSettings struct {
	ActivePerPerson, KeptPerPerson, QueuedOnServer int
	BytesPerPerson                                 int64
	// DiskShare is the share of the disk's free room, in (0, 1].
	DiskShare float64
}

// SetExportCapSettings gives the manager where to read the limits that the site's
// settings set, called whenever an export is asked for or made, so that a change
// applies without a restart.
func (m *Manager) SetExportCapSettings(f func(ctx context.Context, tenant string) ExportCapSettings) {
	m.exp.mu.Lock()
	m.exp.capSettings = f
	m.exp.mu.Unlock()
}

func (c ExportCaps) withDefaults() ExportCaps {
	if c.ActivePerPerson <= 0 {
		c.ActivePerPerson = DefaultExportActive
	}
	if c.KeptPerPerson <= 0 {
		c.KeptPerPerson = DefaultExportKept
	}
	if c.BytesPerPerson <= 0 {
		c.BytesPerPerson = DefaultExportPersonBytes
	}
	if c.QueuedOnServer <= 0 {
		c.QueuedOnServer = DefaultExportQueued
	}
	if c.FreeShare <= 0 {
		c.FreeShare = DefaultExportFreeShare
	}
	if c.Duty <= 0 {
		c.Duty = lowprio.DefaultDuty
	}
	return c
}

// SetExportCaps gives the manager the limits of exports.
func (m *Manager) SetExportCaps(c ExportCaps) {
	m.exp.mu.Lock()
	m.exp.caps = c
	m.exp.mu.Unlock()
}

// exportCaps are the limits in force for the tenant of an export: what SetExportCaps
// fixed, else the site's settings, else the defaults.
func (m *Manager) exportCaps(ctx context.Context, tenant string) ExportCaps {
	m.exp.mu.Lock()
	c := m.exp.caps
	f := m.exp.capSettings
	m.exp.mu.Unlock()
	if f != nil {
		set := f(ctx, tenant)
		if c.ActivePerPerson <= 0 {
			c.ActivePerPerson = set.ActivePerPerson
		}
		if c.KeptPerPerson <= 0 {
			c.KeptPerPerson = set.KeptPerPerson
		}
		if c.BytesPerPerson <= 0 {
			c.BytesPerPerson = set.BytesPerPerson
		}
		if c.QueuedOnServer <= 0 {
			c.QueuedOnServer = set.QueuedOnServer
		}
		if c.FreeShare <= 0 {
			c.FreeShare = set.DiskShare
		}
	}
	return c.withDefaults()
}

// ExportCapsOf is what a person may have in a tenant, for the list of their exports.
func (m *Manager) ExportCapsOf(ctx context.Context, tenant string) ExportCaps {
	return m.exportCaps(ctx, tenant)
}

// ExportDaysOf is how many days an export of the tenant is kept once made
// (exports.days), as stampExpiry dates it.
func (m *Manager) ExportDaysOf(ctx context.Context, tenant string) int {
	return m.exportLimits(ctx, tenant).Days
}

// ExportsPaused says that the data disk's free room is below the storage's emergency
// reserve (from the last measurement of the pressure controller, memory only; nothing
// is paused before the first one, or where the disk is not known): no new export is
// taken then and a job that writes one waits, see pauseExports.
func (m *Manager) ExportsPaused() bool {
	if m.single != nil {
		return false
	}
	p := m.Pressure()
	return p != nil && p.DiskKnown && p.DiskFree < p.Reserve
}

// exportResumeEvery is how often a job that waits for room looks again.
const exportResumeEvery = time.Second

// holdExport is the Hold of the pacer of an export job: while the disk's free room is
// below the reserve it waits, writing nothing, and goes on when room is back (or ends
// with the context).
func (m *Manager) holdExport(ctx context.Context) error {
	for m.ExportsPaused() {
		t := time.NewTimer(exportResumeEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	return ctx.Err()
}

// exportPacer is the pacer of an export job: it rests as lowprio says and holds while
// exports are paused.
func (m *Manager) exportPacer(duty float64) *lowprio.Pacer {
	return &lowprio.Pacer{Duty: duty, Hold: m.holdExport}
}

// serverRoom is how many bytes exports may take together now, given what they
// take (used).
func (c ExportCaps) serverRoom(used int64) int64 {
	room := c.ServerBytes
	if room <= 0 {
		room = math.MaxInt64
	}
	if c.Free != nil {
		if free, ok := c.Free(); ok {
			if share := int64(float64(free+uint64(max(used, 0))) * c.FreeShare); share < room {
				room = share
			}
		}
	}
	return room
}

// checkExportCaps refuses a new export that the limits do not allow; used is what
// the exports on the server take.
func (m *Manager) checkExportCaps(ctx context.Context, req ExportRequest, used int64) error {
	c := m.exportCaps(ctx, req.TenantID)
	if m.ExportsPaused() || used >= c.serverRoom(used) {
		return ErrNoStorage
	}
	queued, err := store.QueuedExports(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	if queued >= c.QueuedOnServer {
		return ErrExportQueueFull
	}
	// A console archive is held by the cap of its organisation (the administrators together),
	// not by a person's: its bytes are the server's only. The site's administrator's is held
	// by the server-wide caps only.
	if req.administration() && req.Capacity == "site_admin" {
		return nil
	}
	if req.administration() {
		use, err := store.AdminExportUseOf(ctx, m.opt.Store.Q(), req.TenantID, m.opt.Now())
		if err != nil {
			return err
		}
		if use.Active >= c.ActivePerPerson {
			return ErrExportPending
		}
		if use.Kept >= c.KeptPerPerson {
			return ErrExportLimit
		}
		return nil
	}
	use, err := store.MemberExportUseOf(ctx, m.opt.Store.Q(), req.By, m.opt.Now())
	if err != nil {
		return err
	}
	if use.Active >= c.ActivePerPerson {
		return ErrExportPending
	}
	// A person's account data is theirs to have: the bytes do not hold it back.
	if use.Kept >= c.KeptPerPerson || (!req.Account && use.Bytes >= c.BytesPerPerson) {
		return ErrExportLimit
	}
	return nil
}

// exportFailure is what a failed export tells its person: a code and a plain
// sentence of the same error, never a path or a system's error (the real one is
// logged).
func exportFailure(err error) (code, message string) {
	switch {
	case errors.Is(err, ErrExportsFull):
		return export.FailedFull, "The exports already take the room they may. Delete one, or try again later."
	case errors.Is(err, export.ErrEmpty):
		return export.FailedNoPages, "There are no pages to export there."
	case errors.Is(err, space.ErrNotFound), errors.Is(err, ErrNotFound):
		return export.FailedNotFound, "The space or the folder is not there any more."
	case errors.Is(err, ErrExportDenied):
		return export.FailedForbidden, "You can no longer export this space."
	case errors.Is(err, ErrDisabled):
		return export.FailedDisabled, "The space is switched off."
	case errors.Is(err, context.Canceled):
		return export.FailedCanceled, "The export was canceled."
	}
	return export.FailedOther, "The server could not make the export. Try again later."
}

// exportMessage is the sentence of exportFailure.
func exportMessage(err error) string {
	_, message := exportFailure(err)
	return message
}

// keepFailure puts the code of why an export failed into its job's result. An
// export whose context has ended was stopped, by a person or by the server, and
// the state it ends in says so (ExportErrorCode).
func keepFailure(ctx context.Context, p *jobs.Progress, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	code, _ := exportFailure(err)
	b, _ := json.Marshal(store.ExportResult{ErrorCode: code})
	p.SetResult(b)
}

// ExportErrorCode is why an export job failed, "" for one that did not.
func ExportErrorCode(j *store.Job) string {
	switch j.State {
	case store.JobQueued, store.JobRunning, store.JobDone:
		return ""
	case store.JobCancelled:
		return export.FailedCanceled
	case store.JobInterrupted:
		return export.FailedInterrupted
	}
	if code := store.ExportResultOf(j).ErrorCode; code != "" {
		return code
	}
	// Nothing was written but the state: a start gave up on one that a stop broke.
	if j.Error == "" && len(j.Failed) == 0 {
		return export.FailedInterrupted
	}
	return export.FailedOther
}

// runSpaceExport makes the export of one space, on a thread of its own at the
// lowest priority.
func (m *Manager) runSpaceExport(ctx context.Context, j *store.Job, p *jobs.Progress) (err error) {
	lowprio.Run(func() { err = m.spaceExport(ctx, j, p) })
	keepFailure(ctx, p, err)
	if err != nil && !errors.Is(err, context.Canceled) {
		m.log.Warn("an export of a space failed", "export", j.ID, "error", err)
		return errors.New(exportMessage(err))
	}
	return err
}

func (m *Manager) spaceExport(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	if err := m.holdExport(ctx); err != nil {
		return err
	}
	params := store.ExportParamsOf(j)
	if len(params.Spaces) != 1 {
		return errors.New("export: one space")
	}
	src := params.Spaces[0]
	// The person may have lost the space, or the right to export it, while this waited.
	if err := m.mayStillExport(ctx, j, src); err != nil {
		return err
	}
	c := m.exportCaps(ctx, j.TenantID)
	lim := m.exportLimits(ctx, j.TenantID)
	used, err := store.ExportBytes(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	room := min(lim.Bytes, c.serverRoom(used)) - used
	{
		// What the person's other exports take (this one's bytes so far are none: it starts from nothing).
		use, err := store.MemberExportUseOf(ctx, m.opt.Store.Q(), j.MadeBy, m.opt.Now())
		if err != nil {
			return err
		}
		room = min(room, c.BytesPerPerson-use.Bytes)
	}
	if room <= 0 {
		return ErrExportsFull
	}
	if err := os.MkdirAll(m.exportsDir(), 0o755); err != nil {
		return err
	}
	sp, release, err := m.acquire(ctx, src.SpaceID, false)
	if err != nil {
		return err
	}
	defer release()
	m.exportAssetsReady(ctx, src.SpaceID)
	pace := m.exportPacer(c.Duty)
	wctx, retry, err := m.wantedOf(ctx, src.SpaceID)
	if err != nil {
		return err
	}
	req := export.Request{Folder: params.Folder, Format: export.Format(params.Format), Name: src.Name, Lang: m.userLang(ctx, j.MadeBy), Pace: pace.Wait, Retry: retry}
	ex, err := export.Prepare(ctx, sp, req, export.Limits{})
	if err != nil {
		return err
	}
	p.SetTotal(int64(ex.Files), ex.Bytes)
	final := filepath.Join(m.exportsDir(), j.ID+".zip")
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cw := &countWriter{w: &lowprio.Writer{W: f, Ctx: ctx, Pacer: pace, Progress: func(n int64) { p.Step(0, n) }}, room: room}
	err = ex.Write(wctx, cw)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		os.Remove(tmp)
		if cw.over {
			err = ErrExportsFull
		}
		return err
	}
	p.Step(0, 0)
	// A person's lines are only paths, and have no code.
	missing := ex.Missing()
	b, _ := json.Marshal(exportResult(j.ID, missing, make([]export.Lack, len(missing)), len(missing)))
	p.SetResult(b)
	return nil
}

// SetExportPolicy gives the manager the policy exports.members: whether a person who may
// manage the space (or not) may export a space of the tenant. A server without one lets
// whoever reads export.
func (m *Manager) SetExportPolicy(f func(ctx context.Context, tenant string, canManage bool) (bool, error)) {
	m.exp.mu.Lock()
	m.exp.policy = f
	m.exp.mu.Unlock()
}

// AdminExportSource is one source of an administration's export, as SetAdminExportCheck asks about it.
type AdminExportSource struct {
	// Tenant is the organisation the space is in now.
	Tenant   string
	Personal bool
	History  bool
}

// SetAdminExportCheck sets the question an administration's export asks for each of its
// spaces when it runs: may the person who asked for it (j.MadeBy) still export this one?
func (m *Manager) SetAdminExportCheck(f func(ctx context.Context, j *store.Job, src AdminExportSource) (bool, error)) {
	m.exp.mu.Lock()
	m.exp.adminCheck = f
	m.exp.mu.Unlock()
}

// mayStillExport asks again, as the job starts, what the person who asked could do when
// they asked. A person's export: they still read the space (not as an administrator's view)
// and the policy still lets them export it. An administrator's: they still have the right
// (SetAdminExportCheck), and unless the export is the site's own (SiteOnly) the space (or
// recycled space) is still in its tenant.
func (m *Manager) mayStillExport(ctx context.Context, j *store.Job, src store.ExportSource) error {
	if j.Capacity != store.MemberCapacity {
		return m.adminMayStillExport(ctx, j, src)
	}
	// Asked of the one space: one that is open to their organisation need not be in their list.
	in, ok, err := m.ReadableSpace(ctx, j.MadeBy, src.SpaceID)
	if err != nil {
		return err
	}
	if !ok || !in.Perms.Has(perm.Read) || in.Viewing {
		return ErrExportDenied
	}
	m.exp.mu.Lock()
	policy := m.exp.policy
	m.exp.mu.Unlock()
	if policy != nil {
		ok, err := policy(ctx, in.TenantID, in.Perms.Has(perm.Manage))
		if err != nil {
			return err
		}
		if !ok {
			return ErrExportDenied
		}
	}
	return nil
}

func (m *Manager) adminMayStillExport(ctx context.Context, j *store.Job, src store.ExportSource) error {
	from := AdminExportSource{History: store.ExportParamsOf(j).History}
	if src.Item != "" {
		it, err := store.GetRecycleItem(ctx, m.opt.Store.Q(), store.AllTenants(), src.Item, true)
		if err != nil {
			return err
		}
		from.Tenant, from.Personal = it.TenantID, it.Personal
	} else {
		sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), src.Space)
		if err != nil {
			return err
		}
		from.Tenant, from.Personal = sp.TenantID, sp.Personal
	}
	// What the administrators of the job's organisation can download is of that organisation,
	// also when the site's administrator made it looking at the organisation alone.
	if !j.SiteOnly && from.Tenant != j.TenantID {
		return ErrExportDenied
	}
	m.exp.mu.Lock()
	check := m.exp.adminCheck
	m.exp.mu.Unlock()
	if check == nil {
		return nil
	}
	ok, err := check(ctx, j, from)
	if err != nil {
		return err
	}
	if !ok {
		return ErrExportDenied
	}
	return nil
}

// stampExpiry gives an export that ended the days of its keeping, counted from now (exports.days
// as its tenant has it): the days of a queued one do not run while it waits.
func (m *Manager) stampExpiry(ctx context.Context, j *store.Job) {
	days := m.exportLimits(ctx, j.TenantID).Days
	if err := store.StampExportExpiry(context.WithoutCancel(ctx), m.opt.Store.Q(), j.ID, m.opt.Now().Add(time.Duration(days)*24*time.Hour)); err != nil {
		m.log.Warn("could not set the days of an export", "export", j.ID, "error", err)
	}
}

// exportEnded tells the person who asked for an export that it is ready or failed. A
// cancelled or interrupted one says nothing; nor does one that was deleted while it ran (and
// finished all the same): its file and row go at once.
func (m *Manager) exportEnded(ctx context.Context, j *store.Job) {
	if j.State != store.JobDone && j.State != store.JobFailed {
		return
	}
	if j.State == store.JobFailed {
		// Whole, when only its end could not be recorded: no failed export has a file.
		m.removeExportFiles(j)
	}
	m.stampExpiry(ctx, j)
	cur, err := store.GetJob(ctx, m.opt.Store.Q(), store.AllTenants(), j.ID)
	if err != nil {
		return
	}
	if !cur.Expires.IsZero() && !cur.Expires.After(m.opt.Now()) {
		m.DeleteExportFile(cur)
		if err := store.DeleteJob(context.WithoutCancel(ctx), m.opt.Store.Q(), j.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			m.log.Warn("could not delete an export that was deleted while it ran", "export", j.ID, "error", err)
		}
		return
	}
	params := store.ExportParamsOf(j)
	account := j.Subject == store.ExportSubjectAccount
	if len(params.Spaces) == 0 && !account {
		return
	}
	now := m.opt.Now()
	var ev notify.Event
	ids, names := make([]string, 0, len(params.Spaces)), make([]string, 0, len(params.Spaces))
	for _, s := range params.Spaces {
		ids, names = append(ids, s.SpaceID), append(names, s.Name)
	}
	var detail, payload map[string]any
	switch {
	case account:
		// The person's account data: of no space.
		detail = map[string]any{"export": j.ID, "space": "", "format": "account", "kind": "account"}
		payload = map[string]any{"export": j.ID, "space": "", "name": "", "format": "account"}
	default:
		detail = map[string]any{"export": j.ID, "space": ids[0], "folder": params.Folder, "format": params.Format}
		payload = map[string]any{"export": j.ID, "space": ids[0], "name": strings.Join(names, ", "), "format": params.Format}
	}
	admin := !account && params.Format == ""
	if admin {
		// The administration's: the full archive of one or more spaces.
		detail["spaces"], detail["names"], detail["format"] = ids, names, "archive"
		payload["format"], payload["admin"], payload["count"] = "archive", true, len(ids)
	}
	missing := store.ExportResultOf(cur).Missing
	switch j.State {
	case store.JobDone:
		ev = notify.ExportReady
		if missing > 0 {
			detail["missing"], payload["missing"] = missing, missing
		}
		detail["bytes"] = j.BytesDone
		payload["bytes"], payload["expires"] = j.BytesDone, cur.Expires.UTC().Format(time.RFC3339)
	default:
		ev = notify.ExportFailed
		detail["error"] = j.Error
		payload["error"] = j.Error
		payload["errorCode"] = ExportErrorCode(j)
	}
	to := []string{j.MadeBy}
	if admin && j.State == store.JobDone && missing == 0 {
		// The administration's export that is ready is not told (the console
		// lists it); one that failed still is, and one that lacks files.
		to = nil
	}
	if err := notify.WithAudit(context.WithoutCancel(ctx), m.opt.Store.Q(), ev, notify.Entry{
		Actor: j.MadeBy, User: j.MadeBy, Username: j.MadeByName, Tenant: j.TenantID, Ref: j.ID, To: to, Now: now, Detail: detail, Payload: payload,
	}); err != nil {
		m.log.Warn("could not tell a person that their export ended", "export", j.ID, "error", err)
	}
}

// CancelExport stops an export that is queued or running (the runner ends it
// cancelled once its handler returns); jobs.ErrEnded when it had ended.
func (m *Manager) CancelExport(ctx context.Context, id string) error {
	return m.runner().Cancel(ctx, store.AllTenants(), id)
}
