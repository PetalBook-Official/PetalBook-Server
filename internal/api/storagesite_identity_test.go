package api_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/store"
)

// The rebuild takes a repository's own word for which space it is of
// (.petalbook/space.yml), and leaves alone what is not certain.

// forget makes the server lose what it knew of a space at the site.
func forget(t *testing.T, a *acc, f *tenFx, sid string) {
	t.Helper()
	item := f.root.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string)
	for _, q := range []string{`DELETE FROM recycle_items WHERE id = '` + item + `'`, `DELETE FROM storage_target_repos WHERE space_id = '` + sid + `'`} {
		if _, err := a.st.Q().Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
}

// rebuilt runs the rebuild: what it made, by space, and what it reported, by
// repository with the code.
func rebuilt(t *testing.T, f *tenFx) (made map[string]map[string]any, failed map[string]string) {
	t.Helper()
	c := f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
	j := waitJob(t, f.root, f.root.do("POST", sitePath+"/rebuild", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
	made, failed = map[string]map[string]any{}, map[string]string{}
	for _, m := range j["result"].(map[string]any)["made"].([]any) {
		made[m.(map[string]any)["space"].(string)] = m.(map[string]any)
	}
	for _, x := range j["failed"].([]any) {
		m := x.(map[string]any)
		failed[m["id"].(string)] = fmt.Sprint(m["code"])
		if strings.Contains(fmt.Sprint(m["error"]), "could not be read.") {
			t.Fatalf("GitHub's own words in the job: %v", m)
		}
	}
	return made, failed
}

func TestTheFileInTheRepositoryDecidesWhichSpaceItIs(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		full := "storage-gh/" + siteSlug(t, f) + "-alpha"
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		waitRemoteFiles(t, a, full, "space.yml")
		// Its description is of the failed try that made it.
		other := page.NewID(a.clock.Now())
		a.fake.RepoByName(full).Desc = `PetalBook space "Layoffs" (` + other + `, tenant ` + f.tenA + `)`
		forget(t, a, f, sid)

		// A read that fails is told, and nothing is made of the description.
		a.fake.FailContents = func(string, string) int { return 502 }
		made, failed := rebuilt(t, f)
		if len(made) != 0 || failed[full] != "unreadable" {
			t.Fatalf("made %v, failed %v", made, failed)
		}
		a.fake.FailContents = nil
		made, failed = rebuilt(t, f)
		if m := made[sid]; len(made) != 1 || m["name"] != "Alpha" || m["wanted"] != f.tenB || m["repository"] != full {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}

func TestARepositoryWhoseFileNamesNoSpaceIsReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		full := "storage-gh/" + siteSlug(t, f) + "-alpha"
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		waitRemoteFiles(t, a, full, "space.yml")
		forget(t, a, f, sid)
		commitFile(t, a, full, ".petalbook/space.yml", "id: [\n")
		if made, failed := rebuilt(t, f); len(made) != 0 || failed[full] != "unreadable" {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}

// commitFile puts one more commit on a repository's main with the file changed.
func commitFile(t *testing.T, a *acc, full, path, content string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("clone", "-q", "-b", "main", a.fake.BareDir(full), "c")
	if err := os.WriteFile(filepath.Join(dir, "c", filepath.FromSlash(path)), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "c")
	run("commit", "-qam", "x")
	run("push", "-q", "origin", "main")
}

func TestACopyOfASpacesRepositoryDoesNotTakeItsPlace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		full := "storage-gh/" + siteSlug(t, f) + "-alpha"
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		waitRemoteFiles(t, a, full, "space.yml")
		forget(t, a, f, sid)
		cp := a.fake.AddRepo("storage-gh", "zz-copy", true)
		cp.Desc = a.fake.RepoByName(full).Desc
		rg(t, a.fake.BareDir("storage-gh/zz-copy"), "fetch", "-q", a.fake.BareDir(full), "main:main")
		// Which is the space's nobody can say.
		made, failed := rebuilt(t, f)
		if len(made) != 0 || failed[full] != "duplicate" || failed["storage-gh/zz-copy"] != "duplicate" {
			t.Fatalf("made %v, failed %v", made, failed)
		}
		// A fork GitHub names as one is a copy.
		cp.Fork = true
		if made, failed = rebuilt(t, f); made[sid]["repository"] != full || len(failed) != 0 {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}

func TestAttachmentsAreJoinedByTheSpacesIdAndNeverByName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		slug := siteSlug(t, f)
		// X is purged, and its attachment repository could not be deleted.
		x := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		pg := addPage(t, f.memB, x, "Old", "x\n")
		f.memB.upload("/api/spaces/"+x, pg, "secret.png", pngBytes).want(t, 201, "")
		assets := "storage-gh/" + slug + "-alpha-assets"
		waitRemoteFiles(t, a, assets, ".png")
		a.fake.FailDelete = func(_, n string) int {
			if strings.HasSuffix(n, "-assets") {
				return 500
			}
			return 0
		}
		deleteAndPurge(t, a, f, x, nil)
		// Y has the name after it, and keeps its attachments in the space.
		f.root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "space", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		a.clock.Advance(time.Hour)
		y := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		waitRemoteFiles(t, a, "storage-gh/"+slug+"-alpha", "space.yml")
		forget(t, a, f, y)
		if _, err := a.st.Q().Exec(t.Context(), `DELETE FROM storage_target_repos`); err != nil {
			t.Fatal(err)
		}
		made, failed := rebuilt(t, f)
		if m := made[y]; m == nil || m["assetsRepository"] != nil || failed[assets] != "no_space" {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}

// While the server knows that a repository was purged or let go, no rebuild
// makes a space of it.
func TestAPurgedSpaceDoesNotComeBackByTheRebuild(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		full := "storage-gh/" + siteSlug(t, f) + "-alpha"
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		waitRemoteFiles(t, a, full, "space.yml")
		a.fake.FailDelete = func(string, string) int { return 500 }
		deleteAndPurge(t, a, f, sid, nil)
		if known, err := store.SpaceKnown(t.Context(), a.st.Q(), sid); err != nil || known || a.fake.RepoByName(full) == nil {
			t.Fatalf("known %v, %v", known, err)
		}
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
			t.Fatalf("made %v, failed %v", made, failed)
		}
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE storage_target_repos SET state = 'released'`); err != nil {
			t.Fatal(err)
		}
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}
