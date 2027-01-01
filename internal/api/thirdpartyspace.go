package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// What the managers of a space say of third-party apps in it: the space's own level of
// thirdParty.access, the grants of its people that name it, and taking it out of them.
// Of a grant's other spaces they are told nothing.

type spaceThirdPartyResp struct {
	Access struct {
		Value     *string `json:"value"`
		Effective string  `json:"effective"`
		Max       string  `json:"max"`
		By        string  `json:"by"`
		// Locked says the organization or the site keeps spaces from setting one.
		Locked bool `json:"locked"`
	} `json:"access"`
	People int `json:"people"`
	Grants int `json:"grants"`
}

// spaceGrantsFilter selects the grants that name the request's space and whose
// owners reach it now.
func (s *server) spaceGrantsFilter(c *call) (store.GrantFilter, bool) {
	in := c.sp.Info
	open, err := s.spaces.OpenToOrg(c.r.Context(), in.ID, in.TenantID)
	if err != nil {
		s.fail(c.w, err)
		return store.GrantFilter{}, false
	}
	return store.GrantFilter{Space: in.ID, SpaceTenant: in.TenantID, Reaching: true, SpaceOpen: open, UsedSince: s.liveSince()}, true
}

func (s *server) getSpaceThirdParty(c *call) {
	if !s.oauthThere(c) {
		return
	}
	ctx := c.r.Context()
	a, err := s.settings.SpaceAccess(ctx, c.sp.Info.TenantID, c.sp.Info.ID)
	if err != nil {
		s.failSetting(c, err)
		return
	}
	f, ok := s.spaceGrantsFilter(c)
	if !ok {
		return
	}
	var out spaceThirdPartyResp
	if a.Set != "" {
		out.Access.Value = &a.Set
	}
	out.Access.Effective, out.Access.Max, out.Access.By, out.Access.Locked = a.Effective, a.Max, string(a.By), a.Locked
	if out.Grants, out.People, err = store.CountGrants(ctx, s.opt.Store.Q(), f); err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) putSpaceThirdParty(c *call) {
	if !s.oauthThere(c) {
		return
	}
	var req map[string]json.RawMessage
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	var value *string
	raw, given := req["value"]
	if !given || len(req) != 1 || json.Unmarshal(raw, &value) != nil ||
		value != nil && !slices.Contains([]string{settings.MachineOff, settings.MachineRead, settings.MachineWrite}, *value) {
		writeError(c.w, http.StatusBadRequest, "invalid", `Send {"value": "off", "read", "write" or null}.`)
		return
	}
	ctx := c.r.Context()
	in := c.sp.Info
	before, err := s.settings.SpaceAccess(ctx, in.TenantID, in.ID)
	if err != nil {
		s.failSetting(c, err)
		return
	}
	if err := s.settings.SetSpaceAccess(ctx, in.TenantID, in.ID, value, c.user().ID); err != nil {
		s.failSetting(c, err)
		return
	}
	word := func(v string) any {
		if v == "" {
			return nil
		}
		return v
	}
	to := ""
	if value != nil {
		to = *value
	}
	if to != before.Set {
		tenant := in.TenantID
		if tenant == store.DefaultTenantID {
			tenant = ""
		}
		s.audit(c, auth.AuditEvent{Kind: "setting_changed", Actor: c.user().ID, Tenant: tenant,
			Detail: map[string]any{"key": settings.ThirdPartyAccess, "layer": "space", "space": in.ID, "source": "manual", "from": word(before.Set), "to": word(to)}})
	}
	s.getSpaceThirdParty(c)
}

type spaceGrantResp struct {
	ID     string `json:"id"`
	App    string `json:"app"`
	Client struct {
		Name string `json:"name"`
	} `json:"client"`
	Owner struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"owner"`
	Access    string  `json:"access"`
	Effective string  `json:"effective"`
	LastUsed  *string `json:"lastUsed"`
}

func (s *server) listSpaceGrants(c *call) {
	if !s.oauthThere(c) {
		return
	}
	limit, ok := listLimitOf(c)
	if !ok {
		return
	}
	f, ok := s.spaceGrantsFilter(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	f.Person = strings.TrimSpace(q.Get("q"))
	if q.Has("app") {
		app, ok := appOfQuery(c, q.Get("app"))
		if !ok {
			return
		}
		f.App = &app
	}
	ctx := c.r.Context()
	total, _, err := store.CountGrants(ctx, s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	f.Limit = limit + 1
	if cur := q.Get("cursor"); cur != "" {
		n, id, ok := parseCursor(cur)
		if !ok || id == "" {
			writeError(c.w, http.StatusBadRequest, "invalid", badCursor)
			return
		}
		f.AfterCreated, f.AfterID = time.UnixMilli(n).UTC(), id
	}
	rows, err := s.oauth.List(ctx, store.AllTenants(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = makeCursor(rows[limit-1].Created.UnixMilli(), rows[limit-1].ID)
	}
	views, err := s.grantViews(ctx, rows, true)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items := make([]spaceGrantResp, len(rows))
	for i, v := range views {
		it := &items[i]
		it.ID, it.App, it.Client.Name, it.Access, it.LastUsed = v.ID, v.App, v.Client.Name, v.Access, v.LastUsed
		it.Owner.ID, it.Owner.Name = rows[i].UserID, rows[i].OwnerName
		it.Effective = settings.MachineOff
		for _, sp := range v.Spaces {
			if sp.ID == c.sp.Info.ID {
				it.Effective = sp.Effective
			}
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []spaceGrantResp `json:"items"`
		Next  string           `json:"next"`
		Total int              `json:"total"`
	}{items, next, total})
}

type removedResp struct {
	Removed int `json:"removed"`
}

// takeSpace takes the request's space out of the grants f selects, ends those
// left with no space, and tells each person once. With counted, only those
// grants are counted and their people told.
func (s *server) takeSpace(c *call, f store.GrantFilter, counted map[string]bool) (int, error) {
	in := c.sp.Info
	ctx := context.WithoutCancel(c.r.Context())
	n := 0
	t := told{}
	err := s.eachGrant(ctx, f, func(rows []store.OAuthGrantRow) error {
		for _, g := range rows {
			got, err := s.reduceGrant(ctx, c, g, false, []string{in.ID}, bySpace)
			if err != nil {
				return err
			}
			if len(got.Spaces) > 0 && (counted == nil || counted[g.ID]) {
				n++
				t.grant(g)
			}
		}
		s.writeAudit(ctx)
		return nil
	})
	for userID, d := range t {
		if userID == c.user().ID {
			continue
		}
		slices.Sort(d.apps)
		payload := map[string]any{"by": bySpace, "apps": d.apps, "tokens": 0, "blocked": false, "space": in.Name}
		if r := s.toTenantRef(in.TenantID); r != nil && in.TenantID != store.DefaultTenantID {
			payload["tenant"] = r.Name
		}
		s.notify(ctx, userID, in.ID, payload)
	}
	return n, err
}

func (s *server) removeSpaceFromGrant(c *call) {
	if !s.oauthThere(c) {
		return
	}
	f, ok := s.spaceGrantsFilter(c)
	if !ok {
		return
	}
	f.ID, f.Limit = c.r.PathValue("id"), 1
	rows, err := s.oauth.List(c.r.Context(), store.AllTenants(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if len(rows) == 0 {
		writeError(c.w, http.StatusNotFound, "not_found", "No such grant.")
		return
	}
	n, err := s.takeSpace(c, f, nil)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, removedResp{n})
}

// removeSpaceFromGrants is of one app's grants or of all, those of people who
// reach the space no more and approvals not redeemed yet included: nothing of
// it comes back with them. Those are not counted, listed or told.
func (s *server) removeSpaceFromGrants(c *call) {
	if !s.oauthThere(c) {
		return
	}
	q := c.r.URL.Query()
	all := q.Get("all") == "true"
	if all == q.Has("app") || q.Has("all") && !all {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name one app with app, or say all=true.")
		return
	}
	f := store.GrantFilter{Space: c.sp.Info.ID, CreatedUntil: s.tokens.Now(), IncludePending: true}
	// The grants the space's people can see are chosen before any is changed.
	shown, ok := s.spaceGrantsFilter(c)
	if !ok {
		return
	}
	shown.CreatedUntil = f.CreatedUntil
	if !all {
		app, ok := appOfQuery(c, q.Get("app"))
		if !ok {
			return
		}
		f.App, shown.App = &app, &app
	}
	counted := map[string]bool{}
	err := s.eachGrant(c.r.Context(), shown, func(rows []store.OAuthGrantRow) error {
		for _, g := range rows {
			counted[g.ID] = true
		}
		return nil
	})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	n, err := s.takeSpace(c, f, counted)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, removedResp{n})
}
