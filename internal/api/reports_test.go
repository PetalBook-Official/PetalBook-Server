package api_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Reports (Core's docs/api.md, "Reports and content rules").

const rpPath = "/api/admin/reports"

// rpFx is two organisations with a shared space of B's that a member made (so that its administrator owns nothing of
// it), which dual reads, and a page in it.
type rpFx struct {
	*tenFx
	sid, page string
}

func newReportFx(t *testing.T, a *acc) rpFx {
	t.Helper()
	f := rpFx{tenFx: newTenFx(t, a)}
	f.sid = f.memB.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
	f.memB.adds(t, f.sid, "dual", "viewer")
	f.page = mkPage(t, f.memB, f.sid, "Rude words", "what was said", nil)
	return f
}

func rpBody(target map[string]any, category string, more ...any) map[string]any {
	b := map[string]any{"target": target, "category": category, "text": "look at this"}
	for i := 0; i+1 < len(more); i += 2 {
		b[more[i].(string)] = more[i+1]
	}
	return b
}

func (f rpFx) pageTarget() map[string]any {
	return map[string]any{"kind": "page", "space": f.sid, "page": f.page}
}

// reports are the items of a list.
func reportsOf(t *testing.T, c *client, query string, headers ...string) []map[string]any {
	t.Helper()
	r := c.do("GET", rpPath+query, nil, headers...).want(t, 200, "")
	var out []map[string]any
	for _, it := range r.body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func oneReport(t *testing.T, c *client, headers ...string) string {
	t.Helper()
	items := reportsOf(t, c, "", headers...)
	if len(items) != 1 {
		t.Fatalf("%d reports: %v", len(items), items)
	}
	return items[0]["id"].(string)
}

// closeReports closes and returns the result of each id.
func closeReports(t *testing.T, c *client, body map[string]any, headers ...string) []map[string]any {
	t.Helper()
	r := c.do("POST", rpPath+"/close", body, headers...).want(t, 200, "")
	var out []map[string]any
	for _, it := range r.body["results"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func wantClosed(t *testing.T, c *client, id string, actions []string, more ...any) map[string]any {
	t.Helper()
	body := map[string]any{"ids": []string{id}, "actions": actions, "note": "against the rules"}
	for i := 0; i+1 < len(more); i += 2 {
		body[more[i].(string)] = more[i+1]
	}
	res := closeReports(t, c, body)
	if len(res) != 1 || res[0]["error"] != nil {
		t.Fatalf("%v", res)
	}
	return res[0]
}

func TestAReportIsReadOnlyByThoseWhoHandleIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		// What cannot be read is one answer, whoever asks and whatever is wrong with it.
		var missing string
		for name, try := range map[string]struct {
			c *client
			t map[string]any
		}{
			"a member of another organisation":  {f.memA, f.pageTarget()},
			"its administrator":                 {f.admA, f.pageTarget()},
			"an administrator who is no member": {f.admB, f.pageTarget()},
			"the site's administrator":          {f.root, f.pageTarget()},
			"a page that does not exist":        {f.dualB, map[string]any{"kind": "page", "space": f.sid, "page": "01JD3K8Q7Z0000000000000000"}},
			"a space that does not exist":       {f.dualB, map[string]any{"kind": "space", "space": fakeID}},
			"a person who does not exist":       {f.dualB, map[string]any{"kind": "person", "user": fakeID}},
			"an address nothing is served at":   {f.dualB, map[string]any{"kind": "public_page", "url": "/p/nothing/here"}},
		} {
			r := try.c.do("POST", "/api/reports", rpBody(try.t, "spam")).want(t, 404, "not_found")
			if missing == "" {
				missing = r.raw
			}
			if r.raw != missing {
				t.Errorf("%s answers %s, not %s", name, r.raw, missing)
			}
		}
		f.tokA.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 403, "token_scope")
		f.tokA.do("GET", rpPath, nil).want(t, 403, "token_scope")
		a.newClient("").do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 401, "")

		personal := f.dual.do("GET", "/api/spaces", nil).want(t, 200, "")
		var home string
		for _, s := range personal.body["spaces"].([]any) {
			if m := s.(map[string]any); m["personal"] == true {
				home = m["id"].(string)
			}
		}
		for name, body := range map[string]map[string]any{
			"unknown kind":       rpBody(map[string]any{"kind": "comment", "space": f.sid}, "spam"),
			"unknown category":   rpBody(f.pageTarget(), "boring"),
			"unknown to":         rpBody(f.pageTarget(), "spam", "to", "police"),
			"a field not taken":  rpBody(map[string]any{"kind": "space", "space": f.sid, "page": f.page}, "spam"),
			"other with no text": {"target": f.pageTarget(), "category": "other", "text": "  "},
			"text too long":      {"target": f.pageTarget(), "category": "spam", "text": strings.Repeat("x", 2001)},
			"a NUL":              {"target": f.pageTarget(), "category": "spam", "text": "a\x00b"},
			"oneself":            rpBody(map[string]any{"kind": "person", "user": f.userDual}, "spam"),
			"a personal space":   rpBody(map[string]any{"kind": "space", "space": home}, "spam"),
			"a query in the url": rpBody(map[string]any{"kind": "public_page", "url": "/p/a/b?c=1"}, "spam"),
		} {
			if r := f.dual.do("POST", "/api/reports", body); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
		}

		r := f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "harassment")).want(t, 201, "")
		if r.body["to"] != "organisation" || r.body["respondHours"] != float64(72) || r.body["id"] != nil || r.body["reviewed"] != nil {
			t.Fatal(r.raw)
		}
		id := oneReport(t, f.admB)
		d := f.admB.do("GET", rpPath+"/"+id, nil).want(t, 200, "")
		entry := d.body["entries"].([]any)[0].(map[string]any)
		if d.body["title"] != "Rude words" || d.body["count"] != float64(1) || entry["text"] != "look at this" || entry["user"].(map[string]any)["username"] != "dual" ||
			d.body["space"].(map[string]any)["name"] != "Notes" || d.body["organization"].(map[string]any)["id"] != f.tenB {
			t.Fatal(d.raw)
		}
		copyR := f.admB.do("GET", rpPath+"/"+id+"/copies/1", nil).want(t, 200, "")
		if !strings.Contains(copyR.body["text"].(string), "what was said") || copyR.resp.Header.Get("Cache-Control") != "private, no-store" || copyR.resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatal(copyR.raw, copyR.resp.Header)
		}
		f.admB.do("GET", rpPath+"/"+id+"/copies/1", nil).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		if rows := f.admB.audit(t, "report_viewed"); len(rows) != 1 {
			t.Fatalf("%d rows of a copy read twice", len(rows))
		}
		f.admB.do("GET", rpPath+"/"+id+"/copies/2", nil).want(t, 404, "not_found")
		f.admB.do("GET", rpPath+"/"+id+"/copies/1/files/0", nil).want(t, 404, "not_found")

		// Nobody else: another organisation, a member, the site in its own scope.
		if n := len(reportsOf(t, f.admA, "")); n != 0 {
			t.Fatalf("another organisation sees %d", n)
		}
		f.admA.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
		f.admA.do("GET", rpPath+"/"+id+"/copies/1", nil).want(t, 404, "not_found")
		f.memB.do("GET", rpPath, nil).want(t, 403, "forbidden")
		if n := len(reportsOf(t, f.root, "")); n != 0 {
			t.Fatalf("the site sees %d of an organisation's", n)
		}
		f.root.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
		f.root.do("GET", rpPath, nil, "PetalBook-Scope", "tenant:"+store.DefaultTenantID).want(t, 400, "invalid")
		if oneReport(t, f.root, "PetalBook-Scope", "tenant:"+f.tenB) != id {
			t.Fatal("the organisation's console")
		}
		res := closeReports(t, f.admA, map[string]any{"ids": []string{id}, "actions": []string{}})
		if res[0]["error"] != "not_found" {
			t.Fatal(res)
		}

		// The person it is about does not see it, though they administer.
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": mustUserID(t, a, "adm-b")}, "hate")).want(t, 201, "")
		if n := len(reportsOf(t, f.admB, "")); n != 1 {
			t.Fatalf("an administrator sees %d, their own case among them", n)
		}
		// Nobody there may handle it, so the site has it.
		if items := reportsOf(t, f.root, ""); len(items) != 1 || items[0]["kind"] != "person" || items[0]["to"] != "site" {
			t.Fatal(items)
		}
		// A space the only administrator owns is the site's to handle too.
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB}, "spam")).want(t, 201, "")
		if n := len(reportsOf(t, f.admB, "")); n != 2 {
			t.Fatal(n)
		}
	})
}

func TestReportsOfOneTargetJoinAndAFloodIsStopped(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		var wg sync.WaitGroup
		var mu sync.Mutex
		codes := map[int]int{}
		for i := range 25 {
			c := f.dualB
			if i%5 == 0 {
				c = f.memB
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := c.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam"))
				mu.Lock()
				codes[r.code]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		// dual sent twenty, all counted; memB five: two people, one report.
		if codes[201] != 25 {
			t.Fatal(codes)
		}
		items := reportsOf(t, f.admB, "")
		if len(items) != 1 || items[0]["count"] != float64(2) {
			t.Fatal(items)
		}
		notes := fbNotes(t, f.admB, "report_received")
		if len(notes) != 1 {
			t.Fatalf("%d notifications for one report", len(notes))
		}
		r := f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		a.clock.Advance(25 * time.Hour)
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "violence")).want(t, 201, "")
		id := items[0]["id"].(string)
		d := f.admB.do("GET", rpPath+"/"+id, nil).want(t, 200, "")
		if len(d.body["entries"].([]any)) != 2 || len(d.body["copies"].([]any)) != 1 || items[0]["category"] != "spam" {
			t.Fatal(d.raw)
		}
		if o := f.admB.do("GET", rpPath+"?limit=1", nil).want(t, 200, ""); o.body["overdue"] != float64(0) {
			t.Fatal(o.raw)
		}
		a.clock.Advance(80 * time.Hour)
		if o := f.admB.do("GET", rpPath, nil).want(t, 200, ""); o.body["overdue"] != float64(1) {
			t.Fatal(o.raw)
		}
	})
}

func TestAReportClosedWithoutActionIsNotOpenedAgainByTheSamePerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		id := oneReport(t, f.admB)
		if res := closeReports(t, f.admB, map[string]any{"ids": []string{id, fakeID}, "actions": []string{}}); res[0]["error"] != nil || res[1]["error"] != "not_found" {
			t.Fatal(res)
		}
		if res := closeReports(t, f.admB, map[string]any{"ids": []string{id}, "actions": []string{}}); res[0]["error"] != "conflict" {
			t.Fatal(res)
		}
		closed := reportsOf(t, f.admB, "?state=closed")
		if len(closed) != 1 || closed[0]["outcome"].(map[string]any)["by"].(map[string]any)["username"] != "adm-b" {
			t.Fatal(closed)
		}
		told := fbNotes(t, f.dualB, "report_closed")
		if len(told) != 1 || told[0]["payload"].(map[string]any)["action"] != false {
			t.Fatal(told)
		}
		r := f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 200, "")
		if r.body["reviewed"] != true {
			t.Fatal(r.raw)
		}
		if n := len(reportsOf(t, f.admB, "")); n != 0 {
			t.Fatal("it opened again")
		}
		// Another person's does, and theirs in another category.
		f.memB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		d := f.admB.do("GET", rpPath+"/"+oneReport(t, f.admB), nil).want(t, 200, "")
		if e := d.body["earlier"].(map[string]any); e["about"] != "space" || e["none"] != float64(1) || e["action"] != float64(0) {
			t.Fatal(d.raw)
		}
	})
}

func TestChildSafetyGoesToTheSiteAndIsDueAtOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		r := f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "child_safety", "to", "organisation")).want(t, 201, "")
		if r.body["to"] != "site" {
			t.Fatal(r.raw)
		}
		l := f.root.do("GET", rpPath, nil).want(t, 200, "")
		it := l.body["items"].([]any)[0].(map[string]any)
		if l.body["overdue"] != float64(1) || it["due"] != it["created"] {
			t.Fatal(l.raw)
		}
		if n := len(reportsOf(t, f.admB, "")); n != 0 {
			t.Fatal("the organisation has it")
		}
		// The site is told nothing of who else is in the organisation's space.
		d := f.root.do("GET", rpPath+"/"+it["id"].(string), nil).want(t, 200, "")
		if len(d.body["members"].([]any)) != 0 || len(d.body["owners"].([]any)) != 1 {
			t.Fatal(d.raw)
		}
	})
}

func TestNothingTellsWhoReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		id := oneReport(t, f.admB)
		wantClosed(t, f.admB, id, []string{"warn"})
		a.auth.FlushAudit(context.Background())
		for _, kind := range []string{"report_received", "report_closed"} {
			rows := f.admB.audit(t, kind)
			if len(rows) != 1 {
				t.Fatalf("%s: %d rows", kind, len(rows))
			}
			raw := f.admB.do("GET", "/api/admin/audit?kind="+kind, nil).want(t, 200, "").raw
			if strings.Contains(raw, f.userDual) || strings.Contains(raw, `"dual"`) {
				t.Errorf("%s names the reporter: %s", kind, raw)
			}
		}
		received := f.admB.do("GET", "/api/admin/audit?kind=report_received", nil).want(t, 200, "").raw
		if strings.Contains(received, "198.51.100") {
			t.Errorf("an address: %s", received)
		}
		// The owner is told what was decided and why, not by whom it was reported.
		notice := fbNotes(t, f.memB, "moderation_notice")
		if len(notice) != 1 {
			t.Fatal(notice)
		}
		p := notice[0]["payload"].(map[string]any)
		if notice[0]["ref"] != f.sid || p["note"] != "against the rules" || p["title"] != "Rude words" || p["category"] != "spam" || p["overturned"] != false {
			t.Fatal(notice)
		}
		raw := f.memB.do("GET", "/api/notifications", nil).want(t, 200, "").raw
		if strings.Contains(raw, f.userDual) || strings.Contains(raw, "look at this") {
			t.Fatal(raw)
		}
	})
}

func TestWhatTheSiteDecidedOnlyTheSiteChanges(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		base := "/api/admin/spaces/" + f.sid
		f.root.do("POST", base+"/disable", nil).want(t, 204, "")
		f.admB.do("POST", base+"/enable", nil).want(t, 409, "site_decision")
		// Disabling it again leaves it the site's.
		f.admB.do("POST", base+"/disable", nil).want(t, 204, "")
		f.admB.do("POST", base+"/enable", nil).want(t, 409, "site_decision")
		got := f.admB.do("GET", "/api/admin/spaces?q=Notes", nil).want(t, 200, "")
		if !strings.Contains(got.raw, `"disabledBy":"site"`) {
			t.Fatal(got.raw)
		}
		f.root.do("POST", base+"/enable", nil).want(t, 204, "")
		// The organisation's own it undoes itself, and the site may take it over.
		f.admB.do("POST", base+"/disable", nil).want(t, 204, "")
		f.admB.do("POST", base+"/enable", nil).want(t, 204, "")

		goPublic(t, f.memB, f.sid, "notes", nil)
		f.root.do("POST", base+"/publishing/takedown", map[string]any{"reason": "site's"}).want(t, 204, "")
		f.admB.do("DELETE", base+"/publishing/takedown", nil).want(t, 409, "site_decision")
		f.admB.do("POST", base+"/publishing/takedown", map[string]any{"reason": "ours"}).want(t, 409, "site_decision")
		own := f.memB.do("GET", "/api/spaces/"+f.sid+"/publishing", nil).want(t, 200, "")
		if !strings.Contains(own.raw, `"by":"site"`) {
			t.Fatal(own.raw)
		}
		f.root.do("DELETE", base+"/publishing/takedown", nil).want(t, 204, "")
	})
}

func TestAnActionNeedsItsOwnPermissionAndSuspendingAPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB, "space": f.sid}, "harassment")).want(t, 201, "")
		id := oneReport(t, f.admB)
		d := f.admB.do("GET", rpPath+"/"+id, nil).want(t, 200, "")
		if got := d.body["actions"]; len(got.([]any)) != 2 {
			t.Fatal(d.raw)
		}
		// What does not fit leaves it open.
		res := closeReports(t, f.admB, map[string]any{"ids": []string{id}, "actions": []string{"warn", "disable_account"}, "note": "n"})
		if res[0]["error"] != "invalid" || res[0]["action"] != "disable_account" {
			t.Fatal(res)
		}
		f.admB.do("POST", rpPath+"/close", map[string]any{"ids": []string{id}, "actions": []string{"warn"}}).want(t, 400, "invalid")
		f.admB.do("POST", rpPath+"/close", map[string]any{"ids": []string{id}, "actions": []string{"banish"}, "note": "n"}).want(t, 400, "invalid")
		f.admB.do("POST", rpPath+"/close", map[string]any{"ids": []string{id, id}, "actions": []string{}}).want(t, 400, "invalid")
		if oneReport(t, f.admB) != id {
			t.Fatal("closed")
		}
		// Two at once close it once.
		var wg sync.WaitGroup
		errs := make(chan any, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := f.admB.do("POST", rpPath+"/close", map[string]any{"ids": []string{id}, "actions": []string{"suspend_member"}, "note": "stop"})
				errs <- r.body["results"].([]any)[0].(map[string]any)["error"]
			}()
		}
		wg.Wait()
		a1, a2 := <-errs, <-errs
		if !(a1 == nil && a2 == "conflict" || a2 == nil && a1 == "conflict") {
			t.Fatal(a1, a2)
		}
		m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, f.userB)
		if err != nil || m.State != store.MemberSuspended {
			t.Fatal(m, err)
		}
		if n := fbNotes(t, f.memB, "moderation_notice"); len(n) != 1 {
			t.Fatal(n)
		}
		// Overturned: told, and left out of what came before.
		r := f.admB.do("PATCH", rpPath+"/"+id, map[string]any{"overturned": true, "note": "a mistake"}).want(t, 200, "")
		if r.body["outcome"].(map[string]any)["overturned"].(map[string]any)["note"] != "a mistake" {
			t.Fatal(r.raw)
		}
		f.admB.do("PATCH", rpPath+"/"+id, map[string]any{"overturned": true}).want(t, 409, "conflict")
		f.admB.do("PATCH", rpPath+"/"+id, map[string]any{}).want(t, 400, "invalid")
		if held := f.admB.do("PATCH", rpPath+"/"+id, map[string]any{"held": true}).want(t, 200, ""); held.body["held"] != true {
			t.Fatal(held.raw)
		}
	})
}

func TestTheSiteClearsAProfileAndDisablesAnAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB, "space": f.sid}, "privacy", "to", "site")).want(t, 201, "")
		id := oneReport(t, f.root)
		res := wantClosed(t, f.root, id, []string{"clear_profile"})
		name, _ := res["username"].(string)
		if !strings.HasPrefix(name, "user-") || len(name) != 10 {
			t.Fatal(res)
		}
		u, err := store.GetUser(context.Background(), a.st.Q(), store.AllTenants(), f.userB)
		if err != nil || u.Username != name || u.Name != name {
			t.Fatal(u, err)
		}
		f.memB.do("GET", "/api/session", nil).want(t, 200, "")
		n := fbNotes(t, f.memB, "moderation_notice")
		if len(n) != 1 || n[0]["payload"].(map[string]any)["username"] != name {
			t.Fatal(n)
		}

		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB}, "spam", "to", "site")).want(t, 201, "")
		id = oneReport(t, f.root)
		a.clock.Advance(2 * time.Hour)
		f.root.do("POST", rpPath+"/close", map[string]any{"ids": []string{id}, "actions": []string{"disable_account"}, "note": "n"}).want(t, 403, "reverify_required")
		root := a.newClient("")
		root.do("POST", "/api/login", map[string]any{"identifier": "root", "password": pw}).want(t, 200, "")
		wantClosed(t, root, id, []string{"disable_account"})
		u, err = store.GetUser(context.Background(), a.st.Q(), store.AllTenants(), f.userB)
		if err != nil || !u.Disabled {
			t.Fatal(u, err)
		}
	})
}

func TestAPublicPageAndItsPublisherGoToTheSiteAndTheCopyStays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		goPublic(t, f.memB, f.sid, "notes", nil)
		publishPage(t, a, f.memB, f.sid, f.page, "rude")
		if got := a.wantPage(t, "/p/notes/rude", 200); !strings.Contains(got, "/report?page=%2Fp%2Fnotes%2Frude") {
			t.Fatalf("no link to report it: %s", got)
		}
		for _, kind := range []string{"public_page", "publisher"} {
			r := f.memA.do("POST", "/api/reports", rpBody(map[string]any{"kind": kind, "url": "/p/notes/rude"}, "spam", "to", "organisation")).want(t, 201, "")
			if r.body["to"] != "site" {
				t.Fatal(r.raw)
			}
		}
		if n := len(reportsOf(t, f.admB, "")); n != 0 {
			t.Fatal("the organisation sees reports of its public pages")
		}
		items := reportsOf(t, f.root, "")
		if len(items) != 2 {
			t.Fatal(items)
		}
		byKind := map[string]map[string]any{}
		for _, it := range items {
			byKind[it["kind"].(string)] = it
			if it["space"].(map[string]any)["name"] != "" {
				t.Errorf("the space's own name is not public: %v", it)
			}
		}
		page, pub := byKind["public_page"], byKind["publisher"]
		if page["url"] != "/p/notes/rude" || pub["url"] != "/p/notes/" || pub["title"] != "Team handbook" {
			t.Fatal(items)
		}
		f.memB.do("DELETE", "/api/spaces/"+f.sid+"/pages/"+f.page, nil).want(t, 204, "")
		c := f.root.do("GET", rpPath+"/"+page["id"].(string)+"/copies/1", nil).want(t, 200, "")
		if !strings.Contains(c.raw, "what was said") || !strings.HasPrefix(c.resp.Header.Get("Content-Security-Policy"), "sandbox; default-src 'none'") ||
			!strings.HasPrefix(c.resp.Header.Get("Content-Type"), "text/html") {
			t.Fatal(c.resp.Header, c.raw)
		}
		facts := f.root.do("GET", rpPath+"/"+pub["id"].(string)+"/copies/1", nil).want(t, 200, "")
		if facts.body["name"] != "Team handbook" || facts.body["url"] != "/p/notes/" {
			t.Fatal(facts.raw)
		}
		wantClosed(t, f.root, pub["id"].(string), []string{"unpublish_space"})
		a.wantPage(t, "/p/notes/", 404)
		f.admB.do("DELETE", "/api/admin/spaces/"+f.sid+"/publishing/takedown", nil).want(t, 409, "site_decision")
	})
}

func TestReportsAreKeptAndGo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		ctx := context.Background()
		odd := mkPage(t, f.memB, f.sid, "Odd", "before \x00 after", nil)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "page", "space": f.sid, "page": odd}, "spam")).want(t, 201, "")
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "space", "space": f.sid}, "spam")).want(t, 201, "")
		items := reportsOf(t, f.admB, "")
		if len(items) != 2 {
			t.Fatal(items)
		}
		first, second := items[0]["id"].(string), items[1]["id"].(string)
		closeReports(t, f.admB, map[string]any{"ids": []string{first, second}, "actions": []string{}})
		f.admB.do("PATCH", rpPath+"/"+second, map[string]any{"held": true}).want(t, 200, "")
		sweep := func() {
			t.Helper()
			if err := a.mgr.SweepReports(ctx); err != nil {
				t.Fatal(err)
			}
		}
		a.clock.Advance(179 * 24 * time.Hour)
		sweep()
		if _, err := store.ReportByID(ctx, a.st.Q(), first); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(2 * 24 * time.Hour)
		sweep()
		if _, err := store.ReportByID(ctx, a.st.Q(), first); err == nil {
			t.Fatal("kept past its days")
		}
		if _, err := store.ReportByID(ctx, a.st.Q(), second); err != nil {
			t.Fatal("a held one went:", err)
		}
	})
}

func TestAReportGoesToTheSiteWhenNobodyIsLeftToHandleIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		ctx := context.Background()
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		id := oneReport(t, f.admB)
		// The only administrator comes to own the space: it is hidden from them at once.
		f.memB.adds(t, f.sid, "adm-b", "owner")
		f.admB.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
		if res := closeReports(t, f.admB, map[string]any{"ids": []string{id}, "actions": []string{}}); res[0]["error"] != "not_found" {
			t.Fatal(res)
		}
		if err := a.mgr.SweepReports(ctx); err != nil {
			t.Fatal(err)
		}
		if oneReport(t, f.root) != id {
			t.Fatal("not the site's")
		}
	})
}

func TestSigningUpAlwaysAgreesAndTheSiteSaysWhatItLacks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		status := func() map[string]any {
			return root.do("GET", "/api/admin/status", nil).want(t, 200, "").body["legal"].(map[string]any)
		}
		if l := status(); l["registrationOpen"] != false || l["publicSpaces"] != false || len(l["notices"].([]any)) != 0 {
			t.Fatal(l)
		}
		root.putSetting("registration.mode", "open").want(t, 200, "")
		if l := status(); l["registrationOpen"] != true || len(l["notices"].([]any)) != 2 {
			t.Fatal(l)
		}
		root.putSetting("legal.privacyUrl", "https://example.test/privacy").want(t, 200, "")
		if l := status(); len(l["notices"].([]any)) != 3 {
			t.Fatal(l)
		}
		for _, bad := range []string{"not an address", "http://example.test/c", strings.Repeat("a", 260) + "@example.test"} {
			root.putSetting("legal.contact", bad).want(t, 400, "")
		}
		root.putSetting("legal.contact", "abuse@example.test").want(t, 200, "")
		anon := a.newClient("")
		if r := anon.do("GET", "/api/auth/providers", nil).want(t, 200, ""); r.body["contact"] != "abuse@example.test" {
			t.Fatal(r.raw)
		}
		if r := root.do("GET", "/api/settings", nil).want(t, 200, ""); r.body["contact"] != "abuse@example.test" {
			t.Fatal(r.raw)
		}

		// The help center's address (legal.helpUrl): an https page or nothing, told beside the contact.
		if r := anon.do("GET", "/api/auth/providers", nil).want(t, 200, ""); r.body["helpUrl"] != "" {
			t.Fatal(r.raw)
		}
		for _, bad := range []string{"http://help.example.test", "help@example.test", "not an address"} {
			root.putSetting("legal.helpUrl", bad).want(t, 400, "")
		}
		root.putSetting("legal.helpUrl", "https://help.example.test/").want(t, 200, "")
		for _, r := range []result{anon.do("GET", "/api/auth/providers", nil), root.do("GET", "/api/settings", nil)} {
			if r.want(t, 200, ""); r.body["helpUrl"] != "https://help.example.test/" {
				t.Fatal(r.raw)
			}
		}
	})
}

// The handlers are mailed of a report and the person it is about of what was decided; neither message names the
// reporter or quotes them.
func TestAReportAndItsDecisionAreMailed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		for _, u := range []string{"adm-b", "mem-b"} {
			if err := store.SetEmail(context.Background(), a.st.Q(), mustUserID(t, a, u), u+"@example.test", true, ""); err != nil {
				t.Fatal(err)
			}
		}
		sent := func(n int, to string) string {
			t.Helper()
			srv.Wait(n)
			m := lastTo(t, srv, to)
			if strings.Contains(m.Text+m.HTML, "dual") || strings.Contains(m.Text+m.HTML, "look at this") {
				t.Errorf("the message to %s tells who reported or what they said: %s", to, m.Text)
			}
			return m.Text
		}
		n := len(srv.Messages())
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		if got := sent(n+1, "adm-b@example.test"); !strings.Contains(got, "/admin/reports") {
			t.Error(got)
		}
		wantClosed(t, f.admB, oneReport(t, f.admB), []string{"warn"})
		sent(n+2, "mem-b@example.test")
	})
}

// asAdmin makes a member of B one of its administrators.
func (f rpFx) asAdmin(t *testing.T, id string) {
	t.Helper()
	f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+id, map[string]any{"role": "admin"}).want(t, 200, "")
}

// A page and the public page it is served as, and a space and its publisher, are reported apart, whichever comes
// first: each report keeps its address, its own copy and the actions of its kind.
func TestAPublicPageAndThePageItComesFromAreTwoReports(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		goPublic(t, f.memB, f.sid, "notes", nil)
		publishPage(t, a, f.memB, f.sid, f.page, "rude")
		second := mkPage(t, f.memB, f.sid, "Second", "more of it", nil)
		publishPage(t, a, f.memB, f.sid, second, "second")
		send := func(c *client, target map[string]any) {
			t.Helper()
			c.do("POST", "/api/reports", rpBody(target, "spam", "to", "site")).want(t, 201, "")
		}
		// The page first, then the public one; the other page the other way round.
		send(f.dualB, f.pageTarget())
		send(f.memA, map[string]any{"kind": "public_page", "url": "/p/notes/rude"})
		send(f.memA, map[string]any{"kind": "public_page", "url": "/p/notes/second"})
		send(f.dualB, map[string]any{"kind": "page", "space": f.sid, "page": second})
		send(f.dualB, map[string]any{"kind": "space", "space": f.sid})
		send(f.memA, map[string]any{"kind": "publisher", "url": "/p/notes/"})
		items := reportsOf(t, f.root, "")
		if len(items) != 6 {
			t.Fatalf("%d reports: %v", len(items), items)
		}
		format := map[string]string{"page": "markdown", "public_page": "html", "space": "facts", "publisher": "facts"}
		var rude string
		for _, it := range items {
			kind := it["kind"].(string)
			if public := kind == "public_page" || kind == "publisher"; public != (it["url"] != "") || it["count"] != float64(1) {
				t.Errorf("%v", it)
			}
			if it["url"] == "/p/notes/rude" {
				rude = it["id"].(string)
			}
			d := f.root.do("GET", rpPath+"/"+it["id"].(string), nil).want(t, 200, "")
			if copies := d.body["copies"].([]any); len(copies) != 1 || copies[0].(map[string]any)["format"] != format[kind] {
				t.Errorf("%s: %v", kind, copies)
			}
		}
		wantClosed(t, f.root, rude, []string{"unpublish_space"})
		a.wantPage(t, "/p/notes/rude", 404)
	})
}

// A report about a person stays about them: nobody else can be named when it is closed, also in a batch.
func TestAReportOfAPersonIsClosedAboutThatPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.asAdmin(t, f.userB)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB, "space": f.sid}, "harassment")).want(t, 201, "")
		id := oneReport(t, f.admB)
		for _, actions := range [][]string{{"suspend_member"}, {"warn"}} {
			res := closeReports(t, f.admB, map[string]any{"ids": []string{id}, "actions": actions, "person": f.userDual, "note": "n"})
			if res[0]["error"] != "invalid" {
				t.Fatalf("%v: %v", actions, res)
			}
		}
		m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, f.userDual)
		if err != nil || m.State != store.MemberActive {
			t.Fatal("the reporter:", m, err)
		}
		f.memB.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
		wantClosed(t, f.admB, id, []string{"warn"}, "person", f.userB)
		f.memB.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
	})
}

// Who owned the space when it was reported, or when it was deleted, does not come to see the report by deleting it or
// by stepping down.
func TestDeletingASpaceDoesNotShowItsOwnersTheReport(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.asAdmin(t, f.userB)
		// A second administrator owns another space through a group, which comes after the report.
		viaGroup := f.dualB
		f.asAdmin(t, f.userDual)
		g := f.admB.mkGroup(t, "Owners", "local")
		f.groupAdd(t, f.admB, g, f.userDual)
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		id := oneReport(t, f.admB)
		f.memB.do("POST", "/api/spaces/"+f.sid+"/groups", map[string]any{"groupId": g, "role": "owner"}).want(t, 201, "")
		hidden := func(when string) {
			t.Helper()
			for name, c := range map[string]*client{"the owner": f.memB, "an owner through a group": viaGroup} {
				if n := len(reportsOf(t, c, "")); n != 0 {
					t.Errorf("%s: %s sees %d", when, name, n)
				}
				c.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
				if res := closeReports(t, c, map[string]any{"ids": []string{id}, "actions": []string{}}); res[0]["error"] != "not_found" {
					t.Errorf("%s: %s closes it: %v", when, name, res)
				}
			}
		}
		hidden("before")
		f.memB.do("DELETE", "/api/admin/spaces/"+f.sid, nil).want(t, 200, "")
		hidden("after the space went")
		if oneReport(t, f.admB) != id {
			t.Fatal("the other administrator has it no more")
		}
		// With the last one who could handle it gone, it is the site's.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+mustUserID(t, a, "adm-b"), map[string]any{"role": "member"}).want(t, 200, "")
		if err := a.mgr.SweepReports(context.Background()); err != nil {
			t.Fatal(err)
		}
		hidden("after the sweep")
		if oneReport(t, f.root) != id {
			t.Fatal("not the site's")
		}
	})
}

func TestAnOwnerWhoStepsDownDoesNotSeeTheReport(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.asAdmin(t, f.userB)
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "spam")).want(t, 201, "")
		id := oneReport(t, f.admB)
		f.memB.do("PATCH", "/api/spaces/"+f.sid+"/members/"+f.userDual, map[string]any{"role": "owner"}).want(t, 200, "")
		f.memB.do("DELETE", "/api/spaces/"+f.sid+"/members/"+f.userB, nil).want(t, 204, "")
		f.memB.do("GET", rpPath+"/"+id, nil).want(t, 404, "not_found")
	})
}

// The audit log says that a report was closed without action, and not about whom or what: the person concerned may
// be an administrator who reads it.
func TestTheAuditLogDoesNotTellOfACaseClosedWithoutAction(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.asAdmin(t, f.userB)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB, "space": f.sid}, "harassment")).want(t, 201, "")
		f.dualB.do("POST", "/api/reports", rpBody(f.pageTarget(), "harassment")).want(t, 201, "")
		for _, it := range reportsOf(t, f.admB, "") {
			if res := closeReports(t, f.admB, map[string]any{"ids": []any{it["id"]}, "actions": []string{}, "note": "watch this one"}); res[0]["error"] != nil {
				t.Fatal(res)
			}
		}
		a.auth.FlushAudit(context.Background())
		if rows := f.memB.audit(t, "report_closed"); len(rows) != 2 {
			t.Fatal(rows)
		}
		raw := f.memB.do("GET", "/api/admin/audit?kind=report_closed", nil).want(t, 200, "").raw
		for _, s := range []string{f.userB, "mem-b", "Member B", "watch this one", f.sid} {
			if strings.Contains(raw, s) {
				t.Errorf("%q is in %s", s, raw)
			}
		}
		// With an action, the person was told: the row says who and why.
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB, "space": f.sid}, "spam")).want(t, 201, "")
		wantClosed(t, f.admB, oneReport(t, f.admB), []string{"warn"})
		a.auth.FlushAudit(context.Background())
		raw = f.admB.do("GET", "/api/admin/audit?kind=report_closed", nil).want(t, 200, "").raw
		if !strings.Contains(raw, f.userB) || !strings.Contains(raw, "against the rules") {
			t.Error(raw)
		}
	})
}

// A report of a person met in no space has no space, as one of a space has no person.
func TestAReportWithoutASpaceSaysSo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB}, "harassment", "to", "site")).want(t, 201, "")
		items := reportsOf(t, f.root, "")
		if len(items) != 1 {
			t.Fatal(items)
		}
		if v, ok := items[0]["space"]; !ok || v != nil {
			t.Errorf("space is %v, want null", v)
		}
	})
}
