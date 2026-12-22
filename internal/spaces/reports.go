package spaces

import (
	"context"
	"time"

	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/store"
)

// The daily upkeep of reports (Core's docs/api.md, "Reports and content rules"): closed ones whose days are over go,
// with their files; an organisation's open one that nobody there can handle any more goes to the site; and files no
// report names are removed.

const (
	reportBatch     = 200
	reportFileGrace = time.Hour
)

// SweepReports runs that upkeep. It is part of the recycle bin's daily run.
func (m *Manager) SweepReports(ctx context.Context) error {
	q := m.opt.Store.Q()
	files := moderation.FilesIn(m.opt.DataDir)
	now := m.opt.Now()
	for ctx.Err() == nil {
		gone, n, err := store.DeleteExpiredReports(ctx, q, now, reportBatch)
		if err != nil {
			return err
		}
		files.Remove(gone...)
		if n < reportBatch {
			break
		}
	}
	if err := m.routeUnhandledReports(ctx, files); err != nil {
		return err
	}
	keep := map[string]bool{}
	if err := store.ReportFileNames(ctx, q, func(name string) { keep[name] = true }); err != nil {
		return err
	}
	// A file whose row is being written is younger than an hour.
	return files.Sweep(keep, now, reportFileGrace)
}

// routeUnhandledReports hands the site every open report of an organisation that nobody there may handle.
func (m *Manager) routeUnhandledReports(ctx context.Context, files *moderation.Files) error {
	q := m.opt.Store.Q()
	tenant, key := "", ""
	for ctx.Err() == nil {
		rows, err := store.OpenOrganisationReports(ctx, q, tenant, key, reportBatch)
		if err != nil {
			return err
		}
		for _, r := range rows {
			tenant, key = r.Tenant, r.TargetKey
			excl := store.ReportExclusion{Person: r.Person, Space: r.SpaceID, Report: r.ID}
			ids, err := m.opt.Store.ReportHandlers(ctx, q, r.Tenant, excl, 1)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				continue
			}
			var dropped []string
			err = m.opt.Store.Tx(ctx, func(q store.Q) error {
				_, gone, err := store.MoveReport(ctx, q, r.ID, store.ReportToSite, store.DefaultTenantID)
				if err != nil {
					return err
				}
				dropped = gone
				readers, err := m.opt.Store.ReportHandlers(ctx, q, "", excl, store.ReportReaders)
				if err != nil {
					return err
				}
				_, err = store.ReportReceived(ctx, q, store.DefaultTenantID, store.ReportToSite, "site", readers, r.Category == store.ReportChildSafety, m.opt.Now())
				return err
			})
			if err != nil {
				return err
			}
			files.Remove(dropped...)
		}
		if len(rows) < reportBatch {
			break
		}
	}
	return ctx.Err()
}
