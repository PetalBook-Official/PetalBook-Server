package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

// "Send report" for crashes (Core's docs/api.md, "Crash reports"): anyone may send one to a server that takes them,
// within narrow limits; the site's administrators read and delete them.

const (
	crashPath  = "/api/crash-reports"
	crashAdmin = "/api/admin/crash-reports"
)

var crashOn = accOpts{api: func(o *api.Options) { o.AcceptCrashReports = true }}

func crashBody(change map[string]any) map[string]any {
	b := map[string]any{"app": "desktop", "version": "0.1.0", "interfaceVersion": "v0.4.0", "coreVersion": "v0.4.0", "platform": "linux",
		"osVersion": "7.0.0-48-generic", "arch": "x64", "kind": "engine_stopped", "message": "the engine stopped",
		"stack": "index.(*Index).Apply\nindex.go:412", "log": []string{"level=ERROR msg=failed"}, "time": "2026-11-21T08:00:00Z"}
	for k, v := range change {
		b[k] = v
	}
	return b
}

func TestCrashReportsAreTakenFromAnyoneAndReadByTheSiteAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, crashOn, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		member := a.addUser("mem", pw, "member")
		if m := a.newClient("192.0.2.9").do("GET", "/api/meta", nil).want(t, 200, ""); m.body["crashReports"] != true {
			t.Fatal(m.raw)
		}
		secret := map[string]any{
			"message": "cannot read /home/ada/notes for ada@example.com at https://nas.lan/s/x?ticket=abc",
			"stack":   "index.go:412\n/home/ada/go/src/x.go:1",
			"log":     []string{`token=abcdef from 10.0.0.7`},
			"note":    "I was at /home/ada/diary as ada@nas",
		}
		for i := range 3 {
			c := a.newClient(fmt.Sprintf("198.51.100.%d", i))
			c.do("POST", crashPath, crashBody(secret)).want(t, 204, "")
			a.clock.Advance(time.Minute)
		}
		a.newClient("198.51.100.9").do("POST", crashPath, crashBody(map[string]any{"kind": "start_failed"})).want(t, 204, "")

		list := admin.do("GET", crashAdmin, nil).want(t, 200, "")
		items := fbItems(t, list)
		if len(items) != 2 || list.body["open"] != float64(2) || list.body["next"] != nil || items[1]["count"] != float64(3) || items[1]["app"] != "desktop" {
			t.Fatal(list.raw)
		}
		id, _ := items[1]["id"].(string)
		one := admin.do("GET", crashAdmin+"/"+id, nil).want(t, 200, "")
		for _, leak := range []string{"ada", "nas.lan", "ticket", "abcdef", "10.0.0.7", "198.51.100"} {
			if strings.Contains(one.raw, leak) || strings.Contains(list.raw, leak) {
				t.Fatalf("%q is kept: %s", leak, one.raw)
			}
		}
		if _, ok := one.body["report"].(map[string]any); !ok || one.body["first"] != nil || one.body["place"] != "index.go:412" {
			t.Fatal(one.raw)
		}
		if words, _ := one.body["words"].([]any); len(words) != 3 {
			t.Fatal(one.raw)
		}
		for _, c := range []*client{member, a.newClient("192.0.2.9")} {
			for _, r := range []result{c.do("GET", crashAdmin, nil), c.do("GET", crashAdmin+"/"+id, nil), c.do("DELETE", crashAdmin+"/"+id, nil), c.do("PATCH", crashAdmin+"/"+id, map[string]any{"solved": true})} {
				if r.code != 401 && r.code != 403 {
					t.Fatal(r.code, r.raw)
				}
			}
		}
		admin.do("GET", crashAdmin+"?cursor=nonsense", nil).want(t, 400, "invalid")
		admin.do("GET", crashAdmin+"?state=gone", nil).want(t, 400, "invalid")
		admin.do("GET", crashAdmin+"?q="+strings.Repeat("a", 201), nil).want(t, 400, "invalid")
		if n := len(fbItems(t, admin.do("GET", crashAdmin+"?q=INDEX.go", nil).want(t, 200, ""))); n != 2 {
			t.Fatal(n)
		}
		admin.do("PATCH", crashAdmin+"/"+id, map[string]any{}).want(t, 400, "invalid")
		solved := admin.do("PATCH", crashAdmin+"/"+id, map[string]any{"solved": true}).want(t, 200, "")
		if solved.body["solvedAt"] == nil {
			t.Fatal(solved.raw)
		}
		admin.do("PATCH", crashAdmin+"/"+id, map[string]any{"solved": true}).want(t, 200, "")
		if l := admin.do("GET", crashAdmin+"?state=solved", nil); len(fbItems(t, l)) != 1 || l.body["open"] != float64(1) {
			t.Fatal(l.raw)
		}
		a.newClient("198.51.100.20").do("POST", crashPath, crashBody(secret)).want(t, 204, "")
		back := admin.do("GET", crashAdmin+"/"+id, nil).want(t, 200, "")
		if back.body["solvedAt"] != nil || back.body["returned"] != true {
			t.Fatal(back.raw)
		}
		admin.do("PATCH", crashAdmin+"/"+id, map[string]any{"solved": false}).want(t, 200, "")
		admin.do("DELETE", crashAdmin+"/"+id, nil).want(t, 204, "")
		admin.do("DELETE", crashAdmin+"/"+id, nil).want(t, 404, "not_found")
		admin.do("PATCH", crashAdmin+"/"+id, map[string]any{"solved": true}).want(t, 404, "not_found")
		// Each change is in the audit log once, without the report's text.
		for kind, n := range map[string]int{"crash_report_solved": 1, "crash_report_deleted": 1} {
			rows := admin.audit(t, kind)
			if len(rows) != n || strings.Contains(fmt.Sprint(rows), "stopped") {
				t.Fatal(kind, rows)
			}
		}
		admin.do("GET", crashAdmin+"/"+id, nil).want(t, 404, "not_found")
	})
}

func TestAServerTakesNoCrashReportsUnlessSwitchedOn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		c := a.newClient("192.0.2.9")
		c.do("POST", crashPath, crashBody(nil)).want(t, 403, "forbidden")
		if m := c.do("GET", "/api/meta", nil).want(t, 200, ""); m.body["crashReports"] != nil {
			t.Fatal(m.raw)
		}
		a.setSetting(t, "crashReports.accept", true)
		c.do("POST", crashPath, crashBody(nil)).want(t, 204, "")
		if n := len(fbItems(t, admin.do("GET", crashAdmin, nil))); n != 1 {
			t.Fatal(n)
		}
	})
}

func TestHostileCrashReportsAreRefusedAlike(t *testing.T) {
	t.Parallel()
	eachAccounts(t, crashOn, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		deep := strings.Repeat(`{"a":`, 10000) + "1" + strings.Repeat("}", 10000)
		bad := []struct {
			code int
			body any
		}{
			{413, `{"message":"` + strings.Repeat("x", 70<<10) + `"}`},
			{413, strings.Repeat(" ", 1<<20)},
			{400, deep},
			{400, `{"log":` + strings.Repeat("[", 20000)},
			{400, crashBody(map[string]any{"message": "a\u0000b"})},
			{400, crashBody(map[string]any{"message": "a\u202eb"})},
			{400, crashBody(map[string]any{"title": "My diary"})},
			{400, crashBody(map[string]any{"app": "fridge"})},
			{400, crashBody(map[string]any{"log": make([]string, 101)})},
			{400, "not json"},
			{400, ""},
		}
		messages := map[string]bool{}
		for i, b := range bad {
			r := a.newClient(fmt.Sprintf("198.51.100.%d", i)).do("POST", crashPath, b.body).want(t, b.code, "invalid")
			messages[fmt.Sprint(r.body["message"])] = true
		}
		if len(messages) != 1 {
			t.Fatal("the answer says why:", messages)
		}
		if n := len(fbItems(t, admin.do("GET", crashAdmin, nil))); n != 0 {
			t.Fatal(n)
		}
	})
}

func TestCrashReportsAreLimitedByAddressByNetworkAndByTheDay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, crashOn, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		send := func(from string, n int) (taken int) {
			c := a.newClient(from)
			for range n {
				if r := c.do("POST", crashPath, crashBody(nil)); r.code != 429 {
					r.want(t, 204, "")
					taken++
				}
			}
			return taken
		}
		// An hour's five, a day's ten.
		one := a.newClient("203.0.113.7")
		for range 4 {
			one.do("POST", crashPath, crashBody(nil)).want(t, 204, "")
		}
		one.do("POST", crashPath, "junk").want(t, 400, "invalid")
		if r := one.do("POST", crashPath, crashBody(nil)).want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") != "" {
			t.Fatal("the refusal says when")
		}
		sent := 4
		for range 2 {
			a.clock.Advance(time.Hour + time.Minute)
			sent += send("203.0.113.7", 5)
		}
		if sent != 10 {
			t.Fatal("from one address in a day:", sent)
		}
		// Many /64s of one /48.
		network := 0
		for i := range 30 {
			network += send(fmt.Sprintf("[2001:db8:1:%x::1]", i), 5)
		}
		if network != 50 {
			t.Fatal("from one /48 in a day:", network)
		}
		sent += network + send("[2001:db8:2::1]", 1)
		// Many addresses meet the day's cap.
		for i := range 600 {
			if send(fmt.Sprintf("10.%d.%d.1", i/200, i%200), 1) == 0 {
				break
			}
			sent++
		}
		if sent != 500 {
			t.Fatal("taken in a day:", sent)
		}
		if items := fbItems(t, admin.do("GET", crashAdmin, nil)); len(items) != 1 || items[0]["count"] != float64(500) {
			t.Fatal(items)
		}
		a.clock.Advance(25 * time.Hour)
		one.do("POST", crashPath, crashBody(nil)).want(t, 204, "")
	})
}

// The first report of a crash stays beside the newest, and a report is not kept many times the size it was sent in.
func TestACrashKeepsItsFirstReportAndStoresNoMoreThanWasSent(t *testing.T) {
	t.Parallel()
	eachAccounts(t, crashOn, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		c := a.newClient("192.0.2.9")
		c.do("POST", crashPath, crashBody(map[string]any{"message": "the first", "stack": "a.go:1"})).want(t, 204, "")
		c.do("POST", crashPath, crashBody(map[string]any{"message": "<<<<>>>>&&&&", "stack": "a.go:2"})).want(t, 204, "")
		id, _ := fbItems(t, admin.do("GET", crashAdmin, nil))[0]["id"].(string)
		one := admin.do("GET", crashAdmin+"/"+id, nil).want(t, 200, "")
		first, _ := one.body["first"].(map[string]any)
		if first["message"] != "the first" {
			t.Fatal(one.raw)
		}
		var kept string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT report FROM crash_reports`).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(kept, `\u003c`) || !strings.Contains(kept, "<<<<>>>>&&&&") {
			t.Fatal(kept)
		}
	})
}
