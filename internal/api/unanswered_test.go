package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/client/unreliable"
	"petalbook.app/server/internal/api"
)

// The connection that breaks before the answer has come (docs/api.md of Core, "Answers that never came").

const writeID = localapi.RequestHeader

// behind serves the handler behind the misbehaving server, and returns that and a function that sends the client's
// request through it.
func behind(t *testing.T, a *acc) (*unreliable.Server, func(c *client, method, path, body string, headers ...string) (int, map[string]any)) {
	t.Helper()
	srv := httptest.NewServer(a.h)
	t.Cleanup(srv.Close)
	bad, err := unreliable.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(bad)
	t.Cleanup(front.Close)
	t.Cleanup(bad.Close)
	return bad, func(c *client, method, path, body string, headers ...string) (int, map[string]any) {
		req, _ := http.NewRequest(method, front.URL+path, strings.NewReader(body))
		req.Host = strings.TrimPrefix(strings.TrimPrefix(a.public, "https://"), "http://")
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		for _, ck := range c.cookies {
			req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
}

// pageCount is how many pages the space has.
func pageCount(t *testing.T, c *client, base string) int {
	t.Helper()
	return len(c.do("GET", base+"/pages", nil).want(t, 200, "").body["items"].([]any))
}

func titledPage(title, body string) map[string]any {
	return map[string]any{"meta": map[string]any{"title": title}, "body": body}
}

// One press on "Put in the inbox" made six pages: the browser sends the request again by itself each time the
// connection is reset.
func TestPutInTheInboxOverAConnectionThatIsReset(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		base := c.personalSpaceBase()
		before := pageCount(t, c, base)
		bad, send := behind(t, a)
		text := dropText(t, c, "a thought")
		bad.Set(unreliable.Fault{Kind: unreliable.Reset, Method: "POST", Deliver: true, Times: 5})
		path := "/api/drop/" + text["id"].(string) + "/inbox"
		for i := range 5 {
			if status, _ := send(c, "POST", path, "", writeID, "press-1"); status != 0 {
				t.Fatalf("request %d was answered %d", i, status)
			}
		}
		status, body := send(c, "POST", path, "", writeID, "press-1")
		if status != 200 || pageCount(t, c, base) != before+1 {
			t.Errorf("the last: %d %v, %d pages made", status, body, pageCount(t, c, base)-before)
		}
	})
}

func TestEqualRequestsAtOnceMakeOnePage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		base := c.personalSpaceBase()
		before := pageCount(t, c, base)
		_, send := behind(t, a)
		body, _ := json.Marshal(titledPage("Once", "Text.\n"))
		ids := make([]any, 12)
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() {
				status, out := send(c, "POST", base+"/pages", string(body), writeID, "a")
				if status != 201 {
					t.Errorf("request %d: %d %v", i, status, out)
				}
				ids[i] = out["id"]
			})
		}
		wg.Wait()
		for _, id := range ids {
			if id != ids[0] {
				t.Errorf("the answers differ: %v", ids)
				break
			}
		}
		if n := pageCount(t, c, base); n != before+1 {
			t.Errorf("%d pages made", n-before)
		}
	})
}

func TestALargePageIsNotMadeTwice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		base := c.personalSpaceBase()
		before := pageCount(t, c, base)
		p := titledPage("Large", strings.Repeat("All work and no play.\n", 60_000))
		first := c.do("POST", base+"/pages", p, writeID, "a").want(t, 201, "")
		again := c.do("POST", base+"/pages", p, writeID, "a").want(t, 409, "already_done")
		if l := again.resp.Header.Get("Location"); l == "" || l != first.resp.Header.Get("Location") {
			t.Errorf("Location %q, first %q", l, first.resp.Header.Get("Location"))
		}
		if n := pageCount(t, c, base); n != before+1 {
			t.Errorf("%d pages made", n-before)
		}
	})
}

// Every repeat is judged as a request of its own first.
func TestARepeatIsForWhoeverMayStillAsk(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		tang := a.addUser("tang", pw, "member")
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "tang", "role": "editor"}).want(t, 201, "")
		pages := spacePath(sid) + "/pages"
		p := titledPage("Once", "Text.\n")
		made := tang.do("POST", pages, p, writeID, "a").want(t, 201, "")
		if again := tang.do("POST", pages, p, writeID, "a").want(t, 201, ""); again.raw != made.raw {
			t.Errorf("the repeat: %s", again.raw)
		}
		// Another person with the id makes a page of their own.
		if other := root.do("POST", pages, p, writeID, "a").want(t, 201, ""); other.body["id"] == made.body["id"] {
			t.Error("another person was given the answer")
		}
		// Another session of the person hears only that it was made.
		phone := a.newClient("")
		phone.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": pw}).want(t, 200, "")
		if r := phone.do("POST", pages, p, writeID, "a").want(t, 409, "already_done"); r.resp.Header.Get("Location") == "" {
			t.Error("no Location")
		}
		root.do("PATCH", "/api/spaces/"+sid+"/members/"+mustUserID(t, a, "tang"), map[string]any{"role": "viewer"}).want(t, 200, "")
		tang.do("POST", pages, p, writeID, "a").want(t, 403, "no_permission")
		root.do("DELETE", "/api/spaces/"+sid+"/members/"+mustUserID(t, a, "tang"), nil).want(t, 204, "")
		if r := tang.do("POST", pages, p, writeID, "a"); r.code != 404 && r.code != 403 {
			t.Errorf("no longer a member: %d %s", r.code, r.raw)
		}
		tang.do("POST", "/api/logout", nil).want(t, 204, "")
		tang.do("POST", pages, p, writeID, "a").want(t, 401, "")
		if n := pageCount(t, root, spacePath(sid)); n != 2 {
			t.Errorf("%d pages", n)
		}
	})
}

// A new token is shown once: to the session that made it, however often its request is sent, and to no other.
func TestARepeatShowsASecretToItsOwnSessionOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		sid := c.personalSpace()
		in := map[string]any{"name": "script", "access": "write", "spaces": []string{sid}}
		made := c.do("POST", "/api/account/tokens", in, writeID, "a").want(t, 201, "")
		if again := c.do("POST", "/api/account/tokens", in, writeID, "a").want(t, 201, ""); again.raw != made.raw {
			t.Error("the repeat has another answer")
		}
		other := a.newClient("")
		other.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		secret := made.body["secret"].(string)
		r := other.do("POST", "/api/account/tokens", in, writeID, "a")
		if strings.Contains(r.raw, secret) || r.code == 201 {
			t.Errorf("another session: %d %s", r.code, r.raw)
		}
		// The token's own writes are made once too, apart from the session's.
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + secret
		base := spacePath(sid)
		before := pageCount(t, c, base)
		p := titledPage("By token", "Text.\n")
		first := tok.do("POST", base+"/pages", p, writeID, "b").want(t, 201, "")
		if again := tok.do("POST", base+"/pages", p, writeID, "b").want(t, 201, ""); again.raw != first.raw {
			t.Error("the token's repeat has another answer")
		}
		c.do("POST", base+"/pages", p, writeID, "b").want(t, 409, "already_done")
		if n := pageCount(t, c, base); n != before+1 {
			t.Errorf("%d pages made", n-before)
		}
	})
}

func TestWhatIsNotRemembered(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		base := c.personalSpaceBase()
		// Signing in: each time a session of its own.
		x := a.newClient("")
		in := map[string]any{"identifier": "kazuha", "password": pw}
		one := x.do("POST", "/api/login", in, writeID, "a").want(t, 200, "")
		two := x.do("POST", "/api/login", in, writeID, "a").want(t, 200, "")
		if len(two.resp.Cookies()) == 0 || one.resp.Header.Get("Set-Cookie") == two.resp.Header.Get("Set-Cookie") {
			t.Error("a sign-in was answered from memory")
		}
		// A failure: the next one tries again.
		c.do("POST", base+"/pages", map[string]any{"folder": "../x"}, writeID, "b").want(t, 400, "")
		c.do("POST", base+"/pages", titledPage("B", "Text.\n"), writeID, "b").want(t, 201, "")
		// After ten minutes, and after a restart.
		p := titledPage("C", "Text.\n")
		first := c.do("POST", base+"/pages", p, writeID, "c").want(t, 201, "")
		a.clock.Advance(10 * time.Minute)
		second := c.do("POST", base+"/pages", p, writeID, "c").want(t, 201, "")
		instance := second.resp.Header.Get(localapi.InstanceHeader)
		a.restart(t)
		third := c.do("POST", base+"/pages", p, writeID, "c").want(t, 201, "")
		if first.body["id"] == second.body["id"] || second.body["id"] == third.body["id"] {
			t.Error("a write was remembered for too long")
		}
		if i := third.resp.Header.Get(localapi.InstanceHeader); i == "" || i == instance {
			t.Errorf("the instance after a restart: %q, before %q", i, instance)
		}
	})
}

func TestAFileInTheDropAreaIsKeptOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		first := dropFile(c, "a.txt", []byte("hello"), writeID, "a").want(t, 201, "")
		if again := dropFile(c, "a.txt", []byte("hello"), writeID, "a").want(t, 201, ""); again.raw != first.raw {
			t.Errorf("the repeat: %s", again.raw)
		}
		dropFile(c, "a.txt", []byte("another"), writeID, "a").want(t, 400, "invalid")
		if n := len(dropIDs(dropList(t, c, ""))); n != 1 {
			t.Errorf("%d items", n)
		}
	})
}

// The drop area takes larger files than --max-upload: the answer to one that is sent again waits until all of it was
// read, or a client that is still sending finds its connection closed and never sees it.
func TestALargeFileInTheDropAreaIsAnsweredWhenSentAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.MaxUpload = 64 << 10 }}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		srv := httptest.NewServer(a.h)
		defer srv.Close()
		cookies := ""
		for _, ck := range c.cookies {
			cookies += ck.Name + "=" + ck.Value + "; "
		}
		file := make([]byte, 2<<20)
		// send gives the whole file, slowly, before it looks at the answer.
		send := func() string {
			t.Helper()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			fmt.Fprintf(conn, "POST /api/drop/files?name=a.bin HTTP/1.1\r\nHost: %s\r\nContent-Type: application/octet-stream\r\nCookie: %s\r\n%s: a\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
				strings.TrimPrefix(strings.TrimPrefix(a.public, "https://"), "http://"), cookies, writeID, len(file))
			for at := 0; at < len(file); at += 128 << 10 {
				if _, err := conn.Write(file[at : at+128<<10]); err != nil {
					return fmt.Sprintf("after %d bytes: %v", at, err)
				}
				time.Sleep(75 * time.Millisecond)
			}
			b, err := io.ReadAll(conn)
			if err != nil {
				return err.Error()
			}
			head, body, _ := strings.Cut(string(b), "\r\n\r\n")
			return strings.SplitN(head, "\r\n", 2)[0] + " " + body
		}
		first := send()
		if !strings.HasPrefix(first, "HTTP/1.1 201") {
			t.Fatalf("the first: %.300s", first)
		}
		if again := send(); again != first {
			t.Errorf("the repeat: %.300s", again)
		}
		if n := len(dropIDs(dropList(t, c, ""))); n != 1 {
			t.Errorf("%d items", n)
		}
	})
}

// What cannot be done twice answers the repeat as it answered the first, and not that there is nothing there.
func TestRemovingASpaceSentAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		sid := c.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		_, send := behind(t, a)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if status, out := send(c, "DELETE", "/api/admin/spaces/"+sid, "", writeID, "a"); status != 200 && status != 202 && status != 204 {
					t.Errorf("%d %v", status, out)
				}
			})
		}
		wg.Wait()
		c.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 404, "")
	})
}

func TestEveryAnswerIsMarked(t *testing.T) {
	t.Parallel()
	o := hostsOpts()
	crash := false
	o.api = func(o *api.Options) {
		o.SearchNow = func() time.Time {
			if crash {
				panic("boom")
			}
			return time.Now()
		}
	}
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		crash = false
		f := newTenFx(t, a)
		instance := ""
		marked := func(what string, r result, status int) {
			t.Helper()
			h := r.resp.Header
			if instance == "" {
				instance = h.Get(localapi.InstanceHeader)
			}
			if r.code != status || h.Get(localapi.APIHeader) != "1" || instance == "" || h.Get(localapi.InstanceHeader) != instance {
				t.Errorf("%s: %d %v", what, r.code, h)
			}
		}
		marked("an answer", f.root.do("GET", "/api/session", nil), 200)
		marked("no such route", f.root.do("GET", "/api/nothing", nil), 404)
		marked("not signed in", a.newClient("").do("GET", "/api/spaces", nil), 401)
		marked("an unknown host", a.on("nobody."+orgBase).do("GET", "/api/ping?n=a", nil), 204)
		marked("another site's page", f.root.do("POST", "/api/logout", nil, "Sec-Fetch-Site", "cross-site"), 403)
		marked("an organisation's host", a.on(acmeHost).do("GET", "/api/ping?n=a", nil), 204)
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		marked("a disabled organisation's host", a.on(acmeHost).do("GET", "/api/session", nil), 404)
		rec, req := httptest.NewRecorder(), httptest.NewRequest("GET", "/api/session", nil)
		req.Host = acmeHost
		if !a.h.HostRefused(rec, req) || rec.Header().Get(localapi.APIHeader) != "1" {
			t.Errorf("refused before the handler: %v", rec.Header())
		}
		crash = true
		marked("a crash", f.root.do("GET", "/api/search?q=text", nil), 500)
	})
}

func TestPing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.newClient("203.0.113.5")
		for i := range 120 {
			n := fmt.Sprint("n", i)
			r := c.do("GET", "/api/ping?n="+n, nil).want(t, 204, "")
			if h := r.resp.Header; h.Get(localapi.PingHeader) != n || h.Get("Cache-Control") != "no-store" || len(r.resp.Cookies()) != 0 {
				t.Fatalf("%v", h)
			}
		}
		if r := c.do("GET", "/api/ping?n=a", nil).want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") == "" || r.resp.Header.Get(localapi.APIHeader) != "1" {
			t.Errorf("%v", r.resp.Header)
		}
		a.newClient("203.0.113.6").do("GET", "/api/ping?n=a", nil).want(t, 204, "")
		a.newClient("203.0.113.7").do("GET", "/api/ping", nil).want(t, 400, "invalid")
		a.clock.Advance(time.Minute)
		c.do("GET", "/api/ping?n=a", nil).want(t, 204, "")
	})
}

func TestAStreamSaysThatItIsAlive(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.DropAlive = 20 * time.Millisecond }}, func(t *testing.T, a *acc) {
		events, stop := dropStream(t, a, a.setup("kazuha", pw))
		defer stop()
		waitEvent(t, events, "alive")
		if ev := waitEvent(t, events, "alive"); ev.data != "{}" {
			t.Errorf("data %q", ev.data)
		}
	})
}

// A long page on a slow line arrives although it takes longer than the server's own read timeout; one that stands still
// is refused with a 408, and a stranger's is not waited for.
func TestABodyThatArrivesSlowly(t *testing.T) {
	t.Parallel()
	o := accOpts{api: func(o *api.Options) {
		o.BodyTimes = localapi.BodyTimes{Idle: 1500 * time.Millisecond, Total: time.Minute}
	}}
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		srv := httptest.NewUnstartedServer(a.h)
		srv.Config.ReadTimeout = time.Second
		srv.Start()
		defer srv.Close()
		cookies := ""
		for _, ck := range c.cookies {
			cookies += ck.Name + "=" + ck.Value + "; "
		}
		// send gives the body in pieces, one each wait, and stops after `most` of them.
		send := func(path, cookies string, body []byte, pieces, most int, wait time.Duration) string {
			t.Helper()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Minute)) // a busy machine takes its time to save the page
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nCookie: %s\r\n%s: slow\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
				path, strings.TrimPrefix(strings.TrimPrefix(a.public, "https://"), "http://"), cookies, writeID, len(body))
			size := len(body)/pieces + 1
			for i := 0; i < most && len(body) > 0; i++ {
				n := min(size, len(body))
				if _, err := conn.Write(body[:n]); err != nil {
					break
				}
				body = body[n:]
				time.Sleep(wait)
			}
			b, _ := io.ReadAll(conn)
			return string(b)
		}
		pages := c.personalSpaceBase() + "/pages"
		body, _ := json.Marshal(titledPage("Slow", strings.Repeat("All work and no play.\n", 45_000)))
		if r := send(pages, cookies, body, 20, 20, 150*time.Millisecond); !strings.HasPrefix(r, "HTTP/1.1 201") {
			t.Errorf("a slow page: %.300s", r)
		}
		if r := send(pages, cookies, body, 20, 2, 10*time.Millisecond); !strings.HasPrefix(r, "HTTP/1.1 408") || !strings.Contains(r, `"timeout"`) || !strings.Contains(strings.ToLower(r), "petalbook-api: 1") {
			t.Errorf("a page that stands still: %.300s", r)
		}
		login, _ := json.Marshal(map[string]string{"identifier": "kazuha", "password": pw})
		if r := send("/api/login", "", login, 20, 20, 150*time.Millisecond); strings.HasPrefix(r, "HTTP/1.1 200") {
			t.Errorf("a stranger's slow body: %.300s", r)
		}
	})
}
