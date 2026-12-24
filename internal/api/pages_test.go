package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/client/ghpages/ghtest"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/settings"
)

// Public pages, part B (Core's docs/api.md, "Public pages", "GitHub Pages"):
// the pages of a space pushed to a branch of a repository through GitHub's
// Git Data API, against the fake GitHub.

func pagesOpts(mod ...func(*api.Options)) accOpts {
	return accOpts{github: true, api: func(o *api.Options) {
		o.PublishDelay = -1
		o.PagesDelay = -1
		o.PagesBackoff = func(int) time.Duration { return 5 * time.Millisecond }
		for _, m := range mod {
			m(o)
		}
	}}
}

type pagesEnv struct {
	a      *acc
	admin  *client
	owner  *client
	sid    string
	repo   string // "tang-gh/site"
	branch string
}

func (e *pagesEnv) own() (string, string) {
	o, n, _ := strings.Cut(e.repo, "/")
	return o, n
}

// pagesSetup makes a person with their own GitHub connection and installation,
// a repository of theirs with a first commit, and a space of theirs.
func pagesSetup(t *testing.T, a *acc, pagesPerm bool) *pagesEnv {
	t.Helper()
	if pagesPerm {
		a.fake.AppPerms["pages"] = "write"
	}
	admin, member := ghSetup(t, a)
	a.fake.AddRepo("tang-gh", "site", false)
	a.fake.SeedPagesRepo("tang-gh/site", false)
	installGitHub(t, a, member, "/api/account/github/install", map[string]any{}, "tang-gh", "tang-gh")
	sid := member.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
	return &pagesEnv{a: a, admin: admin, owner: member, sid: sid, repo: "tang-gh/site", branch: "gh-pages"}
}

func (e *pagesEnv) target(extra map[string]any) map[string]any {
	g := map[string]any{"repository": e.repo, "branch": e.branch, "via": "app", "domain": nil}
	for k, v := range extra {
		g[k] = v
	}
	return g
}

func (e *pagesEnv) section(g any, extra map[string]any) map[string]any {
	b := map[string]any{"site": false, "githubPages": g, "slug": "", "title": "Team notes", "fields": []string{}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func (e *pagesEnv) put(t *testing.T, g any, extra map[string]any) result {
	t.Helper()
	return e.owner.do("PUT", "/api/spaces/"+e.sid+"/publishing", e.section(g, extra))
}

func (e *pagesEnv) publishing(t *testing.T) map[string]any {
	t.Helper()
	return e.owner.do("GET", "/api/spaces/"+e.sid+"/publishing", nil).want(t, 200, "").body
}

func (e *pagesEnv) gh(t *testing.T) map[string]any {
	t.Helper()
	g, _ := e.publishing(t)["githubPages"].(map[string]any)
	return g
}

func (e *pagesEnv) files() map[string][]byte {
	o, n := e.own()
	return e.a.fake.GitData().Files(o, n, e.branch)
}

func (e *pagesEnv) commits() []ghtest.Commit {
	o, n := e.own()
	return e.a.fake.GitData().Commits(o, n, e.branch)
}

// publish makes a page public and waits for what that sets going.
func (e *pagesEnv) publish(t *testing.T, title, body string) string {
	t.Helper()
	id := mkPage(t, e.owner, e.sid, title, body, nil)
	e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
	e.a.h.WaitPublic()
	return id
}

// enable saves the target and waits for the push that follows it (an empty site).
func (e *pagesEnv) enable(t *testing.T, g any) {
	t.Helper()
	e.put(t, g, nil).want(t, 200, "")
	eventually(t, "the first push", func() bool { x := e.gh(t); return x != nil && x["lastPush"] != nil && x["state"] == "idle" })
}

// eventually waits for what a background push does.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTheTargetIsCheckedWhenSaved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		reason := func(r result) any { return r.body["reason"] }
		// A repository that is not there, one the person cannot write to, one with no commit.
		r := e.put(t, e.target(map[string]any{"repository": "tang-gh/nope"}), nil).want(t, 409, "target_unreachable")
		if reason(r) != "not_found" && reason(r) != "no_installation" {
			t.Errorf("missing repository: %s", r.raw)
		}
		a.fake.AddUser("stranger")
		a.fake.AddRepo("stranger", "theirs", false)
		a.fake.SeedPagesRepo("stranger/theirs", false)
		r = e.put(t, e.target(map[string]any{"repository": "stranger/theirs"}), nil).want(t, 409, "target_unreachable")
		if reason(r) != "not_found" && reason(r) != "no_installation" {
			t.Errorf("a repository the installation does not reach: %s", r.raw)
		}
		a.fake.AddRepo("tang-gh", "bare", false)
		a.fake.SeedPagesRepo("tang-gh/bare", true)
		r = e.put(t, e.target(map[string]any{"repository": "tang-gh/bare"}), nil).want(t, 409, "target_unreachable")
		if reason(r) != "empty" {
			t.Errorf("empty repository: %s", r.raw)
		}
		// A syntactically wrong target is invalid, not unreachable.
		e.put(t, map[string]any{"repository": "nope", "via": "app"}, nil).want(t, 400, "invalid")
		e.put(t, e.target(map[string]any{"via": "token"}), nil).want(t, 400, "invalid")
		// Nothing was saved by the refusals.
		if e.publishing(t)["githubPages"] != nil {
			t.Fatal("a refused target was kept")
		}
		// The right one is.
		got := e.put(t, e.target(nil), nil).want(t, 200, "")
		sec := got.body["publish"].(map[string]any)["githubPages"].(map[string]any)
		if sec["repository"] != e.repo || sec["branch"] != "gh-pages" || sec["via"] != "app" || sec["domain"] != nil {
			t.Fatalf("%s", got.raw)
		}
		// The branch's default is filled in.
		e.put(t, map[string]any{"repository": e.repo, "via": "app"}, nil).want(t, 200, "")
		if e.publishing(t)["publish"].(map[string]any)["githubPages"].(map[string]any)["branch"] != "gh-pages" {
			t.Fatal("no default branch")
		}
		// The person's own connection reaches it as well; one who has none does not.
		e.put(t, e.target(map[string]any{"via": "user"}), nil).want(t, 200, "")
		other := a.addUser("nobody", pw, "member")
		osp := other.do("POST", "/api/spaces", map[string]any{"name": "O"}).want(t, 201, "").body["id"].(string)
		r = other.do("PUT", "/api/spaces/"+osp+"/publishing", e.section(e.target(map[string]any{"via": "user", "repository": "tang-gh/other"}), nil)).want(t, 409, "target_unreachable")
		if reason(r) != "not_connected" {
			t.Errorf("no connection: %s", r.raw)
		}
		// An editor cannot set it.
		a.fake.AddUser("ed-gh")
		ed := a.addUser("edwin", pw, "member")
		e.owner.do("POST", "/api/spaces/"+e.sid+"/members", map[string]any{"username": "edwin", "role": "editor"}).want(t, 201, "")
		ed.do("PUT", "/api/spaces/"+e.sid+"/publishing", e.section(e.target(nil), nil)).want(t, 403, "")
	})
}

func TestAPushIsOneCommitOnTopOfTheBranchAndNeverForced(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		cs := e.commits()
		if len(cs) != 1 || len(cs[0].Parents) != 0 {
			t.Fatalf("the branch is made from nothing: %+v", cs)
		}
		if cs[0].Message != "Publish pages" {
			t.Errorf("the commit message names the space or its commit: %q", cs[0].Message)
		}
		first := e.publish(t, "Welcome", "hello **world**")
		eventually(t, "the push of the page", func() bool { return len(e.commits()) == 2 })
		files := e.files()
		for _, want := range []string{"index.html", "welcome/index.html", ".nojekyll"} {
			if _, ok := files[want]; !ok {
				t.Errorf("missing %s in %v", want, fileNames(files))
			}
		}
		if !strings.Contains(string(files["welcome/index.html"]), "<strong>world</strong>") {
			t.Errorf("page: %s", files["welcome/index.html"])
		}
		if _, ok := e.a.fake.GitData().Files("tang-gh", "site", "main")["README.md"]; !ok {
			t.Error("the default branch was touched")
		}
		// A change is one more commit on top.
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+first, nil).want(t, 200, "")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+first, map[string]any{"meta": pg.body["meta"], "body": "changed text", "baseRev": pg.body["rev"]}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the third push", func() bool { return len(e.commits()) == 3 })
		cs = e.commits()
		if cs[0].Parents[0] != cs[1].SHA {
			t.Errorf("not on top: %+v", cs)
		}
		if !strings.Contains(string(e.files()["welcome/index.html"]), "changed text") {
			t.Error("not replaced")
		}
		// A commit that changes nothing public pushes nothing.
		mkPage(t, e.owner, e.sid, "Private", "secret", nil)
		a.h.WaitPublic()
		time.Sleep(100 * time.Millisecond)
		if len(e.commits()) != 3 {
			t.Errorf("a private page made a commit: %d", len(e.commits()))
		}
		g := e.gh(t)
		lp, _ := g["lastPush"].(map[string]any)
		if lp == nil || lp["commit"] != cs[0].SHA || g["lastError"] != nil {
			t.Fatalf("%v", g)
		}
	})
}

func fileNames(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestHandMadeFilesStayAndManifestPathsAreRemoved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := e.publish(t, "Welcome", "hello")
		eventually(t, "push", func() bool { return e.files()["welcome/index.html"] != nil })
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{"hand.html": []byte("mine"), "docs/x.txt": []byte("x")}, nil, "by hand")
		e.publish(t, "Second", "two")
		eventually(t, "second push", func() bool { return e.files()["second/index.html"] != nil })
		if string(e.files()["hand.html"]) != "mine" || string(e.files()["docs/x.txt"]) != "x" {
			t.Fatalf("a hand-made file was touched: %v", fileNames(e.files()))
		}
		// Unpublishing removes its files, and only those the server wrote.
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "removal", func() bool { return e.files()["welcome/index.html"] == nil })
		if e.files()["second/index.html"] == nil || string(e.files()["hand.html"]) != "mine" {
			t.Fatalf("%v", fileNames(e.files()))
		}
	})
}

func TestOnlyPublicPagesAndTheirAttachmentsAreInTheSite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		secret := mkPage(t, e.owner, e.sid, "Private notes", "TOPSECRET [x](x.md)", nil)
		id := mkPage(t, e.owner, e.sid, "Public", "see the picture", nil)
		other := mkPage(t, e.owner, e.sid, "Other", "text", nil)
		up := uploadAsset(t, e.owner, e.sid, id, "pic.png", []byte("\x89PNG-public"))
		uploadAsset(t, e.owner, e.sid, secret, "hidden.png", []byte("\x89PNG-hidden"))
		_ = other
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+id, nil).want(t, 200, "")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id, map[string]any{"meta": pg.body["meta"], "body": "see ![pic](" + up + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "push", func() bool { return e.files()["public/index.html"] != nil })
		files := e.files()
		for p, d := range files {
			if strings.Contains(string(d), "TOPSECRET") || strings.Contains(p, "hidden") || strings.Contains(p, "private") {
				t.Errorf("%s holds something that is not public", p)
			}
		}
		var asset string
		for p := range files {
			if strings.HasPrefix(p, "assets/") && strings.Contains(p, "/pic") {
				asset = p
			}
		}
		if asset == "" || string(files[asset]) != "\x89PNG-public" {
			t.Fatalf("the public attachment is not there: %v", fileNames(files))
		}
		if !strings.Contains(string(files["public/index.html"]), `src="../`+asset+`"`) {
			t.Errorf("the image is not linked relatively: %s", files["public/index.html"])
		}
		if len(files["_static/katex.js"]) != 0 {
			t.Error("KaTeX files without math")
		}
	})
}

func uploadAsset(t *testing.T, c *client, sid, pageID, name string, data []byte) string {
	t.Helper()
	r := c.upload("/api/spaces/"+sid, pageID, name, data).want(t, 201, "")
	return r.body["path"].(string)
}

func TestMathFilesOnlyWhenAPageHasMathAndCNAMEWithADomain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		d := "docs.example.com"
		e.enable(t, e.target(map[string]any{"domain": d}))
		e.publish(t, "Maths", "euler $e^{i\\pi}+1=0$")
		eventually(t, "push", func() bool { return e.files()["maths/index.html"] != nil })
		files := e.files()
		if len(files["_static/katex.js"]) == 0 || len(files["_static/katex.css"]) == 0 {
			t.Fatalf("math needs the KaTeX files: %v", fileNames(files))
		}
		if string(files["CNAME"]) != "docs.example.com\n" {
			t.Errorf("CNAME = %q", files["CNAME"])
		}
		if !strings.Contains(string(files["maths/index.html"]), `src="../_static/katex.js"`) {
			t.Error("relative katex link")
		}
		// No domain: no CNAME, on the next push.
		e.put(t, e.target(nil), nil).want(t, 200, "")
		eventually(t, "CNAME gone", func() bool { return e.files()["CNAME"] == nil })
	})
}

func TestABurstOfSavesIsOnePush(t *testing.T) {
	t.Parallel()
	// The quiet time is longer than any gap between two of the saves below on a loaded runner: a gap past it is a
	// push of its own, which is right, and not what this test is about.
	eachAccounts(t, pagesOpts(func(o *api.Options) { o.PagesDelay = 1500 * time.Millisecond }), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := e.publish(t, "Welcome", "one")
		eventually(t, "the push of the page", func() bool { return len(e.commits()) == 2 })
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+id, nil).want(t, 200, "")
		rev := pg.body["rev"]
		for i := 0; i < 5; i++ {
			r := e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id, map[string]any{"meta": pg.body["meta"], "body": "edit " + string(rune('a'+i)), "baseRev": rev}).want(t, 200, "")
			rev = r.body["rev"]
		}
		if len(e.commits()) != 2 {
			t.Fatalf("a push before the quiet time: %d commits", len(e.commits()))
		}
		eventually(t, "the push after the quiet", func() bool { return len(e.commits()) == 3 })
		time.Sleep(2 * time.Second)
		if n := len(e.commits()); n != 3 {
			t.Fatalf("a burst of saves made %d pushes", n-2)
		}
		if !strings.Contains(string(e.files()["welcome/index.html"]), "edit e") {
			t.Error("the last save is not in the push")
		}
	})
}

func TestOnePushAtATimePerTarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		e.publish(t, "Welcome", "one")
		eventually(t, "second push", func() bool { return len(e.commits()) == 2 })
		var inflight, maxInflight atomic.Int32
		release := make(chan struct{})
		entered := make(chan struct{}, 4)
		var once sync.Once
		a.fake.GitData().BeforeRef = func(owner, name string) {
			n := inflight.Add(1)
			for {
				m := maxInflight.Load()
				if n <= m || maxInflight.CompareAndSwap(m, n) {
					break
				}
			}
			once.Do(func() { entered <- struct{}{} })
			<-release
			inflight.Add(-1)
		}
		two := mkPage(t, e.owner, e.sid, "Two", "two", nil)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+two+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		<-entered
		// A push is under way: asking for another now starts nothing beside it.
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
		time.Sleep(100 * time.Millisecond)
		if c := a.fake.GitData().Count("commit"); c != 3 {
			t.Errorf("another push began beside the one under way (commits made: %d)", c)
		}
		close(release)
		eventually(t, "the pushes to end", func() bool { g := e.gh(t); return g["state"] == "idle" })
		if maxInflight.Load() != 1 {
			t.Errorf("%d pushes at once", maxInflight.Load())
		}
	})
}

func TestFailuresAreRetriedAndOwnersToldAfterADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		a.fake.GitData().FailAlways("tree", 500)
		e.publish(t, "Welcome", "one")
		eventually(t, "retries", func() bool { return a.fake.GitData().Count("tree") >= 3 })
		g := e.gh(t)
		le, _ := g["lastError"].(map[string]any)
		if le == nil || le["message"] == "" || le["code"] == "" {
			t.Fatalf("the failure is not shown: %v", g)
		}
		notes := func() int {
			n := e.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "")
			items, _ := n.body["items"].([]any)
			return len(items)
		}
		if notes() != 0 {
			t.Fatal("told before a day")
		}
		a.clock.Advance(25 * time.Hour)
		before := a.fake.GitData().Count("tree")
		eventually(t, "a retry after the day", func() bool { return a.fake.GitData().Count("tree") > before+1 && notes() == 1 })
		time.Sleep(100 * time.Millisecond)
		if notes() != 1 {
			t.Fatalf("told %d times", notes())
		}
		n := e.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "").body["items"].([]any)[0].(map[string]any)
		if p, _ := n["payload"].(map[string]any); p["target"] != "githubPages" || p["space"] != "Notes" || p["error"] == "" {
			t.Errorf("%v", n)
		}
		// GitHub is well again: the next try lands, and the error is gone.
		a.fake.GitData().FailAlways("tree", 0)
		eventually(t, "the push to land", func() bool { return e.files()["welcome/index.html"] != nil })
		eventually(t, "the error to clear", func() bool { g := e.gh(t); return g["lastError"] == nil })
	})
}

func TestPagesSettingIsTurnedOnWhenTheCredentialMay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.put(t, e.target(nil), nil).want(t, 200, "")
		e.publish(t, "Welcome", "one")
		eventually(t, "push", func() bool { return e.gh(t)["lastPush"] != nil })
		p := e.gh(t)["pages"].(map[string]any)
		if p["state"] != "on" || p["url"] != "https://tang-gh.github.io/site/" || p["branch"] != "gh-pages" {
			t.Fatalf("%v", p)
		}
		if a.fake.GitData().Repo("tang-gh", "site").Pages == nil {
			t.Fatal("GitHub's setting was not turned on")
		}
	})
	t.Run("without permission", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
			e := pagesSetup(t, a, false)
			e.put(t, e.target(nil), nil).want(t, 200, "")
			e.publish(t, "Welcome", "one")
			eventually(t, "push", func() bool { return e.gh(t)["lastPush"] != nil })
			p := e.gh(t)["pages"].(map[string]any)
			if p["state"] == "on" || p["url"] != "" {
				t.Fatalf("Pages cannot be on without the permission: %v", p)
			}
			if a.fake.GitData().Repo("tang-gh", "site").Pages != nil {
				t.Fatal("it was turned on without Pages: write")
			}
		})
	})
}

func TestRevocationRemovesAtOnceOnTakedownAndWhenTheTargetIsTurnedOff(t *testing.T) {
	t.Parallel()
	// A long quiet time: only what must not wait goes before it.
	eachAccounts(t, pagesOpts(func(o *api.Options) { o.PagesDelay = time.Hour }), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.put(t, e.target(nil), nil).want(t, 200, "")
		id := e.publish(t, "Welcome", "words")
		// A change to what is public waits its quiet minute (here an hour)...
		time.Sleep(100 * time.Millisecond)
		// ...but a push is asked for by hand.
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		// A takedown removes the files at once.
		e.admin.do("POST", "/api/admin/spaces/"+e.sid+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
		eventually(t, "the takedown to remove", func() bool { return e.files()["welcome/index.html"] == nil })
		if e.files()["index.html"] != nil {
			t.Error("the home page stayed")
		}
		e.admin.do("DELETE", "/api/admin/spaces/"+e.sid+"/publishing/takedown", nil).want(t, 204, "")
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
		eventually(t, "the push after the lift", func() bool { return e.files()["welcome/index.html"] != nil })
		// Turning the target off removes at once.
		e.put(t, nil, nil).want(t, 200, "")
		eventually(t, "the removal", func() bool { return e.files()["welcome/index.html"] == nil })
		if e.publishing(t)["githubPages"] != nil {
			t.Error("a space with no target has no state")
		}
		// And a layer above turning the target off.
		// (Turning the target off forgot which pages were public: the page is made public again.)
		e.put(t, e.target(nil), nil).want(t, 200, "")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 202, "")
		eventually(t, "the push", func() bool { return e.files()["welcome/index.html"] != nil })
		if _, err := settings.Of(a.st).SetSite(context.Background(), settings.PublishingGithubPages, settings.Change{HasValue: true, Value: false, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}); err != nil {
			t.Fatal(err)
		}
		a.h.SweepPages()
		eventually(t, "the removal after the lock", func() bool { return e.files()["welcome/index.html"] == nil })
		if tg := e.publishing(t)["targets"].(map[string]any); tg["githubPages"] != false {
			t.Errorf("%v", tg)
		}
	})
}

// A repository that was emptied while a setting forbade it is filled again once the setting allows it.
func TestPagesComeBackAfterASettingIsRaisedAgain(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(a *acc, allowed bool) error{
		"sharing.maxOpen": func(a *acc, allowed bool) error {
			v := settings.SharingAnyone
			if !allowed {
				v = settings.SharingOrganization
			}
			_, err := settings.Of(a.st).SetSite(context.Background(), settings.SharingMaxOpen, settings.Change{HasValue: true, Value: v})
			return err
		},
		"publishing.githubPages": func(a *acc, allowed bool) error {
			_, err := settings.Of(a.st).SetSite(context.Background(), settings.PublishingGithubPages, settings.Change{HasValue: true, Value: allowed, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
				e := pagesSetup(t, a, true)
				e.put(t, e.target(nil), nil).want(t, 200, "")
				id := e.publish(t, "Welcome", "words")
				there := func() bool { return e.files()["welcome/index.html"] != nil }
				eventually(t, "the push", there)
				sweep := func() {
					a.h.WaitPublic()
					a.h.SweepPages()
				}
				if err := set(a, false); err != nil {
					t.Fatal(err)
				}
				sweep()
				eventually(t, "the removal", func() bool { return !there() })
				sweep()
				if err := set(a, true); err != nil {
					t.Fatal(err)
				}
				sweep()
				eventually(t, "the push after the setting", there)
				// With nothing public there is nothing to push, and what is there is not pushed again.
				e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 200, "")
				sweep()
				if err := set(a, false); err != nil {
					t.Fatal(err)
				}
				sweep()
				if err := set(a, true); err != nil {
					t.Fatal(err)
				}
				sweep()
				asked := len(a.fake.GitData().Log())
				sweep()
				if n := len(a.fake.GitData().Log()); n != asked || there() {
					t.Fatalf("a space with no public page asked GitHub %d times", n-asked)
				}
			})
		})
	}
}

func TestChangingTheRepositoryRemovesTheFilesFromTheOldOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		a.fake.AddRepo("tang-gh", "site2", false)
		a.fake.SeedPagesRepo("tang-gh/site2", false)
		e.put(t, e.target(nil), nil).want(t, 200, "")
		e.publish(t, "Welcome", "words")
		eventually(t, "push", func() bool { return e.files()["welcome/index.html"] != nil })
		e.put(t, e.target(map[string]any{"repository": "tang-gh/site2"}), nil).want(t, 200, "")
		eventually(t, "move", func() bool {
			return e.files()["welcome/index.html"] == nil && a.fake.GitData().Files("tang-gh", "site2", "gh-pages")["welcome/index.html"] != nil
		})
	})
}

func TestAWorkingPushNeedsManageAndATarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.owner.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 409, "publishing_off")
		e.put(t, e.target(nil), nil).want(t, 200, "")
		viewer := a.addUser("vic", pw, "member")
		e.owner.do("POST", "/api/spaces/"+e.sid+"/members", map[string]any{"username": "vic", "role": "viewer"}).want(t, 201, "")
		viewer.do("POST", "/api/spaces/"+e.sid+"/publishing/github-pages/publish", nil).want(t, 403, "")
		// A viewer reads the state, never a secret.
		got := viewer.do("GET", "/api/spaces/"+e.sid+"/publishing", nil).want(t, 200, "")
		if strings.Contains(got.raw, "ghs_") || strings.Contains(got.raw, "token") {
			t.Errorf("a secret in %s", got.raw)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(got.raw), &m)
	})
}
