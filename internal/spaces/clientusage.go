package spaces

import (
	"context"
	"time"

	"petalbook.app/server/internal/settings"
)

// SweepClientUsage writes what the 7 and 30 days that ended yesterday came to in the usage overview, once a day.
// It runs with the recycle bin's rounds; nothing is written while the overview is off.
func (m *Manager) SweepClientUsage(ctx context.Context) error {
	e, err := settings.Of(m.opt.Store).Get(ctx, "", settings.UsageOverview)
	if err != nil {
		return err
	}
	if on, _ := e.Value.(bool); !on {
		return nil
	}
	return m.opt.Store.WriteClientPeriods(ctx, m.opt.Now().UTC().Add(-24*time.Hour))
}
