package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func repoNamed(a *acc, org, name string) bool { return a.fake.RepoByName(org+"/"+name) != nil }

// The names of the repositories made in the site's organisation: the tenant's
// slug (a person's username in the default tenant) and the space's name,
// folded, at most 100 characters, with a suffix and then the id when taken.
func TestTheSiteRepositoriesAreNamedFromTheOwnerAndTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		slug := siteSlug(t, f)
		next := func() { a.clock.Advance(7 * time.Minute) } // each repository takes one of an hour's 20
		idOf := func(r result) string { return r.body["id"].(string) }

		// The space's description, topic and identity are the contract's.
		r := mkAtSite(f.memB, "Acme Notes!").want(t, 201, "")
		id := idOf(r)
		full := "storage-gh/" + slug + "-acme-notes"
		repo := a.fake.RepoByName(full)
		if repo == nil || !repo.Private {
			t.Fatalf("the repository: %+v", repo)
		}
		if want := fmt.Sprintf(`PetalBook space "Acme Notes!" (%s, tenant %s)`, id, f.tenB); repo.Desc != want {
			t.Fatalf("the description %q, want %q", repo.Desc, want)
		}
		if tp := a.fake.Topics(full); tp != nil {
			t.Fatalf("topics %v", tp)
		}
		yml := showOnRemote(t, a, full, ".petalbook/space.yml")
		if !strings.Contains(yml, "id: "+id) || !strings.Contains(yml, "tenant: "+f.tenB) {
			t.Fatalf("space.yml %q", yml)
		}
		// Its remote says it is in the site's organisation, not at the tenant's target.
		if cr := f.memB.do("GET", "/api/spaces/"+id+"/remote", nil).want(t, 200, "").body["credential"].(map[string]any); cr["via"] != "site" || cr["target"] == nil {
			t.Fatalf("the remote's credential: %v", cr)
		}
		ar := a.fake.RepoByName(full + "-assets")
		if ar == nil || !ar.Private || a.fake.Topics(full+"-assets") != nil {
			t.Fatalf("no attachment repository: %+v", ar)
		}
		// The remote says where it is, and the row says "site".
		var mode, loc, target string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT storage_mode, location, storage_target FROM spaces WHERE id = ?`, id).Scan(&mode, &loc, &target); err != nil || mode != "site" || loc != "site" || target == "" {
			t.Fatalf("%q %q %q %v", mode, loc, target, err)
		}
		// Taken: the last 6 characters of the id are added.
		next()
		id2 := idOf(mkAtSite(f.memB, "Acme Notes!").want(t, 201, ""))
		if !repoNamed(a, "storage-gh", slug+"-acme-notes-"+strings.ToLower(id2[len(id2)-6:])) {
			t.Fatalf("no repository with the suffix for %s", id2)
		}
		// Taken with the suffix too: the id alone.
		next()
		a.fake.Set(func() {
			a.fake.FailCreate = func(owner, name string) int {
				if strings.HasPrefix(name, slug+"-delta") {
					return 422
				}
				return 0
			}
		})
		id3 := idOf(mkAtSite(f.memB, "Delta").want(t, 201, ""))
		a.fake.Set(func() { a.fake.FailCreate = nil })
		if !repoNamed(a, "storage-gh", strings.ToLower(id3)) {
			t.Fatalf("no repository named by the id %s", id3)
		}
		// Accents are folded; a name that is not ASCII is the space's id, even when
		// part of it is.
		next()
		mkAtSite(f.memB, "Café Ünïcode").want(t, 201, "")
		if !repoNamed(a, "storage-gh", slug+"-cafe-unicode") {
			t.Fatal("no folded name")
		}
		next()
		id4 := idOf(mkAtSite(f.memB, "文案").want(t, 201, ""))
		if !repoNamed(a, "storage-gh", slug+"-"+strings.ToLower(id4)) {
			t.Fatalf("no repository named by the id %s", id4)
		}
		next()
		id5 := idOf(mkAtSite(f.memB, "我的 notes").want(t, 201, ""))
		if !repoNamed(a, "storage-gh", slug+"-"+strings.ToLower(id5)) {
			t.Fatalf("no repository named by the id %s", id5)
		}
		// A long name is cut at a dash, within the limit that leaves room for the
		// suffix and "-assets"; no path leaves the organisation.
		next()
		long := strings.TrimSpace(strings.Repeat("abcdefghi ", 8))
		idLong := idOf(mkAtSite(f.memB, long).want(t, 201, ""))
		var made string
		for _, name := range []string{slug + "-" + strings.ReplaceAll(long, " ", "-")} {
			for n := len(name); n > 0; n-- {
				if repoNamed(a, "storage-gh", name[:n]) {
					made = name[:n]
					break
				}
			}
		}
		if made == "" || len(made) > 86 || strings.HasSuffix(made, "-") || !strings.HasSuffix(made, "abcdefghi") || !repoNamed(a, "storage-gh", made+"-assets") || len(made+"-assets") > 100 {
			t.Fatalf("the long name made %q (%d) for %s", made, len(made), idLong)
		}
		next()
		mkAtSite(f.memB, "../other-org/x").want(t, 201, "")
		if !repoNamed(a, "storage-gh", slug+"-other-org-x") {
			t.Fatal("no repository for a path as a name")
		}
		// A space of the default tenant is named after its person.
		next()
		pers := a.addUser("pers", pw, "member")
		mkAtSite(pers, "Home notes").want(t, 201, "")
		if !repoNamed(a, "storage-gh", "pers-home-notes") {
			t.Fatal("no repository named after the person")
		}
	})
}

// bothFx is tenant B with the site's storage organisation on storage-gh and its
// own target on acme-gh.
func bothFx(t *testing.T, a *acc) (f *tenFx, site, own string) {
	t.Helper()
	f, site, _ = siteFx(t, a)
	inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
	own = targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))["id"].(string)
	return f, site, own
}

// ageBehind makes the repositories left behind d old (the tests' sessions would
// not survive the days if the clock were moved).
func ageBehind(t *testing.T, a *acc, d time.Duration) {
	t.Helper()
	at := a.clock.Now().Add(-d).UnixMilli()
	if _, err := a.st.Q().Exec(t.Context(), `UPDATE storage_target_repos SET behind_at = ? WHERE state = 'behind'`, at); err != nil {
		t.Fatal(err)
	}
}

func behindRepos(t *testing.T, a *acc, sid string) []string {
	t.Helper()
	rows, err := a.st.Q().Query(t.Context(), `SELECT full_name FROM storage_target_repos WHERE space_id = ? AND state = 'behind' ORDER BY full_name`, sid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestASpaceMovesIntoTheSiteOrganisationAndItsQuotaIsCheckedFirst(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, site, _ := bothFx(t, a)
		slug := siteSlug(t, f)
		sid := mkServerSpace(t, f.memB, "Notes")
		base := "/api/spaces/" + sid
		p1 := addPage(t, f.memB, sid, "One", "first\n")
		up := f.memB.upload(base, p1, "a.png", pngBytes).want(t, 201, "")
		_ = up
		j := moved(t, f.memB, f.admB, sid, "site")
		if j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		full := "storage-gh/" + slug + "-notes"
		if a.fake.RepoByName(full) == nil {
			t.Fatal("the repository was not made in the site's organization")
		}
		repo := a.fake.RepoByName(full)
		if want := fmt.Sprintf(`PetalBook space "Notes" (%s, tenant %s)`, sid, f.tenB); repo.Desc != want || a.fake.Topics(full) != nil || !repo.Private {
			t.Fatalf("%q %v", repo.Desc, a.fake.Topics(full))
		}
		if got, want := rg(t, a.fake.BareDir(full), "rev-parse", "main"), rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != want {
			t.Fatalf("the repository is at %s, the space at %s", got, want)
		}
		var mode, loc, target string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT storage_mode, location, storage_target FROM spaces WHERE id = ?`, sid).Scan(&mode, &loc, &target); err != nil || mode != "site" || loc != "site" || target != site {
			t.Fatalf("%q %q %q %v", mode, loc, target, err)
		}
		// The repository says whose it is: the identity was committed before the push.
		yml := showOnRemote(t, a, full, ".petalbook/space.yml")
		if !strings.Contains(yml, "id: "+sid) || !strings.Contains(yml, "tenant: "+f.tenB) {
			t.Fatalf("space.yml %q", yml)
		}
		// Already there: a conflict.
		startMove(f.memB, sid, "site").want(t, 409, "conflict")

		// The quota is checked first: a space of the organisation's own target that
		// would count is refused (409), and the setting's refusal comes after.
		own := mkAtTarget(f.memB, "Heavy").want(t, 201, "").body["id"].(string)
		for _, n := range []string{"One", "Two"} {
			addPage(t, f.memB, own, n, strings.Repeat("x", 300_000))
		}
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		r := startMove(f.memB, own, "site").want(t, 409, "quota_exceeded")
		if r.body["quota"] != "bytes" {
			t.Fatalf("%s", r.raw)
		}
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"siteRule": map[string]any{"lower": map[string]any{"mode": "restrict", "options": []string{"server", "own", "tenant"}}}}).want(t, 200, "")
		startMove(f.memB, own, "site").want(t, 409, "quota_exceeded") // first
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteRule": map[string]any{"value": nil}}).want(t, 200, "")
		startMove(f.memB, own, "site").want(t, 409, "setting_restricted")
		// A space that is counted already (on the server) adds nothing to a quota
		// that is full: it is the setting that refuses.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"siteRule": nil}).want(t, 200, "")
		// No organisation: 409 no_site_storage.
		f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/storage/moves?mode=site", nil).want(t, 200, "")
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE storage_targets SET state = 'broken', state_error = 'suspended' WHERE id = ?`, site); err != nil {
			t.Fatal(err)
		}
		startMove(f.memB, own, "site").want(t, 409, "no_site_storage")
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE storage_targets SET state = 'ok', state_error = '' WHERE id = ?`, site); err != nil {
			t.Fatal(err)
		}
		// Moved from the organisation's own target: the old repositories stay.
		if j := moved(t, f.memB, f.admB, own, "site"); j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		if !repoNamed(a, "acme-gh", "heavy") || !repoNamed(a, "storage-gh", slug+"-heavy") {
			t.Fatal("the old repository is gone or the new one was not made")
		}
		if got := behindRepos(t, a, own); len(got) != 0 {
			t.Fatalf("a tenant's repositories were left behind for deletion: %v", got)
		}
		// The offer lists the spaces that are not in the organisation, when it is the default.
		putMode(t, f.admB, "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"value": "site"})
		list := f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/storage/moves", nil).want(t, 200, "")
		if list.body["effective"].(map[string]any)["mode"] != "site" || list.body["effective"].(map[string]any)["target"] != site {
			t.Fatalf("%s", list.raw)
		}
		srv := mkServerSpace(t, f.memB, "Stays")
		offered := map[string]bool{}
		for _, it := range items(t, f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/storage/moves", nil).want(t, 200, "")) {
			offered[it["space"].(map[string]any)["id"].(string)] = true
			if it["to"] != "site" {
				t.Fatalf("%v", it)
			}
		}
		if !offered[srv] || offered[own] || offered[sid] {
			t.Fatalf("offered: %v", offered)
		}
		// Several at once: the bulk move with a confirmation.
		a.clock.Advance(time.Hour) // the hourly cap on the repositories made
		c := f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "move_storage", "spaces": []string{srv}, "mode": "site"}).want(t, 200, "")
		b := f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "")
		if bj := waitJob(t, f.admB, b.body["job"].(map[string]any)["id"].(string)); bj["state"] != "done" || len(bj["failed"].([]any)) != 0 {
			t.Fatalf("%v", bj)
		}
		// The bulk job ends when each space has a move of its own.
		mv := f.memB.do("GET", "/api/spaces/"+srv+"/storage/move", nil).want(t, 200, "").body["job"].(map[string]any)
		if mj := waitJob(t, f.admB, mv["id"].(string)); mj["state"] != "done" || mj["error"] != "" {
			t.Fatalf("%v", mj)
		}
		if !repoNamed(a, "storage-gh", slug+"-stays") {
			t.Fatal("the bulk move made no repository")
		}
	})
}

func TestAMoveOutOfTheSiteOrganisationLeavesItsRepositoriesForTheDays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := bothFx(t, a)
		slug := siteSlug(t, f)
		ctx := t.Context()
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		addPage(t, f.memB, sid, "One", "first\n")
		repoA, repoB := "storage-gh/"+slug+"-alpha", "storage-gh/"+slug+"-alpha-assets"
		// To the server: the remote goes, the repositories stay, recorded.
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		if a.fake.RepoByName(repoA) == nil || a.fake.RepoByName(repoB) == nil {
			t.Fatal("the move deleted a repository")
		}
		if got := behindRepos(t, a, sid); strings.Join(got, ",") != repoA+","+repoB {
			t.Fatalf("recorded: %v", got)
		}
		// Not before recycle.days.
		days := time.Duration(a.mgr.RecycleDays(ctx)) * 24 * time.Hour
		ageBehind(t, a, days-time.Hour)
		if n, err := a.mgr.SweepSiteRepos(ctx); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		if a.fake.RepoByName(repoA) == nil {
			t.Fatal("deleted too early")
		}
		ageBehind(t, a, days+time.Hour)
		if n, err := a.mgr.SweepSiteRepos(ctx); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if a.fake.RepoByName(repoA) != nil || a.fake.RepoByName(repoB) != nil {
			t.Fatal("the repositories were not deleted after recycle.days")
		}
		if got := behindRepos(t, a, sid); len(got) != 0 {
			t.Fatalf("still recorded: %v", got)
		}
		a.auth.FlushAudit(ctx)
		rows := f.root.audit(t, "space_repo_deleted")
		if len(rows) != 2 {
			t.Fatalf("%v", rows)
		}
		for _, r := range rows {
			d := r["detail"].(map[string]any)
			if d["space"] != sid || d["why"] != "moved_out" || (d["repository"] != repoA && d["repository"] != repoB) {
				t.Fatalf("%v", d)
			}
		}
		// The tenant's administrators see it in their own audit, too.
		if len(f.admB.audit(t, "space_repo_deleted")) != 2 {
			t.Fatal("the tenant does not see the deletions")
		}
		// The space is whole on the server.
		f.memB.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 200, "")

		// To the organisation's own target: the repositories are left behind too,
		// and a tenant's own are not.
		sid2 := mkAtSite(f.memB, "Beta").want(t, 201, "").body["id"].(string)
		a.clock.Advance(time.Hour) // the hourly cap on the repositories made
		if j := moved(t, f.memB, f.admB, sid2, "tenant"); j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		if got := behindRepos(t, a, sid2); len(got) != 2 || !repoNamed(a, "acme-gh", "beta") {
			t.Fatalf("%v", got)
		}
		ageBehind(t, a, days+time.Hour)
		if n, err := a.mgr.SweepSiteRepos(ctx); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if !repoNamed(a, "acme-gh", "beta") || !repoNamed(a, "acme-gh", "beta-assets") {
			t.Fatal("the sweep deleted a repository of the tenant's own target")
		}
	})
}
