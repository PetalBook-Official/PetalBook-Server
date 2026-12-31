package api_test

import (
	"strings"
	"testing"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// filterReports are the open reports the site's administrator sees, and their details.
func (f *fltFx) filterReports() []map[string]any {
	f.t.Helper()
	f.a.h.WaitPublic()
	return filterReportsOf(f.t, f.root)
}

func filterReportsOf(t *testing.T, c *client) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range reportsOf(t, c, "?state=open") {
		out = append(out, c.do("GET", rpPath+"/"+r["id"].(string), nil).want(t, 200, "").body)
	}
	return out
}

func entriesOfReport(r map[string]any) (texts []string) {
	for _, e := range r["entries"].([]any) {
		m := e.(map[string]any)
		if m["filter"] == true && m["user"] == nil && m["category"] == "other" {
			texts = append(texts, m["text"].(string))
		}
	}
	return texts
}

func TestAFlaggedWordOpensAReportAndThePageIsPublic(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "with ZZflag\n\n<!-- hidden -->", map[string]any{"secret": "x"})
		publishPage(t, a, f.owner, f.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		rs := f.filterReports()
		if len(rs) != 1 || strings.Join(entriesOfReport(rs[0]), "/") != "ZZflag" {
			t.Fatalf("%v", rs)
		}
		r := rs[0]
		if tg := r; tg["kind"] != "public_page" || tg["title"] != "Welcome" || tg["url"] != "/p/handbook/welcome" {
			t.Fatalf("%v", r)
		}
		cp := f.root.do("GET", rpPath+"/"+r["id"].(string)+"/copies/1", nil).want(t, 200, "")
		if txt, _ := cp.body["text"].(string); !strings.Contains(txt, "with ZZflag") || !strings.Contains(txt, "Welcome") || strings.Contains(txt, "hidden") || strings.Contains(txt, "secret") {
			t.Fatal(cp.raw)
		}
		if len(fbNotes(t, f.root, "report_received")) != 1 {
			t.Fatal("the administrators were not told")
		}
		// The same words in a later version change nothing; another one joins.
		f.save(id, "Welcome", "with zzFLAG and more")
		if rs := f.filterReports(); len(rs) != 1 || len(entriesOfReport(rs[0])) != 1 {
			t.Fatalf("%v", rs)
		}
		f.save(id, "Welcome", "with zzflag and 待查示例")
		if rs := f.filterReports(); len(rs) != 1 || strings.Join(entriesOfReport(rs[0]), "/") != "ZZflag/zzflag\n待查示例" {
			t.Fatalf("%v", rs)
		}
		// Closed without action, the words are settled for later versions, also when the page was private in between.
		closeReports(t, f.root, map[string]any{"ids": []any{r["id"]}, "actions": []string{}})
		f.save(id, "Welcome", "待查示例 and zzflag again")
		f.owner.do("PUT", f.url("/pages/"+id+"/publish"), map[string]any{"publish": false}).want(t, 200, "")
		publishPage(t, a, f.owner, f.sid, id, "")
		if rs := f.filterReports(); len(rs) != 0 {
			t.Fatalf("%v", rs)
		}
		// Closed with an action, only a later version is reported again.
		addWords(t, f.root, "", "flag", "zzthird")
		f.save(id, "Welcome", "zzthird")
		rs = f.filterReports()
		if len(rs) != 1 {
			t.Fatalf("%v", rs)
		}
		wantClosed(t, f.root, rs[0]["id"].(string), []string{"warn"})
		other := mkPage(t, f.owner, f.sid, "Other", "fine", nil)
		publishPage(t, a, f.owner, f.sid, other, "") // renders the space
		if rs := f.filterReports(); len(rs) != 0 {
			t.Fatalf("a version that was dealt with is reported again: %v", rs)
		}
		f.save(id, "Welcome", "zzthird, still")
		if rs := f.filterReports(); len(rs) != 1 || strings.Join(entriesOfReport(rs[0]), "/") != "zzthird" {
			t.Fatalf("%v", rs)
		}
	})
}

func TestInFlagModeARefusedWordIsReportedOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		f.root.putSetting("moderation.filter", "flag").want(t, 200, "")
		id := mkPage(t, f.owner, f.sid, "Welcome", "zzrefuse", nil)
		publishPage(t, a, f.owner, f.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		if rs := f.filterReports(); len(rs) != 1 || entriesOfReport(rs[0])[0] != "zzrefuse" {
			t.Fatalf("%v", rs)
		}
		// The public title and address are the publisher's.
		goPublic(t, f.owner, f.sid, "handbook", map[string]any{"title": "Our 待查示例"})
		rs := f.filterReports()
		if len(rs) != 2 {
			t.Fatalf("%v", rs)
		}
		for _, r := range rs {
			if tg := r; tg["kind"] == "publisher" && (tg["title"] != "Our 待查示例" || strings.Join(entriesOfReport(r), "/") != "待查示例") {
				t.Fatalf("%v", r)
			}
		}
		// A person's report joins the filter's, and counts for them alone.
		f.viewer.do("POST", "/api/reports", rpBody(map[string]any{"kind": "public_page", "url": "/p/handbook/welcome"}, "spam")).want(t, 201, "")
		if rs := f.filterReports(); len(rs) != 2 {
			t.Fatalf("%v", rs)
		}
	})
}

func TestWhoHandlesWhatAnOrganisationsWordsFlag(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		addWords(t, f.admB, f.tenB, "flag", "zzours")
		addWords(t, f.root, "", "flag", "zzflag")
		// A member's space, so that the organisation's administrator does not own it.
		sid := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		goPublic(t, f.memB, sid, "notes", nil)
		publishPage(t, a, f.memB, sid, mkPage(t, f.memB, sid, "One", "zzours", nil), "")
		publishPage(t, a, f.memB, sid, mkPage(t, f.memB, sid, "Two", "zzours and zzflag", nil), "")
		org, site := filterReportsOf(t, f.admB), filterReportsOf(t, f.root)
		if len(org) != 1 || org[0]["title"] != "One" || len(site) != 1 || site[0]["title"] != "Two" {
			t.Fatalf("%v\n%v", org, site)
		}
		// Its administrator's own space: nobody there could handle it.
		own := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		goPublic(t, f.admB, own, "mine", nil)
		publishPage(t, a, f.admB, own, mkPage(t, f.admB, own, "Three", "zzours", nil), "")
		if site := filterReportsOf(t, f.root); len(site) != 2 {
			t.Fatalf("%v", site)
		}
	})
}

// A report about the public title or address that could not be written is written after a later rendering.
func TestAFlaggedTitleOrAddressIsNotForgotten(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "fine", nil)
		publishPage(t, a, f.owner, f.sid, id, "")
		// While fn runs no report can be written, as when the server stops or the database is busy.
		without := func(fn func()) {
			t.Helper()
			a.h.WaitPublic()
			for i, stmt := range []string{`ALTER TABLE reports RENAME TO reports_away`, `ALTER TABLE reports_away RENAME TO reports`} {
				if _, err := a.st.Q().Exec(ctxBG, stmt); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					fn()
					a.h.WaitPublic()
				}
			}
			if rs := f.filterReports(); len(rs) != 0 {
				t.Fatalf("reported while no report could be: %v", rs)
			}
		}
		n := 0
		reported := func(want string) {
			t.Helper()
			n++
			f.save(id, "Welcome", strings.Repeat("fine ", n+1))
			rs := f.filterReports()
			if len(rs) != 1 || rs[0]["kind"] != "publisher" || strings.Join(entriesOfReport(rs[0]), "/") != want {
				t.Fatalf("%s: %v", want, rs)
			}
			if row, err := store.GetPublish(ctxBG, a.st.Q(), f.sid); err != nil || row.FlagDue != "" {
				t.Fatalf("%+v %v", row, err)
			}
			wantClosed(t, f.root, rs[0]["id"].(string), []string{"warn"})
		}
		pull := func(title string) {
			t.Helper()
			sp, release, err := a.mgr.Acquire(ctxBG, f.sid)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			cfg := *sp.Publish()
			cfg.Title = title
			if _, err := sp.SetPublish(space.Author{}, &cfg); err != nil {
				t.Fatal(err)
			}
			if err := sp.Flush(); err != nil {
				t.Fatal(err)
			}
		}
		without(func() { pull("Pulled zzflag") })
		if got := a.wantPage(t, "/p/handbook/", 200); !strings.Contains(got, "Pulled zzflag") {
			t.Fatal(got)
		}
		reported("zzflag")
		without(func() { goPublic(t, f.owner, f.sid, "handbook", map[string]any{"title": "Our 待查示例"}) })
		reported("待查示例")
		without(func() { goPublic(t, f.owner, f.sid, "my-zzflag", map[string]any{"title": "Fine"}) })
		reported("zzflag")
		// Reported once, whatever is rendered later.
		f.save(id, "Welcome", "the last")
		if rs := f.filterReports(); len(rs) != 0 {
			t.Fatalf("%v", rs)
		}
	})
}

func TestAnOrganisationSettlesAWordForItselfOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		addWords(t, f.admB, f.tenB, "flag", "zzcasino")
		sid := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		goPublic(t, f.memB, sid, "notes", nil)
		page := func(title string) string {
			id := mkPage(t, f.memB, sid, title, "zzcasino", nil)
			publishPage(t, a, f.memB, sid, id, "")
			return id
		}
		save := func(id, title, body string) {
			rev := f.memB.do("GET", "/api/spaces/"+sid+"/pages/"+id, nil).want(t, 200, "").body["rev"]
			f.memB.do("PUT", "/api/spaces/"+sid+"/pages/"+id, map[string]any{"meta": map[string]any{"title": title}, "body": body, "baseRev": rev}).want(t, 200, "")
			a.h.WaitPublic()
		}
		cleared, waiting := page("Cleared"), page("Waiting")
		org := filterReportsOf(t, f.admB)
		if len(org) != 2 || len(filterReportsOf(t, f.root)) != 0 {
			t.Fatalf("%v", org)
		}
		for _, r := range org {
			if r["title"] == "Cleared" {
				closeReports(t, f.admB, map[string]any{"ids": []any{r["id"]}, "actions": []string{}})
			}
		}
		// The site lists the word too: a new version of either is the site's to look at, once.
		addWords(t, f.root, "", "flag", "zzcasino")
		save(cleared, "Cleared", "zzcasino, more")
		save(waiting, "Waiting", "zzcasino, more")
		site := filterReportsOf(t, f.root)
		if len(site) != 2 || strings.Join(entriesOfReport(site[0]), "/") != "zzcasino" || len(filterReportsOf(t, f.admB)) != 1 {
			t.Fatalf("%v", site)
		}
		f.memB.do("PUT", "/api/spaces/"+sid+"/pages/"+cleared+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		publishPage(t, a, f.memB, sid, cleared, "")
		save(waiting, "Waiting", "zzcasino, and more")
		for _, r := range filterReportsOf(t, f.root) {
			if len(entriesOfReport(r)) != 1 {
				t.Fatalf("%v", r)
			}
			closeReports(t, f.root, map[string]any{"ids": []any{r["id"]}, "actions": []string{}})
		}
		save(cleared, "Cleared", "zzcasino, the last")
		if site := filterReportsOf(t, f.root); len(site) != 0 {
			t.Fatalf("what the site cleared is reported again: %v", site)
		}
	})
}

func TestTheFiltersReportsLeaveNobodysDay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "zzflag", nil)
		publishPage(t, a, f.owner, f.sid, id, "")
		rs := f.filterReports()
		texts, err := store.FilterEntries(ctxBG, a.st.Q(), store.ReportToSite, store.DefaultTenantID, store.ReportKey(store.ReportPublicPage, f.sid, id))
		if err != nil || len(texts) != 1 || len(rs) != 1 {
			t.Fatal(texts, err)
		}
		// A purged reporter's entry has no user either: it is not the filter's.
		if _, err := a.st.Q().Exec(ctxBG, `UPDATE report_entries SET filter = 0`); err != nil {
			t.Fatal(err)
		}
		if texts, _ := store.FilterEntries(ctxBG, a.st.Q(), store.ReportToSite, store.DefaultTenantID, store.ReportKey(store.ReportPublicPage, f.sid, id)); len(texts) != 0 {
			t.Fatal(texts)
		}
	})
}
