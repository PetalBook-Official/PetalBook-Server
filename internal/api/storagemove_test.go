package api_test

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Moving a space between storage modes (3.6, docs/api.md "When the mode
// changes"): to the organisation's target and to the server, as a job, with the
// old remote left as it was and nothing lost at any step.

// moveProbe is the test's hand on the steps of a move (Options.MoveHook).
type moveProbe struct {
	mu sync.Mutex
	f  func(ctx context.Context, space, step string) error
}

func (p *moveProbe) hook(ctx context.Context, space, step string) error {
	p.mu.Lock()
	f := p.f
	p.mu.Unlock()
	if f != nil {
		return f(ctx, space, step)
	}
	return nil
}

func (p *moveProbe) set(f func(ctx context.Context, space, step string) error) {
	p.mu.Lock()
	p.f = f
	p.mu.Unlock()
}

// at runs f at the named step of every move, with the others left alone.
func (p *moveProbe) at(step string, f func(ctx context.Context, space string) error) {
	p.set(func(ctx context.Context, space, s string) error {
		if s == step {
			return f(ctx, space)
		}
		return nil
	})
}

func moveOpts(p *moveProbe) accOpts {
	return accOpts{github: true, spaces: func(o *spaces.Options) { o.MoveHook = p.hook }}
}

func mkServerSpace(t *testing.T, c *client, name string) string {
	t.Helper()
	return c.do("POST", "/api/spaces", map[string]any{"name": name, "storage": map[string]any{"mode": "server"}}).want(t, 201, "").body["id"].(string)
}

func addPage(t *testing.T, c *client, sid, title, body string) string {
	t.Helper()
	return c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": title}, "body": body}).want(t, 201, "").body["id"].(string)
}

func startMove(c *client, sid, mode string) result {
	return c.do("POST", "/api/spaces/"+sid+"/storage/move", map[string]any{"mode": mode})
}

// moved starts a move that must be accepted, and waits for its job to end (read
// by an administrator: an owner who is none cannot follow a job).
func moved(t *testing.T, owner, follower *client, sid, mode string) map[string]any {
	t.Helper()
	r := startMove(owner, sid, mode).want(t, 202, "")
	j := r.body["job"].(map[string]any)
	if j["kind"] != "storage.move" || j["subject"] != sid {
		t.Fatalf("%v", j)
	}
	return waitJob(t, follower, j["id"].(string))
}

// keptInItsFiles makes the space one that has its attachments in its own files, as one has
// that was made before the server kept them on its disk.
func keptInItsFiles(t *testing.T, a *acc, sid string) {
	t.Helper()
	if n := rowCount(t, a, `SELECT COUNT(*) FROM attachments WHERE space_id = '`+sid+`'`); n != 0 {
		t.Fatalf("%d attachments are on the disk", n)
	}
	if _, err := a.st.Q().Exec(t.Context(), `UPDATE spaces SET attachments = 'git' WHERE id = ?`, sid); err != nil {
		t.Fatal(err)
	}
	// The server knows where they are: it looks again at a space that comes back.
	it, err := a.mgr.RecycleSpace(t.Context(), store.AllTenants(), sid, spaces.RecycleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.mgr.RestoreSpace(t.Context(), store.AllTenants(), it.ID, ""); err != nil {
		t.Fatal(err)
	}
}

// attachmentsFollowed waits until the attachments of a space that moved to a storage target, or
// that got a repository for them, are there: they go by themselves, in a job of their own.
func attachmentsFollowed(t *testing.T, c *client, sid string) {
	t.Helper()
	var last string
	defer func() {
		if t.Failed() {
			t.Log(last)
		}
	}()
	eventually(t, "the attachments to follow", func() bool {
		r := c.do("GET", "/api/spaces/"+sid+"/remote/assets", nil)
		last = r.raw
		m, _ := r.body["move"].(map[string]any)
		return m != nil && m["state"] == "done" && m["direction"] == "in"
	})
}

// cloneDir is where the server keeps the space's files.
func cloneDir(a *acc, sid string) string { return filepath.Join(a.dir, "spaces", sid) }

func remoteFiles(t *testing.T, a *acc, full string) string {
	t.Helper()
	return rg(t, a.fake.BareDir(full), "ls-tree", "-r", "--name-only", "main")
}

func TestAServerSpaceMovesToTheTargetWithItsHistoryAndAttachments(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, target := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Notes")
		base := "/api/spaces/" + sid
		p1 := addPage(t, f.memB, sid, "One", "first\n")
		p2 := addPage(t, f.memB, sid, "Two", "second\n")
		up := f.memB.upload(base, p1, "a.png", pngBytes).want(t, 201, "")
		rel := strings.TrimPrefix(up.body["path"].(string), "/")

		// The owner asks; an administrator follows the job.
		j := moved(t, f.memB, f.admB, sid, "tenant")
		if j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		attachmentsFollowed(t, f.memB, sid)
		full := "acme-gh/notes"
		if a.fake.RepoByName(full) == nil {
			t.Fatal("no repository was made at the target")
		}
		// Every commit and every file is at the new remote: its head is the server's.
		head := rg(t, cloneDir(a, sid), "rev-parse", "HEAD")
		if got := rg(t, a.fake.BareDir(full), "rev-parse", "main"); got != head {
			t.Fatalf("the remote is at %s, the server at %s", got, head)
		}
		commits := rg(t, cloneDir(a, sid), "rev-list", "--count", "HEAD")
		if got := rg(t, a.fake.BareDir(full), "rev-list", "--count", "main"); got != commits {
			t.Fatalf("%s commits at the remote, %s on the server", got, commits)
		}
		files := remoteFiles(t, a, full)
		if strings.Contains(files, rel) || !strings.Contains(files, ".petalbook/space.yml") {
			t.Fatalf("the remote's files:\n%s", files)
		}
		if got := remoteFiles(t, a, full+"-assets"); !strings.Contains(got, strings.TrimPrefix(rel, "assets/")) {
			t.Fatalf("the attachment is not in its repository:\n%s", got)
		}
		// The space follows it, as one made there does; it reads the same.
		rm := f.memB.do("GET", base+"/remote", nil).want(t, 200, "")
		c := rm.body["credential"].(map[string]any)
		if c["via"] != "tenant" || c["target"] != target || !strings.HasSuffix(rm.body["url"].(string), "/acme-gh/notes.git") {
			t.Fatalf("%s", rm.raw)
		}
		if st := f.admB.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any); st["mode"] != "tenant" || st["target"] != target {
			t.Fatalf("the space's storage block says %v", st)
		}
		for id, body := range map[string]string{p1: "first", p2: "second"} {
			if got := f.memB.do("GET", base+"/pages/"+id, nil).want(t, 200, "").body["body"].(string); !strings.Contains(got, body) {
				t.Fatalf("page %s: %q", id, got)
			}
		}
		if code, _, body := fileGet(f.memB, base+"/files/"+rel); code != 200 || !strings.HasPrefix(body, "\x89PNG") {
			t.Fatalf("the attachment reads %d", code)
		}
		// A change after the move goes to the new remote.
		addPage(t, f.memB, sid, "Three", "third\n")
		if got, want := rg(t, a.fake.BareDir(full), "rev-parse", "main"), rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != want {
			t.Fatalf("after the move the remote is at %s, the server at %s", got, want)
		}
		// The target counts the space and nothing is left over; the audit says who moved what.
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["spaces"] != float64(1) || len(g["leftovers"].([]any)) != 0 {
			t.Fatalf("%v", g)
		}
		rows := f.admB.audit(t, "space_storage_moved")
		if len(rows) != 1 {
			t.Fatalf("%v", rows)
		}
		d := rows[0]["detail"].(map[string]any)
		if d["space"] != sid || d["from"] != "server" || d["to"] != "tenant" || d["job"] != j["id"] {
			t.Fatalf("%v", d)
		}
		// Nothing more to move: it is where the organisation puts new ones? Only when that is the default;
		// the move again is refused as already there.
		startMove(f.memB, sid, "tenant").want(t, 409, "conflict")
	})
}
