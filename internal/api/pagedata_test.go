package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// What the app's page carries for a first visit (Core's docs/api.md, "GET /api/auth/providers", "The same answer in the
// page"): the signed-out answer of that route, for the page's host and organisation, and nothing else.

type carriedData struct {
	Tenant string         `json:"tenant"`
	Hosted bool           `json:"hosted"`
	Answer map[string]any `json:"answer"`
}

func pageRequest(host, target string, cookies ...*http.Cookie) *http.Request {
	r := httptest.NewRequest("GET", target, nil)
	if host != "" {
		r.Host = host
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return r
}

func carried(t *testing.T, a *acc, host, target string) *carriedData {
	t.Helper()
	b := a.h.PageData(pageRequest(host, target))
	if b == nil {
		return nil
	}
	var p carriedData
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return &p
}

func TestThePageCarriesWhatTheSignInRouteSaysToNobody(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		if p := carried(t, a, "", "/login"); p != nil {
			t.Fatalf("before the first account: %v", p)
		}
		root := a.setup("root", pw)
		root.putSetting("legal.contact", "ask@example.test").want(t, 200, "")
		rev, links := linkDoc(t, root)
		putLinks(root, rev, append(links, ownLink("</script><b>", "places", map[string]any{"signIn": "label"}))...).want(t, 200, "")

		said := a.newClient("").do("GET", "/api/auth/providers", nil).want(t, 200, "").body
		p := carried(t, a, "", "/login")
		if p == nil || p.Tenant != "" || p.Hosted || !reflect.DeepEqual(p.Answer, said) {
			t.Fatalf("page %v\nroute %v", p, said)
		}
		// The value, and with it the page's ETag, changes with the links and otherwise not.
		first := string(a.h.PageData(pageRequest("", "/login")))
		if again := string(a.h.PageData(pageRequest("", "/settings"))); again != first {
			t.Fatalf("not the same:\n%s\n%s", first, again)
		}
		rev, links = linkDoc(t, root)
		putLinks(root, rev, links[:len(links)-1]...).want(t, 200, "")
		if string(a.h.PageData(pageRequest("", "/login"))) == first {
			t.Fatal("the links changed, the page did not")
		}
		// Somebody with a session gets the page as it is.
		ck := mustSession(t, a, mustUserID(t, a, "root"))
		if b := a.h.PageData(pageRequest("", "/", ck)); b != nil {
			t.Fatalf("with a session: %s", b)
		}
		// An organisation that is not there has no data, as the route has no answer.
		if p := carried(t, a, "", "/login?tenant=nobody"); p != nil {
			t.Fatalf("%v", p)
		}
		// Warm, it asks the database nothing: a query of a request that is over fails, and would change what it says.
		before := string(a.h.PageData(pageRequest("", "/login")))
		over, cancel := context.WithCancel(context.Background())
		cancel()
		if after := string(a.h.PageData(pageRequest("", "/login").WithContext(over))); after != before {
			t.Fatalf("read the database:\n%s\n%s", before, after)
		}
	})
}

func TestAPagesDataIsOfItsOwnHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("legal.contact", "site@example.test").want(t, 200, "")
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/legal.contact", map[string]any{"value": "globex@example.test"}).want(t, 200, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/legal.contact", map[string]any{"value": "acme@example.test"}).want(t, 200, "")

		for host, want := range map[string]string{acmeHost: "acme@example.test", globexHost: "globex@example.test"} {
			p := carried(t, a, host, "/login")
			said := a.on(host).do("GET", "/api/auth/providers", nil).want(t, 200, "").body
			if p == nil || !p.Hosted || p.Tenant != "" || p.Answer["contact"] != want || !reflect.DeepEqual(p.Answer, said) {
				t.Fatalf("%s: %v\nroute %v", host, p, said)
			}
		}
		if p := carried(t, a, "", "/login"); p == nil || p.Hosted || p.Answer["contact"] != "site@example.test" {
			t.Fatalf("the app's host: %v", p)
		}
		if p := carried(t, a, "", "/login?tenant=acme"); p == nil || p.Tenant != "acme" || p.Answer["contact"] != "acme@example.test" {
			t.Fatalf("?tenant=acme: %v", p)
		}
	})
}
