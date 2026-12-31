package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// What administrators see and end of connected apps and API tokens: an
// organisation's only what is bound to their organisation, a site
// administrator all of it, or one organisation's with ?tenant=.

type thirdPartyReach struct {
	// tenant is the one the request is held to, "" for every tenant.
	tenant string
	// site: the caller holds the key across the site.
	site bool
}

// noSuchOrganization answers an id that is no organization of the caller's to
// see, whether or not it exists.
func noSuchOrganization(c *call) {
	writeError(c.w, http.StatusNotFound, "not_found", "That organization was not found.")
}

// thirdPartyReach is what the request of an administrator covers, or the refusal.
func (s *server) thirdPartyReach(c *call, key authz.Key) (thirdPartyReach, bool) {
	asked := c.r.URL.Query().Get("tenant")
	if c.siteWide(key) {
		if asked != "" {
			_, err := store.GetTenant(c.r.Context(), s.opt.Store.Q(), asked)
			if errors.Is(err, store.ErrNotFound) {
				noSuchOrganization(c)
				return thirdPartyReach{}, false
			}
			if err != nil {
				s.fail(c.w, err)
				return thirdPartyReach{}, false
			}
		}
		return thirdPartyReach{tenant: asked, site: true}, true
	}
	if !c.can(key) || c.tenant() == "" || c.tenant() == store.DefaultTenantID {
		// The personal home is no organisation: what is there is the person's account's.
		s.accountNotHeld(c)
		return thirdPartyReach{}, false
	}
	if asked != "" && asked != c.tenant() {
		noSuchOrganization(c)
		return thirdPartyReach{}, false
	}
	return thirdPartyReach{tenant: c.tenant()}, true
}

// protected says whether the caller may not end what this person has bound to
// this tenant: a site administrator's, for anyone but one of those, and what
// somebody holds who holds more than the caller (docs/design/custom-roles.md, 2.4).
func (s *server) protected(ctx context.Context, c *call, userID, tenant string) (bool, error) {
	q := s.opt.Store.Q()
	var err error
	if c.siteWide(authz.TenantTokensRevoke) {
		err = store.CoverAccount(ctx, q, c.p.Access, userID)
	} else {
		err = store.CoverMember(ctx, q, c.p.Access, tenant, userID)
	}
	if errors.Is(err, store.ErrOutranked) {
		return true, nil
	}
	if err != nil || c.can(authz.SiteAdminsManage) {
		return false, err
	}
	u, err := store.GetUser(ctx, q, store.AllTenants(), userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return u.IsSiteAdmin(), nil
}

func (s *server) refuseProtected(c *call, userID, tenant string) bool {
	no, err := s.protected(c.r.Context(), c, userID, tenant)
	if err != nil {
		s.fail(c.w, err)
		return true
	}
	if no {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only a site administrator may change a site administrator.")
	}
	return no
}

// protectedOnce is protected, asked once for each person and tenant of a batch.
func (s *server) protectedOnce(ctx context.Context, c *call) func(userID, tenant string) (bool, error) {
	seen := map[[2]string]bool{}
	return func(userID, tenant string) (bool, error) {
		k := [2]string{userID, tenant}
		no, ok := seen[k]
		if !ok {
			var err error
			if no, err = s.protected(ctx, c, userID, tenant); err != nil {
				return false, err
			}
			seen[k] = no
		}
		return no, nil
	}
}

// --- telling the people ---------------------------------------------------------

// maxToldApps is the most apps a notification names.
const maxToldApps = 5

// disconnected is what one action ended of one person's.
type disconnected struct {
	apps    []string
	tokens  int
	tenants []string
}

// told gathers what an action ended, by person: each is told once.
type told map[string]*disconnected

func (t told) of(userID, tenant string) *disconnected {
	d := t[userID]
	if d == nil {
		d = &disconnected{apps: []string{}}
		t[userID] = d
	}
	if !slices.Contains(d.tenants, tenant) {
		d.tenants = append(d.tenants, tenant)
	}
	return d
}

func (t told) grant(g store.OAuthGrantRow) {
	d := t.of(g.UserID, g.TenantID)
	if g.App != "" && !slices.Contains(d.apps, g.App) && len(d.apps) < maxToldApps {
		d.apps = append(d.apps, g.App)
	}
}

func (t told) token(x store.TokenRow) { t.of(x.UserID, x.TenantID).tokens++ }

// tell notifies each person of an administrator's action, except whoever did it.
func (s *server) tell(ctx context.Context, c *call, t told, blocked bool) {
	for userID, d := range t {
		if userID == c.user().ID {
			continue
		}
		slices.Sort(d.apps)
		payload := map[string]any{"by": byAdmin, "apps": d.apps, "tokens": d.tokens, "blocked": blocked}
		ref := store.DefaultTenantID
		if len(d.tenants) == 1 {
			ref = d.tenants[0]
			if r := s.toTenantRef(ref); r != nil && ref != store.DefaultTenantID {
				payload["tenant"] = r.Name
			}
		}
		s.notify(ctx, userID, ref, payload)
	}
}

func (s *server) notify(ctx context.Context, userID, ref string, payload map[string]any) {
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		return store.NotifyUser(ctx, q, userID, store.NotifyAppDisconnected, ref, payload, s.tokens.Now())
	})
	if err != nil {
		s.log.Warn("could not tell a person of a disconnected app", "user", userID, "error", err)
	}
}

// --- the connected apps -----------------------------------------------------------

type appItem struct {
	App       string   `json:"app"`
	Names     []string `json:"names"`
	People    int      `json:"people"`
	Grants    int      `json:"grants"`
	LastUsed  *string  `json:"lastUsed"`
	Allowed   bool     `json:"allowed"`
	BlockedBy *string  `json:"blockedBy"`
}

// listLimitOf is ?limit= of these lists: 1 to 200, default 50.
func listLimitOf(c *call) (int, bool) { return listLimit(c, 50, 200) }

const badCursor = "The cursor is not one this server gave."

func makeCursor(n int64, text string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(n, 10) + ":" + text))
}

func parseCursor(cur string) (n int64, text string, ok bool) {
	raw, isText := readCursor(cur)
	num, text, cut := strings.Cut(raw, ":")
	n, err := strconv.ParseInt(num, 10, 64)
	return n, text, isText && cut && err == nil
}

func (s *server) adminListApps(c *call) {
	reach, ok := s.thirdPartyReach(c, authz.TenantTokensRead)
	if !ok || !s.oauthThere(c) {
		return
	}
	limit, ok := listLimitOf(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	sort := q.Get("sort")
	switch sort {
	case "":
		sort = "people"
	case "people", "used", "app":
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "Sort is people, used or app.")
		return
	}
	f := store.AppsFilter{Grants: store.GrantFilter{Tenant: reach.tenant, UserID: q.Get("user"), UsedSince: s.liveSince()}, Query: strings.TrimSpace(q.Get("q")), Sort: sort, Limit: limit + 1}
	if cur := q.Get("cursor"); cur != "" {
		n, app, ok := parseCursor(cur)
		if !ok {
			writeError(c.w, http.StatusBadRequest, "invalid", badCursor)
			return
		}
		f.AfterValue, f.After = n, &app
	}
	ctx := c.r.Context()
	rows, err := store.ListApps(ctx, s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var total struct {
		Apps   int `json:"apps"`
		People int `json:"people"`
		Grants int `json:"grants"`
	}
	if total.Apps, total.People, total.Grants, err = store.CountApps(ctx, s.opt.Store.Q(), f); err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		n := int64(last.People)
		if sort == "used" {
			n = last.LastUsed
		}
		next = makeCursor(n, last.App)
	}
	tenant := reach.tenant
	if tenant == "" {
		tenant = store.DefaultTenantID // the personal home follows the site
	}
	rules, err := s.settings.Apps(ctx, tenant)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items := make([]appItem, len(rows))
	for i, r := range rows {
		it := appItem{App: r.App, Names: r.Names, People: r.People, Grants: r.Grants, LastUsed: timeOrNil(time.UnixMilli(r.LastUsed).UTC())}
		var by settings.Layer
		// An app that no layer blocks, only one that no list names, is blocked by nobody.
		if it.Allowed, by = rules.Allows(r.App); !it.Allowed && by != "" {
			layer := string(by)
			it.BlockedBy = &layer
		}
		items[i] = it
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []appItem `json:"items"`
		Next  string    `json:"next"`
		Total any       `json:"total"`
	}{items, next, total})
}

// --- who is behind a row ------------------------------------------------------------

type grantOwner struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

type adminGrantResp struct {
	grantResp
	Owner grantOwner `json:"owner"`
}

func (s *server) adminListGrants(c *call) {
	reach, ok := s.thirdPartyReach(c, authz.TenantTokensRead)
	if !ok || !s.oauthThere(c) {
		return
	}
	limit, ok := listLimitOf(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	f := store.GrantFilter{Tenant: reach.tenant, UserID: q.Get("user"), UsedSince: s.liveSince(), Space: q.Get("space"),
		Person: strings.TrimSpace(q.Get("q")), Addresses: c.can(authz.TenantUsersRead) || c.siteWide(authz.TenantUsersRead), Limit: limit + 1}
	if q.Has("app") {
		app, ok := appOfQuery(c, q.Get("app"))
		if !ok {
			return
		}
		f.App = &app
	}
	if cur := q.Get("cursor"); cur != "" {
		n, id, ok := parseCursor(cur)
		if !ok || id == "" {
			writeError(c.w, http.StatusBadRequest, "invalid", badCursor)
			return
		}
		f.AfterCreated, f.AfterID = time.UnixMilli(n).UTC(), id
	}
	ctx := c.r.Context()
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
	items := make([]adminGrantResp, len(rows))
	for i, r := range rows {
		items[i] = adminGrantResp{views[i], grantOwner{r.UserID, r.Username, r.OwnerName}}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []adminGrantResp `json:"items"`
		Next  string           `json:"next"`
	}{items, next})
}

func (s *server) adminRevokeGrant(c *call) {
	reach, ok := s.thirdPartyReach(c, authz.TenantTokensRevoke)
	if !ok || !s.oauthThere(c) {
		return
	}
	ctx := c.r.Context()
	rows, err := s.oauth.List(ctx, store.AllTenants(), store.GrantFilter{ID: c.r.PathValue("id"), Tenant: reach.tenant, Limit: 1})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if len(rows) == 0 {
		writeError(c.w, http.StatusNotFound, "not_found", "No such grant.")
		return
	}
	if s.refuseProtected(c, rows[0].UserID, rows[0].TenantID) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	gone, err := s.endGrants(ctx, c, rows, byAdmin)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	t := told{}
	for _, g := range gone {
		t.grant(g)
	}
	s.tell(ctx, c, t, false)
	c.w.WriteHeader(http.StatusNoContent)
}

// --- ending many ------------------------------------------------------------------

type disconnectedResp struct {
	Ended  int `json:"ended"`
	People int `json:"people"`
	Kept   int `json:"kept"`
}

// oneTarget checks that a request names what to end once: an app, a person,
// both, or all.
func oneTarget(app bool, user string, all bool) bool {
	if all {
		return !app && user == ""
	}
	return app || user != ""
}

func (s *server) adminDisconnect(c *call) {
	reach, ok := s.thirdPartyReach(c, authz.TenantTokensRevoke)
	if !ok || !s.oauthThere(c) {
		return
	}
	var req struct {
		App   *string `json:"app"`
		User  string  `json:"user"`
		All   bool    `json:"all"`
		Block bool    `json:"block"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !oneTarget(req.App != nil, req.User, req.All) || req.Block && (req.App == nil || *req.App == "") {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name one app, one person, or all of them; only an app can be blocked.")
		return
	}
	// Whatever is approved from here on is not this request's to end.
	f := store.GrantFilter{Tenant: reach.tenant, UserID: req.User, CreatedUntil: s.tokens.Now(), IncludePending: true}
	if req.App != nil {
		app, ok := appOfQuery(c, *req.App)
		if !ok {
			return
		}
		f.App = &app
	}
	ctx := context.WithoutCancel(c.r.Context())
	if req.Block && !s.blockApp(ctx, c, reach, *f.App) {
		return
	}
	var out disconnectedResp
	t := told{}
	guarded := s.protectedOnce(ctx, c)
	err := s.eachGrant(ctx, f, func(rows []store.OAuthGrantRow) error {
		end := rows[:0:0]
		for _, g := range rows {
			no, err := guarded(g.UserID, g.TenantID)
			if err != nil {
				return err
			}
			if no {
				if s.connected(g) {
					out.Kept++
				}
				continue
			}
			end = append(end, g)
		}
		gone, err := s.endGrants(ctx, c, end, byAdmin)
		out.Ended += len(gone)
		for _, g := range gone {
			t.grant(g)
		}
		return err
	})
	// Those ended before a failure are told of it all the same.
	s.tell(ctx, c, t, req.Block)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out.People = len(t)
	writeJSON(c.w, http.StatusOK, out)
}

// blockApp adds app to the block list of the caller's layer: the organisation's
// the request is held to, else the site's. The list is added to, never written
// over: a write made meanwhile is read and added to again.
func (s *server) blockApp(ctx context.Context, c *call, reach thirdPartyReach, app string) bool {
	may := c.can(authz.SiteSettingsManage)
	if reach.tenant != "" {
		may = c.can(authz.TenantSettingsWrite) || c.siteWide(authz.TenantSettingsWrite)
	}
	if !may {
		writeError(c.w, http.StatusForbidden, "forbidden", "Blocking an app needs the right to change the settings.")
		return false
	}
	if reach.tenant != "" {
		if err := settings.FollowsSite(reach.tenant); err != nil {
			s.failSetting(c, err)
			return false
		}
	}
	// What another server changed counts: the lists are read from the database
	// before the write, and judged from it after.
	s.settings.Invalidate()
	e, err := s.settings.Get(ctx, reach.tenant, settings.ThirdPartyApps)
	if err != nil {
		s.failSetting(c, err)
		return false
	}
	blocked := func() bool {
		s.settings.Invalidate()
		rules, err := s.settings.Apps(ctx, reach.tenant)
		if err != nil {
			s.failSetting(c, err)
			return false
		}
		if !rules.Blocks(app) {
			writeError(c.w, http.StatusConflict, settings.CodeLocked, "This list is locked, so the app could not be blocked. Nothing was disconnected.")
			return false
		}
		return true
	}
	// A locked list is not written; only what it blocks already counts.
	if reach.tenant != "" && e.Above.Mode == settings.Lock {
		return blocked()
	}
	base := e.Site.Value
	if reach.tenant != "" {
		base = nil
		if e.Tenant != nil {
			base = e.Tenant.Value
		}
	}
	for range 20 {
		doc := map[string]any{"mode": settings.AppsAny, "allow": []any{}, "block": []any{}}
		if m, ok := base.(map[string]any); ok {
			for k, v := range m {
				doc[k] = v
			}
		}
		block, _ := doc["block"].([]any)
		if block == nil {
			if l, ok := doc["block"].([]string); ok {
				for _, x := range l {
					block = append(block, x)
				}
			}
		}
		if slices.ContainsFunc(block, func(x any) bool { return x == app }) {
			return blocked()
		}
		doc["block"] = append(slices.Clone(block), app)
		ch := settings.Change{HasValue: true, Value: doc, HasBase: true, Base: base, By: c.user().ID}
		layer, tenant := "site", "-"
		if reach.tenant == "" {
			_, err = s.settings.SetSite(ctx, settings.ThirdPartyApps, ch)
		} else {
			layer, tenant = "tenant", reach.tenant
			ch.Site = c.siteWide(authz.TenantSettingsWrite)
			err = s.settings.SetTenant(ctx, reach.tenant, settings.ThirdPartyApps, ch)
		}
		var se *settings.Error
		if errors.As(err, &se) && se.Code == settings.CodeConflict {
			base = se.Current
			continue
		}
		if err != nil {
			s.failSetting(c, err)
			return false
		}
		detail := map[string]any{"key": settings.ThirdPartyApps, "layer": layer, "source": "manual", "from": base, "to": doc}
		if reach.tenant != "" {
			detail["tenant"] = reach.tenant
		}
		s.audit(c, auth.AuditEvent{Kind: "setting_changed", Actor: c.user().ID, Tenant: tenant, Detail: detail})
		return blocked()
	}
	writeError(c.w, http.StatusConflict, "conflict", "The list of apps kept changing. Try again.")
	return false
}

func (s *server) auditToken(c *call, t store.TokenRow, by string) {
	tenant := t.TenantID
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	s.audit(c, auth.AuditEvent{Kind: "token_revoked", Actor: c.user().ID, User: t.UserID, Tenant: tenant,
		Detail: map[string]any{"token": t.ID, "name": t.Name, "by": by}})
}

func (s *server) adminRevokeTokens(c *call) {
	reach, ok := s.thirdPartyReach(c, authz.TenantTokensRevoke)
	if !ok {
		return
	}
	var req struct {
		User string `json:"user"`
		All  bool   `json:"all"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !oneTarget(false, req.User, req.All) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name one person, or all.")
		return
	}
	now := s.tokens.Now()
	f := store.TokenFilter{Tenant: reach.tenant, UserID: req.User, LiveAt: now, CreatedUntil: now, Limit: grantBatch}
	ctx := context.WithoutCancel(c.r.Context())
	var out disconnectedResp
	t := told{}
	guarded := s.protectedOnce(ctx, c)
	var err error
	for {
		var rows []store.TokenRow
		if rows, err = s.tokens.List(ctx, store.AllTenants(), f); err != nil {
			break
		}
		for _, x := range rows {
			var no, done bool
			if no, err = guarded(x.UserID, x.TenantID); err != nil {
				break
			}
			if no {
				out.Kept++
				continue
			}
			if done, err = s.tokens.End(ctx, x.ID); err != nil {
				break
			}
			if done {
				out.Ended++
				s.auditToken(c, x, byAdmin)
				t.token(x)
			}
		}
		s.writeAudit(ctx)
		if err != nil || len(rows) < grantBatch {
			break
		}
		f.AfterCreated, f.AfterID = rows[len(rows)-1].Created, rows[len(rows)-1].ID
	}
	s.tell(ctx, c, t, false)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out.People = len(t)
	writeJSON(c.w, http.StatusOK, out)
}

// --- the policy in one answer -----------------------------------------------------

type appEntry struct {
	App  string `json:"app"`
	List string `json:"list"`
	By   string `json:"by"`
}

type policyItem struct {
	Key       string               `json:"key"`
	Kind      settings.Kind        `json:"kind"`
	Choices   []string             `json:"choices,omitempty"`
	Site      tenantSiteView       `json:"site"`
	Tenant    *settings.TenantView `json:"tenant"`
	Effective any                  `json:"effective"`
	Reason    *reasonView          `json:"reason,omitempty"`
	Editable  bool                 `json:"editable"`
	// Entries are those of thirdParty.apps in both layers.
	Entries *[]appEntry `json:"entries,omitempty"`
	// Limit is what stands above an organization's own thirdParty.apps: the site's, or
	// the site's rule for this organization.
	Limit *appsLimit `json:"limit,omitempty"`
}

type appsLimit struct {
	Mode string `json:"mode"`
}

// appEntries are the entries of one layer's thirdParty.apps, the allowed ones first.
func appEntries(doc any, by string) []appEntry {
	m, _ := doc.(map[string]any)
	var out []appEntry
	for _, list := range []string{"allow", "block"} {
		switch l := m[list].(type) {
		case []any:
			for _, x := range l {
				if app, ok := x.(string); ok {
					out = append(out, appEntry{app, list, by})
				}
			}
		case []string:
			for _, app := range l {
				out = append(out, appEntry{app, list, by})
			}
		}
	}
	return out
}

func (s *server) adminThirdPartyPolicy(c *call) {
	reach, ok := s.thirdPartyReach(c, authz.TenantTokensRead)
	if !ok {
		return
	}
	out := []policyItem{}
	for _, key := range []string{settings.ThirdPartyAccess, settings.TokensAccess, settings.ThirdPartyApps, settings.ThirdPartyMaxDays, settings.TokensMaxDays} {
		e, err := s.settings.Get(c.r.Context(), reach.tenant, key)
		if err != nil {
			s.failSetting(c, err)
			return
		}
		it := policyItem{Key: e.Def.Key, Kind: e.Def.Kind, Choices: e.Def.Choices, Site: tenantSiteView{e.Site.Value, e.Site.Lower}, Effective: e.Site.Value}
		if reach.tenant == "" {
			it.Editable = c.can(authz.SiteSettingsManage)
		} else {
			v := tenantSettingOf(e, c.siteWide(authz.TenantSettingsWrite))
			it.Tenant, it.Effective, it.Reason = v.Tenant, v.Effective, v.Reason
			site := c.siteWide(authz.TenantSettingsWrite)
			it.Editable = reach.tenant != store.DefaultTenantID && (site || c.can(authz.TenantSettingsWrite) && e.Above.Mode != settings.Lock && !(e.Tenant != nil && e.Tenant.SiteLocked))
		}
		if key == settings.ThirdPartyApps {
			entries := []appEntry{}
			site := e.Site.Value
			if reach.tenant != "" {
				site = e.Floor
				if m, ok := site.(map[string]any); ok {
					mode, _ := m["mode"].(string)
					it.Limit = &appsLimit{Mode: mode}
				}
			}
			entries = append(entries, appEntries(site, "site")...)
			if e.Tenant != nil && reach.tenant != "" {
				entries = append(entries, appEntries(e.Tenant.Value, "tenant")...)
			}
			it.Entries = &entries
		}
		out = append(out, it)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Settings []policyItem `json:"settings"`
	}{out})
}
