package api_test

import (
	"testing"
)

// A page opened by its link says whether its reader may take a copy of it, by the rule of the space it is in:
// for a visitor without an account, somebody who opened the link, one who edits by it and one added by name.
func TestALinkedPageSaysWhetherItMayBeCopied(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		guest := a.newClient("203.0.113.30")
		if r := guest.openLink(link, key).want(t, 200, ""); r.body["guest"] != true {
			t.Fatalf("%s", r.raw)
		}
		vera := a.addUser("vera", pw, "member")
		vera.openLink(link, key).want(t, 200, "")

		// A second page, open for editing by its link.
		first := f.id
		f.id = f.sibling
		nina := f.editors(t)
		second := f.id
		f.id = first

		readers := []struct {
			who    string
			c      *client
			page   string
			access string
		}{
			{"a visitor", guest, first, "read"},
			{"a reader by the link", vera, first, "read"},
			{"one of the organisation", f.mate, first, "read"},
			{"an editor by the link", f.otto, second, "edit"},
			{"an editor by name", nina, second, "edit"},
		}
		check := func(what string, want bool) {
			t.Helper()
			for _, r := range readers {
				p := r.c.do("GET", sharedPath(f.sid, r.page, ""), nil).want(t, 200, "")
				if p.body["canExport"] != want || p.body["access"] != r.access {
					t.Errorf("%s, %s: canExport %v, access %v", what, r.who, p.body["canExport"], p.body["access"])
				}
				if st := r.c.do("GET", sharedPath(f.sid, r.page, "/state"), nil).want(t, 200, ""); st.body["canExport"] != want {
					t.Errorf("%s, %s: the state says %v", what, r.who, st.body["canExport"])
				}
			}
			// What a save answers is the page too.
			now := f.otto.do("GET", sharedPath(f.sid, second, ""), nil).want(t, 200, "")
			if s := f.otto.do("PUT", sharedPath(f.sid, second, ""), edited(now, now.body["body"].(string)+"more\n")).want(t, 200, ""); s.body["canExport"] != want {
				t.Errorf("%s: a save says %v", what, s.body["canExport"])
			}
			// So is what a conflict answers, and a draft that is committed.
			mine := edited(now, "another text\n") // of the version before that save
			if s := f.otto.do("PUT", sharedPath(f.sid, second, ""), mine).want(t, 409, ""); s.body["current"].(map[string]any)["canExport"] != want {
				t.Errorf("%s: a conflict says %s", what, s.raw)
			}
			now = nina.do("GET", sharedPath(f.sid, second, ""), nil).want(t, 200, "")
			d := nina.do("PUT", sharedPath(f.sid, second, "/draft"), edited(now, now.body["body"].(string)+"by name\n")).want(t, 200, "")
			if s := nina.do("POST", sharedPath(f.sid, second, "/commit"), map[string]any{"version": d.body["version"]}).want(t, 200, ""); s.body["canExport"] != want {
				t.Errorf("%s: a commit says %v", what, s.body["canExport"])
			}
		}
		site := "/api/admin/settings/exports.members"
		tenant := "/api/admin/tenants/" + f.shareOrg.id + "/settings/exports.members"

		check("the default", true)
		for _, value := range []string{"off", "managers"} { // nobody here manages the space
			f.adm.do("PUT", tenant, map[string]any{"value": value}).want(t, 200, "")
			check("the organisation: "+value, false)
			f.adm.do("PUT", tenant, map[string]any{"value": "readers"}).want(t, 200, "")
			check("the organisation allows it", true)

			f.root.do("PUT", site, map[string]any{"value": value, "lower": map[string]any{"mode": "tighten"}}).want(t, 200, "")
			check("the site: "+value, false)
			f.root.do("PUT", site, map[string]any{"value": "readers", "lower": map[string]any{"mode": "tighten"}}).want(t, 200, "")
			check("the site allows it", true)
		}
	})
}

// Whoever has a page and not its space reaches no route that hands the page out as a file or as its source,
// whatever the space allows.
func TestALinkGivesNoWayToAFileOfThePage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		guest := a.newClient("203.0.113.30")
		guest.openLink(link, key).want(t, 200, "")
		f.otto.openLink(link, key).want(t, 200, "")
		for _, value := range []string{"readers", "off"} {
			f.tenantSetting(t, "exports.members", map[string]any{"value": value})
			for _, path := range []string{"/export?page=" + f.id + "&format=md", "/export?page=" + f.id + "&format=html", "/export/plan?page=" + f.id + "&format=md",
				"/export?folder=&format=md", "/pages/" + f.id, "/pages/" + f.id + "/history"} {
				guest.do("GET", f.path(path), nil).want(t, 401, "")
				f.otto.do("GET", f.path(path), nil).want(t, 404, "")
			}
			guest.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 401, "")
			f.otto.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 404, "")
			// Of files, those the page shows; not the page's own.
			for _, c := range []*client{guest, f.otto} {
				c.do("GET", f.shared("/files/Personnel/Layoffs/Plan.md"), nil).want(t, 404, "not_found")
				c.do("GET", f.shared("/files/Plan.md"), nil).want(t, 404, "not_found")
				c.do("GET", f.shared("/export?format=md"), nil).want(t, 404, "")
			}
		}
	})
}

// An export made while somebody could read the space is not theirs to download once they have a page of it alone.
func TestAnExportMadeBeforeIsNotForAReaderOfTheLink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.open(t, "read")
		id := f.mate.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if row := waitMyExport(t, f.mate, id); row["state"] != "ready" {
			t.Fatalf("%v", row)
		}
		f.mate.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
		f.openTo(t, f.id, "anyone")
		f.open(t, "none")
		f.mate.do("GET", f.path(""), nil).want(t, 404, "")
		f.mate.do("GET", f.shared(""), nil).want(t, 200, "")
		f.mate.do("GET", "/api/exports/"+id+"/download", nil).want(t, 403, "")
	})
}
