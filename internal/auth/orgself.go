package auth

import (
	"context"
	"errors"

	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// An organisation a signed-in person makes (3.7). A registration made one with
// the account in 3.6 d5; now that an account may be in several, the person who
// has one makes another from where they are, and becomes its administrator
// through AddMembership (the way in is "created"). The organisation is as any
// other: the site's defaults, the plan features.orgCreation names (orgCreation.plan),
// registration by invitation. The caps are the registration's: orgCreation.perPerson
// counted by account (the organisations they made that still exist, read in the
// transaction), orgCreation.perHour for the server, and the server's 1,000.

func errTenantLimitPerPerson() *Error {
	return coded(409, "tenant_limit", "You have made as many organizations as you may.")
}

// OrgCreationFor says what the person may do about making an organisation now:
// whether the site lets people make them, and whether this person is under their
// cap. From the settings' cache and one count of their organisations.
func (s *Service) OrgCreationFor(ctx context.Context, u store.User) (can bool, err error) {
	r := s.OrgCreation(ctx)
	if !r.Enabled || r.PerPerson <= 0 {
		return false, nil
	}
	n, err := store.CountTenantsCreatedBy(ctx, s.st.Q(), u.ID)
	return n < r.PerPerson, err
}

// CreateOrganisation makes the organisation o, with u its administrator. Refused:
// 403 feature_off while the site does not let people make them; 409 domain_managed
// when one of the person's verified addresses is on a domain an organisation keeps
// for itself (restrictOrgs; it names the organisation to join); 409 tenant_limit
// over perPerson or the server's most; 429 rate_limited over perHour; and the
// name and the address's own refusals (400 invalid, 409 slug_taken,
// slug_reserved). Nothing is made by a refusal.
func (s *Service) CreateOrganisation(ctx context.Context, u store.User, o OrgParams, ip string) (store.Tenant, error) {
	r := s.OrgCreation(ctx)
	if !r.Enabled {
		return store.Tenant{}, coded(403, "feature_off", "Making an organization is not turned on.")
	}
	name, slug, err := s.cleanOrg(ctx, o)
	if err != nil {
		return store.Tenant{}, err
	}
	if err := s.checkNames(ctx, chosenName{field: FieldOrgName, value: name}, chosenName{field: FieldOrgSlug, value: slug}); err != nil {
		return store.Tenant{}, err
	}
	rows, err := s.Emails(ctx, u)
	if err != nil {
		return store.Tenant{}, err
	}
	for _, e := range rows {
		if e.Holds() {
			if err := s.orgCreationBlocked(ctx, e.Email); err != nil {
				return store.Tenant{}, err
			}
		}
	}
	if r.PerPerson <= 0 || s.st.TenantCount() >= store.MaxTenants {
		return store.Tenant{}, errTenantLimitPerPerson()
	}
	if n, err := store.CountTenantsCreatedBy(ctx, s.st.Q(), u.ID); err != nil {
		return store.Tenant{}, err
	} else if n >= r.PerPerson {
		return store.Tenant{}, errTenantLimitPerPerson()
	}
	var planID string
	if r.PlanSlug != "" {
		if pl, err := store.GetPlanBySlug(ctx, s.st.Q(), r.PlanSlug); err == nil {
			planID = pl.ID
		} else if !errors.Is(err, store.ErrNotFound) {
			return store.Tenant{}, err
		}
	}
	// The hour's place is the last test, so that a refusal for another reason spends none.
	if r.PerHour > 0 {
		if wait, ok := s.regCaps.TakeAll(ratelimit.Cost{Key: "org", Limit: r.PerHour}); !ok {
			return store.Tenant{}, retryAfter(wait)
		}
	}
	now := s.now().UTC()
	t := store.Tenant{ID: s.newID(), Slug: slug, Name: name, Origin: store.OriginSelf, CreatedBy: u.ID, Created: now, Updated: now}
	var stamped func()
	err = s.st.CreateTenantWith(ctx, t, func(q store.Q) error {
		if n, err := store.CountTenantsCreatedBy(ctx, q, u.ID); err != nil {
			return err
		} else if n > r.PerPerson { // the tenant itself is counted: it was inserted just now
			return errTenantLimitPerPerson()
		}
		var err error
		if stamped, err = s.settings.Load().StampNewTenant(ctx, q, t.ID, u.ID, ""); err != nil {
			return err
		}
		if planID != "" {
			if err := store.SetTenantPlan(ctx, q, t.ID, planID); err != nil {
				return err
			}
		}
		_, err = store.AddMembership(ctx, q, store.NewMembership{Tenant: t.ID, User: u.ID, Role: "admin", Via: store.ViaCreated, Now: now})
		return err
	})
	switch {
	case errors.Is(err, store.ErrTenantLimit):
		return store.Tenant{}, coded(409, "tenant_limit", "A server has at most %d tenants.", store.MaxTenants)
	case store.IsUnique(err) && store.TenantSlugClash(err):
		return store.Tenant{}, errSlugTaken()
	case err != nil:
		return store.Tenant{}, err
	}
	if stamped != nil {
		stamped()
	}
	s.membershipDropped(u.ID)
	s.Audit(AuditEvent{Kind: "tenant_created", Actor: u.ID, Tenant: t.ID, IP: ip, Detail: map[string]any{"tenant": t.ID, "slug": t.Slug, "origin": store.OriginSelf}})
	s.Audit(AuditEvent{Kind: "member_added", Tenant: t.ID, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"via": store.ViaCreated, "role": "admin"}})
	return t, nil
}
