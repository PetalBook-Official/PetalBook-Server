package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

func TestSessionBeforeSetup(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.newClient("")
		r := c.do("GET", "/api/session", nil).want(t, 200, "")
		if r.body["mode"] != "accounts" || r.body["user"] != nil || r.body["setup"] != true {
			t.Fatalf("%s", r.raw)
		}
		m := r.body["methods"].(map[string]any)
		if m["password"] != true || m["oidc"] != nil {
			t.Fatalf("%s", r.raw)
		}
		if r.resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("session answer is cacheable")
		}
		// Meta works without a session and lists no spaces.
		r = c.do("GET", "/api/meta", nil).want(t, 200, "")
		if l, ok := r.body["spaces"].([]any); !ok || len(l) != 0 {
			t.Fatalf("%s", r.raw)
		}
	})
}

func TestSetup(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.newClient("")
		tok := a.auth.SetupToken()
		if len(tok) < 40 {
			t.Fatalf("setup token %q", tok)
		}
		good := map[string]any{"token": tok, "username": "Kazuha", "name": "", "password": pw}
		with := func(k string, v any) map[string]any {
			m := map[string]any{}
			for kk, vv := range good {
				m[kk] = vv
			}
			m[k] = v
			return m
		}
		c.do("POST", "/api/setup", with("token", "nope")).want(t, 403, "forbidden")
		c.do("POST", "/api/setup", with("token", "")).want(t, 403, "forbidden")
		c.do("POST", "/api/setup", with("username", "a b")).want(t, 400, "invalid")
		c.do("POST", "/api/setup", with("password", "short")).want(t, 400, "invalid")
		c.do("POST", "/api/setup", with("password", strings.Repeat("x", 1025))).want(t, 400, "invalid")
		if c.cookies[a.auth.SessionCookieName()] != nil {
			t.Fatal("a refused setup started a session")
		}
		r := c.do("POST", "/api/setup", good).want(t, 201, "")
		u := r.user()
		if u["username"] != "kazuha" || u["name"] != "kazuha" || u["role"] != "admin" || u["disabled"] != false {
			t.Fatalf("%s", r.raw)
		}
		ck := r.resp.Cookies()[0]
		if ck.Name != "__Host-petalbook_session" || !ck.HttpOnly || !ck.Secure || ck.Path != "/" || ck.SameSite != http.SameSiteLaxMode || ck.Domain != "" {
			t.Fatalf("cookie %+v", ck)
		}
		// Signed in, with a personal space, and setup is over for good.
		s := c.do("GET", "/api/session", nil).want(t, 200, "")
		if s.user()["username"] != "kazuha" || s.body["setup"] != false {
			t.Fatalf("%s", s.raw)
		}
		id := c.personalSpace()
		if st, err := os.Stat(filepath.Join(a.dir, "spaces", id, ".git")); err != nil || !st.IsDir() {
			t.Fatalf("the personal space has no repository: %v", err)
		}
		other := a.newClient("")
		other.do("POST", "/api/setup", good).want(t, 409, "exists")
		if a.auth.SetupToken() != "" {
			t.Fatal("the setup token outlives the first account")
		}
	})
}

func TestConcurrentSetupHasOneWinner(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tok := a.auth.SetupToken()
		const n = 8
		var wg sync.WaitGroup
		codes := make([]int, n)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Different addresses: the point is the race, not the rate limit.
				c := a.newClient(fmt.Sprintf("198.51.100.%d", i+1))
				codes[i] = c.do("POST", "/api/setup", map[string]any{"token": tok, "username": fmt.Sprintf("admin%d", i), "password": pw}).code
			}()
		}
		wg.Wait()
		wins, exists := 0, 0
		for _, c := range codes {
			switch c {
			case 201:
				wins++
			case 409:
				exists++
			default:
				t.Errorf("unexpected status %d", c)
			}
		}
		if wins != 1 || exists != n-1 {
			t.Fatalf("codes %v", codes)
		}
		users, _ := store.ListUsers(context.Background(), a.st.Q(), store.AllTenants())
		if len(users) != 1 {
			t.Fatalf("%d users", len(users))
		}
		// Losers must not leave repositories behind.
		entries, _ := os.ReadDir(filepath.Join(a.dir, "spaces"))
		if len(entries) != 1 {
			t.Fatalf("%d space directories for one account", len(entries))
		}
	})
}

// A setup that found setup open and is still judging its token when another
// setup makes the first account is told setup is done (409), whatever it reads
// next: with the right token it is no failure of its address; with a wrong one
// it is still the 403 that is counted. The held setup waits in the window
// between the two checks until the other has finished.
func TestSetupOvertakenBetweenItsChecks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		right    bool
		code     int
		failures int
	}{
		{"right token", true, 409, 0},
		{"wrong token", false, 403, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
				tok := a.auth.SetupToken()
				given := tok
				if !tc.right {
					given = "not the token"
				}
				const heldIP, winnerIP = "198.51.100.21", "198.51.100.22"
				held, release := make(chan struct{}), make(chan struct{})
				// Only the first setup to get there is held; the other passes.
				var first atomic.Bool
				auth.OnSetupOpen(a.auth, func() {
					if first.CompareAndSwap(false, true) {
						close(held)
						<-release
					}
				})
				done := make(chan result, 1)
				go func() {
					done <- a.newClient(heldIP).do("POST", "/api/setup", map[string]any{"token": given, "username": "late", "password": pw})
				}()
				<-held
				a.newClient(winnerIP).do("POST", "/api/setup", map[string]any{"token": tok, "username": "first", "password": pw}).want(t, 201, "")
				close(release)
				r := <-done
				want := map[int]string{409: "exists", 403: "forbidden"}[tc.code]
				r.want(t, tc.code, want)
				ctx := context.Background()
				if n := auth.IPFailures(ctx, a.auth, heldIP); n != tc.failures {
					t.Fatalf("%d failures counted against the held setup's address, want %d", n, tc.failures)
				}
				if n := auth.IPFailures(ctx, a.auth, winnerIP); n != 0 {
					t.Fatalf("%d failures counted against the winner's address", n)
				}
				users, err := store.ListUsers(ctx, a.st.Q(), store.AllTenants())
				if err != nil || len(users) != 1 || users[0].Username != "first" {
					t.Fatalf("users %v, %v", users, err)
				}
			})
		})
	}
}

func TestLogin(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		a.addUser("tang", pw, "member")
		a.addUser("off", pw, "member")
		offID := ""
		users := admin.do("GET", "/api/users", nil).want(t, 200, "").body["users"].([]any)
		for _, u := range users {
			if u.(map[string]any)["username"] == "off" {
				offID = u.(map[string]any)["id"].(string)
			}
		}
		admin.do("PATCH", "/api/users/"+offID, map[string]any{"disabled": true}).want(t, 200, "")
		// With the site's setting off a disabled account is answered as a wrong password (it is on by default,
		// and the account then signs in to its account data: restricted_test.go).
		admin.putSetting("accounts.disabledData", false).want(t, 200, "")

		c := a.newClient("")
		cases := []map[string]any{
			{"identifier": "tang", "password": "wrong password here"},
			{"identifier": "nobody", "password": pw},
			{"identifier": "off", "password": pw}, // disabled
			{"identifier": "", "password": ""},
			{"identifier": "tang", "password": strings.Repeat("x", 5000)},
		}
		var first string
		for i, body := range cases {
			r := c.do("POST", "/api/login", body).want(t, 401, "unauthenticated")
			if i == 0 {
				first = r.raw
			} else if r.raw != first {
				t.Fatalf("answers differ:\n%s\n%s", first, r.raw)
			}
		}
		if len(c.cookies) != 0 {
			t.Fatal("a failed sign-in set a cookie")
		}
		// Case in the username is folded.
		r := c.do("POST", "/api/login", map[string]any{"identifier": "TANG", "password": pw}).want(t, 200, "")
		if r.user()["username"] != "tang" {
			t.Fatal(r.raw)
		}
		c.do("GET", "/api/account", nil).want(t, 200, "")
		// The field is `identifier`; the 2.8 `username` is an unknown field, which
		// the API ignores, so it is a sign-in with nobody named: 401, no cookie.
		old := a.newClient("")
		old.do("POST", "/api/login", map[string]any{"username": "tang", "password": pw}).want(t, 401, "unauthenticated")
		if len(old.cookies) != 0 {
			t.Fatal("the old field signed in")
		}
	})
}

func TestCookieNameFollowsThePublicURL(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{public: "http://localhost:8080"}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		if _, ok := c.cookies["petalbook_session"]; !ok || len(c.cookies) != 1 {
			t.Fatalf("%v", c.cookies)
		}
		if c.cookies["petalbook_session"].Secure {
			t.Fatal("a Secure cookie over plain http would never be sent back")
		}
	})
}

func TestSessionLifetimeAndRevocation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		c.do("GET", "/api/account", nil).want(t, 200, "")

		// Idle for 29 days is fine and counts as use; 31 days after that is not.
		a.clock.Advance(29 * 24 * time.Hour)
		c.do("GET", "/api/account", nil).want(t, 200, "")
		a.clock.Advance(29 * 24 * time.Hour)
		c.do("GET", "/api/account", nil).want(t, 200, "")
		a.clock.Advance(29 * 24 * time.Hour)
		// 87 days after sign-in, used every 29 days: still open ...
		c.do("GET", "/api/account", nil).want(t, 200, "")
		// ... but 90 days after sign-in is the end, however recently used.
		a.clock.Advance(4 * 24 * time.Hour)
		c.do("GET", "/api/account", nil).want(t, 401, "unauthenticated")

		c = a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		a.clock.Advance(31 * 24 * time.Hour)
		c.do("GET", "/api/account", nil).want(t, 401, "unauthenticated")
		// The expired session row is gone, not just ignored.
		var n int
		a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM sessions`).Scan(&n)
		if n != 0 {
			t.Fatalf("%d session rows left", n)
		}
	})
}

func TestLogoutEndsTheSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		copyOf := a.newClient("")
		for k, v := range c.cookies {
			copyOf.cookies[k] = v
		}
		c.do("POST", "/api/logout", nil).want(t, 204, "")
		if len(c.cookies) != 0 {
			t.Fatal("the cookie was not cleared")
		}
		// The token itself is dead, not just forgotten by this browser.
		copyOf.do("GET", "/api/account", nil).want(t, 401, "unauthenticated")
		// Logging out when not signed in is fine.
		c.do("POST", "/api/logout", nil).want(t, 204, "")
	})
}

func TestLastUsedIsWrittenOncePerHour(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		lastUsed := func() time.Time {
			var ms int64
			if err := a.st.Q().QueryRow(context.Background(), `SELECT last_used FROM sessions`).Scan(&ms); err != nil {
				t.Fatal(err)
			}
			return time.UnixMilli(ms)
		}
		t0 := lastUsed()
		for range 5 {
			a.clock.Advance(10 * time.Minute)
			c.do("GET", "/api/account", nil).want(t, 200, "")
		}
		if got := lastUsed(); !got.Equal(t0) {
			t.Fatalf("last used written within the hour: %v -> %v", t0, got)
		}
		a.clock.Advance(15 * time.Minute) // 65 minutes in
		c.do("GET", "/api/account", nil).want(t, 200, "")
		if got := lastUsed(); !got.After(t0) {
			t.Fatal("last used never written")
		}
	})
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		one := a.setup("kazuha", pw)
		two := a.newClient("")
		two.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		two.do("GET", "/api/account", nil).want(t, 200, "")

		one.do("POST", "/api/account/password", map[string]any{"current": "not it at all", "new": "a brand new password"}).want(t, 403, "forbidden")
		one.do("POST", "/api/account/password", map[string]any{"new": "a brand new password"}).want(t, 400, "invalid")
		one.do("POST", "/api/account/password", map[string]any{"current": pw, "new": "short"}).want(t, 400, "invalid")
		one.do("POST", "/api/account/password", map[string]any{"current": pw, "new": "a brand new password"}).want(t, 204, "")

		one.do("GET", "/api/account", nil).want(t, 200, "") // the one that asked stays signed in
		two.do("GET", "/api/account", nil).want(t, 401, "unauthenticated")
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 401, "")
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": "a brand new password"}).want(t, 200, "")
	})
}

func TestAccountProfile(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		r := c.do("GET", "/api/account", nil).want(t, 200, "")
		if r.body["hasPassword"] != true || len(c.do("GET", "/api/account/links", nil).want(t, 200, "").body["links"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
		r = c.do("PATCH", "/api/account", map[string]any{"name": "Kazuha Z", "email": "k@example.test"}).want(t, 200, "")
		if r.user()["name"] != "Kazuha Z" || r.user()["email"] != "k@example.test" {
			t.Fatal(r.raw)
		}
		// The change is visible at once (the user cache was dropped).
		if c.do("GET", "/api/session", nil).user()["name"] != "Kazuha Z" {
			t.Fatal("stale user")
		}
		r = c.do("PATCH", "/api/account", map[string]any{"email": ""}).want(t, 200, "")
		if r.user()["name"] != "Kazuha Z" || r.user()["email"] != "" {
			t.Fatal(r.raw)
		}
		c.do("PATCH", "/api/account", map[string]any{"name": " "}).want(t, 400, "invalid")
		c.do("PATCH", "/api/account", map[string]any{"email": "not an address"}).want(t, 400, "invalid")
		c.do("PATCH", "/api/account", map[string]any{"name": "a\nb"}).want(t, 400, "invalid")
	})
}

func TestInvites(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		member := a.addUser("tang", pw, "member")
		member.do("POST", "/api/invites", nil).want(t, 403, "forbidden")
		member.do("GET", "/api/invites", nil).want(t, 403, "forbidden")
		member.do("GET", "/api/users", nil).want(t, 403, "forbidden")

		r := admin.do("POST", "/api/invites", map[string]any{"role": "member", "days": 7}).want(t, 201, "")
		token, id := r.body["token"].(string), r.body["id"].(string)
		if len(token) < 40 || r.body["role"] != "member" || r.body["created"] == nil || r.body["expires"] == nil {
			t.Fatal(r.raw)
		}
		// Only a hash is kept.
		var n int
		a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM invites WHERE token_hash = ?`, token).Scan(&n)
		if n != 0 {
			t.Fatal("the raw token is stored")
		}
		l := admin.do("GET", "/api/invites", nil).want(t, 200, "").body["invites"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["id"] != id || l[0].(map[string]any)["createdBy"] == nil || l[0].(map[string]any)["token"] != nil {
			t.Fatalf("%v", l)
		}
		admin.do("POST", "/api/invites", map[string]any{"days": 31}).want(t, 400, "invalid")
		admin.do("POST", "/api/invites", map[string]any{"days": 0}).want(t, 400, "invalid")
		admin.do("POST", "/api/invites", map[string]any{"days": -1}).want(t, 400, "invalid")
		admin.do("POST", "/api/invites", map[string]any{"days": nil}).want(t, 201, "")
		admin.do("POST", "/api/invites", map[string]any{"role": "root"}).want(t, 400, "invalid")

		anon := a.newClient("")
		anon.do("POST", "/api/invites/check", map[string]any{"token": "wrong"}).want(t, 404, "not_found")
		ck := anon.do("POST", "/api/invites/check", map[string]any{"token": token}).want(t, 200, "")
		if ck.body["role"] != "member" {
			t.Fatal(ck.raw)
		}
		// A taken username leaves the invite usable.
		anon.do("POST", "/api/invites/accept", map[string]any{"token": token, "username": "tang", "password": pw}).want(t, 409, "exists")
		anon.do("POST", "/api/invites/check", map[string]any{"token": token}).want(t, 200, "")
		anon.do("POST", "/api/invites/accept", map[string]any{"token": token, "username": "new one", "password": pw}).want(t, 400, "invalid")
		acc := anon.do("POST", "/api/invites/accept", map[string]any{"token": token, "username": "Lin", "name": "Lin", "password": pw}).want(t, 201, "")
		if acc.user()["role"] != "member" || acc.user()["username"] != "lin" {
			t.Fatal(acc.raw)
		}
		anon.personalSpace()
		// It worked once.
		other := a.newClient("")
		other.do("POST", "/api/invites/accept", map[string]any{"token": token, "username": "again", "password": pw}).want(t, 404, "not_found")
		other.do("POST", "/api/invites/check", map[string]any{"token": token}).want(t, 404, "not_found")
		if l := admin.do("GET", "/api/invites", nil).body["invites"].([]any); len(l) != 1 { // the one made with days: null
			t.Fatalf("a used invite is listed: %v", l)
		}

		// Expiry and revocation.
		r = admin.do("POST", "/api/invites", map[string]any{"days": 1}).want(t, 201, "")
		a.clock.Advance(25 * time.Hour)
		other.do("POST", "/api/invites/check", map[string]any{"token": r.body["token"]}).want(t, 404, "not_found")
		r = admin.do("POST", "/api/invites", nil).want(t, 201, "") // defaults: member, 7 days
		if r.body["role"] != "member" {
			t.Fatal(r.raw)
		}
		admin.do("DELETE", "/api/invites/"+r.body["id"].(string), nil).want(t, 204, "")
		admin.do("DELETE", "/api/invites/"+r.body["id"].(string), nil).want(t, 404, "not_found")
		other.do("POST", "/api/invites/check", map[string]any{"token": r.body["token"]}).want(t, 404, "not_found")
	})
}

func TestUsersCanBeSearched(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		ids := map[string]string{}
		for _, u := range []struct{ username, name string }{{"tang", "Tang Wei"}, {"tangerine", "橘子"}, {"a_b", ""}, {"axb", "金鱼"}, {"mei", "Mei"}} {
			created, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: u.username, Name: u.name, Role: "member", Password: pw})
			if err != nil {
				t.Fatal(err)
			}
			ids[u.username] = created.ID
			a.clock.Advance(time.Second)
		}
		names := func(path string) []string {
			var out []string
			for _, u := range admin.do("GET", path, nil).want(t, 200, "").body["users"].([]any) {
				out = append(out, u.(map[string]any)["username"].(string))
			}
			return out
		}
		eq := func(got []string, want ...string) {
			t.Helper()
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
		// Without a parameter: everyone, as before.
		eq(names("/api/users"), "kazuha", "tang", "tangerine", "a_b", "axb", "mei")
		// A username or a name, ignoring case; oldest first.
		eq(names("/api/users?q=TANG"), "tang", "tangerine")
		eq(names("/api/users?q=%E6%A9%98"), "tangerine")
		eq(names("/api/users?q=%E9%87%91"), "axb")
		// % and _ are only themselves.
		eq(names("/api/users?q=a_b"), "a_b")
		eq(names("/api/users?q=%25"))
		eq(names("/api/users?q="), "kazuha", "tang", "tangerine", "a_b", "axb", "mei")
		eq(names("/api/users?q=tang&limit=1"), "tang")
		eq(names("/api/users?limit=2"), "kazuha", "tang")
		// enabled=1 leaves out disabled accounts in SQL, so the limit counts only the rest.
		admin.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"disabled": true}).want(t, 200, "")
		eq(names("/api/users?q=tang"), "tang", "tangerine")
		eq(names("/api/users?q=tang&enabled=1"), "tangerine")
		eq(names("/api/users?q=tang&enabled=1&limit=1"), "tangerine")
		eq(names("/api/users?enabled=1&limit=2"), "kazuha", "tangerine")
		eq(names("/api/users?enabled=1"), "kazuha", "tangerine", "a_b", "axb", "mei")
		eq(names("/api/users?enabled=0"), "kazuha", "tang", "tangerine", "a_b", "axb", "mei")
		admin.do("GET", "/api/users?enabled=yes", nil).want(t, 400, "invalid")
		for _, bad := range []string{"limit=0", "limit=201", "limit=x", "limit="} {
			admin.do("GET", "/api/users?"+bad, nil).want(t, 400, "invalid")
		}
		a.addUser("nina", pw, "member").do("GET", "/api/users?q=tang", nil).want(t, 403, "forbidden")
	})
}

func TestUsersAdministration(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tang := a.addUser("tang", pw, "member")
		users := admin.do("GET", "/api/users", nil).want(t, 200, "").body["users"].([]any)
		if len(users) != 2 || users[0].(map[string]any)["username"] != "kazuha" {
			t.Fatalf("%v", users)
		}
		ids := map[string]string{}
		for _, u := range users {
			m := u.(map[string]any)
			ids[m["username"].(string)] = m["id"].(string)
		}
		// The only administrator can neither disable nor demote themself.
		admin.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"disabled": true}).want(t, 409, "conflict")
		admin.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"role": "member"}).want(t, 409, "last_admin")
		admin.do("PATCH", "/api/users/nope", map[string]any{"disabled": true}).want(t, 404, "not_found")
		admin.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"role": "root"}).want(t, 400, "invalid")
		admin.do("PATCH", "/api/users/"+ids["tang"], map[string]any{}).want(t, 200, "")

		// Promote tang: now either may demote the other, but not both.
		r := admin.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"role": "admin"}).want(t, 200, "")
		if r.user()["role"] != "admin" {
			t.Fatal(r.raw)
		}
		tang.do("GET", "/api/users", nil).want(t, 200, "") // the role change is live
		// An administrator may not disable themself, even with another around.
		admin.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"disabled": true}).want(t, 409, "conflict")
		// But may demote themself when another enabled administrator exists.
		admin.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"role": "member"}).want(t, 200, "")
		admin.do("GET", "/api/users", nil).want(t, 403, "forbidden")
		// tang is the last administrator now.
		tang.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"role": "member"}).want(t, 409, "last_admin")
		tang.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"disabled": true}).want(t, 409, "conflict")
		// A disabled administrator does not count: tang cannot demote kazuha's replacement
		// into nothing, and disabling the other admin first leaves tang alone.
		tang.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"role": "admin"}).want(t, 200, "")
		tang.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"disabled": true}).want(t, 200, "")
		admin.do("GET", "/api/account", nil).want(t, 401, "unauthenticated") // disabling ends sessions at once
		tang.putSetting("accounts.disabledData", false).want(t, 200, "")     // else the account signs in to its data (restricted_test.go)
		tang.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"role": "member"}).want(t, 409, "last_admin")
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 401, "unauthenticated")
		tang.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"disabled": false}).want(t, 200, "")
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
	})
}

func TestConcurrentDemotionsKeepAnAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		one := a.setup("kazuha", pw)
		two := a.addUser("tang", pw, "admin")
		ids := map[string]string{}
		for _, u := range one.do("GET", "/api/users", nil).body["users"].([]any) {
			m := u.(map[string]any)
			ids[m["username"].(string)] = m["id"].(string)
		}
		var wg sync.WaitGroup
		codes := make([]int, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			codes[0] = one.do("PATCH", "/api/users/"+ids["tang"], map[string]any{"role": "member"}).code
		}()
		go func() {
			defer wg.Done()
			codes[1] = two.do("PATCH", "/api/users/"+ids["kazuha"], map[string]any{"role": "member"}).code
		}()
		wg.Wait()
		n, _ := store.CountEnabledAdmins(context.Background(), a.st.Q())
		if n != 1 {
			t.Fatalf("%d administrators left (statuses %v)", n, codes)
		}
	})
}

func TestIdentityUnlinkRefusedWhenItIsTheOnlyWayIn(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "one")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		ctx := context.Background()
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", idp.providerBody("one", nil)).want(t, 201, "")
		// An SSO-only account: one linked account, no password.
		u, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "sso", Role: "member", Identity: &auth.IdentityParams{ProviderID: "one", Subject: "s1", Label: "sso@example.test"}})
		if err != nil {
			t.Fatal(err)
		}
		other, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "pw", Role: "member", Password: pw})
		if err != nil {
			t.Fatal(err)
		}
		_ = other
		tok := mustSession(t, a, u.ID)
		c := a.newClient("")
		c.cookies[a.auth.SessionCookieName()] = tok
		r := c.do("GET", "/api/account/links", nil).want(t, 200, "")
		ids := r.body["links"].([]any)
		if len(ids) != 1 || c.do("GET", "/api/account", nil).want(t, 200, "").body["hasPassword"] != false {
			t.Fatal(r.raw)
		}
		idn := ids[0].(map[string]any)
		if idn["label"] != "sso@example.test" || idn["provider"] != "Provider one" || idn["providerId"] != "one" || idn["signin"] != true {
			t.Fatal(r.raw)
		}
		path := "/api/account/links/" + idn["id"].(string)
		c.do("DELETE", path, nil).want(t, 409, "last_method")
		// Someone else's identity id is not found.
		pwc := a.newClient("")
		pwc.do("POST", "/api/login", map[string]any{"identifier": "pw", "password": pw}).want(t, 200, "")
		pwc.do("DELETE", path, nil).want(t, 404, "not_found")
		// With a password set (no current needed: there is none) it can go.
		c.do("POST", "/api/account/password", map[string]any{"current": "x", "new": "a first password"}).want(t, 400, "invalid")
		c.do("POST", "/api/account/password", map[string]any{"new": "a first password"}).want(t, 204, "")
		c.do("DELETE", path, nil).want(t, 204, "")
		if r := c.do("GET", "/api/account/links", nil).want(t, 200, ""); len(r.body["links"].([]any)) != 0 || c.do("GET", "/api/account", nil).want(t, 200, "").body["hasPassword"] != true {
			t.Fatal(r.raw)
		}
	})
}

// mustSession starts a session for a user without a password, as sign-in
// through an identity provider does, by writing the row the way the service
// would: only the hash of the token is stored.
func mustSession(t *testing.T, a *acc, userID string) *http.Cookie {
	t.Helper()
	token := "test-token-" + userID
	sum := sha256.Sum256([]byte(token))
	now := a.clock.Now()
	err := store.InsertSession(context.Background(), a.st.Q(), store.Session{ID: hex.EncodeToString(sum[:]), UserID: userID, Created: now, LastUsed: now,
		// What a sign-in leaves: the proof of the personal home, which the step-up reads.
		Proofs: map[string]store.Proof{store.DefaultTenantID: {Method: store.ProofPassword, At: now.UnixMilli(), Seen: now.UnixMilli()}}})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: a.auth.SessionCookieName(), Value: token}
}

func TestConcurrentAcceptsOfOneInviteHaveOneWinner(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		token := admin.do("POST", "/api/invites", nil).want(t, 201, "").body["token"].(string)
		const n = 6
		var wg sync.WaitGroup
		codes := make([]int, n)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := a.newClient(fmt.Sprintf("198.51.100.%d", i+10))
				codes[i] = c.do("POST", "/api/invites/accept", map[string]any{"token": token, "username": fmt.Sprintf("new%d", i), "password": pw}).code
			}()
		}
		wg.Wait()
		wins := 0
		for _, c := range codes {
			switch c {
			case 201:
				wins++
			case 404:
			default:
				t.Errorf("status %d", c)
			}
		}
		if wins != 1 {
			t.Fatalf("codes %v", codes)
		}
		if len(mustUsers(t, a)) != 2 || len(listDir(t, a.dir+"/spaces")) != 2 {
			t.Fatalf("%d users, spaces %v", len(mustUsers(t, a)), listDir(t, a.dir+"/spaces"))
		}
	})
}

func TestChangesMadeByAnotherProcessReachTheCacheWithinItsLifetime(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		a.setup("kazuha", pw)
		c := a.addUser("tang", pw, "member")
		c.do("GET", "/api/account", nil).want(t, 200, "") // now cached
		// The command-line tool ends the sessions and disables the user behind the server's back.
		if _, err := a.st.Q().Exec(ctx, `DELETE FROM sessions`); err != nil {
			t.Fatal(err)
		}
		c.do("GET", "/api/account", nil).want(t, 200, "") // still served from memory ...
		a.clock.Advance(5*time.Minute + time.Second)
		c.do("GET", "/api/account", nil).want(t, 401, "unauthenticated") // ... but not for longer than the cache's lifetime

		c = a.addUser("lin", pw, "member")
		c.do("GET", "/api/account", nil).want(t, 200, "")
		if err := store.SetDisabled(ctx, a.st.Q(), mustUserID(t, a, "lin"), true); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(5*time.Minute + time.Second)
		c.do("GET", "/api/account", nil).want(t, 401, "unauthenticated")
	})
}
