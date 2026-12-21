package auth

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// An account joining an organisation by the domain of a verified address of its
// own (3.7). It is the 3.6 d5 rules, for a person who exists: a domain's join
// mode `auto` puts them in (at their next sign-in, when they verify such an
// address, or when they ask), `request` makes a request its administrators
// decide, and either adds a membership and changes nothing of the account. The
// address must be one the account holds verified (a mark an organisation's
// administrator made alone does not count: EmailRow.Holds), on the domain exactly.

// Joinable is an organisation a person may join by an address of theirs.
type Joinable struct {
	Tenant store.TenantRef
	Domain string
	// Join is how: store.JoinModeAuto, store.JoinModeRequest, or "sso" (the
	// organisation's own single sign-on takes them: signing in through it).
	Join string
	// Request is the person's pending request to join it, when there is one.
	Request *JoinStatus
}

// JoinSSO is the join of an address whose domain routes to the organisation's own
// single sign-on, which takes people when the organisation's registration is open.
const JoinSSO = "sso"

// joinCandidate is a verified address of the account and where it joins.
type joinCandidate struct {
	row            store.EmailRow
	tenant, domain string
	mode           string
}

// joinCandidates are, for the verified addresses of the account, the organisations
// whose domains join them: not the personal home, not one the person is in (any
// state), not a disabled one, and not one whose registration is closed (closed
// turns every join off).
func (s *Service) joinCandidates(ctx context.Context, u store.User) ([]joinCandidate, error) {
	rows, err := s.Emails(ctx, u)
	if err != nil {
		return nil, err
	}
	var out []joinCandidate
	var mem map[string]bool
	for _, r := range rows {
		if !r.Holds() {
			continue
		}
		tenant, domain, mode, ok := s.joinOf(ctx, r.Email)
		if !ok && s.cfg.RouteDomain != nil {
			// No join mode: a domain routed to the organisation's own single sign-on
			// takes people who sign in through it (while its registration is open).
			t, provider, routed := s.cfg.RouteDomain(ctx, r.Email)
			rt := s.provs.getID(provider)
			if !routed || rt == nil || rt.row.Owner != t || !rt.row.Enabled {
				continue
			}
			tenant, domain, mode, ok = t, "", JoinSSO, true
		}
		if !ok || tenant == store.DefaultTenantID || s.st.TenantDisabled(tenant) {
			continue
		}
		if mem == nil {
			ms, err := store.ListMemberships(ctx, s.st.Q(), u.ID)
			if err != nil {
				return nil, err
			}
			mem = make(map[string]bool, len(ms))
			for _, m := range ms {
				mem[m.TenantID] = true
			}
		}
		reg := s.RegistrationMode(ctx, tenant)
		if mem[tenant] || reg == settings.RegClosed || mode == JoinSSO && reg != settings.RegOpen {
			continue
		}
		if slices.ContainsFunc(out, func(c joinCandidate) bool { return c.tenant == tenant }) {
			continue
		}
		out = append(out, joinCandidate{row: r, tenant: tenant, domain: domain, mode: mode})
	}
	return out, nil
}

// Joinable lists the organisations the person may join by an address of theirs,
// with their pending request to each. The reads are the account's addresses
// and memberships, the in-memory domain map, and one read of the request index
// for each organisation that takes requests.
func (s *Service) Joinable(ctx context.Context, u store.User) ([]Joinable, error) {
	cands, err := s.joinCandidates(ctx, u)
	if err != nil {
		return nil, err
	}
	out := make([]Joinable, 0, len(cands))
	for _, c := range cands {
		j := Joinable{Domain: c.domain, Join: c.mode}
		j.Tenant, _ = s.st.TenantRefOf(c.tenant)
		// A domain that joins at once, in an organisation that holds its new members for approval, is a request.
		held := c.mode == store.JoinModeAuto && s.approvalOn(ctx, c.tenant)
		if held {
			j.Join = store.JoinModeRequest
		}
		if c.mode == store.JoinModeRequest || held {
			if r, err := store.PendingJoinOf(ctx, s.st.Q(), c.tenant, u.ID, s.now()); err == nil {
				j.Request = s.joinStatus(ctx, r)
			} else if !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		}
		out = append(out, j)
	}
	return out, nil
}

// JoinOutcome is what asking to join did: Joined when the person is in (the
// domain joins at once), else Request is the request that waits.
type JoinOutcome struct {
	Joined  bool
	Tenant  store.TenantRef
	Request *JoinStatus
}

// RequestJoinAs is the signed-in person asking to join an organisation by a
// verified address of theirs on one of its domains that joins people: at once
// for `auto`, as a request its administrators decide for `request`. A person who
// is in already (any state: a suspended member is not let round it) is 409
// already_member; an organisation or domain that takes nobody that way is 403
// join_not_allowed, whether or not the organisation exists. At most
// JoinRequestsPerDay requests a day for one address, and MaxPendingJoins
// waiting for an organisation.
func (s *Service) RequestJoinAs(ctx context.Context, u store.User, tenant, ip string) (*JoinOutcome, error) {
	if tenant == store.DefaultTenantID {
		return nil, errNotJoinable()
	}
	if _, err := store.GetMembership(ctx, s.st.Q(), tenant, u.ID); err == nil {
		return nil, coded(409, "already_member", "You are in this organization already.")
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	cands, err := s.joinCandidates(ctx, u)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(cands, func(c joinCandidate) bool { return c.tenant == tenant && c.mode != JoinSSO })
	if i < 0 {
		return nil, errNotJoinable()
	}
	c := cands[i]
	out := &JoinOutcome{}
	out.Tenant, _ = s.st.TenantRefOf(tenant)
	if c.mode == store.JoinModeAuto && !s.approvalOn(ctx, tenant) {
		if _, err := s.joinAccountNow(ctx, u, c, false, ip); err != nil {
			return nil, err
		}
		out.Joined = true
		return out, nil
	}
	r := store.JoinRequest{TenantID: tenant, UserID: u.ID, Username: u.Username, Name: u.Name, Email: c.row.Email, Domain: c.domain,
		Lang: locale.ResolveAcceptLanguage(acceptLanguage(ctx)), TokenHash: hashToken(randomToken())}
	st, err := s.submitJoin(ctx, r, "", ip)
	if err != nil {
		return nil, err
	}
	out.Request = st
	return out, nil
}

func errNotJoinable() *Error {
	return coded(403, "join_not_allowed", "Your verified addresses do not let you join this organization this way.")
}

// WithdrawJoinAs is the person withdrawing their own pending request.
func (s *Service) WithdrawJoinAs(ctx context.Context, u store.User, id, ip string) (*JoinStatus, error) {
	now := s.now().UTC()
	var r store.JoinRequest
	err := s.st.Tx(ctx, func(q store.Q) error {
		got, ok, err := store.WithdrawAccountJoin(ctx, q, u.ID, id, now)
		if errors.Is(err, store.ErrNotFound) {
			return errNoJoinRequest()
		} else if err != nil {
			return err
		} else if !ok {
			return errJoinDecided()
		}
		r = got
		return notify.WithAudit(ctx, q, notify.JoinWithdrawn, notify.Entry{Actor: u.ID, User: u.ID, Tenant: r.TenantID, Username: u.Username, IP: ip, Now: now,
			Detail: map[string]any{"request": r.ID, "username": u.Username, "email": r.Email, "domain": r.Domain}})
	})
	if err != nil {
		return nil, err
	}
	r.State, r.DecidedAt = store.JoinWithdrawn, now
	return s.joinStatus(ctx, r), nil
}

// joinAccountNow puts an account in the organisation a candidate address joins
// (the domain's automatic join: auto): the role is the organisation's
// domains.joinRole, the way in "domain". The person is told, and the audit row
// is join_auto. added is false when they were in already. automatic is a join
// at sign-in, not the person's asking: it never puts back a person who left
// (store.ErrJoinDeclined, added false).
func (s *Service) joinAccountNow(ctx context.Context, u store.User, c joinCandidate, automatic bool, ip string) (bool, error) {
	cap, err := s.PeopleCap(ctx, c.tenant)
	if err != nil {
		return false, err
	}
	role := s.joinRole(ctx, c.tenant)
	added, err := store.AddMembership(ctx, s.st.Q(), store.NewMembership{Tenant: c.tenant, User: u.ID, Role: role, Via: store.ViaDomain, Now: s.now(), PeopleCap: cap, Automatic: automatic})
	if errors.Is(err, store.ErrPeopleLimit) {
		return false, errPeopleLimit()
	} else if errors.Is(err, store.ErrJoinDeclined) {
		return false, nil // they left it since the read of join_declined
	} else if err != nil || !added {
		return false, err
	}
	s.membershipDropped(u.ID)
	ref, _ := s.st.TenantRefOf(c.tenant)
	if err := notify.WithAudit(ctx, s.st.Q(), notify.JoinedByDomain, notify.Entry{Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Tenant: c.tenant, Now: s.now(),
		Detail:  map[string]any{"username": u.Username, "email": c.row.Email, "domain": c.domain, "role": role},
		To:      []string{u.ID},
		Ref:     c.tenant,
		Payload: map[string]any{"tenant": ref.Name, "by": "", "domain": c.domain}}); err != nil {
		s.log.Warn("could not write a notification", "error", err)
	}
	return true, nil
}

// joinByDomain puts a person in every organisation whose domain joins by `auto`
// for a verified address of theirs: asked at sign-in and when an address is
// verified. It leaves out a person an organisation took out or who left it
// (join_declined: asking is how they come back), a site administrator (no
// organisation's rule reaches one), and a disabled account. Nothing is asked of
// the database while no domain joins anyone (the in-memory map), and a failure is
// logged: it never stops a sign-in.
func (s *Service) joinByDomain(ctx context.Context, userID, ip string) {
	if s.cfg.JoiningTenants == nil || len(s.cfg.JoiningTenants(ctx)) == 0 {
		return
	}
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), userID)
	if err != nil || u.Disabled || u.IsSiteAdmin() {
		return
	}
	cands, err := s.joinCandidates(ctx, *u)
	if err != nil {
		s.log.Warn("could not look for the organizations an address joins", "user", userID, "error", err)
		return
	}
	var declined map[string]bool
	for _, c := range cands {
		if c.mode != store.JoinModeAuto {
			continue
		}
		if declined == nil {
			if declined, err = store.DeclinedTenants(ctx, s.st.Q(), userID); err != nil {
				s.log.Warn("could not read the organizations a person left", "user", userID, "error", err)
				return
			}
		}
		if declined[c.tenant] {
			continue
		}
		if s.approvalOn(ctx, c.tenant) {
			s.holdAutomatic(ctx, *u, c, ip)
			continue
		}
		if _, err := s.joinAccountNow(ctx, *u, c, true, ip); err != nil {
			s.log.Info("a domain did not join a person", "user", userID, "tenant", c.tenant, "error", err)
		}
	}
}

// holdAutomatic is a domain's automatic join, at the person's sign-in, in an
// organisation that holds its new members for approval: it becomes a pending
// request, once. A person who asked before (whatever became of it) is not asked
// again at every sign-in: asking again is theirs to do (RequestJoinAs). A failure
// is logged and never stops the sign-in.
func (s *Service) holdAutomatic(ctx context.Context, u store.User, c joinCandidate, ip string) {
	if asked, err := store.JoinAskedBy(ctx, s.st.Q(), c.tenant, u.ID); err != nil {
		s.log.Warn("could not look for the requests of a person", "user", u.ID, "error", err)
		return
	} else if asked {
		return
	}
	r := store.JoinRequest{TenantID: c.tenant, UserID: u.ID, Username: u.Username, Name: u.Name, Email: c.row.Email, Domain: c.domain,
		Lang: locale.ResolveAcceptLanguage(acceptLanguage(ctx)), TokenHash: hashToken(randomToken())}
	if _, err := s.submitJoin(ctx, r, "", ip); err != nil {
		s.log.Info("a domain did not ask for a person to join", "user", u.ID, "tenant", c.tenant, "error", err)
	}
}
