package spaces

// Quotas of spaces (milestone 3.3, docs/api.md "Quotas"). The one quota that is
// refused is the number of spaces: a person's own and a tenant's. It is checked
// when a space is made against the usage table, which is kept by the
// statements that make, delete and hand over spaces (internal/store/usage.go),
// so the check is one primary-key lookup of the person's row (and one of the
// tenant's, when the tenant has a limit), however many spaces there are.
//
// Bytes and pages are measured in the background (sizes.go) and only warn:
// after each measurement, after a space is made, deleted or handed to another
// first owner (a transfer, a change of members), and after the daily recount of
// every row, a hook is told whom the numbers reached, and the code that owns the
// limits (the API) looks at them.

import (
	"context"
	"fmt"
	"time"

	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/store"
)

// DefaultRecountEvery is how often the usage table is recounted.
const DefaultRecountEvery = 24 * time.Hour

// SpaceLimits are how many spaces a person may own and a tenant may have; 0 is
// no limit.
type SpaceLimits struct {
	Person, Tenant int64
}

// UsageEvent says whose usage changed in the background: the people and tenants
// a measurement reached, or Everyone after a recount.
type UsageEvent struct {
	Touched  []store.Touched
	Everyone bool
}

type quotaHooks struct {
	limits func(ctx context.Context, u store.User, tenant string) (SpaceLimits, error)
	usage  func(ctx context.Context, ev UsageEvent)
}

// SetQuota installs what the manager cannot know: the limits in force for a
// person (limits) and the code to tell when usage changed in the background
// (usage); either may be nil. Call it before serving.
func (m *Manager) SetQuota(limits func(ctx context.Context, u store.User, tenant string) (SpaceLimits, error), usage func(ctx context.Context, ev UsageEvent)) {
	m.quota = quotaHooks{limits: limits, usage: usage}
	if usage != nil {
		// A space that moves to storage that is not counted (or back) changes its owner's and its tenant's rows
		// in the transaction that does it: they are looked at again when it commits.
		m.opt.Store.OnUsageSettled(func(ctx context.Context, touched []store.Touched) {
			usage(ctx, UsageEvent{Touched: touched})
		})
	}
}

// ReadOnly says a space is read only because a byte or page quota it counts
// toward is over: which quota ("bytes" or "pages"), whose ("person": the first
// owner's own limit; "tenant": the organisation's total), the limit and what is
// used.
type ReadOnly struct {
	Quota, Scope string
	Limit, Used  int64
}

// ReadOnlyHooks are what the manager asks the quota service about read only
// spaces, all from memory or one row each: OfSpace says whether a space (by its
// id and its tenant) is read only; OfPerson whether a person's new spaces in a
// tenant are refused (the person's own limit, then the tenant's total); Room
// whether bytes about to be added to a space would take its first owner or its
// tenant over a byte limit (the stored bytes plus extra; one row each).
type ReadOnlyHooks struct {
	OfSpace  func(spaceID, tenant string) *ReadOnly
	OfPerson func(tenant, userID string) *ReadOnly
	// (percent of the limit is what may be filled.) under, if not nil, is what
	// uploads under way may still add: to the person, and to the tenant.
	Room func(ctx context.Context, spaceID, tenant string, extra int64, attachment bool, percent int64, under func(userID string) (person, total int64)) (*ReadOnly, error)
	// ToDisk is Room for attachments that come to the server's disk from a place where
	// they may not count: there they do, whatever the space's place is now.
	ToDisk func(ctx context.Context, spaceID string, extra int64, under func(userID string) (person, total int64)) (*ReadOnly, error)
}

// SetReadOnly installs them; nil functions mean none is refused. Call it before
// serving.
func (m *Manager) SetReadOnly(h ReadOnlyHooks) { m.readOnlyHooks = h }

// CheckQuotaRoom refuses (507 quota_exceeded) bytes about to be added to a
// space that would take the person it counts for, or its tenant, over a byte
// limit. Not for the engine of one space.
func (m *Manager) CheckQuotaRoom(ctx context.Context, h *Handle, extra int64, attachment bool) error {
	if m.single != nil || m.readOnlyHooks.Room == nil || extra <= 0 {
		return nil
	}
	ro, err := m.readOnlyHooks.Room(ctx, h.Info.ID, h.Info.TenantID, extra, attachment, 100, nil)
	if err != nil || ro == nil {
		return err
	}
	return ReadOnlyErrorTo(ro, h.Info.LinkOnly)
}

// OutsideQuotaPercent is how much of a quota the people from outside the
// organisation can fill: what they add never makes the space read only for its
// members.
const OutsideQuotaPercent = 90

// CheckOutsideRoom is CheckQuotaRoom for somebody from outside the space's
// organisation, and refuses while the space is read only.
func (m *Manager) CheckOutsideRoom(ctx context.Context, spaceID, tenant string, extra int64, attachment bool) error {
	ro, err := m.OutsideReadOnly(ctx, spaceID, tenant, extra, attachment)
	if err != nil || ro == nil {
		return err
	}
	return ReadOnlyErrorTo(ro, true)
}

// OutsideReadOnly is what keeps somebody from outside from adding extra bytes, nil
// for nothing.
func (m *Manager) OutsideReadOnly(ctx context.Context, spaceID, tenant string, extra int64, attachment bool) (*ReadOnly, error) {
	ro := m.ReadOnlyOf(spaceID, tenant)
	if ro != nil || m.single != nil || m.readOnlyHooks.Room == nil {
		return ro, nil
	}
	return m.readOnlyHooks.Room(ctx, spaceID, tenant, extra, attachment, OutsideQuotaPercent, nil)
}

// ReadOnlyOf says whether a space is read only over a quota, from the marks in
// memory: no query, no file.
func (m *Manager) ReadOnlyOf(spaceID, tenant string) *ReadOnly {
	if m.readOnlyHooks.OfSpace == nil || m.single != nil {
		return nil
	}
	return m.readOnlyHooks.OfSpace(spaceID, tenant)
}

// QuotaError is the refusal of a space over a limit. It is an ErrLimit.
type QuotaError struct {
	// Quota is what ran out ("spaces"), Limit what it is, Used what is used.
	Quota       string
	Limit, Used int64
	// Tenant is true when it is the tenant's total, not the person's.
	Tenant bool
	// ReadOnly: the space or the person is over a byte or page limit, so the
	// write is refused.
	ReadOnly bool
	// Incoming: what a move into the organisation would add takes it over its
	// total (5.14 part 3); refused with 507 as the read only ones are.
	Incoming bool
	// Quiet: whoever is refused has not the space, but a link or one page of it. They
	// are not told whose limit it is, which, or how much.
	Quiet bool
}

// quietly is the refusal as somebody is told it who has not the space.
func (e *QuotaError) quietly(quiet bool) *QuotaError {
	e.Quiet = quiet
	return e
}

// ReadOnlyErrorTo is ReadOnlyError as it is told to somebody: quiet for who has not
// the space.
func ReadOnlyErrorTo(r *ReadOnly, quiet bool) *QuotaError { return ReadOnlyError(r).quietly(quiet) }

// Scope is whose limit it is, "person" or "tenant".
func (e *QuotaError) Scope() string {
	if e.Tenant {
		return "tenant"
	}
	return "person"
}

// Refusal is the status of the answer, and whether it says whose limit it is:
// 507 for a write into a read only space, or a new space while bytes or pages
// are over (ReadOnly); 403 for the number of spaces, and for what moving a space
// would add to an organisation's bytes.
func (e *QuotaError) Refusal() (status int, withScope bool) {
	if e.ReadOnly || e.Incoming {
		return 507, true
	}
	return 403, false
}

// ReadOnlyError is the QuotaError of a space that is read only.
func ReadOnlyError(r *ReadOnly) *QuotaError {
	return &QuotaError{Quota: r.Quota, Limit: r.Limit, Used: r.Used, Tenant: r.Scope == "tenant", ReadOnly: true}
}

func (e *QuotaError) Error() string {
	if e.Quiet {
		return fmt.Sprintf("%v: this space takes no more from people outside it for now", ErrLimit)
	}
	if e.ReadOnly {
		who := "you are"
		if e.Tenant {
			who = "this organization is"
		}
		return fmt.Sprintf("%v: %s over the limit of %d %s (%d used), so spaces cannot be written to or made until some is freed", ErrLimit, who, e.Limit, e.Quota, e.Used)
	}
	if e.Incoming {
		return fmt.Sprintf("%v: the organization already has %d of the %d %s it may have, and the move would take it over", ErrLimit, e.Used, e.Limit, e.Quota)
	}
	if e.Quota == "bytes" {
		return fmt.Sprintf("%v: this organization holds %d bytes of the %d it may, and the space would be counted", ErrLimit, e.Used, e.Limit)
	}
	if e.Tenant {
		return fmt.Sprintf("%v: this tenant already has %d spaces, the most it may have", ErrLimit, e.Used)
	}
	return fmt.Sprintf("%v: you already own %d spaces, the most you may have", ErrLimit, e.Used)
}

// Is makes a QuotaError an ErrLimit.
func (e *QuotaError) Is(target error) bool { return target == ErrLimit }

// checkSpaceQuota refuses a new space over the person's limit or the tenant's.
// Two lookups of rows by key; createMu keeps two creations from both passing.
// Spaces being made with a GitHub repository (reserved, reservedT) count as
// made: the caller holds createMu.
func (m *Manager) checkSpaceQuota(ctx context.Context, u store.User, tenant string) error {
	lim := SpaceLimits{Person: int64(m.opt.MaxSpaces)}
	if m.quota.limits != nil {
		var err error
		if lim, err = m.quota.limits(ctx, u, tenant); err != nil {
			return err
		}
	}
	// Over bytes or pages, a person makes no new space either (the marks in
	// memory, which say it with the limit and what is used).
	if m.readOnlyHooks.OfPerson != nil && m.single == nil {
		if r := m.readOnlyHooks.OfPerson(tenant, u.ID); r != nil {
			return ReadOnlyError(r)
		}
	}
	q := m.opt.Store.Q()
	if lim.Person > 0 {
		row, err := store.GetUserUsage(ctx, q, tenant, u.ID)
		if err != nil {
			return err
		}
		if used := row.Spaces + int64(m.reserved[ownerKey{tenant, u.ID}]); used >= lim.Person {
			return &QuotaError{Quota: "spaces", Limit: lim.Person, Used: used}
		}
	}
	if lim.Tenant > 0 {
		row, err := store.GetUsage(ctx, q, store.UsageTenant, tenant)
		if err != nil {
			return err
		}
		if used := row.Spaces + int64(m.reservedT[tenant]); used >= lim.Tenant {
			return &QuotaError{Quota: "spaces", Limit: lim.Tenant, Used: used, Tenant: true}
		}
	}
	return nil
}

// usageMoved tells the usage hook, after a change of who owns a space
// committed, whom it reached: the person the space was counted for before and
// the one after (nothing when they are the same), and its tenant.
func (m *Manager) usageMoved(ctx context.Context, before, after store.Touched) {
	if m.quota.usage == nil || before == after {
		return
	}
	m.quota.usage(context.WithoutCancel(ctx), UsageEvent{Touched: []store.Touched{before, after}})
}

// usageAdded tells the usage hook that a change added to (or took from) the
// rows of t: a new space, a deleted one.
func (m *Manager) usageAdded(ctx context.Context, t store.Touched) {
	if m.quota.usage != nil {
		m.quota.usage(context.WithoutCancel(ctx), UsageEvent{Touched: []store.Touched{t}})
	}
}

// RecountUsage puts the usage table right from the rows it summarises (the daily
// pass) and tells the usage hook. It returns how many rows it corrected.
func (m *Manager) RecountUsage(ctx context.Context) (int, error) {
	n, err := m.opt.Store.RecountUsage(ctx)
	if err != nil {
		return 0, err
	}
	d, err := m.SettleDeadlines(ctx)
	if err != nil {
		return n, err
	}
	n += d
	if m.quota.usage != nil {
		m.quota.usage(ctx, UsageEvent{Everyone: true})
	}
	return n, nil
}

// DeadlineEvery is how often the counts of spaces in their grace period and past
// their deadline are worked out again: they change with the clock, not only with
// a write.
const DeadlineEvery = time.Hour

// SettleDeadlines sets how many spaces of each person and tenant are in their
// grace period and past their deadline under the policy in force (the usage
// rows of 3.5's storage management read them). It returns how many rows changed.
func (m *Manager) SettleDeadlines(ctx context.Context) (int, error) {
	if m.single != nil {
		return 0, nil
	}
	m.initStorage(ctx)
	return m.opt.Store.SettleDeadlines(ctx, m.remotePolicy(), m.attachmentsPolicy())
}

// runRecount recounts once when it starts (a crash may have left a difference,
// and it costs what a day's pass costs) and then every RecountEvery, until ctx
// ends.
func (m *Manager) runRecount(ctx context.Context) {
	every := m.opt.RecountEvery
	if every == 0 {
		every = DefaultRecountEvery
	}
	if every < 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	work := periodic.Of(m.opt.Store)
	work.Add(periodic.Usage, every, 0)
	dl := time.NewTicker(DeadlineEvery)
	defer dl.Stop()
	for {
		var n int
		if err := work.Run(ctx, periodic.Usage, func() (err error) { n, err = m.RecountUsage(ctx); return err }); err != nil {
			if ctx.Err() != nil {
				return
			}
			m.log.Warn("could not recount usage", "error", err)
		} else if n > 0 {
			m.log.Info("usage recounted", "corrected", n)
		}
	wait:
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-dl.C:
			if err := m.opt.Store.Checkpoint(ctx); err != nil && ctx.Err() == nil {
				m.log.Warn("could not checkpoint the state database", "error", err)
			}
			if _, err := m.SettleDeadlines(ctx); err != nil && ctx.Err() == nil {
				m.log.Warn("could not count the spaces by deadline", "error", err)
			}
			goto wait
		}
	}
}
