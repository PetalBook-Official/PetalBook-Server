package auth

import (
	"context"
	"errors"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Accepting an invitation as a person who has an account (3.7). An invitation
// makes a membership, not an account: a signed-in person accepts it and is put
// in the organisation with the invitation's role, by AddMembership (the
// organisation's quota.people is checked in the transaction). The invitation is
// the capability, as for a new account; what it adds is a check of the address:
// an invitation sent to an address is accepted only by the account that holds
// that address verified, so a link that reaches another person's hands makes
// nobody a member who is not who it was for. An invitation with no address
// (a link an administrator hands out) is accepted by whoever holds it.

// AcceptedInvite is what accepting an invitation as an account did.
type AcceptedInvite struct {
	Tenant string
	Role   string
}

// AcceptInviteAs puts the person u in the organisation an invitation is for.
// Refused: 404 not_found for a token that is not good (it counts as a failure of
// the address, as for a new account), 403 invite_other_address for an invitation
// sent to an address this account does not hold verified, 403
// invite_new_account for one that makes an account (a site administrator's, or
// into the personal home, which has no memberships), 409 already_member, and the
// organisation's own refusals (disabled, registration closed, people_limit).
func (s *Service) AcceptInviteAs(ctx context.Context, u store.User, token, ip string) (*AcceptedInvite, error) {
	if err := s.allow(ctx, ip); err != nil {
		return nil, err
	}
	if err := s.gateIP(s.sec(ctx), ip); err != nil {
		return nil, err
	}
	inv, err := s.findInvite(ctx, token)
	if err != nil {
		return nil, err
	}
	s.refundIP(ip)
	if inv.ForNewAccountOnly() {
		return nil, coded(403, "invite_new_account", "This invitation makes a new account; it cannot be accepted by an account that exists.")
	}
	if s.st.TenantDisabled(inv.TenantID) {
		return nil, errf(Conflict, "That organization is disabled.")
	}
	if s.RegistrationMode(ctx, inv.TenantID) == settings.RegClosed {
		return nil, closedErr()
	}
	if inv.Email != "" {
		// Of the caller's own addresses only: whether another account has it is not asked.
		if holds, err := store.HoldsAddress(ctx, s.st.Q(), u.ID, inv.Email); err != nil {
			return nil, err
		} else if !holds {
			return nil, coded(403, "invite_other_address", "This invitation was sent to another address. Sign in as the account that has it, or verify that address on this one first.")
		}
	}
	if _, err := store.GetMembership(ctx, s.st.Q(), inv.TenantID, u.ID); err == nil {
		return nil, errAlreadyMember()
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	peopleCap, err := s.PeopleCap(ctx, inv.TenantID)
	if err != nil {
		return nil, err
	}
	// The invitation's row first, then the membership (the order signing up with
	// an invitation takes them in, so the two never wait on each other). An
	// accept that runs at the same time and put the person in already (added
	// false) rolls this one back with its use of the invitation, so the
	// invitation stays good and nothing is audited twice.
	var joined []string
	err = s.st.Tx(ctx, func(q store.Q) error {
		if used, err := store.UseInvite(ctx, q, inv.ID, u.ID, s.now()); err != nil {
			return err
		} else if !used {
			return errf(NotFound, "That invite is not valid.")
		}
		if added, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: inv.TenantID, User: u.ID, Role: inv.Role, Via: store.ViaInvite, Now: s.now(), PeopleCap: peopleCap}); errors.Is(err, store.ErrPeopleLimit) {
			return errPeopleLimit()
		} else if err != nil {
			return err
		} else if !added {
			return errAlreadyMember()
		}
		var err error
		joined, err = s.joinInvitedGroups(ctx, q, u, inv.Groups)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.membershipDropped(u.ID)
	s.auditInvited(inv.TenantID, u, joined)
	s.Audit(AuditEvent{Kind: "member_added", Tenant: inv.TenantID, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
		Detail: map[string]any{"via": store.ViaInvite, "role": inv.Role, "invite": inv.ID}})
	return &AcceptedInvite{Tenant: inv.TenantID, Role: inv.Role}, nil
}

func errAlreadyMember() error {
	return coded(409, "already_member", "You are in this organization already.")
}
