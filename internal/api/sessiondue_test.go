package api_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// GET /api/session says that a space of the person's own has a last day ("storageDue" of the user), whichever
// organization they work in (Core's docs/api.md, "GET /api/session").

// storageDue is the field of the session's user, nil when it is absent.
func storageDue(t *testing.T, c *client, extra ...string) any {
	t.Helper()
	r := c.do("GET", "/api/session", nil, extra...).want(t, 200, "")
	u, ok := r.body["user"].(map[string]any)
	if !ok {
		t.Fatalf("no user: %s", r.raw)
	}
	return u["storageDue"]
}

func wantDue(t *testing.T, c *client, required string) {
	t.Helper()
	got, ok := storageDue(t, c).(map[string]any)
	if !ok || got["required"] != required || len(got) != 1 {
		t.Fatalf("storageDue: %v, want required %q", got, required)
	}
}

func wantNotDue(t *testing.T, c *client, extra ...string) {
	t.Helper()
	if got := storageDue(t, c, extra...); got != nil {
		t.Fatalf("storageDue: %v, want none", got)
	}
}

func askAll(t *testing.T, admin *client, require string) {
	t.Helper()
	admin.putSetting("storage.remotes.require", require).want(t, 200, "")
	admin.putSetting("storage.remotes.scope", "all").want(t, 200, "")
}

func TestSessionSaysThatOwnSpacesAreDue(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin, tang := ghSetup(t, a)
		mine := tang.personalSpace()
		uid := mustUserID(t, a, "tang")

		// Without a rule nothing is read for it.
		if _, err := a.mgr.OwnDue(context.Background(), uid); err != nil {
			t.Fatal(err)
		}
		var queries atomic.Int64
		a.st.ObserveQueries(func(string) { queries.Add(1) })
		required, err := a.mgr.OwnDue(context.Background(), uid)
		a.st.ObserveQueries(nil)
		if err != nil || required != "" || queries.Load() != 0 {
			t.Fatalf("without a rule: %q %v, %d queries", required, err, queries.Load())
		}
		wantNotDue(t, tang)

		askAll(t, admin, "any")
		wantDue(t, tang, "any")
		askAll(t, admin, "github")
		wantDue(t, tang, "github")

		// Not for an API token, not in a view of the person.
		_, secret := mkToken(t, tang, "read", nil, mine)
		wantNotDue(t, a.bearer(secret, ""))
		view := admin.do("POST", "/api/admin/users/"+uid+"/view-as", map[string]any{"reason": "Support ticket 12"}).want(t, 200, "").body["id"].(string)
		wantNotDue(t, admin, viewAsHeader, view)

		// A space that is disabled is not listed, and asks nothing.
		admin.do("POST", "/api/admin/spaces/"+mine+"/disable", nil).want(t, 204, "")
		wantNotDue(t, tang)
		admin.do("POST", "/api/admin/spaces/"+mine+"/enable", nil).want(t, 204, "")
		wantDue(t, tang, "github")

		// Everything moved: no last day is left.
		askAll(t, admin, "github")
		tang.do("POST", movesPath, moveBody(both, mine)).want(t, 202, "")
		if r := movesEnded(t, tang); moveOf(t, r, mine)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, tang)
	})
}

// Also while the request acts in an organization that has none of their spaces.
func TestSessionSaysThatOwnSpacesAreDueInAnotherOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin, tang, tenant := ghSetupOrg(t, a, true)
		askAll(t, admin, "any")
		r := tang.do("GET", "/api/session", nil, tenantHeader, tenant).want(t, 200, "")
		u := r.body["user"].(map[string]any)
		due, _ := u["storageDue"].(map[string]any)
		if u["current"] != tenant || due["required"] != "any" {
			t.Fatalf("%s", r.raw)
		}
		mine := tang.personalSpace()
		tang.do("POST", movesPath, moveBody(both, mine), tenantHeader, tenant).want(t, 202, "")
		if r := movesEnded(t, tang); moveOf(t, r, mine)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, tang, tenantHeader, tenant)
	})
}

// A member of an organization moves their personal space from there, notes and attachments, by their own
// authorization: a space of the personal home is not a space of another tenant to them.
func TestOwnMoveOfAPersonalSpaceByAMemberOfAnOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin, tang, tenant := ghSetupOrg(t, a, true)
		mine := tang.personalSpace()
		attach(t, tang, mine, "a.txt")
		admin.putSetting("storage.assets.separate", true).want(t, 200, "")
		admin.putSetting("storage.assets.scope", "all").want(t, 200, "")
		askAll(t, admin, "any")

		tang.do("POST", movesPath, moveBody(both, mine), tenantHeader, tenant).want(t, 202, "")
		r := movesEnded(t, tang)
		if moveOf(t, r, mine)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		for _, path := range []string{"/remote", "/remote/assets"} {
			got := tang.do("GET", "/api/spaces/"+mine+path, nil, tenantHeader, tenant).want(t, 200, "")
			if got.body["state"] != "ok" {
				t.Fatalf("%s: %s", path, got.raw)
			}
		}
		wantNotDue(t, tang, tenantHeader, tenant)
	})
}

func TestConnectingAPersonalSpaceByAMemberOfAnOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang, tenant := ghSetupOrg(t, a, true)
		mine := tang.personalSpace()
		a.fake.AddRepo("tang-gh", "wiki", true)
		body := map[string]any{"url": a.fake.URL + "/tang-gh/wiki.git",
			"credential": map[string]any{"type": "connection", "provider": "github", "via": "user"}}
		r := tang.do("PUT", "/api/spaces/"+mine+"/remote", body, tenantHeader, tenant).want(t, 200, "")
		if r.body["state"] != "ok" {
			t.Fatalf("%s", r.raw)
		}

		// Somebody else of the organization manages nothing there.
		a.fake.AddUser("other-gh")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "other", Role: "member", Password: pw, TenantID: tenant}); err != nil {
			t.Fatal(err)
		}
		other := a.login(t, "other")
		connectGitHub(t, a, other, "other-gh")
		other.do("PUT", "/api/spaces/"+mine+"/remote", body).want(t, 404, "not_found")
		other.do("PUT", "/api/spaces/"+mine+"/remote/assets", body).want(t, 404, "not_found")
		sp, release, err := a.mgr.Acquire(context.Background(), mine)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		_, _, err = a.mgr.StartConnect(context.Background(), &spaces.Handle{Info: spaces.Info{ID: mine, Personal: true, TenantID: store.DefaultTenantID}, Space: sp},
			spaces.ConnectRequest{URL: a.fake.URL + "/tang-gh/wiki.git", CredType: spaces.CredConnection, Provider: "github", Via: "user", UserID: mustUserID(t, a, "other")})
		if !errors.Is(err, spaces.ErrForbidden) {
			t.Fatalf("%v", err)
		}
	})
}

// An organization's space takes nobody's connection from outside it.
func TestAnOutsidersConnectionIsRefusedOnAnOrganizationsSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang, tenant := ghSetupOrg(t, a, true)
		id := tang.do("POST", "/api/spaces", map[string]any{"name": "Team"}, tenantHeader, tenant).want(t, 201, "").body["id"].(string)
		a.fake.AddUser("out-gh")
		out := a.addUser("out", pw, "member")
		connectGitHub(t, a, out, "out-gh")
		a.fake.AddRepo("out-gh", "files", true)
		sp, release, err := a.mgr.Acquire(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		// The manager itself, under the routes' check of the right: the tenancy is what refuses.
		_, err = a.mgr.ConnectAssets(context.Background(), &spaces.Handle{Info: spaces.Info{ID: id, TenantID: tenant}, Space: sp},
			spaces.ConnectRequest{URL: a.fake.URL + "/out-gh/files.git", CredType: spaces.CredConnection, Provider: "github", Via: "user", UserID: mustUserID(t, a, "out")})
		var ce *connections.Error
		if !errors.As(err, &ce) || ce.Code != connections.CodeForbidden {
			t.Fatalf("%v", err)
		}
	})
}

func TestSessionSaysThatAttachmentsAreDue(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin, tang := ghSetup(t, a)
		mine := tang.personalSpace()
		// Only the attachments are asked, by a rule of their own.
		admin.putSetting("storage.assets.separate", true).want(t, 200, "")
		admin.putSetting("storage.assets.scope", "all").want(t, 200, "")
		wantNotDue(t, tang)
		attach(t, tang, mine, "a.txt")
		admin.do("POST", "/api/admin/spaces/"+mine+"/size", nil).want(t, 200, "")
		r := tang.do("GET", "/api/account/storage/spaces?due=1", nil).want(t, 200, "")
		s := r.body["summary"].(map[string]any)
		if s["due"] != float64(1) || s["deadline"] != nil || s["assetsDeadline"] == nil {
			t.Fatalf("attachments alone are due: %s", r.raw)
		}
		wantDue(t, tang, "any")
	})
}

// The field is there exactly when the list has a space with a day: none for notes that are in a repository of
// one's own on another platform than the one required, with their attachments.
func TestSessionDueIsWhatTheListKeeps(t *testing.T) {
	t.Parallel()
	o := ghOpts
	o.forges = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		admin, tang := ghSetup(t, a)
		mine := tang.personalSpace()
		tang.do("POST", movesPath, moveBody(both, mine)).want(t, 202, "")
		movesEnded(t, tang)
		admin.do("POST", "/api/admin/providers", fgBody("gitea", a.gt, nil)).want(t, 201, "")
		askAll(t, admin, "gitea")
		r := tang.do("GET", "/api/account/storage/spaces?due=1", nil).want(t, 200, "")
		if due := r.body["summary"].(map[string]any)["due"]; due != float64(0) {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, tang)
	})
}

// A held, a restricted and an unfinished sign-in's session are told nothing of it.
func TestSessionDueOnlyForAWholeSession(t *testing.T) {
	t.Parallel()
	o := oa()
	o.github = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		admin, tang := ghSetup(t, a)
		uid := mustUserID(t, a, "tang")
		askAll(t, admin, "any")
		wantDue(t, tang, "any")

		unfinished := a.beginApp(t, phoneApp())
		unfinished.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": pw}).want(t, 200, "")
		if r := unfinished.do("GET", "/api/session", nil).want(t, 200, ""); r.body["client"] != "signin" {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, unfinished)

		admin.do("PATCH", "/api/users/"+uid, map[string]any{"disabled": true}).want(t, 200, "")
		restricted := a.newClient("")
		r := restricted.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": pw}).want(t, 200, "")
		if r.body["restricted"] != true || r.body["user"].(map[string]any)["storageDue"] != nil {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, restricted)
		admin.do("PATCH", "/api/users/"+uid, map[string]any{"disabled": false}).want(t, 200, "")

		admin.do("POST", "/api/users/"+uid+"/password", map[string]any{"password": "a temporary pass"}).want(t, 204, "")
		held := a.newClient("")
		if r := held.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "a temporary pass"}).want(t, 200, ""); r.body["hold"] != "password" {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, held)
	})
}

// A session for one organization is told nothing of the person's own spaces.
func TestSessionDueNotInAScopedSession(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	o := providersOpts()
	o.github = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		f.root.do("PUT", "/api/admin/providers/github", map[string]any{"appId": "424242", "privateKey": a.fake.KeyPEM(),
			"clientId": a.fake.ClientID, "clientSecret": a.fake.ClientSecret, "webhookSecret": a.fake.WebhookSecret}).want(t, 200, "")
		f.personal(t, "vera", "vera@acme.example", true, false)
		askAll(t, f.root, "any")
		wantDue(t, f.signInAs(t, "vera"), "any")

		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" {
			t.Fatalf("%q", loc)
		}
		if r := c.do("GET", "/api/session", nil).want(t, 200, ""); r.body["user"].(map[string]any)["scoped"] != f.tenB {
			t.Fatalf("%s", r.raw)
		}
		wantNotDue(t, c)
	})
}
