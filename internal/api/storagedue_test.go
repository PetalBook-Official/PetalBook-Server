package api_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

const dayLong = 24 * time.Hour

// siteRules writes the site's storage settings without the checks a write by the
// API makes, and applies them.
func siteRules(t *testing.T, a *acc, values map[string]string) {
	t.Helper()
	for key, value := range values {
		if err := store.PutLayeredFields(t.Context(), a.st.Q(), store.LayeredRow{Layer: string(settings.Site), Key: key, Value: value, Updated: a.clock.Now()}, true, false); err != nil {
			t.Fatal(err)
		}
	}
	settings.Of(a.st).Invalidate()
	if _, err := a.mgr.StoragePolicyChanged(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// askRepositories gives every space days days for a repository of its own.
func askRepositories(t *testing.T, a *acc, scope string, days int) {
	t.Helper()
	siteRules(t, a, map[string]string{settings.StorageRemotesRequire: `"any"`, settings.StorageRemotesScope: `"` + scope + `"`,
		settings.StorageRemotesGraceDays: strconv.Itoa(days)})
}

// tell runs the hourly telling once.
func tell(t *testing.T, a *acc) {
	t.Helper()
	if err := a.h.TellStorageDue(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// dues are the storage_due notifications of the client, the oldest first.
func dues(c *client) []map[string]any {
	var out []map[string]any
	for _, it := range c.do("GET", "/api/notifications?kind=storage_due&limit=100", nil).want(c.a.t, 200, "").body["items"].([]any) {
		out = append(out, it.(map[string]any)["payload"].(map[string]any))
	}
	slices.Reverse(out)
	return out
}

// stages says each notification as "stage spaces about".
func stages(c *client) string {
	var out []string
	for _, p := range dues(c) {
		out = append(out, fmt.Sprint(p["stage"], " ", p["spaces"], " ", p["about"]))
	}
	return strings.Join(out, "; ")
}

func wantStages(t *testing.T, c *client, want ...string) {
	t.Helper()
	if got := stages(c); got != strings.Join(want, "; ") {
		t.Fatalf("told %q, want %q", got, strings.Join(want, "; "))
	}
}

// dueFx is a person with a verified address, their own space and one they share.
type dueFx struct {
	root, bee   *client
	own, shared string
	srv         *mailtest.Server
}

func newDueFx(t *testing.T, a *acc) dueFx {
	t.Helper()
	f := dueFx{srv: fakeMail(t)}
	f.root = a.setup("root", pw)
	enableMail(t, f.root, f.srv)
	verifiedUser(t, a, "bee", "bee@example.test")
	a.clock.Advance(time.Second)
	f.bee = a.newClient("")
	f.bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
	f.own = f.bee.personalSpace()
	f.shared = f.bee.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
	// The administrator's own space is out of the way.
	a.exec(t, `UPDATE spaces SET exempt = 1 WHERE id = ?`, f.root.personalSpace())
	return f
}

// advance moves the clock and signs the person in again, past a session's end.
func (f dueFx) advance(t *testing.T, a *acc, d time.Duration) {
	t.Helper()
	a.clock.Advance(d)
	f.bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
}

func (f dueFx) mails(to string) (out []mailtest.Message) {
	for _, m := range f.srv.Messages() {
		if m.To == to && strings.Contains(m.Text, "epositor") {
			out = append(out, m)
		}
	}
	return out
}

func (f dueFx) waitMails(t *testing.T, to string, n int) []mailtest.Message {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got := f.mails(to); len(got) >= n {
			return got
		} else if time.Now().After(end) {
			t.Fatalf("%d messages to %s, want %d: %v", len(got), to, n, f.srv.Messages())
		}
	}
}

func TestEachStageOfADayIsToldOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		tell(t, a)
		wantStages(t, f.bee) // nothing is asked
		askRepositories(t, a, "all", 30)
		began := a.clock.Now()
		tell(t, a)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]")
		p := dues(f.bee)[0]
		if p["until"] != began.Add(30*dayLong).UTC().Format(time.RFC3339) || p["assetsUntil"] != nil || p["tenant"] != nil {
			t.Fatalf("%v", p)
		}
		m := f.waitMails(t, "bee@example.test", 1)[0]
		if strings.Contains(m.Text, "Team") || strings.Contains(m.Text, f.own) {
			t.Fatalf("the message names a space: %s", m.Text)
		}

		f.waitMails(t, "bee@example.test", 1)
		a.restart(t)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]")

		f.advance(t, a, 23*dayLong+time.Minute)
		tell(t, a)
		tell(t, a)
		f.waitMails(t, "bee@example.test", 2)
		f.advance(t, a, 6*dayLong)
		tell(t, a)
		tell(t, a)
		f.waitMails(t, "bee@example.test", 3)
		f.advance(t, a, dayLong)
		tell(t, a)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]", "week 2 [notes]", "day 2 [notes]", "overdue 2 [notes]")
		f.waitMails(t, "bee@example.test", 4)

		// Fewer days make no last day later, and say nothing again.
		askRepositories(t, a, "all", 20)
		tell(t, a)
		if n := len(dues(f.bee)); n != 4 {
			t.Fatalf("told %d times", n)
		}
		// A later last day starts the stages again.
		askRepositories(t, a, "all", 90)
		tell(t, a)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]", "week 2 [notes]", "day 2 [notes]", "overdue 2 [notes]", "start 2 [notes]")
	})
}

func TestAStagePastWhenTheDaysBeginIsLeftOut(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		askRepositories(t, a, "all", 3)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]")
		a.clock.Advance(2*dayLong + time.Minute)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]", "day 2 [notes]")
	})
}

func TestNobodyIsToldWhoIsDisabledExemptOrDone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		cid := f.root.personalSpace()
		a.exec(t, `UPDATE spaces SET exempt = 0 WHERE id = ?`, cid)
		a.exec(t, `UPDATE users SET disabled = 1 WHERE username = 'bee'`)
		a.exec(t, `UPDATE users SET remote_exempt = 1 WHERE username = 'root'`)
		askRepositories(t, a, "all", 3)
		tell(t, a)
		for _, to := range []string{"'bee'", "'root'"} {
			if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications n JOIN users u ON u.id = n.user_id WHERE n.kind = 'storage_due' AND u.username = `+to); n != 0 {
				t.Fatalf("%s was told %d times", to, n)
			}
		}
		a.exec(t, `UPDATE users SET disabled = 0 WHERE username = 'bee'`)
		// One space in a repository of its own by now is not spoken of.
		a.exec(t, `UPDATE spaces SET storage_mode = 'own', remote_via = 'git' WHERE id = ?`, f.shared)
		tell(t, a)
		if got := stages(f.bee); got != "start 1 [notes]" {
			t.Fatalf("told %q", got)
		}
		a.exec(t, `UPDATE spaces SET storage_mode = 'server', remote_via = '' WHERE id = ?`, f.shared)
	})
}

func TestNotesAndAttachmentsOfOneHourAreOneMessage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		pid := newPage(t, f.bee, f.own, "Alpha")["id"].(string)
		uploadAsset(t, f.bee, f.own, pid, "kept.png", pngBytes)
		if _, _, err := a.mgr.Resize(t.Context(), store.AllTenants(), f.own); err != nil {
			t.Fatal(err)
		}
		siteRules(t, a, map[string]string{settings.StorageRemotesRequire: `"any"`, settings.StorageRemotesScope: `"all"`, settings.StorageRemotesGraceDays: "30",
			settings.StorageAssetsSeparate: "true", settings.StorageAssetsScope: `"all"`, settings.StorageAssetsGraceDays: "60"})
		began := a.clock.Now()
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes assets]")
		p := dues(f.bee)[0]
		if p["until"] != began.Add(30*dayLong).UTC().Format(time.RFC3339) || p["assetsUntil"] != began.Add(60*dayLong).UTC().Format(time.RFC3339) {
			t.Fatalf("%v", p)
		}
		f.advance(t, a, 23*dayLong+time.Minute)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes assets]", "week 2 [notes]")
		// The notes are overdue in the hour the attachments have a week left: one
		// message of the more urgent stage, and the other counts as told.
		f.advance(t, a, 30*dayLong)
		tell(t, a)
		a.clock.Advance(time.Hour)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes assets]", "week 2 [notes]", "overdue 2 [notes]")
		if p := dues(f.bee)[2]; p["assetsUntil"] != began.Add(60*dayLong).UTC().Format(time.RFC3339) || p["until"] != began.Add(30*dayLong).UTC().Format(time.RFC3339) {
			t.Fatalf("a message of one kind names both days: %v", p)
		}
		// The attachments' later stages are still told.
		f.advance(t, a, 6*dayLong)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes assets]", "week 2 [notes]", "overdue 2 [notes]", "day 1 [assets]")
	})
}

func TestUnderNewOnlySpacesWithAPageCountAndThereIsNoStart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		askRepositories(t, a, "new", 30)
		a.clock.Advance(time.Second)
		cy := f.bee.do("POST", "/api/spaces", map[string]any{"name": "Fresh"})
		if cy.code != 201 {
			// A server that asks for a repository at once makes none here.
			t.Skipf("%d %s", cy.code, cy.raw)
		}
		sid := cy.body["id"].(string)
		tell(t, a)
		a.exec(t, `UPDATE spaces SET page_count = 0 WHERE id = ?`, sid)
		tell(t, a)
		wantStages(t, f.bee)
		f.advance(t, a, 23*dayLong+time.Minute)
		tell(t, a)
		wantStages(t, f.bee)
		a.exec(t, `UPDATE spaces SET page_count = 1 WHERE id = ?`, sid)
		tell(t, a)
		wantStages(t, f.bee, "week 1 [notes]")
	})
}

func TestAnOrganizationsAdministratorsAreToldAndNotItsMembers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		o := newOrgFx(t, a, root, "acme")
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE personal_of IS NOT NULL`)
		askRepositories(t, a, "all", 30)
		tell(t, a)
		tell(t, a)
		wantStages(t, o.adm, "start 1 [notes]")
		wantStages(t, o.mem)
		wantStages(t, root)
		if p := dues(o.adm)[0]; p["tenant"] == nil || p["tenant"] == "" {
			t.Fatalf("%v", p)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE kind = 'storage_due' AND ref = ? AND tenant_id = ?`, o.id, o.id); n != 1 {
			t.Fatalf("%d rows of the organization", n)
		}
	})
}

const extendPath = "/api/admin/storage/extension"

func extend(c *client, kind, id string, until time.Time) result {
	return c.do("PUT", extendPath, map[string]any{"kind": kind, "id": id, "until": until.UTC().Format(time.RFC3339)})
}

func userID(t *testing.T, a *acc, username string) (id string) {
	t.Helper()
	if err := a.st.Q().QueryRow(t.Context(), `SELECT id FROM users WHERE username = ?`, username).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAProlongedLastDayMakesSpacesWritableAtOnceAndSaysSo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		bee := userID(t, a, "bee")
		askRepositories(t, a, "all", 10)
		tell(t, a)
		f.waitMails(t, "bee@example.test", 1)
		f.advance(t, a, 11*dayLong)
		tell(t, a)
		f.waitMails(t, "bee@example.test", 2)
		f.root.do("POST", "/api/login", good("root")).want(t, 200, "")
		f.bee.do("POST", "/api/spaces/"+f.own+"/pages", map[string]any{"folder": "", "meta": map[string]any{"title": "late"}, "body": "x"}).want(t, 409, "remote_required")

		now := a.clock.Now().Truncate(time.Second)
		until := now.Add(30 * dayLong)
		extend(f.bee, "user", bee, until).want(t, 403, "forbidden")
		extend(f.root, "user", bee, now.Add(-time.Hour)).want(t, 400, "invalid")
		extend(f.root, "group", bee, until).want(t, 400, "invalid")
		extend(f.root, "tenant", store.DefaultTenantID, until).want(t, 400, "invalid")
		extend(f.root, "user", "01JD3K7A2M", until).want(t, 404, "not_found")
		extend(f.root, "tenant", "01JD3K7A2M", until).want(t, 404, "not_found")
		f.root.do("PUT", extendPath, map[string]any{"kind": "user", "id": bee, "until": "soon"}).want(t, 400, "invalid")

		r := extend(f.root, "user", bee, until).want(t, 200, "")
		if r.body["until"] != until.UTC().Format(time.RFC3339) || r.body["spaces"] != float64(2) || r.body["writable"] != float64(2) {
			t.Fatalf("%s", r.raw)
		}
		newPage(t, f.bee, f.own, "In time")
		extend(f.root, "user", bee, until.Add(-dayLong)).want(t, 400, "invalid")

		wantStages(t, f.bee, "start 2 [notes]", "overdue 2 [notes]", "extended 2 [notes]")
		if p := dues(f.bee)[2]; p["until"] != until.UTC().Format(time.RFC3339) {
			t.Fatalf("%v", p)
		}
		tell(t, a)
		if n := len(dues(f.bee)); n != 3 {
			t.Fatalf("told %d times", n)
		}
		// A queued message is delivered before the clock jumps past its time.
		f.waitMails(t, "bee@example.test", 3)
		f.advance(t, a, 23*dayLong+time.Minute)
		tell(t, a)
		tell(t, a)
		wantStages(t, f.bee, "start 2 [notes]", "overdue 2 [notes]", "extended 2 [notes]", "week 2 [notes]")
		f.waitMails(t, "bee@example.test", 4)

		f.root.do("POST", "/api/login", good("root")).want(t, 200, "")
		rows := f.root.audit(t, "storage_deadline_extended")
		if len(rows) != 1 {
			t.Fatalf("%v", rows)
		}
		d := rows[0]["detail"].(map[string]any)
		if d["kind"] != "user" || d["id"] != bee || d["from"] != nil || d["to"] != until.UTC().Format(time.RFC3339) || d["spaces"] != float64(2) {
			t.Fatalf("%v", d)
		}
		// Given again, later: the day before is named.
		extend(f.root, "user", bee, until.Add(dayLong)).want(t, 200, "")
		if d := f.root.audit(t, "storage_deadline_extended")[0]["detail"].(map[string]any); d["from"] != until.UTC().Format(time.RFC3339) {
			t.Fatalf("%v", d)
		}
	})
}

func TestAnOrganizationsLastDayIsProlonged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		o := newOrgFx(t, a, root, "acme")
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE personal_of IS NOT NULL`)
		askRepositories(t, a, "all", 10)
		tell(t, a)
		until := a.clock.Now().Truncate(time.Second).Add(60 * dayLong)
		extend(o.adm, "tenant", o.id, until).want(t, 403, "")
		r := extend(root, "tenant", o.id, until).want(t, 200, "")
		if r.body["spaces"] != float64(1) || r.body["writable"] != float64(0) {
			t.Fatalf("%s", r.raw)
		}
		wantStages(t, o.adm, "start 1 [notes]", "extended 1 [notes]")
		wantStages(t, o.mem)
	})
}

func TestWhoIsNotDone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		o := newOrgFx(t, a, root, "acme")
		other := newOrgFx(t, a, root, "bolt")
		a.addUser("ann", pw, "member")
		a.clock.Advance(time.Second)
		ann := a.newClient("")
		ann.do("POST", "/api/login", good("ann")).want(t, 200, "")
		ann.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "")
		a.addUser("ben", pw, "member")
		a.clock.Advance(time.Second)
		ben := a.newClient("")
		ben.do("POST", "/api/login", good("ben")).want(t, 200, "")
		verifiedUser(t, a, "cat", "cat@example.test") // never signs in
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE personal_of IS NOT NULL AND personal_of NOT IN (SELECT id FROM users WHERE username IN ('ann', 'ben', 'cat'))`)
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE tenant_id = ?`, other.id)
		askRepositories(t, a, "all", 30)
		began := a.clock.Now()

		list := func(c *client, query string) []map[string]any {
			var out []map[string]any
			for _, it := range c.do("GET", "/api/admin/storage/people"+query, nil).want(t, 200, "").body["items"].([]any) {
				out = append(out, it.(map[string]any))
			}
			return out
		}
		names := func(items []map[string]any) string {
			var out []string
			for _, it := range items {
				out = append(out, it["user"].(map[string]any)["username"].(string))
			}
			slices.Sort(out)
			return strings.Join(out, " ")
		}
		want := "ann ben cat"
		if got := names(list(root, "?missing=notes")); got != want {
			t.Fatalf("not done: %q, want %q", got, want)
		}
		if got := names(list(root, "?missing=assets")); got != "" {
			t.Fatalf("%q", got)
		}
		by := map[string]map[string]any{}
		for _, it := range list(root, "?missing=any") {
			by[it["user"].(map[string]any)["username"].(string)] = it
		}
		x := by["ann"]
		if fmt.Sprint(x["missing"]) != "[notes]" || x["dueSpaces"] != float64(2) || x["dueAssets"] != float64(0) ||
			x["deadline"] != began.Add(30*dayLong).UTC().Format(time.RFC3339) || x["assetsDeadline"] != nil || x["until"] != nil || x["reason"] != "" {
			t.Fatalf("%v", x)
		}
		if by["cat"]["reason"] != "never_signed_in" {
			t.Fatalf("%v", by["cat"])
		}
		until := began.Truncate(time.Second).Add(90 * dayLong)
		extend(root, "user", userID(t, a, "ben"), until).want(t, 200, "")
		extend(root, "user", userID(t, a, "cat"), until).want(t, 200, "")
		a.exec(t, `INSERT INTO jobs(id, tenant_id, kind, subject, state, created, updated) SELECT 'j1', tenant_id, ?, id, 'failed', 1, 1 FROM spaces WHERE personal_of = ?`,
			store.JobStorageOwn, userID(t, a, "ann"))
		for _, it := range list(root, "?missing=notes") {
			got := fmt.Sprint(it["reason"], " ", it["until"])
			want := map[string]string{"ann": "move_failed <nil>", "ben": "extended " + until.UTC().Format(time.RFC3339),
				"cat": "never_signed_in " + until.UTC().Format(time.RFC3339)}[it["user"].(map[string]any)["username"].(string)]
			if got != want {
				t.Fatalf("%v: %q, want %q", it["user"], got, want)
			}
		}
		// The nearest first, a page at a time.
		var order []string
		for cursor := ""; ; {
			r := root.do("GET", "/api/admin/storage/people?missing=notes&sort=deadline&limit=1&cursor="+url.QueryEscape(cursor), nil).want(t, 200, "")
			for _, it := range r.body["items"].([]any) {
				order = append(order, it.(map[string]any)["user"].(map[string]any)["username"].(string))
			}
			if cursor = r.body["next"].(string); cursor == "" {
				break
			}
		}
		if len(order) != 3 || order[0] != "ann" {
			t.Fatalf("%v", order)
		}
		root.do("GET", "/api/admin/storage/people?sort=deadline", nil).want(t, 400, "invalid")
		root.do("GET", "/api/admin/storage/people?missing=all", nil).want(t, 400, "invalid")
		o.adm.do("GET", "/api/admin/storage/people?missing=any", nil).want(t, 403, "forbidden")

		orgs := func(query string) []map[string]any {
			var out []map[string]any
			for _, it := range root.do("GET", "/api/admin/storage/organizations"+query, nil).want(t, 200, "").body["items"].([]any) {
				out = append(out, it.(map[string]any))
			}
			return out
		}
		slugs := func(items []map[string]any) string {
			var out []string
			for _, it := range items {
				out = append(out, it["tenant"].(map[string]any)["slug"].(string))
			}
			return strings.Join(out, " ")
		}
		if got := slugs(orgs("")); got != "acme bolt" {
			t.Fatalf("organizations: %q", got)
		}
		if got := slugs(orgs("?missing=any")); got != "acme" {
			t.Fatalf("organizations not done: %q", got)
		}
		if got := slugs(orgs("?q=bol")); got != "bolt" {
			t.Fatalf("by name: %q", got)
		}
		first := orgs("")[0]
		if first["administrators"] != float64(1) || first["dueSpaces"] != float64(1) || fmt.Sprint(first["missing"]) != "[notes]" || first["reason"] != "" ||
			first["deadline"] != began.Add(30*dayLong).UTC().Format(time.RFC3339) {
			t.Fatalf("%v", first)
		}
		if second := orgs("")[1]; second["dueSpaces"] != float64(0) || second["deadline"] != nil || fmt.Sprint(second["missing"]) != "[]" {
			t.Fatalf("%v", second)
		}
		if got := slugs(orgs("?sort=deadline&order=asc")); got != "acme bolt" {
			t.Fatalf("by deadline: %q", got)
		}
		r := root.do("GET", "/api/admin/storage/organizations?limit=1", nil).want(t, 200, "")
		next, _ := r.body["next"].(string)
		if got := slugs(orgs("?limit=1&cursor=" + url.QueryEscape(next))); next == "" || got != "bolt" {
			t.Fatalf("next page: %q %q", next, got)
		}
		a.exec(t, `UPDATE users SET disabled = 1 WHERE id IN (SELECT user_id FROM tenant_members WHERE tenant_id = ? AND role = 'admin')`, o.id)
		if first := orgs("")[0]; first["administrators"] != float64(0) || first["reason"] != "no_administrator" {
			t.Fatalf("%v", first)
		}
		_ = o.adm
	})
}

func TestADisabledOrganizationIsSilent(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		o := newOrgFx(t, a, root, "acme")
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE tenant_id = ?`, store.DefaultTenantID)
		told := func() int {
			return rowCount(t, a, `SELECT COUNT(*) FROM notifications n JOIN users u ON u.id = n.user_id WHERE n.kind = 'storage_due' AND u.username <> 'root'`)
		}
		askRepositories(t, a, "all", 30)
		a.exec(t, `UPDATE tenants SET disabled = 1 WHERE id = ?`, o.id)
		tell(t, a)
		a.clock.Advance(23*dayLong + time.Minute)
		tell(t, a)
		if n := told(); n != 0 {
			t.Fatalf("told %d times of a disabled organization", n)
		}
		// Enabled again: the stage that holds now, and none of those missed.
		a.exec(t, `UPDATE tenants SET disabled = 0 WHERE id = ?`, o.id)
		tell(t, a)
		tell(t, a)
		var stage []string
		rows, err := a.st.Q().Query(t.Context(), `SELECT payload FROM notifications n JOIN users u ON u.id = n.user_id WHERE n.kind = 'storage_due' AND u.username = 'adm-acme'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(p), &m); err != nil {
				t.Fatal(err)
			}
			stage = append(stage, fmt.Sprint(m["stage"]))
		}
		if fmt.Sprint(stage) != "[week]" {
			t.Fatalf("told %v, want the week that holds", stage)
		}
	})
}
