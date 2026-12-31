package api_test

import (
	"reflect"
	"strings"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// The default organisation follows the site: no route writes an organisation's layer for it (its own values, the site's
// rules and locks for it, its plan), from the whole site or from its own scope, and its settings read as the site's
// values with no layer of its own. An organisation's are written as before.
func TestNoRouteWritesTheDefaultOrganisationsSettings(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		home := "/api/admin/tenants/" + store.DefaultTenantID
		inD := []string{scopeHeader, "tenant:" + store.DefaultTenantID}
		f.root.do("POST", "/api/admin/plans", map[string]any{"slug": "team", "name": "Team"}).want(t, 201, "")
		writes := []struct {
			path string
			body map[string]any
		}{
			{home + "/settings/quota.spaces", map[string]any{"value": 3}},
			{home + "/settings/quota.spaces", map[string]any{"siteRule": map[string]any{"value": 3}}},
			{home + "/settings/features.adminView", map[string]any{"siteLock": true, "value": false}},
			{home + "/settings/groups.adminsAppoint", map[string]any{"value": true}},
			{home + "/settings/welcome.space", map[string]any{"value": ""}},
			{home + "/plan", map[string]any{"plan": "team"}},
			{home + "/plan", map[string]any{"plan": nil}},
		}
		for _, w := range writes {
			f.root.do("PUT", w.path, w.body).want(t, 409, "default_follows_site")
			if strings.HasSuffix(w.path, "/plan") {
				// A plan is the site's to give: no organisation's scope holds the key.
				f.root.do("PUT", w.path, w.body, inD...).want(t, 403, "forbidden")
			} else {
				f.root.do("PUT", w.path, w.body, inD...).want(t, 409, "default_follows_site")
			}
		}
		// A person who administers the default organisation, in their own console: the same refusal.
		if _, err := a.auth.CreateUser(t.Context(), auth.CreateParams{Username: "adm-d", Role: "admin", Password: pw, TenantID: store.DefaultTenantID}); err != nil {
			t.Fatal(err)
		}
		admD := a.newClient("")
		admD.do("POST", "/api/login", map[string]any{"identifier": "adm-d", "password": pw}).want(t, 200, "")
		admD.do("GET", home+"/settings", nil).want(t, 200, "")
		admD.do("PUT", home+"/settings/groups.adminsAppoint", map[string]any{"value": true}).want(t, 409, "default_follows_site")
		admD.do("PUT", home+"/settings/welcome.space", map[string]any{"value": ""}).want(t, 409, "default_follows_site")
		// An organisation's are written as before.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.spaces", map[string]any{"value": 3}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": "team"}).want(t, 200, "")

		// The site's own values, read as the default organisation's, with no layer of its own.
		f.root.putSetting("groups.adminsAppoint", true).want(t, 200, "")
		siteVals := map[string]any{}
		for _, it := range f.root.do("GET", "/api/admin/settings", nil).want(t, 200, "").body["settings"].([]any) {
			m := it.(map[string]any)
			siteVals[m["key"].(string)] = m["site"].(map[string]any)["value"]
		}
		// A person of the default organisation is given the site's values.
		for _, it := range admD.do("GET", "/api/settings", nil).want(t, 200, "").body["settings"].([]any) {
			m := it.(map[string]any)
			key := m["key"].(string)
			want, ok := siteVals[key]
			// Answered as general access, not in the words of the setting; nothing opens in the default organisation.
			if key == "sharing.spaceDefault" {
				want = general("none")
			}
			// Nothing is suggested while no platform is set up.
			if key == "storage.remotes.scope" || key == "storage.assets.scope" {
				want = "off"
			}
			if ok && !reflect.DeepEqual(m["effective"], want) {
				t.Errorf("GET /api/settings: %s: %v, the site's %v", key, m["effective"], want)
			}
		}
		for _, hdr := range [][]string{nil, inD} {
			for _, it := range f.root.do("GET", home+"/settings", nil, hdr...).want(t, 200, "").body["settings"].([]any) {
				m := it.(map[string]any)
				key := m["key"].(string)
				if m["tenant"] != nil {
					t.Errorf("%s: a layer of its own: %v", key, m["tenant"])
				}
				if !reflect.DeepEqual(m["effective"], siteVals[key]) {
					t.Errorf("%s: %v in effect, the site's %v", key, m["effective"], siteVals[key])
				}
			}
		}
	})
}
