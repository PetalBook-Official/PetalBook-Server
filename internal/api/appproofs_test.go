package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// An app whose sign-in came from an organization's single sign-on by the rule of its
// domains reaches that organization, as a browser with such a session does, and nothing
// else of the person: neither with its credential nor in its page.
func TestAScopedSignInInAnApp(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	o := providersOpts()
	o.oauth = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		home := f.signInAs(t, "vera").personalSpace()
		in := func() *app {
			c := a.beginApp(t, phoneApp())
			if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" {
				t.Fatal(loc)
			}
			return appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		}
		p := in()
		team := f.admB.do("POST", "/api/spaces", obj{"name": "Acme's"}).want(t, 201, "").body["id"].(string)
		f.admB.do("POST", "/api/spaces/"+team+"/members", obj{"username": "vera", "role": "editor"}).want(t, 201, "")

		if u := p.ask("GET", "/api/session", nil).want(t, 200, "").body["user"].(obj); u["scoped"] != f.tenB || u["email"] != "" {
			t.Fatalf("%v", u)
		}
		l := p.ask("GET", "/api/app/copies", nil).want(t, 200, "").body["copies"].([]any)
		if len(l) != 1 || l[0].(obj)["id"] != team {
			t.Fatalf("%v", l)
		}
		p.keep(home).want(t, 403, "session_scoped")
		p.send("GET", "/api/app/spaces/"+home+"/changes", "", nil).want(t, 403, "session_scoped")
		p.keep(team).want(t, 200, "")
		if h := p.headOf(team, 0); h["state"] != "ok" {
			t.Fatalf("%v", h)
		}

		page := p.pageOf(t)
		page.do("GET", "/api/account", nil).want(t, 403, "session_scoped")
		page.do("GET", "/api/spaces/"+home+"/tree", nil).want(t, 403, "session_scoped")
		page.do("GET", "/api/spaces/"+team+"/tree", nil).want(t, 200, "")

		// The organization that made it takes it back with a suspension by its directory.
		if _, err := a.auth.SCIMSuspend(context.Background(), f.tenB, vera); err != nil {
			t.Fatal(err)
		}
		if page.do("GET", "/api/session", nil).user() != nil {
			t.Error("the page is still signed in")
		}
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
	})
}

// What is verified in the page of an app is verified for the app, whose credential could
// not verify anything itself, and holds as it does in a browser's session.
func TestWhatThePageProvesTheDeviceHasProved(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	o := providersOpts()
	o.oauth = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		p := a.signInApp(t, "duo")
		page := p.pageOf(t)
		p.keep(f.spaceB).want(t, 403, "tenant_sso_required")
		page.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		a.clock.Advance(time.Second)
		second := p.pageOf(t)
		if loc := f.verifySSO(t, page, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		p.keep(f.spaceB).want(t, 200, "")
		for _, c := range []*client{page, second} {
			c.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
		}
		p.renew(t)
		p.keep(f.spaceB).want(t, 200, "")
		p.pageOf(t).do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")

		// Leaving the organization takes the proof from the device too: a membership made
		// again starts with none.
		if err := a.auth.RemoveMember(context.Background(), f.tenB, f.duoID, true); err != nil {
			t.Fatal(err)
		}
		f.join(t, f.tenB, f.duoID, "member")
		page = p.pageOf(t)
		if _, v := verifyOf(t, page, f.tenB); v["code"] != "tenant_sso_required" {
			t.Fatalf("the page has the proof still: %v", v)
		}
		for _, m := range p.ask("GET", "/api/session", nil).want(t, 200, "").body["user"].(obj)["tenants"].([]any) {
			if m := m.(obj); m["id"] == f.tenB && m["verify"] == nil {
				t.Fatalf("the device has the proof still: %v", m)
			}
		}

		// The provider the person signed in through is deleted: so is the sign-in.
		f.identity(t, f.own, "duo", "sub-alice") // leaving took the link too
		c := a.beginApp(t, phoneApp())
		if loc := idp.signIn2(t, c, "acme-sso", "alice", nil); loc != "/" {
			t.Fatal(loc)
		}
		q := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		theirs := q.pageOf(t)
		theirs.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		if err := a.auth.DeleteProvider(context.Background(), "", "", f.own, true); err != nil {
			t.Fatal(err)
		}
		signedOut(t, theirs, "signed_out_elsewhere")
		q.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked")
		wantRefused(t, q.refreshWith(q.refresh), "device_signed_out", "keep")
		p.renew(t)
	})
}
