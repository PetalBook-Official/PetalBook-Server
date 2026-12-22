package api_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Agreeing again to changed terms (5.14, part 2, Core's docs/api.md "Agreeing
// again to changed terms"): a layer (the site, or an organisation) whose
// legal.version changes needs everyone it applies to to agree again; until they
// do, requests in that context answer 403 terms_required.

// setSiteVersion is the site's administrator changing the version; it then reads and agrees to it
// themselves (the administrator is one of everyone it applies to), unless the test says it will.
func (f *tenFx) setSiteVersion(t *testing.T, v string, extra ...map[string]any) result {
	t.Helper()
	r := f.setSiteVersionRaw(t, v, extra...)
	if r.code == 200 && v != "" {
		agree(f.root, "site", v).want(t, 200, "")
	}
	return r
}

func (f *tenFx) setSiteVersionRaw(t *testing.T, v string, extra ...map[string]any) result {
	t.Helper()
	body := map[string]any{"value": v}
	for _, e := range extra {
		for k, x := range e {
			body[k] = x
		}
	}
	return f.root.do("PUT", "/api/admin/settings/legal.version", body)
}

func (f *tenFx) setTenantVersion(t *testing.T, c *client, tenant, v string, extra ...map[string]any) result {
	t.Helper()
	body := map[string]any{"value": v}
	for _, e := range extra {
		for k, x := range e {
			body[k] = x
		}
	}
	return c.do("PUT", "/api/admin/tenants/"+tenant+"/settings/legal.version", body)
}

func mustTerms(t *testing.T, r result, layer, version string) {
	t.Helper()
	r.want(t, 403, "terms_required")
	if r.body["layer"] != layer || r.body["version"] != version {
		t.Fatalf("terms_required names the layer and version: %s", r.raw)
	}
	for _, k := range []string{"termsUrl", "privacyUrl"} {
		if _, ok := r.body[k].(string); !ok {
			t.Fatalf("terms_required carries %s: %s", k, r.raw)
		}
	}
}

func agree(c *client, layer, version string) result {
	return c.do("POST", "/api/account/terms", map[string]any{"layer": layer, "version": version})
}

// A change of the site's version blocks everyone, in every context, except
// the few things that let a person read, agree, leave or take their data;
// agreeing unblocks.
func TestTheSitesChangedTermsBlockEveryoneUntilTheyAgree(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("legal.termsUrl", "https://example.test/terms").want(t, 200, "")
		f.root.putSetting("legal.privacyUrl", "https://example.test/privacy").want(t, 200, "")
		// Before any version: nothing is asked.
		f.memB.do("GET", "/api/spaces", nil).want(t, 200, "")

		f.setSiteVersionRaw(t, "s1").want(t, 200, "")
		for name, c := range map[string]*client{"member of B": f.memB, "administrator of B": f.admB, "member of A": f.memA, "dual in A": f.dualA, "dual in B": f.dualB, "site administrator": f.root} {
			r := c.do("GET", "/api/spaces", nil)
			mustTerms(t, r, "site", "s1")
			if r.body["termsUrl"] != "https://example.test/terms" || r.body["privacyUrl"] != "https://example.test/privacy" {
				t.Fatalf("%s: the links: %s", name, r.raw)
			}
		}
		agree(f.root, "site", "s1").want(t, 200, "")
		// The allowance: reading one's account, agreeing, signing out.
		f.memB.do("GET", "/api/account", nil).want(t, 200, "")
		f.memB.do("GET", "/api/session", nil).want(t, 200, "")
		// Everything else is refused, an administration route included.
		mustTerms(t, f.admB.do("GET", "/api/admin/audit", nil), "site", "s1")
		mustTerms(t, f.memB.do("PATCH", "/api/account", map[string]any{"name": "New"}), "site", "s1")

		// A wrong version, an unknown layer and a layer that is not theirs.
		agree(f.memB, "site", "s0").want(t, 409, "conflict")
		agree(f.memB, "nonsense", "s1").want(t, 400, "invalid")
		agree(f.memB, f.tenA, "s1").want(t, 400, "invalid")

		r := agree(f.memB, "site", "s1").want(t, 200, "")
		if r.body["layer"] != "site" || r.body["version"] != "s1" {
			t.Fatal(r.raw)
		}
		f.memB.do("GET", "/api/spaces", nil).want(t, 200, "")
		// The others still wait.
		mustTerms(t, f.memA.do("GET", "/api/spaces", nil), "site", "s1")
		// Agreed once, a layer is one row, replaced on agreeing again.
		f.setSiteVersion(t, "s2").want(t, 200, "")
		mustTerms(t, f.memB.do("GET", "/api/spaces", nil), "site", "s2")
		agree(f.memB, "site", "s2").want(t, 200, "")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM terms_acceptances WHERE user_id = ? AND layer = 'site'`, f.userB); n != 1 {
			t.Fatalf("%d rows for the layer", n)
		}
		a.auth.FlushAudit(t.Context())
		if rows := f.root.audit(t, "terms_accepted"); len(rows) != 4 {
			t.Fatalf("terms_accepted: %v", rows)
		}
		// Clearing the version asks nothing.
		f.setSiteVersion(t, "").want(t, 200, "")
		f.memA.do("GET", "/api/spaces", nil).want(t, 200, "")
		// A version is at most 40 characters.
		f.setSiteVersion(t, strings.Repeat("v", 41)).want(t, 400, "invalid")
	})
}

// An organisation's terms block only that organisation's context: the person's
// own home and their other organisations go on. Only its members must agree.
func TestAnOrganisationsChangedTermsBlockOnlyItsContext(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.setTenantVersion(t, f.admB, f.tenB, "b1").want(t, 200, "")

		mustTerms(t, f.memB.do("GET", "/api/spaces", nil), f.tenB, "b1")
		mustTerms(t, f.admB.do("GET", "/api/spaces", nil), f.tenB, "b1")
		mustTerms(t, f.dualB.do("GET", "/api/spaces", nil), f.tenB, "b1")
		mustTerms(t, f.memB.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil), f.tenB, "b1")
		// Their other organisation and their own home go on; so do the other organisation's people.
		f.dualA.do("GET", "/api/spaces", nil).want(t, 200, "")
		f.dualB.do("GET", "/api/spaces", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		f.memA.do("GET", "/api/spaces", nil).want(t, 200, "")
		f.root.do("GET", "/api/spaces", nil).want(t, 200, "")
		// What reads the account is allowed in the blocked context.
		f.memB.do("GET", "/api/account", nil).want(t, 200, "")

		// Only a member agrees to it, and to the version in force.
		agree(f.memA, f.tenB, "b1").want(t, 400, "invalid")
		agree(f.memB, f.tenB, "old").want(t, 409, "conflict")
		agree(f.memB, f.tenB, "b1").want(t, 200, "")
		f.memB.do("GET", "/api/spaces", nil).want(t, 200, "")
		mustTerms(t, f.admB.do("GET", "/api/spaces", nil), f.tenB, "b1")

		// Changed again: asked again, in that context only.
		f.setTenantVersion(t, f.root, f.tenB, "b2").want(t, 200, "")
		mustTerms(t, f.memB.do("GET", "/api/spaces", nil), f.tenB, "b2")
		f.dualA.do("GET", "/api/spaces", nil).want(t, 200, "")
		// Both layers at once: the site's first.
		f.setSiteVersion(t, "s1").want(t, 200, "")
		mustTerms(t, f.memB.do("GET", "/api/spaces", nil), "site", "s1")
		agree(f.memB, "site", "s1").want(t, 200, "")
		mustTerms(t, f.memB.do("GET", "/api/spaces", nil), f.tenB, "b2")
		agree(f.memB, f.tenB, "b2").want(t, 200, "")
		f.memB.do("GET", "/api/spaces", nil).want(t, 200, "")
	})
}

// An API token and an MCP client are refused the same way: a machine cannot
// agree for a person.
func TestATokenAndMCPGetTheSameTermsRefusal(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		root := e.tm.owner
		a.setSetting(t, "legal.version", "s1")
		r := e.w.do("GET", "/api/spaces/"+e.sid+"/tree", nil)
		mustTerms(t, r, "site", "s1")
		// A token cannot agree.
		e.w.do("POST", "/api/account/terms", map[string]any{"layer": "site", "version": "s1"}).want(t, 403, "token_scope")
		res := e.w.tool("spaces_list", nil)
		if res.r.code != http.StatusForbidden {
			t.Fatalf("MCP: %d %s", res.r.code, res.r.raw)
		}
		mustTerms(t, res.r, "site", "s1")
		// The person agrees, in their own session, and the machine goes on.
		agree(root, "site", "s1").want(t, 200, "")
		e.w.do("GET", "/api/spaces/"+e.sid+"/tree", nil).want(t, 200, "")
		e.w.tool("spaces_list", nil).ok(t)
	})
}

// Registering records the versions in force: the person is not asked again at
// once, and is when the version changes.
func TestRegistrationRecordsTheVersionsInForce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		root.putSetting("legal.termsUrl", "https://example.test/terms").want(t, 200, "")
		root.putSetting("legal.version", "s1").want(t, 200, "")
		anon := a.newClient("")
		// The terms are asked for as before.
		reg(anon, map[string]any{"username": "tang", "acceptTerms": false}).want(t, 400, "terms_required")
		reg(anon, map[string]any{"username": "tang", "acceptTerms": true}).want(t, 202, "")
		tok := srv.Wait(1)[0].Token(t)
		anon.do("POST", "/api/register/confirm", map[string]any{"token": tok}).want(t, 201, "")
		anon.do("GET", "/api/spaces", nil).want(t, 200, "")
		var layer, version, url string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT layer, version, terms_url FROM terms_acceptances WHERE user_id = ?`, mustUserID(t, a, "tang")).Scan(&layer, &version, &url); err != nil {
			t.Fatal(err)
		}
		if layer != "site" || version != "s1" || url != "https://example.test/terms" {
			t.Fatalf("%q %q %q", layer, version, url)
		}
		agree(root, "site", "s1").want(t, 200, "")
		root.putSetting("legal.version", "s2").want(t, 200, "")
		mustTerms(t, anon.do("GET", "/api/spaces", nil), "site", "s2")
	})
}

// A version change tells everyone it applies to, once each, by a notice with no
// link that goes through the outbox, only when asked to.
func TestAVersionChangeCanTellEveryoneByMail(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		f := newTenFx(t, a)
		enableMail(t, f.root, srv)
		for _, u := range []string{"root", "adm-b", "mem-b", "mem-a", "adm-a", "dual"} {
			if _, err := a.st.Q().Exec(t.Context(), `UPDATE users SET email = ?, email_key = ?, email_verified = 1 WHERE username = ?`, u+"@example.test", u+"@example.test", u); err != nil {
				t.Fatal(err)
			}
		}
		// Without notify: nobody is mailed.
		f.setSiteVersion(t, "s1").want(t, 200, "")
		f.setSiteVersion(t, "s2", map[string]any{"notify": true}).want(t, 200, "")
		got := srv.Wait(6)
		seen := map[string]int{}
		for _, m := range got {
			seen[m.To]++
			if strings.Contains(m.Text+m.HTML, "http") {
				t.Fatalf("the notice carries a link: %q", m.Text)
			}
		}
		for _, u := range []string{"root", "adm-b", "mem-b", "mem-a", "adm-a", "dual"} {
			if seen[u+"@example.test"] != 1 {
				t.Fatalf("%s was told %d times: %v", u, seen[u+"@example.test"], seen)
			}
		}
		// An organisation's change tells its members only.
		n := len(srv.Messages())
		f.setTenantVersion(t, f.root, f.tenB, "b1", map[string]any{"notify": true}).want(t, 200, "")
		got = srv.Wait(n + 3)
		told := map[string]bool{}
		for _, m := range got[n:] {
			told[m.To] = true
		}
		if len(told) != 3 || !told["adm-b@example.test"] || !told["mem-b@example.test"] || !told["dual@example.test"] {
			t.Fatalf("the organisation's change told %v", told)
		}
	})
}

// GET /api/admin/terms: the layer's version and how many have agreed to it.
func TestTheCountsOfWhoHasAgreed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		r := f.admB.do("GET", "/api/admin/terms", nil).want(t, 200, "")
		if r.body["version"] != "" || r.body["accepted"] != float64(0) || r.body["pending"] != float64(0) {
			t.Fatalf("no version: %s", r.raw)
		}
		f.setTenantVersion(t, f.admB, f.tenB, "b1").want(t, 200, "")
		// The administrator is one of the people it applies to.
		mustTerms(t, f.admB.do("GET", "/api/admin/terms", nil), f.tenB, "b1")
		agree(f.admB, f.tenB, "b1").want(t, 200, "")
		r = f.admB.do("GET", "/api/admin/terms", nil).want(t, 200, "")
		if r.body["version"] != "b1" || r.body["accepted"] != float64(1) || r.body["pending"] != float64(2) {
			t.Fatalf("B has adm-b, mem-b and dual: %s", r.raw)
		}
		agree(f.memB, f.tenB, "b1").want(t, 200, "")
		r = f.admB.do("GET", "/api/admin/terms", nil).want(t, 200, "")
		if r.body["accepted"] != float64(2) || r.body["pending"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		// Another organisation's administrator sees that organisation's.
		if r := f.admA.do("GET", "/api/admin/terms", nil).want(t, 200, ""); r.body["version"] != "" {
			t.Fatal(r.raw)
		}
		// The site's layer for the site's administrator.
		f.setSiteVersion(t, "s1").want(t, 200, "")
		r = f.root.do("GET", "/api/admin/terms", nil).want(t, 200, "")
		if r.body["version"] != "s1" || r.body["accepted"] != float64(1) || r.body["pending"] != float64(5) {
			t.Fatal(r.raw)
		}
		// A member is not an administrator.
		f.memB.do("GET", "/api/admin/terms", nil).want(t, 403, "")
	})
}

// A session on an organisation's own host is scoped to it and meets that
// organisation's terms (and the site's) there.
func TestAScopedSessionOnAnOrganisationsHostMeetsItsTerms(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.setTenantVersion(t, f.admB, f.tenB, "b1").want(t, 200, "")
		c := a.signedInOn(t, acmeHost, "dual")
		mustTerms(t, c.do("GET", "/api/spaces", nil), f.tenB, "b1")
		agree(c, f.tenB, "b1").want(t, 200, "")
		c.do("GET", "/api/spaces", nil).want(t, 200, "")
		// On the app's host the same person is not asked for the organisation's terms in their other context.
		app := a.signedInOn(t, "", "dual")
		app.do("GET", "/api/spaces", nil, tenantHeader, f.tenA).want(t, 200, "")
		f.setSiteVersion(t, "s1").want(t, 200, "")
		mustTerms(t, c.do("GET", "/api/spaces", nil), "site", "s1")
		agree(c, "site", "s1").want(t, 200, "")
		c.do("GET", "/api/spaces", nil).want(t, 200, "")
	})
}

// The check costs no query on a request: the versions in force are in memory
// and the person's agreements are read when their session is loaded. With the
// table gone after the session is warm, requests are answered as before.
func TestTheTermsCheckAsksTheDatabaseNothingPerRequest(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.setSiteVersion(t, "s1").want(t, 200, "")
		agree(f.memB, "site", "s1").want(t, 200, "")
		f.memB.do("GET", "/api/spaces", nil).want(t, 200, "") // warm
		mustTerms(t, f.memA.do("GET", "/api/spaces", nil), "site", "s1")
		if _, err := a.st.Q().Exec(t.Context(), `ALTER TABLE terms_acceptances RENAME TO terms_acceptances_away`); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			f.memB.do("GET", "/api/spaces", nil).want(t, 200, "")
			mustTerms(t, f.memA.do("GET", "/api/spaces", nil), "site", "s1")
		}
	})
}

// The notice of changed terms is kept across a restart: where it has got to is
// in the database, and the serving process goes on from there when it starts.
func TestAnInterruptedTermsNoticeGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		f := newTenFx(t, a)
		enableMail(t, f.root, srv)
		var ids []string
		for _, u := range []string{"root", "adm-b", "mem-b", "mem-a", "adm-a", "dual"} {
			if _, err := a.st.Q().Exec(t.Context(), `UPDATE users SET email = ?, email_key = ?, email_verified = 1 WHERE username = ?`, u+"@example.test", u+"@example.test", u); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, mustUserID(t, a, u))
		}
		f.setSiteVersion(t, "s1").want(t, 200, "")
		slices.Sort(ids)
		// The server stopped after the first two were told: the row says where it was.
		if err := store.StartTermsNotice(t.Context(), a.st.Q(), "site", "s1", "g1", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.AdvanceTermsNotice(t.Context(), a.st.Q(), "site", "g1", ids[1]); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if err := a.auth.RestoreMail(t.Context()); err != nil {
			t.Fatal(err)
		}
		srv.Wait(4)
		// It ends: nothing is left to resume (and so nothing can be sent twice).
		for end := time.Now().Add(5 * time.Second); rowCount(t, a, `SELECT COUNT(*) FROM terms_notices`) != 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the notice did not end")
			}
		}
		time.Sleep(100 * time.Millisecond)
		told := map[string]int{}
		for _, m := range srv.Messages() {
			told[m.To]++
		}
		if len(told) != 4 {
			t.Fatalf("the four left were told: %v", told)
		}
		for who, n := range told {
			if n != 1 {
				t.Fatalf("%s was told %d times", who, n)
			}
		}
		for _, id := range ids[:2] {
			var email string
			if err := a.st.Q().QueryRow(t.Context(), `SELECT email FROM users WHERE id = ?`, id).Scan(&email); err != nil {
				t.Fatal(err)
			}
			if told[email] != 0 {
				t.Fatalf("%s was told before the restart", email)
			}
		}
	})
}

// A notice stops when the layer's version is no longer the one it is about:
// the version changed again, and the notice of the new one (if asked for) is its own.
func TestATermsNoticeEndsWhenTheVersionChanged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		f := newTenFx(t, a)
		enableMail(t, f.root, srv)
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE users SET email = username || '@example.test', email_key = username || '@example.test', email_verified = 1`); err != nil {
			t.Fatal(err)
		}
		f.setSiteVersion(t, "s2").want(t, 200, "")
		if err := store.StartTermsNotice(t.Context(), a.st.Q(), "site", "s1", "old", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if err := a.auth.RestoreMail(t.Context()); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(5 * time.Second); rowCount(t, a, `SELECT COUNT(*) FROM terms_notices`) != 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the notice did not end")
			}
		}
		time.Sleep(100 * time.Millisecond)
		if n := len(srv.Messages()); n != 0 {
			t.Fatalf("%d messages about a version that is gone", n)
		}
		// A start again replaces the one running: its place is its own.
		if err := store.StartTermsNotice(t.Context(), a.st.Q(), "site", "s2", "g1", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.StartTermsNotice(t.Context(), a.st.Q(), "site", "s2", "g2", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.AdvanceTermsNotice(t.Context(), a.st.Q(), "site", "g1", "ZZZ"); err != nil || ok {
			t.Fatalf("the replaced start moved the notice: %v %v", ok, err)
		}
	})
}
