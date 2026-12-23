package api_test

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
)

// A kept picture that somebody changed on the branch is listed once.
func TestAKeptPictureChangedOnTheBranchIsListedOnce(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	var alpha atomic.Value
	var asked atomic.Int32
	eachAccounts(t, pagesOpts(alphaFault(&fail, &alpha, &asked)), func(t *testing.T, a *acc) {
		fail.Store(false)
		alpha.Store("")
		e, _, beta := withPictures(t, a, &fail, &alpha)
		theirs := map[string][]byte{}
		for p := range e.files() {
			if strings.HasSuffix(p, ".png") {
				theirs[p] = []byte("THEIRS")
			}
		}
		a.fake.GitData().Commit("tang-gh", "site", "gh-pages", theirs, nil, "theirs")
		editBody(t, e, beta, "hello")
		eventually(t, "the push", func() bool {
			return strings.Contains(string(e.files()["beta/index.html"]), "hello") && len(e.notPublished(t)) > 0
		})
		a.h.WaitPublic()
		b, _ := json.Marshal(e.notPublished(t))
		for p := range theirs {
			if n := strings.Count(string(b), `"`+p+`"`); n > 1 {
				t.Errorf("%s is listed %d times: %s", p, n, b)
			}
		}
		if !strings.Contains(string(b), ".png") {
			t.Errorf("not listed: %s", b)
		}
		fail.Store(false)
	})
}

// A page withdrawn, or a text changed, while a push waits for an attachment or
// sends one never reaches the branch, also not its history.
func TestWhatIsWithdrawnDuringAPushDoesNotGoOut(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"building", "sending"} {
		for _, how := range []string{"withdrawn", "deleted", "changed", "withdrawn, changed and published again", "fields off", "folders off"} {
			t.Run(when+" "+how, func(t *testing.T) {
				t.Parallel()
				var arm, leaked atomic.Bool
				var look atomic.Value
				in, goOn := make(chan struct{}, 4), make(chan struct{}, 4)
				stop := func(string) error {
					if arm.CompareAndSwap(true, false) {
						in <- struct{}{}
						<-goOn
					}
					return nil
				}
				opts := pagesOpts(func(o *api.Options) {
					if when == "building" {
						o.PagesAssetFault = stop
					} else {
						o.PagesReadFault = stop
					}
					o.PagesRecordFault = func(stage string) error {
						if f, ok := look.Load().(func()); ok && stage == "final" {
							f()
						}
						return nil
					}
				})
				eachAccounts(t, opts, func(t *testing.T, a *acc) {
					leaked.Store(false)
					look.Store(func() {})
					var none atomic.Bool
					var first atomic.Value
					e, _, _ := withPictures(t, a, &none, &first)
					eventually(t, "the first site", func() bool { return e.files()["beta/index.html"] != nil && settled(t, e) })
					settings := strings.HasSuffix(how, " off")
					if settings {
						e.put(t, e.target(nil), map[string]any{"index": true, "fields": []string{"tags"}, "showFolders": true}).want(t, 200, "")
						eventually(t, "the settings", func() bool { return settled(t, e) })
					}
					secret := map[string]string{"fields off": "SECRETTAG", "folders off": "SECRETFOLDER"}[how]
					id := e.owner.do("POST", "/api/spaces/"+e.sid+"/pages", map[string]any{"folder": "SECRETFOLDER",
						"meta": map[string]any{"title": "Oops", "tags": []string{"SECRETTAG"}}, "body": "x"}).want(t, 201, "").body["id"].(string)
					setBody(t, e, id, "NEVERPUBLIC ![p]("+uploadAsset(t, e.owner, e.sid, id, "p.png", []byte("\x89PNG\x00oops"))+")\n")
					look.Store(func() {
						for _, b := range e.files() {
							if !settings && strings.Contains(string(b), "NEVERPUBLIC") || secret != "" && strings.Contains(string(b), secret) {
								leaked.Store(true)
							}
						}
					})
					arm.Store(true)
					page := "/api/spaces/" + e.sid + "/pages/" + id
					e.owner.do("PUT", page+"/publish", map[string]any{"publish": true}).want(t, 200, "")
					<-in
					switch how {
					case "withdrawn":
						e.owner.do("PUT", page+"/publish", map[string]any{"publish": false}).want(t, 200, "")
					case "deleted":
						e.owner.do("DELETE", page, nil).want(t, 204, "")
					case "withdrawn, changed and published again":
						e.owner.do("PUT", page+"/publish", map[string]any{"publish": false}).want(t, 200, "")
						setBody(t, e, id, "better")
						e.owner.do("PUT", page+"/publish", map[string]any{"publish": true}).want(t, 200, "")
					case "changed":
						setBody(t, e, id, "better")
					case "fields off":
						e.put(t, e.target(nil), map[string]any{"index": true, "fields": []string{}, "showFolders": true}).want(t, 200, "")
					case "folders off":
						e.put(t, e.target(nil), map[string]any{"index": true, "fields": []string{"tags"}, "showFolders": false}).want(t, 200, "")
					}
					goOn <- struct{}{}
					a.h.WaitPublic()
					eventually(t, "the end", func() bool { return settled(t, e) })
					if leaked.Load() {
						t.Error("what was taken back went out")
					}
					f := e.files()
					if there := f["oops/index.html"] != nil; there != (settings || strings.Contains(how, "changed")) || f["beta/index.html"] == nil {
						t.Errorf("on the site: %v", keysOf(f))
					}
					// The other setting still shows: the test would see what it looks for.
					all := ""
					for _, b := range f {
						all += string(b)
					}
					if other := map[string]string{"fields off": "SECRETFOLDER", "folders off": "SECRETTAG"}[how]; !strings.Contains(all, other) {
						t.Errorf("%s is not on the site", other)
					}
					// It can be made public again.
					if how == "withdrawn" {
						e.owner.do("PUT", page+"/publish", map[string]any{"publish": true}).want(t, 200, "")
						eventually(t, "the page again", func() bool { return e.files()["oops/index.html"] != nil && settled(t, e) })
					}
				})
			})
		}
	}
}

// A picture that was not there when the site was built first, and is when it is
// built again for a changed text, is on the site.
func TestAPictureThatComesWhileThePageChangesIsPublished(t *testing.T) {
	t.Parallel()
	var arm, away atomic.Bool
	in, goOn := make(chan struct{}, 4), make(chan struct{}, 4)
	eachAccounts(t, pagesOpts(func(o *api.Options) {
		o.PagesAssetFault = func(rel string) error {
			if strings.Contains(rel, "late") && away.Load() {
				return space.ErrNotFound
			}
			if strings.Contains(rel, "zlast") && arm.CompareAndSwap(true, false) {
				in <- struct{}{}
				<-goOn
			}
			return nil
		}
	}), func(t *testing.T, a *acc) {
		var none atomic.Bool
		var first atomic.Value
		e, _, _ := withPictures(t, a, &none, &first)
		id := mkPage(t, e.owner, e.sid, "Late", "x", nil)
		pics := "![a](" + uploadAsset(t, e.owner, e.sid, id, "late.png", []byte("LATE")) + ") ![b](" + uploadAsset(t, e.owner, e.sid, id, "zlast.png", []byte("ZLAST")) + ")"
		setBody(t, e, id, pics)
		a.h.WaitPublic()
		away.Store(true)
		arm.Store(true)
		e.owner.do("PUT", "/api/spaces/"+e.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		<-in
		away.Store(false)
		setBody(t, e, id, "again "+pics)
		goOn <- struct{}{}
		a.h.WaitPublic()
		eventually(t, "the end", func() bool { return settled(t, e) })
		if h := string(e.files()["late/index.html"]); !strings.Contains(h, "again") || !strings.Contains(h, "late-") {
			t.Errorf("the page: %s", h)
		}
	})
}
