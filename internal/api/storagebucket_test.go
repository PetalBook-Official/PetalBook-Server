package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/spaces"
)

// The site's bucket for attachments through the API (Core's docs/api.md,
// "Attachments in an S3-compatible bucket"), against a fake S3 server.

const bucketPath = "/api/admin/storage/bucket"

func bucketOpts() accOpts {
	return storageOpts(&netSwitch{}, func(o *spaces.Options) {
		o.Bucket = assetbucket.Options{MaxAttempts: 2, Backoff: func(int) time.Duration { return time.Millisecond }, RequestTimeout: 5 * time.Second}
		o.BucketRetry = func(int) time.Duration { return 50 * time.Millisecond }
	})
}

func bucketBody(fake *s3fake.Server) map[string]any {
	return map[string]any{"endpoint": fake.URL, "region": "eu-1", "bucket": s3fake.Bucket, "prefix": "pb/", "accessKey": s3fake.AccessKey, "secretKey": s3fake.SecretKey, "pathStyle": true}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// assetsOf is the storage.assets the Space object of the list says.
func assetsOf(t *testing.T, c *client, id string) string {
	t.Helper()
	for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
		if m := s.(map[string]any); m["id"] == id {
			if st, ok := m["storage"].(map[string]any); ok {
				a, _ := st["assets"].(string)
				return a
			}
		}
	}
	t.Fatalf("no space %s in the list", id)
	return ""
}

func TestTheSitesBucketThroughTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		fake := s3fake.New()
		defer fake.Close()
		root := a.setup("kazuha", pw)
		mia := a.addUser("mia", pw, "member")
		for _, m := range []string{"GET", "PUT", "DELETE"} {
			mia.do(m, bucketPath, bucketBody(fake)).want(t, 403, "forbidden")
		}
		mia.do("POST", bucketPath+"/check", nil).want(t, 403, "forbidden")

		root.do("GET", bucketPath, nil).want(t, 200, "")
		if g := root.do("GET", bucketPath, nil); g.body["bucket"] != nil {
			t.Fatal(g.raw)
		}
		root.do("POST", bucketPath+"/check", nil).want(t, 404, "not_found")
		root.do("DELETE", bucketPath, nil).want(t, 404, "not_found")

		// Wrong keys: the check fails, 422 with the reason, nothing is stored.
		wrong := bucketBody(fake)
		wrong["accessKey"], wrong["secretKey"] = "AKIAWRONGWRONGWRONG", "wrong-secret-material-xyz"
		r := root.do("PUT", bucketPath, wrong).want(t, 422, "bucket_check_failed")
		if r.body["reason"] == "" || strings.Contains(r.raw, "AKIAWRONG") || strings.Contains(r.raw, "wrong-secret-material") {
			t.Fatal(r.raw)
		}
		root.do("PUT", bucketPath, map[string]any{"endpoint": "http://s3.example.com", "bucket": "bucket-x", "accessKey": "a", "secretKey": "b"}).want(t, 400, "invalid")
		if g := root.do("GET", bucketPath, nil); g.body["bucket"] != nil {
			t.Fatal(g.raw)
		}

		put := root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		b := put.body["bucket"].(map[string]any)
		if b["endpoint"] != fake.URL || b["bucket"] != s3fake.Bucket || b["prefix"] != "pb/" || b["keySet"] != true || b["state"] != "ok" || b["checkedAt"] == nil ||
			b["spaces"] != float64(0) || b["bytes"] != float64(0) || b["pathStyle"] != true || b["region"] != "eu-1" {
			t.Fatal(put.raw)
		}
		for _, raw := range []string{put.raw, root.do("GET", bucketPath, nil).raw} {
			if strings.Contains(raw, s3fake.AccessKey) || strings.Contains(raw, s3fake.SecretKey) || strings.Contains(raw, "secretKey") && !strings.Contains(raw, "keySet") {
				t.Fatalf("a key is answered: %s", raw)
			}
		}
		if len(fake.Keys()) != 0 {
			t.Fatalf("the probe left %v", fake.Keys())
		}
		fake.SetDown(true)
		c := root.do("POST", bucketPath+"/check", nil).want(t, 200, "").body["bucket"].(map[string]any)
		if c["state"] != "failing" || c["reason"] == "" {
			t.Fatalf("%v", c)
		}
		fake.SetDown(false)
		if c := root.do("POST", bucketPath+"/check", nil).want(t, 200, "").body["bucket"].(map[string]any); c["state"] != "ok" {
			t.Fatalf("%v", c)
		}
		// Audited, without a key.
		rows := root.audit(t, "storage_bucket_changed")
		if len(rows) < 3 {
			t.Fatalf("%d audit rows", len(rows))
		}
		for _, r := range rows {
			if s := jsonText(r); strings.Contains(s, s3fake.AccessKey) || strings.Contains(s, s3fake.SecretKey) {
				t.Fatalf("an audit row has a key: %s", s)
			}
		}
		root.do("DELETE", bucketPath, nil).want(t, 204, "")
		root.do("GET", bucketPath, nil).want(t, 200, "")
		if g := root.do("GET", bucketPath, nil); g.body["bucket"] != nil {
			t.Fatal(g.raw)
		}
	})
}

// The choice, a space moved in and out, and the bucket that stays while a space is in it.
func TestAttachmentsInTheBucketThroughTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		noCooldown(t, a.st)
		fake := s3fake.New()
		defer fake.Close()
		root := a.setup("kazuha", pw)
		followed := func(name string) map[string]any {
			remote := filterRemote(t)
			pushVersions(t, remote, 1)
			return root.do("POST", "/api/spaces", map[string]any{"name": name, "remote": connectBody("file://" + remote)}).want(t, 201, "").body
		}
		sid := followed("Notes")["id"].(string)
		base := "/api/spaces/" + sid
		pid := root.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "one"}}).want(t, 201, "").body["id"].(string)
		old := root.upload(base, pid, "old.txt", []byte("OLD")).want(t, 201, "")

		// No bucket: a request for it is setting_restricted.
		root.do("POST", base+"/remote/assets/move", map[string]any{"to": "bucket"}).want(t, 409, "setting_restricted")
		root.do("POST", base+"/remote/assets/move", map[string]any{"to": "elsewhere"}).want(t, 400, "invalid")
		root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		if got := root.do("GET", "/api/settings", nil).want(t, 200, ""); !strings.Contains(got.raw, `"storage.assets"`) || strings.Contains(got.raw, `"allowed":["space","repository","bucket"]`) {
			t.Fatalf("bucket is offered without a bucket: %s", got.raw)
		}
		if got := assetsOf(t, root, followed("Without")["id"].(string)); got != "space" {
			t.Fatalf("storage.assets is %q without a bucket", got)
		}

		root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		if got := root.do("GET", "/api/settings", nil).want(t, 200, ""); !strings.Contains(got.raw, `"bucket"`) {
			t.Fatalf("bucket is not offered with a bucket: %s", got.raw)
		}
		// With the default bucket, a new space keeps its attachments there.
		nsp := followed("Fresh")
		if got := assetsOf(t, root, nsp["id"].(string)); got != "bucket" {
			t.Fatalf("storage.assets is %q", got)
		}
		// A space with no remote keeps its attachments on the server's disk, with no error.
		if local := root.do("POST", "/api/spaces", map[string]any{"name": "Local"}).want(t, 201, ""); assetsOf(t, root, local.body["id"].(string)) != "disk" {
			t.Fatal(local.raw)
		}
		nbase := "/api/spaces/" + nsp["id"].(string)
		npid := root.do("POST", nbase+"/pages", map[string]any{"meta": map[string]any{"title": "n"}}).want(t, 201, "").body["id"].(string)
		nup := root.upload(nbase, npid, "n.txt", []byte("NEW")).want(t, 201, "")
		if len(fake.Keys()) != 1 || !strings.HasPrefix(fake.Keys()[0], "pb/"+nsp["id"].(string)+"/") {
			t.Fatalf("the bucket has %v", fake.Keys())
		}
		code, _, body := fileGet(root, nbase+"/files/"+strings.TrimPrefix(nup.body["path"].(string), "/"))
		if code != 200 || body != "NEW" {
			t.Fatalf("%d %q", code, body)
		}

		// The first space moves in; the bucket cannot be removed while spaces are there.
		mv := root.do("POST", base+"/remote/assets/move", map[string]any{"to": "bucket"}).want(t, 202, "")
		if m := mv.body["move"].(map[string]any); m["direction"] != "in" || m["files"] != float64(1) {
			t.Fatal(mv.raw)
		}
		waitFor(t, "the move in", func() bool {
			m, _ := root.do("GET", base+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["state"] == "done"
		})
		if code, _, body := fileGet(root, base+"/files/"+strings.TrimPrefix(old.body["path"].(string), "/")); code != 200 || body != "OLD" {
			t.Fatalf("%d %q", code, body)
		}
		g := root.do("GET", bucketPath, nil).body["bucket"].(map[string]any)
		if g["spaces"] != float64(2) || g["bytes"].(float64) != 6 {
			t.Fatalf("%v", g)
		}
		root.do("DELETE", bucketPath, nil).want(t, 409, "in_use")
		root.do("PUT", bucketPath, func() map[string]any { b := bucketBody(fake); b["prefix"] = "other/"; return b }()).want(t, 409, "in_use")
		// A repository that cannot be reached changes nothing.
		root.do("PUT", base+"/remote/assets", map[string]any{"url": "https://example.test/x.git", "credential": map[string]any{"type": "token", "token": "t"}}).want(t, 503, "unavailable")

		// And back: the objects are deleted once the space has everything.
		root.do("POST", base+"/remote/assets/move-back", nil).want(t, 202, "")
		waitFor(t, "the move back", func() bool {
			m, _ := root.do("GET", base+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["direction"] == "back" && m["state"] == "done"
		})
		waitFor(t, "the deletes", func() bool {
			for _, k := range fake.Keys() {
				if strings.HasPrefix(k, "pb/"+sid+"/") {
					return false
				}
			}
			return true
		})
		if code, _, body := fileGet(root, base+"/files/"+strings.TrimPrefix(old.body["path"].(string), "/")); code != 200 || body != "OLD" {
			t.Fatalf("%d %q", code, body)
		}
	})
}

// While it cannot be read whether the site has a bucket, a space that would keep its
// attachments there is not made: one made without it would have them in its repository.
func TestNoSpaceIsMadeWhileTheBucketCannotBeRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		fake := s3fake.New()
		defer fake.Close()
		root := a.setup("kazuha", pw)
		root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		count := func() (n int) {
			t.Helper()
			if err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM spaces`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		rename := func(from, to string) {
			t.Helper()
			if _, err := a.st.Q().Exec(t.Context(), `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
				t.Fatal(err)
			}
		}
		before := count() // and nothing has asked for the bucket yet: the answer is kept
		body := map[string]any{"name": "Films", "remote": connectBody("file://" + remote)}
		rename("site_bucket", "site_bucket_away")
		root.do("POST", "/api/spaces", body).want(t, 503, "unavailable")
		rename("site_bucket_away", "site_bucket")
		if n := count(); n != before {
			t.Fatalf("%d spaces, %d before", n, before)
		}
		root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		id := root.do("POST", "/api/spaces", body).want(t, 201, "").body["id"].(string)
		if got := assetsOf(t, root, id); got != "bucket" {
			t.Fatal(got)
		}
	})
}
