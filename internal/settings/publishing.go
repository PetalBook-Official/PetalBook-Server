package settings

import "context"

// PublishingRule is what the layers above a space say of one publishing target
// (PublishingSite or PublishingGithubPages) for a tenant ("" for the site alone):
// the default a space with no value of its own gets, and what it may choose.
type PublishingRule struct {
	// Default is the value a space that has none gets (a lock makes it the
	// only one).
	Default bool
	// Locked: the layers above fix the value; the space's own is not read.
	Locked bool
	// OnlyOff: the space may turn the target off, not on.
	OnlyOff bool
}

// Offered says whether a space may have the target on: not while a layer
// locks it off or restricts it to off.
func (r PublishingRule) Offered() bool {
	if r.Locked {
		return r.Default
	}
	return !r.OnlyOff
}

// On is whether the target is on for a space whose own value is own (nil: it has none).
func (r PublishingRule) On(own *bool) bool {
	switch {
	case r.Locked:
		return r.Default
	case own == nil:
		return r.Default && !r.OnlyOff
	}
	return *own && !r.OnlyOff
}

// PublishingRule reads the tenant's cached settings: no query.
func (s *Service) PublishingRule(ctx context.Context, tenant, key string) (PublishingRule, error) {
	e, err := s.Get(ctx, tenant, key)
	if err != nil {
		return PublishingRule{}, err
	}
	var r PublishingRule
	r.Default, _ = e.Value.(bool)
	r.Locked = e.Below.Mode == Lock
	r.OnlyOff = e.Below.Mode == Restrict && len(e.Below.Options) == 1 && e.Below.Options[0] == false
	// A public page is one that anyone can open: where pages may not be opened that far, the target is off.
	max, _, err := s.PageLimit(ctx, tenant)
	if err != nil {
		return PublishingRule{}, err
	}
	if max < StepAnyone {
		r.Locked, r.Default = true, false
	}
	return r, nil
}

// ExportsMembers is who may download an export of a space of the tenant ("" for
// the site alone): ExportReaders, ExportManagers or ExportOff. It reads the
// tenant's cached settings: no query. A value that is none of those (a
// definition from a newer version) counts as ExportOff.
func (s *Service) ExportsMembers(ctx context.Context, tenant string) (string, error) {
	e, err := s.Get(ctx, tenant, ExportsMembers)
	if err != nil {
		return ExportOff, err
	}
	v, _ := e.Value.(string)
	switch v {
	case ExportReaders, ExportManagers, ExportOff:
		return v, nil
	}
	return ExportOff, nil
}
