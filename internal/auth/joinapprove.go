package auth

import (
	"context"
	"errors"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/store"
)

// approveAccountJoin is an administrator approving the request of an account that
// exists: the person is put in the tenant with the role (the one the approver
// named, or the organisation's domains.joinRole), by AddMembership, in one
// transaction with the request's approval. The address must still be a verified
// address of that account (it may have been changed or removed since). The
// person is told, and the address mailed. The account is not touched.
func (s *Service) approveAccountJoin(ctx context.Context, actor store.User, r store.JoinRequest, role, ip string) (store.JoinRequest, *store.User, error) {
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), r.UserID)
	if errors.Is(err, store.ErrNotFound) || err == nil && u.Disabled {
		return r, nil, coded(409, "join_person_gone", "The person who asked has no account that can join now: deny the request.")
	} else if err != nil {
		return r, nil, err
	}
	if row, err := store.EmailOwner(ctx, s.st.Q(), r.Email); err != nil && !errors.Is(err, store.ErrNotFound) {
		return r, nil, err
	} else if err != nil || row.UserID != u.ID || !row.Holds() {
		return r, nil, coded(409, "join_address_changed", "The address this request was made with is no longer a verified address of that account: deny the request.")
	}
	peopleCap, err := s.PeopleCap(ctx, r.TenantID)
	if err != nil {
		return r, nil, err
	}
	now := s.now().UTC()
	err = s.st.Tx(ctx, func(q store.Q) error {
		if ok, err := store.DecideJoinRequest(ctx, q, r.TenantID, r.ID, store.JoinApproved, actor.ID, u.ID, now); err != nil {
			return err
		} else if !ok {
			return errJoinDecided()
		}
		_, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: r.TenantID, User: u.ID, Role: role, Via: store.ViaRequest, Now: now, PeopleCap: peopleCap})
		if errors.Is(err, store.ErrPeopleLimit) {
			return errPeopleLimit()
		}
		return err
	})
	if err != nil {
		return r, nil, err
	}
	s.membershipDropped(u.ID)
	ref, _ := s.st.TenantRefOf(r.TenantID)
	if err := notify.WithAudit(ctx, s.st.Q(), notify.JoinApproved, notify.Entry{Actor: actor.ID, User: u.ID, Username: u.Username, IP: ip, Tenant: r.TenantID, Now: now,
		Detail:  map[string]any{"request": r.ID, "username": u.Username, "email": r.Email, "domain": r.Domain, "role": role},
		To:      []string{u.ID},
		Ref:     r.ID,
		Payload: map[string]any{"tenant": ref.Name, "by": actor.Name}}); err != nil {
		s.log.Warn("could not write a notification", "error", err)
	}
	if err := s.sendMail(r.TenantID, mail.KindJoinApproved, s.mailLang(ctx, r.TenantID, u, r.Lang), r.Email, mail.Vars{Username: u.Username, Org: ref.Name, Link: s.BaseFor(r.TenantID) + "/login"}); err != nil {
		s.log.Warn("could not queue a message", "reason", err.Error())
	}
	r.State, r.DecidedAt, r.DecidedBy, r.MadeUser = store.JoinApproved, now, actor.ID, u.ID
	return r, u, nil
}
