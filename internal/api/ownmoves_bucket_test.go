package api_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/spaces"
)

// Attachments in the bucket move to one's own repository with the others, across
// a stop in the copying, and arrive as they were.
func TestAttachmentsInTheBucketMoveAcrossARestart(t *testing.T) {
	t.Parallel()
	type fx struct {
		stop    atomic.Bool
		stopped chan struct{}
	}
	setup := func(t *testing.T) (*fx, accOpts) {
		f := &fx{stopped: make(chan struct{}, 1)}
		o := ghOpts
		o.spaces = func(s *spaces.Options) {
			s.Bucket = assetbucket.Options{MaxAttempts: 2, Backoff: func(int) time.Duration { return time.Millisecond }, RequestTimeout: 5 * time.Second}
			s.AssetsHook = func(step string) error {
				if step == "copied" && f.stop.CompareAndSwap(true, false) {
					f.stopped <- struct{}{}
					return errors.New("stopped in the copying")
				}
				return nil
			}
		}
		return f, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, f *fx) {
		fake := s3fake.New()
		defer fake.Close()
		admin, tang := ghSetup(t, a)
		admin.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		rhine := tang.do("POST", "/api/spaces", map[string]any{"name": "Rhine", "storage": fgSync("github", map[string]any{"owner": "tang-gh", "name": "notes"})}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + rhine
		page := tang.do("POST", base+"/pages", map[string]any{"title": "Files"}).want(t, 201, "").body["id"].(string)
		want := map[string]string{"a.txt": strings.Repeat("A", 100), "b.txt": "second file", "c.txt": strings.Repeat("c", 3000)}
		paths := map[string]string{}
		for name, content := range want {
			paths[name] = tang.upload(base, page, name, []byte(content)).want(t, 201, "").body["path"].(string)
		}
		if len(fake.Keys()) != 3 {
			t.Fatalf("the bucket has %v", fake.Keys())
		}
		f.stop.Store(true)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, rhine)).want(t, 202, "")
		select {
		case <-f.stopped:
		case <-time.After(60 * time.Second):
			t.Fatalf("nothing was copied: %s", tang.do("GET", movesPath, nil).raw)
		}
		a.h.Close()
		a.restart(t)
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		// Read from the repository, not from what the server kept.
		a.mgr.AssetCache().DropSpace(rhine)
		for name, content := range want {
			code, _, body := fileGet(tang, base+"/files/"+strings.TrimPrefix(paths[name], "/"))
			if code != 200 || len(body) != len(content) || body != content {
				t.Fatalf("%s: %d, %d bytes", name, code, len(body))
			}
		}
		if got := tang.do("GET", base+"/remote/assets", nil).want(t, 200, ""); !strings.Contains(got.raw, "petalbook-rhine-assets") {
			t.Fatalf("%s", got.raw)
		}
		if got := assetsOf(t, tang, rhine); got != "repository" {
			t.Fatalf("storage.assets is %q", got)
		}
		if a.fake.Exists("tang-gh/petalbook-rhine-assets-2") {
			t.Fatal("a second repository was made")
		}
	})
}

// The platform the site asks for changed since the request: the job fails and
// says why, and nothing is made or sent.
func TestAChangedPlatformRuleFailsTheMoveBeforeAnythingIsSent(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*moveGate, accOpts) {
		g := &moveGate{at: make(chan string, 100)}
		o := ghOpts
		o.forges = true
		o.spaces = func(s *spaces.Options) {
			if ghOpts.spaces != nil {
				ghOpts.spaces(s)
			}
			s.MoveHook = g.hook
		}
		return g, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, g *moveGate) {
		admin, tang := ghSetup(t, a)
		rhine := newSpace(t, tang, "Rhine")
		attach(t, tang, rhine, "a.txt")
		// One whose notes are on the platform already asks for its attachments alone.
		elbe := newSpace(t, tang, "Elbe")
		attach(t, tang, elbe, "b.txt")
		tang.do("POST", movesPath, moveBody([]string{"notes"}, elbe)).want(t, 202, "")
		movesEnded(t, tang)
		a.clock.Advance(time.Second)
		made := a.fake.Count("POST", "/user/repos")
		admin.do("POST", "/api/admin/providers", fgBody("gitea", a.gt, nil)).want(t, 201, "")
		g.hold("own:run")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		tang.do("POST", movesPath, moveBody([]string{"assets"}, elbe)).want(t, 202, "")
		<-g.at
		<-g.at
		admin.putSetting("storage.remotes.require", "gitea").want(t, 200, "")
		admin.putSetting("storage.remotes.scope", "all").want(t, 200, "")
		g.release()
		r := movesEnded(t, tang)
		for _, id := range []string{rhine, elbe} {
			if it := moveOf(t, r, id); it["state"] != "failed" || it["code"] != "connection_not_allowed" || it["assetsRepo"] != nil {
				t.Fatalf("%s", r.raw)
			}
		}
		if n := a.fake.Count("POST", "/user/repos") - made; n != 0 {
			t.Fatalf("%d repositories were asked for", n)
		}
	})
}
