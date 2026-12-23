package api_test

import (
	"encoding/json"
	"io/fs"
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

// An attachment that cannot be had for the moment is not left out of the site:
// the push fails and is tried again.
func TestAPushDoesNotLeaveOutAnAttachmentThatIsNotAvailable(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]error{
		"unavailable": &space.UnavailableError{Msg: "not now"},
		"any other":   &gitstore.GitError{Sub: "ls-tree", Stderr: "error: file is far too short to be a packfile"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pushWaits(t, fault)
		})
	}
}

func pushWaits(t *testing.T, fault error) {
	var down atomic.Bool
	down.Store(true)
	var asked atomic.Int32
	opts := pagesOpts(func(o *api.Options) {
		o.PagesAssetFault = func(string) error {
			if !down.Load() {
				return nil
			}
			asked.Add(1)
			return fault
		}
	})
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		down.Store(true)
		e := pagesSetup(t, a, true)
		e.enable(t, e.target(nil))
		pa := mkPage(t, e.owner, e.sid, "Alpha", "see it", nil)
		up := uploadAsset(t, e.owner, e.sid, pa, "pic.png", []byte("PICTURE"))
		pg := e.owner.do("GET", "/api/spaces/"+e.sid+"/pages/"+pa, nil).want(t, 200, "")
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pa, map[string]any{"meta": pg.body["meta"], "body": "![it](" + up + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
		before := asked.Load()
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+pa+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		// Tried again and again, and nothing without the attachment goes out.
		eventually(t, "a few tries", func() bool { return asked.Load() >= before+3 })
		if e.files()["alpha/index.html"] != nil {
			t.Fatal("pushed without its attachment")
		}
		down.Store(false)
		eventually(t, "the push with the attachment", func() bool {
			for p := range e.files() {
				if len(p) > 4 && p[len(p)-4:] == ".png" {
					return true
				}
			}
			return false
		})
	})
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

// A page taken back leaves the site although another page's picture cannot be
// had: its file, its name in the index and the pictures only it used.
func TestAWithdrawnPageLeavesTheSiteWhileAnAttachmentIsNotAvailable(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked)), func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+beta+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "Beta gone", func() bool {
			f := e.files()
			return f["beta/index.html"] == nil && !strings.Contains(string(f["index.html"]), "Beta")
		})
		if n := pictures(e); n != 0 {
			t.Errorf("%d pictures left: Beta's went with it, Alpha's waits", n)
		}
		commits, before := len(e.commits()), asked.Load()
		eventually(t, "more tries", func() bool { return asked.Load() >= before+5 })
		if got := len(e.commits()); got != commits {
			t.Errorf("%d commits while nothing changed, from %d", got, commits)
		}
		fail.Store(false)
		eventually(t, "the picture back", func() bool { return pictures(e) == 1 })
	})
}

// A change of a public page's text does not wait for good on another page's
// attachment.
func TestATextChangeGoesOutAfterAWaitForAnAttachment(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	opts := pagesOpts(alphaFault(&fail, &alpha, &asked), func(o *api.Options) { o.PagesAttachmentWait = 200 * time.Millisecond })
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		setBody(t, e, beta, "corrected")
		a.h.WaitPublic()
		eventually(t, "the correction", func() bool {
			return strings.Contains(string(e.files()["beta/index.html"]), "corrected")
		})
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

// What the panel says of a failed read names no path of the server.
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
		var said string
		eventually(t, "the failure", func() bool {
			b, _ := json.Marshal(e.gh(t)["lastError"])
			said = string(b)
			return strings.Contains(said, "message")
		})
		if strings.Contains(said, "secret") {
			t.Errorf("%s", said)
		}
	})
}
