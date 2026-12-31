package api

import (
	"context"
	"net/http"
	"slices"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The connected third-party apps: what a grant is and can do now, what is ended or made
// smaller, and how that is written down ("Third-party apps and tokens: who limits them,
// who disconnects them" in docs/api.md).

// Why a grant can do less than it was given.
const (
	reasonThirdPartyOff  = "third_party_off"
	reasonThirdPartyRead = "third_party_read"
	reasonApp            = "app_not_allowed"
	reasonExpired        = "expired"
	reasonSSO            = "sso"
	reasonRole           = "role"
	reasonExport         = "export"
)

// Who ended or reduced a grant, as the audit says it.
const (
	byUser  = "user"
	byAdmin = "admin"
	bySpace = "space"
)

// grantBatch is how many grants are read, and ended, at a time.
const grantBatch = 500

// level is how much may be done, and why that is not all of it.
type level struct {
	access, reason string
}

// cap lowers l to access for reason, when that is less: of two causes of the
// same level the one asked first is told.
func (l level) cap(access, reason string) level {
	if settings.StricterAccess(l.access, access) != l.access {
		return level{access, reason}
	}
	return l
}

// placeLevel is what an app may do in a tenant, before anything of a space or a person.
func (s *server) placeLevel(ctx context.Context, tenant, app string) (level, error) {
	l := level{access: settings.MachineWrite}
	v, err := s.settings.Access(ctx, tenant, settings.ThirdPartyAccess)
	if err != nil {
		return l, err
	}
	if v == settings.MachineOff {
		return l.cap(v, reasonThirdPartyOff), nil
	}
	rules, err := s.settings.Apps(ctx, tenant)
	if err != nil {
		return l, err
	}
	if ok, _ := rules.Allows(app); !ok {
		return l.cap(settings.MachineOff, reasonApp), nil
	}
	return l.cap(v, reasonThirdPartyRead), nil
}

type grantSpace struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Effective string `json:"effective"`
}

type grantClient struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

type grantResp struct {
	ID     string      `json:"id"`
	App    string      `json:"app"`
	Client grantClient `json:"client"`
	Tenant string      `json:"tenant"`
	Access string      `json:"access"`
	// Effective is what the grant can do now, and Reason why that is less than
	// Access; Ends is when thirdParty.maxDays ends it.
	Effective string       `json:"effective"`
	Reason    *string      `json:"reason"`
	Ends      *string      `json:"ends"`
	Spaces    []grantSpace `json:"spaces"`
	Created   string       `json:"created"`
	LastUsed  *string      `json:"lastUsed"`
	// NeedsRemake: as for a token, the grant is refused until the person authorises again after signing in
	// through the organisation's single sign-on.
	NeedsRemake bool `json:"needsRemake"`
}

// grantViews are the grants as they are answered, each with what it can do
// now. The statements are the same number however many grants and people there
// are. In an administrator's answer (within) a space that is not of the grant's
// tenant is not told of.
func (s *server) grantViews(ctx context.Context, rows []store.OAuthGrantRow, within bool) ([]grantResp, error) {
	ids, owners := make([]string, len(rows)), make(map[string]string, len(rows))
	for i, g := range rows {
		ids[i], owners[g.ID] = g.ID, g.UserID
	}
	standing := map[string]map[string]spaces.Standing{}
	if len(rows) > 0 {
		var err error
		if standing, err = s.spaces.GrantStandings(ctx, ids, owners); err != nil {
			return nil, err
		}
	}
	now := s.tokens.Now()
	out := make([]grantResp, len(rows))
	for i, g := range rows {
		days, err := s.settings.MaxDays(ctx, g.TenantID, settings.ThirdPartyMaxDays)
		if err != nil {
			return nil, err
		}
		place, err := s.placeLevel(ctx, g.TenantID, g.App)
		if err != nil {
			return nil, err
		}
		v := grantResp{ID: g.ID, App: g.App, Client: grantClient{g.ClientName, g.ClientID}, Tenant: g.TenantID, Access: g.Access,
			Spaces: []grantSpace{}, Created: rfc3339(g.Created), LastUsed: timeOrNil(g.LastUsed)}
		if days > 0 {
			e := rfc3339(g.Created.Add(time.Duration(days) * 24 * time.Hour))
			v.Ends = &e
		}
		expired := days > 0 && !now.Before(g.Created.Add(time.Duration(days)*24*time.Hour))
		asksSSO := s.auth != nil && s.auth.GrantAsksSSO(ctx, g.TenantID, g.Proof)
		v.NeedsRemake = asksSSO
		best := level{access: ""}
		for _, sp := range g.Spaces {
			st := standing[g.ID][sp.ID]
			if within && st.TenantID != g.TenantID {
				continue
			}
			l := level{access: g.Access}
			if expired {
				l = l.cap(settings.MachineOff, reasonExpired)
			}
			if place.access == settings.MachineOff {
				l = l.cap(place.access, place.reason)
			}
			if asksSSO && st.Member {
				l = l.cap(settings.MachineOff, reasonSSO)
			}
			if place.access == settings.MachineRead {
				l = l.cap(place.access, place.reason)
			}
			switch {
			case st.Disabled || st.TenantID != g.TenantID || !st.Perms.Has(perm.Read) || s.opt.Store.TenantDisabled(g.TenantID):
				l = l.cap(settings.MachineOff, reasonRole)
			case !st.Perms.Has(perm.Write):
				l = l.cap(settings.MachineRead, reasonRole)
			}
			if !s.canExport(ctx, spaces.Info{TenantID: st.TenantID, Perms: st.Perms}) {
				l = l.cap(settings.MachineOff, reasonExport)
			}
			own, err := s.settings.SpaceAccess(ctx, g.TenantID, sp.ID)
			if err != nil {
				return nil, err
			}
			switch own.Effective {
			case settings.MachineOff:
				l = l.cap(own.Effective, reasonThirdPartyOff)
			case settings.MachineRead:
				l = l.cap(own.Effective, reasonThirdPartyRead)
			}
			name := st.Name
			if st.Perms == 0 {
				name = "" // the owner no longer reaches it
			}
			v.Spaces = append(v.Spaces, grantSpace{sp.ID, name, l.access})
			if best.access == "" || settings.StricterAccess(best.access, l.access) != l.access {
				best = l
			}
		}
		if best.access == "" { // no space is left
			best = level{settings.MachineOff, reasonRole}
		}
		v.Effective = best.access
		if settings.StricterAccess(best.access, g.Access) == best.access && best.access != g.Access {
			v.Reason = &best.reason
		}
		out[i] = v
	}
	return out, nil
}

// auditGrant writes down that a grant ended or was made smaller.
func (s *server) auditGrant(c *call, e auth.AuditEvent, g store.OAuthGrantRow, by string, more map[string]any) {
	detail := map[string]any{"grant": g.ID, "client": g.ClientName, "app": g.App, "by": by}
	for k, v := range more {
		detail[k] = v
	}
	tenant := g.TenantID
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	e.Actor, e.User, e.Tenant, e.Detail = c.user().ID, g.UserID, tenant, detail
	s.audit(c, e)
}

// writeAudit writes what is queued now, so that the rows of a large batch are
// not more than the queue holds.
func (s *server) writeAudit(ctx context.Context) {
	if s.auth != nil {
		s.auth.FlushAudit(ctx)
	}
}

// connected says a grant is one its person has in use: not an approval still
// waiting to be redeemed, and not one left unused too long.
func (s *server) connected(g store.OAuthGrantRow) bool {
	return g.PendingUntil.IsZero() && !g.LastUsed.Before(s.liveSince())
}

// endGrants ends the grants of rows, writes one audit row for each that was
// there, and returns those of them that were connections: the ones an answer
// counts and a person is told of.
func (s *server) endGrants(ctx context.Context, c *call, rows []store.OAuthGrantRow, by string) ([]store.OAuthGrantRow, error) {
	ids := make([]string, len(rows))
	for i, g := range rows {
		ids[i] = g.ID
	}
	gone, err := store.DeleteOAuthGrants(ctx, s.opt.Store.Q(), ids)
	if err != nil {
		return nil, err
	}
	s.oauth.Ended(gone, "disconnected by the "+by)
	var out []store.OAuthGrantRow
	for _, g := range rows {
		if slices.Contains(gone, g.ID) {
			s.auditGrant(c, auth.AuditEvent{Kind: "grant_revoked"}, g, by, nil)
			if s.connected(g) {
				out = append(out, g)
			}
		}
	}
	s.writeAudit(ctx)
	return out, nil
}

// eachGrant reads the grants f selects, newest first, a batch at a time, and
// gives each batch to do.
func (s *server) eachGrant(ctx context.Context, f store.GrantFilter, do func([]store.OAuthGrantRow) error) error {
	f.Limit = grantBatch
	for {
		rows, err := s.oauth.List(ctx, store.AllTenants(), f)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			if err := do(rows); err != nil {
				return err
			}
		}
		if len(rows) < grantBatch {
			return nil
		}
		last := rows[len(rows)-1]
		f.AfterCreated, f.AfterID = last.Created, last.ID
	}
}

// appOfQuery is the app a request names: "" is the app that is not known. It
// answers 400 for what is not one.
func appOfQuery(c *call, raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	app, err := settings.NormalizeApp(raw)
	if err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "An app is named by its host, or @local.")
		return "", false
	}
	return app, true
}

// --- a person's own grants ----------------------------------------------------

func (s *server) liveSince() time.Time { return s.tokens.Now().Add(-oauth.IdleExpiry) }

func (s *server) listMyGrants(c *call) {
	if !s.oauthThere(c) {
		return
	}
	ctx := c.r.Context()
	rows, err := s.oauth.List(ctx, c.reach(), store.GrantFilter{UserID: c.user().ID, UsedSince: s.liveSince(), Limit: grantBatch})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out, err := s.grantViews(ctx, rows, false)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Grants []grantResp `json:"grants"`
	}{out})
}

// myGrant is the caller's grant of the path, or 404.
func (s *server) myGrant(c *call) (store.OAuthGrantRow, bool) {
	rows, err := s.oauth.List(c.r.Context(), c.reach(), store.GrantFilter{ID: c.r.PathValue("id"), UserID: c.user().ID, UsedSince: s.liveSince(), Limit: 1})
	if err != nil {
		s.fail(c.w, err)
		return store.OAuthGrantRow{}, false
	}
	if len(rows) == 0 {
		writeError(c.w, http.StatusNotFound, "not_found", "No such grant.")
		return store.OAuthGrantRow{}, false
	}
	return rows[0], true
}

// reduceGrant makes a grant smaller (store.ReduceOAuthGrant), writes it down,
// and says what was taken away. The access tokens given out already follow at
// their next request.
func (s *server) reduceGrant(ctx context.Context, c *call, g store.OAuthGrantRow, readOnly bool, remove []string, by string) (out store.GrantReduced, err error) {
	err = s.opt.Store.Tx(ctx, func(q store.Q) (err error) {
		out, err = store.ReduceOAuthGrant(ctx, q, g.ID, readOnly, remove)
		return err
	})
	if err != nil {
		return out, err
	}
	switch {
	case out.Ended:
		s.oauth.Ended([]string{g.ID}, "no space left")
		s.auditGrant(c, auth.AuditEvent{Kind: "grant_revoked"}, g, by, nil)
	case out.Write || len(out.Spaces) > 0:
		s.oauth.Changed(g.ID)
		taken := map[string]any{}
		if out.Write {
			taken["access"] = "write"
		}
		if len(out.Spaces) > 0 {
			taken["spaces"] = out.Spaces
		}
		s.auditGrant(c, auth.AuditEvent{Kind: "grant_reduced"}, g, by, taken)
	}
	return out, nil
}

func (s *server) patchMyGrant(c *call) {
	if !s.oauthThere(c) {
		return
	}
	var req struct {
		Access *string   `json:"access"`
		Spaces *[]string `json:"spaces"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	g, ok := s.myGrant(c)
	if !ok {
		return
	}
	invalid := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	readOnly := false
	if a := req.Access; a != nil {
		switch {
		case *a != settings.MachineRead && *a != settings.MachineWrite:
			invalid("Access must be read or write.")
			return
		case *a == settings.MachineWrite && g.Access != settings.MachineWrite:
			invalid("Giving an app more needs it to be connected again.")
			return
		}
		readOnly = *a == settings.MachineRead
	}
	var remove []string
	if req.Spaces != nil {
		if len(*req.Spaces) == 0 {
			invalid("Keep at least one space, or disconnect the app.")
			return
		}
		has := func(id string) bool {
			return slices.ContainsFunc(g.Spaces, func(x store.TokenSpace) bool { return x.ID == id })
		}
		for _, id := range *req.Spaces {
			if !has(id) {
				invalid("Giving an app more needs it to be connected again.")
				return
			}
		}
		for _, x := range g.Spaces {
			if !slices.Contains(*req.Spaces, x.ID) {
				remove = append(remove, x.ID)
			}
		}
	}
	ctx := c.r.Context()
	if _, err := s.reduceGrant(ctx, c, g, readOnly, remove, byUser); err != nil {
		s.fail(c.w, err)
		return
	}
	if g, ok = s.myGrant(c); !ok {
		return
	}
	out, err := s.grantViews(ctx, []store.OAuthGrantRow{g}, false)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out[0])
}

// revokeMyGrant ends one grant of the caller's.
func (s *server) revokeMyGrant(c *call) {
	if !s.oauthThere(c) {
		return
	}
	g, ok := s.myGrant(c)
	if !ok {
		return
	}
	if _, err := s.endGrants(context.WithoutCancel(c.r.Context()), c, []store.OAuthGrantRow{g}, byUser); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

type endedResp struct {
	Ended int `json:"ended"`
}

func (s *server) endMyGrants(c *call) {
	if !s.oauthThere(c) {
		return
	}
	f := store.GrantFilter{UserID: c.user().ID, CreatedUntil: s.tokens.Now(), IncludePending: true}
	if q := c.r.URL.Query(); q.Has("app") {
		app, ok := appOfQuery(c, q.Get("app"))
		if !ok {
			return
		}
		f.App = &app
	}
	ctx := context.WithoutCancel(c.r.Context())
	n := 0
	err := s.eachGrant(ctx, f, func(rows []store.OAuthGrantRow) error {
		gone, err := s.endGrants(ctx, c, rows, byUser)
		n += len(gone)
		return err
	})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, endedResp{n})
}
