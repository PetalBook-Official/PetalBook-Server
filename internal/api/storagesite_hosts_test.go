package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// secondApp is another GitHub provider of the site on the same GitHub.
func secondApp(t *testing.T, a *acc, f *tenFx) {
	t.Helper()
	f.root.do("POST", "/api/admin/providers", map[string]any{"type": "github", "id": "second", "name": "Second", "baseUrl": a.fake.URL, "appId": "424242", "privateKey": a.fake.KeyPEM(),
		"clientId": a.fake.ClientID, "clientSecret": a.fake.ClientSecret, "webhookSecret": a.fake.WebhookSecret}).want(t, 201, "")
}

func putSiteOf(t *testing.T, f *tenFx, provider string, inst int64) {
	t.Helper()
	f.root.do("PUT", sitePath, map[string]any{"kind": provider, "installation": inst}).want(t, 200, "")
}

// A failed move's copy, taken out of the installation's choice, is not taken for
// gone by an administrator's check: it holds all the space had.
func TestACheckKeepsALeftCopyItDoesNotReach(t *testing.T) {
	for _, check := range []bool{false, true} {
		p := &moveProbe{}
		eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
			f, _, inst := siteFx(t, a)
			a.fake.AppPerms = creationOnly()
			full := "storage-gh/" + siteSlug(t, f) + "-notes"
			sid := mkServerSpace(t, f.memB, "Notes")
			addPage(t, f.memB, sid, "Secret", "secret\n")
			p.at("before-switch", func(context.Context, string) error { return errors.New("stop") })
			moved(t, f.memB, f.admB, sid, "site")
			p.set(nil)
			a.fake.SetInstall(inst, selectNone)
			if check {
				checkSite(t, a, f)
			}
			a.fake.SelectRepo(inst, full)
			a.clock.Advance(time.Hour)
			deleteAndPurge(t, a, f, sid, nil)
			due(t, a)
			sweep(t, a)
			if toDelete(t, f)[full] == nil {
				t.Errorf("checked %v: it is not on the list: %v", check, toDelete(t, f))
			}
			emptied(t, a, full)
			if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
				t.Errorf("checked %v: made %v, failed %v", check, made, failed)
			}
			f.root.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 404, "")
		})
	}
}

// Ids are GitHub's, not an App's: what one App's target has on record of a
// repository holds for the target of another App of the site.
func TestAnotherAppOnTheOrganizationMakesNoPurgedSpaceAgain(t *testing.T) {
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		secondApp(t, a, f)
		sid, _ := aSiteSpace(t, a, f, "Alpha")
		moved(t, f.memB, f.admB, sid, "server")
		a.clock.Advance(time.Hour)
		deleteAndPurge(t, a, f, sid, nil)
		putSiteOf(t, f, "second", a.fake.Install("storage-gh", "all"))
		if made, failed := rebuilt(t, f); len(made) != 0 || len(failed) != 0 {
			t.Fatalf("made %v, failed %v", made, failed)
		}
		f.root.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 404, "")
	})
}

func TestTheSweepLeavesTheRepositoriesOfASpaceAtAnotherApp(t *testing.T) {
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		secondApp(t, a, f)
		sid, full := aSiteSpace(t, a, f, "Alpha")
		moved(t, f.memB, f.admB, sid, "server")
		a.clock.Advance(time.Hour)
		deleteAndPurge(t, a, f, sid, nil)
		// The space is made again at the other App: what the first has on record is set aside for that.
		exec1(t, a, `UPDATE storage_target_repos SET state = 'used', space_id = ? WHERE state = 'behind'`, sid)
		putSiteOf(t, f, "second", a.fake.Install("storage-gh", "all"))
		if made, _ := rebuilt(t, f); len(made) != 1 {
			t.Fatalf("made %v", made)
		}
		a.fake.AppPerms = withAdministration()
		a.fake.RenameAccount("storage-gh", "newname-gh")
		exec1(t, a, `UPDATE storage_target_repos SET state = 'behind', behind_at = 1 WHERE target_id = (SELECT id FROM storage_targets WHERE provider_id = 'github')`)
		for range 3 {
			if n := sweep(t, a); n != 0 {
				t.Errorf("%d deleted", n)
			}
			due(t, a)
		}
		full = strings.Replace(full, "storage-gh", "newname-gh", 1)
		if !a.fake.Exists(full) || !a.fake.Exists(full+"-assets") {
			t.Fatal("a living space's repository was deleted")
		}
	})
}

// The App is off the old organization: GitHub cannot be asked, and the list says so.
func TestWhatWaitsWhereTheAppIsNotInstalledSaysSo(t *testing.T) {
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, inst := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		_, full := stuckAt(t, a, f, "Alpha")
		second := siteInstall(t, a, "second-gh")
		putSite(f.root, second).want(t, 200, "")
		a.fake.DeleteRepo(full)
		a.fake.DeleteRepo(full + "-assets")
		a.fake.Uninstall(inst, "storage-gh-owner")
		look := func() {
			t.Helper()
			due(t, a)
			sweep(t, a)
			for _, n := range []string{full, full + "-assets"} {
				if w := toDelete(t, f)[n]; w == nil || w["reason"] != "not_installed" {
					t.Fatalf("%s: %v", n, w)
				}
			}
		}
		look() // GitHub says it
		for _, e := range a.fake.Events() {
			deliverGitHub(t, a, e)
		}
		look() // the target knows it
		// Installed there again is not enough: the old target is still at the installation that is gone.
		again := a.fake.Install("storage-gh", "all")
		for _, e := range a.fake.Events() {
			deliverGitHub(t, a, e)
		}
		look()
		// Set once more as the site's target it is asked, and GitHub can say that they are gone. Then the
		// other organization can be the target again.
		a.clock.Advance(time.Minute)
		putSite(f.root, again).want(t, 200, "")
		due(t, a)
		sweep(t, a)
		if l := toDelete(t, f); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		a.clock.Advance(time.Minute)
		putSite(f.root, second).want(t, 200, "")
		due(t, a)
		sweep(t, a)
		g := f.root.do("GET", sitePath, nil).want(t, 200, "")
		if tg := targetOf(t, g); tg["owner"] != "second-gh" || tg["state"] != "ok" || len(toDelete(t, f)) != 0 {
			t.Fatalf("%s", g.raw)
		}
	})
}

func TestARebuildFollowsARenamedOrganization(t *testing.T) {
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		sid, _ := aSiteSpace(t, a, f, "Alpha")
		forget(t, a, f, sid)
		a.fake.RenameAccount("storage-gh", "newname-gh")
		if made, failed := rebuilt(t, f); made[sid] == nil || len(failed) != 0 {
			t.Fatalf("made %v, failed %v", made, failed)
		}
		if g := targetOf(t, f.root.do("GET", sitePath, nil).want(t, 200, "")); g["owner"] != "newname-gh" {
			t.Fatalf("%v", g)
		}
		// It is not taken for a new space that has to go to a repository of its own.
		if sp, err := store.GetAdminSpace(t.Context(), a.st.Q(), store.AllTenants(), sid); err != nil || !sp.PolicyFacts().Exempt {
			t.Fatalf("%+v %v", sp, err)
		}
	})
}

// The login may be anything; an installation on another account is not the target's.
func TestARebuildRefusesAnotherAccount(t *testing.T) {
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		sid, _ := aSiteSpace(t, a, f, "Alpha")
		forget(t, a, f, sid)
		exec1(t, a, `UPDATE storage_targets SET namespace_id = '1' WHERE in_use = 1 AND owner = 'site'`)
		c := f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "rebuild_site"}).want(t, 200, "")
		id := f.root.do("POST", sitePath+"/rebuild", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if j := waitJob(t, f.root, id); j["state"] != "failed" {
			t.Fatalf("%v", j)
		}
		f.root.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 404, "")
	})
}
