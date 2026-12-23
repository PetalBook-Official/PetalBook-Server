package api_test

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/assetbucket/s3fake"
)

// While a push waits for an attachment its target may go to another space, or
// the site may be taken down: what was built before that is not pushed.
func TestWhatWasBuiltBeforeTheTargetWentIsNotPushed(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"another space has it", "another space has it, the first moved to another branch", "taken down"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			var arm atomic.Bool
			in, goOn := make(chan struct{}, 4), make(chan struct{}, 4)
			opts := pagesOpts(func(o *api.Options) {
				o.PagesAssetFault = func(string) error {
					if arm.CompareAndSwap(true, false) {
						in <- struct{}{}
						<-goOn
					}
					return nil
				}
			})
			eachAccounts(t, opts, func(t *testing.T, a *acc) {
				var none atomic.Bool
				var first atomic.Value
				e, alpha, _ := withPictures(t, a, &none, &first)
				eventually(t, "the first site", func() bool { return e.files()["beta/index.html"] != nil && settled(t, e) })
				if how == "taken down" {
					e.put(t, e.target(nil), map[string]any{"index": true, "site": true, "slug": "wait-notes"}).want(t, 200, "")
					a.h.WaitPublic()
				}
				b := *e
				b.sid = e.owner.do("POST", "/api/spaces", map[string]any{"name": "Second"}).want(t, 201, "").body["id"].(string)
				arm.Store(true)
				setBody(t, e, alpha, "WITHDRAWN")
				<-in
				if how == "taken down" {
					before := len(a.fake.GitData().Commits("tang-gh", "site", "gh-pages"))
					e.takeDown(t)
					goOn <- struct{}{}
					a.h.WaitPublic()
					if n := len(e.files()); n != 0 {
						t.Fatalf("%d files after the takedown", n)
					}
					if n := len(a.fake.GitData().Commits("tang-gh", "site", "gh-pages")) - before; n != 1 {
						t.Errorf("%d pushes after the takedown, not only the removal", n)
					}
					return
				}
				if how == "another space has it" {
					e.put(t, nil, nil).want(t, 200, "")
				} else {
					e.put(t, e.target(map[string]any{"branch": "other"}), map[string]any{"index": true}).want(t, 200, "")
				}
				eventually(t, "the removal", func() bool { return e.files()["alpha/index.html"] == nil })
				b.put(t, b.target(nil), map[string]any{"index": true}).want(t, 200, "")
				id := mkPage(t, b.owner, b.sid, "Gamma", "text", nil)
				b.owner.do("PUT", "/api/spaces/"+b.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
				eventually(t, "the second site", func() bool { return b.files()["gamma/index.html"] != nil && settled(t, &b) })
				goOn <- struct{}{}
				a.h.WaitPublic()
				a.h.SweepPages()
				a.h.WaitPublic()
				if f := e.files(); f["gamma/index.html"] == nil || f["alpha/index.html"] != nil {
					t.Fatalf("the other space's site was replaced: %v", keysOf(f))
				}
			})
		})
	}
}

func keysOf(m map[string][]byte) (out []string) {
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Attachments that left the cache between building and sending are fetched
// again; when they cannot be, the push goes out without them after one more
// round, not after one for each.
func TestAttachmentsThatLeaveTheCacheWhileSending(t *testing.T) {
	t.Parallel()
	var down, evict atomic.Bool
	var drop atomic.Value
	var dropped sync.Map
	o := bucketOpts()
	p := pagesOpts(func(o *api.Options) {
		o.PagesFetchBudget = time.Hour // spent by no wait before the sending
		o.PagesReadFault = func(rel string) error {
			if evict.Load() {
				if _, before := dropped.LoadOrStore(rel, true); !before {
					drop.Load().(func())()
				}
			}
			return nil
		}
	})
	o.github, o.api = true, p.api
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		down.Store(false)
		evict.Store(false)
		dropped.Clear()
		fake := s3fake.New()
		defer fake.Close()
		to, _ := url.Parse(fake.URL)
		rp := httputil.NewSingleHostReverseProxy(to)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if down.Load() && r.Method == "GET" && !r.URL.Query().Has("list-type") {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			rp.ServeHTTP(w, r)
		}))
		defer proxy.Close()
		e := pagesSetup(t, a, true)
		body := bucketBody(fake)
		body["endpoint"] = proxy.URL
		e.admin.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		e.admin.do("PUT", bucketPath, body).want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		e.sid = e.owner.do("POST", "/api/spaces", map[string]any{"name": "Held", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		drop.Store(func() { a.mgr.AssetCache().DropSpace(e.sid) })
		e.put(t, e.target(nil), map[string]any{"index": true}).want(t, 200, "")
		g := a.fake.GitData()
		with := func(title string) string {
			id := mkPage(t, e.owner, e.sid, title, "x", nil)
			text := ""
			for _, n := range strings.Split("a b c d e f g h i j k l", " ") {
				text += "![" + n + "](" + uploadAsset(t, e.owner, e.sid, id, n+".png", []byte("\x89PNG\x00"+title+n)) + ")\n"
			}
			setBody(t, e, id, text)
			return id
		}
		one := with("One")
		publish := func(id string) {
			e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		}
		eventually(t, "a quiet start", func() bool { return settled(t, e) })

		evict.Store(true)
		refs := g.Count("getref")
		publish(one)
		eventually(t, "the pictures of the first page", func() bool { return pictures(e) == 12 && settled(t, e) })
		if n := g.Count("getref") - refs; n > 12 {
			t.Errorf("the branch was read %d times for 12 pictures", n)
		}

		// The bucket goes away when the first picture is sent.
		two := with("Two")
		a.h.WaitPublic()
		drop.Store(func() { down.Store(true); a.mgr.AssetCache().DropSpace(e.sid) })
		refs = g.Count("getref")
		publish(two)
		eventually(t, "the second page", func() bool { return e.files()["two/index.html"] != nil })
		if n := g.Count("getref") - refs; n > 12 {
			t.Errorf("the branch was read %d times for one page", n)
		}
		down.Store(false)
		evict.Store(false)
		eventually(t, "its pictures", func() bool { return pictures(e) == 24 && settled(t, e) })
	})
}

// A picture that is to stay on the site while it cannot be read, but was taken
// off the branch by someone, is said to be missing.
func TestAKeptPictureTakenOffTheBranchIsListed(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked)), func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		var gone []string
		for p := range e.files() {
			if strings.HasSuffix(p, ".png") {
				gone = append(gone, p)
			}
		}
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", nil, gone, "theirs")
		editBody(t, e, beta, "hello")
		eventually(t, "the push", func() bool { return strings.Contains(string(e.files()["beta/index.html"]), "hello") })
		if strings.Contains(string(e.files()["alpha/index.html"]), "<img") || len(e.notPublished(t)) != 1 {
			t.Errorf("a picture that is not there: %v", e.notPublished(t))
		}
		fail.Store(false)
		eventually(t, "the picture is back", func() bool { return pictures(e) == 1 && settled(t, e) })
	})
}
