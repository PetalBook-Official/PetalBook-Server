package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp/githubapptest"
)

// What is recorded of a repository at the site is held by ids, the account's,
// the repository's and the space's, whatever happens to names, installations and
// moves; and what was purged is never made a space again.

// stuckAt is a purged space's repository that could not be emptied yet: it waits
// with all it had.
func stuckAt(t *testing.T, a *acc, f *tenFx, name string) (sid, full string) {
	t.Helper()
	sid, full = aSiteSpace(t, a, f, name)
	a.fake.RefChange = func(string, string, string) int { return 502 }
	deleteAndPurge(t, a, f, sid, nil)
	a.fake.RefChange = nil
	if e := toDelete(t, f)[full]; e == nil || e["emptiedAt"] != nil {
		t.Fatalf("%v", e)
	}
	return sid, full
}

func withAdministration() map[string]string {
	p := creationOnly()
	p["administration"] = "write"
	return p
}

func goneRows(t *testing.T, a *acc, f *tenFx) int {
	t.Helper()
	a.auth.FlushAudit(t.Context())
	return len(f.root.audit(t, "space_repo_gone"))
}

func checkSite(t *testing.T, a *acc, f *tenFx) result {
	t.Helper()
	a.clock.Advance(2 * time.Minute)
	return f.root.do("POST", sitePath+"/check", nil).want(t, 200, "")
}

func TestARenamedOrganizationIsStillTheSites(t *testing.T) {
	t.Parallel()
	for _, admin := range []bool{false, true} {
		for _, checked := range []bool{false, true} {
			eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
				f, _, _ := siteFx(t, a)
				a.fake.AppPerms = creationOnly()
				_, alpha := stuckAt(t, a, f, "Alpha")
				a.clock.Advance(time.Hour)
				later, beta := aSiteSpace(t, a, f, "Beta")
				a.fake.RenameAccount("storage-gh", "newname-gh")
				alpha, beta = strings.Replace(alpha, "storage-gh", "newname-gh", 1), strings.Replace(beta, "storage-gh", "newname-gh", 1)
				if admin {
					a.fake.AppPerms = withAdministration()
				}
				if checked {
					checkSite(t, a, f)
					if !admin && toDelete(t, f)[alpha] == nil {
						t.Fatalf("after the check: %v", toDelete(t, f))
					}
				}
				deleteAndPurge(t, a, f, later, nil)
				due(t, a)
				sweep(t, a)
				l := toDelete(t, f)
				for _, full := range []string{alpha, beta} {
					if admin {
						if a.fake.Exists(full) || len(l) != 0 {
							t.Fatalf("%s is there: %v", full, l)
						}
						continue
					}
					if emptied(t, a, full); l[full] == nil || l[full]["emptiedAt"] == nil {
						t.Fatalf("%v", l)
					}
				}
				if n := f.countOf(`SELECT COUNT(*) FROM storage_target_repos WHERE state = 'released'`); n != 0 {
					t.Fatalf("%d were let go", n)
				}
			})
		}
	}
}

func TestARenamedRepositoryIsKnownByItsID(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		_, full := stuckAt(t, a, f, "Alpha")
		id := a.fake.RepoByName(full).ID
		a.fake.RenameRepo(full, "storage-gh/old-notes")
		a.clock.Advance(time.Hour)
		live, _ := aSiteSpace(t, a, f, "Alpha")
		before := refsAt(t, a, full)
		if e := toDelete(t, f)[full]; e["repositoryId"] != float64(id) || a.fake.RepoByName(full).ID == id {
			t.Fatalf("%v", e)
		}
		due(t, a)
		sweep(t, a)
		emptied(t, a, "storage-gh/old-notes")
		l := toDelete(t, f)
		e := l["storage-gh/old-notes"]
		if l[full] != nil || e == nil || e["emptiedAt"] == nil || e["repositoryId"] != float64(id) || !strings.HasSuffix(e["url"].(string), "/storage-gh/old-notes") {
			t.Fatalf("%v", l)
		}
		if refsAt(t, a, full) != before {
			t.Fatal("the living space's repository was touched")
		}
		f.memB.do("GET", "/api/spaces/"+live+"/pages", nil).want(t, 200, "")
	})
}

// With an installation on chosen repositories nobody can tell a repository that
// is gone from one taken out of the choice, and that one has its content.
func TestContentOutOfReachStaysOnTheList(t *testing.T) {
	t.Parallel()
	for _, perms := range []map[string]string{creationOnly(), withAdministration()} {
		eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
			f, _, inst := siteFx(t, a)
			a.fake.AppPerms = creationOnly()
			_, full := stuckAt(t, a, f, "Alpha")
			later, beta := aSiteSpace(t, a, f, "Beta")
			a.fake.AppPerms = perms
			a.fake.SetInstall(inst, selectNone)
			deleteAndPurge(t, a, f, later, nil)
			checkSite(t, a, f)
			for _, full := range []string{full, beta} {
				if e := toDelete(t, f)[full]; e == nil || e["reason"] != "unreachable" || e["emptiedAt"] != nil {
					t.Fatalf("%s: %v", full, e)
				}
				a.fake.SelectRepo(inst, full)
			}
			if made, _ := rebuilt(t, f); len(made) != 0 || len(deletedRepos(t, a, f)) != 0 {
				t.Fatalf("made %v", made)
			}
			// One that was emptied goes when an administrator looks.
			due(t, a)
			sweep(t, a)
			a.fake.SetInstall(inst, func(in *githubapptest.Install) { in.Repos = map[int64]bool{} })
			exec1(t, a, `UPDATE storage_target_repos SET emptied_at = 1 WHERE state = 'waiting'`)
			if r := checkSite(t, a, f); len(r.body["toDelete"].([]any)) != 0 {
				t.Fatalf("%s", r.raw)
			}
		})
	}
}

// reinstall takes the App off the organisation and puts it on again.
func reinstall(t *testing.T, a *acc, f *tenFx, inst int64) result {
	t.Helper()
	a.fake.Uninstall(inst, "storage-gh-owner")
	for _, e := range a.fake.Events() {
		deliverGitHub(t, a, e).want(t, 204, "")
	}
	return putSite(f.root, a.fake.Install("storage-gh", "all")).want(t, 200, "")
}

func TestTheTargetGoesOnWhenTheAppIsInstalledAgain(t *testing.T) {
	t.Parallel()
	for _, admin := range []bool{false, true} {
		eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
			f, first, inst := siteFx(t, a)
			a.fake.AppPerms = creationOnly()
			_, full := stuckAt(t, a, f, "Alpha")
			live, _ := aSiteSpace(t, a, f, "Living")
			if admin {
				a.fake.AppPerms = withAdministration()
			}
			g := reinstall(t, a, f, inst)
			if tg := targetOf(t, g); tg["id"] != first || tg["installation"] == float64(inst) || len(g.body["old"].([]any)) != 0 {
				t.Fatalf("%s", g.raw)
			}
			if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
				t.Fatalf("made %v, failed %v", made, failed)
			}
			sweep(t, a) // due at once
			if admin {
				if a.fake.Exists(full) || len(toDelete(t, f)) != 0 {
					t.Fatalf("%v", toDelete(t, f))
				}
			} else {
				emptied(t, a, full)
				a.fake.DeleteRepo(full)
				a.fake.DeleteRepo(full + "-assets")
				if r := checkSite(t, a, f); len(r.body["toDelete"].([]any)) != 0 {
					t.Fatalf("%s", r.raw)
				}
			}
			// The living space goes on through the new installation.
			eventually(t, "the living space to be written to again", func() bool {
				return f.memB.do("POST", "/api/spaces/"+live+"/pages", map[string]any{"meta": map[string]any{"title": "After"}, "body": "x\n"}).code == 201
			})
			if n := f.countOf(`SELECT COUNT(*) FROM remotes WHERE space_id = '` + live + `' AND installation_id = ` + "(SELECT installation_id FROM storage_targets WHERE in_use = 1 AND owner = 'site')"); n != 2 {
				t.Fatalf("%d of its remotes follow", n)
			}
		})
	}
}

// The same when another organisation was the target meanwhile.
func TestTheTargetGoesOnWhenItsOrganizationIsSetAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, first, inst := siteFx(t, a)
		mkAtSite(f.memB, "Alpha").want(t, 201, "")
		second := targetOf(t, putSite(f.root, siteInstall(t, a, "second-gh")).want(t, 200, ""))["id"]
		if g := putSite(f.root, inst).want(t, 200, ""); second == first || targetOf(t, g)["id"] != first || targetOf(t, g)["spaces"] != float64(1) || len(g.body["old"].([]any)) != 0 {
			t.Fatalf("%s", g.raw)
		}
	})
}

func TestWhatAMoveLeftIsNotRebuiltAfterTheAppIsInstalledAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, inst := siteFx(t, a)
		sid, _ := aSiteSpace(t, a, f, "Alpha")
		moved(t, f.memB, f.admB, sid, "server")
		a.clock.Advance(time.Hour)
		deleteAndPurge(t, a, f, sid, nil)
		reinstall(t, a, f, inst)
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}

// A repository somebody took away with its content is off the list, and the log
// says that the server did not empty it.
func TestARepositoryThatIsGoneBeforeItWasEmptiedIsLogged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		_, full := stuckAt(t, a, f, "Alpha")
		a.fake.AddOrg("other-gh", "mem-b-gh")
		a.fake.RenameRepo(full, "other-gh/kept")
		before := refsAt(t, a, "other-gh/kept")
		due(t, a)
		sweep(t, a) // the attachments' are emptied, and stay
		if l := toDelete(t, f); len(l) != 1 || l[full] != nil || goneRows(t, a, f) != 1 || refsAt(t, a, "other-gh/kept") != before {
			t.Fatalf("%v; %d", l, goneRows(t, a, f))
		}
		a.fake.DeleteRepo(full + "-assets")
		due(t, a)
		if sweep(t, a); len(toDelete(t, f)) != 0 || goneRows(t, a, f) != 1 {
			t.Fatalf("%d", goneRows(t, a, f))
		}
	})
}

func TestARefusedCommitLeavesTheRepositoryWhole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		sid, full := aSiteSpace(t, a, f, "Alpha")
		rg(t, a.fake.BareDir(full), "branch", "old", "main")
		rg(t, a.fake.BareDir(full), "tag", "v1", "main")
		before := refsAt(t, a, full)
		a.fake.RefChange = func(method, _, _ string) int {
			if method == "POST" {
				return 422
			}
			return 0
		}
		deleteAndPurge(t, a, f, sid, nil)
		if e := toDelete(t, f)[full]; refsAt(t, a, full) != before || e["reason"] != "unavailable" || e["emptiedAt"] != nil {
			t.Fatalf("%v, it has %s", e, refsAt(t, a, full))
		}
	})
}

// A move that failed may have copied the whole space: its purge sees to the
// copy, and no rebuild takes it for a space.
func TestTheCopyAFailedMoveLeftGoesWithTheSpace(t *testing.T) {
	t.Parallel()
	for _, admin := range []bool{false, true} {
		p := &moveProbe{}
		eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
			f, _, _ := siteFx(t, a)
			a.fake.AppPerms = creationOnly()
			full := "storage-gh/" + siteSlug(t, f) + "-notes"
			sid := mkServerSpace(t, f.memB, "Notes")
			addPage(t, f.memB, sid, "Secret", "secret\n")
			p.at("before-switch", func(context.Context, string) error { return errors.New("stop") })
			if j := moved(t, f.memB, f.admB, sid, "site"); j["state"] == "done" {
				t.Fatalf("%v", j)
			}
			p.set(nil)
			if !strings.Contains(remoteFiles(t, a, full), ".md") {
				t.Fatal("the move copied nothing")
			}
			// While the space is here the copy is reported, and touched by nothing.
			before := refsAt(t, a, full)
			due(t, a)
			sweep(t, a)
			if made, failed := rebuilt(t, f); len(made) != 0 || failed[full] != "leftover" || refsAt(t, a, full) != before {
				t.Fatalf("made %v, failed %v", made, failed)
			}
			if admin {
				a.fake.AppPerms = withAdministration()
			}
			a.clock.Advance(time.Hour)
			deleteAndPurge(t, a, f, sid, nil)
			if admin {
				if a.fake.Exists(full) || len(toDelete(t, f)) != 0 {
					t.Fatalf("%v", toDelete(t, f))
				}
			} else {
				emptied(t, a, full)
				if e := toDelete(t, f)[full]; e == nil || e["space"] != sid || e["why"] != "purged" || e["emptiedAt"] == nil {
					t.Fatalf("%v", e)
				}
			}
			if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
				t.Fatalf("made %v, failed %v", made, failed)
			}
		})
	}
}

func TestWhatAFailedCreationLeftIsReportedAndNotRebuilt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		sid, full := aSiteSpace(t, a, f, "Alpha")
		// As a creation leaves it that fails after its first push.
		exec1(t, a, `UPDATE storage_target_repos SET state = 'left', space_id = '' WHERE space_id = ?`, sid)
		forget(t, a, f, sid)
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 1 || failed[full] != "leftover" {
			t.Fatalf("made %v, failed %v", made, failed)
		}
	})
}

// A leftover of a move says whose it is: another space that took its attachment
// repository would lose it to that space in a rebuild.
func TestALeftoverOfAMoveIsOnlyForThatSpace(t *testing.T) {
	t.Parallel()
	for _, again := range []bool{false, true} {
		p := &moveProbe{}
		eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
			f, _, _ := bothFx(t, a)
			a.fake.AppPerms = creationOnly()
			full := "storage-gh/" + siteSlug(t, f) + "-notes"
			s := mkAtTarget(f.memB, "Notes").want(t, 201, "").body["id"].(string)
			p.at("created", func(context.Context, string) error { return errors.New("stop") })
			moved(t, f.memB, f.admB, s, "site")
			p.set(nil)
			ids := []int64{a.fake.RepoByName(full).ID, a.fake.RepoByName(full + "-assets").ID}
			a.clock.Advance(2 * time.Hour)
			follows := func(sid string) int {
				n := 0
				for _, id := range ids {
					rows, err := a.st.Q().Query(t.Context(), `SELECT 1 FROM remotes WHERE space_id = ? AND repo_id = ?`, sid, id)
					if err != nil {
						t.Fatal(err)
					}
					for rows.Next() {
						n++
					}
					rows.Close()
				}
				return n
			}
			other := mkAtSite(f.memB, "Notes").want(t, 201, "").body["id"].(string)
			if n := follows(other); n != 0 {
				t.Fatalf("another space took %d of them", n)
			}
			if again {
				if j := moved(t, f.memB, f.admB, s, "site"); j["state"] != "done" || follows(s) != 2 {
					t.Fatalf("the same move again: %v, %d", j["state"], follows(s))
				}
			}
		})
	}
}

// A space purged while the rebuild reads its repository stays purged.
func TestASpacePurgedDuringTheRebuildStaysPurged(t *testing.T) {
	t.Parallel()
	for _, admin := range []bool{false, true} {
		eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
			f, _, _ := siteFx(t, a)
			a.fake.AppPerms = creationOnly()
			if admin {
				a.fake.AppPerms = withAdministration()
			}
			sid, _ := aSiteSpace(t, a, f, "Alpha")
			item := f.root.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string)
			tok := confirmFor(t, f.root, "purge", "items", item)
			in, out := make(chan bool), make(chan bool)
			first := true
			a.fake.FailContents = func(string, string) int {
				if first {
					first = false
					in <- true
					<-out
				}
				return 0
			}
			go func() {
				defer close(out)
				<-in
				f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil)
				for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && f.countOf(`SELECT COUNT(*) FROM recycle_items WHERE id = '`+item+`'`) != 0; {
					time.Sleep(20 * time.Millisecond)
				}
			}()
			made, _ := rebuilt(t, f)
			waitPurges(t, a)
			if n := f.countOf(`SELECT COUNT(*) FROM recycle_items WHERE id = '` + item + `'`); n != 0 || len(made) != 0 {
				t.Fatalf("made %v, %d in the bin", made, n)
			}
			f.root.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 404, "")
		})
	}
}
