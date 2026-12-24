package api_test

import (
	"math/rand"
	"net/http"
	"strings"
	"testing"

	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/connections/conntest"
	"petalbook.app/server/internal/forge/forgetest"
)

// Large attachments go from where they are to who reads them (Core's
// docs/api.md, "The attachment cache"), through the API and the public pages.

func film(n int) string {
	b := make([]byte, n)
	rand.New(rand.NewSource(7)).Read(b)
	return string(b)
}

const filmSize = 3 << 20 // over an eighth of a cache of 16 MiB

// passes reads a file in every way a reader does. path is that of the file;
// asked is how many requests the place it is in has had.
func passes(t *testing.T, a *acc, c *client, path, tag, want string, asked func() int) {
	t.Helper()
	code, h, body := fileGet(c, path)
	if code != 200 || body != want || h.Get("ETag") != tag || h.Get("Accept-Ranges") != "bytes" || h.Get("Content-Type") != "video/mp4" {
		t.Fatalf("whole: %d, %d bytes, %v", code, len(body), h)
	}
	for r, part := range map[string]string{"bytes=0-99": want[:100], "bytes=2000000-2000099": want[2_000_000:2_000_100], "bytes=3145000-": want[3145000:], "bytes=-10": want[len(want)-10:]} {
		code, h, body := fileGet(c, path, "Range", r)
		if code != 206 || body != part || !strings.HasSuffix(h.Get("Content-Range"), "/3145728") {
			t.Fatalf("%s: %d, %d bytes, %v", r, code, len(body), h)
		}
	}
	if code, h, _ := fileGet(c, path, "Range", "bytes=3145728-"); code != 416 || h.Get("Content-Range") != "bytes */3145728" {
		t.Fatalf("past the end: %d %v", code, h)
	}
	if code, _, body := fileGet(c, path, "Range", "bytes=0-9", "If-Range", `"other"`); code != 200 || len(body) != len(want) {
		t.Fatalf("If-Range: %d, %d bytes", code, len(body))
	}
	if r := c.do("HEAD", path, nil); r.code != 200 || r.resp.ContentLength != filmSize || r.raw != "" {
		t.Fatalf("HEAD: %d %v", r.code, r.resp.Header)
	}
	n := asked()
	if code, _, _ := fileGet(c, path, "If-None-Match", tag); code != 304 || asked() != n {
		t.Fatalf("a reader that has it: %d, asked %d times", code, asked()-n)
	}
	if got := a.mgr.AssetCache(); got.Total() != 0 || got.HeldBytes() != 0 {
		t.Fatalf("%d bytes are cached and %d held", got.Total(), got.HeldBytes())
	}
}

func TestLargeAttachmentsPassThroughFromAHost(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		admin, member := fgSetup(t, a, kind, f)
		admin.putSetting("storage.advanced.attachmentCacheBytes", 16<<20).want(t, 200, "")
		sid := member.do("POST", "/api/spaces", map[string]any{"name": "Own", "storage": fgSync(kind, map[string]any{"owner": "tang-h", "name": "own", "create": true, "assets": true})}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		rem := member.do("GET", base+"/remote/assets", nil).want(t, 200, "")
		repo := strings.TrimSuffix(strings.TrimPrefix(rem.body["url"].(string), f.URL+"/"), ".git")
		pid := member.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "x"}, "body": "hello"}).want(t, 201, "").body["id"].(string)
		want := film(filmSize)
		up := member.upload(base, pid, "film.mp4", []byte(want)).want(t, 201, "").body["path"].(string)
		path := base + "/files/" + strings.TrimPrefix(up, "/")
		tag := `"` + f.Files.Put(gitOut(t, f.BareDir(repo), "rev-parse", "main"), strings.TrimPrefix(strings.TrimPrefix(up, "/"), "assets/"), []byte(want)) + `"`
		a.mgr.AssetCache().DropSpace(sid)
		asked := func() int { return len(f.Files.Requests()) }

		passes(t, a, member, path, tag, want, asked)

		// Someone without access learns nothing, and the host is not asked.
		stranger, _, _ := a.addPerson(t, admin, "stranger", false)
		n := asked()
		for _, m := range []string{"GET", "HEAD"} {
			if r := stranger.do(m, path, nil); r.code != 404 && r.code != 403 || asked() != n {
				t.Fatalf("%s: %d, asked %d times", m, r.code, asked()-n)
			}
		}

		// A host in trouble: 503 with a time, nothing of what it said.
		for name, x := range map[string]struct {
			f     conntest.FileFaults
			retry string
		}{
			"500": {conntest.FileFaults{Status: 500, Body: "host-secret-text"}, "30"},
			"429": {conntest.FileFaults{Status: 429, Header: map[string]string{"Retry-After": "0"}, Body: "host-secret-text"}, "1"},
		} {
			f.Files.Fail(x.f)
			r := member.do("GET", path, nil).want(t, 503, "not_cached")
			if r.resp.Header.Get("Retry-After") != x.retry || strings.Contains(r.raw, "host-secret-text") || strings.Contains(r.raw, f.URL) {
				t.Fatalf("%s: %v %s", name, r.resp.Header, r.raw)
			}
		}
	})
}

func TestLargeAttachmentsPassThroughFromTheBucketAlsoOnPublicPages(t *testing.T) {
	t.Parallel()
	o := bucketOpts()
	o.api = pubOpts().api
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		fake := s3fake.New()
		defer fake.Close()
		root := a.setup("kazuha", pw)
		root.putSetting("storage.advanced.attachmentCacheBytes", 16<<20).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Films", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := root.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Watch"}, "body": "x"}).want(t, 201, "").body["id"].(string)
		want := film(filmSize)
		up := root.upload(base, pid, "film.mp4", []byte(want)).want(t, 201, "").body["path"].(string)
		pg := root.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		root.do("PUT", base+"/pages/"+pid, map[string]any{"meta": pg.body["meta"], "body": "[film](" + up + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
		fake.FailGets(&conntest.FileFaults{})
		a.mgr.AssetCache().DropSpace(sid)
		path := base + "/files/" + strings.TrimPrefix(up, "/")
		_, h, _ := fileGet(root, path)
		tag := h.Get("ETag")
		asked := func() int { return len(fake.Files().Requests()) }
		passes(t, a, root, path, tag, want, asked)

		goPublic(t, root, sid, "films", nil)
		pub := publishPage(t, a, root, sid, pid, "")["url"].(string)
		visitor := a.newClient("203.0.113.9")
		site := pub[strings.Index(pub, "/p/"):]
		_, _, page := fileGet(visitor, site)
		end := strings.Index(page, `.mp4"`)
		if end < 0 {
			t.Fatalf("no link to the film in %s", page)
		}
		href := page[strings.LastIndex(page[:end], `"`)+1 : end+4]
		if !strings.HasPrefix(href, "/") {
			href = "/p/films/" + strings.TrimLeft(href, "./")
		}
		passes(t, a, visitor, href, tag, want, asked)

		// A host in trouble is not a file that does not exist.
		fake.FailGets(&conntest.FileFaults{Status: 500, Body: "bucket-secret-text"})
		if code, h, body := fileGet(visitor, href); code != http.StatusServiceUnavailable || h.Get("Retry-After") == "" || strings.Contains(body, "secret") || h.Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %v %q", code, h, body)
		}
		// Taken back, it is not there, whatever the bucket does, which is not asked.
		root.do("PUT", base+"/pages/"+pid+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		n := asked()
		if code, _, _ := fileGet(visitor, href); code != 404 || asked() != n {
			t.Fatalf("not public any more: %d", code)
		}
	})
}
