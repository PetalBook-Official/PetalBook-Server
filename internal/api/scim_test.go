package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// SCIM 2.0 provisioning (5.10; Core's docs/api.md, "Identity additions", "SCIM
// 2.0"). The requests are those of Entra ID's and Okta's clients, as their
// documentation and recorded sessions show them: Entra writes "Replace" and
// "False" and looks every user up by a filter before it makes one; Okta
// replaces whole users with PUT and removes group members with a path filter.
// Organisation B (acme, domain acme.example) and A (globex, globex.example)
// each have a token; the fixture's accounts are those of newTenFx.

const scimMT = "application/scim+json"

type scimFx struct {
	*tenFx
	// tokB and tokA are the secrets of B's and A's tokens, tokBID the id of B's.
	tokB, tokA, tokBID string
}

// verifyDomain claims a domain for the tenant as its administrator and verifies it by its TXT record.
func verifyDomain(t *testing.T, a *acc, c *client, tenant, domain string) {
	t.Helper()
	key, code := claim(t, c, tenant, domain)
	a.dns.SetTXT("_petalbook."+key, "petalbook-verify="+code)
	if r := checkNow(c, tenant, key).want(t, 200, ""); r.body["state"] != "verified" {
		t.Fatal(r.raw)
	}
}

func newSCIMFx(t *testing.T, a *acc) *scimFx {
	t.Helper()
	f := &scimFx{tenFx: newTenFx(t, a)}
	verifyDomain(t, a, f.admB, f.tenB, "acme.example")
	verifyDomain(t, a, f.admA, f.tenA, "globex.example")
	for _, o := range []struct {
		adm      *client
		tenant   string
		secret   *string
		tokenIDs *string
	}{{f.admB, f.tenB, &f.tokB, &f.tokBID}, {f.admA, f.tenA, &f.tokA, new(string)}} {
		o.adm.do("PUT", "/api/admin/tenants/"+o.tenant+"/settings/features.scim", map[string]any{"value": true}).want(t, 200, "")
		r := o.adm.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": "Entra ID"}).want(t, 201, "")
		*o.secret, *o.tokenIDs = r.body["token"].(string), r.body["id"].(string)
	}
	return f
}

// scim sends a request to the SCIM endpoints as a client of the identity provider would: no cookie, the bearer
// token, SCIM's media type.
func (a *acc) scim(method, path string, body any, token string) result {
	a.t.Helper()
	c := a.newClient("")
	return c.do(method, "/scim/v2"+path, body, "Authorization", "Bearer "+token, "Content-Type", scimMT)
}

func (f *scimFx) b(method, path string, body any) result {
	f.a.t.Helper()
	return f.a.scim(method, path, body, f.tokB)
}
func (f *scimFx) A(method, path string, body any) result {
	f.a.t.Helper()
	return f.a.scim(method, path, body, f.tokA)
}

// resources are the Resources of a list answer.
func resources(t *testing.T, r result) []map[string]any {
	t.Helper()
	l, _ := r.body["Resources"].([]any)
	out := make([]map[string]any, len(l))
	for i, x := range l {
		out[i] = x.(map[string]any)
	}
	return out
}

func userNameFilter(v string) string {
	return "/Users?filter=" + strings.ReplaceAll(fmt.Sprintf(`userName eq "%s"`, v), " ", "%20")
}

// entraUser is the body Entra ID's client sends to make a user.
func entraUser(userName, display, external string) string {
	return fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":%q,"userName":%q,"active":true,"displayName":%q,
		"meta":{"resourceType":"User"},"name":{"formatted":%q,"familyName":"Lee","givenName":"Alice"},
		"emails":[{"primary":true,"type":"work","value":%q}]}`, external, userName, display, display, userName)
}

// oktaUser is the body Okta's client sends to make a user: with a password it was told to sync.
func oktaUser(userName, first, last, external string) string {
	return fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":%q,"name":{"givenName":%q,"familyName":%q},
		"emails":[{"primary":true,"value":%q,"type":"work"}],"displayName":"%s %s","locale":"en-US","externalId":%q,"groups":[],"password":"Okta!pushed-1","active":true}`,
		userName, first, last, userName, first, last, external)
}

func entraPatch(op, path, value string) string {
	return fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":%q,"path":%q,"value":%s}]}`, op, path, value)
}

func TestAnAdministratorMakesListsAndRevokesSCIMTokens(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		// The secret is shown once, as the token's own text; the list has the prefix and the use, never the secret.
		r := f.admB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": "  Okta  "}).want(t, 201, "")
		secret := r.body["token"].(string)
		if !strings.HasPrefix(secret, "pbs_") || len(secret) != 47 || r.body["name"] != "Okta" || r.body["prefix"] != secret[:12] || r.body["createdBy"] != "adm-b" {
			t.Fatalf("the made token: %s", r.raw)
		}
		okta := r.body["id"].(string)
		l := f.admB.do("GET", "/api/admin/tenant/scim", nil).want(t, 200, "")
		if strings.Contains(l.raw, secret) || strings.Contains(l.raw, tokens.HashSecret(secret)) {
			t.Fatalf("the list shows a secret: %s", l.raw)
		}
		if l.body["enabled"] != true || l.body["endpoint"] != a.public+"/scim/v2/" || l.body["max"] != float64(5) || l.body["lastSync"] != nil || len(l.body["tokens"].([]any)) != 2 {
			t.Fatalf("the console's answer: %s", l.raw)
		}
		// A person who is no administrator makes none, and another organisation's administrator neither lists nor revokes this one's.
		f.memB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": "x"}).want(t, 403, "forbidden")
		f.memB.do("GET", "/api/admin/tenant/scim", nil).want(t, 403, "forbidden")
		f.admA.do("DELETE", "/api/admin/tenant/scim/tokens/"+okta, nil).want(t, 404, "not_found")
		if n := len(f.admA.do("GET", "/api/admin/tenant/scim", nil).want(t, 200, "").body["tokens"].([]any)); n != 1 {
			t.Fatalf("A sees %d tokens", n)
		}
		f.admB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": ""}).want(t, 400, "invalid")
		f.admB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": strings.Repeat("n", 81)}).want(t, 400, "invalid")
		// At most five.
		for i := 0; i < 3; i++ {
			f.admB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": fmt.Sprint("t", i)}).want(t, 201, "")
		}
		f.admB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": "sixth"}).want(t, 409, "scim_token_limit")
		// A revoked token stops at once; the others go on.
		f.a.scim("GET", "/Users", nil, secret).want(t, 200, "")
		f.admB.do("DELETE", "/api/admin/tenant/scim/tokens/"+okta, nil).want(t, 204, "")
		f.a.scim("GET", "/Users", nil, secret).want(t, 401, "")
		f.b("GET", "/Users", nil).want(t, 200, "")
		f.admB.do("DELETE", "/api/admin/tenant/scim/tokens/"+okta, nil).want(t, 404, "not_found")
		// Audited, without the secret.
		made, gone := auditKinds(t, f.admB, "scim_token_created"), auditKinds(t, f.admB, "scim_token_revoked")
		if len(made) != 5 || len(gone) != 1 {
			t.Fatalf("audit: %d made, %d revoked", len(made), len(gone))
		}
		if raw := fmt.Sprint(made, gone); strings.Contains(raw, secret) {
			t.Fatalf("the audit holds a secret: %s", raw)
		}
		// Making one needs a fresh session.
		a.clock.Advance(2 * time.Hour)
		f.admB.do("POST", "/api/admin/tenant/scim/tokens", map[string]any{"name": "late"}).want(t, 403, "reverify_required")
	})
}

func TestSCIMAsksForAValidTokenAndTheFeature(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		for name, r := range map[string]result{
			"no token":        a.scim("GET", "/Users", nil, ""),
			"not a token":     a.scim("GET", "/Users", nil, "pbs_"+strings.Repeat("a", 43)),
			"malformed":       a.scim("GET", "/Users", nil, "secret"),
			"an API token":    a.scim("GET", "/Users", nil, "pbk_"+strings.Repeat("a", 43)),
			"the other shape": a.scim("GET", "/Users", nil, strings.Replace(f.tokB, "pbs_", "pbk_", 1)),
		} {
			if r.code != 401 || r.body["status"] != "401" || r.body["schemas"].([]any)[0] != "urn:ietf:params:scim:api:messages:2.0:Error" || r.resp.Header.Get("WWW-Authenticate") == "" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
			if ct := r.resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, scimMT) {
				t.Errorf("%s: type %s", name, ct)
			}
		}
		// A person's session is no token, and a token is no session: SCIM tokens do not open the API.
		c := a.newClient("")
		c.do("GET", "/scim/v2/Users", nil).want(t, 401, "")
		if r := f.admB.do("GET", "/scim/v2/Users", nil); r.code != 401 {
			t.Fatalf("a session reaches SCIM: %d %s", r.code, r.raw)
		}
		for _, path := range []string{"/api/account", "/api/spaces"} {
			if r := a.newClient("").do("GET", path, nil, "Authorization", "Bearer "+f.tokB); r.code != 401 && r.code != 403 {
				t.Fatalf("%s with a SCIM token: %d %s", path, r.code, r.raw)
			}
		}
		// The feature: off for the organisation, the token answers 403 feature_off in SCIM's shape; the other organisation is not touched.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.scim", map[string]any{"value": false}).want(t, 200, "")
		r := f.b("GET", "/Users", nil).want(t, 403, "feature_off")
		if r.body["status"] != "403" || r.body["schemas"] == nil {
			t.Fatalf("not SCIM's shape: %s", r.raw)
		}
		f.A("GET", "/Users", nil).want(t, 200, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.scim", map[string]any{"value": true}).want(t, 200, "")
		f.b("GET", "/Users", nil).want(t, 200, "")
		// Off by the site, for everyone.
		f.root.putSetting("features.scim", false).want(t, 200, "")
		f.root.do("PUT", "/api/admin/settings/features.scim", map[string]any{"lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		f.b("GET", "/Users", nil).want(t, 403, "feature_off")
		f.A("GET", "/Users", nil).want(t, 403, "feature_off")
		// Unknown paths answer in SCIM's shape, and only to a token.
		f.A("GET", "/Nothing", nil).want(t, 403, "feature_off")
		a.scim("GET", "/Nothing", nil, "").want(t, 401, "")
	})
}

func TestSCIMTellsWhatItSupports(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		cfg := f.b("GET", "/ServiceProviderConfig", nil).want(t, 200, "")
		if cfg.body["patch"].(map[string]any)["supported"] != true || cfg.body["bulk"].(map[string]any)["supported"] != false ||
			cfg.body["filter"].(map[string]any)["maxResults"] != float64(200) || cfg.body["etag"].(map[string]any)["supported"] != false ||
			cfg.body["changePassword"].(map[string]any)["supported"] != false || len(cfg.body["authenticationSchemes"].([]any)) != 1 {
			t.Fatalf("the configuration: %s", cfg.raw)
		}
		rt := f.b("GET", "/ResourceTypes", nil).want(t, 200, "")
		if got := resources(t, rt); len(got) != 2 || got[0]["id"] != "User" || got[0]["endpoint"] != "/Users" || got[1]["endpoint"] != "/Groups" {
			t.Fatalf("the resource types: %s", rt.raw)
		}
		f.b("GET", "/ResourceTypes/User", nil).want(t, 200, "")
		f.b("GET", "/ResourceTypes/Nothing", nil).want(t, 404, "")
		sc := f.b("GET", "/Schemas", nil).want(t, 200, "")
		if got := resources(t, sc); len(got) != 2 || got[0]["id"] != "urn:ietf:params:scim:schemas:core:2.0:User" {
			t.Fatalf("the schemas: %s", sc.raw)
		}
		f.b("GET", "/Schemas/urn:ietf:params:scim:schemas:core:2.0:Group", nil).want(t, 200, "")
	})
}

// userID reads the id of the one user a filter finds, "" when it finds none.
func (f *scimFx) find(t *testing.T, userName string) string {
	t.Helper()
	l := resources(t, f.b("GET", userNameFilter(userName), nil).want(t, 200, ""))
	if len(l) == 0 {
		return ""
	}
	return l[0]["id"].(string)
}

func TestEntraIDMakesAPersonAndSuspendsThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		// Entra looks the person up first.
		l := f.b("GET", userNameFilter("alice@acme.example"), nil).want(t, 200, "")
		if l.body["totalResults"] != float64(0) || l.body["startIndex"] != float64(1) || len(resources(t, l)) != 0 {
			t.Fatalf("the empty list: %s", l.raw)
		}
		r := f.b("POST", "/Users", entraUser("Alice@Acme.example", "Alice Lee", "ext-1")).want(t, 201, "")
		id := r.body["id"].(string)
		if r.body["userName"] != "Alice@Acme.example" || r.body["active"] != true || r.body["externalId"] != "ext-1" || r.body["displayName"] != "Alice Lee" ||
			r.resp.Header.Get("Location") != a.public+"/scim/v2/Users/"+id || r.body["meta"].(map[string]any)["resourceType"] != "User" {
			t.Fatalf("the made user: %s", r.raw)
		}
		// A person of the organisation: an account with the address verified and no password, a member, a personal space.
		u := userByID(t, a, id)
		if u.Email != "Alice@Acme.example" || !u.EmailVerified || u.Name != "Alice Lee" || u.Username != "alice-lee" {
			t.Fatalf("the account: %+v", u)
		}
		if a.hasPassword(t, id) {
			t.Fatal("a password was made")
		}
		m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, id)
		if err != nil || m.Role != "member" || m.Via != "scim" || m.State != "active" || m.RoleSource != "" {
			t.Fatalf("the membership: %+v %v", m, err)
		}
		// Found by either key, as Entra does before it updates.
		if got := f.find(t, "alice@acme.example"); got != id {
			t.Fatalf("by userName: %s", got)
		}
		by := f.b("GET", "/Users?filter=externalId%20eq%20%22ext-1%22", nil).want(t, 200, "")
		if got := resources(t, by); len(got) != 1 || got[0]["id"] != id {
			t.Fatalf("by externalId: %s", by.raw)
		}
		f.b("GET", "/Users/"+id, nil).want(t, 200, "")
		// A second POST of the same person is a conflict, as is the same externalId.
		if r := f.b("POST", "/Users", entraUser("alice@acme.example", "Alice", "ext-9")); r.code != 409 || r.body["scimType"] != "uniqueness" {
			t.Fatalf("the same userName: %s", r.raw)
		}
		if r := f.b("POST", "/Users", entraUser("al2@acme.example", "Al", "ext-1")); r.code != 409 || r.body["scimType"] != "uniqueness" {
			t.Fatalf("the same externalId: %s", r.raw)
		}
		// Entra changes the name with a "Replace" of displayName, and the account follows while it is the name SCIM wrote.
		r = f.b("PATCH", "/Users/"+id, entraPatch("Replace", "displayName", `"Alice L. Lee"`)).want(t, 200, "")
		if r.body["displayName"] != "Alice L. Lee" || userByID(t, a, id).Name != "Alice L. Lee" {
			t.Fatalf("the new name: %s", r.raw)
		}
		// She signs in through the organisation (here: a password is set by an administrator of the site), and works in a space of it.
		a.setPassword(t, "alice-lee", pw)
		alice := a.newClient("")
		alice.do("POST", "/api/login", map[string]any{"identifier": "alice-lee", "password": pw}).want(t, 200, "")
		alice.headers[tenantHeader] = f.tenB
		alice.do("GET", "/api/spaces", nil).want(t, 200, "")
		space := alice.do("POST", "/api/spaces", map[string]any{"name": "Alice notes"}).want(t, 201, "").body["id"].(string)
		mkToken(t, alice, "read", nil, space)
		// Entra suspends: Replace active "False" (a string).
		r = f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"False"`)).want(t, 200, "")
		if r.body["active"] != false {
			t.Fatalf("not suspended: %s", r.raw)
		}
		m, _ = store.GetMembership(context.Background(), a.st.Q(), f.tenB, id)
		if m.State != "suspended" {
			t.Fatalf("the membership: %+v", m)
		}
		// At once: the person reaches nothing of the organisation, whose token and sessions end; their account and personal space stay.
		alice.do("GET", "/api/spaces", nil).want(t, 404, "not_found")
		alice.do("GET", "/api/account", nil, tenantHeader, "").want(t, 200, "")
		if n := a.liveTokens(t, id, f.tenB); n != 0 {
			t.Fatalf("%d tokens of the organisation are alive", n)
		}
		alice.headers[tenantHeader] = ""
		alice.do("GET", "/api/spaces", nil, tenantHeader, "0000000000").want(t, 200, "")
		// Entra brings them back.
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"True"`)).want(t, 200, "")
		alice.do("GET", "/api/spaces", nil, tenantHeader, f.tenB).want(t, 200, "")
		// The rows: made and suspended, by the token, with no address.
		for _, kind := range []string{"scim_user_created", "scim_user_suspended"} {
			rows := auditKinds(t, f.admB, kind)
			if len(rows) != 1 {
				t.Fatalf("%s: %v", kind, rows)
			}
			detail := rows[0].(map[string]any)["detail"].(map[string]any)
			if detail["via"] != "scim" || detail["token"] != "Entra ID" || strings.Contains(fmt.Sprint(rows), "@") {
				t.Fatalf("%s: %v", kind, rows)
			}
		}
		// Entra removes the person when it deletes them: the membership ends, the account stays.
		f.b("DELETE", "/Users/"+id, nil).want(t, 204, "")
		f.b("GET", "/Users/"+id, nil).want(t, 404, "")
		if _, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, id); err == nil {
			t.Fatal("still a member")
		}
		if userByID(t, a, id).Username != "alice-lee" {
			t.Fatal("the account is gone")
		}
		if len(auditKinds(t, f.admB, "scim_user_removed")) != 1 {
			t.Fatal("no scim_user_removed row")
		}
	})
}

func TestOktaMakesPeopleAndReplacesThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		r := f.b("POST", "/Users", oktaUser("grace@acme.example", "Grace", "Hopper", "00u1abc")).want(t, 201, "")
		id := r.body["id"].(string)
		// A password Okta pushes is never taken: SCIM never touches an account's credentials.
		if a.hasPassword(t, id) {
			t.Fatal("a pushed password was stored")
		}
		if r.body["displayName"] != "Grace Hopper" {
			t.Fatalf("the name: %s", r.raw)
		}
		// Okta checks with a count of one and then replaces with PUT (and sends the id).
		l := f.b("GET", "/Users?count=1&filter=userName%20eq%20%22grace%40acme.example%22", nil).want(t, 200, "")
		if len(resources(t, l)) != 1 {
			t.Fatalf("%s", l.raw)
		}
		put := fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":%q,"userName":"grace@acme.example","name":{"givenName":"Grace","familyName":"Murray Hopper"},
			"displayName":"Grace Murray Hopper","emails":[{"primary":true,"value":"grace@acme.example","type":"work"}],"externalId":"00u1abc","active":true}`, id)
		r = f.b("PUT", "/Users/"+id, put).want(t, 200, "")
		if r.body["displayName"] != "Grace Murray Hopper" || r.body["externalId"] != "00u1abc" || r.body["active"] != true {
			t.Fatalf("after PUT: %s", r.raw)
		}
		// Okta deactivates with PATCH and a value object and no path, in lower case.
		r = f.b("PATCH", "/Users/"+id, `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","value":{"active":false}}]}`).want(t, 200, "")
		if r.body["active"] != false {
			t.Fatalf("not deactivated: %s", r.raw)
		}
		// A PUT that leaves out active does not bring a person back (and does not suspend one).
		noActive := strings.Replace(put, `,"active":true`, "", 1)
		noExternal := strings.Replace(noActive, `"externalId":"00u1abc",`, "", 1)
		noExternal = strings.Replace(noExternal, `,"externalId":"00u1abc"`, "", 1)
		if r = f.b("PUT", "/Users/"+id, noActive).want(t, 200, ""); r.body["active"] != false {
			t.Fatalf("a PUT without active changed it: %s", r.raw)
		}
		f.b("PUT", "/Users/"+id, put).want(t, 200, "")
		// A PUT without externalId clears it, as a replacement does.
		if r = f.b("PUT", "/Users/"+id, noExternal).want(t, 200, ""); r.body["externalId"] != nil || strings.Contains(noExternal, "00u1abc") {
			t.Fatalf("externalId stayed: %s", r.raw)
		}
	})
}

func TestAnExistingAccountIsAMembershipNotANewPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		// Ada has an account of her own: the address verified, a password, her own name.
		ada, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "ada", Name: "Countess Lovelace", Email: "ada@acme.example", EmailVerified: true, Role: "member", Password: pw})
		if err != nil {
			t.Fatal(err)
		}
		before := a.countAccounts(t)
		r := f.b("POST", "/Users", entraUser("ada@acme.example", "Ada Lovelace", "ext-ada")).want(t, 201, "")
		if r.body["id"] != ada.ID {
			t.Fatalf("a new account was made: %s", r.raw)
		}
		if a.countAccounts(t) != before {
			t.Fatal("an account was made")
		}
		// The account is as it was: her name, her password, her other places.
		u := userByID(t, a, ada.ID)
		if u.Name != "Countess Lovelace" {
			t.Fatalf("the name changed: %s", u.Name)
		}
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "ada", "password": pw}).want(t, 200, "")
		// SCIM does not rename an account whose name did not come from the organisation, nor one whose person changed it.
		r = f.b("PATCH", "/Users/"+ada.ID, entraPatch("Replace", "displayName", `"A. Lovelace"`)).want(t, 200, "")
		if r.body["displayName"] != "Countess Lovelace" || userByID(t, a, ada.ID).Name != "Countess Lovelace" {
			t.Fatalf("renamed: %s", r.raw)
		}
		m, err := store.GetMembership(ctx, a.st.Q(), f.tenB, ada.ID)
		if err != nil || m.Via != "scim" || m.Role != "member" {
			t.Fatalf("the membership: %+v %v", m, err)
		}
		// The name SCIM wrote follows SCIM; once the person changes it, it does not.
		f.b("POST", "/Users", entraUser("lin@acme.example", "Lin One", "ext-lin")).want(t, 201, "")
		lin := f.find(t, "lin@acme.example")
		a.setPassword(t, "lin-one", pw)
		lc := a.newClient("")
		lc.do("POST", "/api/login", map[string]any{"identifier": "lin-one", "password": pw}).want(t, 200, "")
		lc.do("PATCH", "/api/account", map[string]any{"name": "Lin Own"}).want(t, 200, "")
		f.b("PATCH", "/Users/"+lin, entraPatch("Replace", "displayName", `"Lin Two"`)).want(t, 200, "")
		if got := userByID(t, a, lin).Name; got != "Lin Own" {
			t.Fatalf("the person's own name was overwritten: %s", got)
		}
	})
}

func TestSCIMOnlyProvisionsAddressesOnTheOrganisationsVerifiedDomains(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		for _, bad := range []string{"mallory@globex.example", "mallory@example.com", "mallory@sub.acme.example", "mallory", "", " "} {
			r := f.b("POST", "/Users", entraUser(bad, "M", "x"))
			if r.code != 400 || r.body["scimType"] != "invalidValue" {
				t.Errorf("%q: %d %s", bad, r.code, r.raw)
			}
		}
		f.b("POST", "/Users", `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"active":true}`).want(t, 400, "")
		if n := a.countAccounts(t); n != f.accountsAtStart(t) {
			t.Fatalf("accounts were made: %d", n)
		}
	})
}

func (f *scimFx) accountsAtStart(t *testing.T) int { return f.a.countAccounts(t) }

func TestATokenReachesItsOwnOrganisationOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		idB := f.b("POST", "/Users", entraUser("bea@acme.example", "Bea", "e1")).want(t, 201, "").body["id"].(string)
		idA := f.A("POST", "/Users", entraUser("gus@globex.example", "Gus", "e2")).want(t, 201, "").body["id"].(string)
		// Each sees its own.
		if l := resources(t, f.b("GET", "/Users", nil).want(t, 200, "")); len(l) != 1 || l[0]["id"] != idB {
			t.Fatalf("B lists %v", l)
		}
		// Not the other's by id, by filter, by PATCH, PUT or DELETE; the same answer as for a person who is not there.
		f.b("GET", "/Users/"+idA, nil).want(t, 404, "")
		f.b("PATCH", "/Users/"+idA, entraPatch("Replace", "active", `false`)).want(t, 404, "")
		f.b("PUT", "/Users/"+idA, entraUser("gus@globex.example", "Gus", "e2")).want(t, 404, "")
		f.b("DELETE", "/Users/"+idA, nil).want(t, 404, "")
		if f.find(t, "gus@globex.example") != "" {
			t.Fatal("B found A's person by address")
		}
		if m, err := store.GetMembership(ctx, a.st.Q(), f.tenA, idA); err != nil || m.State != "active" {
			t.Fatalf("A's membership was touched: %+v %v", m, err)
		}
		// The account of the person who is in both organisations is B's to see as a membership of B only: removing them ends B's place alone.
		if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: idA, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		f.b("PATCH", "/Users/"+idA, entraPatch("Replace", "active", `"False"`)).want(t, 200, "")
		if m, _ := store.GetMembership(ctx, a.st.Q(), f.tenA, idA); m.State != "active" {
			t.Fatalf("A's membership of the same person was suspended: %+v", m)
		}
		if m, _ := store.GetMembership(ctx, a.st.Q(), f.tenB, idA); m.State != "suspended" {
			t.Fatalf("B's membership of them was not: %+v", m)
		}
		f.b("DELETE", "/Users/"+idA, nil).want(t, 204, "")
		if _, err := store.GetMembership(ctx, a.st.Q(), f.tenA, idA); err != nil {
			t.Fatalf("A's membership went: %v", err)
		}
		// Groups the same: B's group is not A's to read or change.
		g := f.b("POST", "/Groups", `{"displayName":"Staff","members":[]}`).want(t, 201, "").body["id"].(string)
		f.A("GET", "/Groups/"+g, nil).want(t, 404, "")
		f.A("PATCH", "/Groups/"+g, `{"Operations":[{"op":"add","path":"members","value":[{"value":"`+idA+`"}]}]}`).want(t, 404, "")
		f.A("DELETE", "/Groups/"+g, nil).want(t, 404, "")
		if l := resources(t, f.A("GET", "/Groups", nil).want(t, 200, "")); len(l) != 0 {
			t.Fatalf("A lists B's group: %v", l)
		}
		// B's group takes only B's people.
		r := f.b("PATCH", "/Groups/"+g, `{"Operations":[{"op":"add","path":"members","value":[{"value":"`+f.userA+`"}]}]}`)
		if r.code != 400 || r.body["scimType"] != "invalidValue" {
			t.Fatalf("A's person in B's group: %d %s", r.code, r.raw)
		}
	})
}

func TestSCIMNeverReachesAdministratorsOfTheServerOrPeopleWithoutAnAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		boss, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "boss", Role: "admin", SiteAdmin: true, Email: "boss@acme.example", EmailVerified: true, Password: pw})
		if err != nil {
			t.Fatal(err)
		}
		// Even a member of the organisation: the server's administrator is not SCIM's.
		if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: boss.ID, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		if f.find(t, "boss@acme.example") != "" {
			t.Fatal("found a site administrator")
		}
		r := f.b("POST", "/Users", entraUser("boss@acme.example", "Boss", "e")).want(t, 403, "forbidden")
		if r.body["status"] != "403" {
			t.Fatalf("%s", r.raw)
		}
		f.b("GET", "/Users/"+boss.ID, nil).want(t, 404, "")
		f.b("PATCH", "/Users/"+boss.ID, entraPatch("Replace", "active", `"False"`)).want(t, 404, "")
		f.b("DELETE", "/Users/"+boss.ID, nil).want(t, 404, "")
		if m, _ := store.GetMembership(ctx, a.st.Q(), f.tenB, boss.ID); m.State != "active" {
			t.Fatal("the site administrator's membership was suspended")
		}
		for _, u := range resources(t, f.b("GET", "/Users", nil).want(t, 200, "")) {
			if u["id"] == boss.ID || u["id"] == f.userB {
				t.Fatalf("listed: %v", u)
			}
		}
		// A person with no address of their own (mem-b) is not listed either, and a group does not take them.
		f.b("GET", "/Users/"+f.userB, nil).want(t, 404, "")
		g := f.b("POST", "/Groups", `{"displayName":"Staff"}`).want(t, 201, "").body["id"].(string)
		for _, id := range []string{boss.ID, f.userB} {
			f.b("PATCH", "/Groups/"+g, `{"Operations":[{"op":"add","path":"members","value":[{"value":"`+id+`"}]}]}`).want(t, 400, "")
		}
		// The role SCIM gives is never administrator, and a person's role is not SCIM's to change.
		id := f.b("POST", "/Users", entraUser("cy@acme.example", "Cy", "e3")).want(t, 201, "").body["id"].(string)
		f.b("PATCH", "/Users/"+id, `{"Operations":[{"op":"replace","path":"roles","value":[{"value":"admin"}]},{"op":"replace","value":{"role":"admin","siteAdmin":true}}]}`).want(t, 200, "")
		if m, _ := store.GetMembership(ctx, a.st.Q(), f.tenB, id); m.Role != "member" {
			t.Fatalf("the role: %+v", m)
		}
		if userByID(t, a, id).SiteAdmin {
			t.Fatal("a site administrator was made")
		}
		// A new person is given the organisation's joining role (domains.joinRole), a viewer where it says so.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/domains.joinRole", map[string]any{"value": "viewer"}).want(t, 200, "")
		vid := f.b("POST", "/Users", entraUser("vi@acme.example", "Vi", "e4")).want(t, 201, "").body["id"].(string)
		if m, _ := store.GetMembership(ctx, a.st.Q(), f.tenB, vid); m.Role != "viewer" {
			t.Fatalf("the role: %+v", m)
		}
	})
}

func TestSuspendingAnAdministratorKeepsTheLastOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		// The organisation's only administrator has an address on its domain.
		if err := a.st.Tx(ctx, func(q store.Q) error {
			_, err := store.SetPrimaryEmail(ctx, q, mustUserID(t, a, "adm-b"), "boss-b@acme.example", true, "", store.PrimaryOpts{})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		id := f.find(t, "boss-b@acme.example")
		if id == "" {
			t.Fatal("the administrator is not listed")
		}
		r := f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"False"`))
		if r.code != 409 || r.body["scimType"] != "mutability" || r.body["error"] != "last_admin" {
			t.Fatalf("suspended the last administrator: %d %s", r.code, r.raw)
		}
		f.b("DELETE", "/Users/"+id, nil).want(t, 409, "")
		if m, _ := store.GetMembership(ctx, a.st.Q(), f.tenB, id); m.State != "active" || m.Role != "admin" {
			t.Fatalf("%+v", m)
		}
		f.admB.do("GET", "/api/admin/tenant/scim", nil).want(t, 200, "")
	})
}

func TestDeletingAPersonWhoOwnsASharedSpaceNeedsAnHeir(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		id := f.b("POST", "/Users", entraUser("own@acme.example", "Own", "e5")).want(t, 201, "").body["id"].(string)
		a.setPassword(t, "own", pw)
		own := a.newClient("")
		own.do("POST", "/api/login", map[string]any{"identifier": "own", "password": pw}).want(t, 200, "")
		own.headers[tenantHeader] = f.tenB
		sp := own.do("POST", "/api/spaces", map[string]any{"name": "Owned"}).want(t, 201, "").body["id"].(string)
		own.do("POST", "/api/spaces/"+sp+"/members", map[string]any{"username": "mem-b", "role": "editor"}).want(t, 201, "")
		r := f.b("DELETE", "/Users/"+id, nil)
		if r.code != 409 || r.body["scimType"] != "mutability" || r.body["error"] != "heir_required" {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		if m, err := store.GetMembership(ctx, a.st.Q(), f.tenB, id); err != nil || m.State != "active" {
			t.Fatalf("%+v %v", m, err)
		}
		// Suspending does not wait for one.
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"False"`)).want(t, 200, "")
		// An administrator hands the space on in the console; then the removal goes through.
		f.admB.do("POST", "/api/spaces/"+sp+"/transfer", map[string]any{"username": "mem-b"})
		f.admB.do("DELETE", "/api/admin/tenants/"+f.tenB+"/members/"+id, map[string]any{"heir": f.userB}).want(t, 204, "")
	})
}

func TestSCIMListsInPagesOfAtMostTwoHundred(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		for i := 0; i < 5; i++ {
			f.b("POST", "/Users", entraUser(fmt.Sprintf("p%d@acme.example", i), fmt.Sprint("P", i), fmt.Sprint("e", i))).want(t, 201, "")
		}
		all := f.b("GET", "/Users", nil).want(t, 200, "")
		if all.body["totalResults"] != float64(5) || all.body["itemsPerPage"] != float64(5) || len(resources(t, all)) != 5 {
			t.Fatalf("%s", all.raw)
		}
		p := f.b("GET", "/Users?startIndex=2&count=2", nil).want(t, 200, "")
		if p.body["totalResults"] != float64(5) || p.body["startIndex"] != float64(2) || p.body["itemsPerPage"] != float64(2) {
			t.Fatalf("%s", p.raw)
		}
		ids := func(r result) []string {
			var out []string
			for _, u := range resources(t, r) {
				out = append(out, u["id"].(string))
			}
			return out
		}
		whole := ids(all)
		if got := ids(p); got[0] != whole[1] || got[1] != whole[2] {
			t.Fatalf("the page: %v of %v", got, whole)
		}
		if n := f.b("GET", "/Users?count=0", nil).want(t, 200, "").body["totalResults"]; n != float64(5) {
			t.Fatalf("%v", n)
		}
		if n := len(resources(t, f.b("GET", "/Users?count=9999", nil).want(t, 200, ""))); n != 5 {
			t.Fatalf("%d", n)
		}
		f.b("GET", "/Users?startIndex=x", nil).want(t, 400, "")
		for _, bad := range []string{`userName co "a"`, `userName eq "a" and active eq true`, `emails.value eq "a"`, `userName eq a`, `userName`} {
			r := f.b("GET", "/Users?filter="+strings.ReplaceAll(bad, " ", "%20"), nil)
			if r.code != 400 || r.body["scimType"] != "invalidFilter" {
				t.Errorf("%s: %d %s", bad, r.code, r.raw)
			}
		}
	})
}

func TestSCIMHoldsRequestsToALimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		for i := 0; i < 600; i++ {
			if r := f.b("GET", "/ServiceProviderConfig", nil); r.code != 200 {
				t.Fatalf("request %d: %d %s", i, r.code, r.raw)
			}
		}
		r := f.b("GET", "/ServiceProviderConfig", nil)
		if r.code != 429 || r.resp.Header.Get("Retry-After") == "" || r.body["status"] != "429" {
			t.Fatalf("the 601st: %d %s", r.code, r.raw)
		}
		// Each token has its own count, and the minute gives it back.
		f.A("GET", "/Users", nil).want(t, 200, "")
		a.clock.Advance(time.Minute)
		f.b("GET", "/ServiceProviderConfig", nil).want(t, 200, "")
	})
}

func TestSCIMLimitsWhatItReadsAndTurnsAwayWhoGuessesTokens(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		big := `{"userName":"x@acme.example","displayName":"` + strings.Repeat("a", 2<<20) + `"}`
		f.b("POST", "/Users", big).want(t, 413, "")
		f.a.newClient("").do("POST", "/scim/v2/Users", entraUser("w@acme.example", "W", "e"), "Authorization", "Bearer "+f.tokB, "Content-Type", "text/plain").want(t, 415, "")
		f.b("POST", "/Users", "{nope").want(t, 400, "")
		// A thousand and one members in one PATCH.
		g := f.b("POST", "/Groups", `{"displayName":"Big"}`).want(t, 201, "").body["id"].(string)
		var refs []string
		for i := 0; i <= 1000; i++ {
			refs = append(refs, fmt.Sprintf(`{"value":"id%d"}`, i))
		}
		f.b("PATCH", "/Groups/"+g, `{"Operations":[{"op":"add","path":"members","value":[`+strings.Join(refs, ",")+`]}]}`).want(t, 413, "")
		// An address that keeps sending tokens that are not one is turned away, with a token that is one.
		bad := a.newClient("203.0.113.50")
		for i := 0; i < 20; i++ {
			bad.do("GET", "/scim/v2/Users", nil, "Authorization", "Bearer pbs_"+strings.Repeat("b", 43)).want(t, 401, "")
		}
		r := bad.do("GET", "/scim/v2/Users", nil, "Authorization", "Bearer "+f.tokB)
		if r.code != 429 || r.resp.Header.Get("Retry-After") == "" {
			t.Fatalf("the guesser: %d %s", r.code, r.raw)
		}
		a.newClient("203.0.113.51").do("GET", "/scim/v2/Users", nil, "Authorization", "Bearer "+f.tokB).want(t, 200, "")
	})
}

func TestSCIMStopsAtADisabledOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		f.b("GET", "/Users", nil).want(t, 403, "")
		f.A("GET", "/Users", nil).want(t, 200, "")
	})
}

func TestSCIMGroupsAreSyncedGroupsOfTheOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		x := f.b("POST", "/Users", entraUser("xan@acme.example", "Xan", "ex")).want(t, 201, "").body["id"].(string)
		y := f.b("POST", "/Users", entraUser("yan@acme.example", "Yan", "ey")).want(t, 201, "").body["id"].(string)
		z := f.b("POST", "/Users", entraUser("zed@acme.example", "Zed", "ez")).want(t, 201, "").body["id"].(string)
		// Entra looks the group up by name, makes it with its members.
		if l := resources(t, f.b("GET", "/Groups?filter=displayName%20eq%20%22Engineering%22&excludedAttributes=members", nil).want(t, 200, "")); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		r := f.b("POST", "/Groups", fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:Group"],"displayName":"Engineering","externalId":"g-1","members":[{"value":%q},{"value":%q}]}`, x, y)).want(t, 201, "")
		g := r.body["id"].(string)
		if r.body["displayName"] != "Engineering" || len(r.body["members"].([]any)) != 2 || r.resp.Header.Get("Location") != a.public+"/scim/v2/Groups/"+g {
			t.Fatalf("the group: %s", r.raw)
		}
		// A synced group of the organisation, its people those SCIM named.
		grp, err := a.mgr.Group(ctx, store.AllTenants(), g)
		if err != nil || grp.Source != "synced" || grp.TenantID != f.tenB || grp.People != 2 {
			t.Fatalf("%+v %v", grp, err)
		}
		// Takes effect at once: the person sees the group.
		a.setPassword(t, "xan", pw)
		xc := a.newClient("")
		xc.do("POST", "/api/login", map[string]any{"identifier": "xan", "password": pw}).want(t, 200, "")
		xc.headers[tenantHeader] = f.tenB
		if gs := xc.do("GET", "/api/account", nil).want(t, 200, "").body["groups"].([]any); len(gs) != 1 || gs[0].(map[string]any)["name"] != "Engineering" || gs[0].(map[string]any)["source"] != "synced" {
			t.Fatalf("the person's groups: %v", gs)
		}
		// Entra adds one, removes one (a "value" array), Okta removes with a path filter.
		f.b("PATCH", "/Groups/"+g, entraPatch("Add", "members", fmt.Sprintf(`[{"value":%q}]`, z))).want(t, 200, "")
		f.b("PATCH", "/Groups/"+g, entraPatch("Remove", "members", fmt.Sprintf(`[{"value":%q}]`, y))).want(t, 200, "")
		r = f.b("PATCH", "/Groups/"+g, fmt.Sprintf(`{"Operations":[{"op":"remove","path":"members[value eq \"%s\"]"}]}`, x)).want(t, 200, "")
		if got := memberIDs(r); len(got) != 1 || got[0] != z {
			t.Fatalf("the members: %v", got)
		}
		if gs := xc.do("GET", "/api/account", nil).want(t, 200, "").body["groups"].([]any); len(gs) != 0 {
			t.Fatalf("still in: %v", gs)
		}
		// Replace the members, rename, and the pathless forms.
		r = f.b("PATCH", "/Groups/"+g, entraPatch("Replace", "members", fmt.Sprintf(`[{"value":%q},{"value":%q}]`, x, y))).want(t, 200, "")
		if got := memberIDs(r); len(got) != 2 {
			t.Fatalf("%v", got)
		}
		r = f.b("PATCH", "/Groups/"+g, fmt.Sprintf(`{"Operations":[{"op":"Replace","value":{"displayName":"Eng"}},{"op":"add","value":{"members":[{"value":%q}]}}]}`, z)).want(t, 200, "")
		if r.body["displayName"] != "Eng" || len(memberIDs(r)) != 3 {
			t.Fatalf("%s", r.raw)
		}
		f.b("PATCH", "/Groups/"+g, `{"Operations":[{"op":"remove","path":"members"}]}`).want(t, 200, "")
		if grp, _ := a.mgr.Group(ctx, store.AllTenants(), g); grp.People != 0 {
			t.Fatalf("%d people", grp.People)
		}
		// A PUT replaces name and members.
		r = f.b("PUT", "/Groups/"+g, fmt.Sprintf(`{"displayName":"Engineering","externalId":"g-2","members":[{"value":%q}]}`, y)).want(t, 200, "")
		if r.body["displayName"] != "Engineering" || r.body["externalId"] != "g-2" || len(memberIDs(r)) != 1 {
			t.Fatalf("%s", r.raw)
		}
		l := f.b("GET", "/Groups", nil).want(t, 200, "")
		if len(resources(t, l)) != 1 {
			t.Fatalf("%s", l.raw)
		}
		if n := f.b("GET", "/Groups?filter=externalId%20eq%20%22g-2%22", nil).want(t, 200, "").body["totalResults"]; n != float64(1) {
			t.Fatalf("by externalId: %v", n)
		}
		// Audited, with counts and no address.
		rows := auditKinds(t, f.admB, "scim_group_changed")
		if len(rows) < 5 || strings.Contains(fmt.Sprint(rows), "@") {
			t.Fatalf("%d rows: %v", len(rows), rows)
		}
		// Deleting the resource removes what SCIM brought, and the group it made.
		f.b("DELETE", "/Groups/"+g, nil).want(t, 204, "")
		f.b("GET", "/Groups/"+g, nil).want(t, 404, "")
		if _, err := a.mgr.Group(ctx, store.AllTenants(), g); err == nil {
			t.Fatal("the group stays")
		}
	})
}

func memberIDs(r result) []string {
	var out []string
	if l, ok := r.body["members"].([]any); ok {
		for _, m := range l {
			out = append(out, m.(map[string]any)["value"].(string))
		}
	}
	return out
}

func TestSCIMAdoptsASyncedGroupButNotALocalOneOrAMappedOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		idp := newFakeIDP(t)
		// A local group is not adopted: its people are made by hand.
		f.b("POST", "/Groups", `{"displayName":"Group B"}`).want(t, 409, "")
		// A synced group nothing feeds is.
		sg := f.admB.mkGroup(t, "Adopted", "synced")
		r := f.b("POST", "/Groups", `{"displayName":"adopted"}`).want(t, 201, "")
		if r.body["id"] != sg {
			t.Fatalf("not adopted: %s", r.raw)
		}
		// Deleting the resource leaves a group it did not make.
		f.b("DELETE", "/Groups/"+sg, nil).want(t, 204, "")
		if got := f.admB.do("GET", "/api/admin/groups/"+sg, nil).want(t, 200, ""); got.body["source"] != "synced" {
			t.Fatalf("%s", got.raw)
		}
		// One a sign-in claim feeds is a conflict, from either side.
		f.addMappedB(t, idp)
		r = f.b("POST", "/Groups", `{"displayName":"Synced B"}`)
		if r.code != 409 || r.body["error"] != "group_source_conflict" {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		fed := f.b("POST", "/Groups", `{"displayName":"Fed"}`).want(t, 201, "").body["id"].(string)
		r = f.root.do("PATCH", "/api/admin/providers/acme-sso", map[string]any{"groups": map[string]any{"enabled": true, "map": gmap("staff", f.syncedB, "devs", fed)}})
		if r.code != 409 || r.body["error"] != "group_source_conflict" {
			t.Fatalf("mapping a group SCIM feeds: %d %s", r.code, r.raw)
		}
		// People of a group SCIM feeds are not put in by hand.
		f.admB.do("POST", "/api/admin/groups/"+fed+"/members", map[string]any{"userIds": []string{f.userB}}).want(t, 409, "group_synced")
		// Another organisation's token never adopts B's groups.
		f.A("POST", "/Groups", `{"displayName":"Synced B"}`).want(t, 201, "")
	})
}

func TestARemovedPersonCanBeProvisionedAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		id := f.b("POST", "/Users", entraUser("back@acme.example", "Back", "eb")).want(t, 201, "").body["id"].(string)
		f.b("DELETE", "/Users/"+id, nil).want(t, 204, "")
		// The organisation's own act puts them in again, as the same account; no stale externalId blocks it.
		r := f.b("POST", "/Users", entraUser("back@acme.example", "Back", "eb")).want(t, 201, "")
		if r.body["id"] != id || r.body["externalId"] != "eb" {
			t.Fatalf("%s", r.raw)
		}
	})
}

func (a *acc) setPassword(t *testing.T, username, password string) {
	t.Helper()
	if _, err := a.auth.SetPassword(context.Background(), username, password); err != nil {
		t.Fatal(err)
	}
}

func userByID(t *testing.T, a *acc, id string) *store.User {
	t.Helper()
	u, err := store.GetUser(context.Background(), a.st.Q(), store.AllTenants(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (a *acc) hasPassword(t *testing.T, id string) bool {
	t.Helper()
	h, err := store.GetPasswordHash(context.Background(), a.st.Q(), id)
	return err == nil && h != ""
}

func (a *acc) countAccounts(t *testing.T) int {
	t.Helper()
	us, err := a.auth.Users(context.Background(), store.AllTenants())
	if err != nil {
		t.Fatal(err)
	}
	return len(us)
}

// liveTokens counts the API tokens of the person bound to the tenant that are not revoked.
func (a *acc) liveTokens(t *testing.T, user, tenant string) int {
	t.Helper()
	var n int
	if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM api_tokens WHERE user_id = ? AND tenant_id = ? AND revoked = 0`, user, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
