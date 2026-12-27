package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
)

// Milestone 3.1 part 2 through the API: the attachment repository, the move,
// ETag serving, not_cached for what cannot be fetched, the admin fields.

func fileGet(c *client, path string, hdr ...string) (int, http.Header, string) {
	r := c.do("GET", path, nil, hdr...)
	return r.code, r.resp.Header, r.raw
}

func TestTheAttachmentRepositoryThroughTheAPI(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		// A local space cannot have one.
		local := admin.personalSpace()
		admin.do("PUT", "/api/spaces/"+local+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 409, "remote_required")
		admin.do("GET", base+"/remote/assets", nil).want(t, 404, "not_found")
		// An attachment before the repository is in assets/ of the space.
		up := admin.upload(base, pid, "old.txt", []byte("OLD")).want(t, 201, "")
		oldPath := up.body["path"].(string)
		if got := admin.do("GET", "/api/spaces", nil).body["spaces"].([]any); len(got) < 2 {
			t.Fatal(got)
		}
		arem := filterRemote(t)
		put := admin.do("PUT", base+"/remote/assets", connectBody("file://"+arem)).want(t, 200, "")
		if put.body["state"] != "ok" || put.body["move"] != nil {
			t.Fatal(put.raw)
		}
		admin.do("GET", base+"/remote/assets", nil).want(t, 200, "")
		sp := admin.do("GET", "/api/spaces", nil).body["spaces"].([]any)
		found := false
		for _, s := range sp {
			m := s.(map[string]any)
			if m["id"] == sid && m["storage"].(map[string]any)["assets"] == "repository" {
				found = true
			}
		}
		if !found {
			t.Fatal("the Space object does not say storage.assets is repository")
		}
		// A new upload goes to the repository; the link is the same shape.
		up2 := admin.upload(base, pid, "new.txt", []byte("NEW")).want(t, 201, "")
		newPath := up2.body["path"].(string)
		code, h, body := fileGet(admin, base+"/files/"+strings.TrimPrefix(newPath, "/"))
		etag := h.Get("ETag")
		if code != 200 || body != "NEW" || etag != `"`+gitstore.BlobID([]byte("NEW"))+`"` || h.Get("Last-Modified") != "" {
			t.Fatalf("%d %q %q %v", code, body, etag, h)
		}
		if code, _, _ := fileGet(admin, base+"/files/"+strings.TrimPrefix(newPath, "/"), "If-None-Match", etag); code != 304 {
			t.Fatalf("a browser that has it: %d", code)
		}
		// The old one is still read from the space until moved.
		if code, h, body := fileGet(admin, base+"/files/"+strings.TrimPrefix(oldPath, "/")); code != 200 || body != "OLD" || !strings.HasPrefix(h.Get("ETag"), `"f-`) || h.Get("Last-Modified") == "" {
			t.Fatalf("%d %q %v", code, body, h)
		}
		// Not in the table: 404 without asking the remote.
		admin.do("GET", base+"/files/assets/"+pid+"/nope.txt", nil).want(t, 404, "not_found")
		// The move: 202, then done, and the old attachment is served with a tag.
		mv := admin.do("POST", base+"/remote/assets/move", nil).want(t, 202, "")
		if m := mv.body["move"].(map[string]any); m["files"] != float64(1) {
			t.Fatal(mv.raw)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			g := admin.do("GET", base+"/remote/assets", nil).want(t, 200, "")
			if m, _ := g.body["move"].(map[string]any); m != nil && m["state"] == "done" {
				if m["filesDone"] != float64(1) || m["error"] != "" {
					t.Fatal(g.raw)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the move did not end: " + g.raw)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if code, h, body := fileGet(admin, base+"/files/"+strings.TrimPrefix(oldPath, "/")); code != 200 || body != "OLD" || h.Get("ETag") != `"`+gitstore.BlobID([]byte("OLD"))+`"` {
			t.Fatalf("after the move: %d %q %v", code, body, h)
		}
		// Nothing left to move; the repository cannot be removed.
		admin.do("POST", base+"/remote/assets/move", nil).want(t, 200, "")
		admin.do("DELETE", base+"/remote/assets", nil).want(t, 409, "conflict")
		// The administration sees the cache and where the attachments are.
		ad := admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "")
		st := ad.body["storage"].(map[string]any)
		if st["assets"] != "repository" || st["assetCacheBytes"].(float64) <= 0 {
			t.Fatal(ad.raw)
		}
		stat := admin.do("GET", "/api/admin/status", nil).want(t, 200, "")
		ss := stat.body["storage"].(map[string]any)
		if ss["assetCacheBytes"].(float64) <= 0 || ss["assetsBudget"].(float64) <= 0 {
			t.Fatal(stat.raw)
		}
		admin.putSetting("storage.advanced.attachmentCacheBytes", 64<<20).want(t, 200, "")
		if admin.siteValue("storage.advanced.attachmentCacheBytes") != float64(64<<20) {
			t.Fatal("the budget of the asset cache was not kept")
		}
	})
}

func TestNotCachedAttachmentAnswers503WithRetryAfter(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		admin.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
		up := admin.upload(base, pid, "a.txt", []byte("AAA")).want(t, 201, "")
		path := base + "/files/" + strings.TrimPrefix(up.body["path"].(string), "/")
		a.mgr.AssetCache().DropSpace(sid)
		n.set(true)
		r := admin.do("GET", path, nil).want(t, 503, "not_cached")
		if r.body["fetching"] != false || r.resp.Header.Get("Retry-After") != "60" {
			t.Fatalf("%s %v", r.raw, r.resp.Header)
		}
		// A browser that has it is told so without the contents being fetched.
		tag := `"` + gitstore.BlobID([]byte("AAA")) + `"`
		if code, h, _ := fileGet(admin, path, "If-None-Match", tag); code != 304 || h.Get("ETag") != tag {
			t.Fatalf("a browser that has it, offline: %d %v", code, h)
		}
		admin.do("GET", path, nil, "If-None-Match", `"`+gitstore.BlobID([]byte("other"))+`"`).want(t, 503, "not_cached")
		// The page text is read as usual; an upload answers unavailable and stores nothing.
		admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		admin.upload(base, pid, "b.txt", []byte("BBB")).want(t, 503, "unavailable")
		n.set(false)
		time.Sleep(10 * time.Millisecond)
		if code, _, body := fileGet(admin, path); code != 200 || body != "AAA" {
			t.Fatalf("%d %q", code, body)
		}
	})
}

// A move asked for while the server stops: 503 unavailable, as for a bulk
// action, and nothing is recorded.
func TestAMoveAskedForWhileTheServerStopsAnswersUnavailable(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		admin.upload(base, pid, "old.txt", []byte("OLD")).want(t, 201, "")
		admin.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
		a.h.Close() // the jobs runner stops with it
		admin.do("POST", base+"/remote/assets/move", nil).want(t, 503, "unavailable")
		if g := admin.do("GET", base+"/remote/assets", nil).want(t, 200, ""); g.body["move"] != nil {
			t.Fatal(g.raw)
		}
	})
}

// Moving the attachments back through the API: 409 without an attachment
// repository, 202 then done with direction back, every attachment served from
// the space (no tag), and the repository can be disconnected after.
func TestMovingTheAttachmentsBackThroughTheAPI(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		noCooldown(t, a.st)
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		admin.do("POST", base+"/remote/assets/move-back", nil).want(t, 409, "conflict")
		up := admin.upload(base, pid, "old.txt", []byte("OLD")).want(t, 201, "")
		oldPath := base + "/files/" + strings.TrimPrefix(up.body["path"].(string), "/")
		admin.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
		// Nothing went to the repository: nothing to move back.
		admin.do("POST", base+"/remote/assets/move-back", nil).want(t, 200, "")
		admin.do("POST", base+"/remote/assets/move", nil).want(t, 202, "")
		waitMoveState := func(direction string) {
			t.Helper()
			deadline := time.Now().Add(30 * time.Second)
			for {
				g := admin.do("GET", base+"/remote/assets", nil).want(t, 200, "")
				if m, _ := g.body["move"].(map[string]any); m != nil && m["direction"] == direction && m["state"] == "done" {
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("the move did not end: " + g.raw)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
		waitMoveState("in")
		admin.do("DELETE", base+"/remote/assets", nil).want(t, 409, "conflict")
		mv := admin.do("POST", base+"/remote/assets/move-back", nil).want(t, 202, "")
		if m := mv.body["move"].(map[string]any); m["direction"] != "back" || m["files"] != float64(1) {
			t.Fatal(mv.raw)
		}
		waitMoveState("back")
		if code, h, body := fileGet(admin, oldPath); code != 200 || body != "OLD" || !strings.HasPrefix(h.Get("ETag"), `"f-`) {
			t.Fatalf("after the move back: %d %q %v", code, body, h)
		}
		admin.do("POST", base+"/remote/assets/move-back", nil).want(t, 200, "")
		admin.do("DELETE", base+"/remote/assets", nil).want(t, 204, "")
		admin.do("GET", base+"/remote/assets", nil).want(t, 404, "not_found")
		if code, _, body := fileGet(admin, oldPath); code != 200 || body != "OLD" {
			t.Fatalf("after the disconnect: %d %q", code, body)
		}
	})
}

// Where the settings lock attachments to a repository they cannot be moved
// back: 409 conflict, naming the setting.
func TestMovingTheAttachmentsBackIsRefusedUnderALock(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		admin.upload(base, pid, "old.txt", []byte("OLD")).want(t, 201, "")
		admin.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
		admin.do("POST", base+"/remote/assets/move", nil).want(t, 202, "")
		admin.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "repository", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		r := admin.do("POST", base+"/remote/assets/move-back", nil).want(t, 409, "conflict")
		if cur, _ := r.body["current"].(map[string]any); cur["setting"] != "storage.assets" {
			t.Fatal(r.raw)
		}
	})
}

// A move back asked for while the server stops: 503 unavailable, nothing is
// recorded.
func TestAMoveBackAskedForWhileTheServerStopsAnswersUnavailable(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		admin.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
		admin.upload(base, pid, "new.txt", []byte("NEW")).want(t, 201, "") // goes to the repository
		a.h.Close()
		admin.do("POST", base+"/remote/assets/move-back", nil).want(t, 503, "unavailable")
	})
}
