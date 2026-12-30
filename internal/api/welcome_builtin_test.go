package api_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/spaces/welcomepages"
	"petalbook.app/server/internal/store"
)

// The built-in welcome pages (Core's docs/api.md, "POST /api/admin/welcome/builtin"): one call makes a space of
// the site's scope from the pages in the binary and names it the site's welcome template.

const wlcBuiltin = "/api/admin/welcome/builtin"

// spacePaths are the paths of every page of a space.
func spacePaths(t *testing.T, a *acc, id string) []string {
	t.Helper()
	sp, release, err := a.mgr.Acquire(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_ = sp.Flush()
	res, err := sp.List(indexAll())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range res.Items {
		out = append(out, it.Path)
	}
	return out
}

func builtinSpaceID(r result) string { return r.body["space"].(map[string]any)["id"].(string) }

func spaceCount(t *testing.T, a *acc) int {
	t.Helper()
	n, err := store.CountSpaces(context.Background(), a.st.Q(), store.AllTenants())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBuiltinWelcomeMakesTheSpaceOnceAndSetsTheTemplate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		r := root.do("POST", wlcBuiltin, nil).want(t, 201, "")
		if r.body["created"] != true {
			t.Fatalf("created: %s", r.raw)
		}
		id := builtinSpaceID(r)
		if name := r.body["space"].(map[string]any)["name"]; name != "Welcome pages" {
			t.Fatalf("name %v", name)
		}
		// The answer is the status after the change.
		w := r.body["welcome"].(map[string]any)
		tpl := w["template"].(map[string]any)
		if w["own"] != id || tpl["id"] != id || tpl["builtin"] != true || tpl["state"] != "ok" || tpl["pages"] != float64(30) {
			t.Fatalf("welcome: %s", r.raw)
		}
		if got := root.do("GET", wlcPath, nil).want(t, 200, "").body["template"].(map[string]any)["builtin"]; got != true {
			t.Fatalf("status builtin: %v", got)
		}
		if root.siteValue(wlcKey) != id {
			t.Fatal("welcome.space is not set")
		}
		// Thirty pages, ten in each language folder, and not one broken link.
		paths := spacePaths(t, a, id)
		en, zh, tw := 0, 0, 0
		for _, p := range paths {
			switch {
			case strings.HasPrefix(p, "en-US/"):
				en++
			case strings.HasPrefix(p, "zh-CN/"):
				zh++
			case strings.HasPrefix(p, "zh-TW/"):
				tw++
			}
		}
		if len(paths) != 30 || en != 10 || zh != 10 || tw != 10 {
			t.Fatalf("%d pages (%d en-US, %d zh-CN, %d zh-TW): %q", len(paths), en, zh, tw, paths)
		}
		c := root.do("GET", "/api/spaces/"+id+"/checks", nil).want(t, 200, "")
		if counts := c.body["counts"].(map[string]any); counts["broken_link"] != float64(0) {
			t.Fatalf("broken links: %s", c.raw)
		}
		// The caller owns it, and it is in the site's own scope.
		owner := false
		for _, it := range root.do("GET", "/api/spaces", nil, "X-PetalBook-Tenant", store.DefaultTenantID).want(t, 200, "").body["spaces"].([]any) {
			if m := it.(map[string]any); m["id"] == id {
				owner = m["role"] == "owner"
			}
		}
		if !owner {
			t.Fatal("the caller is not the owner")
		}
		if b, err := store.GetSpaceBrief(context.Background(), a.st.Q(), id); err != nil || b.TenantID != store.DefaultTenantID {
			t.Fatalf("%+v %v", b, err)
		}
		// One audit row for the setting, as the setting's own route writes it.
		if n := auditCounts(t, root, "")["setting_changed"]; n != 1 {
			t.Fatalf("%d setting_changed rows", n)
		}
	})
}

func TestBuiltinWelcomeNamesTheSpaceInTheCallersLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.do("PATCH", "/api/account", map[string]any{"lang": "zh-CN"}).want(t, 200, "")
		r := root.do("POST", wlcBuiltin, nil).want(t, 201, "")
		if name := r.body["space"].(map[string]any)["name"]; name != "欢迎页" {
			t.Fatalf("name %v", name)
		}
	})
}

func TestBuiltinWelcomeAgainOnlySetsTheSettingAndKeepsEdits(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		id := builtinSpaceID(root.do("POST", wlcBuiltin, nil).want(t, 201, ""))
		// An administrator edits a page, and the template is set to something else.
		sp, release, err := a.mgr.Acquire(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		res, err := sp.List(indexAll())
		if err != nil || len(res.Items) == 0 {
			t.Fatal(err)
		}
		edited := res.Items[0].ID
		p, err := sp.Get(edited)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sp.Save(space.Author{Name: "Editor", Email: "e@example.test"}, p.ID, p.Rev, p.Meta, "EDITED\n"); err != nil {
			t.Fatal(err)
		}
		release()
		root.putSetting(wlcKey, "").want(t, 200, "")
		before := spaceCount(t, a)
		rows := auditCounts(t, root, "")["setting_changed"]

		r := root.do("POST", wlcBuiltin, nil).want(t, 200, "")
		if r.body["created"] != false || builtinSpaceID(r) != id {
			t.Fatalf("second call: %s", r.raw)
		}
		if root.siteValue(wlcKey) != id {
			t.Fatal("welcome.space is not set again")
		}
		if spaceCount(t, a) != before {
			t.Fatal("a second space was made")
		}
		if got := auditCounts(t, root, "")["setting_changed"]; got != rows+1 {
			t.Fatalf("setting_changed rows %d, want %d", got, rows+1)
		}
		if got := root.do("GET", "/api/spaces/"+id+"/pages/"+edited, nil).want(t, 200, "").raw; !strings.Contains(got, "EDITED") {
			t.Fatalf("the edit was replaced: %s", got)
		}
		// Already set: nothing is written, not even an audit row.
		root.do("POST", wlcBuiltin, nil).want(t, 200, "")
		if got := auditCounts(t, root, "")["setting_changed"]; got != rows+1 {
			t.Fatalf("a call that changed nothing wrote an audit row: %d", got)
		}
		// The lock is left as it is.
		root.do("PUT", "/api/admin/settings/"+wlcKey, map[string]any{"value": id, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		root.do("POST", wlcBuiltin, nil).want(t, 200, "")
		if root.do("GET", wlcPath, nil).want(t, 200, "").body["locked"] != true {
			t.Fatal("the lock was dropped")
		}
	})
}

func TestBuiltinWelcomeMakesANewSpaceWhenTheOldOneIsGone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		id := builtinSpaceID(root.do("POST", wlcBuiltin, nil).want(t, 201, ""))
		root.do("DELETE", "/api/admin/spaces/"+id, map[string]any{}).want(t, 200, "")
		r := root.do("POST", wlcBuiltin, nil).want(t, 201, "")
		next := builtinSpaceID(r)
		if next == id || r.body["created"] != true {
			t.Fatalf("not a new space: %s", r.raw)
		}
		if root.siteValue(wlcKey) != next {
			t.Fatal("welcome.space is not the new space")
		}
		if len(spacePaths(t, a, next)) != 30 {
			t.Fatal("the new space has not got the pages")
		}
	})
}

func TestBuiltinWelcomeCallsAtOnceMakeOneSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		before := spaceCount(t, a)
		const n = 6
		codes := make([]int, n)
		ids := make([]string, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := root.do("POST", wlcBuiltin, nil)
				codes[i] = r.code
				if r.code == 200 || r.code == 201 {
					ids[i] = builtinSpaceID(r)
				}
			}()
		}
		wg.Wait()
		made := 0
		for i := range codes {
			if codes[i] == 201 {
				made++
			} else if codes[i] != 200 {
				t.Fatalf("call %d: %d", i, codes[i])
			}
			if ids[i] != ids[0] {
				t.Fatalf("different spaces: %q", ids)
			}
		}
		if made != 1 || spaceCount(t, a) != before+1 {
			t.Fatalf("%d calls made a space; %d spaces were added", made, spaceCount(t, a)-before)
		}
		// One change of the setting, so one audit row, however many calls raced.
		if n := auditCounts(t, root, "")["setting_changed"]; n != 1 {
			t.Fatalf("%d setting_changed rows", n)
		}
	})
}

// A second site administrator, who is not a member of the space the server made, is answered as the first is.
func TestBuiltinWelcomeAnotherSiteAdministratorGetsTheSameSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		other := a.addUser("second", pw, "admin")
		id := builtinSpaceID(root.do("POST", wlcBuiltin, nil).want(t, 201, ""))
		root.putSetting(wlcKey, "").want(t, 200, "")
		before := spaceCount(t, a)
		r := other.do("POST", wlcBuiltin, nil).want(t, 200, "")
		if r.body["created"] != false || builtinSpaceID(r) != id || spaceCount(t, a) != before {
			t.Fatalf("second administrator: %s", r.raw)
		}
		if root.siteValue(wlcKey) != id {
			t.Fatal("welcome.space is not set")
		}
	})
}

// A failure after the space is made: 503, the half made space is in the recycle bin, nothing is remembered or
// set, and the next call makes a new space.
func TestBuiltinWelcomeFailureLeavesNothingAndTheNextCallMakesTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		before := spaceCount(t, a)
		a.mgr.SetWelcomeFault(func(step string) error {
			if step == "builtin_write" {
				return errors.New("disk full")
			}
			return nil
		})
		root.do("POST", wlcBuiltin, nil).want(t, 503, "unavailable")
		if spaceCount(t, a) != before {
			t.Fatal("the half made space is still a space")
		}
		items := root.do("GET", "/api/admin/recycle?kind=space", nil).want(t, 200, "").body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("%d spaces in the recycle bin", len(items))
		}
		if _, ok, _ := store.GetSiteRecord(context.Background(), a.st.Q(), "welcome_builtin"); ok {
			t.Fatal("the failed space is remembered")
		}
		if v := root.siteValue(wlcKey); v != "" && v != nil {
			t.Fatalf("welcome.space is %v", v)
		}
		a.mgr.SetWelcomeFault(nil)
		r := root.do("POST", wlcBuiltin, nil).want(t, 201, "")
		if len(spacePaths(t, a, builtinSpaceID(r))) != 30 || spaceCount(t, a) != before+1 {
			t.Fatalf("the next call: %s", r.raw)
		}
	})
}

func TestBuiltinWelcomeIsForTheSiteConsoleWithTheKeyOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		member := a.addUser("plain", pw, "member")
		before := spaceCount(t, a)
		// An organisation's console has no such route; an organisation's administrator and a member lack the key.
		f.admB.do("POST", wlcBuiltin, nil).want(t, 403, "forbidden")
		f.admB.do("POST", wlcBuiltin, nil, "X-PetalBook-Tenant", f.tenB).want(t, 403, "forbidden")
		f.root.do("POST", "/api/admin/tenants/"+f.tenB+"/welcome/builtin", nil).want(t, 404, "")
		member.do("POST", wlcBuiltin, nil).want(t, 403, "forbidden")
		a.newClient("").do("POST", wlcBuiltin, nil).want(t, 401, "")
		if spaceCount(t, a) != before {
			t.Fatal("a refused call made a space")
		}
		if v := f.root.siteValue(wlcKey); v != "" && v != nil {
			t.Fatal("a refused call set the template")
		}
	})
}

func TestBuiltinWelcomeDoesNotExistInSingleUserMode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	code, r, raw := f.do("POST", wlcBuiltin, "")
	if code != 404 || r["error"] != "not_found" {
		t.Fatalf("%d %s", code, raw)
	}
}

func TestBuiltinWelcomeIsRefusedOverTheSpaceLimitAndSetsNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("quota.spacesPerPerson", 2).want(t, 200, "")
		root.do("POST", "/api/spaces", map[string]any{"name": "Mine"}, "X-PetalBook-Tenant", store.DefaultTenantID).want(t, 201, "")
		before := spaceCount(t, a)
		root.do("POST", wlcBuiltin, nil).want(t, 409, "quota_exceeded")
		if spaceCount(t, a) != before {
			t.Fatal("a space was made over the limit")
		}
		if v := root.siteValue(wlcKey); v != "" && v != nil {
			t.Fatalf("welcome.space is %v", v)
		}
		if _, ok, _ := store.GetSiteRecord(context.Background(), a.st.Q(), "welcome_builtin"); ok {
			t.Fatal("a space nobody made is remembered")
		}
	})
}

// A new person gets the built-in pages in their own language, under the language's folder name.
func TestBuiltinWelcomeIsGivenInThePersonsLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		root := a.setup("root", pw)
		root.do("POST", wlcBuiltin, nil).want(t, 201, "")
		for _, p := range []struct{ user, lang, folder string }{{"xiaoming", "zh-CN", "开始使用/"}, {"alice", "en-US", "Getting started/"}} {
			if _, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: p.user, Role: "member", Password: pw, Lang: p.lang}); err != nil {
				t.Fatal(err)
			}
			a.newClient("").do("POST", "/api/login", map[string]any{"identifier": p.user, "password": pw}).want(t, 200, "")
			waitGiven(t, a, p.user)
			got := personalPages(t, a, p.user)
			if len(got) != 10 {
				t.Fatalf("%s: %d pages: %q", p.user, len(got), got)
			}
			for _, path := range got {
				if !strings.HasPrefix(path, p.folder) {
					t.Fatalf("%s: %q is not under %s", p.user, path, p.folder)
				}
			}
		}
	})
}

// coreWelcomeDir is the welcome/ directory of the Core module in use, "" when it cannot be found.
func coreWelcomeDir(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "petalbook.app/core").Output()
	if err != nil {
		t.Skipf("cannot find the Core module: %v", err)
	}
	dir := strings.TrimSpace(string(out)) + "/welcome"
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("the Core module has no welcome/ directory: %v", err)
	}
	return dir
}

// The copies in the binary are the files of Core's welcome/ directory. A language folder Core has under the same
// name is compared file by file. While Core still has the legacy en/ folder (and no en-US/), en-US is not compared:
// that is logged, and the test fails as soon as Core has en-US but fewer than all 30 files were compared.
func TestBuiltinWelcomePagesAreCoresFiles(t *testing.T) {
	t.Parallel()
	dir := coreWelcomeDir(t)
	checked := 0
	var missing []string
	for _, lang := range welcomepages.Languages {
		core, err := os.ReadDir(dir + "/" + lang)
		if err != nil {
			missing = append(missing, lang)
			t.Logf("LOUD: Core has no welcome/%s at this version: %s is NOT compared", lang, lang)
			continue
		}
		mine, err := welcomepages.Pages.ReadDir(lang)
		if err != nil {
			t.Fatal(err)
		}
		if len(core) != len(mine) {
			t.Fatalf("%s: Core has %d files, the binary %d", lang, len(core), len(mine))
		}
		for _, e := range core {
			want, err := os.ReadFile(dir + "/" + lang + "/" + e.Name())
			if err != nil {
				t.Fatal(err)
			}
			got, err := welcomepages.Pages.ReadFile(lang + "/" + e.Name())
			if err != nil || string(got) != string(want) {
				t.Fatalf("%s/%s differs from Core's (%v)", lang, e.Name(), err)
			}
			checked++
		}
	}
	t.Logf("%d files compared with Core", checked)
	if len(missing) > 0 {
		if _, err := os.Stat(dir + "/en"); err == nil && slices.Equal(missing, []string{"en-US"}) {
			return // the pinned Core still names it en/: nothing to compare yet
		}
		t.Fatalf("Core has no welcome/%v and no legacy en/ to explain it", missing)
	}
	if checked < 30 {
		t.Fatalf("only %d of 30 files were compared with Core", checked)
	}
}

// Every page of the set has a valid id of its own.
func TestBuiltinWelcomePagesAreWellFormed(t *testing.T) {
	t.Parallel()
	items, err := welcomepages.Items()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 30 {
		t.Fatalf("%d pages", len(items))
	}
	seen := map[string]bool{}
	for _, it := range items {
		if !page.ValidID(it.ID) || seen[it.ID] {
			t.Fatalf("id %q of %s/%q is invalid or repeated", it.ID, it.Folder, it.Meta.Title())
		}
		seen[it.ID] = true
	}
}
