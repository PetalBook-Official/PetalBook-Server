package api_test

import (
	"testing"

	"petalbook.app/server/internal/store"
)

// An organisation a signed-in person makes (3.7): an ordinary tenant with the
// person its administrator by the way in "created", under the caps of the site.
func TestASignedInPersonMakesAnOrganisationOfTheirOwn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		ann := personalAccount(t, a, "ann", "ann@example.test", true)
		ann.do("POST", "/api/tenants", map[string]any{"name": "Ann Co", "slug": "ann-co"}).want(t, 403, "feature_off")
		f.root.putSetting("features.orgCreation", true).want(t, 200, "")
		if c := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["canCreate"]; c != true {
			t.Fatalf("canCreate %v", c)
		}

		for _, bad := range []map[string]any{{"name": "", "slug": "x-co"}, {"name": "Co", "slug": "Bad Slug"}, {}} {
			ann.do("POST", "/api/tenants", bad).want(t, 400, "invalid")
		}
		ann.do("POST", "/api/tenants", map[string]any{"name": "Admin", "slug": "admin"}).want(t, 409, "slug_reserved")
		ann.do("POST", "/api/tenants", map[string]any{"name": "Acme again", "slug": "acme"}).want(t, 409, "slug_taken")

		r := ann.do("POST", "/api/tenants", map[string]any{"name": "Ann Co", "slug": "ann-co"}).want(t, 201, "")
		id := r.body["tenant"].(map[string]any)["id"].(string)
		m, in := memberOf(t, a, id, "ann")
		if !in || m.Role != "admin" || m.Via != store.ViaCreated || m.State != store.MemberActive {
			t.Fatalf("%+v", m)
		}
		// An ordinary tenant: it is entered by the header, its person administers it, and it counts as hers.
		ann.headers[tenantHeader] = id
		ann.do("GET", "/api/admin/tenants/"+id+"/members", nil).want(t, 200, "")
		ann.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		delete(ann.headers, tenantHeader)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE id = ? AND origin = 'self' AND created_by = ?`, id, mustUserID(t, a, "ann")); n != 1 {
			t.Fatal("not hers")
		}
		// Its last administrator stays: leaving needs another.
		ann.do("DELETE", "/api/account/tenants/"+id, nil).want(t, 409, "last_admin")
		// Her organisation is not the personal home's: a person of the personal home is not in it.
		if rows := f.root.audit(t, "tenant_created"); len(rows) < 3 {
			t.Fatalf("%v", rows)
		}

		// The person's cap, counted by account.
		f.root.putSetting("orgCreation.perPerson", 1).want(t, 200, "")
		ann.do("POST", "/api/tenants", map[string]any{"name": "Two", "slug": "ann-two"}).want(t, 409, "tenant_limit")
		if c := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["canCreate"]; c != false {
			t.Fatalf("canCreate %v", c)
		}
	})
}

func TestAnOrganisationsDomainKeepsItsPeopleInItAndTheHourIsCapped(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		f.root.putSetting("features.orgCreation", true).want(t, 200, "")
		f.admB.do("PATCH", domainsPath(f.tenB)+"/acme.example", map[string]any{"restrictOrgs": true}).want(t, 200, "")
		ann := personalAccount(t, a, "ann", "ann@acme.example", true)
		r := ann.do("POST", "/api/tenants", map[string]any{"name": "Ann Co", "slug": "ann-co"}).want(t, 409, "domain_managed")
		if r.body["organization"].(map[string]any)["slug"] != "acme" {
			t.Fatal(r.raw)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE slug = 'ann-co'`); n != 0 {
			t.Fatal("made")
		}
		// An address nobody keeps, and the hour's cap of the server.
		f.root.putSetting("orgCreation.perHour", 1).want(t, 200, "")
		ben := personalAccount(t, a, "ben", "ben@example.test", true)
		cy := personalAccount(t, a, "cy", "cy@example.test", true)
		ben.do("POST", "/api/tenants", map[string]any{"name": "Ben Co", "slug": "ben-co"}).want(t, 201, "")
		cy.do("POST", "/api/tenants", map[string]any{"name": "Cy Co", "slug": "cy-co"}).want(t, 429, "rate_limited")
	})
}
