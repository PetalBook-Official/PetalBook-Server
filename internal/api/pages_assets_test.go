package api_test

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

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
