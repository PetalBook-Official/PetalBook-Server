package api_test

import (
	"context"
	"strings"
	"testing"
	"unicode"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
)

// A social request to join: the approval's account takes the number the
// username needed, the mail names that account, and the mail is in the
// language of the sign-in; the approval is refused when the tenant has turned
// the provider away meanwhile, when it requires its own SSO, when the provider
// is gone, or when the identity was linked elsewhere.
func TestApprovingASocialRequestToJoin(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "soc")
	for _, k := range []string{"bob", "cat", "dot", "eve"} {
		idp.addUser(k, testidp.Claims{"sub": "sub-" + k, "preferred_username": k, "email": k + "@acme.example", "email_verified": true, "name": k})
	}
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		sf := &ssoFx{domFx: f.domFx, idp: idp}
		f.root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social", "mergeVerifiedEmail": true})).want(t, 201, "")
		setJoin(f.admB, f.tenB, "acme.example", "request").want(t, 200, "")
		ask := func(who, lang string) string {
			t.Helper()
			c := a.newClient("")
			if lang != "" {
				c.headers = map[string]string{"Accept-Language": lang}
			}
			loc := idp.signIn2(t, c, "soc", who, nil)
			if !strings.HasPrefix(loc, "/register/waiting#") {
				t.Fatalf("%s: %s", who, loc)
			}
			return loc
		}
		pending := func(who string) string {
			t.Helper()
			for _, it := range f.root.do("GET", joinPath(f.tenB), nil).want(t, 200, "").body["items"].([]any) {
				if m := it.(map[string]any); m["username"] == who {
					return m["id"].(string)
				}
			}
			t.Fatalf("no request of %s", who)
			return ""
		}
		approve := func(id string) result {
			// B's own administrator is asked for B's single sign-on once it requires it: the site's acts here.
			return f.root.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{})
		}

		// The name is taken after the request was made: the account is bob-2, and the mail says so, in Chinese.
		ask("bob", "zh-CN")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "bob", Role: "member", Password: pw}); err != nil {
			t.Fatal(err)
		}
		var r result
		m := f.mailed(t, "bob@acme.example", func() { r = approve(pending("bob")).want(t, 200, "") })
		if mustNoUser(a, "bob-2") || !strings.Contains(m.Text, "bob-2") {
			t.Fatalf("the mail names the account made: %+v", m)
		}
		if !strings.ContainsFunc(m.Subject, func(c rune) bool { return unicode.Is(unicode.Han, c) }) && !strings.Contains(m.Text, "=E4=BD=A0") {
			t.Fatalf("the mail is not in the language of the sign-in: %+v", m)
		}
		_ = r

		// The identity was linked to another account meanwhile.
		ask("cat", "")
		sf.link(t, mustProviderID(t, a, "soc"), "bob", "sub-cat")
		if r := approve(pending("cat")); r.code != 409 || r.body["error"] != "conflict" || !strings.Contains(r.raw, "linked to another person") {
			t.Fatalf("%d %s", r.code, r.raw)
		}

		// The tenant turns the provider away (signin.social).
		ask("dot", "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.social", map[string]any{"value": []string{"other"}}).want(t, 200, "")
		approve(pending("dot")).want(t, 409, "provider_unavailable")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.social", map[string]any{"value": []string{"*"}}).want(t, 200, "")

		// The tenant requires its own SSO.
		ask("eve", "")
		sf.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		approve(pending("eve")).want(t, 409, "provider_unavailable")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": false}).want(t, 200, "")

		// The provider is removed.
		f.root.do("DELETE", "/api/admin/providers/"+mustProviderID(t, a, "soc")+"?force=1", nil).want(t, 204, "")
		approve(pending("eve")).want(t, 409, "provider_unavailable")
	})
}

func mustProviderID(t *testing.T, a *acc, slug string) string {
	t.Helper()
	var id string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT id FROM providers WHERE slug = ?`, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
