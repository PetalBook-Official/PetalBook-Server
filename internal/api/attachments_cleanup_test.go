package api_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Attachments no page refers to, through the API (Core's docs/api.md,
// "Attachments no page refers to"): who may list and remove them, that what a
// draft names is kept, the audit rows, and the measurement that follows.

// commitAt writes files in the clone at root and commits them as of age ago.
func commitAt(t *testing.T, root string, age time.Duration, files map[string]string) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := time.Now().Add(-age).UTC().Format(time.RFC3339)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "seed"}} {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Seed", "-c", "user.email=seed@example.test", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func unreferencedChecks(t *testing.T, c *client, base string) []string {
	t.Helper()
	var out []string
	for _, it := range c.do("GET", base+"/checks?kind=unreferenced_attachment", nil).want(t, 200, "").body["items"].([]any) {
		out = append(out, it.(map[string]any)["path"].(string))
	}
	return out
}

func TestAttachmentsNoPageRefersToAreListedRemovedAndRestoredThroughTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		base := "/api/spaces/" + tm.sid
		root := filepath.Join(a.dir, "spaces", tm.sid)
		keptInItsFiles(t, a, tm.sid) // a removal is a commit there; on the disk see attachments_disk_test.go
		const kept, drafted, loose, other, young = "assets/up/kept.png", "assets/up/drafted.png", "assets/up/loose.png", "assets/up/other.pdf", "assets/up/young.txt"
		// One page refers to a file; an editor's draft (not saved) names another.
		addPage(t, tm.owner, tm.sid, "Uses", "![k]("+kept+")\n")
		q := addPage(t, tm.owner, tm.sid, "Q", "q\n")
		a.flush(tm.sid)
		commitAt(t, root, 30*24*time.Hour, map[string]string{kept: "KEPT", drafted: "DRAFTED", loose: "LOOSE!", other: "OTHER"})
		commitAt(t, root, time.Hour, map[string]string{young: "YOUNG"})
		qURL := base + "/pages/" + q
		tm.editor.draft(qURL, tm.owner.do("GET", qURL, nil).want(t, 200, "").body["rev"], "Q", "typing ![d]("+drafted+")\n").want(t, 200, "")

		// The checks list what is old and referred to by neither a page nor a draft.
		if got := strings.Join(unreferencedChecks(t, tm.viewer, base), ","); got != loose+","+other {
			t.Fatalf("the checks list %q", got)
		}

		// Those who manage the space only; a token never.
		for _, c := range []*client{tm.editor, tm.viewer} {
			c.do("POST", base+"/attachments/cleanup", map[string]any{"all": true}).want(t, 403, "no_permission")
			c.do("GET", base+"/attachments/removed", nil).want(t, 403, "no_permission")
			c.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{loose}}).want(t, 403, "no_permission")
		}
		tm.outsider.do("POST", base+"/attachments/cleanup", map[string]any{"all": true}).want(t, 404, "not_found")
		_, secret := mkToken(t, tm.owner, "write", nil, tm.sid)
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + secret
		tok.do("POST", base+"/attachments/cleanup", map[string]any{"all": true}).want(t, 403, "token_scope")
		tok.do("GET", base+"/attachments/removed", nil).want(t, 403, "token_scope")

		// A dry run removes nothing.
		r := tm.owner.do("POST", base+"/attachments/cleanup", map[string]any{"all": true, "dryRun": true}).want(t, 200, "")
		if len(r.body["removed"].([]any)) != 2 || r.body["commit"] != nil {
			t.Fatal(r.raw)
		}
		if _, err := os.Stat(filepath.Join(root, loose)); err != nil {
			t.Fatal("a dry run removed a file")
		}

		// Asked for by name, the drafted and the referred-to files are kept, with the reason.
		a.auth.FlushAudit(context.Background())
		before := len(auditOf(t, admin, "attachments_removed"))
		_, _, err := a.mgr.Resize(context.Background(), store.AllTenants(), tm.sid)
		if err != nil {
			t.Fatal(err)
		}
		r = tm.owner.do("POST", base+"/attachments/cleanup", map[string]any{"paths": []string{kept, drafted, loose, young, "assets/up/nope.png", "Notes.md"}}).want(t, 200, "")
		if rm := r.body["removed"].([]any); len(rm) != 1 || rm[0].(map[string]any)["path"] != loose || rm[0].(map[string]any)["bytes"] != float64(6) {
			t.Fatal(r.raw)
		}
		why := map[string]string{}
		for _, k := range r.body["kept"].([]any) {
			why[k.(map[string]any)["path"].(string)] = k.(map[string]any)["reason"].(string)
		}
		want := map[string]string{kept: "referenced", drafted: "referenced", young: "recent", "assets/up/nope.png": "missing", "Notes.md": "invalid"}
		for p, reason := range want {
			if why[p] != reason {
				t.Fatalf("%s kept as %q, want %q: %s", p, why[p], reason, r.raw)
			}
		}
		commit, _ := r.body["commit"].(string)
		if commit == "" || strings.TrimSpace(gitIn(t, root, "rev-parse", "HEAD")) != commit {
			t.Fatalf("commit %q: %s", commit, r.raw)
		}
		for _, p := range []string{kept, drafted, other, young} {
			if _, err := os.Stat(filepath.Join(root, p)); err != nil {
				t.Fatalf("%s is gone", p)
			}
		}
		if _, err := os.Stat(filepath.Join(root, loose)); err == nil {
			t.Fatal("the removed file is still there")
		}

		// The audit row says how many, how much, and which commit; the space is queued to be measured again.
		a.auth.FlushAudit(context.Background())
		rows := auditOf(t, admin, "attachments_removed")
		if len(rows) != before+1 {
			t.Fatalf("%d audit rows, were %d", len(rows), before)
		}
		d := rows[0]["detail"].(map[string]any)
		if d["space"] != tm.sid || d["count"] != float64(1) || d["bytes"] != float64(6) || d["commit"] != commit {
			t.Fatalf("%v", d)
		}
		var sizeAt *int64
		if err := a.st.Q().QueryRow(context.Background(), `SELECT size_at FROM space_measure WHERE space_id = ?`, tm.sid).Scan(&sizeAt); err != nil || sizeAt != nil {
			t.Fatalf("the space is not queued for a new measurement: %v %v", sizeAt, err)
		}

		// What was removed is listed for 30 days, and can be put back.
		rm := tm.owner.do("GET", base+"/attachments/removed", nil).want(t, 200, "").body["items"].([]any)
		if len(rm) != 1 || rm[0].(map[string]any)["path"] != loose || rm[0].(map[string]any)["commit"] != commit || rm[0].(map[string]any)["bytes"] != float64(6) {
			t.Fatalf("%v", rm)
		}
		tm.owner.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{"assets/up/never.png"}}).want(t, 404, "not_found")
		got := tm.owner.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{loose}}).want(t, 200, "").body["restored"].([]any)
		if len(got) != 1 || got[0].(map[string]any)["path"] != loose {
			t.Fatalf("%v", got)
		}
		if b, err := os.ReadFile(filepath.Join(root, loose)); err != nil || string(b) != "LOOSE!" {
			t.Fatalf("%q %v", b, err)
		}
		tm.owner.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{loose}}).want(t, 409, "exists")
		a.auth.FlushAudit(context.Background())
		if rows := auditOf(t, admin, "attachments_restored"); len(rows) != 1 || rows[0]["detail"].(map[string]any)["count"] != float64(1) {
			t.Fatalf("%v", rows)
		}

		// Bad requests.
		tm.owner.do("POST", base+"/attachments/cleanup", map[string]any{}).want(t, 400, "invalid")
		tm.owner.do("POST", base+"/attachments/cleanup", map[string]any{"all": true, "paths": []string{loose}}).want(t, 400, "invalid")
	})
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return rg(t, dir, args...)
}

// A space that is not on the server's disk is restored for a cleanup, as for any
// route that changes its files: the cleanup then works on the files.
func TestACleanupOfAnEvictedSpaceRestoresItFirst(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		dir := t.TempDir() + "/o"
		rg(t, t.TempDir(), "clone", "-q", remote, dir)
		rg(t, dir, "checkout", "-q", "-B", "main")
		commitAt(t, dir, 30*24*time.Hour, map[string]string{"assets/up/old.png": "OLD"})
		rg(t, dir, "push", "-q", "origin", "main")
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		cache := func() any {
			return admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]
		}
		if cache() != "evicted" {
			t.Fatalf("cache %v", cache())
		}
		r := admin.do("POST", base+"/attachments/cleanup", map[string]any{"all": true, "dryRun": true}).want(t, 200, "")
		if rm := r.body["removed"].([]any); len(rm) != 1 || rm[0].(map[string]any)["path"] != "assets/up/old.png" {
			t.Fatal(r.raw)
		}
		if cache() == "evicted" {
			t.Fatal("the space was not restored")
		}
	})
}

// An archived space has no files on the server: a cleanup starts its restore and
// is answered "restoring", and removes nothing.
func TestACleanupOfAnArchivedSpaceAnswersRestoring(t *testing.T) {
	t.Parallel()
	n := &fetchHold{}
	eachAccounts(t, storageOpts(&n.netSwitch, func(o *spaces.Options) {
		o.RemoteRunner = n
		o.RestoreWait = 100 * time.Millisecond
		o.EvictEvery = -1
	}), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		dir := t.TempDir() + "/o"
		rg(t, t.TempDir(), "clone", "-q", remote, dir)
		rg(t, dir, "checkout", "-q", "-B", "main")
		commitAt(t, dir, 30*24*time.Hour, map[string]string{"assets/up/old.png": "OLD"})
		rg(t, dir, "push", "-q", "origin", "main")
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 202, "")
		n.mu2.Lock()
		n.hold = make(chan struct{})
		hold := n.hold
		n.mu2.Unlock()
		defer func() {
			select {
			case <-hold:
			default:
				close(hold)
			}
		}()
		admin.do("POST", base+"/attachments/cleanup", map[string]any{"all": true}).want(t, 503, "restoring")
		admin.do("GET", base+"/attachments/removed", nil).want(t, 503, "restoring")
		admin.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{"assets/up/old.png"}}).want(t, 503, "restoring")
		// Nothing was removed from the remote.
		if out := rg(t, remote, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(out, "assets/up/old.png") {
			t.Fatalf("the remote has %q", out)
		}
	})
}
