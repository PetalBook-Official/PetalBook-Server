package api_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetrepo"
)

// A push does not wait for an attachment that cannot be had: one the site does
// not have yet shows as its name, is listed, and comes when it can.
func TestAPushGoesOutWithoutAnAttachmentAndBringsItLater(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]error{
		"unavailable": &space.UnavailableError{Msg: "not now"},
		"any other":   &gitstore.GitError{Sub: "ls-tree", Stderr: "error: file is far too short to be a packfile"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var down atomic.Bool
			opts := pagesOpts(func(o *api.Options) {
				o.PagesAssetFault = func(string) error {
					if down.Load() {
						return fault
					}
					return nil
				}
			})
			eachAccounts(t, opts, func(t *testing.T, a *acc) {
				down.Store(true)
				e := pagesSetup(t, a, true)
				e.enable(t, e.target(nil))
				pa := mkPage(t, e.owner, e.sid, "Alpha", "see it", nil)
				up := uploadAsset(t, e.owner, e.sid, pa, "pic.png", []byte("PICTURE"))
				setBody(t, e, pa, "![it]("+up+")")
				e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pa+"/publish", map[string]any{"publish": true}).want(t, 200, "")
				a.h.WaitPublic()
				eventually(t, "the page", func() bool { return e.files()["alpha/index.html"] != nil && leftFor(t, e, "unavailable") })
				if le := e.gh(t)["lastError"]; le != nil {
					t.Errorf("the site is pushed, yet %v", le)
				}
				down.Store(false)
				eventually(t, "the picture", func() bool { return pictures(e) == 1 && len(e.notPublished(t)) == 0 })
			})
		})
	}
}

func leftFor(t *testing.T, e *pagesEnv, reason string) bool {
	t.Helper()
	b, _ := json.Marshal(e.notPublished(t))
	return strings.Contains(string(b), `"reason":"`+reason+`"`)
}

// An attachment that will not be had by trying again does not keep the rest of
// the site back: it is left out, and said to be.
func TestAPushGoesOnWithoutAnAttachmentThatIsLost(t *testing.T) {
	for name, fault := range map[string]error{
		"not our ref": &space.NotCachedError{Err: &gitstore.GitError{Sub: "fetch", Stderr: "fatal: remote error: upload-pack: not our ref 0123"}},
		"over budget": &space.NotCachedError{Err: assetrepo.ErrOverBudget},
		"no object":   &space.UnavailableError{Msg: "no", Err: &assetbucket.Error{Kind: assetbucket.KindNotFound, Msg: "none"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := pagesOpts(func(o *api.Options) {
				o.PagesAssetFault = func(string) error { return fault }
			})
			eachAccounts(t, opts, func(t *testing.T, a *acc) {
				e := pagesSetup(t, a, true)
				e.enable(t, e.target(nil))
				pa := mkPage(t, e.owner, e.sid, "Alpha", "see it", nil)
				up := uploadAsset(t, e.owner, e.sid, pa, "pic.png", []byte("PICTURE"))
				pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+pa, nil).want(t, 200, "")
				e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pa, map[string]any{"meta": pg.body["meta"], "body": "![it](" + up + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
				e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pa+"/publish", map[string]any{"publish": true}).want(t, 200, "")
				a.h.WaitPublic()
				eventually(t, "the push", func() bool { return e.files()["alpha/index.html"] != nil })
				want := "missing"
				if name == "over budget" {
					want = "too_large"
				}
				eventually(t, "what was left out", func() bool {
					b, _ := json.Marshal(e.notPublished(t))
					return strings.Contains(string(b), `"reason":"`+want+`"`)
				})
			})
		})
	}
}

// withPictures publishes Alpha and Beta, each with a picture, on a site with an
// index. fail makes Alpha's picture one that cannot be had.
func withPictures(t *testing.T, a *acc, fail *atomic.Bool, alphaID *atomic.Value) (e *pagesEnv, alpha, beta string) {
	t.Helper()
	e = pagesSetup(t, a, true)
	e.put(t, e.target(nil), map[string]any{"index": true}).want(t, 200, "")
	for _, title := range []string{"Alpha", "Beta"} {
		id := mkPage(t, e.owner, e.sid, title, "see it", nil)
		up := uploadAsset(t, e.owner, e.sid, id, strings.ToLower(title)+".png", []byte(title+" PICTURE"))
		setBody(t, e, id, "![it]("+up+")")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		if title == "Alpha" {
			alpha = id
		} else {
			beta = id
		}
	}
	alphaID.Store(alpha)
	a.h.WaitPublic()
	eventually(t, "both pictures", func() bool { return pictures(e) == 2 })
	fail.Store(true)
	return e, alpha, beta
}

func setBody(t *testing.T, e *pagesEnv, id, body string) {
	t.Helper()
	pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+id, nil).want(t, 200, "")
	e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id, map[string]any{"meta": pg.body["meta"], "body": body, "baseRev": pg.body["rev"]}).want(t, 200, "")
}

func pictures(e *pagesEnv) (n int) {
	for p := range e.files() {
		if strings.HasSuffix(p, ".png") {
			n++
		}
	}
	return n
}

func alphaFault(fail *atomic.Bool, alpha *atomic.Value, asked *atomic.Int32) func(*api.Options) {
	return func(o *api.Options) {
		o.PagesAssetFault = func(rel string) error {
			if id, _ := alpha.Load().(string); fail.Load() && id != "" && strings.Contains(rel, id) {
				asked.Add(1)
				return &space.UnavailableError{Msg: "not now"}
			}
			return nil
		}
	}
}

// What the site already has of an attachment stays while it cannot be had,
// with the pages' links to it, and everything else goes out at once: a change
// of text, and a page taken back although another takes its address.
func TestWhatIsOnTheSiteStaysWhileAnAttachmentCannotBeHad(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked)), func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		linked := string(e.files()["alpha/index.html"])
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+beta, nil).want(t, 200, "")
		setBody(t, e, beta, "SECRET words "+pg.body["body"].(string))
		a.h.WaitPublic()
		eventually(t, "the change", func() bool { return strings.Contains(string(e.files()["beta/index.html"]), "SECRET") })
		// Withdrawn, and another page takes its address.
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+beta+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		other := mkPage(t, e.owner, e.sid, "Beta", "nothing of it", nil)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+other+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the withdrawal", func() bool {
			p := string(e.files()["beta/index.html"])
			return strings.Contains(p, "nothing of it") && !strings.Contains(p, "SECRET") && pictures(e) == 1
		})
		if got := string(e.files()["alpha/index.html"]); got != linked {
			t.Errorf("Alpha's page changed: %s", got)
		}
		commits, before := len(e.commits()), asked.Load()
		eventually(t, "more tries", func() bool { return asked.Load() >= before+5 })
		if got := len(e.commits()); got != commits {
			t.Errorf("%d commits while nothing changed, from %d", got, commits)
		}
		if n := e.notPublished(t); len(n) != 0 {
			t.Errorf("all of it is there: %v", n)
		}
	})
}

// Contents that were replaced since they were pushed do not stay public because
// the new ones cannot be read.
func TestReplacedContentsDoNotStayOnTheSite(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked)), func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, pa, beta := withPictures(t, a, &fail, &alpha)
		found, _ := filepath.Glob(filepath.Join(a.dir, "spaces", e.sid, "assets", pa, "*.png"))
		if len(found) != 1 {
			t.Fatalf("%v", found)
		}
		os.Chmod(found[0], 0o644)
		if err := os.WriteFile(found[0], []byte("REPLACED"), 0o644); err != nil {
			t.Fatal(err)
		}
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+beta, nil).want(t, 200, "")
		setBody(t, e, beta, "more "+pg.body["body"].(string))
		a.h.WaitPublic()
		eventually(t, "the old contents gone", func() bool { return pictures(e) == 1 && leftFor(t, e, "unavailable") })
	})
}

// An attachment that fails when it is read to be sent is treated as one that
// failed before: the push goes on, and says nothing of the server's disk.
func TestAReadThatFailsDuringThePushDoesNotStopIt(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	opts := pagesOpts(func(o *api.Options) {
		o.PagesReadFault = func(rel string) error {
			if id, _ := alpha.Load().(string); fail.Load() && id != "" && strings.Contains(rel, id) {
				return &fs.PathError{Op: "read", Path: "/srv/secret/data/x.png", Err: syscall.EIO}
			}
			return nil
		}
		// Tried again at once, it would be pushing at nearly every look.
		o.PagesBackoff = func(int) time.Duration {
			if fail.Load() {
				return time.Hour
			}
			return 5 * time.Millisecond
		}
	})
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+beta+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the withdrawal", func() bool { return e.files()["beta/index.html"] == nil })
		eventually(t, "idle or waiting", func() bool { return e.gh(t)["state"] != "pushing" })
		if le := e.gh(t)["lastError"]; le != nil {
			t.Errorf("%v", le)
		}
		if pictures(e) != 1 {
			t.Errorf("Alpha's picture was on the site and stays: %d", pictures(e))
		}
	})
}

// The tries for an attachment have their own back-off: edits of the space do
// not lengthen it, and the owners are told after a day.
func TestEditsDoNotLengthenTheWaitForAnAttachment(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked, waits atomic.Int32
	opts := pagesOpts(alphaFault(&fail, &alpha, &asked), func(o *api.Options) {
		o.PagesBackoff = func(int) time.Duration {
			if fail.Load() {
				waits.Add(1)
			}
			return time.Hour
		}
	})
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		waits.Store(0)
		for i := range 4 {
			pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+beta, nil).want(t, 200, "")
			text := fmt.Sprintf("edit %d", i)
			setBody(t, e, beta, text+" "+pg.body["body"].(string))
			mkPage(t, e.owner, e.sid, "Private "+text, "x", nil)
			a.h.WaitPublic()
			eventually(t, text, func() bool { return strings.Contains(string(e.files()["beta/index.html"]), text) })
		}
		if n := waits.Load(); n != 1 {
			t.Errorf("the back-off was asked %d times", n)
		}
		notes := func() int {
			items, _ := e.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "").body["items"].([]any)
			return len(items)
		}
		if notes() != 0 {
			t.Fatal("told before a day")
		}
		a.clock.Advance(25 * time.Hour)
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+beta, nil).want(t, 200, "")
		setBody(t, e, beta, "a day later "+pg.body["body"].(string))
		a.h.WaitPublic()
		eventually(t, "the owners told", func() bool { return notes() == 1 })
	})
}

// A link with a name longer than any file's is a link to nothing.
func TestANameTooLongForAFileDoesNotStopTheSite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := mkPage(t, e.owner, e.sid, "Alpha", "see it", nil)
		uploadAsset(t, e.owner, e.sid, id, "pic.png", []byte("PICTURE"))
		setBody(t, e, id, "![x](assets/"+strings.Repeat("a", 300)+".png)")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the page", func() bool { return e.files()["alpha/index.html"] != nil })
	})
}

// What the panel says after a failed read names no path of the server.
func TestAFailedReadSaysNoPathOfTheServer(t *testing.T) {
	t.Parallel()
	opts := pagesOpts(func(o *api.Options) {
		o.PagesAssetFault = func(string) error {
			return &fs.PathError{Op: "lstat", Path: "/srv/secret/data/x.png", Err: syscall.EIO}
		}
	})
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		id := mkPage(t, e.owner, e.sid, "Alpha", "![x](assets/x/y.png)", nil)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the report", func() bool { return leftFor(t, e, "unavailable") })
		if b, _ := json.Marshal(e.gh(t)); strings.Contains(string(b), "secret") {
			t.Errorf("%s", b)
		}
	})
}
