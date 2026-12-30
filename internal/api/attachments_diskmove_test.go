package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
)

func onDiskMoves() accOpts {
	return accOpts{github: true, spaces: func(o *spaces.Options) { o.NewSpacesOnDisk = true }}
}

// diskSpace is a space with one attachment of 3 bytes on the server's disk.
func diskSpace(t *testing.T, c *client, name string) (sid, path string) {
	t.Helper()
	sid = mkServerSpace(t, c, name)
	base := "/api/spaces/" + sid
	up := c.upload(base, addPage(t, c, sid, "One", "first\n"), "a.txt", []byte("AAA")).want(t, 201, "")
	return sid, base + "/files" + up.body["path"].(string)
}

func readsFile(t *testing.T, c *client, path, want string) {
	t.Helper()
	if code, _, b := fileGet(c, path); code != 200 || b != want {
		t.Fatalf("%s: %d %q", path, code, b)
	}
}

func stays(t *testing.T, r result) {
	t.Helper()
	r.want(t, 409, "attachments_stay")
	if r.body["files"] != float64(1) || r.body["bytes"] != float64(3) || r.body["message"] == "" {
		t.Fatalf("%s", r.raw)
	}
}

func TestConnectingASpaceWhoseAttachmentsAreOnTheDisk(t *testing.T) {
	t.Parallel()
	opt := remoteOpts(&netSwitch{}, []string{"*"}, true)
	with := opt.spaces
	opt.spaces = func(o *spaces.Options) { with(o); o.NewSpacesOnDisk = true }
	eachAccounts(t, opt, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		sid, file := diskSpace(t, root, "Notes")
		path := "/api/spaces/" + sid + "/remote"
		body := func(attachments any) map[string]any {
			b := connectBody("file://" + filterRemote(t))
			if attachments != nil {
				b["attachments"] = attachments
			}
			return b
		}
		stays(t, root.do("PUT", path, body(nil)))
		for _, bad := range []any{"go", 7, map[string]any{}, map[string]any{"name": "a", "url": "b"}, map[string]any{"branch": "x"}, map[string]any{"other": 1}} {
			root.do("PUT", path, body(bad)).want(t, 400, "invalid")
		}
		root.do("GET", path, nil).want(t, 404, "")
		second := filterRemote(t)
		root.do("PUT", path, body(map[string]any{"url": "file://" + second})).want(t, 200, "")
		var last result
		eventually(t, "the move", func() bool {
			last = root.do("GET", path+"/assets", nil)
			m, _ := last.body["move"].(map[string]any)
			return m != nil && m["state"] == "done"
		})
		m := last.body["move"].(map[string]any)
		if m["files"] != float64(1) || m["filesDone"] != float64(1) || m["bytes"] != float64(3) || m["bytesDone"] != float64(3) || m["waiting"] != nil {
			t.Fatalf("%s", last.raw)
		}
		readsFile(t, root, file, "AAA")
		if got := rg(t, second, "ls-tree", "-r", "--name-only", "main"); !strings.HasSuffix(got, ".txt") {
			t.Fatal(got)
		}

		// One that stays says so.
		sid, file = diskSpace(t, root, "Stays")
		root.do("PUT", "/api/spaces/"+sid+"/remote", body("stay")).want(t, 200, "")
		readsFile(t, root, file, "AAA")
		root.do("GET", "/api/spaces/"+sid+"/remote/assets", nil).want(t, 404, "")
	})
}

func TestMovingSpacesWhoseAttachmentsAreOnTheDisk(t *testing.T) {
	t.Parallel()
	eachAccounts(t, onDiskMoves(), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		// With a place for attachments: they follow.
		goes, file := diskSpace(t, f.memB, "Goes")
		confirm := func(attachments string, ids ...string) result {
			b := map[string]any{"action": "move_storage", "spaces": ids, "mode": "tenant"}
			if attachments != "" {
				b["attachments"] = attachments
			}
			return f.admB.do("POST", "/api/admin/confirm", b)
		}
		c := confirm("", goes).want(t, 200, "")
		if l := c.body["plan"].([]any)[0].(map[string]any); l["attachments"] != "move" || l["files"] != float64(1) || l["bytes"] != float64(3) {
			t.Fatalf("%s", c.raw)
		}
		if j := moved(t, f.memB, f.admB, goes, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		eventually(t, "the attachments", func() bool {
			m, _ := f.memB.do("GET", "/api/spaces/"+goes+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["state"] == "done"
		})
		readsFile(t, f.memB, file, "AAA")

		// Without one they stay, and that has to be said.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.assets", map[string]any{"value": "space"}).want(t, 200, "")
		a.clock.Advance(time.Hour)
		one, file1 := diskSpace(t, f.memB, "One")
		two, file2 := diskSpace(t, f.memB, "Two")
		stays(t, startMove(f.memB, one, "tenant"))
		f.memB.do("GET", "/api/spaces/"+one+"/storage/move", nil).want(t, 404, "no_move")
		f.memB.do("POST", "/api/spaces/"+one+"/storage/move", map[string]any{"mode": "tenant", "attachments": "go"}).want(t, 400, "invalid")
		if r := startMove(f.memB, one, "own").want(t, 200, ""); r.body["files"] != float64(1) || r.body["bytes"] != float64(3) {
			t.Fatalf("%s", r.raw)
		}
		c = confirm("", one, two).want(t, 200, "")
		bl := c.body["blockers"].([]any)
		if len(bl) != 2 || bl[0].(map[string]any)["reason"] != "attachments_stay" || bl[0].(map[string]any)["files"] != float64(1) || bl[0].(map[string]any)["bytes"] != float64(3) {
			t.Fatalf("%s", c.raw)
		}
		c = confirm("stay", one, two).want(t, 200, "")
		if len(c.body["blockers"].([]any)) != 0 || c.body["plan"].([]any)[0].(map[string]any)["attachments"] != "stay" {
			t.Fatalf("%s", c.raw)
		}
		b := f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "")
		if j := waitJob(t, f.admB, b.body["job"].(map[string]any)["id"].(string)); j["done"] != float64(2) {
			t.Fatalf("%v", j)
		}
		for sid, file := range map[string]string{one: file1, two: file2} {
			eventually(t, "the move of "+sid, func() bool {
				j, ok := f.memB.do("GET", "/api/spaces/"+sid+"/storage/move", nil).body["job"].(map[string]any)
				return ok && j["state"] == "done"
			})
			readsFile(t, f.memB, file, "AAA")
			f.memB.do("GET", "/api/spaces/"+sid+"/remote/assets", nil).want(t, 404, "")
		}
	})
}
