package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// An organisation's own address (5.14; Core's docs/api.md, "Organisation
// follow-ups"): {slug}.<base> hosts, the hosts an organisation proves by a TXT
// record, the proxy's ask for a certificate, one host per session and the
// ticket that carries a session from one to another. The app is notes.example.test,
// the organisations' base orgs.example.test; acme is organisation B of the
// isolation fixture and globex organisation A (the "dual" person is an
// administrator of globex and a member of acme).

const (
	orgBase    = "orgs.example.test"
	acmeHost   = "acme." + orgBase
	globexHost = "globex." + orgBase
)

func hostsOpts() accOpts { return accOpts{hostBase: orgBase} }

// on is a client of the same person (or nobody) that addresses another host:
// a browser keeps cookies per host.
func (a *acc) on(host string) *client {
	c := a.newClient("")
	c.host = host
	return c
}

// signedInOn signs the person in on a host.
func (a *acc) signedInOn(t *testing.T, host, username string) *client {
	t.Helper()
	c := a.on(host)
	c.do("POST", "/api/login", map[string]any{"identifier": username, "password": pw}).want(t, 200, "")
	return c
}

func sessionOf(t *testing.T, c *client) map[string]any {
	t.Helper()
	return c.do("GET", "/api/session", nil).want(t, 200, "").body
}

func currentOf(s map[string]any) any { return s["user"].(map[string]any)["current"] }

func hostsPath() string { return "/api/admin/tenant/hosts" }

// addHost adds a host as the administrator c and returns its key and code.
func addHost(t *testing.T, c *client, host string) (key, code string) {
	t.Helper()
	r := c.do("POST", hostsPath(), map[string]any{"host": host}).want(t, 201, "")
	txt := r.body["records"].(map[string]any)["txt"].(map[string]any)
	code = r.body["code"].(string)
	key = r.body["host"].(string)
	if txt["name"] != "_petalbook-host."+key || txt["value"] != "petalbook-verify="+code || r.body["recordName"] != "_petalbook-host."+key {
		t.Fatalf("the TXT record: %s", r.raw)
	}
	return key, code
}

func checkHost(c *client, host string) result {
	return c.do("POST", hostsPath()+"/"+host+"/check", nil)
}

// verifyHost adds the host, publishes its record and checks it.
func verifyHost(t *testing.T, a *acc, c *client, host string) string {
	t.Helper()
	key, code := addHost(t, c, host)
	a.dns.SetTXT("_petalbook-host."+key, "petalbook-verify="+code)
	if r := checkHost(c, key).want(t, 200, ""); r.body["state"] != "verified" {
		t.Fatal(r.raw)
	}
	return key
}

func TestAnOrganisationIsServedAtItsSlugHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// The app's host: the person opens in the organisation they administer (globex), as before.
		app := a.newClient("")
		app.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
		if s := sessionOf(t, app); s["host"] != nil || currentOf(s) != f.tenA {
			t.Fatalf("the app's host: %v", s)
		}
		// An organisation's host opens the app in that organisation, and says so.
		onB := a.signedInOn(t, acmeHost, "dual")
		s := sessionOf(t, onB)
		h := s["host"].(map[string]any)
		if currentOf(s) != f.tenB || h["slug"] != "acme" || h["tenant"] != f.tenB || h["app"] != "notes.example.test" {
			t.Fatalf("acme's host: %v", s)
		}
		onA := a.signedInOn(t, globexHost, "dual")
		if s := sessionOf(t, onA); currentOf(s) != f.tenA || s["host"].(map[string]any)["slug"] != "globex" {
			t.Fatalf("globex's host: %v", s)
		}
		// The memberships say which host each organisation is served at.
		for _, m := range sessionOf(t, app)["user"].(map[string]any)["tenants"].([]any) {
			m := m.(map[string]any)
			if want := m["slug"].(string) + "." + orgBase; m["host"] != want {
				t.Errorf("membership %v: host %v, want %s", m["slug"], m["host"], want)
			}
		}
	})
}

func TestHostsAreComparedLikeBrowsersSendThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		for _, host := range []string{"ACME." + orgBase, acmeHost + ".", acmeHost + ":443", acmeHost + ":80", "Acme." + orgBase + ".:443"} {
			c := a.on(host)
			c.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
			if s := sessionOf(t, c); s["host"] == nil || currentOf(s) != f.tenB {
				t.Errorf("Host %q is acme's: %v", host, s)
			}
		}
		// Not the same name: another port, a name below, a name beside, an organisation that does not exist.
		for _, host := range []string{acmeHost + ":8443", "x." + acmeHost, "acme-orgs.example.test", "nobody." + orgBase, orgBase, "orgs.example.test.evil.test", "default." + orgBase} {
			c := a.on(host)
			c.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
			if s := sessionOf(t, c); s["host"] != nil || currentOf(s) != f.tenA {
				t.Errorf("Host %q is nobody's, so the app's: %v", host, s)
			}
		}
	})
}

func TestAnUnknownHostIsTheAppsAndADisabledOrganisationsHostIsA404(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		unknown := a.on("who.example.test")
		app := a.newClient("")
		if u, k := unknown.do("GET", "/api/auth/providers", nil).want(t, 200, ""), app.do("GET", "/api/auth/providers", nil).want(t, 200, ""); u.raw != k.raw {
			t.Fatalf("an unknown host answers as the app's:\n%s\n%s", u.raw, k.raw)
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		for _, p := range []string{"/api/auth/providers", "/api/session", "/login", "/p/x/y", "/auth/handoff?t=x"} {
			r := a.read(acmeHost, p, "203.0.113.9")
			if r.Code != 404 || !strings.Contains(r.Body.String(), "Not found") || !strings.HasPrefix(r.Header().Get("Content-Type"), "text/html") {
				t.Errorf("GET %s on a disabled organisation's host: %d %s", p, r.Code, r.Body.String())
			}
		}
		// The other organisation's host and the app's are not affected, and the person is not locked out of the app.
		if r := a.read(globexHost, "/api/auth/providers", "203.0.113.9"); r.Code != 200 {
			t.Fatalf("globex: %d", r.Code)
		}
		if r := a.read("notes.example.test", "/api/auth/providers", "203.0.113.9"); r.Code != 200 {
			t.Fatalf("the app: %d", r.Code)
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": false}).want(t, 200, "")
		if r := a.read(acmeHost, "/api/auth/providers", "203.0.113.9"); r.Code != 200 {
			t.Fatalf("enabled again: %d", r.Code)
		}
	})
}

func TestTheSignInPageOfAnOrganisationsHostIsTheOrganisations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// As ?tenant=acme is on the app's host (the same providers, the same rules).
		onHost := a.on(acmeHost).do("GET", "/api/auth/providers", nil).want(t, 200, "")
		viaQuery := a.newClient("").do("GET", "/api/auth/providers?tenant=acme", nil).want(t, 200, "")
		delete(viaQuery.body, "host")
		if onHost.body["passkey"] != false {
			t.Errorf("a passkey belongs to the host it was made on: not offered on an organisation's: %v", onHost.body["passkey"])
		}
		for _, k := range []string{"providers", "loginMode", "local", "sso", "register", "forgot", "orgCreation", "identifierFirst", "ssoEntry"} {
			if jsonOf(onHost.body[k]) != jsonOf(viaQuery.body[k]) {
				t.Errorf("%s: %s on the host, %s as ?tenant=acme", k, jsonOf(onHost.body[k]), jsonOf(viaQuery.body[k]))
			}
		}
		// The app's page stays the app's: it sends nobody away.
		if _, ok := viaQuery.body["host"]; ok || onHost.body["host"] != nil {
			t.Errorf("a page names a host to go to: %v %v", viaQuery.body["host"], onHost.body["host"])
		}
		// A sign-in on the host is that organisation's: a person of another organisation only is refused as on ?tenant=acme.
		a.signedInOn(t, acmeHost, "mem-b")
		cNo := a.on(acmeHost)
		viaHost := cNo.do("POST", "/api/login", map[string]any{"identifier": "adm-a", "password": pw})
		viaQ := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "adm-a", "password": pw, "tenant": "acme"})
		if viaHost.code != viaQ.code {
			t.Errorf("the same answer: %d %s / %d %s", viaHost.code, viaHost.raw, viaQ.code, viaQ.raw)
		}
		if u := viaHost.user(); u["scoped"] != f.tenB {
			t.Errorf("a sign-in on an organisation's host is for that organisation only: %v", u)
		}
	})
}

func TestAnOwnHostIsProvedByItsTXTRecordAndRechecked(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		key, code := addHost(t, f.admB, "Docs.Acme.Example.")
		if key != "docs.acme.example" {
			t.Fatalf("the key is the host in punycode, lower case, without the dot: %s", key)
		}
		list := f.admB.do("GET", hostsPath(), nil).want(t, 200, "")
		h := list.body["hosts"].([]any)[0].(map[string]any)
		if h["state"] != "unverified" || h["code"] != nil || h["records"] != nil || list.body["slugHost"] != acmeHost || list.body["serverHost"] != "notes.example.test" || list.body["max"] != float64(5) {
			t.Fatalf("the list shows no code, and the site's own host: %s", list.raw)
		}
		step := func() { a.clock.Advance(61 * time.Second) }
		name := "_petalbook-host." + key
		if r := checkHost(f.admB, key).want(t, 200, ""); lastCheck(r)["result"] != "missing" || r.body["state"] != "unverified" || r.body["nextCheckAllowedAt"] == nil {
			t.Fatal(r.raw)
		}
		step()
		a.dns.SetTXT(name, "petalbook-verify=somethingelse")
		if r := checkHost(f.admB, key).want(t, 200, ""); lastCheck(r)["result"] != "wrong_value" || lastCheck(r)["seen"].([]any)[0] != "petalbook-verify=somethingelse" {
			t.Fatal(r.raw)
		}
		step()
		a.dns.Fail(name, errors.New("server failure"))
		if r := checkHost(f.admB, key).want(t, 200, ""); lastCheck(r)["result"] != "dns_error" || r.body["state"] != "unverified" {
			t.Fatal(r.raw)
		}
		a.dns.Fail(name, nil)
		// Not served before its record is found.
		if m := a.on(key); sessionOf(t, m)["host"] != nil {
			t.Fatal("an unverified host is nobody's")
		}
		step()
		a.dns.SetTXT(name, "petalbook-verify="+code)
		r := checkHost(f.admB, key).want(t, 200, "")
		if lastCheck(r)["result"] != "found" || lastCheck(r)["by"] != "manual" || r.body["state"] != "verified" || r.body["url"] != "https://docs.acme.example" {
			t.Fatal(r.raw)
		}
		a.auth.FlushAudit(context.Background())
		if n := len(f.admB.audit(t, "tenant_host_added")); n != 1 {
			t.Errorf("tenant_host_added: %d", n)
		}
		if n := len(f.admB.audit(t, "tenant_host_verified")); n != 1 {
			t.Errorf("tenant_host_verified: %d", n)
		}
		// Served now, as that organisation's.
		dual := a.signedInOn(t, key, "dual")
		if s := sessionOf(t, dual); currentOf(s) != f.tenB || s["host"].(map[string]any)["slug"] != "acme" {
			t.Fatalf("the own host: %v", s)
		}
		// Memberships name the own host in place of the slug host.
		app := a.signedInOn(t, "", "dual")
		for _, m := range sessionOf(t, app)["user"].(map[string]any)["tenants"].([]any) {
			if m := m.(map[string]any); m["slug"] == "acme" && m["host"] != key {
				t.Errorf("acme is served at %v", m["host"])
			}
		}

		// The daily recheck: found again, a day later; then gone for a day (missing); then for a week (removed).
		a.clock.Advance(25 * time.Hour)
		a.hosts.RecheckDue(context.Background())
		if r := f.admB.do("GET", hostsPath(), nil).want(t, 200, ""); r.body["hosts"].([]any)[0].(map[string]any)["state"] != "verified" {
			t.Fatal(r.raw)
		}
		a.dns.SetTXT(name)
		a.clock.Advance(25 * time.Hour)
		a.hosts.RecheckDue(context.Background())
		if r := f.admB.do("GET", hostsPath(), nil).want(t, 200, ""); r.body["hosts"].([]any)[0].(map[string]any)["state"] != "missing" {
			t.Fatalf("missing, and still served for the grace: %s", r.raw)
		}
		if s := sessionOf(t, a.on(key)); s["host"] == nil {
			t.Fatal("served while the grace lasts")
		}
		for i := 0; i < 8; i++ {
			a.clock.Advance(25 * time.Hour)
			a.hosts.RecheckDue(context.Background())
		}
		if r := f.admB.do("GET", hostsPath(), nil).want(t, 200, ""); len(r.body["hosts"].([]any)) != 0 {
			t.Fatalf("lapsed: removed: %s", r.raw)
		}
		if s := sessionOf(t, a.on(key)); s["host"] != nil {
			t.Fatal("no longer served")
		}
		a.auth.FlushAudit(context.Background())
		rm := f.admB.audit(t, "tenant_host_removed")
		if len(rm) != 1 || !strings.Contains(jsonOf(rm[0]["detail"]), "lapsed") {
			t.Errorf("the lapse is audited: %v", rm)
		}
	})
}

func TestAHostIsHeldByOneOrganisationAndAnOrganisationHasAtMostFive(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// Both claim it; the first to prove it holds it.
		_, codeA := addHost(t, f.admA, "shared.example")
		_, codeB := addHost(t, f.admB, "shared.example")
		a.dns.SetTXT("_petalbook-host.shared.example", "petalbook-verify="+codeB)
		if r := checkHost(f.admB, "shared.example").want(t, 200, ""); r.body["state"] != "verified" {
			t.Fatal(r.raw)
		}
		a.dns.SetTXT("_petalbook-host.shared.example", "petalbook-verify="+codeA)
		a.clock.Advance(61 * time.Second)
		checkHost(f.admA, "shared.example").want(t, 409, "host_taken")
		// A new claim of a host another holds is refused at once.
		f.admA.do("DELETE", hostsPath()+"/shared.example", nil).want(t, 204, "")
		f.admA.do("POST", hostsPath(), map[string]any{"host": "shared.example"}).want(t, 409, "host_taken")
		// The site's own hosts are nobody's to claim.
		for _, h := range []string{"notes.example.test", "x." + orgBase, orgBase} {
			f.admA.do("POST", hostsPath(), map[string]any{"host": h}).want(t, 409, "host_taken")
		}
		for _, h := range []string{"", "localhost", "no spaces.example", "a/b.example", "http://x.example", "127.0.0.1", "user@x.example", "x.example:8080"} {
			f.admA.do("POST", hostsPath(), map[string]any{"host": h}).want(t, 400, "invalid")
		}
		f.admB.do("POST", hostsPath(), map[string]any{"host": "shared.example"}).want(t, 409, "host_exists")
		// At most five.
		for _, h := range []string{"a1.example", "a2.example", "a3.example", "a4.example"} {
			addHost(t, f.admB, h)
		}
		f.admB.do("POST", hostsPath(), map[string]any{"host": "a5.example"}).want(t, 409, "host_limit")
		f.admB.do("DELETE", hostsPath()+"/a4.example", nil).want(t, 204, "")
		addHost(t, f.admB, "a5.example")
		// Not another organisation's to read or change, and not a member's.
		f.admA.do("DELETE", hostsPath()+"/a1.example", nil).want(t, 404, "not_found")
		checkHost(f.admA, "a1.example").want(t, 404, "not_found")
		f.memA.do("GET", hostsPath(), nil).want(t, 403, "forbidden")
		f.memA.do("POST", hostsPath(), map[string]any{"host": "m.example"}).want(t, 403, "forbidden")
	})
}

func TestCheckingAHostIsLimitedLikeCheckingADomain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		addHost(t, f.admB, "limits.example")
		checkHost(f.admB, "limits.example").want(t, 200, "")
		r := checkHost(f.admB, "limits.example").want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Error("Retry-After")
		}
		// The tenant's hour: twenty checks, whatever the host.
		for i := 0; i < 20; i++ {
			a.clock.Advance(61 * time.Second)
			if i < 19 {
				checkHost(f.admB, "limits.example").want(t, 200, "")
			}
		}
		a.clock.Advance(61 * time.Second)
		if r := checkHost(f.admB, "limits.example"); r.code != 429 {
			t.Fatalf("the hour is spent: %d %s", r.code, r.raw)
		}
		// Hosts and domains count apart: a domain may still be checked.
	})
}

func TestTheProxysAskForACertificate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{hostBase: orgBase, publish: "https://pub.example.test"}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		own := verifyHost(t, a, f.admB, "docs.acme.example")
		unverified, _ := addHost(t, f.admB, "later.acme.example")
		ask := func(domain string) int {
			return a.on("").do("GET", "/api/tls/allowed?domain="+url.QueryEscape(domain), nil).code
		}
		for domain, want := range map[string]int{
			"notes.example.test": 200, "NOTES.example.test.": 200, "pub.example.test": 200, acmeHost: 200, globexHost: 200, own: 200, "Docs.Acme.Example": 200,
			unverified: 404, "nobody." + orgBase: 404, "x." + acmeHost: 404, orgBase: 404, "default." + orgBase: 404, "evil.example": 404, "": 404, "notes.example.test.evil.test": 404,
		} {
			if got := ask(domain); got != want {
				t.Errorf("domain %q: %d, want %d", domain, got, want)
			}
		}
		if a.on("").do("GET", "/api/tls/allowed", nil).code != 404 {
			t.Error("no domain asked")
		}
		// A disabled organisation's hosts are not asked for, its own hosts neither.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		if ask(acmeHost) != 404 || ask(globexHost) != 200 {
			t.Error("a disabled organisation's slug host")
		}
		if ask(own) != 404 {
			t.Error("a verified host of a disabled organisation is asked about")
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": false}).want(t, 200, "")
		if ask(own) != 200 || ask(acmeHost) != 200 {
			t.Error("enabled again")
		}
		// The ask works whatever host the proxy puts in the request.
		if c := a.on(acmeHost).do("GET", "/api/tls/allowed?domain=notes.example.test", nil); c.code != 200 {
			t.Errorf("the ask on a disabled organisation's host: %d", c.code)
		}
		// It is limited per name asked (the proxy is one address, and asks for every name), with a high cap over all.
		c := a.newClient("198.51.100.99")
		limited := 0
		for i := 0; i < 100; i++ {
			if c.do("GET", "/api/tls/allowed?domain=evil.example", nil).code == 429 {
				limited++
			}
		}
		if limited == 0 {
			t.Error("one name asked again and again is not limited")
		}
		for i := 0; i < 100; i++ {
			if r := c.do("GET", "/api/tls/allowed?domain=name"+strings.Repeat("x", i%7)+url.QueryEscape(string(rune('a'+i%26)))+".example", nil); r.code == 429 {
				t.Fatalf("a name asked for the first time was limited (%d)", i)
			}
		}
		if c.do("GET", "/api/tls/allowed?domain=notes.example.test", nil).code != 200 {
			t.Error("another name is not held up by the one that was limited")
		}
		over := 0
		for i := 0; i < 3300 && over == 0; i++ {
			if c.do("GET", "/api/tls/allowed?domain=n"+strings.Repeat("a", 1+i%40)+"-"+url.QueryEscape(strings.Repeat("b", i/40+1))+".example", nil).code == 429 {
				over++
			}
		}
		if over == 0 {
			t.Error("no cap over all the names")
		}
		// The names the server serves are never limited, whatever has been asked: made-up names cannot use up what they need.
		for i := 0; i < 200; i++ {
			for _, d := range []string{"notes.example.test", acmeHost, own} {
				if r := c.do("GET", "/api/tls/allowed?domain="+d, nil); r.code != 200 {
					t.Fatalf("a name the server serves, asked for the %dth time after a flood: %d", i, r.code)
				}
			}
		}
	})
}

func TestWithoutTheFlagAndWithoutHostsNothingChanges(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// Any Host is the app's, as before; no slug host exists.
		c := a.on(acmeHost)
		c.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
		s := sessionOf(t, c)
		if s["host"] != nil || currentOf(s) != f.tenA {
			t.Fatalf("%v", s)
		}
		for _, m := range s["user"].(map[string]any)["tenants"].([]any) {
			if m.(map[string]any)["host"] != nil {
				t.Fatalf("a membership names a host: %v", m)
			}
		}
		if r := a.newClient("").do("GET", "/api/auth/providers?tenant=acme", nil).want(t, 200, ""); r.body["host"] != nil {
			t.Fatalf("%s", r.raw)
		}
		// The ask knows the app's host only.
		if a.on("").do("GET", "/api/tls/allowed?domain=notes.example.test", nil).code != 200 || a.on("").do("GET", "/api/tls/allowed?domain="+acmeHost, nil).code != 404 {
			t.Error("the ask")
		}
		// Every address is the site's, for every organisation.
		r := f.root.do("POST", adminUsers, map[string]any{"tenant": f.tenB, "username": "newbie", "email": "newbie@mail.test"}).want(t, 201, "")
		if !strings.HasPrefix(r.body["link"].(string), a.public+"/reset-password#") {
			t.Fatalf("%s", r.raw)
		}
		// A host cannot be switched to: nothing is the server's but its own.
		f.dual.do("POST", "/api/session/handoff", map[string]any{"host": acmeHost}).want(t, 400, "invalid")
	})
}

func TestAnOrganisationMayProveHostsOfItsOwnWithoutTheBase(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{hosts: true}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		list := f.admB.do("GET", hostsPath(), nil).want(t, 200, "")
		if list.body["slugHost"] != nil || list.body["base"] != nil || list.body["serverHost"] != "notes.example.test" {
			t.Fatalf("no slug host without the base: %s", list.raw)
		}
		key := verifyHost(t, a, f.admB, "docs.acme.example")
		if s := sessionOf(t, a.on(key)); s["host"] == nil {
			t.Fatalf("a verified host is served without the flag: %v", s)
		}
		// The slug host is not one.
		if s := sessionOf(t, a.on(acmeHost)); s["host"] != nil {
			t.Fatalf("no slug hosts without the base: %v", s)
		}
	})
}

func TestEveryAddressMadeForAnOrganisationIsOnItsHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		// A set-password link (a reset by another name) is the app's, copied or mailed, whatever the organisation.
		r := f.root.do("POST", adminUsers, map[string]any{"tenant": f.tenB, "username": "newbie", "email": "newbie@mail.test"}).want(t, 201, "")
		if link := r.body["link"].(string); !strings.HasPrefix(link, a.public+"/reset-password#") {
			t.Fatalf("the copied link: %s", link)
		}
		srv.Wait(1)
		if m := lastTo(t, srv, "newbie@mail.test"); !strings.Contains(m.Text, a.public+"/reset-password#") {
			t.Fatalf("the mailed link: %s", m.Text)
		}
		rg := f.admA.do("POST", adminUsers, map[string]any{"username": "other"}).want(t, 201, "")
		if link := rg.body["link"].(string); !strings.HasPrefix(link, a.public+"/reset-password#") {
			t.Fatalf("globex: %s", link)
		}
		rr := f.root.do("POST", adminUsers, map[string]any{"username": "homebody", "email": "home@mail.test"}).want(t, 201, "")
		if link := rr.body["link"].(string); !strings.HasPrefix(link, a.public+"/reset-password#") {
			t.Fatalf("the personal home keeps the site's address: %s", link)
		}
		// An invitation of the organisation, mailed by the site's sender: following it proves the address, so its link is
		// the site's own, and not on a host the organisation can point elsewhere.
		f.admB.do("POST", "/api/admin/members/batch", map[string]any{"rows": []map[string]any{{"user": "guest@example.test", "role": "member"}}}).want(t, 200, "")
		srv.Wait(3)
		if m := lastTo(t, srv, "guest@example.test"); !strings.Contains(m.Text, a.public+"/invite#") {
			t.Fatalf("the invitation's link: %s", m.Text)
		}
	})
}

func TestTheHookURLOfASpaceIsOnItsOrganisationsHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		own := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Docs"}).want(t, 201, "").body["id"].(string)
		ctx := context.Background()
		if got, want := a.mgr.HookURL(ctx, own, "h1"), "https://"+acmeHost+spaces.HookPathPrefix+"h1"; got != want {
			t.Errorf("acme's space: %s, want %s", got, want)
		}
		home := f.root.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any)[0].(map[string]any)["id"].(string)
		if got, want := a.mgr.HookURL(ctx, home, "h2"), "https://notes.example.test"+spaces.HookPathPrefix+"h2"; got != want {
			t.Errorf("a space of the personal home: %s, want %s", got, want)
		}
		// A host of its own moves it.
		key := verifyHost(t, a, f.admB, "docs.acme.example")
		if got, want := a.mgr.HookURL(ctx, own, "h3"), "https://"+key+spaces.HookPathPrefix+"h3"; got != want {
			t.Errorf("acme's own host: %s, want %s", got, want)
		}
	})
}

func TestPublicPagesAreServedOnTheOrganisationsHostAndItsAddressIsThere(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{hostBase: orgBase, api: func(o *api.Options) { o.PublishDelay = -1 }}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sid := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Docs"}).want(t, 201, "").body["id"].(string)
		goPublic(t, f.admB, sid, "acme-docs", nil)
		id := mkPage(t, f.admB, sid, "Welcome", "words of acme", nil)
		r := publishPage(t, a, f.admB, sid, id, "")
		if r["url"] != "https://"+acmeHost+"/p/acme-docs/welcome" {
			t.Fatalf("the page's address is on the organisation's host: %v", r)
		}
		if got := f.admB.do("GET", "/api/spaces/"+sid+"/publishing", nil).want(t, 200, "").body["url"]; got != "https://"+acmeHost+"/p/acme-docs/" {
			t.Fatalf("the space's address: %v", got)
		}
		read := func(host string) *httptest.ResponseRecorder {
			return a.read(host, "/p/acme-docs/welcome", "203.0.113.9")
		}
		if rec := read(acmeHost); rec.Code != 200 || !strings.Contains(rec.Body.String(), "words of acme") || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("on its host: %d %s", rec.Code, rec.Body.String())
		}
		// Another organisation's host does not serve it; the app's still does (nothing that existed goes away).
		if rec := read(globexHost); rec.Code != 404 {
			t.Fatalf("on another organisation's host: %d", rec.Code)
		}
		if rec := read("notes.example.test"); rec.Code != 200 {
			t.Fatalf("on the app's host: %d", rec.Code)
		}
	})
}

func TestWithAPublishHostThePagesStayThere(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{hostBase: orgBase, publish: "https://pub.example.test", api: func(o *api.Options) { o.PublishDelay = -1 }}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sid := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Docs"}).want(t, 201, "").body["id"].(string)
		goPublic(t, f.admB, sid, "acme-docs", nil)
		id := mkPage(t, f.admB, sid, "Welcome", "words of acme", nil)
		if r := publishPage(t, a, f.admB, sid, id, ""); r["url"] != "https://pub.example.test/acme-docs/welcome" {
			t.Fatalf("%v", r)
		}
		rec := a.read(acmeHost, "/p/acme-docs/welcome", "203.0.113.9")
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://pub.example.test/acme-docs/welcome" {
			t.Fatalf("the organisation's host sends readers to the publish host as the app's does: %d %s", rec.Code, rec.Header().Get("Location"))
		}
	})
}

var _ = store.DefaultTenantID

// ticketPath is the path and query of a handoff address, after checking it is on host.
func ticketPath(t *testing.T, raw, host string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != host || u.Path != "/auth/handoff" || u.Query().Get("t") == "" || u.Fragment != "" {
		t.Fatalf("the handoff address %q is not https://%s/auth/handoff?t=…", raw, host)
	}
	return u.RequestURI()
}

// redeem is the person's choice on the confirmation page: the POST of the ticket in path (a GET alone makes nothing).
func redeem(c *client, path string, extra ...string) result {
	u, _ := url.Parse(path)
	form := "t=" + url.QueryEscape(u.Query().Get("t"))
	if n := u.Query().Get("next"); n != "" {
		form += "&next=" + url.QueryEscape(n) // the page's form carries it
	}
	hdr := append([]string{"Content-Type", "application/x-www-form-urlencoded"}, extra...)
	if c.host != "" {
		hdr = append(hdr, "Origin", "https://"+c.host)
	}
	return c.do("POST", "/auth/handoff", form, hdr...)
}

func handoff(t *testing.T, c *client, host string) string {
	t.Helper()
	r := c.do("POST", "/api/session/handoff", map[string]any{"host": host}).want(t, 200, "")
	return ticketPath(t, r.body["url"].(string), strings.ToLower(strings.TrimSuffix(host, ".")))
}

func TestASessionIsCarriedToAnotherHostByAOneTimeTicket(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		app := a.signedInOn(t, "", "dual")
		path := handoff(t, app, acmeHost)
		// The ticket is stored by its hash only.
		ticket := strings.TrimPrefix(path, "/auth/handoff?t=")
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM session_handoffs WHERE id = ? OR id = ?`, ticket, url.QueryEscape(ticket)).Scan(&n); err != nil || n != 0 {
			t.Fatalf("the ticket is stored as it is: %d %v", n, err)
		}
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM session_handoffs`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("one ticket: %d %v", n, err)
		}
		// On acme's host: a session of its own for the same account, then the app.
		acme := a.on(acmeHost)
		r := redeem(acme, path)
		if r.code != http.StatusSeeOther || r.resp.Header.Get("Location") != "/" || r.resp.Header.Get("Cache-Control") != "no-store" || r.resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%d %v", r.code, r.resp.Header)
		}
		ck := acme.cookies[a.auth.SessionCookieName()]
		if ck == nil || ck.Value == app.session(t) || ck.Domain != "" {
			t.Fatalf("a session of its own, host-only: %+v", ck)
		}
		s := sessionOf(t, acme)
		if u := s["user"].(map[string]any); u["username"] != "dual" || currentOf(s) != f.tenB || s["host"].(map[string]any)["slug"] != "acme" {
			t.Fatalf("%v", s)
		}
		// Once: the same ticket again goes to the sign-in page and makes nothing.
		again := a.on(acmeHost)
		if r := redeem(again, path); r.code != http.StatusSeeOther || r.resp.Header.Get("Location") != "/login" || len(again.cookies) != 0 {
			t.Fatalf("used twice: %d %v %v", r.code, r.resp.Header, again.cookies)
		}
		// The sessions are two: ending one leaves the other.
		acme.do("POST", "/api/logout", nil).want(t, 204, "")
		if u := sessionOf(t, app)["user"]; u == nil {
			t.Fatal("the first session ended with the second")
		}
		// The path the person was on is kept, as a local path only.
		for next, want := range map[string]string{"/p/x?y=1": "/p/x?y=1", "https://evil.example/": "/", "//evil.example": "/", "/\\evil.example": "/", "": "/"} {
			c := a.on(acmeHost)
			body := map[string]any{"host": acmeHost}
			if next != "" {
				body["next"] = next
			}
			u, _ := url.Parse(app.do("POST", "/api/session/handoff", body).want(t, 200, "").body["url"].(string))
			if r := redeem(c, u.RequestURI()); r.resp.Header.Get("Location") != want {
				t.Errorf("next %q: went to %q, want %q", next, r.resp.Header.Get("Location"), want)
			}
		}
	})
}

func TestATicketIsGoodFor60SecondsForItsHostAndItsSessionOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		newTenFx(t, a)
		app := a.signedInOn(t, "", "dual")
		fails := func(host, path string) {
			t.Helper()
			c := a.on(host)
			if r := redeem(c, path); r.code != http.StatusSeeOther || r.resp.Header.Get("Location") != "/login" || len(c.cookies) != 0 {
				t.Fatalf("host %s: %d %v", host, r.code, r.resp.Header)
			}
		}
		// Late.
		p := handoff(t, app, acmeHost)
		a.clock.Advance(61 * time.Second)
		fails(acmeHost, p)
		// In time, at the edge.
		p = handoff(t, app, acmeHost)
		a.clock.Advance(59 * time.Second)
		if r := redeem(a.on(acmeHost), p); r.resp.Header.Get("Location") != "/" {
			t.Fatalf("a ticket 59 seconds old: %v", r.resp.Header)
		}
		// For another host: another organisation's, the app's, an unknown one. Each use spends it.
		p = handoff(t, app, acmeHost)
		fails(globexHost, p)
		if r := redeem(a.on(acmeHost), p); r.resp.Header.Get("Location") != "/" { // the wrong host's try neither works nor spends it
			t.Fatalf("on its own host after a try elsewhere: %v", r.resp.Header)
		}
		p = handoff(t, app, acmeHost)
		if r := a.on("notes.example.test").do("POST", "/auth/handoff", "t="+url.QueryEscape(strings.TrimPrefix(p, "/auth/handoff?t=")), "Content-Type", "application/x-www-form-urlencoded"); r.resp.Header.Get("Location") != "/login" {
			t.Fatalf("on the app's host: %v", r.resp.Header)
		}
		p = handoff(t, app, acmeHost)
		if r := a.on("nobody.example.test").do("POST", "/auth/handoff", "t="+url.QueryEscape(strings.TrimPrefix(p, "/auth/handoff?t=")), "Content-Type", "application/x-www-form-urlencoded"); r.code != 404 {
			t.Fatalf("on a host that is not the server's: %d", r.code)
		}
		// A made-up ticket, an empty one, a long one, one for a session that ended.
		fails(acmeHost, "/auth/handoff?t=")
		fails(acmeHost, "/auth/handoff?t="+strings.Repeat("x", 300))
		fails(acmeHost, "/auth/handoff?t=nothing")
		p = handoff(t, app, acmeHost)
		app.do("POST", "/api/logout", nil).want(t, 204, "")
		fails(acmeHost, p)
	})
}

func TestASessionIsNeverCarriedToAHostThatIsNotTheServers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		app := a.signedInOn(t, "", "adm-b")
		for _, host := range []string{"evil.example", "evil.example/x", "https://evil.example", "//evil.example", acmeHost + "@evil.example", "evil.example#" + acmeHost, "evil.example?" + acmeHost,
			acmeHost + `\@evil.example`, "nobody." + orgBase, orgBase, "default." + orgBase, "", " ", "x." + acmeHost, "localhost", "127.0.0.1", acmeHost + ":9999", "notes.example.test.evil.test"} {
			if r := app.do("POST", "/api/session/handoff", map[string]any{"host": host}); r.code != 400 || r.body["error"] != "invalid" || strings.Contains(r.raw, "evil") {
				t.Errorf("host %q: %d %s", host, r.code, r.raw)
			}
		}
		// The server's own, in any spelling, gets an address made from the server's record of it.
		for host, want := range map[string]string{"ACME." + orgBase: acmeHost, acmeHost + ".": acmeHost, acmeHost + ":443": acmeHost, "notes.example.test": "notes.example.test"} {
			r := app.do("POST", "/api/session/handoff", map[string]any{"host": host}).want(t, 200, "")
			ticketPath(t, r.body["url"].(string), want)
		}
		// A host of the organisation whose record was not found says so; one that is not even claimed is not the server's.
		addHost(t, f.admB, "later.acme.example")
		app.do("POST", "/api/session/handoff", map[string]any{"host": "later.acme.example"}).want(t, 409, "host_not_verified")
		app.do("POST", "/api/session/handoff", map[string]any{"host": "unclaimed.acme.example"}).want(t, 400, "invalid")
		// Another organisation's unverified claim is no concern of this one's session.
		f.admA.do("POST", hostsPath(), map[string]any{"host": "a.globex.example"}).want(t, 201, "")
		app.do("POST", "/api/session/handoff", map[string]any{"host": "a.globex.example"}).want(t, 400, "invalid")
		// A verified own host is a target.
		key := verifyHost(t, a, f.admB, "docs.acme.example")
		ticketPath(t, app.do("POST", "/api/session/handoff", map[string]any{"host": key}).want(t, 200, "").body["url"].(string), key)
		// A disabled organisation's host is not one to go to.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		app.do("POST", "/api/session/handoff", map[string]any{"host": acmeHost}).want(t, 400, "invalid")
	})
}

func TestHandoffIsAPOSTWithTheServersProtections(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		newTenFx(t, a)
		app := a.signedInOn(t, "", "dual")
		body := map[string]any{"host": acmeHost}
		// Not asked by another site, nor as a form, nor by GET, nor without a session.
		app.do("POST", "/api/session/handoff", body, "Origin", "https://evil.example").want(t, 403, "forbidden")
		app.do("POST", "/api/session/handoff", body, "Sec-Fetch-Site", "cross-site").want(t, 403, "forbidden")
		app.do("POST", "/api/session/handoff", "host=acme", "Content-Type", "application/x-www-form-urlencoded").want(t, 415, "invalid")
		if r := app.do("GET", "/api/session/handoff", nil); r.code != 405 {
			t.Errorf("GET: %d", r.code)
		}
		a.newClient("").do("POST", "/api/session/handoff", body).want(t, 401, "")
		// From the app's own origin it is; an organisation's origin is not the app's.
		app.do("POST", "/api/session/handoff", body, "Origin", "https://notes.example.test").want(t, 200, "")
		app.do("POST", "/api/session/handoff", body, "Origin", "https://"+globexHost).want(t, 403, "forbidden")
		// A session of an organisation's host cannot be carried anywhere: it would widen.
		onAcme := a.signedInOn(t, acmeHost, "dual")
		onAcme.do("POST", "/api/session/handoff", map[string]any{"host": "notes.example.test"}, "Origin", "https://"+acmeHost).want(t, 403, "")
		onAcme.do("POST", "/api/session/handoff", map[string]any{"host": globexHost}, "Origin", "https://"+acmeHost).want(t, 403, "")
	})
}

func TestHandoffKeepsTheProofsAndAnSSOOrganisationStillAsksForItsOwn(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	o := providersOpts()
	o.hostBase = orgBase
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		// Without B's proof: on B's host the session asks for it, as it does anywhere.
		onB := a.on(acmeHost)
		redeem(onB, handoff(t, duo, acmeHost)).want(t, http.StatusSeeOther, "")
		if _, v := verifyOf(t, onB, f.tenB); v == nil || v["code"] != "tenant_sso_required" {
			t.Fatalf("B's host asks for B's single sign-on: %v", v)
		}
		onB.do("GET", "/api/spaces", nil).want(t, 403, "tenant_sso_required")
		// C's host asks nothing for B, and works.
		onC := a.on("beta." + orgBase)
		redeem(onC, handoff(t, duo, "beta."+orgBase)).want(t, http.StatusSeeOther, "")
		if got := spaceNames(onC.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Space C") {
			t.Fatalf("C's host: %v", got)
		}
		// B's single sign-on is begun on B's host (its callback is there), in the session B's host made.
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, "https://"+acmeHost+"/api/auth/oidc/acme-sso/callback")
		if loc := f.verifySSO(t, onB, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		if _, v := verifyOf(t, onB, f.tenB); v != nil {
			t.Fatalf("B still asks on its own host: %v", v)
		}
	})
}

// sessionID is the id (the hash of the cookie) of the client's session.
func sessionID(a *acc, c *client) string {
	ck := c.cookies[a.auth.SessionCookieName()]
	h := sha256.Sum256([]byte(ck.Value))
	return hex.EncodeToString(h[:])
}

func TestAProviderOfAnOrganisationIsCalledBackOnItsHost(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	o := providersOpts()
	o.hostBase = orgBase
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		redirect := func() string {
			for _, p := range f.admB.do("GET", providersPath(f.tenB), nil).want(t, 200, "").body["providers"].([]any) {
				if p := p.(map[string]any); p["id"] == id {
					return p["oidc"].(map[string]any)["redirectUrl"].(string)
				}
			}
			t.Fatal("no such provider")
			return ""
		}
		if got, want := redirect(), "https://"+acmeHost+"/api/auth/oidc/acme-sso/callback"; got != want {
			t.Fatalf("the callback: %s, want %s", got, want)
		}
		// A sign-in started on the organisation's host asks the provider to come back there.
		r := a.on(acmeHost).do("GET", "/api/auth/oidc/acme-sso/start", nil)
		loc, _ := url.Parse(r.resp.Header.Get("Location"))
		if r.code != http.StatusSeeOther || loc == nil || loc.Query().Get("redirect_uri") != "https://"+acmeHost+"/api/auth/oidc/acme-sso/callback" {
			t.Fatalf("the sign-in's redirect_uri: %d %v", r.code, r.resp.Header)
		}
		// A host of its own, once proved, is where it is called back.
		key := verifyHost(t, a, f.admB, "docs.acme.example")
		if got, want := redirect(), "https://"+key+"/api/auth/oidc/acme-sso/callback"; got != want {
			t.Fatalf("after its own host: %s, want %s", got, want)
		}
		// The site's own providers keep the app's address.
		f.root.do("POST", "/api/admin/providers", idp.providerBody("site-sso", map[string]any{"enabled": true})).want(t, 201, "")
		for _, p := range f.root.do("GET", "/api/admin/providers", nil).want(t, 200, "").body["providers"].([]any) {
			if p := p.(map[string]any); p["slug"] == "site-sso" {
				if got := p["oidc"].(map[string]any)["redirectUrl"]; got != a.public+"/api/auth/oidc/site-sso/callback" {
					t.Fatalf("a site provider: %v", got)
				}
			}
		}
	})
}

func TestAnOwnHostIsMatchedByTheAppsPortOnly(t *testing.T) {
	t.Parallel()
	for _, port := range []string{"", ":8443"} {
		o := accOpts{hosts: true, public: "https://notes.example.test" + port}
		eachAccounts(t, o, func(t *testing.T, a *acc) {
			f := newTenFx(t, a)
			key := verifyHost(t, a, f.admB, "docs.acme.example")
			serves := func(host string) bool { return sessionOf(t, a.on(host))["host"] != nil }
			if !serves(key+port) || !serves(strings.ToUpper(key)+"."+port) {
				t.Errorf("the own host on the app's port (%q) is served", port)
			}
			wrong := ":9999"
			if port == "" {
				if !serves(key+":443") || !serves(key+":80") {
					t.Error("the default ports are no port")
				}
			} else if serves(key + ":443") {
				t.Error("another port than the app's")
			}
			if serves(key + wrong) {
				t.Errorf("port %s is nobody's", wrong)
			}
			// The address made for it carries the port the app has.
			want := "https://" + key + port
			if got := a.mgr.HookURL(context.Background(), f.admB.do("POST", "/api/spaces", map[string]any{"name": "D" + port}).want(t, 201, "").body["id"].(string), "h"); !strings.HasPrefix(got, want+"/") {
				t.Errorf("hook %s, want it on %s", got, want)
			}
		})
	}
}
