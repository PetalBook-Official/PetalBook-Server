package api_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

func (f *appleFx) jobs(t *testing.T) int {
	t.Helper()
	return f.a.countRows(t, "SELECT COUNT(*) FROM jobs WHERE kind = 'apple.revoke'")
}

// revoked are the clients whose tokens Apple has back, once the jobs are over.
func (f *appleFx) revoked(t *testing.T) string {
	t.Helper()
	eventually(t, "the jobs", func() bool { return f.jobs(t) == 0 })
	var out []string
	for _, r := range f.apple.Revoked() {
		out = append(out, r.Client)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

const bothClients = "org.example.notes " + idpClient

// A person deleted by an administrator is in the recycle bin first: Apple's tokens are given back
// when their data goes, and not lost before. The deletion never waits for Apple.
func TestApplesTokensAreRevokedWithTheAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		id := userOf(f.onTheWeb(t, "ann"), t)
		f.signIn(t, "ann")
		f.signIn(t, "ann") // the first token of the app is replaced, not revoked
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE refresh_enc LIKE '%refresh-%'"); n != 0 {
			t.Fatal("a token is kept as it is")
		}
		if got := f.apple.Revoked(); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		f.admin.reverify(t)
		f.admin.do("DELETE", "/api/users/"+id, obj{"reason": "asked"}).want(t, 200, "")
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE refresh_enc <> ''"); n != 1 || f.jobs(t) != 0 {
			t.Fatalf("%d links with tokens in the recycle bin, %d jobs", n, f.jobs(t))
		}

		f.apple.SetDown(true)
		items := f.admin.do("GET", "/api/admin/recycle", nil).want(t, 200, "").body["items"].([]any)
		item := ""
		for _, it := range items {
			if it.(obj)["kind"] == "user" {
				item = it.(obj)["id"].(string)
			}
		}
		tok := confirmFor(t, f.admin, "purge", "items", item)
		f.admin.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		eventually(t, "the purge", func() bool {
			return a.countRows(t, "SELECT COUNT(*) FROM linked_accounts") == 0
		})
		tries := func() (n int) {
			_ = a.st.Q().QueryRow(t.Context(), `SELECT attempt FROM jobs WHERE kind = 'apple.revoke' AND state = 'queued'`).Scan(&n)
			return n
		}
		eventually(t, "the first try", func() bool { return tries() == 1 })
		var kept string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT params || made_by || subject FROM jobs WHERE kind = 'apple.revoke'`).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(kept, id) || strings.Contains(kept, "refresh-") {
			t.Errorf("the job names the account, or has a token as it is: %s", kept)
		}
		if r := f.admin.do("GET", "/api/admin/jobs", nil).want(t, 200, ""); strings.Contains(r.raw, "apple") {
			t.Error("the job is listed")
		}
		var job string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT id FROM jobs WHERE kind = 'apple.revoke'`).Scan(&job); err != nil {
			t.Fatal(err)
		}
		f.admin.do("GET", "/api/admin/jobs/"+job, nil).want(t, 404, "not_found")
		a.h.WakeJobs()
		time.Sleep(20 * time.Millisecond)
		if tries() != 1 {
			t.Error("tried again before its time")
		}
		f.apple.SetDown(false)
		a.clock.Advance(61 * time.Second)
		a.h.WakeJobs()
		if got := f.revoked(t); got != bothClients {
			t.Fatal(got)
		}
		for _, r := range f.apple.Revoked() {
			if r.Client == idpClient && r.Token != "refresh-1-"+idpClient || r.Client == "org.example.notes" && r.Token != "refresh-3-org.example.notes" {
				t.Errorf("%+v", r)
			}
		}
	})
}

func TestApplesTokensAreRevokedWithTheLink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		a.addUser("tang", pw, "member")
		link := func() *client {
			t.Helper()
			p := a.signInApp(t, "tang")
			c := p.of(t, p.pageOf(t).do("POST", "/api/account/links/apple/start", obj{"purpose": "signin"}).want(t, 200, "").body["link"].(string))
			f.give(c, f.sheet(c, "ann", nil)).want(t, 204, "")
			return p.pageOf(t)
		}
		unlink := func(page *client) {
			t.Helper()
			l := page.do("GET", "/api/account/links", nil).want(t, 200, "").body["links"].([]any)
			page.do("DELETE", "/api/account/links/"+fmt.Sprint(l[0].(obj)["id"]), nil).want(t, 204, "")
		}
		tang := link()
		f.signIn(t, "ann")
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE refresh_enc <> '' AND access_enc = '' AND renew_at = 0"); n != 1 {
			t.Fatalf("%d links with a token", n)
		}
		// It is no connection to repositories, and nothing renews it.
		if _, ok, err := store.NextLinkRenewal(t.Context(), a.st.Q(), time.Time{}); ok || err != nil {
			t.Error("the token is to be renewed", err)
		}
		unlink(tang)
		if got := f.revoked(t); got != "org.example.notes" {
			t.Fatal(got)
		}
		// What is dead already is done with.
		f.apple.SetRevokeStatus(400)
		unlink(link())
		f.revoked(t)

		// Linked again before Apple could be asked: the new link's consent stays.
		f.apple.SetRevokeStatus(503)
		unlink(link())
		waiting := func() bool {
			return a.countRows(t, "SELECT COUNT(*) FROM jobs WHERE kind = 'apple.revoke' AND state = 'queued' AND not_before > 0") == 1
		}
		eventually(t, "a try", waiting)
		tang = link()
		f.apple.SetRevokeStatus(0)
		a.clock.Advance(2 * time.Minute)
		a.h.WakeJobs()
		if got := f.revoked(t); got != "org.example.notes" {
			t.Fatal("revoked for a person who has linked it again: " + got)
		}

		// A provider that is off has its tokens revoked, and Apple is asked for seven days.
		f.admin.do("PATCH", "/api/admin/providers/apple", obj{"enabled": false}).want(t, 200, "")
		f.apple.SetRevokeStatus(503)
		unlink(tang)
		eventually(t, "a try", waiting)
		for day := 0; day < 9 && f.jobs(t) > 0; day++ {
			before := a.countRows(t, "SELECT COALESCE(MAX(attempt), 0) FROM jobs WHERE kind = 'apple.revoke'")
			a.clock.Advance(24 * time.Hour)
			a.h.WakeJobs()
			eventually(t, "another try", func() bool {
				// In one query: between two, the job can start.
				return f.jobs(t) == 0 || a.countRows(t, fmt.Sprintf("SELECT COUNT(*) FROM jobs WHERE kind = 'apple.revoke' AND state = 'queued' AND not_before > 0 AND attempt > %d", before)) == 1
			})
			if day < 6 && f.jobs(t) == 0 {
				t.Fatalf("given up on day %d", day)
			}
		}
		if f.jobs(t) != 0 {
			t.Error("never given up")
		}
		if n := len(f.apple.Revoked()); n != 1 {
			t.Errorf("%d revoked", n)
		}
	})
}

// A sign-in that makes no link keeps nothing, and one through a link without a token has one after.
func TestWhichSignInsKeepApplesToken(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		f.idp.addUser("cat", testidp.Claims{"sub": "s-cat", "name": "Cat"})
		f.onTheWeb(t, "ann")
		a.exec(t, "UPDATE linked_accounts SET refresh_enc = ''")
		f.signIn(t, "ann")
		held := func() int { return a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE refresh_enc <> ''") }
		if held() != 1 {
			t.Error("nothing kept")
		}
		f.admin.putSetting("registration.mode", "closed").want(t, 200, "")
		c := a.beginApp(t, phoneApp())
		wantFailed(t, "closed", f.give(c, f.sheet(c, "cat", nil)), "registration_closed")
		if held() != 1 || f.jobs(t) != 0 {
			t.Error("kept for nobody")
		}
		// The provider's key goes with it, so its tokens cannot be given back: nothing waits for that.
		f.admin.do("DELETE", "/api/admin/providers/apple?force=1", nil).want(t, 204, "")
		if held() != 0 || f.jobs(t) != 0 {
			t.Error("something is left")
		}
	})
}
