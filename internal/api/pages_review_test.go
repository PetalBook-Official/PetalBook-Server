package api_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

// Review of the GitHub Pages part (5.11, part B): what a push may touch, what
// survives deletion, whose credential does it, and the limits.

// ghOrgSetup is pagesSetup with the repository in an organisation the person's own connection reaches and the
// App's installation is not claimed on this server: the credentials are people's.
func ghOrgSetup(t *testing.T, a *acc) *pagesEnv {
	t.Helper()
	admin, member := ghSetup(t, a)
	a.fake.AddRepo("kazuhahub", "site", false)
	a.fake.SeedPagesRepo("kazuhahub/site", false)
	sid := member.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
	return &pagesEnv{a: a, admin: admin, owner: member, sid: sid, repo: "kazuhahub/site", branch: "gh-pages"}
}

func (e *pagesEnv) userTarget() map[string]any { return e.target(map[string]any{"via": "user"}) }

// coOwner makes another person, with their own GitHub account in the organisation, an owner of the space.
func (e *pagesEnv) coOwner(t *testing.T, name, gh string) *client {
	t.Helper()
	c := e.a.addUser(name, pw, "member")
	e.a.fake.AddUser(gh)
	e.a.fake.AddMember("kazuhahub", gh)
	connectGitHub(t, e.a, c, gh)
	e.owner.do("POST", "/api/spaces/"+e.sid+"/members", map[string]any{"username": name, "role": "owner"}).want(t, 201, "")
	return c
}

func (e *pagesEnv) takeDown(t *testing.T) {
	t.Helper()
	e.admin.do("POST", "/api/admin/spaces/"+e.sid+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
}

func (e *pagesEnv) notPublished(t *testing.T) []any {
	t.Helper()
	g := e.gh(t)
	l, _ := g["notPublished"].([]any)
	return l
}

func TestRecyclingASpaceRemovesItsFilesAndRestoringItDoesNotPublishAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		item := e.admin.do("DELETE", "/api/admin/spaces/"+e.sid, nil).want(t, 200, "").body["id"].(string)
		a.h.SweepPages()
		eventually(t, "the removal at recycle time", func() bool { return e.files()["welcome/index.html"] == nil })
		if e.files()["index.html"] != nil {
			t.Error("a binned space still publishes its home page")
		}
		e.admin.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
		a.h.WaitPublic()
		time.Sleep(100 * time.Millisecond)
		if e.files()["welcome/index.html"] != nil || e.publishing(t)["githubPages"] != nil {
			t.Error("a restored space published again by itself")
		}
	})
}

func TestAPurgedSpaceStillGetsItsFilesRemoved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		// GitHub is down when the space goes, and the space is purged while it is.
		a.fake.GitData().FailAlways("tree", 500)
		item := e.admin.do("DELETE", "/api/admin/spaces/"+e.sid, nil).want(t, 200, "").body["id"].(string)
		a.h.SweepPages()
		tok := confirmFor(t, e.admin, "purge", "items", item)
		e.admin.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		if e.files()["welcome/index.html"] == nil {
			t.Fatal("the files went while GitHub was down")
		}
		a.fake.GitData().FailAlways("tree", 0)
		a.clock.Advance(3 * time.Hour)
		a.h.SweepPages()
		eventually(t, "the removal after the purge", func() bool { return e.files()["welcome/index.html"] == nil })
	})
}

func TestDeletingTheAccountOfTheOnlyOwnerRemovesTheFiles(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		tang := mustUserID(t, a, "tang")
		e.admin.do("DELETE", "/api/users/"+tang, map[string]any{}).want(t, 200, "")
		a.h.SweepPages()
		eventually(t, "the removal after the account went", func() bool { return e.files()["welcome/index.html"] == nil })
	})
}

func TestRemovalGoesThroughAnotherOwnerWhenTheSaverLeavesTheSpaceAndAReSaveHandsOver(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := ghOrgSetup(t, a)
		omar := e.coOwner(t, "omar", "omar-gh")
		e.enable(t, e.userTarget())
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		tang, omarID := mustUserID(t, a, "tang"), mustUserID(t, a, "omar")
		// The saver is the one who saved.
		if row, _ := store.GetPublish(context.Background(), a.st.Q(), e.sid); row.Github.User != tang {
			t.Fatalf("saved by %q", row.Github.User)
		}
		// A save of the same target by another owner hands it over: it is checked with their credential, and is theirs.
		omar.do("PUT", "/api/spaces/"+e.sid+"/publishing", e.section(e.userTarget(), nil)).want(t, 200, "")
		if row, _ := store.GetPublish(context.Background(), a.st.Q(), e.sid); row.Github.User != omarID {
			t.Fatalf("a re-save did not hand the target over: %q", row.Github.User)
		}
		// The saver leaves; another person's connection still removes.
		omar.do("PUT", "/api/spaces/"+e.sid+"/publishing", e.section(e.userTarget(), nil)).want(t, 200, "")
		omar.do("DELETE", "/api/spaces/"+e.sid+"/members/"+tang, nil).want(t, 204, "")
		e.takeDown(t)
		eventually(t, "the removal", func() bool { return e.files()["welcome/index.html"] == nil })
	})
	t.Run("the saver is gone and the first connection is not the one", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
			e := ghOrgSetup(t, a)
			omar := e.coOwner(t, "omar", "omar-gh")
			_ = omar
			e.enable(t, e.userTarget())
			e.publish(t, "Welcome", "words")
			eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
			tang := mustUserID(t, a, "tang")
			omar.do("DELETE", "/api/spaces/"+e.sid+"/members/"+tang, nil).want(t, 204, "")
			e.takeDown(t)
			eventually(t, "the removal by the other owner", func() bool { return e.files()["welcome/index.html"] == nil })
		})
	})
}

func TestChangingTheTargetNeverWaitsForTheOldOneAndTheOwnersAreToldOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(func(o *api.Options) { o.PagesBackoff = func(int) time.Duration { return time.Hour } }), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		a.fake.AddRepo("tang-gh", "site2", false)
		a.fake.SeedPagesRepo("tang-gh/site2", false)
		e.enable(t, e.target(nil))
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		a.fake.GitData().FailRepo("tang-gh", "site", 500)
		e.put(t, e.target(map[string]any{"repository": "tang-gh/site2"}), nil).want(t, 200, "")
		eventually(t, "the new target to be published to", func() bool {
			return a.fake.GitData().Files("tang-gh", "site2", "gh-pages")["welcome/index.html"] != nil
		})
		notes := func() int {
			n := e.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "")
			items, _ := n.body["items"].([]any)
			return len(items)
		}
		eventually(t, "the owners to be told what remains", func() bool { return notes() == 1 })
		// The sweep respects the backoff, and tells nobody twice.
		onOld := func() int {
			n := 0
			for _, l := range a.fake.GitData().Log() {
				if strings.Contains(l, "/repos/tang-gh/site/") {
					n++
				}
			}
			return n
		}
		eventually(t, "the new target to settle", func() bool { return e.gh(t)["state"] == "idle" })
		before := onOld()
		a.h.SweepPages()
		a.h.SweepPages()
		if after := onOld(); after != before {
			t.Errorf("the sweep asked GitHub again before the backoff ended (%d, %d)", before, after)
		}
		if notes() != 1 {
			t.Errorf("told %d times", notes())
		}
		a.fake.GitData().FailRepo("tang-gh", "site", 0)
		a.clock.Advance(2 * time.Hour)
		a.h.SweepPages()
		eventually(t, "the old files to go", func() bool { return a.fake.GitData().Files("tang-gh", "site", "gh-pages")["welcome/index.html"] == nil })
	})
}

func TestACollaboratorEditingTheBranchDeletesNothingExtra(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		keep := e.publish(t, "Keep", "kept")
		gone := e.publish(t, "Gone", "going")
		eventually(t, "the push", func() bool { return e.files()["gone/index.html"] != nil })
		if e.files()[".petalbook-pages.json"] != nil {
			t.Error("the server wrote a manifest into the branch")
		}
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{"hand.html": []byte("mine"), ".petalbook-pages.json": []byte(`{"version":1,"files":["hand.html","keep/index.html"]}`)}, nil, "by hand")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+gone+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the unpublished page to go", func() bool { return e.files()["gone/index.html"] == nil })
		if string(e.files()["hand.html"]) != "mine" || e.files()["keep/index.html"] == nil {
			t.Fatalf("a forged manifest made the server delete: %v", fileNames(e.files()))
		}
		_ = keep
	})
}

func TestFilesThatAreNotTheServersAreNeverOverwrittenAndAreReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{"index.html": []byte("their home"), "CNAME": []byte("theirs.example.com\n"), "foo/index.html": []byte("their foo")}, nil, "theirs")
		e.enable(t, e.target(map[string]any{"domain": "docs.example.com"}))
		e.publish(t, "Foo", "our foo")
		eventually(t, "the push", func() bool { _, ok := e.files()[".nojekyll"]; return ok })
		eventually(t, "the page to be reported", func() bool { return len(e.notPublished(t)) >= 2 })
		files := e.files()
		for p, want := range map[string]string{"index.html": "their home", "CNAME": "theirs.example.com\n", "foo/index.html": "their foo"} {
			if string(files[p]) != want {
				t.Errorf("%s was overwritten: %q", p, files[p])
			}
		}
		seen := map[string]bool{}
		for _, it := range e.notPublished(t) {
			m := it.(map[string]any)
			seen[m["path"].(string)] = true
			if m["reason"] != "taken" {
				t.Errorf("%v", m)
			}
		}
		for _, p := range []string{"index.html", "CNAME", "foo/index.html"} {
			if !seen[p] {
				t.Errorf("%s is not reported: %v", p, seen)
			}
		}
		for _, it := range e.notPublished(t) {
			if m := it.(map[string]any); m["path"] == "foo/index.html" && m["title"] != "Foo" {
				t.Errorf("the page is not named: %v", m)
			}
		}
	})
}

func TestAFileTheServerWroteAndSomeoneChangedIsLeftAndReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{"welcome/index.html": []byte("edited by a collaborator")}, nil, "edit")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the push", func() bool { return e.gh(t)["state"] == "idle" })
		if string(e.files()["welcome/index.html"]) != "edited by a collaborator" {
			t.Fatalf("a changed file was deleted: %q", e.files()["welcome/index.html"])
		}
	})
}

func TestOneRepositoryAndBranchBelongToOneSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		other := e.owner.do("POST", "/api/spaces", map[string]any{"name": "Other"}).want(t, 201, "").body["id"].(string)
		put := func(g map[string]any) result {
			return e.owner.do("PUT", "/api/spaces/"+other+"/publishing", e.section(g, nil))
		}
		put(e.target(nil)).want(t, 409, "target_taken")
		put(e.target(map[string]any{"repository": "TANG-GH/Site"})).want(t, 409, "target_taken")
		// Another branch of it is another target.
		put(e.target(map[string]any{"branch": "docs"})).want(t, 200, "")
		// Letting go frees it.
		e.put(t, nil, nil).want(t, 200, "")
		put(e.target(nil)).want(t, 200, "")
	})
}

func TestSizeNeverBlocksARemovalAndWhatDoesNotFitIsLeftOutAndSaid(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(func(o *api.Options) { o.PagesMaxFile = 3000 }), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		pa := mkPage(t, e.owner, e.sid, "Alpha", "see it", nil)
		pb := mkPage(t, e.owner, e.sid, "Beta", "small", nil)
		up := uploadAsset(t, e.owner, e.sid, pa, "huge.bin", []byte(strings.Repeat("0123456789", 400))) // 4000 bytes
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+pa, nil).want(t, 200, "")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pa, map[string]any{"meta": pg.body["meta"], "body": "see [it](" + up + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
		for _, id := range []string{pa, pb} {
			e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		}
		a.h.WaitPublic()
		eventually(t, "both pages "+fmt.Sprint(e.gh(t)), func() bool { return e.files()["alpha/index.html"] != nil && e.files()["beta/index.html"] != nil })
		for p := range e.files() {
			if strings.Contains(p, "huge") {
				t.Errorf("a file over the limit was pushed: %s", p)
			}
		}
		var big []any
		for _, it := range e.notPublished(t) {
			if it.(map[string]any)["reason"] == "too_large" {
				big = append(big, it)
			}
		}
		if len(big) != 1 {
			t.Errorf("the file left out is not reported: %v", e.notPublished(t))
		}
		// Beta is unpublished while Alpha still has what is too large: Beta goes.
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pb+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "Beta to be removed", func() bool { return e.files()["beta/index.html"] == nil })
		// A request for a push answers at once, however large.
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
	})
	t.Run("a site over the total", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pagesOpts(func(o *api.Options) { o.PagesMaxBytes = 6000 }), func(t *testing.T, a *acc) {
			e := pagesSetup(t, a, true)
			e.enable(t, e.target(nil))
			big := mkPage(t, e.owner, e.sid, "Big", strings.Repeat("word ", 2000), nil)
			small := mkPage(t, e.owner, e.sid, "Small", "tiny", nil)
			for _, id := range []string{small, big} {
				e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
			}
			a.h.WaitPublic()
			e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
			eventually(t, "the rest to be pushed", func() bool { return e.files()["small/index.html"] != nil })
			if e.files()["big/index.html"] != nil {
				t.Error("what does not fit was pushed")
			}
			if len(e.notPublished(t)) == 0 {
				t.Error("what was left out is not said")
			}
			// And removal still goes.
			e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+small+"/publish", map[string]any{"publish": false}).want(t, 200, "")
			a.h.WaitPublic()
			eventually(t, "the removal", func() bool { return e.files()["small/index.html"] == nil })
		})
	})
}

func TestAtMostTwoPushesRunAtOnceOnTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		type sp struct{ sid, repo string }
		var spaces []sp
		spaces = append(spaces, sp{e.sid, "site"})
		for _, n := range []string{"two", "three"} {
			a.fake.AddRepo("tang-gh", n, false)
			a.fake.SeedPagesRepo("tang-gh/"+n, false)
			sid := e.owner.do("POST", "/api/spaces", map[string]any{"name": n}).want(t, 201, "").body["id"].(string)
			spaces = append(spaces, sp{sid, n})
		}
		for _, s := range spaces {
			e.owner.do("PUT", "/api/spaces/"+s.sid+"/publishing", e.section(e.target(map[string]any{"repository": "tang-gh/" + s.repo}), nil)).want(t, 200, "")
		}
		eventually(t, "the first pushes", func() bool {
			for _, s := range spaces {
				if len(a.fake.GitData().Commits("tang-gh", s.repo, "gh-pages")) == 0 {
					return false
				}
			}
			return true
		})
		a.h.WaitPublic()
		var inflight, peak atomic.Int32
		release := make(chan struct{})
		var mu sync.Mutex
		a.fake.GitData().BeforeRefEach = func(owner, name string) {
			n := inflight.Add(1)
			mu.Lock()
			if n > peak.Load() {
				peak.Store(n)
			}
			mu.Unlock()
			<-release
			inflight.Add(-1)
		}
		for i, s := range spaces {
			id := mkPage(t, e.owner, s.sid, "Page", "text"+string(rune('a'+i)), nil)
			e.owner.do("PUT", "/api/spaces/"+s.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		}
		eventually(t, "two pushes to be under way", func() bool { return inflight.Load() == 2 })
		time.Sleep(200 * time.Millisecond)
		if peak.Load() != 2 {
			t.Errorf("%d pushes at once", peak.Load())
		}
		close(release)
		a.h.WaitPublic()
		eventually(t, "all three", func() bool {
			for _, s := range spaces {
				if a.fake.GitData().Files("tang-gh", s.repo, "gh-pages")["page/index.html"] == nil {
					return false
				}
			}
			return true
		})
	})
}

func TestAPageSlugMayNotBeAFileOfTheBranch(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := mkPage(t, e.owner, e.sid, "Welcome", "words", nil)
		for _, slug := range []string{".github", ".git", ".nojekyll", ".well-known"} {
			e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true, "slug": slug}).want(t, 400, "invalid")
		}
	})
}

// Why a person's own connection cannot be used says what is wrong with the
// repository, and a token GitHub dropped is renewed first.
func TestATargetReachedByAPersonSaysWhatIsWrongWithIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		a.fake.AddUser("stranger")
		a.fake.AddRepo("stranger", "theirs", false)
		a.fake.SeedPagesRepo("stranger/theirs", false)
		for repo, reason := range map[string]string{"tang-gh/typo": "not_found", "stranger/theirs": "no_push"} {
			a.fake.DropAccess(a.fake.AccessTokenOf("tang-gh"))
			r := e.put(t, e.target(map[string]any{"via": "user", "repository": repo}), nil).want(t, 409, "target_unreachable")
			if r.body["reason"] != reason {
				t.Errorf("%s: %s", repo, r.raw)
			}
		}
		a.fake.DropAccess(a.fake.AccessTokenOf("tang-gh"))
		e.put(t, e.userTarget(), nil).want(t, 200, "")
	})
}
