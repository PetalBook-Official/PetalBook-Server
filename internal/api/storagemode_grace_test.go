package api_test

import (
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"testing"
	"time"

	"petalbook.app/server/internal/forge/forgetest"
	"petalbook.app/server/internal/settings"
)

const day = 24 * time.Hour

func restrictToOwn(t *testing.T, c *client) {
	t.Helper()
	c.do("PUT", "/api/admin/settings/storage.mode", map[string]any{"value": "own", "lower": map[string]any{"mode": "restrict", "options": []string{"own", "tenant"}}}).want(t, 200, "")
}

// writeLocal tries to change a page of the administrator's personal space: 201
// while the space may still be written, 409 remote_required once it is past its
// deadline.
func writeLocal(c *client) result {
	c.a.t.Helper()
	return c.do("POST", c.personalSpaceBase()+"/pages", map[string]any{"meta": map[string]any{"title": "x"}, "body": "x\n"})
}

func sinceOf(t *testing.T, c *client) string {
	t.Helper()
	s, _ := c.do("GET", "/api/admin/storage", nil).want(t, 200, "").body["remotes"].(map[string]any)["since"].(string)
	return s
}

// A level written while the server was down begins when the server starts, and a
// change whose settling failed is made good by the next look, once.
func TestALevelBeginsWhenTheServerSeesIt(t *testing.T) {
	t.Parallel()
	noRecount := func(o *spaces.Options) { o.RecountEvery = -1 }
	eachAccounts(t, storageOpts(&netSwitch{}, noRecount), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		admin.putSetting("storage.remotes.graceDays", 10).want(t, 200, "")
		// What a server of before kept: a level, and a record without a cut-off.
		if err := store.PutLayeredFields(t.Context(), a.st.Q(), store.LayeredRow{Layer: string(settings.Site), Key: settings.StorageRemotesScope,
			Value: `"all"`, Updated: a.clock.Now()}, true, false); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutRecord(t.Context(), a.st.Q(), "storage", `{"since":"2020-01-01T00:00:00Z","require":"any","scope":"all"}`, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(40 * day)
		start := a.clock.Now()
		a.restart(t)
		admin.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "") // the session is 40 days old
		writeLocal(admin).want(t, 201, "")
		first := sinceOf(t, admin)
		if since, err := time.Parse(time.RFC3339, first); err != nil || since.Before(start.Add(-time.Minute)) {
			t.Fatalf("since %v (%v), the server started %v", since, err, start)
		}
		a.clock.Advance(5 * day)
		admin.putSetting("storage.advanced.protectHours", 30).want(t, 200, "") // anything that makes the policy be read again
		if sinceOf(t, admin) != first {
			t.Fatalf("since moved from %q to %q", first, sinceOf(t, admin))
		}
		a.clock.Advance(6 * day)
		writeLocal(admin).want(t, 409, "remote_required")
	})
}

// The personal space is made local whatever the modes say, so a site (the
// default organisation follows it) that leaves out the server does not stop its
// owner taking the remote off.
func TestAPersonalSpaceMayLoseItsRemoteWhereTheOrganisationLeavesOutTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, fgOpts, func(t *testing.T, a *acc) {
		admin, member := fgSetup(t, a, "gitlab", a.gl)
		a.gl.AddRepo("acme", "wiki", true)
		base := member.personalSpaceBase()
		member.do("PUT", base+"/remote", map[string]any{"url": a.gl.URL + "/acme/wiki.git", "credential": map[string]any{"type": "connection", "provider": "gitlab", "via": "user"}}).want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.mode", map[string]any{"value": "own", "lower": map[string]any{"mode": "restrict", "options": []string{"own"}}}).want(t, 200, "")
		member.do("DELETE", base+"/remote", nil).want(t, 204, "")
	})
}

// An organisation that leaves out the server does not let a space go back to it.
func TestARemoteCannotBeRemovedWhereTheOrganisationLeavesOutTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, fgOpts, func(t *testing.T, a *acc) {
		admin, member, org := fgSetupOrg(t, a, "gitlab", a.gl, true)
		mk := func(name string) string {
			return member.do("POST", "/api/spaces", map[string]any{"name": name, "storage": fgSync("gitlab", map[string]any{"owner": "acme", "name": name, "create": true, "assets": false})}).want(t, 201, "").body["id"].(string)
		}
		first, second := mk("one"), mk("two")
		// Allowed everywhere: a remote can go.
		a.gl.AddRepo("acme", "wiki", true)
		member.do("DELETE", "/api/spaces/"+first+"/remote", nil).want(t, 204, "")
		// The organisation's own rule, the site's staying open.
		admin.do("PUT", "/api/admin/tenants/"+org+"/settings/storage.mode", map[string]any{"value": "own", "lower": map[string]any{"mode": "restrict", "options": []string{"own"}}}).want(t, 200, "")
		member.do("DELETE", "/api/spaces/"+second+"/remote", nil).want(t, 409, "remote_required")
		// Someone exempt may.
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE users SET remote_exempt = 1 WHERE username = ?`, "tang"); err != nil {
			t.Fatal(err)
		}
		a.mgr.PolicyChanged()
		member.do("DELETE", "/api/spaces/"+second+"/remote", nil).want(t, 204, "")
	})
}

// A remote given as a plain address on a host that is a provider's is held to
// what is known of that provider.
func TestAPlainAddressOnAProvidersHostIsHeldToThePartialPolicy(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		f.NoPartial = true
		admin, member := fgSetup(t, a, kind, f)
		member.do("POST", "/api/spaces", map[string]any{"name": "one", "storage": fgSync(kind, map[string]any{"owner": "acme", "name": "one", "create": true})}).want(t, 201, "") // the host is found out
		local := member.do("POST", "/api/spaces", map[string]any{"name": "Local"}).want(t, 201, "").body["id"].(string)
		plain := map[string]any{"url": f.URL + "/acme/wiki.git", "credential": map[string]any{"type": "token", "token": "x"}}
		admin.putSetting("storage.partial.unsupported", "refuse").want(t, 200, "")
		member.do("PUT", "/api/spaces/"+local+"/remote", plain).want(t, 409, "partial_unsupported")
		r := member.do("POST", "/api/spaces", map[string]any{"name": "Two", "remote": plain}).want(t, 409, "partial_unsupported")
		if r.body["host"] == nil {
			t.Fatal(r.raw)
		}
	})
}

// A request that cannot be made is refused for what it is before the storage rules are asked.
func TestARequestIsValidatedBeforeTheStorageModeIsResolved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		c.do("POST", "/api/spaces", map[string]any{"name": "", "storage": map[string]any{"mode": "tenant"}}).want(t, 400, "invalid")
	})
}
