package api_test

import (
	"context"
	"database/sql"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

func sizeOpts() accOpts {
	return accOpts{github: true, spaces: func(o *spaces.Options) { o.SizeEvery, o.SizeAge = 20*time.Millisecond, time.Hour }}
}

func usageBytesOf(t *testing.T, a *acc, sid string) int64 {
	t.Helper()
	var n int64
	if err := a.st.Q().QueryRow(context.Background(), `SELECT usage_bytes FROM spaces WHERE id = ?`, sid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitUsage(t *testing.T, a *acc, sid string, want int64) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for usageBytesOf(t, a, sid) != want {
		if time.Now().After(deadline) {
			t.Fatalf("the space counts %d bytes, want %d", usageBytesOf(t, a, sid), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitMeasured(t *testing.T, a *acc, sid string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var at *int64
		err := a.st.Q().QueryRow(context.Background(), `SELECT size_at FROM space_measure WHERE space_id = ?`, sid).Scan(&at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		if at != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the space was never measured")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A space in the site's organisation counts what GitHub reports for its
// repositories, read in the background and not more often than the sizer's
// age; the repositories are never downloaded to measure them.
func TestTheSizeOfASiteSpaceIsReadFromGitHubInTheBackgroundAndCounts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, sizeOpts(), func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		slug := siteSlug(t, f)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { a.mgr.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		content, assets := "storage-gh/"+slug+"-alpha", "storage-gh/"+slug+"-alpha-assets"
		// The first measurement of the space lands first: one still on its way
		// when the queue is reset below would stamp the space as measured with
		// the sizes it read before, and the reset would be lost.
		waitMeasured(t, a, sid)
		// The repositories are as big as GitHub says, measured again on demand.
		a.fake.SetRepoSize(content, 2048)
		a.fake.SetRepoSize(assets, 1024)
		requeue := func() {
			if _, err := a.st.Q().Exec(t.Context(), `UPDATE space_measure SET size_at = NULL WHERE space_id = ?`, sid); err != nil {
				t.Fatal(err)
			}
		}
		requeue()
		waitUsage(t, a, sid, 3*1024*1024)
		var tenantBytes int64
		if err := a.st.Q().QueryRow(t.Context(), `SELECT bytes FROM usage WHERE kind = 'tenant' AND id = ?`, f.tenB).Scan(&tenantBytes); err != nil || tenantBytes < 3*1024*1024 {
			t.Fatalf("the tenant counts %d bytes: %v", tenantBytes, err)
		}
		// The size is the provider's: the repository was asked about, not fetched.
		if a.fake.Count("GET", "/repositories/") < 2 {
			t.Fatalf("the sizes were not read by id: %v", a.fake.Requests())
		}
		// Not again before the sizer's age, whatever GitHub says now.
		a.fake.SetRepoSize(content, 4096)
		time.Sleep(300 * time.Millisecond)
		if n := usageBytesOf(t, a, sid); n != 3*1024*1024 {
			t.Fatalf("measured again at once: %d", n)
		}
		// After it, and a repository at a time.
		a.clock.Advance(2 * time.Hour)
		waitUsage(t, a, sid, 5*1024*1024)
		// The quota is the tenant's count of it: a space that grew past what the
		// organisation may store is counted, and the next space is refused.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteRule": map[string]any{"value": 1 << 20}}).want(t, 200, "")
		var counted int64
		if err := a.st.Q().QueryRow(t.Context(), `SELECT bytes FROM usage WHERE kind = 'tenant' AND id = ?`, f.tenB).Scan(&counted); err != nil || counted < 5*1024*1024 {
			t.Fatalf("%d %v", counted, err)
		}
		// A space that leaves for the organisation's own target stops counting.
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		a.fake.Install("acme-gh", "all")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteRule": map[string]any{"value": nil}}).want(t, 200, "")
		// Only the repository of a space that is in the organisation is asked about.
		before := a.fake.Count("GET", "/repositories/")
		other := mkAtTarget(f.memB, "Own").want(t, 201, "").body["id"].(string)
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE space_measure SET size_at = NULL WHERE space_id = ?`, other); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if usageBytesOf(t, a, other) != 0 || a.fake.Count("GET", "/repositories/") != before {
			t.Fatal("a space at a tenant's own target was counted, or its repository was asked about")
		}
	})
}

// Rebuilding spaces from the site's storage organisation: the repositories carry
// their space's identity, so a server that lost its data makes the spaces again.
func TestTheSiteOrganisationRebuildsTheSpacesTheServerDoesNotKnow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		slug := siteSlug(t, f)
		ctx := t.Context()
		// Alpha has a page, an attachment (in its attachment repository) and a history;
		// Beta stays known.
		lost := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		p1 := addPage(t, f.memB, lost, "One", "first\n")
		addPage(t, f.memB, lost, "Two", "second\n")
		f.memB.upload("/api/spaces/"+lost, p1, "a.png", pngBytes).want(t, 201, "")
		a.clock.Advance(time.Hour)
		known := mkAtSite(f.memA, "Beta").want(t, 201, "").body["id"].(string)
		waitRemoteFiles(t, a, "storage-gh/"+slug+"-alpha", "Two")
		waitRemoteFiles(t, a, "storage-gh/"+slug+"-alpha-assets", ".png")
		commits := rg(t, a.fake.BareDir("storage-gh/"+slug+"-alpha"), "rev-list", "--count", "main")
		// A repository that carries the topic and says nothing of a space is not one.
		stray := a.fake.AddRepo("storage-gh", "stray", true)
		stray.Desc, stray.Topics = "something else", []string{"petalbook"}
		// The server loses what it knew of Alpha.
		item := f.root.do("DELETE", "/api/admin/spaces/"+lost, nil).want(t, 200, "").body["id"].(string)
		for _, q := range []string{`DELETE FROM recycle_items WHERE id = '` + item + `'`, `DELETE FROM storage_target_repos WHERE space_id = '` + lost + `'`} {
			if _, err := a.st.Q().Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}

		// With the confirmation, by a site administrator.
		f.root.do("POST", sitePath+"/rebuild", map[string]any{}).want(t, 400, "invalid")
		f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 404, "not_found")
		f.admB.do("POST", sitePath+"/rebuild", map[string]any{"confirm": "c_x"}).want(t, 403, "forbidden")
		c := f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
		// It is not a bulk action's.
		f.root.do("POST", "/api/admin/bulk", map[string]any{"confirm": c.body["confirm"]}).want(t, 400, "invalid")
		c = f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
		r := f.root.do("POST", sitePath+"/rebuild", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "")
		job := r.body["job"].(map[string]any)
		if job["kind"] != "storage.rebuild" {
			t.Fatalf("%v", job)
		}
		j := waitJob(t, f.root, job["id"].(string))
		if j["state"] != "done" || j["error"] != "" || len(j["failed"].([]any)) != 0 {
			t.Fatalf("%v", j)
		}
		res := j["result"].(map[string]any)
		made := res["made"].([]any)
		if len(made) != 1 || res["known"] != float64(1) {
			t.Fatalf("%v", res)
		}
		m := made[0].(map[string]any)
		// Made again with its own id, in the default tenant, since the administrator who ran
		// it is in no organisation; the tenant it names is told.
		if m["space"] != lost || m["name"] != "Alpha" || m["tenant"] != store.DefaultTenantID || m["wanted"] != f.tenB ||
			m["repository"] != "storage-gh/"+slug+"-alpha" || m["assetsRepository"] != "storage-gh/"+slug+"-alpha-assets" {
			t.Fatalf("%v", m)
		}
		// What its attachment repository holds is recorded from the clone that read it.
		var head string
		if err := a.st.Q().QueryRow(ctx, `SELECT seen_head FROM remotes WHERE role = 'assets' AND space_id = ?`, lost).Scan(&head); err != nil || len(head) != 40 {
			t.Fatalf("recorded head %q: %v", head, err)
		}
		if n := f.countOf(`SELECT COUNT(*) FROM assets_listing WHERE space_id = '` + lost + `'`); n != 1 {
			t.Fatalf("%d files recorded", n)
		}
		// The administrator owns it, alone.
		var owners, members int
		for q, p := range map[string]*int{
			`SELECT COUNT(*) FROM space_members WHERE space_id = '` + lost + `' AND role = 'owner'`: &owners,
			`SELECT COUNT(*) FROM space_members WHERE space_id = '` + lost + `'`:                    &members,
		} {
			if err := a.st.Q().QueryRow(ctx, q).Scan(p); err != nil {
				t.Fatal(err)
			}
		}
		if owners != 1 || members != 1 {
			t.Fatalf("%d owners, %d members", owners, members)
		}
		var owner string
		if err := a.st.Q().QueryRow(ctx, `SELECT u.username FROM space_members m JOIN users u ON u.id = m.user_id WHERE m.space_id = ?`, lost).Scan(&owner); err != nil || owner != "root" {
			t.Fatalf("owner %q: %v", owner, err)
		}
		// Its pages, its history and its attachments are back.
		pages := f.root.do("GET", "/api/spaces/"+lost+"/pages", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		if !strings.Contains(pages.raw, "One") || !strings.Contains(pages.raw, "Two") {
			t.Fatalf("%s", pages.raw)
		}
		if got := rg(t, cloneDir(a, lost), "rev-list", "--count", "HEAD"); got != commits {
			t.Fatalf("the history has %s commits, the repository %s", got, commits)
		}
		f.root.do("GET", "/api/spaces/"+lost+"/remote/assets", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		// It is recorded at the site's target, so a purge will delete its repositories.
		if got, err := store.ListSiteSpaceRepos(ctx, a.st.Q(), lost); err != nil || len(got) != 2 {
			t.Fatalf("%v %v", got, err)
		}
		// The space the server knew is as it was, and no other was made.
		if n := f.countOf(`SELECT COUNT(*) FROM spaces WHERE id = '` + known + `' AND tenant_id = '` + f.tenA + `'`); n != 1 {
			t.Fatal("a known space changed")
		}
		if n := f.countOf(`SELECT COUNT(*) FROM spaces WHERE name = 'stray' OR id = '` + stray.Name + `'`); n != 0 {
			t.Fatal("a repository that says nothing of a space was made one")
		}
		// A second run finds nothing to do.
		c = f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
		j = waitJob(t, f.root, f.root.do("POST", sitePath+"/rebuild", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		if res := j["result"].(map[string]any); len(res["made"].([]any)) != 0 || res["known"] != float64(2) {
			t.Fatalf("%v", res)
		}
	})
}

// A rebuilt space is in the tenant its repository names when the administrator
// who runs it is in that tenant.
func TestARebuiltSpaceIsInItsTenantWhenTheAdministratorIsInIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		ctx := t.Context()
		lost := mkAtSite(f.memB, "Gamma").want(t, 201, "").body["id"].(string)
		item := f.root.do("DELETE", "/api/admin/spaces/"+lost, nil).want(t, 200, "").body["id"].(string)
		for _, q := range []string{`DELETE FROM recycle_items WHERE id = '` + item + `'`, `DELETE FROM storage_target_repos WHERE space_id = '` + lost + `'`} {
			if _, err := a.st.Q().Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		var rootID string
		if err := a.st.Q().QueryRow(ctx, `SELECT id FROM users WHERE username = 'root'`).Scan(&rootID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: rootID, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		c := f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
		j := waitJob(t, f.root, f.root.do("POST", sitePath+"/rebuild", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		made := j["result"].(map[string]any)["made"].([]any)
		if j["state"] != "done" || len(made) != 1 || made[0].(map[string]any)["tenant"] != f.tenB || made[0].(map[string]any)["wanted"] != nil {
			t.Fatalf("%v", j)
		}
		// A repository that says its space only in its description, and names a tenant
		// that is gone: the default tenant, with the description's name.
		ghost := page.NewID(a.clock.Now())
		g := a.fake.AddRepo("storage-gh", "ghost-repo", true)
		g.Desc = `PetalBook space "Ghost" (` + ghost + `, tenant 0GONE00000)`
		// It has a commit and no file that says more (one with no commit at all
		// is what a failed try left, and is no space).
		bare := a.fake.BareDir("storage-gh/ghost-repo")
		gitIn := func(args ...string) string {
			cmd := exec.Command("git", append([]string{"--git-dir", bare}, args...)...)
			cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("git %v: %v", args, err)
			}
			return strings.TrimSpace(string(out))
		}
		gitIn("update-ref", "refs/heads/main", gitIn("commit-tree", "-m", "x", gitIn("hash-object", "-t", "tree", "-w", "--stdin")))
		// And one with no commit, which is not made a space.
		a.fake.AddRepo("storage-gh", "empty-left", true).Desc = `PetalBook space "Left" (` + page.NewID(a.clock.Now()) + `, tenant 0GONE00000)`
		c = f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
		j = waitJob(t, f.root, f.root.do("POST", sitePath+"/rebuild", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		made = j["result"].(map[string]any)["made"].([]any)
		if j["state"] != "done" || len(made) != 1 {
			t.Fatalf("%v", j)
		}
		if m := made[0].(map[string]any); m["space"] != ghost || m["name"] != "Ghost" || m["tenant"] != store.DefaultTenantID || m["wanted"] != "0GONE00000" {
			t.Fatalf("%v", m)
		}
	})
}

func rgQuiet(dir string, args ...string) string {
	out, _ := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return string(out)
}

func waitRemoteFiles(t *testing.T, a *acc, full, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if strings.Contains(rgQuiet(a.fake.BareDir(full), "ls-tree", "-r", "--name-only", "main"), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never had %q", full, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
