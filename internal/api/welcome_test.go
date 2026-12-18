package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The welcome pages (Core's docs/api.md, "Welcome pages"): the setting and who may pick what, the status the console
// reads, and who is given which template, once, at the first sign-in.

const (
	wlcKey  = "welcome.space"
	wlcPath = "/api/admin/welcome"
)

func wlcTenantPath(tenant string) string { return "/api/admin/tenants/" + tenant + "/welcome" }

// putTenantWelcome writes a tenant's own value as its administrator (or the site, for it) would.
func putTenantWelcome(c *client, tenant string, value any) result {
	return c.do("PUT", "/api/admin/tenants/"+tenant+"/settings/"+wlcKey, map[string]any{"value": value})
}

// seedPages puts n pages in a space as the server, through the engine, with a title each.
func seedPages(t *testing.T, a *acc, spaceID string, n int) {
	t.Helper()
	sp, release, err := a.mgr.Acquire(context.Background(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	items := make([]space.ImportPage, n)
	for i := range items {
		items[i] = space.ImportPage{Meta: page.Meta{{Key: "title", Value: "Page " + strings.Repeat("a", i%5) + string(rune('A'+i%26)) + time.Duration(i).String()}}, Body: "b\n"}
	}
	if _, _, err := sp.ImportCommitted(space.Author{Name: "Editor", Email: "e@example.test"}, "", items, "Seed"); err != nil {
		t.Fatal(err)
	}
}

// siteSpace makes a shared space of the site's own scope (the default tenant), as the site administrator.
func siteSpace(t *testing.T, root *client, name string, pages int, a *acc) string {
	t.Helper()
	id := root.do("POST", "/api/spaces", map[string]any{"name": name}, "X-PetalBook-Tenant", store.DefaultTenantID).want(t, 201, "").body["id"].(string)
	seedPages(t, a, id, pages)
	return id
}

func waitGiven(t *testing.T, a *acc, username string) store.Welcome {
	t.Helper()
	id := mustUserID(t, a, username)
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if w, err := store.GetWelcome(context.Background(), a.st.Q(), id); err == nil && !w.Given.IsZero() {
			return w
		}
	}
	t.Fatalf("%s: welcome_given was never set", username)
	return store.Welcome{}
}

func personalPages(t *testing.T, a *acc, username string) []string {
	t.Helper()
	sp, release, err := a.mgr.OpenPersonal(context.Background(), mustUserID(t, a, username))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_ = sp.Flush()
	res, err := sp.List(indexAll())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range res.Items {
		out = append(out, it.Path)
	}
	return out
}

func TestWelcomeASiteAdministratorMayNameASpaceOfTheSitesScopeButNotAPersonalOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := siteSpace(t, f.root, "Site welcome", 2, a)
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		if f.root.siteValue(wlcKey) != site {
			t.Fatal("not stored")
		}
		// Not an organisation's space: the site's value takes a space of the site's scope only.
		f.root.putSetting(wlcKey, f.spaceB).want(t, 400, "welcome_space_unknown")
		// Not a personal space, nor a space that does not exist, nor a malformed id.
		f.root.putSetting(wlcKey, f.root.personalSpace()).want(t, 400, "welcome_space_unknown")
		f.root.putSetting(wlcKey, fakeID).want(t, 400, "welcome_space_unknown")
		f.root.putSetting(wlcKey, "../../x").want(t, 400, "welcome_space_unknown")
		// None again.
		f.root.putSetting(wlcKey, "").want(t, 200, "")
		// A lock is allowed; a restriction has no meaning for a space id.
		f.root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"value": site, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"lower": map[string]any{"mode": "restrict", "options": []string{"x"}}}).want(t, 400, "invalid")
	})
}

func TestWelcomeATenantAdministratorMayNameOnlyASpaceOfTheirOwnOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := siteSpace(t, f.root, "Site welcome", 1, a)
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 200, "")
		// Another organisation's space, the site's, one that is not there and a personal one look alike.
		for _, id := range []string{f.spaceA, site, fakeID, f.admB.personalSpace()} {
			putTenantWelcome(f.admB, f.tenB, id).want(t, 400, "welcome_space_unknown")
		}
		// The site may force any space on the organisation, and then the organisation cannot change it.
		putTenantWelcome(f.root, f.tenB, site).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/"+wlcKey, map[string]any{"value": site, "siteLock": true}).want(t, 200, "")
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 409, "setting_locked")
	})
}

func TestWelcomeATemplateOverTheCapsIsRefusedAndNothingIsStored(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ok := siteSpace(t, f.root, "Fits", spaces.WelcomeMaxPages, a)
		big := siteSpace(t, f.root, "Too big", spaces.WelcomeMaxPages+1, a)
		f.root.putSetting(wlcKey, ok).want(t, 200, "")
		r := f.root.putSetting(wlcKey, big).want(t, 409, "welcome_too_large")
		// The limit is told as each person's: each language folder, or the whole template without any.
		if !strings.Contains(r.raw, "language folder") || !strings.Contains(r.raw, "no language folders") {
			t.Fatal(r.raw)
		}
		if f.root.siteValue(wlcKey) != ok {
			t.Fatalf("the refused value was stored: %v", f.root.siteValue(wlcKey))
		}
		// An organisation's own space is held to the same caps.
		seedPages(t, a, f.spaceB, spaces.WelcomeMaxPages+1)
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 409, "welcome_too_large")
	})
}

func TestWelcomeStatusShowsTheTemplateItsSizeAndWhetherItIsMissing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// Nothing set: no template, the caps are told.
		r := f.root.do("GET", wlcPath, nil).want(t, 200, "")
		caps := r.body["caps"].(map[string]any)
		if r.body["own"] != "" || r.body["template"] != nil || r.body["locked"] != false || caps["pages"] != float64(200) || caps["bytes"] != float64(50<<20) {
			t.Fatal(r.raw)
		}
		site := siteSpace(t, f.root, "Site welcome", 3, a)
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		r = f.root.do("GET", wlcPath, nil).want(t, 200, "")
		tpl := r.body["template"].(map[string]any)
		if r.body["own"] != site || tpl["id"] != site || tpl["name"] != "Site welcome" || tpl["state"] != "ok" || tpl["pages"] != float64(3) || tpl["bytes"] != float64(0) || tpl["tenant"] != nil {
			t.Fatal(r.raw)
		}
		// The organisation follows the site's template until it names its own.
		r = f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		eff := r.body["effective"].(map[string]any)
		if r.body["own"] != "" || eff["space"] != site || eff["source"] != "site" || r.body["template"].(map[string]any)["id"] != site {
			t.Fatal(r.raw)
		}
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 200, "")
		r = f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		eff = r.body["effective"].(map[string]any)
		tpl = r.body["template"].(map[string]any)
		// An organisation's console names no organisation, its own included.
		if r.body["own"] != f.spaceB || eff["space"] != f.spaceB || eff["source"] != "tenant" || tpl["name"] != "Space B" || tpl["tenant"] != nil {
			t.Fatal(r.raw)
		}
		// The site locks its template for everyone: the organisation's value is not in effect, and the status says locked.
		f.root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"value": site, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		r = f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		if r.body["locked"] != true || r.body["effective"].(map[string]any)["space"] != site {
			t.Fatal(r.raw)
		}
		if f.root.do("GET", wlcPath, nil).want(t, 200, "").body["locked"] != true {
			t.Fatal("the site's own status does not say it is locked")
		}
		// Not for a member, not for another organisation's administrator.
		f.memB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 403, "forbidden")
		f.admA.do("GET", wlcTenantPath(f.tenB), nil).want(t, 404, "not_found")
		f.admB.do("GET", wlcPath, nil).want(t, 403, "forbidden")
		// A template that is gone is missing.
		f.root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"lower": map[string]any{"mode": "allow"}}).want(t, 200, "")
		gone := siteSpace(t, f.root, "Soon gone", 1, a)
		f.root.putSetting(wlcKey, gone).want(t, 200, "")
		if r := f.root.do("DELETE", "/api/admin/spaces/"+gone, map[string]any{"reason": "test"}); r.code >= 300 {
			t.Fatal(r.raw)
		}
		r = f.root.do("GET", wlcPath, nil).want(t, 200, "")
		if tpl := r.body["template"].(map[string]any); tpl["state"] != "missing" || tpl["id"] != gone || tpl["pages"] != float64(0) {
			t.Fatal(r.raw)
		}
	})
}

func TestWelcomeIsGivenAtTheFirstSignInOfAnAccountAnAdministratorMade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		site := siteSpace(t, root, "Site welcome", 2, a)
		root.putSetting(wlcKey, site).want(t, 200, "")
		// Made by an administrator: nothing happens until the account signs in.
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "made", Role: "member", Password: pw}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		if w, _ := store.GetWelcome(context.Background(), a.st.Q(), mustUserID(t, a, "made")); !w.Given.IsZero() {
			t.Fatal("given before the first sign-in")
		}
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "made", "password": pw}, "Accept-Language", "zh-CN,zh;q=0.9").want(t, 200, "")
		waitGiven(t, a, "made")
		got := personalPages(t, a, "made")
		if len(got) != 2 || !strings.HasPrefix(got[0], "开始使用/") {
			t.Fatalf("%q", got)
		}
		// Signing in again gives nothing more.
		c2 := a.newClient("")
		c2.do("POST", "/api/login", map[string]any{"identifier": "made", "password": pw}).want(t, 200, "")
		time.Sleep(200 * time.Millisecond)
		if again := personalPages(t, a, "made"); len(again) != 2 {
			t.Fatalf("%q", again)
		}
	})
}

func TestWelcomeWithNoTemplateAnywhereMarksTheAccountAndLeavesItEmpty(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("pat", pw, "member")
		waitGiven(t, a, "pat")
		if got := personalPages(t, a, "pat"); len(got) != 0 {
			t.Fatalf("%q", got)
		}
	})
}

func TestWelcomeWhoGetsWhichTemplate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := siteSpace(t, f.root, "Site welcome", 1, a)
		seedPages(t, a, f.spaceB, 3)
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		join := func(admin *client, username string) {
			t.Helper()
			inv := admin.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
			c := a.newClient("")
			c.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": username, "name": username, "password": pw}).want(t, 201, "")
		}
		// Joined organisation B, which has no template of its own: the site's.
		join(f.admB, "fallback")
		waitGiven(t, a, "fallback")
		if got := personalPages(t, a, "fallback"); len(got) != 1 {
			t.Fatalf("fallback to the site's: %q", got)
		}
		// B names its own: its people get it.
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 200, "")
		join(f.admB, "ownorg")
		waitGiven(t, a, "ownorg")
		if got := personalPages(t, a, "ownorg"); len(got) != 3 {
			t.Fatalf("the organisation's: %q", got)
		}
		// Someone who registered by the site's own way gets the site's.
		a.addUser("plain", pw, "member")
		waitGiven(t, a, "plain")
		if got := personalPages(t, a, "plain"); len(got) != 1 {
			t.Fatalf("the site's: %q", got)
		}
		// The site locks its template: B's people now get the site's.
		f.root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"value": site, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		join(f.admB, "locked")
		waitGiven(t, a, "locked")
		if got := personalPages(t, a, "locked"); len(got) != 1 {
			t.Fatalf("under the site's lock: %q", got)
		}
	})
}

func TestWelcomeJoiningAnotherOrganisationLaterGivesNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		seedPages(t, a, f.spaceB, 2)
		// No template when the person signs up; B has one afterwards, and the person joins B then.
		a.addUser("late", pw, "member")
		waitGiven(t, a, "late")
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 200, "")
		if _, err := store.AddMembership(context.Background(), a.st.Q(), store.NewMembership{Tenant: f.tenB, User: mustUserID(t, a, "late"), Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "late", "password": pw}).want(t, 200, "")
		time.Sleep(300 * time.Millisecond)
		if got := personalPages(t, a, "late"); len(got) != 0 {
			t.Fatalf("joining later gave %q", got)
		}
	})
}

func indexAll() index.Query { return index.Query{Limit: 200} }

func personalSpaceOf(t *testing.T, a *acc, userID string) string {
	t.Helper()
	var id string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT id FROM spaces WHERE personal_of = ?`, userID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Holding the key of the settings (which a custom role may) is not reading a space: a writer names only a space they
// read through their own access to it, and tenant.data.view (the audited view) does not count either.
func TestWelcomeAWriterNamesOnlyASpaceTheyCanRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		secret := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Board minutes"}).want(t, 201, "").body["id"].(string)
		grantRole(t, a, "RWLC", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userB, "tenant.settings.read", "tenant.settings.write")
		// mem-b is no member of the board's space: refused, as a space that is not there is.
		putTenantWelcome(f.memB, f.tenB, secret).want(t, 400, "welcome_space_unknown")
		// The audited view of the organisation's data does not make it readable for this.
		grantRole(t, a, "RVIEW", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userB, "tenant.data.view")
		putTenantWelcome(f.memB, f.tenB, secret).want(t, 400, "welcome_space_unknown")
		if v := f.root.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "").body["own"]; v != "" {
			t.Fatalf("a refused value was stored: %v", v)
		}
		// A space mem-b edits, and one the administrator owns, may be named.
		putTenantWelcome(f.memB, f.tenB, f.spaceB).want(t, 200, "")
		putTenantWelcome(f.admB, f.tenB, secret).want(t, 200, "")
		// The site's own value too: only a space its writer reads.
		other := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Not root's"}, "X-PetalBook-Tenant", store.DefaultTenantID)
		if other.code == 201 {
			f.root.putSetting(wlcKey, other.body["id"].(string)).want(t, 400, "welcome_space_unknown")
		}
	})
}

// The site's value and lock take a space of the site's scope only; a site rule for one organisation takes that or the
// organisation's own, never another organisation's.
func TestWelcomeSiteValuesTakeOnlySpacesOfTheirScope(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		site := siteSpace(t, f.root, "Site welcome", 1, a)
		// root reads space B (a member of it), so only where it belongs is judged.
		rootID := mustUserID(t, a, "root")
		if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: rootID, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, a.st.Q(), f.spaceB, rootID, "viewer", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		a.mgr.MembershipChanged(rootID)
		f.root.putSetting(wlcKey, f.spaceB).want(t, 400, "welcome_space_unknown")
		f.root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"value": f.spaceB, "lower": map[string]any{"mode": "lock"}}).want(t, 400, "welcome_space_unknown")
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		// For organisation A, B's space is another organisation's; for B it is its own.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/"+wlcKey, map[string]any{"value": f.spaceB, "siteLock": true}).want(t, 400, "welcome_space_unknown")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/"+wlcKey, map[string]any{"value": f.spaceB, "siteLock": true}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/"+wlcKey, map[string]any{"value": site, "siteLock": true}).want(t, 200, "")
	})
}

// A stored value that names a space the scope may no longer use (here the site's template, moved into an
// organisation since) gives nothing at the copy, and the consoles say not_allowed; an organisation's never shows the
// other organisation.
func TestWelcomeIsCheckedAgainAtTheCopyAndTheConsolesNeverShowAnotherOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := siteSpace(t, f.root, "Site welcome", 2, a)
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		// The organisation's console shows the site's template as the site's, with no organisation.
		r := f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		if tpl := r.body["template"].(map[string]any); tpl["name"] != "Site welcome" || tpl["tenant"] != nil || r.body["effective"].(map[string]any)["source"] != "site" {
			t.Fatal(r.raw)
		}
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE spaces SET tenant_id = ? WHERE id = ?`, f.tenA, site); err != nil {
			t.Fatal(err)
		}
		a.addUser("after", pw, "member")
		w := waitGiven(t, a, "after")
		if got := personalPages(t, a, "after"); len(got) != 0 {
			t.Fatalf("a template the site may not use was copied: %q (%+v)", got, w)
		}
		r = f.root.do("GET", wlcPath, nil).want(t, 200, "")
		if tpl := r.body["template"].(map[string]any); tpl["state"] != "not_allowed" {
			t.Fatal(r.raw)
		}
		r = f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		tpl := r.body["template"].(map[string]any)
		if tpl["state"] != "not_allowed" || tpl["id"] != "" || tpl["name"] != "" || tpl["tenant"] != nil || strings.Contains(r.raw, "Globex") || strings.Contains(r.raw, f.tenA) {
			t.Fatal(r.raw)
		}
	})
}

// A person who is no longer an active member of the organisation they were made in, by their first sign-in, is given
// the site's template, not the organisation's.
func TestWelcomeAPersonWhoLeftTheOrganisationGetsTheSitesTemplate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := siteSpace(t, f.root, "Site welcome", 1, a)
		seedPages(t, a, f.spaceB, 3)
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		putTenantWelcome(f.admB, f.tenB, f.spaceB).want(t, 200, "")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "leaver", Role: "member", Password: pw, TenantID: f.tenB}); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(context.Background(), a.st.Q(), f.tenB, mustUserID(t, a, "leaver")); err != nil {
			t.Fatal(err)
		}
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "leaver", "password": pw}).want(t, 200, "")
		waitGiven(t, a, "leaver")
		if got := personalPages(t, a, "leaver"); len(got) != 1 {
			t.Fatalf("not the site's template: %q", got)
		}
	})
}

// The organisation's console tells "follow the site's" (nothing of its own) from "none" (an empty value of its own).
func TestWelcomeStatusTellsFollowingFromNone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := siteSpace(t, f.root, "Site welcome", 1, a)
		f.root.putSetting(wlcKey, site).want(t, 200, "")
		r := f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		if r.body["follows"] != true || r.body["own"] != "" || r.body["effective"].(map[string]any)["space"] != site {
			t.Fatal(r.raw)
		}
		putTenantWelcome(f.admB, f.tenB, "").want(t, 200, "")
		r = f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, "")
		if r.body["follows"] != false || r.body["own"] != "" || r.body["effective"].(map[string]any)["source"] != "none" || r.body["template"] != nil {
			t.Fatal(r.raw)
		}
		putTenantWelcome(f.admB, f.tenB, nil).want(t, 200, "")
		if r := f.admB.do("GET", wlcTenantPath(f.tenB), nil).want(t, 200, ""); r.body["follows"] != true {
			t.Fatal(r.raw)
		}
		if r := f.root.do("GET", wlcPath, nil).want(t, 200, ""); r.body["follows"] != false {
			t.Fatal(r.raw)
		}
	})
}

// A copy that does not fit the person's byte limit is not made (and so does not make the personal space read only),
// and the account is marked.
func TestWelcomeIsNotCopiedOverThePersonsQuota(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		root := a.setup("root", pw)
		site := root.do("POST", "/api/spaces", map[string]any{"name": "Big welcome"}, "X-PetalBook-Tenant", store.DefaultTenantID).want(t, 201, "").body["id"].(string)
		sp, release, err := a.mgr.Acquire(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := sp.ImportCommitted(space.Author{Name: "Editor", Email: "e@example.test"}, "", []space.ImportPage{
			{Meta: page.Meta{{Key: "title", Value: "Long"}}, Body: strings.Repeat("words ", 5000) + "\n"},
		}, "Seed"); err != nil {
			t.Fatal(err)
		}
		release()
		root.putSetting(wlcKey, site).want(t, 200, "")
		if _, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "tight", Role: "member", Password: pw}); err != nil {
			t.Fatal(err)
		}
		uid := mustUserID(t, a, "tight")
		personal := personalSpaceOf(t, a, uid)
		root.do("POST", "/api/admin/spaces/"+personal+"/size", nil).want(t, 200, "")
		u, err := store.GetUserUsage(ctx, a.st.Q(), store.DefaultTenantID, uid)
		if err != nil {
			t.Fatal(err)
		}
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": u.Bytes + 2000}).want(t, 200, "")
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "tight", "password": pw}).want(t, 200, "")
		waitGiven(t, a, "tight")
		if got := personalPages(t, a, "tight"); len(got) != 0 {
			t.Fatalf("copied over the quota: %q", got)
		}
		root.do("POST", "/api/admin/spaces/"+personal+"/size", nil).want(t, 200, "")
		if ro := a.mgr.ReadOnlyOf(personal, store.DefaultTenantID); ro != nil {
			t.Fatalf("the personal space was made read only: %+v", ro)
		}
	})
}

// The status never restores an evicted or archived template: it says so.
func TestWelcomeStatusDoesNotRestoreAnEvictedOrArchivedTemplate(t *testing.T) {
	t.Parallel()
	n := &countingRunner{}
	eachAccounts(t, storageOpts(&n.netSwitch, func(o *spaces.Options) {
		o.RemoteRunner = n
		o.EvictEvery = -1
	}), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		mk := func(name string) string {
			remote := filterRemote(t)
			pushVersions(t, remote, 1)
			return admin.do("POST", "/api/spaces", map[string]any{"name": name, "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		}
		cold, gone := mk("Evicted"), mk("Archived")
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		cache := func(id string) any {
			return admin.do("GET", "/api/admin/spaces/"+id, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]
		}
		admin.putSetting(wlcKey, cold).want(t, 200, "")
		admin.do("POST", "/api/admin/spaces/"+cold+"/evict", nil).want(t, 204, "")
		r := admin.do("GET", wlcPath, nil).want(t, 200, "")
		if st := r.body["template"].(map[string]any)["state"]; st != "evicted" || cache(cold) != "evicted" {
			t.Fatalf("%v, cache %v: %s", st, cache(cold), r.raw)
		}
		admin.putSetting(wlcKey, gone).want(t, 200, "")
		admin.do("POST", "/api/admin/spaces/"+gone+"/archive", nil).want(t, 202, "")
		r = admin.do("GET", wlcPath, nil).want(t, 200, "")
		if st := r.body["template"].(map[string]any)["state"]; st != "archived" || cache(gone) != "archived" {
			t.Fatalf("%v, cache %v: %s", st, cache(gone), r.raw)
		}
	})
}

// A per-language template's status lists its language folders and the pages outside them; any other has none.
func TestWelcomeStatusListsTheLanguageFoldersAndWhatIsOutside(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		whole := siteSpace(t, f.root, "Whole", 2, a)
		f.root.putSetting(wlcKey, whole).want(t, 200, "")
		tpl := f.root.do("GET", wlcPath, nil).want(t, 200, "").body["template"].(map[string]any)
		if langs, ok := tpl["languages"].([]any); !ok || len(langs) != 0 || tpl["outside"] != float64(0) {
			t.Fatalf("%v", tpl)
		}
		id := siteSpace(t, f.root, "Per language", 0, a)
		sp, release, err := a.mgr.Acquire(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		var items []space.ImportPage
		for _, c := range []struct {
			folder string
			n      int
		}{{"zh-CN", 2}, {"en-US", 3}, {"", 1}, {"Other", 1}} {
			for i := 0; i < c.n; i++ {
				items = append(items, space.ImportPage{Folder: c.folder, Meta: page.Meta{{Key: "title", Value: fmt.Sprintf("%s %d", c.folder, i)}}, Body: "b\n"})
			}
		}
		_, _, err = sp.ImportCommitted(space.Author{Name: "Editor", Email: "e@example.test"}, "", items, "Seed")
		release()
		if err != nil {
			t.Fatal(err)
		}
		f.root.putSetting(wlcKey, id).want(t, 200, "")
		r := f.root.do("GET", wlcPath, nil).want(t, 200, "")
		tpl = r.body["template"].(map[string]any)
		if got := fmt.Sprint(tpl["languages"]); got != "[map[pages:3 tag:en-US] map[pages:2 tag:zh-CN]]" || tpl["outside"] != float64(2) || tpl["pages"] != float64(7) {
			t.Fatal(r.raw)
		}
	})
}
