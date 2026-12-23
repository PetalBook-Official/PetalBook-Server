package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

const (
	clientHeader = "PetalBook-Client"
	numberHeader = "PetalBook-Request-Number"

	chromeUA  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36"
	firefoxUA = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"

	webHeader = "web/b7 (os windows; web b7)"
	appHeader = "desktop/1.2.0 (os windows; bridge 1; web b7)"
)

var requestNumber = regexp.MustCompile(`^[0-9ABCDEFGHJKMNPQRSTVWXYZ]{10}$`)

// signInAs signs a person in from a client that says what it is ("" says nothing).
func signInAs(t *testing.T, a *acc, username, header, ua string) *client {
	t.Helper()
	c := a.newClient("")
	c.headers["User-Agent"] = ua
	if header != "" {
		c.headers[clientHeader] = header
	}
	c.do("POST", "/api/login", good(username)).want(t, 200, "")
	return c
}

// sessionRow is what is kept with the sessions of a person, oldest first.
func sessionRows(t *testing.T, a *acc, username string) []string {
	t.Helper()
	rows, err := a.st.Q().Query(context.Background(), `SELECT s.platform, s.os, s.browser, s.app_version, s.web_build, s.client_day
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE u.username = ? ORDER BY s.created, s.id`, username)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f [6]string
		if err := rows.Scan(&f[0], &f[1], &f[2], &f[3], &f[4], &f[5]); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.Join(f[:], "|"))
	}
	return out
}

// counted is the counts of a day, "client version=people/devices".
func counted(t *testing.T, a *acc, day string) []string {
	t.Helper()
	rows, err := a.st.Q().Query(context.Background(), `SELECT client, version, people, devices FROM site_client_daily WHERE day = ? AND devices > 0`, day)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var c, v string
		var p, d int64
		if err := rows.Scan(&c, &v, &p, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimSpace(c+" "+v)+fmt.Sprintf("=%d/%d", p, d))
	}
	slices.Sort(out)
	return out
}

func wantCounts(t *testing.T, a *acc, day string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := counted(t, a, day); !slices.Equal(got, want) {
		t.Fatalf("%s:\n got %q\nwant %q", day, got, want)
	}
}

func today(a *acc) string { return store.UsageDay(a.clock.Now()) }

func TestEveryAnswerOfTheAPICarriesARequestNumber(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.keepNumber = true
		nobody := a.newClient("")
		nobody.keepNumber = true
		seen := map[string]bool{}
		for _, r := range []result{
			root.do("GET", "/api/session", nil),
			root.do("GET", "/api/nothing/here", nil, numberHeader, "AAAAAAAAAA"),
			root.do("GET", "/api/users/none/sessions", nil, numberHeader, "AAAAAAAAAA"),
			nobody.do("GET", "/api/account", nil),
			// A write with an id is answered through a writer that keeps headers of its own.
			root.do("DELETE", "/api/account/sessions/nope", nil, "PetalBook-Request", "w1"),
			// Refused before the route: a body that is not JSON.
			root.do("POST", "/api/spaces", "x", "Content-Type", "text/plain"),
		} {
			n := r.resp.Header.Get(numberHeader)
			if !requestNumber.MatchString(n) || n == "AAAAAAAAAA" || seen[n] {
				t.Fatalf("number %q of %d %s", n, r.code, r.raw)
			}
			seen[n] = true
			if r.code >= 400 && r.body["request"] != n {
				t.Fatalf("the body says %v, the header %s: %s", r.body["request"], n, r.raw)
			}
			if r.code < 400 && r.body["request"] != nil {
				t.Fatalf("no number in a body that is no error: %s", r.raw)
			}
		}
	})
}

// logBuffer keeps the server's log lines, as JSON.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take gives the request lines written since the last take, and everything written.
func (b *logBuffer) take(t *testing.T) (lines []map[string]any, all string) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	all = b.buf.String()
	b.buf.Reset()
	for _, l := range strings.Split(strings.TrimSpace(all), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) != nil {
			continue
		}
		switch m["msg"] {
		case "request failed", "request refused", "slow request":
			lines = append(lines, m)
		}
	}
	return lines, all
}

func TestARefusedRequestIsOneLineThatNamesNobody(t *testing.T) {
	t.Parallel()
	logs := &logBuffer{}
	opts := accOpts{api: func(o *api.Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) }}
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("quietperson", pw, "member")
		c := signInAs(t, a, "quietperson", appHeader, "SecretAgent/9 "+chromeUA)
		logs.take(t)
		r := c.do("GET", "/api/spaces/secretspace/pages/secretpage?q=secretwords", nil)
		if r.code != 404 {
			t.Fatal(r.code, r.raw)
		}
		lines, _ := logs.take(t)
		if len(lines) != 1 {
			t.Fatal(lines)
		}
		l := lines[0]
		keys := []string{}
		for k := range l {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"client", "level", "ms", "msg", "number", "route", "status", "time", "version"}) {
			t.Fatal(keys)
		}
		if l["msg"] != "request refused" || l["level"] != "INFO" || l["status"] != float64(404) || l["client"] != "desktop.windows" || l["version"] != "1.2.0" ||
			l["route"] != "GET /api/spaces/{space}/pages/{id}" || l["number"] != r.resp.Header.Get(numberHeader) {
			t.Fatal(l)
		}
		text, _ := json.Marshal(l)
		for _, secret := range []string{"secretspace", "secretpage", "secretwords", "SecretAgent", "Mozilla", "quietperson", "198.51.100.7", "/api/spaces/s"} {
			if strings.Contains(string(text), secret) {
				t.Fatalf("%s in %s", secret, text)
			}
		}
		// A header that is no header is "unknown", and never written as it was.
		c.do("GET", "/api/spaces/secretspace/pages/secretpage", nil, clientHeader, "evil/secretwords")
		lines, all := logs.take(t)
		if len(lines) != 1 || lines[0]["client"] != "unknown" || lines[0]["version"] != "" || strings.Contains(all, "evil/") {
			t.Fatal(lines, all)
		}
		// Not signed in, too often, and no such route are not worth a line.
		a.newClient("").do("GET", "/api/account", nil).want(t, 401, "")
		c.do("GET", "/api/nothing/secretpath", nil).want(t, 404, "")
		c.do("GET", "/api/session", nil).want(t, 200, "")
		if lines, _ := logs.take(t); len(lines) != 0 {
			t.Fatal(lines)
		}
	})
}

func TestTheClientIsKeptWithTheSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		// The session the account was made with is not this test's.
		if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM sessions WHERE user_id = ?`, mustUserID(t, a, "ada")); err != nil {
			t.Fatal(err)
		}
		day := today(a)
		// A sign-in without the header (one that ends in a navigation) has nothing until a request says it.
		c := signInAs(t, a, "ada", "", chromeUA)
		if got := sessionRows(t, a, "ada"); !slices.Equal(got, []string{"|||||"}) {
			t.Fatal(got)
		}
		c.headers[clientHeader] = "desktop/unknown (os windows)"
		c.do("GET", "/api/session", nil).want(t, 200, "")
		if got := sessionRows(t, a, "ada"); !slices.Equal(got, []string{"desktop|windows||||" + day}) {
			t.Fatal(got)
		}
		// What was not known yet is filled in at once.
		c.headers[clientHeader] = appHeader
		c.do("GET", "/api/session", nil).want(t, 200, "")
		want := "desktop|windows||1.2.0|b7|" + day
		if got := sessionRows(t, a, "ada"); !slices.Equal(got, []string{want}) {
			t.Fatal(got)
		}
		// A change within the hour waits; a request that says nothing, or nonsense, changes nothing.
		c.headers[clientHeader] = "desktop/1.3.0 (os windows; web b8)"
		c.do("GET", "/api/session", nil).want(t, 200, "")
		c.do("GET", "/api/session", nil, clientHeader, "").want(t, 200, "")
		c.do("GET", "/api/session", nil, clientHeader, "desktop/<1>").want(t, 200, "")
		if got := sessionRows(t, a, "ada"); !slices.Equal(got, []string{want}) {
			t.Fatal(got)
		}
		// Later requests of the hour write nothing: what is changed behind the server's back stays.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE sessions SET web_build = 'kept' WHERE platform = 'desktop'`); err != nil {
			t.Fatal(err)
		}
		c.headers[clientHeader] = appHeader
		for range 3 {
			c.do("GET", "/api/session", nil).want(t, 200, "")
		}
		if got := sessionRows(t, a, "ada"); !slices.Equal(got, []string{"desktop|windows||1.2.0|kept|" + day}) {
			t.Fatal(got)
		}
		a.clock.Advance(61 * time.Minute)
		c.headers[clientHeader] = "desktop/1.3.0 (os windows; web b8)"
		c.do("GET", "/api/session", nil).want(t, 200, "")
		if got := sessionRows(t, a, "ada"); !slices.Equal(got, []string{"desktop|windows||1.3.0|b8|" + day}) {
			t.Fatal(got)
		}
		// Signing in with the header keeps it at once; a browser is read from the User-Agent.
		signInAs(t, a, "ada", webHeader, firefoxUA)
		if got := sessionRows(t, a, "ada"); len(got) != 2 || got[1] != "web|windows|firefox|b7|b7|" {
			t.Fatal(got)
		}
	})
}

// What a client says of itself opens nothing.
func TestTheClientHeaderChangesNoPermission(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("mel", pw, "member")
		for _, h := range []string{"", appHeader, webHeader, "desktop/1 (os other)", "root/admin", strings.Repeat("x", 4000)} {
			c := signInAs(t, a, "mel", h, chromeUA)
			c.do("GET", "/api/admin/usage/clients", nil).want(t, 403, "forbidden")
			c.do("GET", "/api/users", nil).want(t, 403, "forbidden")
			c.do("GET", "/api/account", nil).want(t, 200, "")
			c.do("GET", "/api/session", nil, clientHeader, h, clientHeader, h).want(t, 200, "")
		}
		a.newClient("").do("GET", "/api/account", nil, clientHeader, appHeader).want(t, 401, "")
	})
}

func TestPeopleAndDevicesAreCountedOnceADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour) // the set-up's own day is left behind
		day := today(a)
		// One person with two browsers and an app.
		chrome := signInAs(t, a, "ada", webHeader, chromeUA)
		firefox := signInAs(t, a, "ada", webHeader, firefoxUA)
		app := signInAs(t, a, "ada", appHeader, chromeUA)
		for _, c := range []*client{chrome, firefox, app, chrome, app} {
			c.do("GET", "/api/session", nil).want(t, 200, "")
		}
		full := []string{"=1/3", "app=1/1", "web=1/2", "web.chrome=1/1", "web.firefox=1/1", "desktop.windows=1/1", "desktop.windows 1.2.0=1/1"}
		wantCounts(t, a, day, full...)
		// Signing out and in again on the same day adds a device, not a person.
		app.do("POST", "/api/logout", nil).want(t, 204, "")
		signInAs(t, a, "ada", appHeader, chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		wantCounts(t, a, day, "=1/4", "app=1/2", "web=1/2", "web.chrome=1/1", "web.firefox=1/1", "desktop.windows=1/2", "desktop.windows 1.2.0=1/2")
		// An update in the day is a new version of the same device.
		a.clock.Advance(2 * time.Hour)
		chrome.do("GET", "/api/session", nil, clientHeader, "web/b8 (os windows; web b8)").want(t, 200, "")
		wantCounts(t, a, day, "=1/4", "app=1/2", "web=1/2", "web.chrome=1/1", "web.firefox=1/1", "desktop.windows=1/2", "desktop.windows 1.2.0=1/2")
		// Past midnight UTC it is another day.
		a.clock.Advance(24*time.Hour - a.clock.Now().Sub(a.clock.Now().Truncate(24*time.Hour)) - time.Minute)
		chrome.do("GET", "/api/session", nil).want(t, 200, "")
		a.clock.Advance(2 * time.Minute)
		chrome.do("GET", "/api/session", nil).want(t, 200, "")
		if today(a) == day {
			t.Fatal("still the same day")
		}
		wantCounts(t, a, today(a), "=1/1", "web=1/1", "web.chrome=1/1")
		// A request that says nothing (a picture, say) is counted as what the session is known to be.
		firefox.do("GET", "/api/session", nil, clientHeader, "").want(t, 200, "")
		wantCounts(t, a, today(a), "=1/2", "web=1/2", "web.chrome=1/1", "web.firefox=1/1")
	})
}

func TestAVersionNotYetKnownIsMovedNotCountedTwice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		day := today(a)
		c := signInAs(t, a, "ada", "", chromeUA)
		c.do("GET", "/api/session", nil).want(t, 200, "")
		wantCounts(t, a, day, "=1/1", "unknown=1/1")
		c.do("GET", "/api/session", nil, clientHeader, "desktop/unknown (os macos)").want(t, 200, "")
		wantCounts(t, a, day, "=1/1", "app=1/1", "desktop.macos=1/1", "desktop.macos unknown=1/1")
		c.do("GET", "/api/session", nil, clientHeader, "desktop/2.0 (os macos)").want(t, 200, "")
		wantCounts(t, a, day, "=1/1", "app=1/1", "desktop.macos=1/1", "desktop.macos 2.0=1/1")
	})
}

func TestTokensAreNotCounted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tok := root.do("POST", "/api/account/tokens", map[string]any{"name": "t", "expiresDays": 1, "spaces": []string{root.personalSpace()}}).want(t, 201, "")
		a.clock.Advance(48 * time.Hour)
		api := a.newClient("")
		api.do("GET", "/api/spaces", nil, "Authorization", "Bearer "+tok.body["secret"].(string), clientHeader, appHeader).want(t, 200, "")
		wantCounts(t, a, today(a))
	})
}

func TestAPersonsSessionsSayTheirClient(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.addUser("bo", pw, "member")
		app := signInAs(t, a, "ada", appHeader, chromeUA)
		a.clock.Advance(time.Minute)
		old := signInAs(t, a, "ada", "", firefoxUA)
		a.clock.Advance(time.Minute)
		web := signInAs(t, a, "ada", webHeader, firefoxUA)
		list := func(c *client, path string) []map[string]any {
			t.Helper()
			var out []map[string]any
			for _, v := range c.do("GET", path, nil).want(t, 200, "").body["sessions"].([]any) {
				out = append(out, v.(map[string]any))
			}
			return out
		}
		mine := list(web, "/api/account/sessions")
		// ada's own sign-ins: the ones addUser made are there too, at the end.
		if len(mine) < 3 || mine[0]["current"] != true || mine[1]["current"] != false {
			t.Fatal(mine)
		}
		if got := jsonText(mine[0]["client"]); got != `{"browser":"firefox","build":"b7","os":"windows","platform":"web","version":"b7"}` {
			t.Fatal(got)
		}
		if got := jsonText(mine[2]["client"]); got != `{"browser":"","build":"b7","os":"windows","platform":"desktop","version":"1.2.0"}` {
			t.Fatal(got)
		}
		if v, ok := mine[1]["client"]; !ok || v != nil {
			t.Fatalf("nothing known is null: %v", mine[1])
		}
		for _, k := range []string{"id", "userAgent", "method", "created", "lastUsed"} {
			if s, _ := mine[0][k].(string); s == "" {
				t.Fatal(k, mine[0])
			}
		}
		// The administrator sees the same, and the look is on record once an hour.
		uid := mustUserID(t, a, "ada")
		for range 3 {
			if got := list(root, "/api/users/"+uid+"/sessions"); got[0]["client"] == nil {
				t.Fatal(got)
			}
		}
		list(root, "/api/users/"+mustUserID(t, a, "root")+"/sessions")
		rows := root.audit(t, "sessions_viewed")
		if len(rows) != 1 || rows[0]["actor"] == "" {
			t.Fatal(rows)
		}
		a.clock.Advance(61 * time.Minute)
		list(root, "/api/users/"+uid+"/sessions")
		if rows := root.audit(t, "sessions_viewed"); len(rows) != 2 {
			t.Fatal(rows)
		}
		// Another person's session is not there to end.
		bo := signInAs(t, a, "bo", webHeader, chromeUA)
		id := mine[2]["id"].(string)
		bo.do("DELETE", "/api/account/sessions/"+id, nil).want(t, 404, "not_found")
		app.do("GET", "/api/account", nil).want(t, 200, "")
		// Ending one; ending all the others.
		web.do("DELETE", "/api/account/sessions/"+id, nil).want(t, 204, "")
		app.do("GET", "/api/account", nil).want(t, 401, "")
		web.do("DELETE", "/api/account/sessions/"+id, nil).want(t, 404, "not_found")
		n := len(list(web, "/api/account/sessions"))
		r := web.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		if r.body["ended"] != float64(n-1) {
			t.Fatal(r.raw, n)
		}
		if r := old.do("GET", "/api/account", nil).want(t, 401, ""); r.body["reason"] != "signed_out_elsewhere" {
			t.Fatal(r.raw)
		}
		if got := list(web, "/api/account/sessions"); len(got) != 1 || got[0]["current"] != true {
			t.Fatal(got)
		}
		by := 0
		for _, row := range root.audit(t, "sessions_ended") {
			if d, _ := row["detail"].(map[string]any); d["by"] == "self" {
				by++
			}
		}
		if by != 2 {
			t.Fatal("audit rows by self:", by)
		}
		// The current one may be ended too.
		cur := list(web, "/api/account/sessions")[0]["id"].(string)
		web.do("DELETE", "/api/account/sessions/"+cur, nil).want(t, 204, "")
		web.do("GET", "/api/account", nil).want(t, 401, "")
	})
}

func TestASignInIsOnRecordWithItsClient(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(time.Second)
		signInAs(t, a, "ada", appHeader, chromeUA)
		a.clock.Advance(time.Second)
		bad := a.newClient("")
		bad.do("POST", "/api/login", map[string]any{"identifier": "ada", "password": "wrong password here"}, clientHeader, webHeader, "User-Agent", chromeUA)
		in := root.audit(t, "login")[0]["detail"].(map[string]any)
		if in["client"] != "desktop.windows" || in["clientVersion"] != "1.2.0" {
			t.Fatal(in)
		}
		failed := root.audit(t, "login_failed")[0]["detail"].(map[string]any)
		if failed["client"] != "web.chrome" || failed["clientVersion"] != nil {
			t.Fatal(failed)
		}
		a.clock.Advance(time.Second)
		signInAs(t, a, "ada", "", chromeUA)
		if d := root.audit(t, "login")[0]["detail"].(map[string]any); d["client"] != nil {
			t.Fatal(d)
		}
	})
}

func TestFeedbackSaysTheClient(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		send := func(header string) any {
			t.Helper()
			a.clock.Advance(time.Second)
			id := root.do("POST", "/api/feedback", map[string]any{"to": "site", "kind": "idea", "text": "x", "diagnostics": true}, clientHeader, header, "User-Agent", chromeUA).
				want(t, 201, "").body["id"].(string)
			d := root.do("GET", "/api/admin/feedback/"+id, nil).want(t, 200, "").body["diagnostics"].(map[string]any)
			if d["userAgent"] != chromeUA {
				t.Fatal(d)
			}
			v, ok := d["client"]
			if !ok {
				t.Fatal(d)
			}
			return v
		}
		if got := jsonText(send(appHeader)); got != `{"browser":"","build":"b7","os":"windows","platform":"desktop","version":"1.2.0"}` {
			t.Fatal(got)
		}
		if got := send(""); got != nil {
			t.Fatal(got)
		}
	})
}

type overviewN struct{ People, Devices, AppPeople, BrowserPeople int64 }

type overviewRow struct {
	Client, Version, State, FirstSeen string
	Now                               struct{ People, Devices int64 }
	Before                            *struct{ People, Devices int64 }
	Days                              []int64
}

type overviewResp struct {
	Enabled     bool
	Since       *string
	Day, Period string
	Total       struct {
		Now    overviewN
		Before *overviewN
	}
	Series []struct {
		Day                                         string
		People, Devices, AppDevices, BrowserDevices int64
	}
	Clients, Versions []overviewRow
}

func overviewOf(t *testing.T, c *client, query string) overviewResp {
	t.Helper()
	r := c.do("GET", "/api/admin/usage/clients"+query, nil).want(t, 200, "")
	var out overviewResp
	if err := json.Unmarshal([]byte(r.raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (u overviewResp) row(client, version string) overviewRow {
	rows := u.Versions
	if version == "" {
		rows = u.Clients
	}
	for _, r := range rows {
		if r.Client == client && r.Version == version {
			return r
		}
	}
	return overviewRow{}
}

func TestTheUsageOverview(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.addUser("bo", pw, "member")
		// The administrator's own session says nothing and is not used on the days below.
		sweep := func() {
			t.Helper()
			if err := a.mgr.SweepClientUsage(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		use := func(user, header string) {
			t.Helper()
			signInAs(t, a, user, header, chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		}
		boss := func() *client { return signInAs(t, a, "root", webHeader, firefoxUA) }
		a.clock.Advance(30 * 24 * time.Hour)
		first := today(a)
		use("ada", "desktop/1.0 (os windows)")
		a.clock.Advance(24 * time.Hour)
		sweep()
		a.clock.Advance(8 * 24 * time.Hour)
		use("ada", "desktop/1.1 (os windows)")
		use("bo", webHeader)
		a.clock.Advance(24 * time.Hour)
		sweep()
		yesterday := store.UsageDay(a.clock.Now().AddDate(0, 0, -1))
		use("bo", webHeader)
		b := boss()
		u := overviewOf(t, b, "")
		if !u.Enabled || u.Period != "today" || u.Day != today(a) || u.Since == nil || *u.Since != first {
			t.Fatalf("%+v", u)
		}
		if u.Total.Now != (overviewN{People: 2, Devices: 2, AppPeople: 0, BrowserPeople: 2}) {
			t.Fatalf("today: %+v", u.Total.Now)
		}
		if u.Total.Before == nil || *u.Total.Before != (overviewN{People: 2, Devices: 2, AppPeople: 1, BrowserPeople: 1}) {
			t.Fatalf("yesterday (%s): %+v", yesterday, u.Total.Before)
		}
		if len(u.Series) != 30 || u.Series[29].Day != today(a) || u.Series[28].Day != yesterday || u.Series[28].AppDevices != 1 || u.Series[28].BrowserDevices != 1 {
			t.Fatalf("%+v", u.Series)
		}
		v1, v11 := u.row("desktop.windows", "1.0"), u.row("desktop.windows", "1.1")
		if v1.State != "leaving" || v1.FirstSeen != first || v11.State != "new" || len(v11.Days) != 30 || v11.Days[28] != 1 || v11.Now.People != 0 || v11.Before == nil || v11.Before.People != 1 {
			t.Fatalf("%+v %+v", v1, v11)
		}
		if u.row("web.chrome", "").Now.People != 1 || u.row("web.firefox", "").Now.People != 1 {
			t.Fatalf("%+v", u.Clients)
		}
		for _, r := range u.Versions {
			if strings.HasPrefix(r.Client, "web") {
				t.Fatal("browsers have no versions", r)
			}
		}
		// Seven days: distinct people with a session used in them, and nobody twice.
		u = overviewOf(t, b, "?period=days7")
		if u.Total.Now.People != 3 || u.Total.Now.AppPeople != 1 || u.Total.Now.BrowserPeople != 2 || u.Total.Now.Devices != 4 {
			t.Fatalf("7 days: %+v", u.Total.Now)
		}
		if u.Total.Before != nil {
			t.Fatalf("there is no count of the seven days before: %+v", u.Total.Before)
		}
		if u.row("desktop.windows", "1.1").Now.Devices != 1 {
			t.Fatalf("%+v", u.Versions)
		}
		u = overviewOf(t, b, "?period=days30")
		if u.Total.Now.People != 3 || u.row("desktop.windows", "1.0").Now.People != 1 || u.Total.Before != nil {
			t.Fatalf("30 days: %+v %+v", u.Total, u.Versions)
		}
		// A week later what the sweep wrote for that day is "before".
		a.clock.Advance(24 * time.Hour)
		sweep()
		a.clock.Advance(6 * 24 * time.Hour)
		b = boss()
		u = overviewOf(t, b, "?period=days7")
		if u.Total.Before == nil || *u.Total.Before != (overviewN{People: 3, Devices: 4, AppPeople: 1, BrowserPeople: 2}) {
			t.Fatalf("7 days before: %+v", u.Total.Before)
		}
		b.do("GET", "/api/admin/usage/clients?period=year", nil).want(t, 400, "invalid")
		// Thirteen months, then they go.
		a.clock.Advance(400 * 24 * time.Hour)
		if _, err := store.PruneClientUsage(context.Background(), a.st.Q(), a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		wantCounts(t, a, first)
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM site_client_daily`).Scan(&n); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	})
}

func TestTheUsageOverviewTurnedOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("usage.overview", false).want(t, 200, "")
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		c := signInAs(t, a, "ada", appHeader, chromeUA)
		c.do("GET", "/api/session", nil).want(t, 200, "")
		// The session still says what it is (the list of devices), and nothing is counted.
		if got := sessionRows(t, a, "ada"); got[len(got)-1] != "desktop|windows||1.2.0|b7|" {
			t.Fatal(got)
		}
		wantCounts(t, a, today(a))
		if err := a.mgr.SweepClientUsage(context.Background()); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM site_client_daily WHERE day >= ?`, store.UsageDay(a.clock.Now().AddDate(0, 0, -1))).Scan(&n); err != nil || n != 0 {
			t.Fatal(n, err)
		}
		r := signInAs(t, a, "root", "", chromeUA).do("GET", "/api/admin/usage/clients", nil).want(t, 200, "")
		if jsonText(r.body) != `{"enabled":false}` {
			t.Fatal(r.raw)
		}
	})
}

func TestTheUsageOverviewIsForSiteAdministratorsOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admA.do("GET", "/api/admin/usage/clients", nil).want(t, 403, "forbidden")
		f.memA.do("GET", "/api/admin/usage/clients", nil).want(t, 403, "forbidden")
		f.root.do("GET", "/api/admin/usage/clients", nil).want(t, 200, "")
		// Nor in an organisation's console, even for a site administrator.
		f.root.do("GET", "/api/admin/usage/clients?scope=tenant:"+f.tenA, nil).want(t, 403, "")
		a.newClient("").do("GET", "/api/admin/usage/clients", nil).want(t, 401, "")
		f.admA.do("GET", "/api/admin/usage/versions", nil).want(t, 403, "forbidden")
		f.memA.do("GET", "/api/admin/usage/versions", nil).want(t, 403, "forbidden")
		f.root.do("GET", "/api/admin/usage/versions", nil).want(t, 200, "")
		f.root.do("GET", "/api/admin/usage/versions?scope=tenant:"+f.tenA, nil).want(t, 403, "")
		a.newClient("").do("GET", "/api/admin/usage/versions", nil).want(t, 401, "")
		// An organisation's administrator sees no person's sessions either.
		f.admA.do("GET", "/api/users/"+mustUserID(t, a, "mem-b")+"/sessions", nil).want(t, 404, "not_found")
	})
}

func TestAtMostTwoHundredVersionsADayAreKeptApart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		day := today(a)
		for i := range 200 {
			if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO site_client_daily(day, client, version, people, devices) VALUES (?, 'ios', ?, 1, 1)`, day, fmt.Sprint(i)); err != nil {
				t.Fatal(err)
			}
		}
		signInAs(t, a, "ada", "desktop/9.9 (os linux)", chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		signInAs(t, a, "ada", "ios/7", chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		got := counted(t, a, day)
		for _, want := range []string{"desktop.linux other=1/1", "desktop.linux=1/1", "ios 7=2/2"} {
			if !slices.Contains(got, want) {
				t.Fatalf("%s missing in %v", want, got[len(got)-10:])
			}
		}
		if slices.Contains(got, "desktop.linux 9.9=1/1") {
			t.Fatal("a version past the cap is kept apart")
		}
	})
}

func TestASpacesOwnerSeesItsSitesOpenings(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		sid := f.space(f.admA, "Ours")
		trafficSite(t, f.a, f.admA, sid, "ours-site", "PNG", "PDF")
		f.add(sid, 0, store.Traffic{Sent: 10, Views: 3})
		f.add(sid, 1, store.Traffic{Sent: 5, Views: 1})
		mine := f.admA.do("GET", "/api/spaces/"+sid+"/publishing/traffic", nil).want(t, 200, "")
		theirs := f.root.do("GET", "/api/admin/publishing/traffic/"+sid, nil).want(t, 200, "")
		if jsonText(mine.body) != jsonText(theirs.body) {
			t.Fatalf("%s\n%s", mine.raw, theirs.raw)
		}
		f.memA.do("GET", "/api/spaces/"+sid+"/publishing/traffic", nil).want(t, 404, "not_found")
		f.admB.do("GET", "/api/spaces/"+sid+"/publishing/traffic", nil).want(t, 404, "not_found")
		f.admA.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "mem-a", "role": "editor"}).want(t, 201, "")
		f.memA.do("GET", "/api/spaces/"+sid+"/publishing/traffic", nil).want(t, 403, "no_permission")
		// A person's own space too.
		own := f.dual.personalSpace()
		trafficSite(t, f.a, f.dual, own, "dual-site", "PNG", "PDF")
		f.dual.do("GET", "/api/spaces/"+own+"/publishing/traffic", nil).want(t, 200, "")
	})
}

// After a restart nothing is remembered of who was counted: the person's other sessions say it.
func TestAPersonIsNotCountedAgainAfterARestart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		signInAs(t, a, "ada", appHeader, chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		a.st.ForgetCountedClients()
		signInAs(t, a, "ada", appHeader, chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		wantCounts(t, a, today(a), "=1/2", "app=1/2", "desktop.windows=1/2", "desktop.windows 1.2.0=1/2")
	})
}

// Sessions of one person used at the same moment count them once.
func TestSessionsUsedAtOnceCountAPersonOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		var cs []*client
		for range 4 {
			cs = append(cs, signInAs(t, a, "ada", appHeader, chromeUA))
		}
		var wg sync.WaitGroup
		for _, c := range cs {
			wg.Add(2)
			for range 2 {
				go func() {
					defer wg.Done()
					req := httptest.NewRequest("GET", "/api/session", nil)
					req.Host = strings.TrimPrefix(a.public, "https://")
					req.Header.Set(clientHeader, appHeader)
					for _, ck := range c.cookies {
						req.AddCookie(ck)
					}
					a.h.ServeHTTP(httptest.NewRecorder(), req)
				}()
			}
		}
		wg.Wait()
		wantCounts(t, a, today(a), "=1/4", "app=1/4", "desktop.windows=1/4", "desktop.windows 1.2.0=1/4")
	})
}

// A token, a view as a person and the session of a disabled account do not reach the person's sessions, and a
// disabled account's session is not counted.
func TestWhoDoesNotReachThePersonsSessions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		a.clock.Advance(48 * time.Hour)
		c := f.signIn(t)
		c.do("GET", "/api/session", nil, clientHeader, appHeader).want(t, 200, "")
		wantCounts(t, a, today(a))
		for _, r := range []result{
			c.do("GET", "/api/account/sessions", nil),
			c.do("DELETE", "/api/account/sessions", nil),
		} {
			if r.code != 403 {
				t.Fatal(r.code, r.raw)
			}
		}
		root := signInAs(t, a, "root", "", chromeUA)
		tok := root.do("POST", "/api/account/tokens", map[string]any{"name": "t", "expiresDays": 1, "spaces": []string{root.personalSpace()}}).want(t, 201, "")
		auth := []string{"Authorization", "Bearer " + tok.body["secret"].(string)}
		a.newClient("").do("GET", "/api/account/sessions", nil, auth...).want(t, 403, "token_scope")
		a.newClient("").do("DELETE", "/api/account/sessions", nil, auth...).want(t, 403, "token_scope")
		root.do("GET", "/api/account/sessions", nil, viewAsHeader, "va_x").want(t, 403, "view_as_read_only")
	})
}

// The session carried to an organisation's host is the same device: its client goes with it, and it is not
// counted again that day.
func TestTheClientGoesWithASessionToAnotherHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		newTenFx(t, a)
		a.clock.Advance(48 * time.Hour)
		app := a.signedInOn(t, "", "dual")
		app.do("GET", "/api/session", nil, clientHeader, appHeader).want(t, 200, "")
		path := handoff(t, app, acmeHost)
		acme := a.on(acmeHost)
		if r := redeem(acme, path); r.code != http.StatusSeeOther {
			t.Fatal(r.code, r.raw)
		}
		acme.do("GET", "/api/session", nil).want(t, 200, "")
		got := sessionRows(t, a, "dual")
		if n := strings.Count(strings.Join(got, "\n"), "desktop|windows||1.2.0|b7|"+today(a)); n != 2 {
			t.Fatal(got)
		}
		wantCounts(t, a, today(a), "=1/1", "app=1/1", "desktop.windows=1/1", "desktop.windows 1.2.0=1/1")
	})
}

// A person's account data says which app and version their sign-ins were from; a row nobody signed in for says
// nothing of who tried.
func TestTheAccountDataSaysTheClient(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		// A try on the account that nobody signed in for.
		at := a.clock.Now()
		if err := store.InsertAudit(context.Background(), a.st.Q(), []store.AuditRow{{ID: store.NewAuditID(at), At: at, Kind: "login_failed", Category: "signins",
			UserID: mustUserID(t, a, "ada"), Username: "ada", Detail: `{"client":"desktop.windows","clientVersion":"1.2.0"}`}}); err != nil {
			t.Fatal(err)
		}
		c := signInAs(t, a, "ada", appHeader, chromeUA)
		a.auth.FlushAudit(context.Background())
		id := jobIDOf(c.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, c, id)
		raw := c.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "").raw
		var si struct {
			Events []struct {
				Event  string         `json:"event"`
				By     string         `json:"by"`
				Detail map[string]any `json:"detail"`
			} `json:"events"`
			OpenSessions []struct {
				Client     string            `json:"client"`
				ClientInfo map[string]string `json:"clientInfo"`
			} `json:"openSessions"`
		}
		if err := json.Unmarshal([]byte(unzipped(t, []byte(raw))["sign-ins.json"]), &si); err != nil {
			t.Fatal(err)
		}
		said, failed := false, false
		for _, s := range si.OpenSessions {
			said = said || s.Client == "web" && s.ClientInfo["platform"] == "desktop" && s.ClientInfo["version"] == "1.2.0"
		}
		if !said {
			t.Fatalf("open sessions: %+v", si.OpenSessions)
		}
		said = false
		for _, e := range si.Events {
			said = said || e.Event == "login" && e.Detail["client"] == "desktop.windows" && e.Detail["clientVersion"] == "1.2.0"
			if e.Event == "login_failed" {
				failed = true
				if e.Detail["client"] != nil || e.Detail["clientVersion"] != nil {
					t.Fatalf("a try by nobody signed in: %+v", e)
				}
			}
		}
		if !said || !failed {
			t.Fatalf("events: %+v", si.Events)
		}
	})
}

// While the overview is off nobody is counted, and turning it on again brings back nobody who was not: the total
// says what the rows say, and the day before, when nothing was counted, is no day to compare with.
func TestTheUsageOverviewOffAndOnAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.addUser("bo", pw, "member")
		a.clock.Advance(48 * time.Hour)
		signInAs(t, a, "bo", "desktop/1.0 (os windows)", chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		a.clock.Advance(20 * 24 * time.Hour)
		signInAs(t, a, "root", webHeader, chromeUA).putSetting("usage.overview", false).want(t, 200, "")
		a.clock.Advance(8 * 24 * time.Hour)
		signInAs(t, a, "ada", appHeader, chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		signInAs(t, a, "bo", "desktop/1.0 (os windows)", chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		a.clock.Advance(24 * time.Hour)
		root := signInAs(t, a, "root", webHeader, chromeUA)
		root.putSetting("usage.overview", true).want(t, 200, "")
		for range 2 { // before and after the sweep has written the day that ended
			u := overviewOf(t, root, "?period=days7")
			var devices int64
			for _, c := range u.Clients {
				devices += c.Now.Devices
			}
			if u.Total.Now != (overviewN{People: 1, Devices: 1, BrowserPeople: 1}) || devices != u.Total.Now.Devices {
				t.Fatalf("7 days: %+v, rows %+v", u.Total.Now, u.Clients)
			}
			if u = overviewOf(t, root, ""); u.Total.Now.People != 1 || u.Total.Before != nil {
				t.Fatalf("today: %+v before %+v", u.Total.Now, u.Total.Before)
			}
			for _, c := range append(u.Clients, u.Versions...) {
				if c.Before != nil {
					t.Fatalf("before: %+v", c)
				}
			}
			if err := a.mgr.SweepClientUsage(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// A session that changed to an old version while the overview was off is one of that version's people: it is not
// one that nobody uses any more.
func TestAVersionWithPeopleIsNotLeaving(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.addUser("bo", pw, "member")
		a.clock.Advance(48 * time.Hour)
		for _, v := range []string{"1.0", "0.9"} {
			signInAs(t, a, "bo", "desktop/"+v+" (os windows)", chromeUA).do("GET", "/api/session", nil).want(t, 200, "")
		}
		a.clock.Advance(9 * 24 * time.Hour)
		ada := signInAs(t, a, "ada", "desktop/2.0 (os windows)", chromeUA)
		ada.do("GET", "/api/session", nil).want(t, 200, "")
		root := signInAs(t, a, "root", webHeader, chromeUA)
		root.putSetting("usage.overview", false).want(t, 200, "")
		a.clock.Advance(2 * time.Hour)
		ada.do("GET", "/api/session", nil, clientHeader, "desktop/1.0 (os windows)").want(t, 200, "")
		root = signInAs(t, a, "root", webHeader, chromeUA)
		root.putSetting("usage.overview", true).want(t, 200, "")
		if v := overviewOf(t, root, "?period=days7").row("desktop.windows", "1.0"); v.Now.People != 1 {
			t.Fatalf("%+v", v)
		}
		for _, period := range []string{"today", "days7", "days30"} {
			u := overviewOf(t, root, "?period="+period)
			if v, old := u.row("desktop.windows", "1.0"), u.row("desktop.windows", "0.9"); v.State != "" || old.State != "leaving" {
				t.Fatalf("%s: %+v %+v", period, v, old)
			}
		}
	})
}

// serveUnder answers a request of c under ctx, and gives the status.
func serveUnder(ctx context.Context, a *acc, c *client, path, header string) int {
	req := httptest.NewRequestWithContext(ctx, "GET", path, nil)
	req.Host = strings.TrimPrefix(a.public, "https://")
	req.Header.Set(clientHeader, header)
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec.Code
}

// What a request says of its client is kept though the request was given up.
func TestTheClientOfACancelledRequestIsKept(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		c := signInAs(t, a, "ada", "", chromeUA)
		c.do("GET", "/api/session", nil).want(t, 200, "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		serveUnder(ctx, a, c, "/api/session", appHeader)
		for range 2 { // before the next request, and after it
			if got := sessionRows(t, a, "ada"); got[len(got)-1] != "desktop|windows||1.2.0|b7|"+today(a) {
				t.Fatal(got)
			}
			wantCounts(t, a, today(a), "=1/1", "app=1/1", "desktop.windows=1/1", "desktop.windows 1.2.0=1/1")
			c.do("GET", "/api/session", nil, clientHeader, appHeader).want(t, 200, "")
		}
	})
}

// A client that could not be written refuses no request, and the next request writes it.
func TestAClientThatCouldNotBeWrittenIsWrittenLater(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("ada", pw, "member")
		a.clock.Advance(48 * time.Hour)
		c := signInAs(t, a, "ada", appHeader, chromeUA)
		c.do("GET", "/api/session", nil).want(t, 200, "")
		a.clock.Advance(2 * time.Hour)
		rename := func(from, to string) {
			t.Helper()
			if _, err := a.st.Q().Exec(context.Background(), `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
				t.Fatal(err)
			}
		}
		const next = "desktop/1.3.0 (os windows; web b8)"
		rename("site_client_daily", "elsewhere")
		for range 2 {
			c.do("GET", "/api/session", nil, clientHeader, next).want(t, 200, "")
		}
		rename("elsewhere", "site_client_daily")
		c.do("GET", "/api/session", nil, clientHeader, next).want(t, 200, "")
		if got := sessionRows(t, a, "ada"); got[len(got)-1] != "desktop|windows||1.3.0|b8|"+today(a) {
			t.Fatal(got)
		}
		wantCounts(t, a, today(a), "=1/1", "app=1/1", "desktop.windows=1/1", "desktop.windows 1.2.0=1/1", "desktop.windows 1.3.0=1/1")
	})
}

// A client that went away is no failure of the server's; a fault, a deadline and a shutdown of the server's are.
func TestARequestTheClientGaveUpGetsNoLine(t *testing.T) {
	t.Parallel()
	logs := &logBuffer{}
	opts := accOpts{api: func(o *api.Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) }}
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		root := signInAs(t, a, "root", webHeader, chromeUA)
		root.do("GET", "/api/session", nil).want(t, 200, "")
		if _, err := a.st.Q().Exec(context.Background(), `ALTER TABLE site_client_daily RENAME TO elsewhere`); err != nil {
			t.Fatal(err)
		}
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		late, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		base, stop := context.WithCancelCause(context.Background())
		stop(http.ErrServerClosed)
		closing, cancel := context.WithCancel(base)
		defer cancel()
		for _, c := range []struct {
			name string
			ctx  context.Context
			want int
		}{{"gone", gone, 0}, {"live", context.Background(), 1}, {"late", late, 1}, {"closing", closing, 1}} {
			logs.take(t)
			if code := serveUnder(c.ctx, a, root, "/api/admin/usage/clients", webHeader); code < 400 {
				t.Fatal(c.name, code)
			}
			lines, all := logs.take(t)
			numbered := 0
			for _, l := range lines {
				if l["number"] != nil {
					numbered++
				}
			}
			// (The error itself is a line too, when there is one.)
			if numbered != c.want || c.want == 0 && len(lines) != 0 {
				t.Fatalf("%s: %d lines, want %d: %s", c.name, numbered, c.want, all)
			}
		}
	})
}

// A body that did not come within the server's own time is a line, though net/http then cancels the request as it
// does when the client goes away.
func TestABodyThatCameTooLateGetsALine(t *testing.T) {
	t.Parallel()
	logs := &logBuffer{}
	opts := accOpts{api: func(o *api.Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) }}
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		srv := httptest.NewUnstartedServer(a.h)
		srv.Config.ReadTimeout = 300 * time.Millisecond
		srv.Start()
		defer srv.Close()
		send := func(leave bool) int {
			t.Helper()
			logs.take(t)
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			host := strings.TrimPrefix(a.public, "https://")
			fmt.Fprintf(conn, "POST /api/login HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{", host)
			if leave {
				conn.Close()
			} else {
				_, _ = io.ReadAll(conn)
			}
			time.Sleep(500 * time.Millisecond)
			lines, _ := logs.take(t)
			return len(lines)
		}
		if n := send(false); n != 1 {
			t.Fatalf("too late: %d lines", n)
		}
		if n := send(true); n != 0 {
			t.Fatalf("gone: %d lines", n)
		}
	})
}
