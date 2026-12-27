package auth

import (
	"context"
	"errors"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// SetMemberState suspends a person's membership of a tenant or lifts the
// suspension, and drops what is remembered of them (their sessions' subject and
// their list of spaces) once it is written, so the change applies to the next
// request. It is the one way to change a state: the store's own function
// leaves the caches alone, as the store does not hold them.
func (s *Service) SetMemberState(ctx context.Context, tenant, user, state string) error {
	if err := store.SetMembershipState(ctx, s.st.Q(), tenant, user, state); err != nil {
		return err
	}
	s.membershipDropped(user)
	return nil
}

// SetMemberRole changes a person's role in a tenant (a role a person gave), and
// drops what is remembered of them.
func (s *Service) SetMemberRole(ctx context.Context, tenant, user, role string) error {
	if err := store.SetMembershipRole(ctx, s.st.Q(), tenant, user, role, ""); err != nil {
		return err
	}
	s.membershipDropped(user)
	return nil
}

// RemoveMember takes a person out of a tenant (store.RemoveMembership: their
// places there go with it, and ErrHeirRequired when they are the only owner of
// a space) and drops what is remembered of them.
func (s *Service) RemoveMember(ctx context.Context, tenant, user string, keepAdmin bool) error {
	_, err := s.RemoveMemberFull(ctx, tenant, user, keepAdmin)
	return err
}

// RemoveMemberFull is RemoveMember that says which tokens and OAuth grants
// bound to the tenant ended with the membership (store.Removed), for the caller
// to tell the services that cache them.
//
// by is the caller, when the removal is theirs to make: the removal is refused (store.ErrOutranked, in the
// transaction that removes) unless they hold every key the person holds in the tenant.
func (s *Service) RemoveMemberFull(ctx context.Context, tenant, user string, keepAdmin bool, by ...authz.Subject) (store.Removed, error) {
	out, err := store.RemoveMembershipFull(ctx, s.st.Q(), tenant, user, keepAdmin, s.now(), by...)
	if err != nil {
		return out, err
	}
	s.membershipDropped(user)
	// What the person connected themself no longer serves the organisation's
	// spaces: their remotes show it at once.
	if lost, err := store.LoseUserRemotesIn(ctx, s.st.Q(), tenant, user, s.now()); err != nil {
		s.log.Warn("could not mark the remotes of a person who left an organisation", "tenant", tenant, "user", user, "error", err)
	} else if len(lost) > 0 && s.cfg.Spaces != nil {
		s.cfg.Spaces.AccessLost(lost)
	}
	s.dropOrgLinks(ctx, tenant, user)
	return out, nil
}

// OnlyWayInIs says whether the person signs in now only through links of the
// tenant's own providers: once they leave it those links stay but sign no one
// in (dropOrgLinks), so they need a password or a passkey first. It reads the
// person's password, passkeys and links (no transaction).
func (s *Service) OnlyWayInIs(ctx context.Context, user, tenant string) (bool, error) {
	ways, err := s.loadWays(ctx, s.st.Q(), user)
	if err != nil {
		return false, err
	}
	links, err := store.ListLinks(ctx, s.st.Q(), user)
	if err != nil {
		return false, err
	}
	left, org := ways.total(), false
	for _, l := range links {
		if rt := s.provs.getID(l.ProviderID); rt != nil && rt.row.Owner == tenant {
			if ways.links[l.ID] {
				left--
			}
			org = org || ways.links[l.ID] || ways.scoped[l.ID]
		}
	}
	return org && left == 0, nil
}

// dropOrgLinks removes the person's linked sign-ins of the organisation's own
// providers once they are out of it: nothing of the organisation stays in
// their account. A link that is the only way they can sign in stays (it is
// inert: the provider speaks for no one who is not its organisation's member,
// mayUse) and they set a password or a passkey; the account is theirs.
func (s *Service) dropOrgLinks(ctx context.Context, tenant, user string) {
	links, err := store.ListLinks(ctx, s.st.Q(), user)
	if err != nil {
		s.log.Warn("could not list the links of a person who left an organisation", "tenant", tenant, "user", user, "error", err)
		return
	}
	for _, l := range links {
		rt := s.provs.getID(l.ProviderID)
		if rt == nil || rt.row.Owner != tenant {
			continue
		}
		if err := s.unlinkAccount(ctx, user, l.ID, user, "org", ""); err != nil {
			var ae *Error
			if !errors.As(err, &ae) || ae.Code != "last_method" {
				s.log.Warn("could not remove an organisation's link of a person who left it", "tenant", tenant, "user", user, "error", err)
			}
		}
	}
}

// ChangeMember changes a person's role and/or state in a tenant in one
// transaction (store.ChangeMembership), refusing with store.ErrLastAdmin, when
// keepAdmin, a change that would leave the tenant no active administrator.
func (s *Service) ChangeMember(ctx context.Context, tenant, user string, ch store.MembershipChange) error {
	if err := store.ChangeMembership(ctx, s.st.Q(), tenant, user, ch); err != nil {
		return err
	}
	s.membershipDropped(user)
	return nil
}

func (s *Service) membershipDropped(user string) {
	s.evictUser(user, "")
	s.cfg.Spaces.MembershipChanged(user)
}
