package api_test

import (
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

		// A host in trouble: 503 with a time, nothing of what it said. The limit
		// comes last: while it lasts the host is not asked.
		for _, x := range []struct {
			f     conntest.FileFaults
			retry string
		}{
			{conntest.FileFaults{Status: 500, Body: "host-secret-text"}, "30"},
			{conntest.FileFaults{Status: 429, Header: map[string]string{"Retry-After": "600"}, Body: "host-secret-text"}, "600"},
		} {
			f.Files.Fail(x.f)
			r := member.do("GET", path, nil).want(t, 503, "not_cached")
			if r.resp.Header.Get("Retry-After") != x.retry || strings.Contains(r.raw, "host-secret-text") || strings.Contains(r.raw, f.URL) {
				t.Fatalf("%d: %v %s", x.f.Status, r.resp.Header, r.raw)
			}
		}
		// Git still has the file meanwhile.
		n = asked()
		if code, _, body := fileGet(member, path); code != 200 || body != want || asked() != n {
			t.Fatalf("while the host limits: %d, %d bytes, asked %d times", code, len(body), asked()-n)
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

		// The page shared by a link.
		link, key := linkOf(t, root.do("PUT", base+"/pages/"+pid+"/sharing", pageGeneral("anyone")).want(t, 200, ""))
		guest := a.newClient("203.0.113.10")
		guest.openLink(link, key).want(t, 200, "")
		raw := guest.do("GET", sharedPath(sid, pid, ""), nil).want(t, 200, "").raw
		end = strings.Index(raw, `.mp4`)
		if end < 0 {
			t.Fatalf("no link to the film in %s", raw)
		}
		shared := sharedPath(sid, pid, "/files/"+raw[strings.LastIndex(raw[:end], "assets/"):end+4])
		passes(t, a, guest, shared, tag, want, asked)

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

		fake.FailGets(&conntest.FileFaults{})
		// Somebody from outside who edits it: the file of the page, one they have just uploaded, which is nobody
		// else's to read yet, and the same once the text names it.
		general := func(access string) {
			root.do("PUT", base+"/pages/"+pid+"/sharing", map[string]any{"who": "signedIn", "access": access}).want(t, 200, "")
		}
		general("edit")
		link, key = linkOf(t, root.do("GET", base+"/pages/"+pid+"/sharing", nil).want(t, 200, ""))
		otto, vera := a.addUser("otto", pw, "member"), a.addUser("vera", pw, "member")
		for _, c := range []*client{otto, vera} {
			c.openLink(link, key).want(t, 200, "")
		}
		passes(t, a, otto, shared, tag, want, asked)
		cut := film(filmSize + 1)[1:]
		at := otto.do("POST", sharedPath(sid, pid, "/assets?name=cut.mp4"), cut, "Content-Type", "application/octet-stream").want(t, 201, "").body["path"].(string)
		a.mgr.AssetCache().DropSpace(sid)
		theirs := sharedPath(sid, pid, "/files"+at)
		_, h, _ = fileGet(otto, theirs)
		cutTag := h.Get("ETag")
		passes(t, a, otto, theirs, cutTag, cut, asked)
		refused := func(c *client, p string) {
			t.Helper()
			n := asked()
			for _, r := range []string{"", "bytes=0-99"} {
				if code, _, _ := fileGet(c, p, "Range", r); code != 404 || asked() != n {
					t.Fatalf("%s: %d, asked %d times", p, code, asked()-n)
				}
			}
		}
		refused(vera, theirs)
		now := otto.do("GET", sharedPath(sid, pid, ""), nil).want(t, 200, "")
		otto.do("PUT", sharedPath(sid, pid, ""), map[string]any{"baseRev": now.body["rev"], "body": now.body["body"].(string) + "\n\n[cut](" + at + ")\n"}).want(t, 200, "")
		passes(t, a, vera, theirs, cutTag, cut, asked)
		// Only to read, they have the files of the text; with nothing, none, from the next request on.
		general("read")
		passes(t, a, otto, theirs, cutTag, cut, asked)
		root.do("PUT", base+"/pages/"+pid+"/sharing", pageGeneral("members")).want(t, 200, "")
		refused(otto, theirs)
		refused(otto, shared)
		refused(guest, shared)
	})
}

// With a cache that keeps nothing, what reads attachments without a reader
// still has them: the export, GitHub Pages, and the move out of the bucket.
func TestExportsPublishingAndMovesWithACacheThatKeepsNothing(t *testing.T) {
	t.Parallel()
	o := bucketOpts()
	o.github, o.api = true, pagesOpts().api
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		fake := s3fake.New()
		defer fake.Close()
		e := pagesSetup(t, a, true)
		e.admin.putSetting("storage.advanced.attachmentCacheMode", "none").want(t, 200, "")
		e.admin.putSetting("storage.advanced.attachmentCacheBytes", 16<<20).want(t, 200, "")
		e.admin.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		e.admin.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		e.sid = e.owner.do("POST", "/api/spaces", map[string]any{"name": "Held", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		e.put(t, e.target(nil), map[string]any{"index": true}).want(t, 200, "")
		id := mkPage(t, e.owner, e.sid, "Alpha", "x", nil)
		pic, movie := "\x89PNG\x00picture", film(filmSize)
		body := "![p](" + uploadAsset(t, e.owner, e.sid, id, "p.png", []byte(pic)) + ")\n[film](" + uploadAsset(t, e.owner, e.sid, id, "film.mp4", []byte(movie)) + ")\n"
		setBody(t, e, id, body)
		cache := a.mgr.AssetCache()
		cache.DropSpace(e.sid)

		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		sent := func(ext, want string) bool {
			for p, b := range e.files() {
				if strings.HasSuffix(p, ext) && string(b) == want {
					return true
				}
			}
			return false
		}
		eventually(t, "the site with both files", func() bool { return sent(".png", pic) && sent(".mp4", movie) && settled(t, e) })

		cache.DropSpace(e.sid)
		job := e.owner.do("POST", "/api/spaces/"+e.sid+"/exports", map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if row := waitMyExport(t, e.owner, job); row["state"] != "ready" {
			t.Fatalf("%v", row)
		}
		r := e.owner.do("GET", "/api/exports/"+job+"/download", nil).want(t, 200, "")
		found := 0
		for name, b := range unzipped(t, []byte(r.raw)) {
			if strings.HasSuffix(name, ".png") && b == pic || strings.HasSuffix(name, ".mp4") && b == movie {
				found++
			}
		}
		if found != 2 {
			t.Fatalf("the export has %d of the two files", found)
		}
		if n := cache.Total(); n != 0 {
			t.Fatalf("%d bytes are kept", n)
		}

		base := "/api/spaces/" + e.sid
		cache.DropSpace(e.sid)
		e.owner.do("POST", base+"/remote/assets/move-back", nil).want(t, 202, "")
		waitFor(t, "the move back", func() bool {
			m, _ := e.owner.do("GET", base+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["direction"] == "back" && m["state"] == "done"
		})
		if g := gitOut(t, remote, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(g, ".mp4") || !strings.Contains(g, ".png") {
			t.Fatalf("the space's repository has %s", g)
		}
	})
}

// A reader slower than the server's limit for an answer gets the whole of a
// file that passes through, and the server holds none of it meanwhile.
func TestAReaderSlowerThanTheWriteTimeout(t *testing.T) {
	t.Parallel()
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		fake := s3fake.New()
		defer fake.Close()
		root := a.setup("kazuha", pw)
		root.putSetting("storage.advanced.attachmentCacheMode", "none").want(t, 200, "")
		root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "S", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		pid := mkPage(t, root, sid, "P", "x", nil)
		want := film(9 << 20)
		path := "/api/spaces/" + sid + "/files/" + strings.TrimPrefix(uploadAsset(t, root, sid, pid, "film.mp4", []byte(want)), "/")
		a.mgr.AssetCache().DropSpace(sid)

		srv := httptest.NewUnstartedServer(a.h)
		srv.Config.WriteTimeout = 500 * time.Millisecond
		srv.Listener = smallBuffers{srv.Listener}
		srv.Start()
		defer srv.Close()
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Host = strings.TrimPrefix(a.public, "https://")
		for _, ck := range root.cookies {
			req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		first := make([]byte, 64<<10)
		if _, err := io.ReadFull(res.Body, first); err != nil || res.StatusCode != 200 {
			t.Fatal(res.StatusCode, err)
		}
		time.Sleep(1500 * time.Millisecond) // three times the limit
		rest, err := io.ReadAll(res.Body)
		if err != nil || string(first)+string(rest) != want {
			t.Fatalf("%d bytes of %d: %v", len(first)+len(rest), len(want), err)
		}
	})
}

// smallBuffers keeps the system from taking a whole file off the server's hands.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if t, ok := c.(*net.TCPConn); ok {
		_ = t.SetWriteBuffer(64 << 10)
	}
	return c, err
}
