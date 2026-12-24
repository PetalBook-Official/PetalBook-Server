package api_test

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// newMemberB is another member of tenant B.
func newMemberB(t *testing.T, f *tenFx, username string) *client {
	t.Helper()
	ri := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
	c := f.a.newClient("")
	c.do("POST", "/api/invites/accept", map[string]any{"token": ri.body["token"], "username": username, "name": username, "password": pw}).want(t, 201, "")
	return c
}

// rgErr is rg for a goroutine that is not the test's.
func rgErr(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Other", "-c", "user.email=o@example.test"}, args...)...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestASpaceAtTheTargetMovesToTheServerAndTheRepositoriesAreLeftAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		noCooldown(t, a.st)
		f, _ := targetFx(t, a, "")
		sid := mkAtTarget(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		p := addPage(t, f.memB, sid, "One", "kept\n")
		contentHead := rg(t, a.fake.BareDir("acme-gh/alpha"), "rev-parse", "main")
		if a.fake.RepoByName("acme-gh/alpha-assets") == nil {
			t.Fatal("no attachment repository was made with the space")
		}
		j := moved(t, f.memB, f.admB, sid, "server")
		if j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		// Local: no remote, everything the server had, and writes stay on the server.
		f.memB.do("GET", base+"/remote", nil).want(t, 404, "not_found")
		if got := f.memB.do("GET", base+"/pages/"+p, nil).want(t, 200, "").body["body"].(string); !strings.Contains(got, "kept") {
			t.Fatalf("%q", got)
		}
		if got := rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != contentHead {
			t.Fatalf("the server holds %s, the remote had %s", got, contentHead)
		}
		addPage(t, f.memB, sid, "Two", "after\n")
		f.memB.do("GET", base+"/remote/assets", nil).want(t, 404, "not_found")
		// The old repositories are never touched: no commit, no delete, no archive.
		if got := rg(t, a.fake.BareDir("acme-gh/alpha"), "rev-parse", "main"); got != contentHead {
			t.Fatalf("the old repository moved: %s", got)
		}
		for _, n := range []string{"acme-gh/alpha", "acme-gh/alpha-assets"} {
			if r := a.fake.RepoByName(n); r == nil {
				t.Fatalf("%s: %+v", n, r)
			}
		}
		// The target no longer counts it; the audit says it moved.
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["spaces"] != float64(0) {
			t.Fatalf("%v", g)
		}
		if rows := f.admB.audit(t, "space_storage_moved"); len(rows) != 1 || rows[0]["detail"].(map[string]any)["from"] != "tenant" || rows[0]["detail"].(map[string]any)["to"] != "server" {
			t.Fatalf("%v", rows)
		}
		// And it can go back.
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
	})
}

// The attachments that went to the attachment repository come back into the
// space, at the same paths, with the same bytes: the pages' links are unchanged.
func TestASpaceAtTheTargetBringsItsAttachmentsBackToTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkAtTarget(f.memB, "Beta").want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		p := addPage(t, f.memB, sid, "One", "x\n")
		up := f.memB.upload(base, p, "a.png", pngBytes).want(t, 201, "")
		path := up.body["path"].(string)
		rel := strings.TrimPrefix(path, "/")
		before := f.memB.do("GET", base+"/pages/"+p, nil).want(t, 200, "").body["body"]
		if got := remoteFiles(t, a, "acme-gh/beta-assets"); !strings.Contains(got, strings.TrimPrefix(rel, "assets/")) {
			t.Fatalf("the attachment is not in its repository:\n%s", got)
		}
		assetsHead := rg(t, a.fake.BareDir("acme-gh/beta-assets"), "rev-parse", "main")
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		// The same path, the same bytes, the same page; the repository is in the space now.
		if code, _, body := fileGet(f.memB, base+"/files/"+rel); code != 200 || body != string(pngBytes) {
			t.Fatalf("the attachment reads %d", code)
		}
		if after := f.memB.do("GET", base+"/pages/"+p, nil).want(t, 200, "").body["body"]; after != before {
			t.Fatalf("the page changed: %q -> %q", before, after)
		}
		if got := rg(t, cloneDir(a, sid), "ls-tree", "-r", "--name-only", "HEAD"); !strings.Contains(got, rel) {
			t.Fatalf("the space's history does not hold the attachment:\n%s", got)
		}
		f.memB.do("GET", base+"/remote/assets", nil).want(t, 404, "not_found")
		// The attachment repository is left as it was.
		if rg(t, a.fake.BareDir("acme-gh/beta-assets"), "rev-parse", "main") != assetsHead {
			t.Fatal("the old attachment repository was changed")
		}
		// And a new upload goes into the space.
		up2 := f.memB.upload(base, p, "b.png", pngBytes[:16]).want(t, 201, "")
		if code, _, _ := fileGet(f.memB, base+"/files/"+strings.TrimPrefix(up2.body["path"].(string), "/")); code != 200 {
			t.Fatalf("%d", code)
		}
	})
}

// A file the space cannot take at its own path stops the move with the space as
// it was, still at the target with its attachment repository.
func TestAnAttachmentThatCannotComeBackStopsTheMoveToTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkAtTarget(f.memB, "Gamma").want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		p := addPage(t, f.memB, sid, "One", "x\n")
		f.memB.upload(base, p, "a.png", pngBytes).want(t, 201, "")
		// Someone put a file in the attachment repository under a name the server would never make.
		bare := a.fake.BareDir("acme-gh/gamma-assets")
		dir := t.TempDir() + "/w"
		rg(t, t.TempDir(), "clone", "-q", bare, dir)
		writeFile(t, dir+"/"+p+"/odd.png", "ODD")
		rg(t, dir, "add", "-A")
		rg(t, dir, "commit", "-q", "-m", "odd")
		rg(t, dir, "push", "-q", "origin", "HEAD:main")
		j := moved(t, f.memB, f.admB, sid, "server")
		if j["state"] != "failed" || !strings.Contains(j["error"].(string), "odd.png") {
			t.Fatalf("%v", j)
		}
		// Still at the target, with the repository attached: an upload goes to it.
		f.memB.do("GET", base+"/remote", nil).want(t, 200, "")
		f.memB.do("GET", base+"/remote/assets", nil).want(t, 200, "")
		up := f.memB.upload(base, p, "c.png", pngBytes[:16]).want(t, 201, "")
		if got := remoteFiles(t, a, "acme-gh/gamma-assets"); !strings.Contains(got, strings.TrimPrefix(up.body["path"].(string), "/assets/")) {
			t.Fatalf("an upload after the failed move did not reach the repository:\n%s", got)
		}
		if rows := f.admB.audit(t, "space_storage_moved"); len(rows) != 0 {
			t.Fatalf("%v", rows)
		}
	})
}

// The history goes ahead of the switch, while the space works: what the switch
// pushes under the engine's lock is only what was written since.
func TestTheHistoryIsPushedBeforeTheSwitchAndTheSwitchSendsOnlyTheDelta(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Wide")
		for i := 0; i < 300; i++ {
			addPage(t, f.memB, sid, fmt.Sprintf("Page %d", i), fmt.Sprintf("body %d\n", i))
		}
		bare := a.fake.BareDir("acme-gh/wide")
		objects := func() int {
			out, err := rgErr(bare, "rev-list", "--objects", "--all")
			if err != nil || out == "" {
				return 0
			}
			return len(strings.Split(out, "\n"))
		}
		var atPush, atSwitch int
		p.set(func(ctx context.Context, space, step string) error {
			switch step {
			case "pushed":
				atPush = objects()
			case "before-switch":
				atSwitch = objects()
				addPage(t, f.memB, sid, "During", "d\n")
			}
			return nil
		})
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		final := objects()
		if atPush < 300 || atSwitch != atPush {
			t.Fatalf("the history was not at the new repository before the switch: %d objects after the push, %d at the switch", atPush, atSwitch)
		}
		if delta := final - atSwitch; delta < 1 || delta > 15 {
			t.Fatalf("the switch sent %d objects of the %d: it should send only what was written since", delta, final)
		}
		if got, want := rg(t, bare, "rev-parse", "main"), rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != want {
			t.Fatalf("remote %s, server %s", got, want)
		}
	})
}

func TestAServerSpaceKeepsItsAttachmentsGoingThereAndBack(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		noCooldown(t, a.st)
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Round")
		base := "/api/spaces/" + sid
		p := addPage(t, f.memB, sid, "One", "x\n")
		rel := strings.TrimPrefix(f.memB.upload(base, p, "a.png", pngBytes).want(t, 201, "").body["path"].(string), "/")
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if code, _, body := fileGet(f.memB, base+"/files/"+rel); code != 200 || !strings.HasPrefix(body, "\x89PNG") {
			t.Fatalf("the attachment reads %d", code)
		}
		if got := remoteFiles(t, a, "acme-gh/round"); !strings.Contains(got, rel) {
			t.Fatalf("the repository the space left lost its file:\n%s", got)
		}
	})
}

func TestASpaceOfItsOwnMovesToTheTargetWithItsAttachmentRepository(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, target := targetFx(t, a, "n-")
		remote := filterRemote(t)
		pushVersions(t, remote, 2)
		sid := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Own Notes", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		arem := filterRemote(t)
		f.memB.do("PUT", base+"/remote/assets", connectBody("file://"+arem)).want(t, 200, "")
		pid := f.memB.do("GET", base+"/pages", nil).want(t, 200, "").body["items"].([]any)[0].(map[string]any)["id"].(string)
		rel := strings.TrimPrefix(f.memB.upload(base, pid, "a.png", pngBytes).want(t, 201, "").body["path"].(string), "/")
		arel := strings.TrimPrefix(rel, "assets/")
		oldHead, oldAHead := rg(t, remote, "rev-parse", "main"), rg(t, arem, "rev-parse", "main")

		j := moved(t, f.memB, f.admB, sid, "tenant")
		if j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		// Both repositories were made at the target, with all the history and the attachment.
		if got, want := rg(t, a.fake.BareDir("acme-gh/n-own-notes"), "rev-parse", "main"), rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != want {
			t.Fatalf("the content is at %s, the server at %s", got, want)
		}
		if got := rg(t, a.fake.BareDir("acme-gh/n-own-notes"), "rev-list", "--count", "main"); got == "1" {
			t.Fatalf("only the last commit was pushed: %s", got)
		}
		if got := remoteFiles(t, a, "acme-gh/n-own-notes-assets"); !strings.Contains(got, arel) {
			t.Fatalf("the new attachment repository lacks the attachment:\n%s", got)
		}
		rm := f.memB.do("GET", base+"/remote", nil).want(t, 200, "")
		if c := rm.body["credential"].(map[string]any); c["via"] != "tenant" || c["target"] != target {
			t.Fatalf("%s", rm.raw)
		}
		as := f.memB.do("GET", base+"/remote/assets", nil).want(t, 200, "")
		if !strings.HasSuffix(as.body["url"].(string), "/acme-gh/n-own-notes-assets.git") {
			t.Fatalf("%s", as.raw)
		}
		if code, _, body := fileGet(f.memB, base+"/files/"+rel); code != 200 || !strings.HasPrefix(body, "\x89PNG") {
			t.Fatalf("the attachment reads %d", code)
		}
		// An upload after the move goes to the new attachment repository.
		rel2 := strings.TrimPrefix(f.memB.upload(base, pid, "b.png", pngBytes[:8]).want(t, 201, "").body["path"].(string), "/")
		if got := remoteFiles(t, a, "acme-gh/n-own-notes-assets"); !strings.Contains(got, strings.TrimPrefix(rel2, "assets/")) {
			t.Fatalf("a new upload did not reach the new attachment repository:\n%s", got)
		}
		// The old repositories are as they were.
		if rg(t, remote, "rev-parse", "main") != oldHead || rg(t, arem, "rev-parse", "main") != oldAHead {
			t.Fatal("an old repository was changed")
		}
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["spaces"] != float64(1) || len(g["leftovers"].([]any)) != 0 {
			t.Fatalf("%v", g)
		}
	})
}

// A change made while the history is being pushed, and one made after the switch,
// are both in the new repository: a write is either held for the push or goes on
// the new remote, never lost.
func TestAWriteDuringTheMoveIsNotLost(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Busy")
		addPage(t, f.memB, sid, "Before", "b\n")
		var during, after string
		p.set(func(ctx context.Context, space, step string) error {
			switch step {
			case "before-switch":
				during = addPage(t, f.memB, sid, "During", "d\n")
			case "verified":
				after = addPage(t, f.memB, sid, "After", "a\n")
			}
			return nil
		})
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if during == "" || after == "" {
			t.Fatal("the writes were not made")
		}
		files := remoteFiles(t, a, "acme-gh/busy")
		for _, id := range []string{during, after} {
			if got := rg(t, a.fake.BareDir("acme-gh/busy"), "grep", "-l", id, "main"); got == "" {
				t.Fatalf("a page written during the move is not at the new remote:\n%s", files)
			}
		}
		if got, want := rg(t, a.fake.BareDir("acme-gh/busy"), "rev-parse", "main"), rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != want {
			t.Fatalf("remote %s, server %s", got, want)
		}
	})
}

// A new remote that does not hold what the server holds is not switched to: the
// space stays where it was, the job fails with the reason, and what was pushed is
// listed to the organisation as left.
func TestAFailedVerificationLeavesTheSpaceOnItsOldRemote(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Verify")
		pid := addPage(t, f.memB, sid, "One", "one\n")
		p.at("switched", func(ctx context.Context, space string) error {
			// Someone rewrites the new repository's branch behind the move's back.
			bare := a.fake.BareDir("acme-gh/verify")
			tree, err := rgErr(bare, "hash-object", "-t", "tree", "-w", "/dev/null")
			if err != nil {
				return err
			}
			c, err := rgErr(bare, "commit-tree", tree, "-m", "elsewhere")
			if err != nil {
				return err
			}
			_, err = rgErr(bare, "update-ref", "refs/heads/main", c)
			return err
		})
		j := moved(t, f.memB, f.admB, sid, "tenant")
		if j["state"] != "failed" || !strings.Contains(j["error"].(string), "does not hold") {
			t.Fatalf("%v", j)
		}
		// The owner, who cannot read the administration's jobs, sees that it failed and why.
		st := f.memB.do("GET", "/api/spaces/"+sid+"/storage/move", nil).want(t, 200, "").body["job"].(map[string]any)
		if st["state"] != "failed" || st["code"] != "remote_changed" || !strings.Contains(st["error"].(string), "does not hold") {
			t.Fatalf("the owner's view of the failed move: %v", st)
		}
		base := "/api/spaces/" + sid
		f.memB.do("GET", base+"/remote", nil).want(t, 404, "not_found")
		if got := f.memB.do("GET", base+"/pages/"+pid, nil).want(t, 200, "").body["body"].(string); !strings.Contains(got, "one") {
			t.Fatalf("%q", got)
		}
		addPage(t, f.memB, sid, "Two", "two\n") // still writable, still local
		g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		lo := g["leftovers"].([]any)
		if g["spaces"] != float64(0) || len(lo) != 1 || lo[0].(map[string]any)["fullName"] != "acme-gh/verify" {
			t.Fatalf("%v", g)
		}
		if rows := f.admB.audit(t, "space_storage_moved"); len(rows) != 0 {
			t.Fatalf("a move that failed is audited as one that happened: %v", rows)
		}
		// Moving again works: the repository the failure left is not in its way.
		p.set(nil)
		a.clock.Advance(time.Hour)
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
	})
}

func TestAMoveToTheTargetNeedsTheTargetAndTheRulesLeaveIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		sid := mkServerSpace(t, f.memB, "Nowhere")
		// The organisation has no target.
		startMove(f.memB, sid, "tenant").want(t, 409, "no_storage_target")
		// It has one, and the rules leave "tenant" out.
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		putMode(t, f.admB, "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"value": "server", "lower": map[string]any{"mode": "restrict", "options": []string{"server", "own"}}})
		startMove(f.memB, sid, "tenant").want(t, 409, "setting_restricted")
		// Nothing was made at the target.
		if n := countTargetRepos(t, a, "made"); n != 0 {
			t.Fatalf("%d repositories were made for a refused move", n)
		}
	})
}

func TestWhoMayMoveASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Who")
		editor := newMemberB(t, f, "editor-b")
		f.memB.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "editor-b", "role": "editor"}).want(t, 201, "")
		stranger := newMemberB(t, f, "stranger-b")
		// A member who is not an owner is refused; someone who cannot see the space, and another
		// organisation's administrator, are told there is no such space.
		startMove(editor, sid, "tenant").want(t, 403, "no_permission")
		startMove(stranger, sid, "tenant").want(t, 404, "not_found")
		// Following a move: the same people; nothing to follow before one.
		status := "/api/spaces/" + sid + "/storage/move"
		f.memB.do("GET", status, nil).want(t, 404, "no_move")
		editor.do("GET", status, nil).want(t, 403, "no_permission")
		stranger.do("GET", status, nil).want(t, 404, "not_found")
		f.admA.do("GET", status, nil).want(t, 404, "not_found")
		startMove(f.admA, sid, "tenant").want(t, 404, "not_found")
		startMove(f.memB, "NOSUCHSPACE", "tenant").want(t, 404, "not_found")
		startMove(f.memB, sid, "elsewhere").want(t, 400, "invalid")
		startMove(f.memB, sid, "server").want(t, 409, "conflict") // already there
		// The tenant's administrator, who is no member, and a site administrator may.
		if j := moved(t, f.admB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if st := f.memB.do("GET", status, nil).want(t, 200, "").body["job"].(map[string]any); st["state"] != "done" {
			t.Fatalf("the owner follows a move an administrator made: %v", st)
		}
		if j := moved(t, f.root, f.root, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		// A personal space is its owner's to move, not the organisation's
		// administrators'.
		startMove(f.admB, f.memB.personalSpace(), "tenant").want(t, 404, "not_found")
		f.admB.do("GET", "/api/spaces/"+f.memB.personalSpace()+"/storage/move", nil).want(t, 404, "not_found")
	})
}

// To "own" nothing moves: the answer is the owner's way in.
func TestAMoveToARemoteOfItsOwnPointsAtTheConnectFlow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Mine")
		r := startMove(f.memB, sid, "own").want(t, 200, "")
		if r.body["mode"] != "own" || r.body["moved"] != false || r.body["connect"] != "/api/spaces/"+sid+"/remote" {
			t.Fatalf("%s", r.raw)
		}
		f.memB.do("GET", "/api/spaces/"+sid+"/remote", nil).want(t, 404, "not_found")
		if rows := f.admB.audit(t, "space_storage_moved"); len(rows) != 0 {
			t.Fatalf("%v", rows)
		}
		// A space at the target stays there until it goes to the server.
		at := mkAtTarget(f.memB, "Fixed").want(t, 201, "").body["id"].(string)
		startMove(f.memB, at, "own").want(t, 409, "conflict")
		// One that follows a remote of its own already.
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		o := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		startMove(f.memB, o, "own").want(t, 409, "conflict")
	})
}

func TestMovingToTheServerNeedsRoom(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkAtTarget(f.memB, "Heavy").want(t, 201, "").body["id"].(string)
		for _, n := range []string{"One", "Two", "Three"} {
			addPage(t, f.memB, sid, n, strings.Repeat("x", 500_000))
		}
		// The limit on spaces kept on the server (507), checked before anything starts.
		f.root.putSetting("storage.localSpaces.maxBytes", 1<<20).want(t, 200, "")
		startMove(f.memB, sid, "server").want(t, 507, "space_full")
		f.root.putSetting("storage.localSpaces.maxBytes", nil).want(t, 200, "")
		// What the organisation may store (409): a space that goes to the server counts.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		r := startMove(f.memB, sid, "server").want(t, 409, "quota_exceeded")
		if r.body["quota"] != "bytes" {
			t.Fatalf("%s", r.raw)
		}
		// Nothing moved, and nothing was started.
		f.memB.do("GET", "/api/spaces/"+sid+"/remote", nil).want(t, 200, "")
		if l := items(t, f.admB.do("GET", "/api/admin/jobs?kind=storage.move", nil).want(t, 200, "")); len(l) != 0 {
			t.Fatalf("%v", l)
		}
	})
}
