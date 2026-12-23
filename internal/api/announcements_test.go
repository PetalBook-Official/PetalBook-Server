package api_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// announcementFx are the two organizations of tenFx with the site's
// administrator, fresh.
func announceDraft(t *testing.T, root *client, kind, title string, more ...map[string]any) string {
	t.Helper()
	body := map[string]any{"kind": kind, "lang": "en-US", "texts": map[string]any{"en-US": map[string]any{"title": title, "body": "Hello **all**. See [the guide](https://docs.example.com/x)."}}}
	for _, m := range more {
		for k, v := range m {
			body[k] = v
		}
	}
	return root.do("POST", "/api/admin/announcements", body).want(t, 201, "").body["id"].(string)
}

func confirmAnnouncement(t *testing.T, root *client, id string) result {
	t.Helper()
	return root.do("POST", "/api/admin/confirm", map[string]any{"action": "send_announcement", "announcement": id})
}

func sendAnnouncement(t *testing.T, root *client, id string) {
	t.Helper()
	tok := confirmAnnouncement(t, root, id).want(t, 200, "").body["confirm"]
	root.do("POST", "/api/admin/announcements/"+id+"/send", map[string]any{"confirm": tok}).want(t, 200, "")
}

// publish makes a draft and sends it, a second after the last.
func publishAnnouncement(t *testing.T, a *acc, root *client, kind, title string) string {
	t.Helper()
	id := announceDraft(t, root, kind, title)
	sendAnnouncement(t, root, id)
	a.clock.Advance(time.Second)
	return id
}

// shown are the announcements in the person's notification center and the bars
// the badge's poll gives them.
func shown(t *testing.T, c *client) (items, bars []string) {
	t.Helper()
	for _, it := range c.do("GET", "/api/notifications?limit=100", nil).want(t, 200, "").body["items"].([]any) {
		if m := it.(map[string]any); m["kind"] == "announcement" {
			items = append(items, m["ref"].(string))
		}
	}
	got, _ := c.do("GET", "/api/notifications/unread", nil).want(t, 200, "").body["bars"].([]any)
	for _, b := range got {
		bars = append(bars, b.(map[string]any)["id"].(string))
	}
	return items, bars
}

func unreadCount(t *testing.T, c *client) float64 {
	t.Helper()
	return c.do("GET", "/api/notifications/unread", nil).want(t, 200, "").body["count"].(float64)
}

// Writing and sending announcements is the built-in site administrator's alone.
func TestAnnouncementsAreTheSiteAdministratorsAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := announceDraft(t, f.root, "important", "Maintenance")
		routes := [][2]string{
			{"GET", "/api/admin/announcements"}, {"POST", "/api/admin/announcements"}, {"POST", "/api/admin/announcements/preview"},
			{"GET", "/api/admin/announcements/" + id}, {"PUT", "/api/admin/announcements/" + id}, {"DELETE", "/api/admin/announcements/" + id},
			{"POST", "/api/admin/announcements/" + id + "/send"}, {"PATCH", "/api/admin/announcements/" + id + "/bar"}, {"POST", "/api/admin/announcements/" + id + "/withdraw"},
		}
		anonymous := a.newClient("")
		for _, r := range routes {
			body := map[string]any{}
			for who, c := range map[string]*client{"an organization's administrator": f.admB, "a member": f.memA, "both": f.dualA, "a token": f.tokA, "nobody": anonymous} {
				got := c.do(r[0], r[1], body)
				if got.code != http.StatusForbidden && got.code != http.StatusUnauthorized && got.code != http.StatusNotFound {
					t.Errorf("%s: %s %s answers %d %s", who, r[0], r[1], got.code, got.raw)
				}
			}
			// The site's console narrowed to one organization has no such thing either.
			if got := f.root.do(r[0], r[1], body, "PetalBook-Scope", "tenant:"+f.tenB); got.code != http.StatusForbidden && got.code != http.StatusNotFound {
				t.Errorf("narrowed: %s %s answers %d %s", r[0], r[1], got.code, got.raw)
			}
		}
		// An organization's administrator may ask for confirmations, a member may not; neither learns of this one.
		confirmAnnouncement(t, f.admB, id).want(t, 404, "not_found")
		confirmAnnouncement(t, f.memA, id).want(t, 403, "forbidden")
		f.root.do("GET", "/api/admin/announcements/"+fakeID, nil).want(t, 404, "not_found")
	})
}

func TestSendingAnAnnouncementAsksForItsNumberAndAFreshProof(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := announceDraft(t, f.root, "important", "Maintenance")
		send := "/api/admin/announcements/" + id + "/send"
		f.root.do("POST", send, map[string]any{}).want(t, 400, "invalid")

		r := confirmAnnouncement(t, f.root, id).want(t, 200, "")
		// Every account that is not deleted: the fixture's root, two of A, two of B and dual.
		if r.body["count"] != float64(6) {
			t.Fatalf("%s", r.raw)
		}
		line := r.body["plan"].([]any)[0].(map[string]any)
		if line["people"] != float64(6) || line["mails"] != float64(0) || line["hosts"].([]any)[0] != "docs.example.com" {
			t.Fatalf("%s", r.raw)
		}
		langs := line["languages"].([]any)
		if len(langs) == 0 || langs[0].(map[string]any)["gets"] != "en-US" {
			t.Fatalf("%s", r.raw)
		}
		tok := r.body["confirm"]

		// A change of the draft makes the token stale.
		cur := f.root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, "")
		f.root.do("PUT", "/api/admin/announcements/"+id, map[string]any{"rev": cur.body["rev"], "kind": "important", "lang": "en-US",
			"texts": map[string]any{"en-US": map[string]any{"title": "Maintenance", "body": "Changed."}}}).want(t, 200, "")
		f.root.do("POST", send, map[string]any{"confirm": tok}).want(t, 409, "confirm_stale")

		// Ten quiet minutes later the person is asked to prove themselves again, and the token is not spent by asking.
		tok = confirmAnnouncement(t, f.root, id).want(t, 200, "").body["confirm"]
		a.clock.Advance(11 * time.Minute)
		f.root.do("POST", send, map[string]any{"confirm": tok}).want(t, 403, "reverify_required")
		f.root.reverify(t)
		tok = confirmAnnouncement(t, f.root, id).want(t, 200, "").body["confirm"]

		// The token is of this announcement only, and of no other action.
		other := announceDraft(t, f.root, "general", "Other")
		f.root.do("POST", "/api/admin/announcements/"+other+"/send", map[string]any{"confirm": tok}).want(t, 404, "not_found")
		tok = confirmAnnouncement(t, f.root, id).want(t, 200, "").body["confirm"]
		f.root.do("POST", "/api/admin/bulk", map[string]any{"action": "send_announcement", "announcement": id, "confirm": tok}).want(t, 400, "invalid")
		f.root.do("POST", send, map[string]any{"confirm": tok, "at": "2030-01-01T00:00:00Z"}).want(t, 400, "invalid")

		tok = confirmAnnouncement(t, f.root, id).want(t, 200, "").body["confirm"]
		sent := f.root.do("POST", send, map[string]any{"confirm": tok}).want(t, 200, "")
		if sent.body["state"] != "live" || sent.body["sentBy"].(map[string]any)["name"] != "root" || sent.body["barUntil"] == nil || sent.body["published"] == nil {
			t.Fatalf("%s", sent.raw)
		}
		f.root.do("POST", send, map[string]any{"confirm": tok}).want(t, 409, "announcement_state")
		confirmAnnouncement(t, f.root, id).want(t, 409, "announcement_state")
		f.root.do("DELETE", "/api/admin/announcements/"+id, nil).want(t, 409, "announcement_state")

		a.auth.FlushAudit(context.Background())
		rows := f.root.audit(t, "announcement_sent")
		if len(rows) != 1 || !strings.Contains(fmt.Sprint(rows[0]["detail"]), "Maintenance") {
			t.Fatalf("%v", rows)
		}
		if got := f.admB.audit(t, "announcement_sent"); len(got) != 0 {
			t.Fatalf("an organization's log has it: %v", got)
		}
	})
}

func TestWhoSeesAnAnnouncement(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newViewAsFx(t, a)
		draft := announceDraft(t, f.root, "important", "Not yet")
		for who, c := range map[string]*client{"root": f.root, "a member": f.memA} {
			if items, bars := shown(t, c); len(items)+len(bars) != 0 {
				t.Fatalf("%s sees a draft: %v %v", who, items, bars)
			}
		}
		f.memA.do("GET", "/api/announcements/"+draft, nil).want(t, 404, "not_found")
		f.memA.do("POST", "/api/announcements/"+draft+"/close", nil).want(t, 404, "not_found")

		general := publishAnnouncement(t, a, f.root, "general", "News")
		important := publishAnnouncement(t, a, f.root, "important", "Maintenance")
		both := []string{important, general}
		for who, c := range map[string]*client{"root": f.root, "a member": f.memA, "another organization's administrator": f.admB, "a person of both": f.dualA} {
			items, bars := shown(t, c)
			if fmt.Sprint(items) != fmt.Sprint(both) || fmt.Sprint(bars) != fmt.Sprint([]string{important}) {
				t.Errorf("%s sees %v %v", who, items, bars)
			}
		}

		// A token and a view as a person are given nothing.
		if got := f.tokA.do("GET", "/api/notifications/unread", nil); got.code == 200 && got.body["bars"] != nil {
			t.Errorf("a token: %s", got.raw)
		}
		if got := f.tokA.do("GET", "/api/announcements/"+important, nil); got.code == 200 {
			t.Errorf("a token reads: %s", got.raw)
		}
		as := f.start(t, f.root, f.userA)
		for _, path := range []string{"/api/notifications", "/api/notifications/unread", "/api/announcements/" + important} {
			got := f.root.do("GET", path, nil, viewAsHeader, as)
			if strings.Contains(got.raw, "Maintenance") {
				t.Errorf("a view as a person, %s: %s", path, got.raw)
			}
		}

		// Reading marks it, once and for every session of the person; closing takes the bar.
		before := unreadCount(t, f.memA)
		read := f.memA.do("GET", "/api/announcements/"+general, nil).want(t, 200, "")
		if !strings.Contains(read.body["html"].(string), "<strong>all</strong>") || read.body["title"] != "News" || read.body["level"] != "general" || read.body["lang"] != "en-US" {
			t.Fatalf("%s", read.raw)
		}
		if got := unreadCount(t, f.memA); got != before-1 {
			t.Errorf("unread %v after %v", got, before)
		}
		other := a.newClient("")
		other.do("POST", "/api/login", map[string]any{"identifier": "mem-a", "password": pw}).want(t, 200, "")
		f.memA.do("POST", "/api/announcements/"+important+"/close", nil).want(t, 204, "")
		f.memA.do("POST", "/api/announcements/"+important+"/close", nil).want(t, 204, "")
		if _, bars := shown(t, other); len(bars) != 0 || unreadCount(t, other) != before-2 {
			t.Errorf("on the other device: bars %v, unread %v", bars, unreadCount(t, other))
		}
		if _, bars := shown(t, f.admB); len(bars) != 1 {
			t.Errorf("closing took another person's bar: %v", bars)
		}
		// Marking all read and one by one, as the center does.
		f.admB.do("POST", "/api/notifications/read", map[string]any{"ids": []string{"announcement:" + general}}).want(t, 200, "")
		f.dualB.do("POST", "/api/notifications/read-all", map[string]any{}).want(t, 200, "")
		if got := unreadCount(t, f.dualA); got != 0 {
			t.Errorf("after read-all: %v", got)
		}
		if _, bars := shown(t, f.dualA); len(bars) != 1 {
			t.Errorf("reading closed the bar: %v", bars)
		}
		if got := f.root.do("GET", "/api/admin/announcements/"+general, nil).want(t, 200, ""); got.body["reads"] != float64(3) {
			t.Errorf("reads: %s", got.raw)
		}

		// One who joins later sees it while its bar runs, and then not.
		late := a.addUser("late", pw, "member")
		if items, _ := shown(t, late); fmt.Sprint(items) != fmt.Sprint([]string{important}) {
			t.Errorf("who joined later sees %v", items)
		}
		late.do("GET", "/api/announcements/"+general, nil).want(t, 404, "not_found")

		// Moving the end of the bar into the past ends it for everybody.
		f.root.do("PATCH", "/api/admin/announcements/"+important+"/bar", map[string]any{"until": a.clock.Now().Add(100 * 24 * time.Hour).Format(time.RFC3339)}).want(t, 400, "invalid")
		f.root.do("PATCH", "/api/admin/announcements/"+general+"/bar", map[string]any{"until": a.clock.Now().Format(time.RFC3339)}).want(t, 409, "announcement_state")
		f.root.do("PATCH", "/api/admin/announcements/"+important+"/bar", map[string]any{"until": a.clock.Now().Add(-time.Minute).Format(time.RFC3339)}).want(t, 200, "")
		if items, bars := shown(t, f.admB); len(bars) != 0 || len(items) != 2 {
			t.Errorf("after the bar ended: %v %v", items, bars)
		}
		if items, _ := shown(t, late); len(items) != 0 {
			t.Errorf("who joined later still sees %v", items)
		}

		// Withdrawn, it is gone everywhere.
		w := f.root.do("POST", "/api/admin/announcements/"+general+"/withdraw", nil).want(t, 200, "")
		if w.body["state"] != "withdrawn" || w.body["withdrawn"] == nil {
			t.Fatalf("%s", w.raw)
		}
		if items, _ := shown(t, f.memA); fmt.Sprint(items) != fmt.Sprint([]string{important}) {
			t.Errorf("after withdrawing: %v", items)
		}
		f.memA.do("GET", "/api/announcements/"+general, nil).want(t, 404, "not_found")
		f.root.do("POST", "/api/admin/announcements/"+general+"/withdraw", nil).want(t, 409, "announcement_state")
		f.root.do("POST", "/api/admin/announcements/"+draft+"/withdraw", nil).want(t, 409, "announcement_state")
		a.auth.FlushAudit(context.Background())
		if rows := f.root.audit(t, "announcement_withdrawn"); len(rows) != 1 {
			t.Errorf("%v", rows)
		}

		// What is live is read again after a restart.
		a.restart(t)
		if items, _ := shown(t, f.memA); fmt.Sprint(items) != fmt.Sprint([]string{important}) {
			t.Errorf("after a restart: %v", items)
		}
		// Older than 180 days it left the center.
		a.clock.Advance(181 * 24 * time.Hour)
		old := a.newClient("")
		old.do("POST", "/api/login", map[string]any{"identifier": "mem-a", "password": pw}).want(t, 200, "")
		if items, _ := shown(t, old); len(items) != 0 {
			t.Errorf("after 181 days: %v", items)
		}
	})
}

func TestAnAnnouncementIsReadInThePersonsLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		id := announceDraft(t, root, "critical", "Update", map[string]any{"texts": map[string]any{
			"en-US": map[string]any{"title": "Update", "body": "Now."},
			"zh-CN": map[string]any{"title": "更新", "body": "现在。"},
		}})
		sendAnnouncement(t, root, id)
		for lang, want := range map[string]string{"zh-CN": "更新", "en-GB": "Update", "fr-FR": "Update"} {
			r := root.do("GET", "/api/announcements/"+id, nil, "Accept-Language", lang).want(t, 200, "")
			if r.body["title"] != want {
				t.Errorf("%s reads %s", lang, r.raw)
			}
		}
	})
}

func TestADraftOfAnAnnouncement(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		create := func(body map[string]any) result { return root.do("POST", "/api/admin/announcements", body) }
		for name, body := range map[string]map[string]any{
			"an audience":          {"audience": "tenants"},
			"recipients":           {"people": []any{"x"}},
			"mail":                 {"mail": true},
			"a template":           {"kind": "template"},
			"a general one's bar":  {"kind": "general", "bar": true},
			"a critical one's off": {"kind": "critical", "bar": false},
			"a long bar":           {"kind": "important", "barDays": 91},
			"a language":           {"lang": "xx"},
			"a time zone":          {"zone": "Nowhere/City"},
		} {
			if r := create(body); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
		}
		d := create(map[string]any{}).want(t, 201, "")
		if d.body["kind"] != "general" || d.body["bar"] != false || d.body["lang"] != "en-US" || d.body["rev"] != float64(1) || d.body["audience"] != "all" || d.body["state"] != "draft" {
			t.Fatalf("%s", d.raw)
		}
		id := d.body["id"].(string)
		path := "/api/admin/announcements/" + id
		c := create(map[string]any{"kind": "critical"}).want(t, 201, "")
		if c.body["bar"] != true || c.body["barDays"] != float64(30) {
			t.Fatalf("%s", c.raw)
		}

		// A draft is saved with problems, and not sent with them.
		bad := map[string]any{"rev": 1, "kind": "important", "lang": "en-US", "texts": map[string]any{
			"en-US": map[string]any{"title": strings.Repeat("t", 81), "body": "<b>x</b> [y](javascript:alert(1))"},
			"zh-CN": map[string]any{"title": "只有标题"},
		}}
		r := root.do("PUT", path, bad).want(t, 200, "")
		if r.body["rev"] != float64(2) || r.body["bar"] != true || r.body["barDays"] != float64(7) {
			t.Fatalf("%s", r.raw)
		}
		root.do("PUT", path, bad).want(t, 409, "conflict")
		refused := confirmAnnouncement(t, root, id).want(t, 400, "announcement_problems")
		got := map[string]bool{}
		for _, p := range refused.body["problems"].([]any) {
			m := p.(map[string]any)
			got[m["lang"].(string)+" "+m["code"].(string)] = true
		}
		for _, want := range []string{"en-US title_long", "en-US markup", "en-US link", "zh-CN text_missing"} {
			if !got[want] {
				t.Errorf("no problem %q in %v", want, got)
			}
		}
		p := root.do("POST", "/api/admin/announcements/preview", bad).want(t, 200, "")
		html := p.body["languages"].(map[string]any)["en-US"].(map[string]any)["html"].(string)
		if strings.Contains(html, "<b>") || strings.Contains(html, "javascript:") || len(p.body["problems"].([]any)) == 0 {
			t.Errorf("%s", p.raw)
		}

		// A copy starts from another one.
		cp := create(map[string]any{"from": id}).want(t, 201, "")
		if cp.body["id"] == id || cp.body["kind"] != "important" || cp.body["texts"].(map[string]any)["zh-CN"] == nil {
			t.Errorf("%s", cp.raw)
		}
		root.do("DELETE", "/api/admin/announcements/"+cp.body["id"].(string), nil).want(t, 204, "")
		root.do("GET", "/api/admin/announcements/"+cp.body["id"].(string), nil).want(t, 404, "not_found")
	})
}

// The console's list and the notification center with many of them: pages
// without gaps or repeats.
func TestManyAnnouncementsPageWithoutGapsOrRepeats(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		var sent []string
		for i := range 30 {
			sent = append(sent, publishAnnouncement(t, a, root, "general", fmt.Sprintf("Number %02d", i)))
			if i%10 == 9 {
				// The confirmations and the writes are rate limited by the minute.
				a.clock.Advance(time.Minute)
			}
		}
		walk := func(path string, id func(map[string]any) (string, bool)) []string {
			var out []string
			cursor := ""
			for range 100 {
				r := root.do("GET", path+cursor, nil).want(t, 200, "")
				for _, it := range r.body["items"].([]any) {
					if v, ok := id(it.(map[string]any)); ok {
						out = append(out, v)
					}
				}
				next, _ := r.body["next"].(string)
				if next == "" {
					return out
				}
				cursor = "&cursor=" + next
			}
			t.Fatal("the pages do not end")
			return nil
		}
		list := walk("/api/admin/announcements?limit=7&state=live", func(m map[string]any) (string, bool) { return m["id"].(string), true })
		if len(list) != 30 || list[0] != sent[29] || list[29] != sent[0] {
			t.Errorf("the console lists %d: %v", len(list), list)
		}
		if got := root.do("GET", "/api/admin/announcements?q=number+1", nil).want(t, 200, ""); len(got.body["items"].([]any)) != 10 {
			t.Errorf("searched: %s", got.raw)
		}
		center := walk("/api/notifications?limit=7", func(m map[string]any) (string, bool) {
			if m["kind"] != "announcement" {
				return "", false
			}
			return m["ref"].(string), true
		})
		if len(center) != 30 || center[0] != sent[29] || center[29] != sent[0] {
			t.Errorf("the center lists %d: %v", len(center), center)
		}
	})
}

// The badge is polled by every open app: live announcements add no query to it.
func TestAPollMakesNoQueryForAnnouncements(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		mem := a.addUser("mem", pw, "member")
		poll := func() []string {
			// Twice: the first reads what the second finds in memory.
			mem.do("GET", "/api/notifications/unread", nil).want(t, 200, "")
			var mu sync.Mutex
			var seen []string
			a.st.ObserveQueries(func(q string) { mu.Lock(); defer mu.Unlock(); seen = append(seen, q) })
			defer a.st.ObserveQueries(nil)
			mem.do("GET", "/api/notifications/unread", nil).want(t, 200, "")
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(seen)
		}
		before := poll()
		for _, title := range []string{"One", "Two", "Three"} {
			publishAnnouncement(t, a, root, "important", title)
		}
		mem.do("GET", "/api/notifications/unread", nil).want(t, 200, "")
		after := poll()
		if len(after) > len(before) || slices.ContainsFunc(after, func(q string) bool { return strings.Contains(q, "announcement") }) {
			t.Errorf("%d queries before, %d after:\n%s", len(before), len(after), strings.Join(after, "\n"))
		}
		if _, bars := shown(t, mem); len(bars) != 3 {
			t.Errorf("bars %v", bars)
		}
	})
}
