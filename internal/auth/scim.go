package auth

import (
	"context"
	"errors"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/store"
)

// What SCIM provisioning needs of the account service (5.10; Core's docs/api.md,
// "Identity additions", "SCIM 2.0"). A person SCIM provisions is a membership,
// not an account: an account that already holds the address verified is put in
// the organisation as it is, and only a person with no account gets one, made
// with the address verified and no password. Nothing here changes an account's
// credentials, addresses or roles.

// ErrSCIMProtected: the address belongs to an account SCIM never reaches (one
// that administers the server).
var ErrSCIMProtected = errors.New("auth: the account is not one SCIM manages")

// SCIMAddressOK says whether the address is on one of the organisation's
// verified domains: the only addresses SCIM provisions.
func (s *Service) SCIMAddressOK(ctx context.Context, tenant, address string) bool {
	return inDomains(address, s.orgDomains(ctx, tenant))
}

// SCIMJoined is what SCIMJoin did: the person, whether their account was made
// here, and whether the membership is new (false: they were in already).
type SCIMJoined struct {
	User  *store.User
	Made  bool
	Added bool
}

// SCIMJoin puts the person with the address in the organisation. The account
// that holds the address verified is the person; with none, an account is made
// (username from the address, name as given, the address verified, no password:
// it signs in through the organisation's single sign-on, or adds its own way in
// later). The role is domains.joinRole, never administrator; the way in is
// store.ViaSCIM; lang is the language of an account made here, and an account
// that existed keeps its own. ErrSCIMProtected for the account of a site administrator, and
// the quota of people and the other refusals of a membership as everywhere.
func (s *Service) SCIMJoin(ctx context.Context, tenant, address, name, lang string) (*SCIMJoined, error) {
	role := s.joinRole(ctx, tenant)
	u, _, err := store.UserByVerifiedEmail(ctx, s.st.Q(), address)
	switch {
	case err == nil:
		if u.IsSiteAdmin() {
			return nil, ErrSCIMProtected
		}
		peopleCap, err := s.PeopleCap(ctx, tenant)
		if err != nil {
			return nil, err
		}
		var added bool
		err = s.st.Tx(ctx, func(q store.Q) (err error) {
			added, err = store.AddMembership(ctx, q, store.NewMembership{Tenant: tenant, User: u.ID, Role: role, Via: store.ViaSCIM, Now: s.now(), PeopleCap: peopleCap})
			return err
		})
		if errors.Is(err, store.ErrPeopleLimit) {
			return nil, errPeopleLimit()
		} else if err != nil {
			return nil, err
		}
		if added {
			s.membershipDropped(u.ID)
			s.auditSCIMAdded(tenant, u, role)
		}
		return &SCIMJoined{User: u, Added: added}, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	username := usernameFrom(claimed{email: address})
	made, err := s.CreateUser(ctx, CreateParams{Username: username, Name: clip(name, 100), Email: address, EmailVerified: true, VerifiedBy: store.VerifiedBySCIM,
		TakeUnverified: true, RetryUsername: true, Role: role, TenantID: tenant, Via: store.ViaSCIM, Lang: lang})
	if err != nil {
		return nil, err
	}
	s.auditSCIMAdded(tenant, made, role)
	return &SCIMJoined{User: made, Made: true, Added: true}, nil
}

func (s *Service) auditSCIMAdded(tenant string, u *store.User, role string) {
	s.Audit(AuditEvent{Kind: "member_added", Tenant: tenant, User: u.ID, Username: u.Username, Detail: map[string]any{"via": store.ViaSCIM, "role": role}})
}

// SCIMSuspend suspends a person's membership of the organisation at once (the
// way an administrator does, so the last administrator stays) and ends what
// they held in it alone: the tokens and OAuth grants bound to it, and the
// sessions that are for it only. It returns what it ended for the caller to
// tell the services that cache it.
func (s *Service) SCIMSuspend(ctx context.Context, tenant, user string) (store.Removed, error) {
	state := store.MemberSuspended
	if err := s.ChangeMember(ctx, tenant, user, store.MembershipChange{State: &state, KeepAdmin: true}); err != nil {
		return store.Removed{}, err
	}
	// Recorded as SCIM's: only a suspension made here is lifted by SCIM.
	if err := store.MarkSCIMSuspended(ctx, s.st.Q(), tenant, user, s.now()); err != nil {
		return store.Removed{}, err
	}
	ended, err := store.EndSCIMCredentials(ctx, s.st.Q(), tenant, user, s.now())
	if err != nil {
		return ended, err
	}
	s.evictUser(user, "")
	return ended, nil
}

// SCIMReinstate lifts the suspension of a membership (the caller has checked
// that SCIM made it). What the suspension ended stays ended.
func (s *Service) SCIMReinstate(ctx context.Context, tenant, user string) error {
	state := store.MemberActive
	return s.ChangeMember(ctx, tenant, user, store.MembershipChange{State: &state})
}

// SCIMSetLanguage sets the language of a person SCIM made to what lang reads
// as (none when it reads as no language), unless the person chose one since. It
// reports whether it changed.
func (s *Service) SCIMSetLanguage(ctx context.Context, tenant, user, lang string) (bool, error) {
	changed, err := store.SetSCIMLang(ctx, s.st.Q(), tenant, user, locale.Resolve(lang))
	if changed {
		s.dropUser(user)
	}
	return changed, err
}

// SCIMForget drops what is remembered of a person (their sessions' subject and
// their list of spaces), after a change made behind the cache.
func (s *Service) SCIMForget(user string) { s.membershipDropped(user) }
