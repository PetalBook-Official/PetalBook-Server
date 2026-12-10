package api_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

// Review, round 2: whose installation may be used, what a restore must not do, a deleted person's
// credential for a removal, and what the record says.

func (e *pagesEnv) count(t *testing.T, q string) int {
	t.Helper()
	var n int
	if err := e.a.st.Q().QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAnInstallationOfAnotherOwnerIsNeverUsedForAPush(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		bob := a.addUser("bob", pw, "member")
		a.fake.AddUser("bob-gh")
		connectGitHub(t, a, bob, "bob-gh")
		a.fake.AddRepo("bob-gh", "site", false)
		a.fake.SeedPagesRepo("bob-gh/site", false)
		installGitHub(t, a, bob, "/api/account/github/install", map[string]any{}, "bob-gh", "bob-gh")
		a.fake.AddCollaborator("bob-gh/site", "tang-gh")
		e.repo = "bob-gh/site"
		e.enable(t, e.userTarget())
		e.publish(t, "First", "one")
		eventually(t, "the first push", func() bool { return e.files()["first/index.html"] != nil })
		// The person loses the right to write there; bob's installation is on the repository, and is not theirs.
		a.fake.RemoveCollaborator("bob-gh/site", "tang-gh")
		e.publish(t, "Second", "two")
		eventually(t, "the failure to be shown", func() bool { le, _ := e.gh(t)["lastError"].(map[string]any); return le != nil })
		if e.files()["second/index.html"] != nil {
			t.Fatal("a push went through the installation of someone else")
		}
		a.clock.Advance(25 * time.Hour)
		eventually(t, "the owners to be told", func() bool {
			n := e.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "")
			items, _ := n.body["items"].([]any)
			return len(items) == 1
		})
	})
}

func TestATakedownSurvivesRecycleAndRestoreAndRestoreRepublishesNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		e.takeDown(t)
		eventually(t, "the removal", func() bool { return e.files()["welcome/index.html"] == nil })
		item := e.admin.do("DELETE", "/api/admin/spaces/"+e.sid, nil).want(t, 200, "").body["id"].(string)
		a.h.SweepPages()
		e.admin.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
		a.h.WaitPublic()
		g := e.publishing(t)
		if g["takenDown"] == nil {
			t.Fatalf("the takedown went with the bin: %v", g)
		}
		e.put(t, e.target(nil), nil).want(t, 409, "publishing_off")
		e.put(t, nil, map[string]any{"site": true, "slug": "notes"}).want(t, 409, "publishing_off")
		if len(e.files()) != 0 && e.files()["welcome/index.html"] != nil {
			t.Fatal("a restored space published again")
		}
		e.admin.do("DELETE", "/api/admin/spaces/"+e.sid+"/publishing/takedown", nil).want(t, 204, "")
		e.put(t, e.target(nil), nil).want(t, 200, "")
	})
	t.Run("nothing is read from the space after a restore", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
			e := pagesSetup(t, a, true)
			e.enable(t, e.target(nil))
			id := e.publish(t, "Welcome", "words")
			eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
			item := e.admin.do("DELETE", "/api/admin/spaces/"+e.sid, nil).want(t, 200, "").body["id"].(string)
			a.h.SweepPages()
			eventually(t, "the removal", func() bool { return e.files()["welcome/index.html"] == nil })
			e.admin.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
			a.h.WaitPublic()
			time.Sleep(100 * time.Millisecond)
			if e.publishing(t)["githubPages"] != nil || e.count(t, "SELECT COUNT(*) FROM public_pages") != 0 {
				t.Fatalf("a restored space came back published: %v", e.publishing(t))
			}
			if e.files()["welcome/index.html"] != nil {
				t.Fatal("pushed after a restore")
			}
			// The owners turn it on again, which runs the checks and the normal calls.
			e.put(t, e.target(nil), nil).want(t, 200, "")
			e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
			a.h.WaitPublic()
			eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		})
	})
}

func TestADeletedOnlyOwnersFilesAreRemovedWithASealedCopyOfTheirConnection(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := ghOrgSetup(t, a)
		e.enable(t, e.userTarget())
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		a.fake.GitData().FailRepo("kazuhahub", "site", 500)
		tang := mustUserID(t, a, "tang")
		e.admin.do("DELETE", "/api/users/"+tang, map[string]any{}).want(t, 200, "")
		a.h.SweepPages()
		told := func() int {
			n := e.admin.do("GET", "/api/notifications?kind=pages_left_on_github", nil).want(t, 200, "")
			items, _ := n.body["items"].([]any)
			return len(items)
		}
		if told() != 0 {
			t.Fatal("told at once")
		}
		a.clock.Advance(8 * 24 * time.Hour)
		a.h.SweepPages()
		a.h.SweepPages()
		if told() != 1 {
			t.Fatalf("the site administrators were told %d times", told())
		}
		if e.count(t, "SELECT COUNT(*) FROM pages_targets WHERE sealed <> ''") != 1 {
			t.Fatal("the sealed copy is gone before the removal")
		}
		a.fake.GitData().FailRepo("kazuhahub", "site", 0)
		a.clock.Advance(time.Hour)
		a.h.SweepPages()
		eventually(t, "the removal through the sealed copy", func() bool { return e.files()["welcome/index.html"] == nil })
		if e.count(t, "SELECT COUNT(*) FROM pages_targets") != 0 || e.count(t, "SELECT COUNT(*) FROM pages_files") != 0 {
			t.Error("the target and its copy outlived the removal")
		}
	})
	t.Run("the copy is wiped after thirty days", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
			e := ghOrgSetup(t, a)
			e.enable(t, e.userTarget())
			e.publish(t, "Welcome", "words")
			eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
			a.fake.GitData().FailRepo("kazuhahub", "site", 500)
			e.admin.do("DELETE", "/api/users/"+mustUserID(t, a, "tang"), map[string]any{}).want(t, 200, "")
			a.h.SweepPages()
			a.clock.Advance(31 * 24 * time.Hour)
			a.h.SweepPages()
			if e.count(t, "SELECT COUNT(*) FROM pages_targets WHERE sealed <> ''") != 0 {
				t.Fatal("the copy outlived thirty days")
			}
		})
	})
}

func TestFilesThatWereThereAlreadyAreNotRemovedWhenTheTargetIsTurnedOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{".nojekyll": {}, "CNAME": []byte("docs.example.com\n")}, nil, "by hand")
		e.enable(t, e.target(map[string]any{"domain": "docs.example.com"}))
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		e.put(t, nil, nil).want(t, 200, "")
		a.h.SweepPages()
		eventually(t, "the removal", func() bool { return e.files()["welcome/index.html"] == nil })
		f := e.files()
		if _, ok := f[".nojekyll"]; !ok {
			t.Error("a file that was there already was removed: .nojekyll")
		}
		if string(f["CNAME"]) != "docs.example.com\n" {
			t.Error("a file that was there already was removed: CNAME")
		}
	})
}

func TestARecordWriteThatFailsAfterThePushLeavesNothingWeCannotRemove(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	eachAccounts(t, pagesOpts(func(o *api.Options) {
		o.PagesRecordFault = func(stage string) error {
			if stage == "final" && fail.Load() {
				return errors.New("the database went away")
			}
			return nil
		}
	}), func(t *testing.T, a *acc) {
		fail.Store(false)
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		fail.Store(true)
		e.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		// Every file the push wrote is in the record, though the write that confirms it failed.
		if rec := e.count(t, "SELECT COUNT(*) FROM pages_files WHERE path IN ('index.html', 'welcome/index.html')"); rec != 2 {
			t.Fatalf("%d of the files written are in the record", rec)
		}
		fail.Store(false)
		e.takeDown(t)
		eventually(t, "the removal of everything", func() bool { return e.files()["welcome/index.html"] == nil && e.files()["index.html"] == nil })
	})
}
