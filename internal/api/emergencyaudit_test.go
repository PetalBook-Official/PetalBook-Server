package api_test

import (
	"strings"
	"testing"
)

// An emergency proof reads the organisation's audit log (it is how the person
// sees what happened to its sign-in), but nothing of its spaces: the rows of
// content (a space deleted, purged, viewed, a page read, a download, an API
// call) are listed without their detail, which names spaces, pages and files.
// The security and administration rows keep theirs. The same session with the
// organisation's own proof (the rule lifted) reads them whole.
func TestAnEmergencyProofReadsTheAuditWithoutTheNamesOfContent(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		a.noAutoEmergency = true
		f := newTenFx(t, a)
		idp := proofIDP(t)
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/acme-sso/callback")
		(&ssoFx{domFx: &domFx{a: a}, idp: idp}).verify(t, f.admB, f.tenB, "acme.example")
		f.admB.do("POST", "/api/admin/tenants/"+f.tenB+"/providers", idp.providerBody("acme-sso", map[string]any{"enabled": true})).want(t, 201, "")
		admID := mustUserID(t, a, "adm-b")
		key := newVKey(admID)
		f.admB.register(t, key, "key").want(t, 201, "")
		em := &emFx{proofFx: &proofFx{ssoFx: &ssoFx{domFx: &domFx{a: a, root: f.root, admB: f.admB, tenB: f.tenB}}}, ids: map[string]string{"adm-b": admID}}
		em.emergency(t, f.admB, "adm-b", true).want(t, 200, "")

		const secret = "Merger plans of Q3"
		sp := f.admB.do("POST", "/api/spaces", map[string]any{"name": secret}).want(t, 201, "").body["id"].(string)
		f.admB.do("DELETE", "/api/admin/spaces/"+sp, map[string]any{"reason": "gone"}).want(t, 200, "")

		// An administration row that is about a space: people added to it by file.
		const secret2 = "Layoffs of Q4"
		sp2 := f.admB.do("POST", "/api/spaces", map[string]any{"name": secret2}).want(t, 201, "").body["id"].(string)
		f.admB.do("POST", "/api/spaces/"+sp2+"/members/batch", map[string]any{"dryRun": true, "rows": []map[string]any{{"user": "mem-b", "role": "editor"}}}).want(t, 200, "")

		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		c := a.newClient("")
		c.do("POST", "/api/login", good("adm-b")).want(t, 200, "")
		em.enter(t, c, key, f.tenB).want(t, 204, "")
		c.headers[tenantHeader] = f.tenB

		rows := func(c *client) map[string]map[string]any {
			t.Helper()
			r := c.do("GET", "/api/admin/audit?limit=200", nil).want(t, 200, "")
			out := map[string]map[string]any{}
			for _, x := range r.body["items"].([]any) {
				m := x.(map[string]any)
				if _, seen := out[m["kind"].(string)]; !seen {
					out[m["kind"].(string)] = m
				}
			}
			return out
		}
		got := rows(c)
		del, ok := got["space_deleted"]
		if !ok {
			t.Fatalf("the row of the deletion is not listed: %v", got)
		}
		if del["detail"] != nil {
			t.Fatalf("an emergency proof reads the detail of a content row: %v", del)
		}
		// The row of the batch is whole too, and names the space by its id alone.
		if d, _ := got["members_batch"]["detail"].(map[string]any); d == nil || d["space"] != sp2 {
			t.Fatalf("the batch's row: %v", got["members_batch"])
		}
		if raw := c.do("GET", "/api/admin/audit?limit=200", nil).want(t, 200, "").raw; strings.Contains(raw, secret2) || strings.Contains(raw, secret) {
			t.Fatal("the audit under an emergency proof names a space")
		}
		// A security row and an administration row are whole.
		if d, _ := got["setting_changed"]["detail"].(map[string]any); d == nil || d["key"] == nil {
			t.Fatalf("the setting's row lost its detail: %v", got["setting_changed"])
		}
		if d, _ := got["passkey_added"]["detail"].(map[string]any); got["passkey_added"] != nil && d == nil {
			t.Fatalf("a security row lost its detail: %v", got["passkey_added"])
		}
		dl := c.do("GET", "/api/admin/audit/download", nil).want(t, 200, "")
		if strings.Contains(dl.raw, secret) || strings.Contains(dl.raw, secret2) {
			t.Fatal("the download under an emergency proof names the space")
		}
		if !strings.Contains(dl.raw, "space_deleted") {
			t.Fatal("the download under an emergency proof leaves the content row out")
		}

		// With the rule lifted the same person reads the whole row.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": false}).want(t, 200, "")
		if d, _ := rows(f.admB)["space_deleted"]["detail"].(map[string]any); d == nil || d["name"] != secret {
			t.Fatalf("the organisation's administrator reads %v", d)
		}
	})
}
