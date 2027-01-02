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

	"petalbook.app/server/internal/store"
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

// confirmAnnouncement asks for the confirmation of the draft as it is now (of
// revision 1 for one the caller cannot read).
func confirmAnnouncement(t *testing.T, c *client, id string) result {
	t.Helper()
	rev := any(1)
	if r := c.do("GET", "/api/admin/announcements/"+id, nil); r.code == 200 {
		rev = r.body["rev"]
	}
	return c.do("POST", "/api/admin/confirm", map[string]any{"action": "send_announcement", "announcement": id, "rev": rev})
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
		id := announceDraft(t, f.root, "warning", "Maintenance")
		routes := [][2]string{
			{"GET", "/api/admin/announcements"}, {"POST", "/api/admin/announcements"}, {"POST", "/api/admin/announcements/preview"},
			{"GET", "/api/admin/announcements/devices"}, {"POST", "/api/admin/announcements/audience"}, {"POST", "/api/admin/announcements/" + id + "/show-me"},
			{"GET", "/api/admin/announcements/" + id}, {"PUT", "/api/admin/announcements/" + id}, {"DELETE", "/api/admin/announcements/" + id},
			{"POST", "/api/admin/announcements/" + id + "/test"}, {"POST", "/api/admin/announcements/" + id + "/cancel"},
			{"POST", "/api/admin/announcements/" + id + "/mail/stop"}, {"POST", "/api/admin/announcements/" + id + "/mail/resume"},
			{"POST", "/api/admin/announcements/" + id + "/mail/retry"}, {"GET", "/api/admin/announcements/" + id + "/failures"},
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
		id := announceDraft(t, f.root, "warning", "Maintenance")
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
		f.root.do("PUT", "/api/admin/announcements/"+id, map[string]any{"rev": cur.body["rev"], "kind": "warning", "lang": "en-US",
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
		f.root.reverify(t)
		f.root.do("PATCH", "/api/admin/announcements/"+id+"/bar", map[string]any{"until": a.clock.Now().Add(80 * 24 * time.Hour).Format(time.RFC3339)}).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		if rows := f.root.audit(t, "announcement_bar_changed"); len(rows) != 1 || !strings.Contains(fmt.Sprint(rows[0]["detail"]), "until") {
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
		draft := announceDraft(t, f.root, "warning", "Not yet")
		for who, c := range map[string]*client{"root": f.root, "a member": f.memA} {
			if items, bars := shown(t, c); len(items)+len(bars) != 0 {
				t.Fatalf("%s sees a draft: %v %v", who, items, bars)
			}
		}
		f.memA.do("GET", "/api/announcements/"+draft, nil).want(t, 404, "not_found")
		f.memA.do("POST", "/api/announcements/"+draft+"/close", nil).want(t, 404, "not_found")

		general := publishAnnouncement(t, a, f.root, "general", "News")
		warning := publishAnnouncement(t, a, f.root, "warning", "Maintenance")
		both := []string{warning, general}
		for who, c := range map[string]*client{"root": f.root, "a member": f.memA, "another organization's administrator": f.admB, "a person of both": f.dualA} {
			items, bars := shown(t, c)
			if fmt.Sprint(items) != fmt.Sprint(both) || fmt.Sprint(bars) != fmt.Sprint([]string{warning}) {
				t.Errorf("%s sees %v %v", who, items, bars)
			}
		}

		// A token and a view as a person are given nothing.
		if got := f.tokA.do("GET", "/api/notifications/unread", nil); got.code == 200 && got.body["bars"] != nil {
			t.Errorf("a token: %s", got.raw)
		}
		if got := f.tokA.do("GET", "/api/announcements/"+warning, nil); got.code == 200 {
			t.Errorf("a token reads: %s", got.raw)
		}
		as := f.start(t, f.root, f.userA)
		for _, path := range []string{"/api/notifications", "/api/notifications/unread", "/api/announcements/" + warning} {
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
		f.memA.do("POST", "/api/announcements/"+warning+"/close", nil).want(t, 204, "")
		f.memA.do("POST", "/api/announcements/"+warning+"/close", nil).want(t, 204, "")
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
		if items, _ := shown(t, late); fmt.Sprint(items) != fmt.Sprint([]string{warning}) {
			t.Errorf("who joined later sees %v", items)
		}
		late.do("GET", "/api/announcements/"+general, nil).want(t, 404, "not_found")

		// Moving the end of the bar into the past ends it for everybody.
		f.root.do("PATCH", "/api/admin/announcements/"+warning+"/bar", map[string]any{"until": a.clock.Now().Add(100 * 24 * time.Hour).Format(time.RFC3339)}).want(t, 400, "invalid")
		f.root.do("PATCH", "/api/admin/announcements/"+general+"/bar", map[string]any{"until": a.clock.Now().Format(time.RFC3339)}).want(t, 409, "announcement_state")
		f.root.do("PATCH", "/api/admin/announcements/"+warning+"/bar", map[string]any{"until": a.clock.Now().Add(-time.Minute).Format(time.RFC3339)}).want(t, 200, "")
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
		if items, _ := shown(t, f.memA); fmt.Sprint(items) != fmt.Sprint([]string{warning}) {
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
		if items, _ := shown(t, f.memA); fmt.Sprint(items) != fmt.Sprint([]string{warning}) {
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
		id := announceDraft(t, root, "urgent", "Update", map[string]any{"texts": map[string]any{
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
			"an audience":         {"audience": "nobody"},
			"recipients":          {"people": []any{"x"}},
			"a person not there":  {"audience": "people", "people": []any{"x"}},
			"a template":          {"kind": "template"},
			"the old important":   {"kind": "important"},
			"the old critical":    {"kind": "critical"},
			"an urgent one's off": {"kind": "urgent", "bar": false},
			"a long bar":          {"kind": "warning", "barDays": 91},
			"a language":          {"lang": "xx"},
			"a time zone":         {"zone": "Nowhere/City"},
		} {
			if r := create(body); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
		}
		d := create(map[string]any{}).want(t, 201, "")
		if d.body["kind"] != "general" || d.body["bar"] != false || d.body["barDays"] != float64(7) || d.body["lang"] != "en-US" || d.body["rev"] != float64(1) || d.body["audience"] != "all" || d.body["state"] != "draft" {
			t.Fatalf("%s", d.raw)
		}
		id := d.body["id"].(string)
		path := "/api/admin/announcements/" + id
		c := create(map[string]any{"kind": "urgent"}).want(t, 201, "")
		if c.body["bar"] != true || c.body["barDays"] != float64(30) {
			t.Fatalf("%s", c.raw)
		}

		// A draft is saved with problems, and not sent with them.
		bad := map[string]any{"rev": 1, "kind": "warning", "lang": "en-US", "texts": map[string]any{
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
		if cp.body["id"] == id || cp.body["kind"] != "warning" || cp.body["texts"].(map[string]any)["zh-CN"] == nil {
			t.Errorf("%s", cp.raw)
		}
		root.do("DELETE", "/api/admin/announcements/"+cp.body["id"].(string), nil).want(t, 204, "")
		root.do("GET", "/api/admin/announcements/"+cp.body["id"].(string), nil).want(t, 404, "not_found")
	})
}

// The level of a draft can be changed: what the request leaves out of the bar
// is the new level's own, and it counts as any change. A general one may have
// a bar, which is closed like a warning's.
func TestTheLevelOfAnAnnouncement(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		texts := map[string]any{"en-US": map[string]any{"title": "News", "body": "Now."}}
		id := announceDraft(t, root, "general", "News")
		path := "/api/admin/announcements/" + id
		for i, c := range []struct {
			kind string
			bar  bool
			days float64
		}{{"warning", true, 7}, {"urgent", true, 30}, {"general", false, 7}} {
			r := root.do("PUT", path, map[string]any{"rev": i + 1, "kind": c.kind, "lang": "en-US", "texts": texts}).want(t, 200, "")
			if r.body["kind"] != c.kind || r.body["bar"] != c.bar || r.body["barDays"] != c.days || r.body["rev"] != float64(i+2) {
				t.Errorf("changed to %s: %s", c.kind, r.raw)
			}
		}
		r := root.do("PUT", path, map[string]any{"rev": 4, "kind": "general", "bar": true, "lang": "en-US", "texts": texts}).want(t, 200, "")
		if r.body["bar"] != true || r.body["barDays"] != float64(7) {
			t.Fatalf("%s", r.raw)
		}
		sendAnnouncement(t, root, id)
		if _, bars := shown(t, root); fmt.Sprint(bars) != fmt.Sprint([]string{id}) {
			t.Errorf("a general one's bar: %v", bars)
		}
		sent := root.do("GET", path, nil).want(t, 200, "")
		if sent.body["barUntil"] != a.clock.Now().Add(7*24*time.Hour).UTC().Format(time.RFC3339) {
			t.Errorf("%s", sent.raw)
		}
		root.do("PUT", path, map[string]any{"rev": 5, "kind": "urgent", "lang": "en-US", "texts": texts}).want(t, 409, "announcement_state")
		root.do("POST", "/api/announcements/"+id+"/close", nil).want(t, 204, "")
		if _, bars := shown(t, root); len(bars) != 0 {
			t.Errorf("closed: %v", bars)
		}
	})
}

// A general one is blue or white; the other levels have their own color.
// Every answer that describes one says which.
func TestTheColorOfAnAnnouncement(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		texts := map[string]any{"en-US": map[string]any{"title": "News", "body": "Now."}}
		create := func(body map[string]any) result { return root.do("POST", "/api/admin/announcements", body) }
		for kind, want := range map[string]string{"general": "blue", "warning": "amber", "urgent": "red"} {
			if r := create(map[string]any{"kind": kind}).want(t, 201, ""); r.body["color"] != want {
				t.Errorf("%s: %s", kind, r.raw)
			}
		}
		for _, bad := range [][2]string{{"general", "amber"}, {"general", "green"}, {"warning", "blue"}, {"urgent", "white"}} {
			create(map[string]any{"kind": bad[0], "color": bad[1]}).want(t, 400, "invalid")
		}
		id := announceDraft(t, root, "general", "News", map[string]any{"color": "white", "bar": true})
		path := "/api/admin/announcements/" + id
		body := func(rev int, kind, color string) map[string]any {
			m := map[string]any{"rev": rev, "kind": kind, "bar": true, "lang": "en-US", "texts": texts}
			if color != "" {
				m["color"] = color
			}
			return m
		}
		root.do("PUT", path, body(1, "warning", "white")).want(t, 400, "invalid")
		if r := root.do("PUT", path, body(1, "warning", "")).want(t, 200, ""); r.body["color"] != "amber" {
			t.Errorf("%s", r.raw)
		}
		if r := root.do("PUT", path, body(2, "general", "white")).want(t, 200, ""); r.body["color"] != "white" {
			t.Errorf("%s", r.raw)
		}
		if p := root.do("POST", "/api/admin/announcements/preview", body(3, "general", "white")).want(t, 200, ""); p.body["color"] != "white" {
			t.Errorf("preview: %s", p.raw)
		}
		if c := create(map[string]any{"from": id}).want(t, 201, ""); c.body["color"] != "white" {
			t.Errorf("copy: %s", c.raw)
		}
		if c := create(map[string]any{"from": id, "kind": "urgent"}).want(t, 201, ""); c.body["color"] != "red" {
			t.Errorf("copy at another level: %s", c.raw)
		}
		sendAnnouncement(t, root, id)
		unread := root.do("GET", "/api/notifications/unread", nil).want(t, 200, "")
		if bar := unread.body["bars"].([]any)[0].(map[string]any); bar["color"] != "white" || bar["level"] != "general" {
			t.Errorf("bar: %s", unread.raw)
		}
		list := root.do("GET", "/api/notifications?kind=announcement", nil).want(t, 200, "")
		if it := list.body["items"].([]any)[0].(map[string]any); it["payload"].(map[string]any)["color"] != "white" {
			t.Errorf("center: %s", list.raw)
		}
		if r := root.do("GET", "/api/announcements/"+id, nil).want(t, 200, ""); r.body["color"] != "white" {
			t.Errorf("text: %s", r.raw)
		}
	})
}

// A client reads the text ahead while the bar is shown: that is not reading it.
func TestReadingAheadDoesNotMarkAnAnnouncementRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		id := publishAnnouncement(t, a, root, "urgent", "Update")
		reads := func() any {
			return root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, "").body["reads"]
		}
		r := root.do("GET", "/api/announcements/"+id+"?peek=1", nil).want(t, 200, "")
		if !strings.Contains(r.body["html"].(string), "<strong>all</strong>") {
			t.Errorf("%s", r.raw)
		}
		if n := unreadCount(t, root); n != 1 || reads() != float64(0) {
			t.Errorf("after reading ahead: %v unread, %v reads", n, reads())
		}
		root.do("GET", "/api/announcements/"+id, nil).want(t, 200, "")
		if n := unreadCount(t, root); n != 0 || reads() != float64(1) {
			t.Errorf("after opening: %v unread, %v reads", n, reads())
		}
		root.do("GET", "/api/announcements/an_none?peek=1", nil).want(t, 404, "not_found")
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
			mem.do("GET", "/api/notifications/unread", nil, clientHeader, "web/1").want(t, 200, "")
			var mu sync.Mutex
			var seen []string
			a.st.ObserveQueries(func(q string) { mu.Lock(); defer mu.Unlock(); seen = append(seen, q) })
			defer a.st.ObserveQueries(nil)
			mem.do("GET", "/api/notifications/unread", nil, clientHeader, "web/1").want(t, 200, "")
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(seen)
		}
		before := poll()
		for _, title := range []string{"One", "Two", "Three"} {
			sendAnnouncement(t, root, announceDraft(t, root, "warning", title, map[string]any{"conditions": map[string]any{"platforms": []any{map[string]any{"platform": "web"}}}}))
		}
		mem.do("GET", "/api/notifications/unread", nil).want(t, 200, "")
		after := poll()
		if len(after) > len(before) || slices.ContainsFunc(after, func(q string) bool { return strings.Contains(q, "announcement") }) {
			t.Errorf("%d queries before, %d after:\n%s", len(before), len(after), strings.Join(after, "\n"))
		}
		if bars := barsFrom(t, mem, "web/1"); len(bars) != 3 {
			t.Errorf("bars %v", bars)
		}
	})
}

// Who confirms says which draft they were shown: words saved meanwhile by
// another are not sent.
func TestADraftChangedSinceItWasShownIsNotConfirmed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		id := announceDraft(t, root, "general", "What A read")
		ask := func(more map[string]any) result {
			body := map[string]any{"action": "send_announcement", "announcement": id}
			for k, v := range more {
				body[k] = v
			}
			return root.do("POST", "/api/admin/confirm", body)
		}
		// B saves revision 2, half written.
		root.do("PUT", "/api/admin/announcements/"+id, map[string]any{"rev": 1, "kind": "urgent", "lang": "en-US",
			"texts": map[string]any{"en-US": map[string]any{"title": "Half", "body": ""}}}).want(t, 200, "")
		ask(map[string]any{"rev": 1}).want(t, 409, "conflict")
		ask(nil).want(t, 400, "invalid")
		ask(map[string]any{"rev": 2}).want(t, 400, "announcement_problems")
	})
}

// A change that was made but answered with an error (the request was cut off
// after the commit) must not be served on: every outcome reads again, the 409
// of the retry too.
func TestARetriedChangeIsSeenEvenWhenItIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		root := a.setup("root", pw)
		mem := a.addUser("mem", pw, "member")
		sent := publishAnnouncement(t, a, root, "warning", "Sent")
		draft := announceDraft(t, root, "general", "Draft")
		items, bars := shown(t, mem)
		if len(items) != 1 || len(bars) != 1 {
			t.Fatalf("%v %v", items, bars)
		}

		// The send: published behind the server's back.
		d, err := store.GetAnnouncement(ctx, a.st.Q(), draft)
		if err != nil {
			t.Fatal(err)
		}
		d.Published, d.NoticeID = a.clock.Now(), store.NewNotificationID(a.clock.Now())
		if err := store.PublishAnnouncement(ctx, a.st.Q(), d); err != nil {
			t.Fatal(err)
		}
		root.do("POST", "/api/admin/announcements/"+draft+"/send", map[string]any{"confirm": "c"}).want(t, 409, "announcement_state")
		if items, _ := shown(t, mem); len(items) != 2 {
			t.Errorf("after a refused send: %v", items)
		}

		// The withdrawal.
		if err := store.WithdrawAnnouncement(ctx, a.st.Q(), sent, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		root.do("POST", "/api/admin/announcements/"+sent+"/withdraw", nil).want(t, 409, "announcement_state")
		if items, bars := shown(t, mem); len(items) != 1 || len(bars) != 0 {
			t.Errorf("after a refused withdrawal: %v %v", items, bars)
		}

		// The bar's end, of one withdrawn meanwhile.
		other := publishAnnouncement(t, a, root, "warning", "Other")
		if _, bars := shown(t, mem); len(bars) != 1 {
			t.Fatalf("%v", bars)
		}
		if err := store.WithdrawAnnouncement(ctx, a.st.Q(), other, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		root.do("PATCH", "/api/admin/announcements/"+other+"/bar", map[string]any{"until": a.clock.Now().Format(time.RFC3339)}).want(t, 409, "announcement_state")
		if _, bars := shown(t, mem); len(bars) != 0 {
			t.Errorf("after a refused change of the bar: %v", bars)
		}
	})
}

// When the live announcements cannot be read after a restart, that is not
// "nothing is live": what a person closed stays closed.
func TestAFailedFirstReadDoesNotBringClosedBarsBack(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		root := a.setup("root", pw)
		mem := a.addUser("mem", pw, "member")
		id := publishAnnouncement(t, a, root, "warning", "Closed")
		mem.do("POST", "/api/announcements/"+id+"/close", nil).want(t, 204, "")
		a.restart(t)
		a.clock.Advance(time.Hour) // the cached copy of the account is old
		rename := func(from, to string) {
			if _, err := a.st.Q().Exec(ctx, "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
				t.Fatal(err)
			}
		}
		rename("announcement_texts", "announcement_texts_away")
		_, bars := shown(t, mem)
		rename("announcement_texts_away", "announcement_texts")
		if len(bars) != 0 {
			t.Errorf("while it cannot be read: %v", bars)
		}
		if items, bars := shown(t, mem); len(items) != 1 || len(bars) != 0 {
			t.Errorf("after it could: %v %v", items, bars)
		}
	})
}

// Purging the person who sent one leaves it, without their name; deleting an
// organization takes it out of those it was for, without widening them.
func TestAnnouncementsOutliveTheirSenderAndTheirOrganizations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		root := a.setup("root", pw)
		ops := a.addUser("opsadmin", pw, "admin")
		opsID := mustUserID(t, a, "opsadmin")
		id := publishAnnouncement(t, a, ops, "general", "From ops")
		ops.do("GET", "/api/announcements/"+id, nil).want(t, 200, "")

		root.reverify(t)
		item := root.do("DELETE", "/api/users/"+opsID, map[string]any{}).want(t, 200, "").body["id"].(string)
		tok := confirmFor(t, root, "purge", "items", item)
		root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		got := root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, "")
		if got.body["state"] != "live" || got.body["reads"] != float64(0) || strings.Contains(got.raw, "opsadmin") {
			t.Errorf("after the sender was purged: %s", got.raw)
		}
		root.do("GET", "/api/admin/announcements", nil).want(t, 200, "")

		root.putSetting("features.tenancy", true).want(t, 200, "")
		org := root.do("POST", "/api/admin/tenants", map[string]any{"slug": "acme", "name": "Acme"}).want(t, 201, "").body["id"].(string)
		now := a.clock.Now()
		forOrg := store.Announcement{ID: "an_org", State: store.AnnouncementDraft, Kind: store.AnnouncementGeneral, Color: store.AnnouncementBlue, Audience: store.AudienceTenants, Lang: "en-US", Rev: 1,
			Created: now, Updated: now, Texts: map[string]store.AnnouncementText{"en-US": {Title: "Acme", Body: "x"}}, Tenants: []string{org}}
		if err := store.InsertAnnouncement(ctx, a.st.Q(), forOrg); err != nil {
			t.Fatal(err)
		}
		root.reverify(t)
		root.do("DELETE", "/api/admin/tenants/"+org, nil).want(t, 204, "")
		after, err := store.GetAnnouncement(ctx, a.st.Q(), "an_org")
		if err != nil || len(after.Tenants) != 0 || after.Audience != store.AudienceTenants {
			t.Errorf("after the organization was deleted: %+v %v", after, err)
		}
	})
}
