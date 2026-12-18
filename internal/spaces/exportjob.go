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
	"path"
	"path/filepath"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/store"
)

// ExportCaps are the limits of exports; a field of zero is the default.
type ExportCaps struct {
	// ActivePerPerson is how many exports a person may have queued or running (2),
	// KeptPerPerson how many ready ones they keep (5), BytesPerPerson the size of
	// those and of the ones being written (2 GiB): the last two are for a person's
	// exports of spaces; the administration's copies are not held to them.
	ActivePerPerson int
	KeptPerPerson   int
	BytesPerPerson  int64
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
)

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

func (m *Manager) exportCaps() ExportCaps {
	m.exp.mu.Lock()
	c := m.exp.caps
	m.exp.mu.Unlock()
	return c.withDefaults()
}

// ExportCapsOf is what a person may have, for the list of their exports.
func (m *Manager) ExportCapsOf() ExportCaps { return m.exportCaps() }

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
	c := m.exportCaps()
	if used >= c.serverRoom(used) {
		return ErrNoStorage
	}
	use, err := store.MemberExportUseOf(ctx, m.opt.Store.Q(), req.By)
	if err != nil {
		return err
	}
	if use.Active >= c.ActivePerPerson {
		return ErrExportPending
	}
	if req.Capacity == store.MemberCapacity && (use.Kept >= c.KeptPerPerson || use.Bytes >= c.BytesPerPerson) {
		return ErrExportLimit
	}
	return nil
}

// exportMessage is what a failed export tells its person: a plain sentence, never a
// path or a system's error (the real one is logged).
func exportMessage(err error) string {
	switch {
	case errors.Is(err, ErrExportsFull):
		return "The exports already take the room they may. Delete one, or try again later."
	case errors.Is(err, export.ErrEmpty):
		return "There are no pages to export there."
	case errors.Is(err, space.ErrNotFound), errors.Is(err, ErrNotFound):
		return "The space or the folder is not there any more."
	case errors.Is(err, ErrDisabled):
		return "The space is switched off."
	case errors.Is(err, context.Canceled):
		return "The export was canceled."
	}
	return "The server could not make the export. Try again later."
}

// runSpaceExport makes the export of one space, on a thread of its own at the
// lowest priority.
func (m *Manager) runSpaceExport(ctx context.Context, j *store.Job, p *jobs.Progress) (err error) {
	lowprio.Run(func() { err = m.spaceExport(ctx, j, p) })
	if err != nil && !errors.Is(err, context.Canceled) {
		m.log.Warn("an export of a space failed", "export", j.ID, "error", err)
		return errors.New(exportMessage(err))
	}
	return err
}

func (m *Manager) spaceExport(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	params := store.ExportParamsOf(j)
	if len(params.Spaces) != 1 {
		return errors.New("export: one space")
	}
	src := params.Spaces[0]
	c := m.exportCaps()
	lim := m.exportLimits(ctx, j.TenantID)
	used, err := store.ExportBytes(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	room := min(lim.Bytes, c.serverRoom(used)) - used
	if j.Capacity == store.MemberCapacity {
		use, err := store.MemberExportUseOf(ctx, m.opt.Store.Q(), j.MadeBy)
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
	pace := &lowprio.Pacer{Duty: c.Duty}
	req := export.Request{Folder: params.Folder, Format: export.Format(params.Format), Name: src.Name, Pace: pace.Wait}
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
	err = ex.Write(ctx, cw)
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
	res := store.ExportResult{Path: path.Join("exports", j.ID+".zip")}
	b, _ := json.Marshal(res)
	p.SetResult(b)
	return nil
}

// exportEnded tells the person who asked for an export of a space that it is ready
// or failed. A cancelled or interrupted one says nothing.
func (m *Manager) exportEnded(ctx context.Context, j *store.Job) {
	params := store.ExportParamsOf(j)
	if params.Format == "" || j.Capacity != store.MemberCapacity || len(params.Spaces) != 1 {
		return
	}
	src := params.Spaces[0]
	now := m.opt.Now()
	var ev notify.Event
	detail := map[string]any{"export": j.ID, "space": src.SpaceID, "folder": params.Folder, "format": params.Format}
	payload := map[string]any{"export": j.ID, "space": src.SpaceID, "name": src.Name}
	switch j.State {
	case store.JobDone:
		ev = notify.ExportReady
		detail["bytes"] = j.BytesDone
		payload["format"], payload["bytes"], payload["expires"] = params.Format, j.BytesDone, j.Expires.UTC().Format(time.RFC3339)
	case store.JobFailed:
		ev = notify.ExportFailed
		detail["error"] = j.Error
		payload["error"] = j.Error
	default:
		return
	}
	if err := notify.WithAudit(context.WithoutCancel(ctx), m.opt.Store.Q(), ev, notify.Entry{
		Actor: j.MadeBy, User: j.MadeBy, Username: j.MadeByName, Tenant: j.TenantID, Ref: j.ID, To: []string{j.MadeBy}, Now: now, Detail: detail, Payload: payload,
	}); err != nil {
		m.log.Warn("could not tell a person that their export ended", "export", j.ID, "error", err)
	}
}

// CancelExport stops an export that is queued or running (the runner ends it
// cancelled once its handler returns); jobs.ErrEnded when it had ended.
func (m *Manager) CancelExport(ctx context.Context, id string) error {
	return m.runner().Cancel(ctx, store.AllTenants(), id)
}
