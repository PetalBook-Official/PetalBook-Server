package spaces

import (
	"context"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// usageOffRecord is the last day a round found the usage overview off (site_records).
const usageOffRecord = "usage.offDay"

// SweepClientUsage writes, once a day, what the 7 and 30 days that ended yesterday came to in the usage overview,
// and who was at which version at the end of yesterday. It runs with the recycle bin's rounds; nothing is written
// while the overview is off, and a day it was found off on or after stays without versions.
func (m *Manager) SweepClientUsage(ctx context.Context) error {
	e, err := settings.Of(m.opt.Store).Get(ctx, "", settings.UsageOverview)
	if err != nil {
		return err
	}
	now, db := m.opt.Now().UTC(), m.opt.Store.Q()
	if on, _ := e.Value.(bool); !on {
		return store.SetSiteRecord(ctx, db, usageOffRecord, `"`+store.UsageDay(now)+`"`, now)
	}
	ended := now.Add(-24 * time.Hour)
	if err := m.opt.Store.WriteClientPeriods(ctx, ended); err != nil {
		return err
	}
	off, found, err := store.GetSiteRecord(ctx, db, usageOffRecord)
	if err != nil || found && off >= `"`+store.UsageDay(ended)+`"` {
		return err
	}
	return m.opt.Store.WriteVersionDay(ctx, ended)
}
