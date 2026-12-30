package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A person's account data, made as a job (Core's docs/api.md, "Download my account data").

// acctFx is the fixture of the tests below: adm-a (the person whose data it is, an owner of Space A), and
// mem-a, a second person with a row of every kind the data reads, each carrying a marker that must never appear.
type acctFx struct {
	*myExFx
	userX string // adm-a
	creds map[string]string
}

const otherMark = "ZZOTHERPERSONMARK"

func (a *acc) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := a.st.Q().Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (a *acc) auditRow(t *testing.T, kind, category, actor, user, ip, detail string) {
	t.Helper()
	at := a.clock.Now()
	if err := store.InsertAudit(context.Background(), a.st.Q(), []store.AuditRow{{ID: store.NewAuditID(at), At: at, Kind: kind, Category: category, Actor: actor, UserID: user, Username: "typed-" + user, IP: ip, Detail: detail}}); err != nil {
		t.Fatal(err)
	}
}

func newAcctFx(t *testing.T, a *acc) *acctFx {
	t.Helper()
	ctx := context.Background()
	f := &acctFx{myExFx: newMyExFx(t, a), creds: map[string]string{}}
	f.userX = f.userAdmA(t, a)
	now := a.clock.Now()
	// A provider, shared by the links below.
	a.exec(t, `INSERT INTO providers(id, owner, slug, kind, class, name, created, updated) VALUES ('prov1', 'site', 'acme-id', 'oidc', 'social', 'Acme ID', ?, ?)`, now.UnixMilli(), now.UnixMilli())

	// The person's own: a passkey, a token, a linked account, a notification, sign-in rows, an address.
	f.creds["passkeyKey"] = "PASSKEY-PUBLIC-KEY-OF-X"
	f.creds["passkeyID"] = "PASSKEY-CRED-ID-OF-X"
	if _, err := store.SignInAppDevice(ctx, a.st.Q(), &store.AppDevice{ID: "dev-x", UserID: f.userX, Platform: "ios", OS: "ios", Name: "Phone of X", Created: now, SignedIn: now, LastSeen: now, RefreshHash: "refresh-of-x"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutOfflineCopy(ctx, a.st.Q(), store.OfflineCopy{UserID: f.userX, SpaceID: f.spaceA, Install: "install-0001", TenantID: f.tenA, Kind: "app", Credential: "dev-x", DeviceName: "Phone of X"}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertPasskey(ctx, a.st.Q(), store.PasskeyRow{ID: "pk-x", UserID: f.userX, CredentialID: f.creds["passkeyID"], Credential: f.creds["passkeyKey"], Name: "Laptop key", Created: now, LastUsed: now}); err != nil {
		t.Fatal(err)
	}
	_, secret := mkToken(t, f.admA, "write", nil, f.spaceA)
	f.creds["token"] = secret
	if err := store.InsertLink(ctx, a.st.Q(), store.Link{ID: "lk-x", ProviderID: "prov1", UserID: f.userX, Subject: "sub-of-x", Login: "x-login", SignIn: true, Created: now}); err != nil {
		t.Fatal(err)
	}
	f.creds["sealedAccess"], f.creds["sealedRefresh"] = "SEALED-ACCESS-OF-X", "SEALED-REFRESH-OF-X"
	a.exec(t, `UPDATE linked_accounts SET access_enc = ?, refresh_enc = ? WHERE id = 'lk-x'`, f.creds["sealedAccess"], f.creds["sealedRefresh"])
	if err := store.NotifyUser(ctx, a.st.Q(), f.userX, store.NotifyAccountChanged, "", map[string]any{"what": "mine"}, now); err != nil {
		t.Fatal(err)
	}
	a.auditRow(t, "login", "signins", f.userX, f.userX, "203.0.113.5", `{"method":"password","secret":"NOT-WHITELISTED"}`)
	a.auditRow(t, "login_failed", "security", "", f.userX, "203.0.113.6", `{"method":"password","reason":"bad_password"}`)
	a.auditRow(t, "password_set_by_admin", "security", f.userA, f.userX, "198.18.0.9", `{"by":"mem-a"}`)
	// Rows about something else, or of another category: not in the sign-in records.
	a.auditRow(t, "page_read", "reads", f.userX, f.userX, "203.0.113.5", `{}`)
	a.auditRow(t, "export_created", "data", f.userX, f.userX, "203.0.113.5", `{"scope":"space"}`)

	// Another person, with a row of every kind: all carry the marker.
	if err := store.InsertPasskey(ctx, a.st.Q(), store.PasskeyRow{ID: "pk-o", UserID: f.userA, CredentialID: otherMark + "-cred", Credential: otherMark + "-key", Name: otherMark + " passkey", Created: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddEmail(ctx, a.st.Q(), f.userA, strings.ToLower(otherMark)+"@example.test", true, "", false, now); err != nil {
		t.Fatal(err)
	}
	mkOther := f.memA.do("POST", "/api/account/tokens", map[string]any{"name": otherMark + " token", "access": "read", "spaces": []string{f.spaceA}})
	mkOther.want(t, 201, "")
	f.creds["otherToken"] = mkOther.body["secret"].(string)
	if err := store.InsertLink(ctx, a.st.Q(), store.Link{ID: "lk-o", ProviderID: "prov1", UserID: f.userA, Subject: otherMark + "-sub", Login: otherMark + "-login", Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.NotifyUser(ctx, a.st.Q(), f.userA, store.NotifyAccountChanged, "", map[string]any{"what": otherMark}, now); err != nil {
		t.Fatal(err)
	}
	a.exec(t, `UPDATE sessions SET user_agent = ? WHERE user_id = ?`, otherMark+"-agent", f.userA)
	a.auditRow(t, "login", "signins", f.userA, f.userA, "192.0.2.77", `{"method":"password","provider":"`+otherMark+`"}`)
	a.auditRow(t, "login_failed", "security", "", f.userA, "192.0.2.78", `{"reason":"`+otherMark+`"}`)
	a.auditRow(t, "passkey_added", "security", f.userB, f.userB, "192.0.2.79", `{"name":"`+otherMark+`"}`)
	return f
}

func (f *acctFx) ask(t *testing.T) result { return f.admA.do("POST", "/api/account/export", nil) }

func (f *acctFx) make(t *testing.T) (string, map[string]string) {
	t.Helper()
	f.admA.reverify(t)
	id := jobIDOf(f.ask(t).want(t, 202, ""))
	if done := waitMine(t, f.admA, id); done["state"] != "ready" {
		t.Fatalf("%v", done)
	}
	dl := f.admA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
	return id, unzipped(t, []byte(dl.raw))
}

func TestAccountDataIsMadeAsAJobAndHoldsTheFiles(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		// A session that is not fresh is asked to verify again, before anything is made.
		stale(a)
		wantReverify(t, f.ask(t))
		f.admA.reverify(t)
		r := f.ask(t).want(t, 202, "")
		job := r.body["job"].(map[string]any)
		id := job["id"].(string)
		if job["state"] != "queued" || job["kind"] != "account" || job["format"] != "account" || job["folder"] != "" || job["space"].(map[string]any)["id"] != "" {
			t.Fatalf("%v", job)
		}
		done := waitMine(t, f.admA, id)
		if done["state"] != "ready" || done["kind"] != "account" || done["bytes"].(float64) <= 0 || done["expires"] == "" {
			t.Fatalf("%v", done)
		}
		list := f.admA.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)
		if len(list) != 1 || list[0].(map[string]any)["kind"] != "account" {
			t.Fatalf("%v", list)
		}
		dl := f.admA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
		if cd := dl.resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "petalbook-account-data.zip") || dl.resp.Header.Get("Content-Type") != "application/zip" {
			t.Fatalf("headers: %q", cd)
		}
		files := unzipped(t, []byte(dl.raw))
		for _, name := range []string{"account.json", "memberships.json", "notifications.json", "sign-ins.json", "todos.json", "blocks.json", "README.txt"} {
			if _, ok := files[name]; !ok {
				t.Fatalf("no %s in %v", name, files)
			}
		}
		if len(files) != 7 {
			t.Fatalf("files: %v", files)
		}
		if !strings.Contains(files["README.txt"], "English") || !strings.Contains(files["README.txt"], "中文") || !strings.Contains(files["README.txt"], "Export each space") {
			t.Fatalf("README: %s", files["README.txt"])
		}
		parse := func(name string) map[string]any {
			var v map[string]any
			if err := json.Unmarshal([]byte(files[name]), &v); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return v
		}

		acct := parse("account.json")
		p := acct["profile"].(map[string]any)
		if p["username"] != "adm-a" || p["id"] != f.userX || p["name"] != "Admin A" || acct["created"] == "" {
			t.Fatalf("profile: %v", p)
		}
		if len(acct["emails"].([]any)) < 0 || acct["preferences"] == nil {
			t.Fatalf("%v", acct)
		}
		links := acct["linkedAccounts"].([]any)
		if len(links) != 1 || links[0].(map[string]any)["provider"] != "Acme ID" || links[0].(map[string]any)["subject"] != "sub-of-x" {
			t.Fatalf("links: %v", links)
		}
		keys := acct["passkeys"].([]any)
		if len(keys) != 1 || keys[0].(map[string]any)["name"] != "Laptop key" {
			t.Fatalf("passkeys: %v", keys)
		}
		toks := acct["apiTokens"].([]any)
		if len(toks) != 1 || toks[0].(map[string]any)["name"] != "script" || toks[0].(map[string]any)["access"] != "write" || toks[0].(map[string]any)["spaces"].([]any)[0] != f.spaceA {
			t.Fatalf("tokens: %v", toks)
		}
		devices, copies := acct["devices"].([]any), acct["offlineCopies"].([]any)
		if len(devices) != 1 || devices[0].(map[string]any)["name"] != "Phone of X" || len(copies) != 1 || copies[0].(map[string]any)["space"] != f.spaceA || strings.Contains(files["account.json"], "refresh-of-x") {
			t.Fatalf("devices: %v, copies: %v", devices, copies)
		}

		mem := parse("memberships.json")
		orgs := mem["organizations"].([]any)
		if len(orgs) != 1 || orgs[0].(map[string]any)["slug"] != "globex" || orgs[0].(map[string]any)["role"] != "admin" {
			t.Fatalf("organizations: %v", orgs)
		}
		var owned map[string]any
		for _, s := range mem["spaces"].([]any) {
			if s.(map[string]any)["id"] == f.spaceA {
				owned = s.(map[string]any)
			}
		}
		if owned == nil || owned["owner"] != true || owned["role"] != "owner" || owned["exportLink"] != "/settings/import?space="+f.spaceA+"#space-export-title" {
			t.Fatalf("the owned space: %v", mem["spaces"])
		}

		notes := parse("notifications.json")["notifications"].([]any)
		var mine bool
		for _, n := range notes {
			mine = mine || n.(map[string]any)["kind"] == "account_changed" && strings.Contains(toJSON(n), "mine")
		}
		if !mine {
			t.Fatalf("notifications: %v", notes)
		}

		si := parse("sign-ins.json")
		kinds := map[string]map[string]any{}
		for _, e := range si["events"].([]any) {
			ev := e.(map[string]any)
			// The sign-ins this test makes are in the records too; the ones it wrote have their own addresses.
			if ip, _ := ev["ip"].(string); ip != "198.51.100.7" {
				kinds[ev["event"].(string)] = ev
			}
		}
		if real := kinds["login"]; real == nil {
			t.Fatalf("no login: %s", files["sign-ins.json"])
		}
		login, failed, byAdmin := kinds["login"], kinds["login_failed"], kinds["password_set_by_admin"]
		if login == nil || login["method"] != "password" || login["outcome"] != "ok" || login["ip"] != "203.0.113.5" || login["by"] != "you" {
			t.Fatalf("login: %v", login)
		}
		if failed == nil || failed["outcome"] != "failed" || failed["ip"] != nil || failed["by"] != "no one signed in" {
			t.Fatalf("login_failed: %v", failed)
		}
		// What someone else did to the account: the row, without their address.
		if byAdmin == nil || byAdmin["ip"] != nil || strings.Contains(toJSON(byAdmin), "mem-a") || byAdmin["by"] != "another account" {
			t.Fatalf("by an administrator: %v", byAdmin)
		}
		if strings.Contains(files["sign-ins.json"], "NOT-WHITELISTED") || kinds["page_read"] != nil || kinds["export_created"] != nil {
			t.Fatalf("rows or fields that do not belong: %s", files["sign-ins.json"])
		}
		if len(si["openSessions"].([]any)) == 0 {
			t.Fatalf("no open session: %v", si)
		}

		// It is told, and audited; the person's other lists are not changed by it.
		var note map[string]any
		eventually(t, "export_ready", func() bool {
			for _, n := range f.admA.do("GET", "/api/notifications?kind=export_ready", nil).want(t, 200, "").body["items"].([]any) {
				if n.(map[string]any)["ref"] == id {
					note = n.(map[string]any)
				}
			}
			return note != nil
		})
		if pl := note["payload"].(map[string]any); pl["format"] != "account" || pl["export"] != id || pl["name"] != "" {
			t.Fatalf("payload: %v", pl)
		}
		a.auth.FlushAudit(context.Background())
		var created map[string]any
		for _, row := range f.root.audit(t, "export_created") {
			if row["detail"].(map[string]any)["export"] == id {
				created = row
			}
		}
		if created == nil || created["category"] != "data" || created["detail"].(map[string]any)["scope"] != "account" {
			t.Fatalf("export_created: %v", created)
		}
		// The site's administrator and the organisation's cannot see or fetch it.
		for _, c := range []*client{f.root, f.memA} {
			c.do("GET", "/api/exports/"+id, nil).want(t, 404, "not_found")
			c.do("GET", "/api/exports/"+id+"/download", nil).want(t, 404, "not_found")
		}
		// Delete: the file and the row go, and it is audited without a space.
		f.admA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		f.admA.do("GET", "/api/exports/"+id, nil).want(t, 404, "not_found")
	})
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestAccountDataHoldsNothingOfAnotherPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		_, files := f.make(t)
		for name, body := range files {
			for _, bad := range []string{otherMark, strings.ToLower(otherMark), "192.0.2.77", "192.0.2.78", "192.0.2.79", f.userA, f.userB, "mem-b", "Member B", "Member A", f.creds["otherToken"]} {
				if strings.Contains(body, bad) {
					t.Fatalf("%s holds %q:\n%s", name, bad, body)
				}
			}
		}
		// The person's own rows are there all the same.
		if !strings.Contains(files["sign-ins.json"], "203.0.113.5") {
			t.Fatalf("%s", files["sign-ins.json"])
		}
		// The other person's data is as theirs: made for them, it is theirs alone and holds their marker, not the first's.
		f.memA.reverify(t)
		id := jobIDOf(f.memA.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, f.memA, id)
		theirs := unzipped(t, []byte(f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "").raw))
		if !strings.Contains(theirs["account.json"], otherMark) || strings.Contains(theirs["account.json"], "Laptop key") || strings.Contains(theirs["account.json"], "sub-of-x") ||
			strings.Contains(theirs["sign-ins.json"], "203.0.113") {
			t.Fatalf("the other person's data:\n%s\n%s", theirs["account.json"], theirs["sign-ins.json"])
		}
		// Nor does one person's list hold the other's.
		if n := len(f.admA.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)); n != 1 {
			t.Fatalf("%d exports", n)
		}
	})
}

func TestAccountDataHoldsNoSecret(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		_, files := f.make(t)
		var secrets []string
		for _, k := range []string{"passkeyKey", "passkeyID", "token", "sealedAccess", "sealedRefresh"} {
			secrets = append(secrets, f.creds[k])
		}
		ctx := context.Background()
		var hash string
		if err := a.st.Q().QueryRow(ctx, `SELECT hash FROM passwords WHERE user_id = ?`, f.userX).Scan(&hash); err != nil || hash == "" {
			t.Fatalf("hash: %q %v", hash, err)
		}
		secrets = append(secrets, hash, pw)
		var tokHash, tokPrefix string
		if err := a.st.Q().QueryRow(ctx, `SELECT hash, prefix FROM api_tokens WHERE user_id = ?`, f.userX).Scan(&tokHash, &tokPrefix); err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, tokHash, tokPrefix)
		rows, err := a.st.Q().Query(ctx, `SELECT id FROM sessions WHERE user_id = ?`, f.userX)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				t.Fatal(err)
			}
			secrets = append(secrets, sid)
		}
		rows.Close()
		for _, c := range f.admA.cookies {
			secrets = append(secrets, c.Value)
		}
		if len(secrets) < 9 {
			t.Fatalf("too few secrets to look for: %d", len(secrets))
		}
		for name, body := range files {
			for _, s := range secrets {
				if s != "" && strings.Contains(body, s) {
					t.Fatalf("%s holds a secret %q", name, s)
				}
			}
		}
	})
}

func TestAccountDataIsRefusedToTokensAndAsksToVerifyAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// A token never asks for it, nor downloads one.
		_, secret := mkToken(t, f.admA, "write", nil, f.spaceA)
		a.bearer(secret, "").do("POST", "/api/account/export", `{}`, "Content-Type", "application/json").want(t, 403, "token_scope")
		// Not signed in; not in a view as a person.
		a.newClient("").do("POST", "/api/account/export", nil).want(t, 401, "")
		f.admA.do("POST", "/api/account/export", nil, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")
		// A session that is not fresh asks, nothing is made, and nothing is counted by it.
		stale(a)
		wantReverify(t, f.admA.do("POST", "/api/account/export", nil))
		if n := rowCount(t, a, `SELECT COUNT(*) FROM jobs WHERE subject = 'account'`); n != 0 {
			t.Fatalf("%d jobs", n)
		}
		f.admA.reverify(t)
		id := jobIDOf(f.admA.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, f.admA, id)
		a.bearer(secret, "").do("GET", "/api/exports/"+id+"/download", nil).want(t, 403, "token_scope")
		// Only its person downloads it: not an administrator, not the site's, not another person.
		for _, c := range []*client{f.memA, f.memB, f.admB, f.root} {
			c.do("GET", "/api/exports/"+id+"/download", nil).want(t, 404, "not_found")
			c.do("DELETE", "/api/exports/"+id, nil).want(t, 404, "not_found")
		}
		for _, c := range []*client{f.root} {
			c.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 404, "not_found")
		}
		f.admA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
	})
}

func TestAccountDataIsLimitedToOneAtATimeAndOneADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		retry := func(r result) time.Duration {
			t.Helper()
			n, err := strconv.Atoi(r.resp.Header.Get("Retry-After"))
			if err != nil || n < 1 {
				t.Fatalf("Retry-After %q", r.resp.Header.Get("Retry-After"))
			}
			return time.Duration(n) * time.Second
		}
		// One that waits or runs.
		queued := a.insertAccountExport(t, f.userAdmA(t, a), "queued", a.clock.Now())
		r := f.admA.do("POST", "/api/account/export", nil).want(t, 429, "account_export_limit")
		retry(r)
		a.exec(t, `DELETE FROM jobs WHERE id = ?`, queued)
		// Another person is not held by it.
		f.memA.reverify(t)
		mid := jobIDOf(f.memA.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, f.memA, mid)

		id := jobIDOf(f.admA.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, f.admA, id)
		a.waitExportReadyRow(t, f.userAdmA(t, a)) // the job is done a moment before the row of the log that says it was made
		// One that is ready: no other, and a day is not over.
		r = f.admA.do("POST", "/api/account/export", nil).want(t, 429, "account_export_limit")
		if d := retry(r); d < 23*time.Hour || d > 24*time.Hour {
			t.Fatalf("Retry-After %v", d)
		}
		// Deleting it does not make the day shorter: the log says it was asked for.
		a.auth.FlushAudit(context.Background())
		f.admA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		r = f.admA.do("POST", "/api/account/export", nil).want(t, 429, "account_export_limit")
		if d := retry(r); d < 23*time.Hour || d > 24*time.Hour {
			t.Fatalf("Retry-After after a delete: %v", d)
		}
	})
}

// The person's own caps count it too: a space export by the same person fills their active ones.
func TestAccountDataCountsAgainstThePersonsCaps(t *testing.T) {
	t.Parallel()
	caps := spaces.ExportCaps{ActivePerPerson: 1}
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = caps }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		a.insertAccountExport(t, f.userAdmA(t, a), "failed", a.clock.Now())
		a.insertExport(t, f.tenA, f.userAdmA(t, a), f.spaceA, "running", 0)          // a row no worker takes: it stays running
		f.admA.do("POST", "/api/account/export", nil).want(t, 409, "export_pending") // the caps of M3 count it
	})
}

func TestAccountDataCanBeAskedForAgainAfterADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		id := jobIDOf(f.admA.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, f.admA, id)
		// The log row the day counts from is written after the export shows as ready: moved past it, the clock
		// would date the row 25 hours late.
		waitPurges(t, a)
		a.clock.Advance(25 * time.Hour)
		// The one that is ready still holds the place until it is deleted.
		c := a.newClient("")
		c.do("POST", "/api/login", good("adm-a")).want(t, 200, "")
		r := c.do("POST", "/api/account/export", nil).want(t, 429, "account_export_limit")
		// The rest of its 7 days, not what is left of a day's limit.
		if got, want := r.resp.Header.Get("Retry-After"), strconv.Itoa((7*24-25)*3600); got != want {
			t.Fatalf("Retry-After %q, want %s", got, want)
		}
		c.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		c.do("POST", "/api/account/export", nil).want(t, 202, "")
	})
}

func (a *acc) insertAccountExport(t *testing.T, user, state string, created time.Time) string {
	t.Helper()
	id := store.NewNotificationID(created)
	j := store.Job{ID: id, TenantID: store.DefaultTenantID, Kind: store.JobExport, Subject: store.ExportSubjectAccount, MadeBy: user, Capacity: store.MemberCapacity,
		Params: []byte(`{}`), State: state, Created: created}
	if err := store.InsertJob(context.Background(), a.st.Q(), j); err != nil {
		t.Fatal(err)
	}
	return id
}

// waitExportReadyRow waits for the row of the log that says the person's account data was made.
func (a *acc) waitExportReadyRow(t *testing.T, user string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'export_ready' AND actor = '`+user+`'`); n > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("no export_ready row")
}

// The job ends a moment before the log says it was made (the ended hook writes the row): in that window the
// day's limit is the job's own, about 24 hours, not the days its file is kept; and deleting the job in the
// window leaves the day counted.
func TestTheDaysLimitHoldsInTheWindowBetweenTheJobEndingAndItsLogRow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		user := f.userAdmA(t, a)
		id := a.insertAccountExport(t, user, "done", a.clock.Now())
		a.exec(t, `UPDATE jobs SET updated = ?, expires = ? WHERE id = ?`, a.clock.Now().UnixMilli(), a.clock.Now().Add(168*time.Hour).UnixMilli(), id)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'export_ready' AND actor = '`+user+`'`); n != 0 {
			t.Fatalf("%d rows", n)
		}
		r := f.admA.do("POST", "/api/account/export", nil).want(t, 429, "account_export_limit")
		n, err := strconv.Atoi(r.resp.Header.Get("Retry-After"))
		if d := time.Duration(n) * time.Second; err != nil || d < 23*time.Hour || d > 24*time.Hour {
			t.Fatalf("Retry-After %q", r.resp.Header.Get("Retry-After"))
		}
		// Deleted before the hook ran: the day stays counted.
		f.admA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		f.admA.do("POST", "/api/account/export", nil).want(t, 429, "account_export_limit")
		a.clock.Advance(25 * time.Hour)
		f.admA.reverify(t)
		jobIDOf(f.admA.do("POST", "/api/account/export", nil).want(t, 202, ""))
	})
}

func TestAccountDataHoldsThePersonsOwnToDosAndNamesNoPageTheyCannotRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newAcctFx(t, a)
		own := f.admA.do("POST", "/api/todos", map[string]any{"title": "ZZMYOWNTODO", "remindAt": todoAt(a, time.Hour), "tz": "UTC", "repeat": map[string]any{"unit": "day", "every": 3}}).want(t, 201, "").body
		other := f.admB.do("POST", "/api/todos", map[string]any{"title": "ZZSOMEONEELSES"}).want(t, 201, "").body
		// A to-do of a space that the person cannot read (its title was stored while they could).
		me := mustUserID(t, a, "adm-a")
		spB := f.admB.personalSpace()
		now := a.clock.Now()
		if err := store.InsertTodo(context.Background(), a.st.Q(), store.Todo{ID: "UNREADEXP1", UserID: me, SpaceID: spB, PageID: "P1", PageTitle: "ZZSECRETPAGE", Channels: store.TodoChannelApp, TZ: "UTC", Rev: 1, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		_, files := f.make(t)
		raw := files["todos.json"]
		if !strings.Contains(raw, "ZZMYOWNTODO") || strings.Contains(raw, "ZZSOMEONEELSES") || strings.Contains(raw, "ZZSECRETPAGE") || strings.Contains(raw, spB) {
			t.Fatalf("%s", raw)
		}
		var doc struct {
			Todos []map[string]any `json:"todos"`
		}
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Todos) != 2 {
			t.Fatalf("%s", raw)
		}
		for _, td := range doc.Todos {
			if td["id"] == "UNREADEXP1" && (td["access"] != "lost" || td["space"] != nil || td["page"] != nil || td["pageTitle"] != nil) {
				t.Errorf("%v", td)
			}
			if td["id"] == own["id"] && fmt.Sprint(td["repeat"]) != fmt.Sprint(own["repeat"]) {
				t.Errorf("%v", td)
			}
			if td["id"] == own["id"] && (td["access"] != "ok" || td["email"] != true) {
				t.Errorf("%v", td)
			}
		}
		_ = other
	})
}
