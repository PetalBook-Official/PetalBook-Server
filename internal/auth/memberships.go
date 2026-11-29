package auth

import (
	"context"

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
func (s *Service) RemoveMember(ctx context.Context, tenant, user string) error {
	if err := store.RemoveMembership(ctx, s.st.Q(), tenant, user); err != nil {
		return err
	}
	s.membershipDropped(user)
	return nil
}

func (s *Service) membershipDropped(user string) {
	s.evictUser(user, "")
	s.cfg.Spaces.MembershipChanged(user)
}
