package api_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

const (
	oldPhone = "android/1.3.2 (os android; bridge 1; web dev)"
	newPhone = "android/1.4.0 (os android; bridge 1; web dev)"
)

func conditions(platforms []any, role string, langs ...string) map[string]any {
	if platforms == nil {
		platforms = []any{}
	}
	return map[string]any{"platforms": platforms, "role": role, "langs": append([]string{}, langs...)}
}

func below(platform, version string) map[string]any {
	return map[string]any{"platform": platform, "from": "", "below": version}
}

// barsFrom are the bars a request of this client is given.
func barsFrom(t *testing.T, c *client, says string) []string {
	t.Helper()
	var out []string
	got, _ := c.do("GET", "/api/notifications/unread", nil, clientHeader, says).want(t, 200, "").body["bars"].([]any)
	for _, b := range got {
		out = append(out, b.(map[string]any)["id"].(string))
	}
	return out
}

// Conditions are decided for the device at each request: in the bars, the
// badge, the list, reading and closing.
func TestAnAnnouncementIsShownToTheDevicesThatMeetItsConditions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := announceDraft(t, f.root, "warning", "Update", map[string]any{
			"conditions": conditions([]any{below("android", "1.4.0"), below("ios", "1.4.0")}, "org_admin")})
		sendAnnouncement(t, f.root, id)

		// The administrator of an organization, on each device.
		read := "/api/announcements/" + id
		for says, want := range map[string]bool{oldPhone: true, "ios/1.3 (os ios)": true, newPhone: false, "android/unknown (os android)": false,
			"desktop/1.3.2 (os windows)": false, "web/1.3.2 (os android)": false, "": false} {
			list := f.dualA.do("GET", "/api/notifications?kind=announcement", nil, clientHeader, says).want(t, 200, "").body["items"].([]any)
			unread := f.dualA.do("GET", "/api/notifications/unread", nil, clientHeader, says).want(t, 200, "")
			peek := f.dualA.do("GET", read+"?peek=1", nil, clientHeader, says)
			if got := slices.Contains(barsFrom(t, f.dualA, says), id); got != want || (len(list) == 1) != want || (peek.code == 200) != want {
				t.Errorf("%q: bar %v, %d listed, read %d, want %v", says, got, len(list), peek.code, want)
			}
			if strings.Contains(unread.raw, `"test"`) {
				t.Errorf("not a test: %s", unread.raw)
			}
			if !want {
				f.dualA.do("POST", read+"/close", nil, clientHeader, says).want(t, 404, "not_found")
			}
		}
		// Neither a member nor a site administrator who administers no organization.
		for who, c := range map[string]*client{"a member": f.memA, "the site's administrator": f.root} {
			if got := barsFrom(t, c, oldPhone); len(got) != 0 {
				t.Errorf("%s sees %v", who, got)
			}
		}
		// Reading all on the updated device leaves the old one's.
		f.dualA.do("POST", "/api/notifications/read-all", map[string]any{}, clientHeader, newPhone).want(t, 200, "")
		if got := f.root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, ""); got.body["reads"] != float64(0) {
			t.Errorf("%s", got.raw)
		}
		// Closed on one device it is closed on all.
		f.dualA.do("POST", read+"/close", nil, clientHeader, oldPhone).want(t, 204, "")
		if got := barsFrom(t, f.dualA, "ios/1.3 (os ios)"); len(got) != 0 {
			t.Errorf("closed: %v", got)
		}
		// The same after a restart, for another.
		a.restart(t)
		if len(barsFrom(t, f.admB, oldPhone)) != 1 || len(barsFrom(t, f.admB, newPhone)) != 0 {
			t.Error("after a restart")
		}
		// Conditions that cannot be read are met by nobody, on any device.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE announcements SET conditions = '{"plan":"free"}' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		a.restart(t)
		if got := barsFrom(t, f.admB, oldPhone); len(got) != 0 {
			t.Errorf("unreadable conditions: %v", got)
		}
		if got := f.root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, ""); got.body["conditions"] != nil {
			t.Errorf("%s", got.raw)
		}
	})
}

func TestTheConditionsOfADraft(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		const A = "/api/admin/announcements"
		id := announceDraft(t, root, "warning", "Update")
		put := func(rev int, more map[string]any) result {
			body := map[string]any{"rev": rev, "kind": "warning", "lang": "en-US", "texts": map[string]any{"en-US": map[string]any{"title": "Update", "body": "Now."}}}
			for k, v := range more {
				body[k] = v
			}
			return root.do("PUT", A+"/"+id, body)
		}
		none := fmt.Sprint(root.do("GET", A+"/"+id, nil).want(t, 200, "").body["conditions"])
		if none != fmt.Sprint(map[string]any{"platforms": []any{}, "role": "", "langs": []any{}}) {
			t.Fatalf("none: %s", none)
		}
		want := conditions([]any{below("ios", "1.4")}, "org_admin", "zh-CN")
		if r := put(1, map[string]any{"conditions": want}).want(t, 200, ""); fmt.Sprint(r.body["conditions"]) != fmt.Sprint(want) {
			t.Errorf("%s", r.raw)
		}
		// Left out they stay; a null is no "none".
		if r := put(2, nil).want(t, 200, ""); fmt.Sprint(r.body["conditions"]) != fmt.Sprint(want) {
			t.Errorf("%s", r.raw)
		}
		put(3, map[string]any{"conditions": nil}).want(t, 400, "invalid")
		root.do("POST", A, map[string]any{"conditions": nil}).want(t, 400, "invalid")
		root.do("POST", A+"/audience", map[string]any{}).want(t, 400, "invalid")
		// A copy has them, unless it says others.
		if r := root.do("POST", A, map[string]any{"from": id}).want(t, 201, ""); fmt.Sprint(r.body["conditions"]) != fmt.Sprint(want) {
			t.Errorf("%s", r.raw)
		}
		if r := root.do("POST", A, map[string]any{"from": id, "conditions": map[string]any{}}).want(t, 201, ""); fmt.Sprint(r.body["conditions"]) != none {
			t.Errorf("%s", r.raw)
		}

		// Kept ones that cannot be read stay so through a save and a copy, and are not sent.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE announcements SET conditions = '' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if r := put(3, nil).want(t, 200, ""); r.body["conditions"] != nil {
			t.Errorf("%s", r.raw)
		}
		if r := root.do("POST", A, map[string]any{"from": id}).want(t, 201, ""); r.body["conditions"] != nil {
			t.Errorf("%s", r.raw)
		}
		if r := confirmAnnouncement(t, root, id).want(t, 400, "announcement_problems"); !strings.Contains(r.raw, `"lang":"","code":"conditions"`) {
			t.Errorf("%s", r.raw)
		}
		// A range that is empty is kept, and not sent.
		empty := map[string]any{"platforms": []any{map[string]any{"platform": "ios", "from": "1.10", "below": "1.9"}}}
		put(4, map[string]any{"conditions": empty}).want(t, 200, "")
		confirmAnnouncement(t, root, id).want(t, 400, "announcement_problems")
		put(5, map[string]any{"conditions": map[string]any{}}).want(t, 200, "")
		confirmAnnouncement(t, root, id).want(t, 200, "")
	})
}

// The counts, their minute, and what is kept of them at the sending.
func TestHowManyMeetTheConditions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		const A = "/api/admin/announcements"
		says := func(c *client, header string) {
			c.do("GET", "/api/notifications/unread", nil, clientHeader, header).want(t, 200, "")
		}
		// dual's sign-ins (a third says nothing), and one each of an administrator and a member.
		says(f.dualA, oldPhone)
		says(f.dualB, "ios/1.10.0 (os ios)")
		says(f.admB, "android/1.4 (os android)")
		says(f.memA, "android/nightly (os android)")
		says(f.memB, "web/abc (os linux)")
		count := func(w map[string]any) string {
			b := f.root.do("POST", A+"/audience", map[string]any{"conditions": w}).want(t, 200, "").body
			return fmt.Sprint(b["people"], " ", b["devices"], " ", b["everyone"], " ", b["estimate"])
		}
		for _, c := range []struct {
			w    map[string]any
			want string
		}{
			{conditions(nil, "org_admin"), "3 5 6 true"},
			{conditions([]any{below("android", "1.4.0")}, ""), "1 1 6 true"},
			{conditions([]any{below("android", "2"), below("ios", "2")}, ""), "2 3 6 true"},
			{conditions([]any{map[string]any{"platform": "android"}}, ""), "3 3 6 true"},
			{conditions([]any{map[string]any{"platform": "android"}}, "org_admin"), "2 2 6 true"},
			{conditions([]any{below("windows", "9")}, ""), "0 0 6 true"},
			{conditions([]any{map[string]any{"platform": "ios", "from": "2", "below": "1"}}, ""), "0 0 6 true"},
		} {
			if got := count(c.w); got != c.want {
				t.Errorf("%v: %s, want %s", c.w, got, c.want)
			}
		}

		devices := f.root.do("GET", A+"/devices", nil).want(t, 200, "")
		var order []string
		for _, p := range devices.body["platforms"].([]any) {
			m := p.(map[string]any)
			order = append(order, m["platform"].(string))
			if m["platform"] == "android" && fmt.Sprint(m["devices"], m["unknown"], m["versions"]) !=
				"3 1 [map[devices:1 older:1 version:1.4] map[devices:1 older:0 version:1.3.2]]" {
				t.Errorf("%v", m)
			}
			if m["platform"] == "web" && (m["devices"] != float64(1) || len(m["versions"].([]any)) != 0) {
				t.Errorf("%v", m)
			}
		}
		if fmt.Sprint(order) != "[ios android windows macos linux web]" || devices.body["days"] != float64(30) {
			t.Errorf("%s", devices.raw)
		}

		// A disabled account counts among the disabled alone, a minute later at the latest.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE users SET disabled = 1 WHERE id = ?`, mustUserID(t, a, "adm-b")); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(time.Minute)
		if got := count(conditions(nil, "org_admin")); got != "2 4 5 true" {
			t.Errorf("after one was disabled: %s", got)
		}

		plan := func(id string) map[string]any {
			r := confirmAnnouncement(t, f.root, id).want(t, 200, "")
			line := r.body["plan"].([]any)[0].(map[string]any)
			if r.body["count"] != line["people"] {
				t.Errorf("%s", r.raw)
			}
			return line
		}
		all := plan(announceDraft(t, f.root, "urgent", "Everyone"))
		if all["people"] != float64(5) || all["disabled"] != float64(1) || all["estimate"] != false || all["typeCount"] != true {
			t.Errorf("%v", all)
		}
		if w := plan(announceDraft(t, f.root, "warning", "Everyone")); w["typeCount"] != false {
			t.Errorf("%v", w)
		}
		nobody := announceDraft(t, f.root, "urgent", "Later", map[string]any{"conditions": conditions([]any{below("windows", "2")}, "")})
		if p := plan(nobody); p["people"] != float64(0) || p["typeCount"] != false || p["estimate"] != true || len(p["languages"].([]any)) != 0 {
			t.Errorf("%v", p)
		}
		sendAnnouncement(t, f.root, nobody)
		some := announceDraft(t, f.root, "warning", "Admins", map[string]any{"conditions": conditions(nil, "org_admin")})
		sendAnnouncement(t, f.root, some)
		got := f.root.do("GET", A+"/"+some, nil).want(t, 200, "")
		if fmt.Sprint(got.body["reach"]) != "map[devices:4 people:2]" || got.body["showsUntil"] != got.body["barUntil"] {
			t.Errorf("%s", got.raw)
		}
		a.auth.FlushAudit(context.Background())
		if rows := f.root.audit(t, "announcement_sent"); len(rows) != 2 || !strings.Contains(fmt.Sprint(rows), "org_admin") {
			t.Errorf("%v", rows)
		}
	})
}

// A draft is shown to its writer alone, whatever its conditions, and leaves no
// mark.
func TestShowingADraftToOneself(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		ops := a.addUser("opsadmin", pw, "admin")
		const A = "/api/admin/announcements"
		id := announceDraft(t, root, "general", "Mine", map[string]any{"bar": true, "conditions": conditions([]any{below("ios", "1")}, "")})
		show := func(id string, body map[string]any) result { return root.do("POST", A+"/"+id+"/show-me", body) }
		show(id, map[string]any{}).want(t, 400, "invalid")
		show(id, map[string]any{"rev": 2}).want(t, 409, "conflict")
		show(id, map[string]any{"rev": 1, "lang": "zh-CN"}).want(t, 400, "invalid")
		bad := root.do("POST", A, map[string]any{}).want(t, 201, "").body["id"].(string)
		show(bad, map[string]any{"rev": 1}).want(t, 400, "announcement_problems")

		// With nothing sent, and before an urgent one that is.
		r := show(id, map[string]any{"rev": 1}).want(t, 200, "")
		own := r.body["id"].(string)
		if own == id || r.body["until"] != a.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339) {
			t.Errorf("%s", r.raw)
		}
		if items, bars := shown(t, root); fmt.Sprint(items, bars) != fmt.Sprint([]string{own}, []string{own}) {
			t.Errorf("%v %v", items, bars)
		}
		urgent := publishAnnouncement(t, a, root, "urgent", "Sent")
		_, bars := shown(t, root)
		if fmt.Sprint(bars) != fmt.Sprint([]string{own, urgent}) {
			t.Errorf("bars %v", bars)
		}
		unread := root.do("GET", "/api/notifications/unread", nil).want(t, 200, "")
		if unread.body["count"] != float64(2) || strings.Count(unread.raw, `"test":true`) != 1 {
			t.Errorf("%s", unread.raw)
		}
		// Nobody else, by its id either.
		if items, _ := shown(t, ops); fmt.Sprint(items) != fmt.Sprint([]string{urgent}) {
			t.Errorf("another sees %v", items)
		}
		ops.do("GET", "/api/announcements/"+own, nil).want(t, 404, "not_found")

		// Read, all at once with the sent one, and closed.
		text := root.do("GET", "/api/announcements/"+own+"?peek=1", nil).want(t, 200, "")
		if text.body["test"] != true || text.body["title"] != "Mine" || !strings.Contains(text.body["html"].(string), "<strong>all</strong>") {
			t.Errorf("%s", text.raw)
		}
		root.do("POST", "/api/notifications/read-all", map[string]any{}).want(t, 200, "")
		if n := unreadCount(t, root); n != 0 {
			t.Errorf("unread %v", n)
		}
		root.do("POST", "/api/announcements/"+own+"/close", nil).want(t, 204, "")
		if items, _ := shown(t, root); fmt.Sprint(items) != fmt.Sprint([]string{urgent}) {
			t.Errorf("closed: %v", items)
		}
		marks, err := store.AnnouncementMarks(context.Background(), a.st.Q(), mustUserID(t, a, "root"))
		if err != nil || len(marks) != 1 {
			t.Errorf("marks %v %v", marks, err)
		}

		// Another takes its place; the hour, a change of the draft, deleting and sending.
		first := show(id, map[string]any{"rev": 1}).want(t, 200, "").body["id"].(string)
		second := show(id, map[string]any{"rev": 1}).want(t, 200, "").body["id"].(string)
		root.do("GET", "/api/announcements/"+first, nil).want(t, 404, "not_found")
		root.do("PUT", A+"/"+id, map[string]any{"rev": 1, "kind": "general", "lang": "en-US", "texts": map[string]any{"en-US": map[string]any{"title": "Changed", "body": "x"}},
			"conditions": map[string]any{}}).want(t, 200, "")
		if r := root.do("GET", "/api/announcements/"+second, nil).want(t, 200, ""); r.body["title"] != "Mine" {
			t.Errorf("%s", r.raw)
		}
		a.clock.Advance(time.Hour)
		root.do("GET", "/api/announcements/"+second, nil).want(t, 404, "not_found")
		// Without a bar it is in the center alone.
		third := show(id, map[string]any{"rev": 2}).want(t, 200, "").body["id"].(string)
		if items, bars := shown(t, root); items[0] != third || slices.Contains(bars, third) {
			t.Errorf("%v %v", items, bars)
		}
		root.reverify(t)
		sendAnnouncement(t, root, id)
		root.do("GET", "/api/announcements/"+third, nil).want(t, 404, "not_found")
		show(id, map[string]any{"rev": 2}).want(t, 409, "announcement_state")
		gone := announceDraft(t, root, "general", "Gone")
		fourth := show(gone, map[string]any{"rev": 1}).want(t, 200, "").body["id"].(string)
		root.do("DELETE", A+"/"+gone, nil).want(t, 204, "")
		root.do("GET", "/api/announcements/"+fourth, nil).want(t, 404, "not_found")
	})
}

// during does something once, in the middle of a request: before its first
// statement that has these words.
func during(a *acc, words string, do func()) {
	var done atomic.Bool
	a.st.ObserveQueries(func(q string) {
		if strings.Contains(q, words) && done.CompareAndSwap(false, true) {
			do()
		}
	})
}

// A showing that ends while a request marks it is not taken for an
// announcement that was sent, and the marks of those are kept.
func TestAShowingThatEndsWhileItIsMarkedLeavesNoMark(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		me := mustUserID(t, a, "root")
		sent := publishAnnouncement(t, a, root, "general", "Sent")
		show := "/api/admin/announcements/" + announceDraft(t, root, "warning", "Mine") + "/show-me"
		root.do("POST", show, map[string]any{"rev": 1}).want(t, 200, "")
		var again result
		during(a, "UPDATE notifications", func() {
			// The marks are read anew, with the showing in hand: then another takes its place.
			a.auth.MarksChanged(me)
			during(a, "FROM announcement_reads", func() { again = root.do("POST", show, map[string]any{"rev": 1}) })
		})
		got := root.do("POST", "/api/notifications/read-all", map[string]any{})
		a.st.ObserveQueries(nil)
		if again.code != 200 {
			t.Fatalf("nothing took the place of the showing: %d %s", again.code, again.raw)
		}
		got.want(t, 200, "")
		marks, err := store.AnnouncementMarks(context.Background(), a.st.Q(), me)
		if _, ok := marks[sent]; err != nil || !ok || len(marks) != 1 {
			t.Errorf("marks %v %v", marks, err)
		}
	})
}

// A draft that is sent or deleted while it is being shown is not left standing.
func TestADraftThatGoesWhileItIsShownIsNotShown(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		const A = "/api/admin/announcements/"
		for name, want := range map[string]int{"sent": 409, "deleted": 404} {
			id := announceDraft(t, root, "warning", "Mine")
			tok := confirmAnnouncement(t, root, id).want(t, 200, "").body["confirm"]
			var gone result
			// The last statement of the read of a draft.
			during(a, "FROM announcement_targets", func() {
				if name == "sent" {
					gone = root.do("POST", A+id+"/send", map[string]any{"confirm": tok})
				} else {
					gone = root.do("DELETE", A+id, nil)
				}
			})
			r := root.do("POST", A+id+"/show-me", map[string]any{"rev": 1})
			a.st.ObserveQueries(nil)
			if gone.code != 200 && gone.code != 204 {
				t.Fatalf("%s: %d %s", name, gone.code, gone.raw)
			}
			if r.code != want {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
			if got := root.do("GET", "/api/notifications/unread", nil).want(t, 200, ""); strings.Contains(got.raw, `"test"`) {
				t.Errorf("%s: %s", name, got.raw)
			}
		}
	})
}

// The list: those shown now, the drafts, the ended ones, over pages, while a
// bar ends between two of them.
func TestTheListOfAnnouncementsByWhatIsShown(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		const A = "/api/admin/announcements"
		news := publishAnnouncement(t, a, root, "general", "Number one")
		short := announceDraft(t, root, "warning", "Number two", map[string]any{"barDays": 1})
		sendAnnouncement(t, root, short)
		a.clock.Advance(time.Second)
		taken := publishAnnouncement(t, a, root, "warning", "Number three")
		root.do("POST", A+"/"+taken+"/withdraw", nil).want(t, 200, "")
		draft := announceDraft(t, root, "general", "Number four")
		a.clock.Advance(time.Second)
		later := announceDraft(t, root, "general", "Five")
		root.do("GET", "/api/announcements/"+news, nil).want(t, 200, "")

		list := func(query string) (ids []string, r result) {
			r = root.do("GET", A+"?"+query, nil).want(t, 200, "")
			for _, it := range r.body["items"].([]any) {
				ids = append(ids, it.(map[string]any)["id"].(string))
			}
			return ids, r
		}
		check := func(query, counts string, want ...string) {
			t.Helper()
			ids, r := list(query)
			if fmt.Sprint(ids) != fmt.Sprint(want) || fmt.Sprint(r.body["counts"]) != "map["+counts+"]" {
				t.Errorf("%s: %s, want %v", query, r.raw, want)
			}
		}
		const all = "draft:2 ended:1 showing:2"
		check("", all, short, news, later, draft, taken)
		check("state=showing", all, short, news)
		check("state=draft&limit=1", all, later)
		check("state=ended", all, taken)
		check("state=live", all, short, news)
		check("state=withdrawn", all, taken)
		check("q=number&state=draft", "draft:1 ended:1 showing:2", draft)
		root.do("GET", A+"?state=gone", nil).want(t, 400, "invalid")
		for _, cur := range []string{"1:1", "1:0:1:x\x00y", "1:0:1:\xff\xfe"} {
			root.do("GET", A+"?cursor="+base64.RawURLEncoding.EncodeToString([]byte(cur)), nil).want(t, 400, "invalid")
		}

		_, r := list("state=showing")
		first, last := r.body["items"].([]any)[0].(map[string]any), r.body["items"].([]any)[1].(map[string]any)
		sent, err := time.Parse(time.RFC3339, last["published"].(string))
		if err != nil || first["showsUntil"] != first["barUntil"] || last["reads"] != float64(1) || last["reach"] == nil ||
			last["showsUntil"] != sent.Add(180*24*time.Hour).Format(time.RFC3339) {
			t.Errorf("%s", r.raw)
		}

		// The bar of the first ends after the first page: it is not listed again.
		var walked []string
		cursor := ""
		for page := 0; page < 10; page++ {
			ids, r := list("limit=2" + cursor)
			walked = append(walked, ids...)
			next := r.body["next"].(string)
			if next == "" {
				break
			}
			cursor = "&cursor=" + next
			if page == 0 {
				a.clock.Advance(25 * time.Hour)
			}
		}
		if fmt.Sprint(walked) != fmt.Sprint([]string{short, news, later, draft, taken}) {
			t.Errorf("walked %v", walked)
		}
		check("state=ended", "draft:2 ended:2 showing:1", taken, short)
	})
}
