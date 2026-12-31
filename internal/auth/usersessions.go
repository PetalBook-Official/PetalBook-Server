package auth

import (
	"context"
	"errors"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

// What a site administrator sees of a person's sign-ins and may end (milestone
// 3.10). Another tenant's administrator never reaches these: the API answers
// them as it does for a person who does not exist, and each function checks it
// again.

// SessionView is one sign-in of a person as the administrator sees it.
type SessionView struct {
	ID                string
	UserAgent, Method string
	Created, LastUsed time.Time
	Held              bool
	// Client is what the client said it is.
	Client clientinfo.Client
	// Current is the session the administrator is using for this request.
	Current bool
}

// siteTarget is the person looked at by who reads people across the site (a
// site administrator), or NotFound for anyone else asking.
func (s *Service) siteTarget(ctx context.Context, actor *Principal, userID string) (*store.User, error) {
	if actor == nil || !actor.Access.SiteWide(authz.TenantUsersRead) {
		return nil, errf(NotFound, "No such user.")
	}
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errf(NotFound, "No such user.")
	}
	return u, err
}

// siteTargetToChange is siteTarget for a change: a site administrator's
// sessions and accounts are changed only by who holds site.admins.manage.
func (s *Service) siteTargetToChange(ctx context.Context, actor *Principal, userID string) (*store.User, error) {
	u, err := s.siteTarget(ctx, actor, userID)
	if err != nil {
		return nil, err
	}
	if u.IsSiteAdmin() && !actor.Access.Can(authz.SiteAdminsManage, "") {
		return nil, errf(Forbidden, "Only a site administrator may change a site administrator.")
	}
	return u, nil
}

// UserSessions lists a person's sessions, the one used last first.
func (s *Service) UserSessions(ctx context.Context, actor *Principal, userID string) ([]SessionView, error) {
	if _, err := s.siteTarget(ctx, actor, userID); err != nil {
		return nil, err
	}
	return s.sessionViews(ctx, userID, actor.SessionID)
}

// sessionViews are a person's sessions, the one used last first; current is the session of who asks.
func (s *Service) sessionViews(ctx context.Context, userID, current string) ([]SessionView, error) {
	rows, err := store.ListUserSessions(ctx, s.st.Q(), userID)
	if err != nil {
		return nil, err
	}
	out := make([]SessionView, len(rows))
	for i, r := range rows {
		out[i] = SessionView{r.ID, r.UserAgent, r.Method, r.Created, r.LastUsed, r.Held, r.Info, current != "" && r.ID == current}
	}
	return out, nil
}

// OwnSessions lists the sessions of the person themself.
func (s *Service) OwnSessions(ctx context.Context, p *Principal) ([]SessionView, error) {
	return s.sessionViews(ctx, p.User.ID, p.SessionID)
}

// EndOwnSession ends one of the person's own sessions, the current one too; NotFound for any other.
func (s *Service) EndOwnSession(ctx context.Context, p *Principal, id, ip string) error {
	why := store.EndElsewhere
	if id == p.SessionID {
		why = "" // a logout
	}
	if err := s.st.Tx(ctx, func(q store.Q) error {
		return store.EndUserSession(ctx, q, id, p.User.ID, why, s.now())
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errf(NotFound, "No such session.")
		}
		return err
	}
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
	s.AuditIn(ctx, AuditEvent{Kind: "sessions_ended", Actor: p.User.ID, User: p.User.ID, Username: p.User.Username, IP: ip, Detail: map[string]any{"by": "self", "count": 1}})
	return nil
}

// EndOtherSessions ends every session of the person but the one they use, and says how many
// there were. In an app the one they use is the device's, whose page keeps all of its own.
func (s *Service) EndOtherSessions(ctx context.Context, p *Principal, ip string) (int, error) {
	rows, err := store.ListUserSessions(ctx, s.st.Q(), p.User.ID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		if r.ID != p.SessionID {
			n++
		}
	}
	if p.Device != "" {
		err = store.DeleteSessionsBesideDevice(ctx, s.st.Q(), p.User.ID, p.Device, store.EndElsewhere, s.now())
		s.evictUser(p.User.ID, "")
	} else {
		err = s.SignOutEverywhere(ctx, p.User.ID, p.SessionID)
	}
	if err != nil {
		return 0, err
	}
	s.AuditIn(ctx, AuditEvent{Kind: "sessions_ended", Actor: p.User.ID, User: p.User.ID, Username: p.User.Username, IP: ip, Detail: map[string]any{"by": "self", "count": n}})
	return n, nil
}

// EndUserSession ends one session of a person. The browser that held it is told,
// the next time it comes, that it was signed out elsewhere.
func (s *Service) EndUserSession(ctx context.Context, actor *Principal, userID, id, ip string) error {
	u, err := s.siteTargetToChange(ctx, actor, userID)
	if err != nil {
		return err
	}
	// The delete and the record of why are one change: a session that is gone
	// with no reason kept would tell its browser nothing.
	if err := s.st.Tx(ctx, func(q store.Q) error {
		return store.EndUserSession(ctx, q, id, userID, store.EndElsewhere, s.now())
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errf(NotFound, "No such session.")
		}
		return err
	}
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
	s.AuditIn(ctx, AuditEvent{Kind: "sessions_ended", Actor: actor.User.ID, User: userID, Username: u.Username, IP: ip, Detail: map[string]any{"by": "admin", "count": 1}})
	return nil
}

// EndUserSessions ends every session of a person and says how many there were.
func (s *Service) EndUserSessions(ctx context.Context, actor *Principal, userID, ip string) (int, error) {
	u, err := s.siteTargetToChange(ctx, actor, userID)
	if err != nil {
		return 0, err
	}
	rows, err := store.ListUserSessions(ctx, s.st.Q(), userID)
	if err != nil {
		return 0, err
	}
	if err := s.SignOutEverywhere(ctx, userID, ""); err != nil {
		return 0, err
	}
	s.AuditIn(ctx, AuditEvent{Kind: "sessions_ended", Actor: actor.User.ID, User: userID, Username: u.Username, IP: ip, Detail: map[string]any{"by": "admin", "count": len(rows)}})
	return len(rows), nil
}

// UserLinks lists the accounts a person has linked for signing in.
func (s *Service) UserLinks(ctx context.Context, actor *Principal, userID string) ([]LinkView, error) {
	if _, err := s.siteTarget(ctx, actor, userID); err != nil {
		return nil, err
	}
	return s.Links(ctx, userID)
}

// DisconnectLink removes one linked account of a person, unless it is the
// only way they can sign in.
func (s *Service) DisconnectLink(ctx context.Context, actor *Principal, userID, linkID, ip string) error {
	if _, err := s.siteTargetToChange(ctx, actor, userID); err != nil {
		return err
	}
	return s.unlinkAccount(ctx, userID, linkID, actor.User.ID, "admin", ip)
}
