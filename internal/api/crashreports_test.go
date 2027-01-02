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
		}
		for i := range 3 {
			c := a.newClient(fmt.Sprintf("198.51.100.%d", i))
			c.do("POST", crashPath, crashBody(secret)).want(t, 204, "")
			a.clock.Advance(time.Minute)
		}
		a.newClient("198.51.100.9").do("POST", crashPath, crashBody(map[string]any{"kind": "start_failed"})).want(t, 204, "")

		list := admin.do("GET", crashAdmin, nil).want(t, 200, "")
		items := fbItems(t, list)
		if len(items) != 2 || list.body["next"] != nil || items[1]["count"] != float64(3) || items[1]["app"] != "desktop" {
			t.Fatal(list.raw)
		}
		id, _ := items[1]["id"].(string)
		one := admin.do("GET", crashAdmin+"/"+id, nil).want(t, 200, "")
		for _, leak := range []string{"ada", "nas.lan", "ticket", "abcdef", "10.0.0.7", "198.51.100"} {
			if strings.Contains(one.raw, leak) || strings.Contains(list.raw, leak) {
				t.Fatalf("%q is kept: %s", leak, one.raw)
			}
		}
		if _, ok := one.body["report"].(map[string]any); !ok {
			t.Fatal(one.raw)
		}
		for _, c := range []*client{member, a.newClient("192.0.2.9")} {
			for _, r := range []result{c.do("GET", crashAdmin, nil), c.do("GET", crashAdmin+"/"+id, nil), c.do("DELETE", crashAdmin+"/"+id, nil)} {
				if r.code != 401 && r.code != 403 {
					t.Fatal(r.code, r.raw)
				}
			}
		}
		admin.do("GET", crashAdmin+"?cursor=nonsense", nil).want(t, 400, "invalid")
		admin.do("DELETE", crashAdmin+"/"+id, nil).want(t, 204, "")
		admin.do("DELETE", crashAdmin+"/"+id, nil).want(t, 404, "not_found")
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

func TestCrashReportsAreLimitedByAddressAndByTheDay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, crashOn, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		one := a.newClient("203.0.113.7")
		for range 4 {
			one.do("POST", crashPath, crashBody(nil)).want(t, 204, "")
		}
		one.do("POST", crashPath, "junk").want(t, 400, "invalid")
		if r := one.do("POST", crashPath, crashBody(nil)).want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") != "" {
			t.Fatal("the refusal says when")
		}
		// Many addresses meet the day's cap.
		sent := 4
		for i := range 600 {
			r := a.newClient(fmt.Sprintf("10.%d.%d.1", i/200, i%200)).do("POST", crashPath, crashBody(nil))
			if r.code == 429 {
				break
			}
			r.want(t, 204, "")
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
