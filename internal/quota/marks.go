package quota

import (
	"context"
	"errors"
	"sync"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The marks that make spaces read only (docs/api.md "Read-only over a quota"),
// kept in memory beside the stored usage.over of the rows: a request asks
// whether a space is read only with two map lookups, never a query.
//
// A space counts toward its first owner's row of its tenant and toward the
// tenant's. The marks are therefore kept for people (the spaces each of those
// over bytes or pages counts: what a space list needs to be read in one step)
// and for tenants, and are made in settle, in the step that stores the row's
// own marks, so the two cannot differ for longer than that step, and so that a
// row looked at again after its spaces changed (an owner added, a space
// handed over) is made again though its stored marks did not change.
type readOnlyMarks struct {
	mu       sync.RWMutex
	bySpace  map[string]spaceMark // a space of a person who is over -> why, and whose row says so
	byPerson map[personKey]*personMark
	byTenant map[string]spaces.ReadOnly
}

type personKey struct{ tenant, user string }

// spaceMark is why a space is read only and the row that made the mark, so that a
// row looked at later does not take away what another row has made since.
type spaceMark struct {
	ro  spaces.ReadOnly
	key personKey
}

type personMark struct {
	ro     spaces.ReadOnly
	spaces []string
}

// ReadOnly says whether a space of a tenant is read only over a quota: the
// first owner's own bytes or pages, else the tenant's. Memory only.
func (s *Service) ReadOnly(spaceID, tenant string) *spaces.ReadOnly {
	if s == nil {
		return nil
	}
	m := &s.marks
	m.mu.RLock()
	defer m.mu.RUnlock()
	if sm, ok := m.bySpace[spaceID]; ok {
		r := sm.ro
		return &r
	}
	if r, ok := m.byTenant[tenant]; ok {
		return &r
	}
	return nil
}

// ReadOnlyPerson says whether a person's new spaces in a tenant are refused for
// bytes or pages: the person's own limit, else the tenant's. Memory only.
func (s *Service) ReadOnlyPerson(tenant, userID string) *spaces.ReadOnly {
	if s == nil {
		return nil
	}
	m := &s.marks
	m.mu.RLock()
	defer m.mu.RUnlock()
	if p, ok := m.byPerson[personKey{tenant, userID}]; ok {
		r := p.ro
		return &r
	}
	if r, ok := m.byTenant[tenant]; ok {
		return &r
	}
	return nil
}

// readOnlyOf is the quota of bytes or pages a row is over (bytes first), or
// false.
func readOnlyOf(u store.Usage, over []string, limit func(string) int64, scope string) (spaces.ReadOnly, bool) {
	for _, q := range []string{Bytes, Pages} {
		if contains(over, q) {
			return spaces.ReadOnly{Quota: q, Scope: scope, Limit: limit(q), Used: used(u, q)}, true
		}
	}
	return spaces.ReadOnly{}, false
}

// mark brings the marks of a row up to what it is over now. For a person who
// is over bytes or pages it reads the spaces the row counts (one indexed query,
// only for such rows, never on a request).
func (s *Service) mark(ctx context.Context, u store.Usage, over []string, p Person, t Tenant, tenant bool) error {
	m := &s.marks
	if tenant {
		r, ok := readOnlyOf(u, over, func(q string) int64 { return limitOf(q, p, t, true) }, "tenant")
		m.mu.Lock()
		defer m.mu.Unlock()
		if !ok {
			delete(m.byTenant, u.ID)
			return nil
		}
		if m.byTenant == nil {
			m.byTenant = map[string]spaces.ReadOnly{}
		}
		m.byTenant[u.ID] = r
		return nil
	}
	r, ok := readOnlyOf(u, over, func(q string) int64 { return limitOf(q, p, t, false) }, "person")
	key := personKey{u.TenantID, u.ID}
	var ids []string
	if ok {
		var err error
		if ids, err = store.SpaceIDsCountedFor(ctx, s.st.Q(), u.TenantID, u.ID); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.byPerson[key]; old != nil {
		for _, id := range old.spaces {
			if sm, ok := m.bySpace[id]; ok && sm.key == key {
				delete(m.bySpace, id)
			}
		}
		delete(m.byPerson, key)
	}
	if !ok {
		return nil
	}
	if m.byPerson == nil {
		m.byPerson, m.bySpace = map[personKey]*personMark{}, map[string]spaceMark{}
	}
	m.byPerson[key] = &personMark{ro: r, spaces: ids}
	for _, id := range ids {
		m.bySpace[id] = spaceMark{r, key}
	}
	return nil
}

// LoadMarks makes the marks from the stored ones, once, when the server starts
// and before it serves: the rows that are over (an index range for the people
// and the few tenants), with the limits now in force.
func (s *Service) LoadMarks(ctx context.Context) error {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	q := s.st.Q()
	rows, err := store.MarkedUsageRows(ctx, q)
	if err != nil {
		return err
	}
	own, err := store.UsersWithQuota(ctx, q, store.AllTenants())
	if err != nil {
		return err
	}
	for _, u := range rows {
		if !contains(u.Over, Bytes) && !contains(u.Over, Pages) {
			continue
		}
		if u.Kind == store.UsageTenant {
			t := s.Totals(ctx, u.ID)
			if err := s.mark(ctx, u, OverTenant(u, t), Person{}, t, true); err != nil {
				return err
			}
			continue
		}
		l, err := s.Limits(ctx, u.TenantID, ParseOwn(own[u.ID]))
		if err != nil {
			return err
		}
		if err := s.mark(ctx, u, OverPerson(u, l), l, Tenant{}, false); err != nil {
			return err
		}
	}
	return nil
}

// Room says whether adding bytes to a space would take the person it counts for,
// or its tenant, over a byte limit: the stored bytes plus extra against the
// limit, one row each (the space's own, then the person's and the tenant's).
// It answers the one that would go over, the person's first; nil when there is
// room or no limit. used is the stored bytes. Only percent of a limit may be
// filled.
func (s *Service) Room(ctx context.Context, spaceID, tenant string, extra int64, attachment bool, percent int64, under func(userID string) (person, total int64)) (*spaces.ReadOnly, error) {
	q := s.st.Q()
	// What is stored where bytes are not counted (a space, or attachments, in storage of the person's own or the
	// tenant's) adds nothing to a limit.
	counts, err := store.SpaceStoresBytes(ctx, q, spaceID, attachment)
	if errors.Is(err, store.ErrNotFound) || err == nil && !counts {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.over(ctx, spaceID, extra, percent, under)
}

// RoomOnDisk is Room for attachments that come to the server's disk, where they count
// wherever the space's text is.
func (s *Service) RoomOnDisk(ctx context.Context, spaceID string, extra int64, under func(userID string) (person, total int64)) (*spaces.ReadOnly, error) {
	return s.over(ctx, spaceID, extra, 100, under)
}

// over is the limit that extra bytes more in the space, and what is under way (under), would
// go over.
func (s *Service) over(ctx context.Context, spaceID string, extra, percent int64, under func(userID string) (person, total int64)) (*spaces.ReadOnly, error) {
	q := s.st.Q()
	t, err := store.SpaceCountedFor(ctx, q, spaceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var mine, all int64
	if under != nil {
		mine, all = under(t.UserID)
	}
	if t.UserID != "" {
		raw, err := store.UserQuota(ctx, q, store.AllTenants(), t.UserID)
		if err != nil {
			return nil, err
		}
		l, err := s.Limits(ctx, t.TenantID, ParseOwn(raw))
		if err != nil {
			return nil, err
		}
		if l.Bytes != nil {
			u, err := store.GetUserUsage(ctx, q, t.TenantID, t.UserID)
			if err != nil {
				return nil, err
			}
			if u.Bytes+mine+extra > part(*l.Bytes, percent) {
				return &spaces.ReadOnly{Quota: Bytes, Scope: "person", Limit: *l.Bytes, Used: u.Bytes}, nil
			}
		}
	}
	if tl := s.Totals(ctx, t.TenantID); tl.Bytes != nil {
		u, err := store.GetUsage(ctx, q, store.UsageTenant, t.TenantID)
		if err != nil {
			return nil, err
		}
		if u.Bytes+all+extra > part(*tl.Bytes, percent) {
			return &spaces.ReadOnly{Quota: Bytes, Scope: "tenant", Limit: *tl.Bytes, Used: u.Bytes}, nil
		}
	}
	return nil, nil
}

// part is percent of a limit.
func part(limit, percent int64) int64 { return limit/100*percent + limit%100*percent/100 }
