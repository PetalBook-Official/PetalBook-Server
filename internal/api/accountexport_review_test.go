package api_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// What the account data holds of an organisation the session has not proved itself to, and the rest of
// the rules of the account data that follow from the gates, the day's limit and the kinds of rows.

func (f *proofFx) accountZip(t *testing.T, c *client) map[string]string {
	t.Helper()
	home := store.DefaultTenantID
	c.headers[tenantHeader] = home
	r := c.do("POST", "/api/account/export", map[string]any{}, tenantHeader, home).want(t, 202, "")
	id := jobIDOf(r)
	if done := waitMine(t, c, id); done["state"] != "ready" {
		t.Fatalf("%v", done)
	}
	waitPurges(t, f.a) // its log row too: a caller that moves the clock must not date it later
	return unzipped(t, []byte(c.do("GET", "/api/exports/"+id+"/download", nil, tenantHeader, home).want(t, 200, "").raw))
}

type acctOrgs struct {
	Orgs []map[string]any `json:"organizations"`
}

func orgBySlug(t *testing.T, files map[string]string, slug string) map[string]any {
	t.Helper()
	var m acctOrgs
	if err := json.Unmarshal([]byte(files["memberships.json"]), &m); err != nil {
		t.Fatal(err)
	}
	for _, o := range m.Orgs {
		if o["slug"] == slug {
			return o
		}
	}
	return nil
}

func TestAccountDataLeavesOutAnOrganisationTheSessionHasNotProvedItselfTo(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	for _, why := range []string{"sign_in_required", "disabled"} {
		eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
			f := newProofFx(t, a, idp)
			ctx := context.Background()
			f.identity(t, f.own, "duo", "sub-alice")
			const mark = "ZZORGBNOTE"
			if err := store.NotifyUserIn(ctx, a.st.Q(), f.tenB, f.duoID, store.NotifyAccountChanged, "", map[string]any{"what": mark + " colleague Erin"}, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
			if err := store.NotifyUserIn(ctx, a.st.Q(), f.tenC, f.duoID, store.NotifyAccountChanged, "", map[string]any{"what": "ZZORGCNOTE"}, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
			g := gid(f.admB.do("POST", "/api/admin/groups", map[string]any{"name": "ZZGROUPB", "source": "local"}).want(t, 201, ""))
			f.admB.do("POST", "/api/admin/groups/"+g+"/members", map[string]any{"userIds": []string{f.duoID}}).want(t, 200, "")
			var nameB string
			if err := a.st.Q().QueryRow(ctx, `SELECT name FROM tenants WHERE id = ?`, f.tenB).Scan(&nameB); err != nil || nameB == "" {
				t.Fatalf("%q %v", nameB, err)
			}
			if why == "disabled" {
				f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
			} else {
				f.ssoOnly(t, f.admB, f.tenB, true)
			}
			duo := f.signIn(t, "duo")
			files := f.accountZip(t, duo)

			stub := orgBySlug(t, files, "acme")
			if stub == nil || len(stub) != 3 || stub["included"] != false || stub["reason"] != why {
				t.Fatalf("the stub of the organisation: %v\n%s", stub, files["memberships.json"])
			}
			for name, body := range files {
				for _, bad := range []string{nameB, "Space B", f.spaceB, mark, "ZZGROUPB"} {
					if name != "README.txt" && strings.Contains(body, bad) {
						t.Fatalf("%s holds %q of an organisation the session has not proved itself to:\n%s", name, bad, body)
					}
				}
			}
			// The other organisation, which asks for nothing, is there whole.
			c := orgBySlug(t, files, "beta")
			if c == nil || c["included"] == false || c["name"] == nil || !strings.Contains(files["memberships.json"], "Space C") || !strings.Contains(files["notifications.json"], "ZZORGCNOTE") {
				t.Fatalf("the open organisation: %v\n%s", c, files["memberships.json"])
			}
			if !strings.Contains(files["README.txt"], "sign in to that") || !strings.Contains(files["README.txt"], `"included": false`) || !strings.Contains(files["README.txt"], "登录") {
				t.Fatalf("the README does not say how to include it:\n%s", files["README.txt"])
			}
		})
	}
}

// A session that has been through the organisation's own single sign-on has it whole.
func TestAccountDataHoldsAnOrganisationOnceTheSessionHasProvedItself(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		f.verifySSO(t, duo, "acme-sso", "alice", f.tenB)
		files := f.accountZip(t, duo)
		o := orgBySlug(t, files, "acme")
		if o == nil || o["included"] == false || o["name"] == nil || !strings.Contains(files["memberships.json"], "Space B") {
			t.Fatalf("%v\n%s", o, files["memberships.json"])
		}
	})
}

// The day's limit counts the exports that were made, and only them.
func TestAccountDataAFailedOneDoesNotCountForTheDay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		// One that failed, the server's room among the causes: it frees the limit at once.
		a.insertAccountExport(t, f.userAdmA(t, a), "failed", a.clock.Now())
		a.auth.FlushAudit(context.Background())
		f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 202, "")
	})
}

func TestAccountDataOneCancelledWhileItWaitedDoesNotCountForTheDay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		q := a.insertAccountExport(t, f.userAdmA(t, a), "queued", a.clock.Now())
		f.admA.do("DELETE", "/api/exports/"+q, nil).want(t, 204, "")
		a.auth.FlushAudit(context.Background())
		f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 202, "")
	})
}

func TestAccountDataTheDayCountsFromTheLastOneThatWasMadeWhateverElseWasExported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		id := jobIDOf(f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 202, ""))
		waitMine(t, f.admA, id)
		waitPurges(t, a) // the row the day counts from is written, with the clock not yet moved
		f.admA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		a.auth.FlushAudit(context.Background())
		f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 429, "account_export_limit")
		// Twenty-five other exports (each writes its own export_created) do not push it out of the window.
		for i := 0; i < 25; i++ {
			a.clock.Advance(time.Second)
			f.admA.do("GET", f.base+"/export?folder=Docs&format=md", nil)
		}
		a.auth.FlushAudit(context.Background())
		f.admA.reverify(t)
		f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 429, "account_export_limit")
		// A day later it is allowed again.
		a.clock.Advance(24 * time.Hour)
		f.admA.reverify(t)
		f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 202, "")
	})
}

// Who made a row: no one signed in (a stranger's request about the account) shows no address; another account is
// not an administrator; only the person's own rows keep the address and the browser.
func TestAccountDataSaysWhoMadeEachSignInRow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		root := mustUserID(t, a, "root")
		a.auditRow(t, "password_reset_requested", "security", "", f.userX, "198.51.100.250", `{"ua":"STRANGER-AGENT"}`)
		a.auditRow(t, "login", "signins", f.userX, f.userX, "203.0.113.77", `{"method":"password","ua":"MY-AGENT"}`)
		a.auditRow(t, "sessions_ended_by_admin", "security", root, f.userX, "198.51.100.251", `{}`)
		a.auditRow(t, "passkey_removed", "security", f.userA, f.userX, "198.51.100.252", `{"ua":"OTHER-AGENT"}`)
		_, files := f.make(t)
		var si struct {
			Events []map[string]any `json:"events"`
		}
		if err := json.Unmarshal([]byte(files["sign-ins.json"]), &si); err != nil {
			t.Fatal(err)
		}
		by := map[string]map[string]any{}
		for _, e := range si.Events {
			by[e["event"].(string)+"/"+toJSON(e["time"])] = e
			by[e["event"].(string)] = e
		}
		none, own, admin, other := by["password_reset_requested"], by["login"], by["sessions_ended_by_admin"], by["passkey_removed"]
		if none == nil || none["by"] != "no one signed in" || none["ip"] != nil || none["userAgent"] != nil {
			t.Fatalf("no actor: %v", none)
		}
		if own == nil || own["by"] != "you" {
			t.Fatalf("own: %v", own)
		}
		var mine map[string]any
		for _, e := range si.Events {
			if e["event"] == "login" && e["ip"] == "203.0.113.77" {
				mine = e
			}
		}
		if mine == nil || mine["by"] != "you" || mine["userAgent"] != "MY-AGENT" {
			t.Fatalf("the person's own row keeps the address and browser: %v", mine)
		}
		if admin == nil || admin["by"] != "someone else (an administrator)" || admin["ip"] != nil {
			t.Fatalf("administrator: %v", admin)
		}
		if other == nil || other["by"] != "another account" || other["ip"] != nil || other["userAgent"] != nil {
			t.Fatalf("another account: %v", other)
		}
		for _, bad := range []string{"198.51.100.250", "198.51.100.251", "198.51.100.252", "STRANGER-AGENT", "OTHER-AGENT"} {
			if strings.Contains(files["sign-ins.json"], bad) {
				t.Fatalf("holds %q:\n%s", bad, files["sign-ins.json"])
			}
		}
	})
}

func TestAccountDataListsOnlySessionsThatAreOpen(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		now := a.clock.Now().UnixMilli()
		a.exec(t, `INSERT INTO sessions(id, user_id, created, last_used, held, user_agent, method) VALUES ('s-held', ?, ?, ?, ?, 'ZZHELDAGENT', 'password')`, f.userX, now, now, now)
		a.exec(t, `INSERT INTO sessions(id, user_id, created, last_used, held, user_agent, method) VALUES ('s-old', ?, 1, 1, 0, 'ZZOLDAGENT', 'password')`, f.userX)
		_, files := f.make(t)
		for _, bad := range []string{"ZZHELDAGENT", "ZZOLDAGENT"} {
			if strings.Contains(files["sign-ins.json"], bad) {
				t.Fatalf("a session that is not open is listed (%s):\n%s", bad, files["sign-ins.json"])
			}
		}
		if !strings.Contains(files["sign-ins.json"], `"openSessions"`) {
			t.Fatal(files["sign-ins.json"])
		}
	})
}

func TestAccountDataNamesTheProviderSubjectAndHasAWorkingExportLink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		_, files := f.make(t)
		if !strings.Contains(files["README.txt"], "subject") || !strings.Contains(files["README.txt"], "settings/import?space=") {
			t.Fatalf("the README: %s", files["README.txt"])
		}
		want := "/settings/import?space=" + f.spaceA + "#space-export-title"
		if !strings.Contains(files["memberships.json"], `"exportLink": "`+want+`"`) {
			t.Fatalf("export link: %s", files["memberships.json"])
		}
	})
}

func TestAccountDataFilesGoWhenThePersonIsPurged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.memA.reverify(t)
		id := jobIDOf(f.memA.do("POST", "/api/account/export", map[string]any{}).want(t, 202, ""))
		waitMine(t, f.memA, id)
		if _, err := os.Stat(a.exportFileOf(id)); err != nil {
			t.Fatal(err)
		}
		uid := mustUserID(t, a, "mem-a")
		f.root.reverify(t)
		item := f.root.do("DELETE", "/api/users/"+uid, map[string]any{}).want(t, 200, "").body["id"].(string)
		tok := confirmFor(t, f.root, "purge", "items", item)
		f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		if _, err := os.Stat(a.exportFileOf(id)); !os.IsNotExist(err) {
			t.Fatalf("the zip is still there: %v", err)
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM jobs WHERE made_by = '`+uid+`'`); n != 0 {
			t.Fatalf("%d jobs of the purged person", n)
		}
	})
}

// What the exports list says of the day, for the page to hold its button and say for how long.
func TestAccountDataTheListSaysWhenItMayBeAskedForAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		lim := func() map[string]any {
			return f.admA.do("GET", "/api/exports", nil).want(t, 200, "").body["limits"].(map[string]any)
		}
		if lim()["accountNextAllowed"] != "" {
			t.Fatalf("%v", lim())
		}
		f.admA.reverify(t)
		id := jobIDOf(f.admA.do("POST", "/api/account/export", map[string]any{}).want(t, 202, ""))
		waitMine(t, f.admA, id)
		f.admA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		a.auth.FlushAudit(context.Background())
		at, err := time.Parse(time.RFC3339, lim()["accountNextAllowed"].(string))
		if err != nil || at.Sub(a.clock.Now()) < 23*time.Hour || at.Sub(a.clock.Now()) > 24*time.Hour {
			t.Fatalf("%v %v", lim(), err)
		}
		// Another person's day is their own.
		if f.memA.do("GET", "/api/exports", nil).want(t, 200, "").body["limits"].(map[string]any)["accountNextAllowed"] != "" {
			t.Fatal("another person's day")
		}
	})
}
