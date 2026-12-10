package settings

import (
	"context"

	"petalbook.app/core/engine/space"
)

// AutoCleanupRule is what the layers above a space say of its automatic cleanup
// of attachments (AttachmentsAutoCleanup and AttachmentsAutoCleanupDays) for a
// tenant ("" for the site alone): the default a space that sets none gets, and
// a lock or a restriction on each. It reads the tenant's cached settings: no
// query.
func (s *Service) AutoCleanupRule(ctx context.Context, tenant string) (space.AutoCleanupRule, error) {
	on, err := s.Get(ctx, tenant, AttachmentsAutoCleanup)
	if err != nil {
		return space.AutoCleanupRule{}, err
	}
	days, err := s.Get(ctx, tenant, AttachmentsAutoCleanupDays)
	if err != nil {
		return space.AutoCleanupRule{}, err
	}
	var r space.AutoCleanupRule
	r.Enabled, _ = on.Value.(bool)
	r.EnabledBy = string(on.Source)
	r.EnabledLocked = on.Below.Mode == Lock
	r.EnabledOnlyOff = on.Below.Mode == Restrict && len(on.Below.Options) == 1 && on.Below.Options[0] == false
	if n, ok := toInt(days.Value); ok {
		r.Days = int(n)
	}
	r.DaysBy = string(days.Source)
	r.DaysLocked = days.Below.Mode == Lock
	if days.Below.Mode == Restrict && days.Below.Max != nil {
		r.DaysMax = int(*days.Below.Max)
	}
	return r, nil
}
