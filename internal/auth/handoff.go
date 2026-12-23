package auth

import (
	"context"
	"errors"
	"time"

	"petalbook.app/server/internal/store"
)

// HandoffTTL is how long a ticket that carries a session to another host of the
// server is good for (5.14).
const HandoffTTL = 60 * time.Second

// ErrHandoff: the ticket is not good (unknown, used, expired, for another host,
// or its session has ended).
var ErrHandoff = errors.New("the handoff ticket is not good")

// HandoffBegin makes the one-time ticket that lets the session sessionID start
// a session of its own on host (a host this server serves, already judged by the
// caller). Only the ticket's hash is stored; the ticket is returned once.
func (s *Service) HandoffBegin(ctx context.Context, sessionID, host string) (string, error) {
	ticket := randomToken()
	now := s.now()
	if err := store.InsertHandoff(ctx, s.st.Q(), hashToken(ticket), sessionID, host, now, now.Add(HandoffTTL)); err != nil {
		return "", err
	}
	return ticket, nil
}

// HandoffComplete uses a ticket on host, once, and starts a session there for
// the same account, with the same proofs and the age of the session it came
// from (a hop does not lengthen a session). It returns the new session's
// cookie value. The organisation's own demands are the gate's, as for any
// session: a proof the old session lacked is not made up.
//
// only names the organisation whose host this is ("" for the app's): the session
// made there is for that organisation only, with that organisation's proof and
// no other (never what the source session proved elsewhere).
func (s *Service) HandoffComplete(ctx context.Context, ticket, host, only string) (string, error) {
	if ticket == "" || len(ticket) > 256 {
		return "", ErrHandoff
	}
	now := s.now().UTC()
	// The ticket is used up by the asking, whatever comes of it (not in the
	// transaction below: a refusal would roll its removal back).
	sid, err := store.TakeHandoff(ctx, s.st.Q(), hashToken(ticket), host, now)
	if errors.Is(err, store.ErrHandoffGone) {
		return "", ErrHandoff
	}
	if err != nil {
		return "", err
	}
	var token string
	err = s.st.Tx(ctx, func(q store.Q) error {
		old, _, err := store.LookupSession(ctx, q, sid)
		if errors.Is(err, store.ErrNotFound) || (err == nil && old.Held) {
			return ErrHandoff
		}
		if err != nil {
			return err
		}
		ua, _ := ctx.Value(userAgentKey{}).(string)
		token = randomToken()
		proofs, current := old.Proofs, old.CurrentTenant
		if only != "" {
			home := old.Proofs[store.DefaultTenantID]
			home.Only = only
			proofs, current = map[string]store.Proof{store.DefaultTenantID: home}, only
			if p, ok := old.Proofs[only]; ok {
				proofs[only] = p
			}
		}
		if err := store.InsertSession(ctx, q, store.Session{ID: hashToken(token), UserID: old.UserID, Created: old.Created, LastUsed: now, UserAgent: ua, Method: old.Method,
			Client: old.Client, CurrentTenant: current, Proofs: proofs,
			// The same device on another host: its client, and that it was counted today, go with it.
			Info: old.Info, ClientDay: old.ClientDay}); err != nil {
			return err
		}
		return store.TrimSessions(ctx, q, old.UserID, maxSessionsPerUser)
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// HandoffPeek is the person a ticket would sign in on host, without using it up
// (the page that asks them to confirm says who it is). ErrHandoff when the ticket
// is not good.
func (s *Service) HandoffPeek(ctx context.Context, ticket, host string) (*store.User, error) {
	if ticket == "" || len(ticket) > 256 {
		return nil, ErrHandoff
	}
	sid, err := store.PeekHandoff(ctx, s.st.Q(), hashToken(ticket), host, s.now())
	if errors.Is(err, store.ErrHandoffGone) {
		return nil, ErrHandoff
	}
	if err != nil {
		return nil, err
	}
	old, _, err := store.LookupSession(ctx, s.st.Q(), sid)
	if errors.Is(err, store.ErrNotFound) || (err == nil && old.Held) {
		return nil, ErrHandoff
	}
	if err != nil {
		return nil, err
	}
	u, _, err := s.cachedEntry(ctx, old.UserID)
	if err != nil {
		return nil, ErrHandoff
	}
	return u, nil
}

// Token kinds whose link is for an organisation's host (TokenTenant).
const (
	LinkInvite   = "invite"
	LinkRegister = "register"
)

// TokenTenant is the organisation a link's token belongs to, without using it:
// the invitation's organisation, the registration's (the personal home's for a
// sign-up that makes an organisation). ok is false for a token nobody has. A link
// built for an organisation's host (5.14) works there for that organisation's
// own flows only.
func (s *Service) TokenTenant(ctx context.Context, kind, token string) (tenant string, ok bool) {
	if token == "" || len(token) > 256 {
		return "", false
	}
	switch kind {
	case LinkInvite:
		inv, err := store.FindUsableInvite(ctx, s.st.Q(), hashToken(token), s.now())
		if err != nil {
			return "", false
		}
		return inv.TenantID, true
	case LinkRegister:
		reg, err := store.FindRegistration(ctx, s.st.Q(), hashToken(token), s.now())
		if err != nil {
			return "", false
		}
		if reg.OrgSlug != "" {
			return store.DefaultTenantID, true
		}
		return reg.TenantID, true
	}
	return "", false
}

type sessionScopeKey struct{}

// WithSessionScope marks the sign-ins made under ctx as an organisation's host's:
// every session they make is for that organisation only (Proof.Only), the one
// place the request's resolved host decides it, so that no sign-in path can forget.
func WithSessionScope(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, sessionScopeKey{}, tenant)
}

func sessionScopeOf(ctx context.Context) string {
	t, _ := ctx.Value(sessionScopeKey{}).(string)
	return t
}
