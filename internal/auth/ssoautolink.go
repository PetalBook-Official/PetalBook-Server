package auth

import (
	"context"
	"errors"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The SSO auto-link rule (3.7, owner 2026-11-29). An organisation's own single
// sign-on may sign in to an existing personal account, with no earlier link, only
// when ALL of these hold:
//
//   - the provider is the organisation's own (never a site provider, a social
//     one, another organisation's, or SAML, which has no verified-address claim),
//     is on, and the organisation is not disabled;
//   - the address it gives is marked verified by the provider (email_verified),
//     is on a verified domain of the organisation (matched exactly), and is not an
//     Apple relay;
//   - the address is a verified address of the account (a mark only an
//     organisation's administrator made does not count: EmailRow.Holds);
//   - the account is enabled, not deleted, not a site administrator and holds no
//     site key;
//   - the account has no identity linked at this provider already (another
//     identity of the same address is not the same person);
//   - the person is in the organisation already, or the organisation takes people
//     by its single sign-on (registration open) and the person did not leave it
//     (join_declined, store.ErrJoinDeclined: only their own act puts them back):
//     the membership is made now, with the way in "sso" and the role member, and
//     the organisation's quota.people.
//
// What it makes is a link marked scoped (store.MarkLinkScoped) and, when they
// were not in, the membership. The session a sign-in through a scoped link
// starts is for that organisation only (Proof.Only): the personal home and every
// other organisation need the account's own way in. The person makes the link
// their own by linking the identity themself while signed in as the account.
//
// Every refusal leaves the account as it was and falls through to the answer of
// an address another account holds (email_in_use), or, when the only thing missing
// is a place in the organisation, the answer a new identity would get there
// (invite_required, registration_closed, people_limit).
// errAddressLeft: the address left the account between its read and the link.
var errAddressLeft = errors.New("the address is no longer the account's verified one")

func (s *Service) autoLink(ctx context.Context, rt *providerRT, c claimed, email string, row *store.EmailRow, ip string) (*store.User, *store.Link, error) {
	tenant := rt.row.Owner
	if tenant == store.ProviderSite || rt.row.Kind == KindSAML || !c.emailVerified || !c.src.verified || !matchesByAddress(c.src) ||
		!inDomains(email, s.orgDomains(ctx, tenant)) || row.UserDeleted || !row.Holds() || !sameAddress(row.Email, email) {
		return nil, nil, nil
	}
	if !s.signInOn(ctx, rt) || s.st.TenantDisabled(tenant) || !rt.allowedByGroups(c.groups) {
		return nil, nil, nil
	}
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), row.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if u.Disabled || u.IsSiteAdmin() {
		return nil, nil, nil
	}
	sub, err := s.SubjectOf(ctx, *u)
	if err != nil {
		return nil, nil, err
	}
	if !sub.Site.Empty() {
		return nil, nil, nil
	}
	if _, err := store.FindUserLink(ctx, s.st.Q(), rt.row.ID, u.ID); err == nil {
		return nil, nil, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	// A place in the organisation: the person has one (any state: a suspended
	// member signs in to their account and reaches nothing of it), or the
	// organisation takes people by its single sign-on.
	_, has := sub.Members[tenant]
	var peopleCap *int64
	if !has {
		switch s.RegistrationMode(ctx, tenant) {
		case settings.RegOpen:
		case settings.RegInvite:
			return nil, nil, ssoErr("invite_required")
		default:
			return nil, nil, ssoErr("registration_closed")
		}
		// A tenant that holds every new member for approval keeps the person waiting: no membership, no link,
		// no session (a person who left it is not asked again: asking is theirs to do).
		if s.approvalOn(ctx, tenant) {
			return nil, nil, s.holdAccount(ctx, *u, email, tenant, ip)
		}
		if peopleCap, err = s.PeopleCap(ctx, tenant); err != nil {
			return nil, nil, err
		}
	}
	link := store.Link{ID: s.newRowID(), ProviderID: rt.row.ID, UserID: u.ID, Subject: c.subject, Email: c.email, EmailTrusted: true,
		SignIn: true, Label: c.label(), Created: s.now(), LastUsed: s.now(), Tokens: c.tokens}
	added := false
	err = s.st.Tx(ctx, func(q store.Q) error {
		added = false
		// The membership's locks (the personal home's usage row, then the
		// organisation's) come first, in the store's order; the address's row
		// after them.
		if !has {
			ok, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: tenant, User: u.ID, Role: "member", Via: store.ViaSSO, Now: s.now(), PeopleCap: peopleCap, Automatic: true})
			if errors.Is(err, store.ErrPeopleLimit) {
				return ssoErr(codePeopleLimit)
			} else if err != nil {
				return err
			}
			added = ok
		}
		// The address was the account's verified one when it was read; it must
		// still be, under its row's lock, where the link is made (a membership
		// added above goes with the transaction otherwise).
		if holds, err := store.HoldsAddress(ctx, q, u.ID, email); err != nil {
			return err
		} else if !holds {
			return errAddressLeft
		}
		if err := store.InsertLink(ctx, q, link); err != nil {
			return err
		}
		return store.MarkLinkScoped(ctx, q, link.ID)
	})
	switch {
	case errors.Is(err, errAddressLeft):
		return nil, nil, nil
	case errors.Is(err, store.ErrJoinDeclined):
		// They left the organisation: their own account's way in, then asking to
		// join, is how they come back.
		return nil, nil, nil
	case errors.Is(err, store.ErrLinkSubjectTaken):
		return nil, nil, ssoErr("identity_in_use")
	case errors.Is(err, store.ErrLinkProviderTaken):
		return nil, nil, nil
	case err != nil:
		return nil, nil, err
	}
	s.membershipDropped(u.ID)
	if added {
		s.Audit(AuditEvent{Kind: "member_added", Tenant: tenant, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
			Detail: map[string]any{"via": store.ViaSSO, "role": "member", "provider": rt.row.Slug}})
	}
	s.Audit(AuditEvent{Kind: "identity_linked", Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
		Detail: map[string]any{"provider": rt.row.Slug, "by": "sso_domain", "tenant": tenant}})
	return u, &link, nil
}

// holdAccount keeps an existing account's sign-in that would put it in the tenant
// as a pending request (the tenant holds every new member for approval): the
// error is ssoWaiting with the token of the waiting page, once: nothing is held again for a person
// who asked before. Nothing is held for a
// person who left the tenant or was taken out of it (nil: the sign-in goes on as
// if the rule had not applied, which is no way in).
func (s *Service) holdAccount(ctx context.Context, u store.User, email, tenant, ip string) error {
	declined, err := store.DeclinedTenants(ctx, s.st.Q(), u.ID)
	if err != nil {
		return err
	}
	if declined[tenant] {
		return nil
	}
	// One who asked before, and was answered, is not asked for again by every sign-in: a request that waits is
	// said to wait, one that ended leaves the sign-in as it would be without the rule (asking is theirs to do).
	if asked, err := store.JoinAskedBy(ctx, s.st.Q(), tenant, u.ID); err != nil {
		return err
	} else if asked {
		if _, err := store.PendingJoinOf(ctx, s.st.Q(), tenant, u.ID, s.now()); err == nil {
			return ssoErr("join_pending")
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	}
	tok := randomToken()
	r := store.JoinRequest{TenantID: tenant, UserID: u.ID, Username: u.Username, Name: u.Name, Email: email, Lang: locale.ResolveAcceptLanguage(acceptLanguage(ctx)), TokenHash: hashToken(tok)}
	_, err = s.submitJoin(ctx, r, "", ip)
	var ae *Error
	switch {
	case err == nil:
		return &ssoWaiting{token: tok}
	case errors.As(err, &ae) && ae.Code == "join_pending":
		return ssoErr("join_pending")
	case errors.As(err, &ae) && (ae.Code == "join_limit" || ae.Kind == RateLimited):
		return ssoErr("join_limit")
	}
	return err
}
