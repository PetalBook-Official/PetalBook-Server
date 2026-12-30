package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/assetbucket/s3fake"
)

// lostAnswer sends a request and, when armed, loses the answer to the move of a
// branch: GitHub has done it and the server does not know.
type lostAnswer struct{ arm *atomic.Bool }

func (l lostAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && r.Method == "PATCH" && strings.Contains(r.URL.Path, "/git/refs/") && l.arm.CompareAndSwap(true, false) {
		res.Body.Close()
		return nil, errors.New("connection reset")
	}
	return res, err
}

func editBody(t *testing.T, e *pagesEnv, id, body string) {
	t.Helper()
	setBody(t, e, id, body)
	e.a.h.WaitPublic()
}

func unpublish(t *testing.T, e *pagesEnv, id string) {
	t.Helper()
	e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 200, "")
	e.a.h.WaitPublic()
}

func settled(t *testing.T, e *pagesEnv) bool {
	g := e.gh(t)
	return g["state"] == "idle" && g["lastError"] == nil
}

// A push that fails as the branch is moved, whether or not the move was made,
// leaves nothing on the site that a later withdrawal does not take away.
func TestAFailedMoveOfTheBranchStrandsNothing(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"refused", "twice", "answer lost", "stopped before the record"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			var arm atomic.Bool
			opts := pagesOpts(func(o *api.Options) {
				o.PagesHTTP = &http.Client{Transport: lostAnswer{&arm}}
				if how == "stopped before the record" {
					o.PagesHTTP = nil
					o.PagesRecordFault = func(stage string) error {
						if stage == "final" && arm.CompareAndSwap(true, false) {
							return errors.New("stopped")
						}
						return nil
					}
				}
			})
			eachAccounts(t, opts, func(t *testing.T, a *acc) {
				arm.Store(false)
				e := pagesSetup(t, a, true)
				e.put(t, e.target(nil), map[string]any{"index": true}).want(t, 200, "")
				id := e.publish(t, "Beta", "SECRET")
				eventually(t, "the page", func() bool { return e.files()["beta/index.html"] != nil && settled(t, e) })
				switch how {
				case "refused":
					a.fake.GitData().Fail("ref", 502)
				case "twice":
					a.fake.GitData().Fail("ref", 502, 502)
				default:
					arm.Store(true)
				}
				editBody(t, e, id, "SECRET two")
				eventually(t, "the change", func() bool {
					return strings.Contains(string(e.files()["beta/index.html"]), "SECRET two") && settled(t, e)
				})
				if n := e.notPublished(t); len(n) != 0 {
					t.Errorf("our own files: %v", n)
				}
				unpublish(t, e, id)
				eventually(t, "the withdrawal", func() bool {
					return e.files()["beta/index.html"] == nil && !strings.Contains(string(e.files()["index.html"]), "Beta") && settled(t, e)
				})
			})
		})
	}
}

// A takedown, and the target turned off, right after such a failure take
// everything away.
func TestARemovalAfterAFailedMoveTakesEverything(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"takedown", "target off"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			opts := pagesOpts(func(o *api.Options) {
				o.PagesBackoff = func(int) time.Duration { return time.Hour }
			})
			eachAccounts(t, opts, func(t *testing.T, a *acc) {
				e := pagesSetup(t, a, true)
				on := map[string]any{"index": true}
				if how == "takedown" {
					on["site"], on["slug"] = true, "record-notes"
				}
				e.put(t, e.target(nil), on).want(t, 200, "")
				id := e.publish(t, "Beta", "SECRET")
				eventually(t, "the page", func() bool { return e.files()["beta/index.html"] != nil && settled(t, e) })
				a.fake.GitData().Fail("ref", 502)
				editBody(t, e, id, "SECRET two")
				eventually(t, "the failure", func() bool { return e.gh(t)["lastError"] != nil })
				if how == "takedown" {
					e.takeDown(t)
				} else {
					e.put(t, nil, map[string]any{"site": true, "slug": "record-notes"}).want(t, 200, "")
				}
				eventually(t, "the removal", func() bool { return e.files()["beta/index.html"] == nil && e.files()["index.html"] == nil })
			})
		})
	}
}

// What someone else put at a path between a failed push and the next one is
// neither overwritten nor removed.
func TestSomeoneElsesChangeAfterAFailedMoveStays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(func(o *api.Options) { o.PagesBackoff = func(int) time.Duration { return time.Hour } }), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := e.publish(t, "Beta", "one")
		eventually(t, "the page", func() bool { return e.files()["beta/index.html"] != nil && settled(t, e) })
		a.fake.GitData().Fail("ref", 502)
		editBody(t, e, id, "two")
		eventually(t, "the failure", func() bool { return e.gh(t)["lastError"] != nil })
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{"beta/index.html": []byte("THEIRS")}, nil, "theirs")
		editBody(t, e, id, "three")
		eventually(t, "the report", func() bool { return leftFor(t, e, "changed") && settled(t, e) })
		unpublish(t, e, id)
		eventually(t, "the withdrawal", func() bool { return settled(t, e) })
		if got := string(e.files()["beta/index.html"]); got != "THEIRS" {
			t.Errorf("%q", got)
		}
	})
}

// A record of a push that never landed does not make an attachment count as on
// the site.
func TestAnAttachmentOfAPushThatDidNotLandIsNotTakenAsThere(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"replaced", "new", "read again"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			var fail, arm atomic.Bool
			var alpha atomic.Value
			var asked, reads atomic.Int32
			opts := pagesOpts(alphaFault(&fail, &alpha, &asked), func(o *api.Options) {
				o.PagesBackoff = func(int) time.Duration { return 100 * time.Millisecond }
				o.PagesReadFault = func(string) error {
					switch {
					case !arm.Load():
					case how == "read again" && reads.Add(1) == 2:
						fail.Store(true)
						return errors.New("gone")
					case how != "read again":
						fail.Store(true) // unreadable from the retry on
					}
					return nil
				}
			})
			eachAccounts(t, opts, func(t *testing.T, a *acc) {
				fail.Store(false)
				arm.Store(false)
				reads.Store(0)
				alpha.Store("")
				e := pagesSetup(t, a, true)
				keptInItsFiles(t, a, e.sid)
				e.enable(t, e.target(nil))
				id := mkPage(t, e.owner, e.sid, "Alpha", "x", nil)
				alpha.Store(id)
				up := uploadAsset(t, e.owner, e.sid, id, "pic.png", []byte("PICTURE"))
				setBody(t, e, id, "![it]("+up+")")
				a.h.WaitPublic()
				publish := func() {
					e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
					a.h.WaitPublic()
				}
				switch how {
				case "new":
					arm.Store(true)
					a.fake.GitData().Fail("ref", 502)
					publish()
				case "read again":
					arm.Store(true)
					a.fake.GitData().Fail("ref", 422)
					publish()
				case "replaced":
					publish()
					eventually(t, "the picture", func() bool { return pictures(e) == 1 && settled(t, e) })
					found := assetFiles(a.dir, e.sid, id)
					arm.Store(true)
					a.fake.GitData().Fail("ref", 502)
					overwrite(t, found, "REPLACED")
					editBody(t, e, id, "more ![it]("+up+")")
				}
				eventually(t, "the page without it", func() bool {
					p := e.files()["alpha/index.html"]
					return p != nil && !strings.Contains(string(p), "<img") && pictures(e) == 0 && leftFor(t, e, "unavailable")
				})
				// And so it stays through further tries.
				at := asked.Load()
				eventually(t, "more tries", func() bool { return asked.Load() >= at+3 })
				if p := string(e.files()["alpha/index.html"]); strings.Contains(p, "<img") || !leftFor(t, e, "unavailable") {
					t.Errorf("%s %v", p, e.notPublished(t))
				}
			})
		})
	}
}

// A picture the branch had already is kept like one the server wrote.
func TestAnAdoptedAttachmentStaysWhileItCannotBeHad(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked)), func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := mkPage(t, e.owner, e.sid, "Alpha", "x", nil)
		alpha.Store(id)
		up := uploadAsset(t, e.owner, e.sid, id, "pic.png", []byte("PICTURE"))
		setBody(t, e, id, "![it]("+up+")")
		a.h.WaitPublic()
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", map[string][]byte{"assets/" + id + "/" + path.Base(up): []byte("PICTURE")}, nil, "theirs")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		eventually(t, "the page", func() bool { return e.files()["alpha/index.html"] != nil && settled(t, e) })
		fail.Store(true)
		editBody(t, e, id, "more ![it]("+up+")")
		eventually(t, "the change", func() bool { return strings.Contains(string(e.files()["alpha/index.html"]), "more") })
		if p := string(e.files()["alpha/index.html"]); !strings.Contains(p, "<img") || leftFor(t, e, "unavailable") {
			t.Errorf("%s %v", p, e.notPublished(t))
		}
	})
}

// Turning the target off and on again brings the site back, and what was waited
// for before does not count.
func TestTurningTheTargetOffAndOnBringsTheSiteBack(t *testing.T) {
	t.Parallel()
	for _, away := range []bool{false, true} {
		t.Run(map[bool]string{false: "all there", true: "an attachment away"}[away], func(t *testing.T) {
			t.Parallel()
			var fail atomic.Bool
			var alpha atomic.Value
			var asked atomic.Int32
			eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked), func(o *api.Options) {
				o.PagesBackoff = func(int) time.Duration { return time.Hour }
			}), func(t *testing.T, a *acc) {
				fail.Store(false)
				alpha.Store("")
				e := pagesSetup(t, a, true)
				on := map[string]any{"index": true, "site": true, "slug": "off-on-notes"}
				e.put(t, e.target(nil), on).want(t, 200, "")
				id := mkPage(t, e.owner, e.sid, "Alpha", "x", nil)
				alpha.Store(id)
				up := uploadAsset(t, e.owner, e.sid, id, "pic.png", []byte("PICTURE"))
				setBody(t, e, id, "![it]("+up+")")
				e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
				a.h.WaitPublic()
				eventually(t, "the page", func() bool { return e.files()["alpha/index.html"] != nil && pictures(e) == 1 })
				if away {
					fail.Store(true)
					editBody(t, e, id, "more ![it]("+up+")")
					eventually(t, "waiting", func() bool { return e.gh(t)["state"] == "waiting" })
				}
				e.put(t, nil, on).want(t, 200, "")
				eventually(t, "the removal", func() bool { return e.files()["alpha/index.html"] == nil })
				if away {
					a.clock.Advance(3 * 24 * time.Hour)
				}
				e.put(t, e.target(nil), on).want(t, 200, "")
				eventually(t, "the site again", func() bool { return e.files()["alpha/index.html"] != nil })
				if n := failures(t, e); n != 0 {
					t.Errorf("%d notices", n)
				}
			})
		})
	}
}

func failures(t *testing.T, e *pagesEnv) int {
	t.Helper()
	items, _ := e.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "").body["items"].([]any)
	return len(items)
}

// A try that is due asks only for what is waited for, and each attachment has
// its own day before the owners are told.
func TestADueTryAsksOnlyForWhatIsWaitedForAndCountsEachItsDay(t *testing.T) {
	t.Parallel()
	var down, asked sync.Map // by page id
	count := func(id string) int32 {
		n, _ := asked.LoadOrStore(id, new(atomic.Int32))
		return n.(*atomic.Int32).Load()
	}
	opts := pagesOpts(func(o *api.Options) {
		o.PagesAssetFault = func(rel string) error {
			id := strings.Split(rel, "/")[1]
			n, _ := asked.LoadOrStore(id, new(atomic.Int32))
			n.(*atomic.Int32).Add(1)
			if _, ok := down.Load(id); ok {
				return &space.UnavailableError{Msg: "not now"}
			}
			return nil
		}
	})
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		down.Clear()
		var none atomic.Bool
		var first atomic.Value
		e, alpha, beta := withPictures(t, a, &none, &first)
		down.Store(alpha, true)
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+beta, nil).want(t, 200, "")
		editBody(t, e, beta, "one "+pg.body["body"].(string))
		eventually(t, "the change", func() bool { return strings.Contains(string(e.files()["beta/index.html"]), "one ") })
		eventually(t, "a try", func() bool { return e.gh(t)["state"] == "waiting" })
		other, at := count(beta), count(alpha)
		eventually(t, "more tries", func() bool { return count(alpha) >= at+5 })
		if got := count(beta); got != other {
			t.Errorf("the other attachment was asked for %d times by tries that changed nothing", got-other)
		}
		a.clock.Advance(23 * time.Hour)
		down.Store(beta, true)
		down.Delete(alpha)
		eventually(t, "the other one waited for", func() bool { n := count(beta); return n >= other+3 })
		a.clock.Advance(2 * time.Hour)
		at = count(beta)
		eventually(t, "more tries", func() bool { return count(beta) >= at+3 })
		if n := failures(t, e); n != 0 {
			t.Fatalf("told of an attachment away for two hours: %d", n)
		}
		a.clock.Advance(23 * time.Hour)
		eventually(t, "told of it after its day", func() bool { return failures(t, e) == 1 })
		down.Store(alpha, true)
		editBody(t, e, beta, "two "+pg.body["body"].(string))
		eventually(t, "both waited for", func() bool { return strings.Contains(string(e.files()["beta/index.html"]), "two ") })
		a.clock.Advance(25 * time.Hour)
		eventually(t, "told of the second", func() bool { return failures(t, e) == 2 })
	})
}

// A push waits for attachments only so long, all of them together: a bucket
// that does not answer does not keep a withdrawn page on the site, and what is
// at hand goes out.
func TestABucketThatHangsDoesNotHoldAPush(t *testing.T) {
	t.Parallel()
	var hang atomic.Bool
	release := make(chan struct{})
	o := bucketOpts()
	p := pagesOpts(func(o *api.Options) {
		o.PagesFetchBudget = 200 * time.Millisecond
		// Each try waits for its budget. The next must not be due before the state of the last is stored (a few
		// milliseconds, more on a busy database): the pushes would never rest, and WaitPublic never return.
		o.PagesBackoff = func(int) time.Duration { return time.Second }
	})
	o.github, o.api = true, p.api
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		hang.Store(false)
		fake := s3fake.New()
		defer fake.Close()
		to, _ := url.Parse(fake.URL)
		rp := httputil.NewSingleHostReverseProxy(to)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hang.Load() && r.Method == "GET" && !r.URL.Query().Has("list-type") {
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return
			}
			rp.ServeHTTP(w, r)
		}))
		defer proxy.Close()
		defer hang.Store(false)
		e := pagesSetup(t, a, true)
		body := bucketBody(fake)
		body["endpoint"] = proxy.URL
		e.admin.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		e.admin.do("PUT", bucketPath, body).want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		e.sid = e.owner.do("POST", "/api/spaces", map[string]any{"name": "Held", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		e.put(t, e.target(nil), map[string]any{"index": true}).want(t, 200, "")
		id := mkPage(t, e.owner, e.sid, "Alpha", "x", nil)
		text := ""
		for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
			text += "![" + n + "](" + uploadAsset(t, e.owner, e.sid, id, n+".png", []byte("PICTURE "+n)) + ")\n"
		}
		setBody(t, e, id, text)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		beta := e.publish(t, "Beta", "SECRET")
		eventually(t, "the site", func() bool { return pictures(e) == 6 && e.files()["beta/index.html"] != nil && settled(t, e) })
		a.mgr.AssetCache().DropSpace(e.sid)
		added := uploadAsset(t, e.owner, e.sid, id, "g.png", []byte("PICTURE g"))
		// This one is at hand again when the bucket stops answering.
		if code, _, _ := fileGet(e.owner, "/api/spaces/"+e.sid+"/files/"+strings.TrimPrefix(added, "/")); code != 200 {
			t.Fatal(code)
		}
		hang.Store(true)
		setBody(t, e, id, text+"![g]("+added+")")
		unpublish(t, e, beta)
		eventually(t, "the withdrawal", func() bool { return e.files()["beta/index.html"] == nil && pictures(e) == 7 })
		if b, _ := json.Marshal(e.gh(t)); strings.Contains(string(b), "lastError\":{") {
			t.Errorf("%s", b)
		}
	})
	close(release)
}

func assetFiles(dir, sid, page string) string {
	found, _ := filepath.Glob(filepath.Join(dir, "spaces", sid, "assets", page, "*.png"))
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

func overwrite(t *testing.T, file, data string) {
	t.Helper()
	os.Chmod(file, 0o644)
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
