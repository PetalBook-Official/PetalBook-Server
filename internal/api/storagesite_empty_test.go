package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/store"
)

// The site's organisation where the App may make repositories and not delete
// them: what a purge does instead, and above all what it leaves alone.

const blankTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// toDelete is the list the site's administrators read, by repository.
func toDelete(t *testing.T, f *tenFx) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, l := range f.root.do("GET", sitePath, nil).want(t, 200, "").body["toDelete"].([]any) {
		out[l.(map[string]any)["repository"].(string)] = l.(map[string]any)
	}
	return out
}

// refsAt is every branch and tag of a repository with what it is on.
func refsAt(t *testing.T, a *acc, full string) string {
	t.Helper()
	return rg(t, a.fake.BareDir(full), "for-each-ref", "--format=%(refname) %(objectname)")
}

// emptied fails unless the repository is one commit without a file or a history.
func emptied(t *testing.T, a *acc, full string) {
	t.Helper()
	refs := strings.Fields(refsAt(t, a, full))
	if len(refs) != 2 || refs[0] != "refs/heads/main" {
		t.Fatalf("%s has %v", full, refs)
	}
	if got := rg(t, a.fake.BareDir(full), "log", "--format=%T|%P", "main"); got != blankTree+"|" {
		t.Fatalf("%s is on %q", full, got)
	}
}

// changes counts the changes of branches and tags asked of GitHub.
func changes(a *acc) int {
	return a.fake.Count("PATCH", "/repos/") + a.fake.Count("DELETE", "/repos/") + a.fake.Count("POST", "/git/commits")
}

func emptiedRows(t *testing.T, a *acc, f *tenFx) int {
	t.Helper()
	a.auth.FlushAudit(t.Context())
	return len(f.root.audit(t, "space_repo_emptied"))
}

func sweep(t *testing.T, a *acc) int {
	t.Helper()
	n, err := a.mgr.SweepSiteRepos(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// due makes what waits due now (the tests' sessions would not survive the days
// if the clock were moved).
func due(t *testing.T, a *acc) {
	t.Helper()
	exec1(t, a, `UPDATE storage_target_repos SET try_at = 0 WHERE state = 'waiting'`)
}

func exec1(t *testing.T, a *acc, q string, args ...any) {
	t.Helper()
	if _, err := a.st.Q().Exec(t.Context(), q, args...); err != nil {
		t.Fatal(err)
	}
}

// aSiteSpace is a space at the site with content in its repository.
func aSiteSpace(t *testing.T, a *acc, f *tenFx, name string) (sid, full string) {
	t.Helper()
	sid = mkAtSite(f.memB, name).want(t, 201, "").body["id"].(string)
	addPage(t, f.memB, sid, "Secret", "secret\n")
	full = "storage-gh/" + siteSlug(t, f) + "-" + strings.ToLower(name)
	waitRemoteFiles(t, a, full, "space.yml")
	waitRemoteFiles(t, a, full, ".md")
	return sid, full
}

func TestAPurgeWithoutAdministrationEmptiesTheRepositoriesAndListsThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		dir := a.fake.BareDir(full)
		rg(t, dir, "branch", "old/one", "main")
		for i := range 120 { // more than a page of them
			rg(t, dir, "tag", fmt.Sprintf("v%d", i), "main")
		}
		rg(t, dir, "tag", "-a", "-m", "x", "annotated", "main")
		rg(t, dir, "pack-refs", "--all")
		other := a.fake.AddRepo("storage-gh", "bystander", true)
		rg(t, a.fake.BareDir("storage-gh/bystander"), "fetch", "-q", dir, "main:main")
		before := refsAt(t, a, "storage-gh/bystander")

		deleteAndPurge(t, a, f, sid, nil)
		emptied(t, a, full)
		if refsAt(t, a, "storage-gh/bystander") != before || a.fake.RepoByName("storage-gh/bystander").ID != other.ID {
			t.Fatal("another repository was touched")
		}
		l := toDelete(t, f)
		for _, r := range []string{full, full + "-assets"} {
			e := l[r]
			if e == nil || e["emptiedAt"] == nil || e["reason"] != "" || e["why"] != "purged" || e["space"] != sid || !strings.HasSuffix(e["url"].(string), "/"+r) || e["since"] == "" {
				t.Fatalf("%s: %v", r, e)
			}
		}
		if len(l) != 2 || l[full]["role"] != "content" || l[full+"-assets"]["role"] != "assets" || emptiedRows(t, a, f) != 2 || len(deletedRepos(t, a, f)) != 0 {
			t.Fatalf("%v; %d", l, emptiedRows(t, a, f))
		}
		// Not touched again, and not asked about every hour.
		n, asked := changes(a), a.fake.Count("GET", "/repositories/")
		a.clock.Advance(time.Hour)
		if sweep(t, a); changes(a) != n || a.fake.Count("GET", "/repositories/") != asked {
			t.Fatal("asked about again within the hour")
		}
		due(t, a)
		if sweep(t, a); changes(a) != n || emptiedRows(t, a, f) != 2 {
			t.Fatal("emptied again")
		}
		// Somebody deletes one: the entry goes at the slow look, and the other's at
		// the administrator's check.
		a.fake.DeleteRepo(full)
		due(t, a)
		sweep(t, a)
		if l := toDelete(t, f); len(l) != 1 || l[full] != nil {
			t.Fatalf("%v", l)
		}
		a.fake.DeleteRepo(full + "-assets")
		r := f.root.do("POST", sitePath+"/check", nil).want(t, 200, "")
		if len(r.body["toDelete"].([]any)) != 0 || len(deletedRepos(t, a, f)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		// The check says what is missing, and that the target works.
		tg := targetOf(t, r)
		if tg["state"] != "ok" || !strings.Contains(fmt.Sprint(tg["warnings"]), "administration_missing") {
			t.Fatalf("%v", tg)
		}
	})
}

// Every way the repository could be another than the one that was recorded, or
// be needed: nothing in it is changed.
func TestARepositoryThatDoesNotMatchIsNeverEmptied(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// role is the repository that is looked at: "" the content's.
		role   string
		change func(t *testing.T, a *acc, f *tenFx, sid, full string)
		// reason is what the list says; "gone" that the entry is no longer there.
		reason string
	}{
		{"another repository has the name", "", func(t *testing.T, a *acc, _ *tenFx, _, full string) {
			desc := a.fake.RepoByName(full).Desc
			keep := t.TempDir()
			rg(t, keep, "clone", "-q", "--bare", a.fake.BareDir(full), "k")
			a.fake.DeleteRepo(full)
			owner, name, _ := strings.Cut(full, "/")
			a.fake.AddRepo(owner, name, true).Desc = desc
			rg(t, a.fake.BareDir(full), "fetch", "-q", keep+"/k", "main:main")
		}, "gone"},
		{"it was moved to another organisation", "", func(t *testing.T, a *acc, _ *tenFx, _, full string) {
			a.fake.AddOrg("other-gh", "mem-b-gh")
			a.fake.ReachAll = true
			desc := a.fake.RepoByName(full).Desc
			r := a.fake.AddRepo("other-gh", "taken", true)
			r.Desc = desc
			rg(t, a.fake.BareDir("other-gh/taken"), "fetch", "-q", a.fake.BareDir(full), "main:main")
			exec1(t, a, `UPDATE storage_target_repos SET repo_id = ? WHERE full_name = ?`, r.ID, full)
		}, "moved"},
		{"the organisation is another account of the same name", "", func(t *testing.T, a *acc, _ *tenFx, _, _ string) {
			exec1(t, a, `UPDATE storage_targets SET namespace_id = '1'`)
		}, "moved"},
		{"it was not made here", "", func(_ *testing.T, a *acc, _ *tenFx, _, full string) {
			a.fake.RepoByName(full).Desc = "Our handbook"
		}, "not_ours"},
		{"its file names another space", "", func(t *testing.T, a *acc, _ *tenFx, _, full string) {
			commitFile(t, a, full, ".petalbook/space.yml", "id: "+page.NewID(a.clock.Now())+"\n")
		}, "other_space"},
		{"its file is no longer there", "", func(t *testing.T, a *acc, _ *tenFx, _, full string) {
			commitFile(t, a, full, ".petalbook/space.yml", "x: 1\n")
		}, "other_space"},
		{"its file cannot be read", "", func(_ *testing.T, a *acc, _ *tenFx, _, _ string) {
			a.fake.FailContents = func(string, string) int { return 502 }
		}, "unavailable"},
		{"it is recorded as attachments and is content", "", func(t *testing.T, a *acc, _ *tenFx, _, full string) {
			exec1(t, a, `UPDATE storage_target_repos SET role = 'assets' WHERE full_name = ?`, full)
		}, "not_ours"},
		{"the attachments are of a space that is here", "-assets", func(t *testing.T, a *acc, f *tenFx, sid, full string) {
			live := mkServerSpace(t, f.memB, "Live")
			r := a.fake.RepoByName(full)
			r.Desc = strings.Replace(r.Desc, sid, live, 1)
		}, "other_space"},
		{"a space follows it", "", func(t *testing.T, a *acc, f *tenFx, _, full string) {
			followRepo(t, a, mkServerSpace(t, f.memB, "Follower"), full)
		}, "gone"},
		{"a space in the recycle bin follows it", "", func(t *testing.T, a *acc, f *tenFx, _, full string) {
			s := mkServerSpace(t, f.memB, "Binned")
			followRepo(t, a, s, full)
			f.root.do("DELETE", "/api/admin/spaces/"+s, nil).want(t, 200, "")
		}, "gone"},
		{"its space is live again", "", func(t *testing.T, a *acc, f *tenFx, sid, _ string) {
			live := mkServerSpace(t, f.memB, "Back")
			exec1(t, a, `UPDATE storage_target_repos SET space_id = ? WHERE space_id = ?`, live, sid)
		}, "in_use"},
		{"a space follows its address, without its id", "", func(t *testing.T, a *acc, f *tenFx, _, full string) {
			s := mkServerSpace(t, f.memB, "Address")
			followRepo(t, a, s, full)
			exec1(t, a, `UPDATE remotes SET repo_id = 0, url = ? WHERE space_id = ?`, a.fake.URL+"/"+full+".git", s)
		}, "in_use"},
		{"its space is in the recycle bin", "", func(t *testing.T, a *acc, f *tenFx, sid, _ string) {
			s := mkServerSpace(t, f.memB, "Bin")
			f.root.do("DELETE", "/api/admin/spaces/"+s, nil).want(t, 200, "")
			exec1(t, a, `UPDATE storage_target_repos SET space_id = ? WHERE space_id = ?`, s, sid)
		}, "in_use"},
		{"it is at a target of an organisation here", "", func(t *testing.T, a *acc, f *tenFx, _, _ string) {
			exec1(t, a, `UPDATE storage_targets SET owner = ?`, f.tenB)
		}, "unlisted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
				f, _, _ := siteFx(t, a)
				a.fake.AppPerms = creationOnly()
				sid, full := aSiteSpace(t, a, f, "Alpha")
				f.memB.upload("/api/spaces/"+sid, addPage(t, f.memB, sid, "P", "x\n"), "a.png", pngBytes).want(t, 201, "")
				waitRemoteFiles(t, a, full+"-assets", ".png")
				full += c.role
				// The purge itself cannot reach GitHub: what is changed meanwhile is
				// found by the look after it.
				a.fake.FailContents = func(string, string) int { return 502 }
				a.fake.RefChange = func(string, string, string) int { return 502 }
				deleteAndPurge(t, a, f, sid, nil)
				a.fake.FailContents, a.fake.RefChange = nil, nil
				c.change(t, a, f, sid, full)
				look := full
				if a.fake.Exists("other-gh/taken") {
					look = "other-gh/taken"
				}
				before := refsAt(t, a, look)
				if before == "" {
					t.Fatal("nothing to lose")
				}
				for _, perms := range []map[string]string{creationOnly(), {"administration": "write", "contents": "write", "metadata": "read"}} {
					a.fake.AppPerms = perms
					due(t, a)
					sweep(t, a)
					if !a.fake.Exists(look) || refsAt(t, a, look) != before {
						t.Fatalf("it was touched: %q, before %q", refsAt(t, a, look), before)
					}
					if c.reason == "unlisted" {
						continue
					}
					e := toDelete(t, f)[full]
					if c.reason == "gone" && e != nil || c.reason != "gone" && (e == nil || e["reason"] != c.reason || e["emptiedAt"] != nil) {
						t.Fatalf("the list says %v", e)
					}
				}
			})
		})
	}
}

func followRepo(t *testing.T, a *acc, sid, full string) {
	t.Helper()
	if err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: sid, URL: "https://github.com/" + full + ".git", Branch: "main", State: "ok", Updated: a.clock.Now(),
		CredType: "connection", Provider: "github", Via: "app", InstallationID: 1, RepoID: a.fake.RepoByName(full).ID}); err != nil {
		t.Fatal(err)
	}
}

// The record alone names an attachment repository's space, and it is emptied:
// also when the repository was a failed try's and still says so.
func TestAnAttachmentRepositoryUsedAgainIsEmptied(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		f.memB.upload("/api/spaces/"+sid, addPage(t, f.memB, sid, "P", "x\n"), "secret.png", pngBytes).want(t, 201, "")
		waitRemoteFiles(t, a, full+"-assets", ".png")
		r := a.fake.RepoByName(full + "-assets")
		r.Desc = strings.Replace(r.Desc, sid, page.NewID(a.clock.Now()), 1)
		deleteAndPurge(t, a, f, sid, nil)
		emptied(t, a, full)
		emptied(t, a, full+"-assets")
	})
}

// A run cut short at any step is taken up later, with growing pauses, and
// never on a repository that somebody uses since.
func TestEmptyingThatStopsHalfWayIsTakenUp(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		rg(t, a.fake.BareDir(full), "branch", "old", "main")
		tries := 0
		a.fake.RefChange = func(method, name, _ string) int {
			if name == full && method == "PATCH" {
				tries++
				return 502
			}
			return 0
		}
		deleteAndPurge(t, a, f, sid, nil)
		if e := toDelete(t, f)[full]; tries != 1 || e["emptiedAt"] != nil || e["reason"] != "unavailable" || strings.Contains(refsAt(t, a, full), "old") {
			t.Fatalf("%d tries, %v", tries, e)
		}
		// One, two, four hours: not at every round.
		for _, h := range []int{1, 2, 4} {
			a.clock.Advance(time.Duration(h)*time.Hour - time.Minute)
			was := tries
			if sweep(t, a); tries != was {
				t.Fatalf("tried before %d hours were over", h)
			}
			a.clock.Advance(2 * time.Minute)
			if sweep(t, a); tries != was+1 {
				t.Fatalf("not tried after %d hours", h)
			}
		}
		a.fake.RefChange = nil
		exec1(t, a, `UPDATE storage_target_repos SET try_at = 0 WHERE full_name = ?`, full)
		sweep(t, a)
		emptied(t, a, full)

		// It stopped between the last change and the record of it.
		n := changes(a)
		again := func() {
			exec1(t, a, `UPDATE storage_target_repos SET emptied_at = 0, try_at = 0 WHERE full_name = ?`, full)
			sweep(t, a)
			if changes(a) != n {
				t.Fatal("changed again")
			}
		}
		again()
		if toDelete(t, f)[full]["emptiedAt"] == nil {
			t.Fatal("not recorded")
		}
		// And somebody put something there before the next look.
		rg(t, a.fake.BareDir(full), "branch", "new", "main")
		again()
		if e := toDelete(t, f)[full]; e["emptiedAt"] != nil || e["reason"] != "changed" {
			t.Fatalf("%v", e)
		}
	})
}

func TestAPermissionAddedLaterDeletesWhatWaits(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, inst := siteFx(t, a)
		all := a.fake.AppPerms
		a.fake.AppPerms = creationOnly()
		var fulls, ids []string
		for _, n := range []string{"Alpha", "Beta", "Gamma"} {
			a.clock.Advance(time.Hour)
			sid, full := aSiteSpace(t, a, f, n)
			fulls, ids = append(fulls, full), append(ids, sid)
		}
		for _, sid := range ids {
			deleteAndPurge(t, a, f, sid, nil)
		}
		// One of them is used by somebody since: it is not the server's to delete.
		rg(t, a.fake.BareDir(fulls[2]), "branch", "new", "main")
		a.fake.AppPerms = all
		deliverGitHub(t, a, a.fake.InstallationEvent("new_permissions_accepted", inst, "adm-b-gh")).want(t, 204, "")
		if n := sweep(t, a); n != 5 {
			t.Fatalf("%d deleted", n)
		}
		l := toDelete(t, f)
		if a.fake.Exists(fulls[0]) || a.fake.Exists(fulls[1]) || !a.fake.Exists(fulls[2]) || len(l) != 1 || l[fulls[2]]["reason"] != "changed" || len(deletedRepos(t, a, f)) != 5 {
			t.Fatalf("%v", l)
		}
	})
}

func TestTheAdministratorsCheckDeletesWhatItMayNow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		all := a.fake.AppPerms
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		a.fake.RefChange = func(string, string, string) int { return 502 }
		deleteAndPurge(t, a, f, sid, nil)
		a.fake.RefChange = nil
		// The check empties nothing itself.
		n := changes(a)
		f.root.do("POST", sitePath+"/check", nil).want(t, 200, "")
		if changes(a) != n || toDelete(t, f)[full] == nil {
			t.Fatal("the check emptied")
		}
		a.fake.AppPerms = all
		a.clock.Advance(2 * time.Minute)
		r := f.root.do("POST", sitePath+"/check", nil).want(t, 200, "")
		if len(r.body["toDelete"].([]any)) != 0 || a.fake.Exists(full) || strings.Contains(r.raw, "administration_missing") {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A branch GitHub protects: said, listed as not emptied, and the content that
// says whose it is stays until the rest is gone.
func TestAProtectedBranchIsReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		rg(t, a.fake.BareDir(full), "branch", "release", "main")
		protect := "refs/heads/release"
		a.fake.RefChange = func(_, _, ref string) int {
			if ref == protect {
				return 422
			}
			return 0
		}
		deleteAndPurge(t, a, f, sid, nil)
		for _, ref := range []string{"refs/heads/release", "refs/heads/main"} {
			if e := toDelete(t, f)[full]; e["emptiedAt"] != nil || e["reason"] != "protected" {
				t.Fatalf("%s: %v", ref, e)
			}
			if !strings.Contains(rgQuiet(a.fake.BareDir(full), "ls-tree", "-r", "--name-only", "main"), "space.yml") {
				t.Fatal("the default branch was emptied before the rest")
			}
			protect = "refs/heads/main"
			due(t, a)
			sweep(t, a)
		}
		protect = "nothing"
		due(t, a)
		sweep(t, a)
		emptied(t, a, full)
	})
}

// Repositories that cannot be deleted do not keep the others waiting.
func TestWhatCannotBeDeletedHoldsUpNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, site, _ := siteFx(t, a)
		a.fake.FailDelete = func(_, n string) int {
			if strings.HasPrefix(n, "stuck") {
				return 500
			}
			return 0
		}
		old := a.clock.Now().Add(-1000 * 24 * time.Hour)
		for i := range 51 {
			name, at := fmt.Sprintf("stuck-%d", i), old
			if i == 50 {
				name, at = "free", old.Add(time.Hour)
			}
			r := a.fake.AddRepo("storage-gh", name, true)
			if err := store.PutTargetRepo(t.Context(), a.st.Q(), store.TargetRepo{TargetID: site, RepoID: r.ID, FullName: "storage-gh/" + name, Role: store.RoleContent, SpaceID: "S" + name, State: store.TargetRepoBehind, Created: at}); err != nil {
				t.Fatal(err)
			}
			exec1(t, a, `UPDATE storage_target_repos SET behind_at = ? WHERE repo_id = ?`, at.UnixMilli(), r.ID)
		}
		sweep(t, a)
		sweep(t, a)
		if a.fake.Exists("storage-gh/free") {
			t.Fatal("the one that can be deleted was never reached")
		}
	})
}

// A space that moved out: after its days, the same.
func TestWhatAMoveLeftBehindIsEmptiedAfterItsDays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := bothFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		n := changes(a)
		if sweep(t, a); changes(a) != n || len(toDelete(t, f)) != 0 {
			t.Fatal("before its days")
		}
		ageBehind(t, a, time.Duration(a.mgr.RecycleDays(t.Context())+1)*24*time.Hour)
		sweep(t, a)
		emptied(t, a, full)
		if m := rg(t, a.fake.BareDir(full), "log", "--format=%s", "main"); m != "PetalBook: the content was removed: space "+sid+" is no longer stored here" {
			t.Fatalf("it says %q", m)
		}
		if e := toDelete(t, f)[full]; e["why"] != "moved_out" || e["emptiedAt"] == nil {
			t.Fatalf("%v", e)
		}
		f.memB.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 200, "")
	})
}

// After the server's data is lost, a repository it emptied is no space.
func TestAnEmptiedRepositoryIsNotRebuilt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		f.memB.upload("/api/spaces/"+sid, addPage(t, f.memB, sid, "P", "x\n"), "a.png", pngBytes).want(t, 201, "")
		waitRemoteFiles(t, a, full+"-assets", ".png")
		deleteAndPurge(t, a, f, sid, nil)
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
			t.Fatalf("while it waits: %v, %v", made, failed)
		}
		exec1(t, a, `DELETE FROM storage_target_repos`)
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
			t.Fatalf("%v, %v", made, failed)
		}
	})
}
