package api_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Moving several spaces to one's own repositories: POST, GET and DELETE
// /api/account/storage/moves (Core's docs/api.md).

// moveGate holds the moves of the spaces it is told of at one step.
type moveGate struct {
	mu   sync.Mutex
	step string
	open chan struct{}
	at   chan string
}

func (g *moveGate) hook(ctx context.Context, id, step string) error {
	g.mu.Lock()
	want, open := g.step, g.open
	g.mu.Unlock()
	if step != want {
		return nil
	}
	select {
	case g.at <- id:
	default:
	}
	select {
	case <-open:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hold holds every move that comes to step until release.
func (g *moveGate) hold(step string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.step, g.open = step, make(chan struct{})
}

func (g *moveGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.step != "" {
		g.step = ""
		close(g.open)
	}
}

func gateOpts(t *testing.T) (*moveGate, accOpts) {
	g := &moveGate{at: make(chan string, 100)}
	o := ghOpts
	o.spaces = func(s *spaces.Options) { s.MoveHook = g.hook }
	o.api = func(o *api.Options) { o.ConnectAnswer = time.Millisecond }
	return g, o
}

const movesPath = "/api/account/storage/moves"

var myGitHub = map[string]any{"provider": "github", "owner": "tang-gh"}

func moveBody(what []string, ids ...string) map[string]any {
	list := []map[string]any{}
	for _, id := range ids {
		list = append(list, map[string]any{"id": id})
	}
	return map[string]any{"spaces": list, "what": what, "target": myGitHub}
}

var both = []string{"notes", "assets"}

// movesEnded waits until nothing of the person's moves waits or runs, and answers the list.
func movesEnded(t *testing.T, c *client) result {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		r := c.do("GET", movesPath, nil).want(t, 200, "")
		s, _ := r.body["summary"].(map[string]any)
		if s != nil && s["waiting"] == float64(0) && s["running"] == float64(0) {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("the moves do not end: %s", r.raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// moveOf is the item of a space in a list of moves.
func moveOf(t *testing.T, r result, id string) map[string]any {
	t.Helper()
	l, _ := r.body["items"].([]any)
	for _, it := range l {
		m := it.(map[string]any)
		if m["space"].(map[string]any)["id"] == id {
			return m
		}
	}
	t.Fatalf("no move of %s in %s", id, r.raw)
	return nil
}

func newSpace(t *testing.T, c *client, name string) string {
	t.Helper()
	return c.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
}

func attach(t *testing.T, c *client, space, name string) {
	t.Helper()
	p := c.do("POST", "/api/spaces/"+space+"/pages", map[string]any{"title": "Page of " + name}).want(t, 201, "").body["id"].(string)
	c.do("POST", "/api/spaces/"+space+"/pages/"+p+"/assets?name="+name, "bytes of "+name, "Content-Type", "application/octet-stream").want(t, 201, "")
}

// toldMoved are the storage_moved notifications of the person, once one is there.
func toldMoved(t *testing.T, c *client, want int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var out []map[string]any
		r := c.do("GET", "/api/notifications", nil).want(t, 200, "")
		l, _ := r.body["items"].([]any)
		for _, it := range l {
			if m := it.(map[string]any); m["kind"] == "storage_moved" {
				out = append(out, m)
			}
		}
		if len(out) >= want || time.Now().After(deadline) {
			time.Sleep(200 * time.Millisecond) // and no more than that
			if len(out) != want {
				t.Fatalf("%d notifications of the end, want %d: %s", len(out), want, r.raw)
			}
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMovingSeveralSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		mine := tang.personalSpace()
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		attach(t, tang, rhine, "a.txt")

		r := tang.do("GET", "/api/account/storage/spaces", nil).want(t, 200, "")
		s := r.body["summary"].(map[string]any)
		if s["spaces"] != float64(3) || s["notes"] != float64(3) || s["assets"] != float64(3) || r.body["total"] != float64(3) || r.body["next"] != "" {
			t.Fatalf("%s", r.raw)
		}
		items := r.body["items"].([]any)
		first := items[0].(map[string]any)
		if first["space"].(map[string]any)["id"] != elbe || first["name"] != "petalbook-elbe" || first["assetsName"] != "petalbook-elbe-assets" {
			t.Fatalf("by name, with the names proposed: %s", r.raw)
		}
		if got := tang.do("GET", "/api/account/storage/spaces?q=rhi&limit=1", nil).want(t, 200, ""); got.body["total"] != float64(1) ||
			got.body["items"].([]any)[0].(map[string]any)["assetFiles"] != float64(1) || got.body["items"].([]any)[0].(map[string]any)["assetBytes"] != float64(len("bytes of a.txt")) {
			t.Fatalf("%s", got.raw)
		}
		if got := tang.do("GET", movesPath, nil).want(t, 200, ""); got.body["summary"] != nil || len(got.body["items"].([]any)) != 0 || got.body["next"] != "" {
			t.Fatalf("before any: %s", got.raw)
		}

		got := tang.do("POST", movesPath, moveBody(both, mine, rhine, elbe)).want(t, 202, "")
		if got.body["started"] != float64(3) || len(got.body["skipped"].([]any)) != 0 {
			t.Fatalf("%s", got.raw)
		}
		r = movesEnded(t, tang)
		s = r.body["summary"].(map[string]any)
		if s["total"] != float64(3) || s["done"] != float64(3) || s["failed"] != float64(0) || s["limitedUntil"] != nil ||
			s["bytesTotal"] == nil || s["bytesDone"] != s["bytesTotal"] {
			t.Fatalf("%s", r.raw)
		}
		it := moveOf(t, r, rhine)
		repo, _ := it["repo"].(map[string]any)
		assets, _ := it["assetsRepo"].(map[string]any)
		if it["state"] != "done" || repo["fullName"] != "tang-gh/petalbook-rhine" || assets["fullName"] != "tang-gh/petalbook-rhine-assets" {
			t.Fatalf("%s", r.raw)
		}
		for _, name := range []string{"petalbook-tang", "petalbook-tang-assets", "petalbook-rhine", "petalbook-rhine-assets", "petalbook-elbe", "petalbook-elbe-assets"} {
			if repo := a.fake.RepoByName("tang-gh/" + name); repo == nil || !repo.Private {
				t.Fatalf("%s: %+v", name, repo)
			}
		}
		for _, id := range []string{mine, rhine, elbe} {
			if got := tang.do("GET", "/api/spaces/"+id+"/remote", nil).want(t, 200, ""); !strings.Contains(got.raw, "/tang-gh/petalbook-") {
				t.Fatalf("%s", got.raw)
			}
			if got := tang.do("GET", "/api/spaces/"+id+"/remote/assets", nil).want(t, 200, ""); !strings.Contains(got.raw, "-assets") {
				t.Fatalf("%s", got.raw)
			}
		}
		if got := gitOut(t, a.fake.BareDir("tang-gh/petalbook-rhine-assets"), "ls-tree", "-r", "--name-only", "main"); !strings.Contains(got, ".txt") {
			t.Fatalf("the attachment is not in its repository: %q", got)
		}
		n := toldMoved(t, tang, 1)
		if d, _ := n[0]["payload"].(map[string]any); d["done"] != float64(3) || d["failed"] != float64(0) {
			t.Fatalf("%v", n)
		}
		if got := tang.do("GET", "/api/account/storage/spaces", nil).want(t, 200, ""); got.body["total"] != float64(0) {
			t.Fatalf("%s", got.raw)
		}
		// Sent again, nothing is started.
		got = tang.do("POST", movesPath, moveBody(both, mine, rhine, elbe)).want(t, 202, "")
		if got.body["started"] != float64(0) || strings.Count(got.raw, `"nothing_to_move"`) != 3 {
			t.Fatalf("%s", got.raw)
		}
	})
}

func TestNotesAloneAndAttachmentsAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		attach(t, tang, rhine, "a.txt")
		attach(t, tang, elbe, "b.txt")
		tang.do("POST", movesPath, moveBody([]string{"notes"}, rhine)).want(t, 202, "")
		tang.do("POST", movesPath, moveBody([]string{"assets"}, elbe)).want(t, 202, "")
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" || moveOf(t, r, elbe)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		if a.fake.Exists("tang-gh/petalbook-rhine-assets") || !a.fake.Exists("tang-gh/petalbook-rhine") {
			t.Fatal("notes alone")
		}
		if a.fake.Exists("tang-gh/petalbook-elbe") || !a.fake.Exists("tang-gh/petalbook-elbe-assets") {
			t.Fatal("attachments alone")
		}
		if got := gitOut(t, a.fake.BareDir("tang-gh/petalbook-elbe-assets"), "ls-tree", "-r", "--name-only", "main"); !strings.Contains(got, ".txt") {
			t.Fatalf("the attachment is not in its repository: %q", got)
		}
	})
}

func TestOneMoveThatFailsDoesNotStopTheOthers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		a.fake.AddRepo("tang-gh", "chosen", true)
		body := map[string]any{"spaces": []map[string]any{{"id": rhine, "name": "chosen"}, {"id": elbe}}, "what": both, "target": myGitHub}
		tang.do("POST", movesPath, body).want(t, 202, "")
		r := movesEnded(t, tang)
		bad := moveOf(t, r, rhine)
		if bad["state"] != "failed" || bad["code"] != "name_taken" || bad["retryable"] != false || moveOf(t, r, elbe)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		if r.body["items"].([]any)[0].(map[string]any)["space"].(map[string]any)["id"] != rhine {
			t.Fatalf("the failed ones come first: %s", r.raw)
		}
		if got := tang.do("GET", movesPath+"?state=done", nil).want(t, 200, ""); len(got.body["items"].([]any)) != 1 ||
			got.body["summary"].(map[string]any)["total"] != float64(2) {
			t.Fatalf("%s", got.raw)
		}
		if got := tang.do("GET", movesPath+"?q=rhi", nil).want(t, 200, ""); len(got.body["items"].([]any)) != 1 {
			t.Fatalf("%s", got.raw)
		}
		if n := toldMoved(t, tang, 1); n[0]["payload"].(map[string]any)["failed"] != float64(1) || n[0]["payload"].(map[string]any)["done"] != float64(1) {
			t.Fatalf("%v", n)
		}
		a.clock.Advance(time.Second)
		body = map[string]any{"spaces": []map[string]any{{"id": rhine, "name": "rhine-two"}}, "what": both, "target": myGitHub}
		tang.do("POST", movesPath, body).want(t, 202, "")
		r = movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" || !a.fake.Exists("tang-gh/rhine-two") || !a.fake.Exists("tang-gh/rhine-two-assets") {
			t.Fatalf("%s", r.raw)
		}
		// The end of the second request is told on its own.
		toldMoved(t, tang, 2)
	})
}

func TestOnlyOnesOwnSpacesAreMoved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		kai := a.addUser("kai", pw, "member")
		theirs := newSpace(t, kai, "Secret plans")
		kai.adds(t, theirs, "tang", "editor")
		if got := tang.do("GET", "/api/account/storage/spaces", nil).want(t, 200, ""); got.body["total"] != float64(1) || strings.Contains(got.raw, "Secret") {
			t.Fatalf("%s", got.raw)
		}
		got := tang.do("POST", movesPath, moveBody(both, theirs, "ZZZZZZZZZZ")).want(t, 202, "")
		if got.body["started"] != float64(0) || strings.Count(got.raw, `"forbidden"`) != 2 || strings.Contains(got.raw, "Secret") || strings.Contains(got.raw, "name") {
			t.Fatalf("%s", got.raw)
		}
		all := map[string]any{"all": true, "what": both, "target": myGitHub}
		if got := tang.do("POST", movesPath, all).want(t, 202, ""); got.body["started"] != float64(1) {
			t.Fatalf("%s", got.raw)
		}
		movesEnded(t, tang)
		if a.fake.Exists("tang-gh/petalbook-secret-plans") {
			t.Fatal("somebody else's space got a repository")
		}
		tang.do("DELETE", movesPath+"/"+theirs, nil).want(t, 404, "not_found")
		if got := kai.do("GET", movesPath, nil).want(t, 200, ""); got.body["summary"] != nil {
			t.Fatalf("%s", got.raw)
		}
		for _, body := range []map[string]any{
			{"spaces": []map[string]any{}, "what": both, "target": myGitHub},
			{"all": true, "what": []string{}, "target": myGitHub},
			{"all": true, "what": []string{"pages"}, "target": myGitHub},
			{"spaces": make([]map[string]any, 1001), "what": both, "target": myGitHub},
		} {
			tang.do("POST", movesPath, body).want(t, 400, "invalid")
		}
		tang.do("POST", movesPath, map[string]any{"all": true, "what": both, "target": map[string]any{"provider": "github", "owner": "adm-nobody"}}).want(t, 403, "owner_not_allowed")
		kai.do("POST", movesPath, map[string]any{"all": true, "what": both, "target": myGitHub}).want(t, 409, "not_connected")
	})
}

func TestTheRightIsAskedAgainWhenAMoveRuns(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		kai := a.addUser("kai", pw, "member")
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		tang.adds(t, rhine, "kai", "owner")
		tangID := tang.do("GET", "/api/session", nil).want(t, 200, "").body["user"].(map[string]any)["id"].(string)
		g.hold("own:run")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, rhine, elbe)).want(t, 202, "")
		for range 2 {
			<-g.at
		}
		kai.do("PATCH", "/api/spaces/"+rhine+"/members/"+tangID, map[string]any{"role": "viewer"}).want(t, 200, "")
		disconnectRepos(t, tang, "github")
		g.release()
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["code"] != "forbidden" || moveOf(t, r, elbe)["code"] != "not_connected" {
			t.Fatalf("%s", r.raw)
		}
		if a.fake.Exists("tang-gh/petalbook-rhine") || a.fake.Exists("tang-gh/petalbook-elbe") {
			t.Fatal("a repository was made")
		}
	})
}

func TestAMoveThatWaitsIsCancelledAndTheSameRequestStartsNothingTwice(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		one, two, three := newSpace(t, tang, "One"), newSpace(t, tang, "Two"), newSpace(t, tang, "Three")
		g.hold("own:run")
		defer g.release()
		if got := tang.do("POST", movesPath, moveBody(both, one, two, three)).want(t, 202, ""); got.body["started"] != float64(3) {
			t.Fatalf("%s", got.raw)
		}
		// Two of one person run at once.
		ran := map[string]bool{<-g.at: true, <-g.at: true}
		var waits, runs string
		for _, id := range []string{one, two, three} {
			if ran[id] {
				runs = id
			} else {
				waits = id
			}
		}
		r := tang.do("GET", movesPath, nil).want(t, 200, "")
		if s := r.body["summary"].(map[string]any); s["running"] != float64(2) || s["waiting"] != float64(1) || moveOf(t, r, waits)["state"] != "waiting" {
			t.Fatalf("%s", r.raw)
		}
		again := tang.do("POST", movesPath, moveBody(both, one, two, three)).want(t, 202, "")
		if again.body["started"] != float64(0) || strings.Count(again.raw, `"busy"`) != 3 {
			t.Fatalf("%s", again.raw)
		}
		tang.do("PUT", "/api/spaces/"+waits+"/remote", map[string]any{"create": map[string]any{"owner": "tang-gh", "name": "other"},
			"credential": map[string]any{"type": "connection", "provider": "github"}}).want(t, 409, "busy")
		tang.do("DELETE", movesPath+"/"+runs, nil).want(t, 409, "conflict")
		tang.do("DELETE", movesPath+"/"+waits, nil).want(t, 204, "")
		tang.do("DELETE", movesPath+"/"+waits, nil).want(t, 409, "conflict")
		tang.do("DELETE", movesPath+"/ZZZZZZZZZZ", nil).want(t, 404, "not_found")
		g.release()
		r = movesEnded(t, tang)
		if s := r.body["summary"].(map[string]any); s["done"] != float64(2) || s["cancelled"] != float64(1) || moveOf(t, r, waits)["state"] != "cancelled" {
			t.Fatalf("%s", r.raw)
		}
		if a.fake.Exists("tang-gh/other") {
			t.Fatal("a refused connection made a repository")
		}
		if n := toldMoved(t, tang, 1); n[0]["payload"].(map[string]any)["done"] != float64(2) {
			t.Fatalf("%v", n)
		}
	})
}

func TestNothingIsToldWhenEveryMoveWasCancelled(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		one, two, three := newSpace(t, tang, "One"), newSpace(t, tang, "Two"), newSpace(t, tang, "Three")
		busy := []string{newSpace(t, tang, "Four"), tang.personalSpace()}
		g.hold("connect:check")
		defer g.release()
		// Two connections take both places of the person, so that the three wait.
		for _, id := range busy {
			tang.do("PUT", "/api/spaces/"+id+"/remote", map[string]any{"create": map[string]any{"owner": "tang-gh"},
				"credential": map[string]any{"type": "connection", "provider": "github"}}).want(t, 202, "")
			<-g.at
		}
		tang.do("POST", movesPath, moveBody(both, one, two, three)).want(t, 202, "")
		for _, id := range []string{one, two, three} {
			tang.do("DELETE", movesPath+"/"+id, nil).want(t, 204, "")
		}
		g.release()
		r := movesEnded(t, tang)
		if s := r.body["summary"].(map[string]any); s["cancelled"] != float64(3) || s["total"] != float64(3) {
			t.Fatalf("%s", r.raw)
		}
		toldMoved(t, tang, 0)
	})
}

// A file over the platform's limit refuses that one space, at the start or when
// its move runs, and the others go on.
func TestASpaceWithAFileOverTheLimitAloneIsRefused(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*moveGate, accOpts) {
		g, o := gateOpts(t)
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = g.hook
			s.FileLimit = func(string, string) int64 { return 40 }
		}
		return g, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		big, later, small := newSpace(t, tang, "Big"), newSpace(t, tang, "Later"), newSpace(t, tang, "Small")
		long := strings.Repeat("n", 30) + ".txt" // its content is over the limit
		attach(t, tang, big, long)
		attach(t, tang, small, "a.txt")
		g.hold("own:run")
		defer g.release()
		r := tang.do("POST", movesPath, moveBody(both, big, later, small)).want(t, 202, "")
		skipped := r.body["skipped"].([]any)
		if r.body["started"] != float64(2) || len(skipped) != 1 {
			t.Fatalf("%s", r.raw)
		}
		if k := skipped[0].(map[string]any); k["code"] != "attachments_too_large" || k["limit"] != float64(40) || k["count"] != float64(1) ||
			k["space"].(map[string]any)["id"] != big || len(k["files"].([]any)) != 1 {
			t.Fatalf("%s", r.raw)
		}
		attach(t, tang, later, long)
		g.release()
		r = movesEnded(t, tang)
		it := moveOf(t, r, later)
		if it["state"] != "failed" || it["code"] != "attachments_too_large" || it["limit"] != float64(40) || it["count"] != float64(1) || len(it["files"].([]any)) != 1 {
			t.Fatalf("%s", r.raw)
		}
		if moveOf(t, r, small)["state"] != "done" || a.fake.Exists("tang-gh/petalbook-later") {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A repository a failed move made is used when the request is sent again, and the
// list comes in pages.
func TestAMoveSentAgainUsesTheRepositoriesMadeBefore(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		kai := a.addUser("kai", pw, "member")
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		tang.adds(t, rhine, "kai", "owner")
		tangID := tang.do("GET", "/api/session", nil).want(t, 200, "").body["user"].(map[string]any)["id"].(string)
		g.hold("own:created")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		<-g.at
		kai.do("PATCH", "/api/spaces/"+rhine+"/members/"+tangID, map[string]any{"role": "viewer"}).want(t, 200, "")
		g.release()
		if r := movesEnded(t, tang); moveOf(t, r, rhine)["state"] != "failed" {
			t.Fatalf("%s", r.raw)
		}
		made := a.fake.Count("POST", "/user/repos")
		kai.do("PATCH", "/api/spaces/"+rhine+"/members/"+tangID, map[string]any{"role": "owner"}).want(t, 200, "")
		a.clock.Advance(time.Second)
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" || a.fake.Count("POST", "/user/repos") != made || a.fake.Exists("tang-gh/petalbook-rhine-2") {
			t.Fatalf("%d repositories before, %d after: %s", made, a.fake.Count("POST", "/user/repos"), r.raw)
		}
		tang.do("POST", movesPath, moveBody(both, elbe)).want(t, 202, "")
		movesEnded(t, tang)
		first := tang.do("GET", movesPath+"?limit=1", nil).want(t, 200, "")
		next, _ := first.body["next"].(string)
		if len(first.body["items"].([]any)) != 1 || next == "" {
			t.Fatalf("%s", first.raw)
		}
		second := tang.do("GET", movesPath+"?limit=1&cursor="+next, nil).want(t, 200, "")
		if second.body["next"] != "" || moveOf(t, second, rhine) == nil {
			t.Fatalf("%s then %s", first.raw, second.raw)
		}
	})
}

// Attachments that are in the space's own files move as those on the disk do,
// after a restart too.
func TestAttachmentsInTheSpacesFilesMoveToo(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		rhine := newSpace(t, tang, "Rhine")
		keptInItsFiles(t, a, rhine)
		attach(t, tang, rhine, "a.txt")
		g.hold("own:attachments")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		<-g.at
		a.h.Close()
		g.release()
		a.restart(t)
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		got := tang.do("GET", "/api/spaces/"+rhine+"/remote/assets", nil).want(t, 200, "")
		if !strings.Contains(got.raw, "petalbook-rhine-assets") {
			t.Fatalf("%s", got.raw)
		}
		var used int
		var place string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT r.used, s.attachments FROM remotes r JOIN spaces s ON s.id = r.space_id WHERE r.space_id = ? AND r.role = 'assets'`, rhine).Scan(&used, &place); err != nil {
			t.Fatal(err)
		}
		if used != store.AssetsMoved || place != "git" {
			t.Fatalf("used %d in %s: %s", used, place, got.raw)
		}
	})
}

// A space that was moved lately is not moved again yet: the move that would be
// its second waits, the other does not.
func TestASpaceMovedLatelyIsSkipped(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		tenant := store.DefaultTenantID
		for i, j := range []store.Job{{Kind: store.JobStorageMove, Subject: rhine}, {Kind: spaces.MoveKind, Subject: elbe}} {
			j.ID, j.TenantID, j.State, j.Created = fmt.Sprintf("LATELY%d", i), tenant, store.JobDone, a.clock.Now()
			if err := store.InsertJob(context.Background(), a.st.Q(), j); err != nil {
				t.Fatal(err)
			}
		}
		r := tang.do("POST", movesPath, moveBody(both, rhine, elbe)).want(t, 202, "")
		if skipped := r.body["skipped"].([]any); r.body["started"] != float64(0) || len(skipped) != 2 ||
			skipped[0].(map[string]any)["code"] != "move_cooldown" || skipped[1].(map[string]any)["code"] != "move_cooldown" {
			t.Fatalf("%s", r.raw)
		}
		// Elbe's attachments were moved; its notes were not.
		r = tang.do("POST", movesPath, moveBody([]string{"notes"}, rhine, elbe)).want(t, 202, "")
		if skipped := r.body["skipped"].([]any); r.body["started"] != float64(1) || len(skipped) != 1 ||
			skipped[0].(map[string]any)["space"].(map[string]any)["id"] != rhine {
			t.Fatalf("%s", r.raw)
		}
		movesEnded(t, tang)
	})
}

// In the middle of the moves the list says how many bytes there are in all, which
// never falls, and how many are sent; the time left is told only once two
// estimates in a row agree.
func TestTheProgressOfMovesInTheMiddle(t *testing.T) {
	t.Parallel()
	type holds struct {
		mu   sync.Mutex
		open map[string]chan struct{}
		at   chan string
	}
	gate := func(h *holds, id string) chan struct{} {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.open[id] == nil {
			h.open[id] = make(chan struct{})
		}
		return h.open[id]
	}
	setup := func(t *testing.T) (*holds, accOpts) {
		h := &holds{open: map[string]chan struct{}{}, at: make(chan string, 10)}
		o := ghOpts
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = func(ctx context.Context, id, step string) error {
				if step != "own:created" {
					return nil
				}
				h.at <- id
				select {
				case <-gate(h, id):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		return h, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, h *holds) {
		_, tang := ghSetup(t, a)
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		attach(t, tang, rhine, "a.txt")
		attach(t, tang, elbe, "b.txt")
		tang.do("POST", movesPath, moveBody(both, rhine, elbe)).want(t, 202, "")
		<-h.at
		<-h.at
		var total float64
		look := func() (done float64, left any, r result) {
			t.Helper()
			r = tang.do("GET", movesPath, nil).want(t, 200, "")
			s := r.body["summary"].(map[string]any)
			all, ok := s["bytesTotal"].(float64)
			if !ok || all < total {
				t.Fatalf("the bytes in all were %v: %s", total, r.raw)
			}
			total = all
			return s["bytesDone"].(float64), s["secondsLeft"], r
		}
		if done, left, r := look(); done != 0 || left != nil || total == 0 {
			t.Fatalf("at the start: %s", r.raw)
		}
		close(gate(h, rhine))
		deadline := time.Now().Add(30 * time.Second)
		for {
			done, left, r := look()
			if left != nil {
				t.Fatalf("no time has passed: %s", r.raw)
			}
			if moveOf(t, r, rhine)["state"] == "done" {
				if done <= 0 || done >= total {
					t.Fatalf("one of two is done: %s", r.raw)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s", r.raw)
			}
			time.Sleep(20 * time.Millisecond)
		}
		a.clock.Advance(10 * time.Second)
		done, left, r := look()
		if left != nil {
			t.Fatalf("the first estimate is not told: %s", r.raw)
		}
		a.clock.Advance(time.Second)
		_, left, r = look()
		want := 11 * (total - done) / done
		if got, ok := left.(float64); !ok || got < want-1 || got > want+1 {
			t.Fatalf("the second agrees with it, about %v: %s", want, r.raw)
		}
		close(gate(h, elbe))
		r = movesEnded(t, tang)
		s := r.body["summary"].(map[string]any)
		if s["bytesDone"] != s["bytesTotal"] || s["bytesTotal"].(float64) < total || s["secondsLeft"] != nil {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A rule that changed since the request is held to before anything is made.
func TestARuleChangedSinceIsHeldToWhenAMoveRuns(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		admin, tang := ghSetup(t, a)
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		attach(t, tang, elbe, "a.txt")
		g.hold("own:run")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		tang.do("POST", movesPath, moveBody([]string{"assets"}, elbe)).want(t, 202, "")
		<-g.at
		<-g.at
		admin.putSetting("storage.hosts", []string{"git.example.test"}).want(t, 200, "")
		g.release()
		r := movesEnded(t, tang)
		for _, id := range []string{rhine, elbe} {
			if it := moveOf(t, r, id); it["state"] != "failed" || it["code"] != "connection_not_allowed" {
				t.Fatalf("%s", r.raw)
			}
		}
		if n := a.fake.Count("POST", "/user/repos"); n != 0 {
			t.Fatalf("%d repositories were asked for", n)
		}
		// The site's administrator sees the jobs; an organization's would not.
		if list := admin.do("GET", "/api/admin/jobs?kind=storage.own", nil).want(t, 200, ""); !strings.Contains(list.raw, `"kind":"storage.own"`) || !strings.Contains(list.raw, `"code":"connection_not_allowed"`) {
			t.Fatalf("%s", list.raw)
		}
	})
}

// A restart in the middle makes no second repository.
func TestMovesGoOnAfterARestart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"own:run", "own:created", "connect:pushed", "own:notes", "own:attachments"} {
		t.Run(strings.ReplaceAll(step, ":", "-"), func(t *testing.T) {
			t.Parallel()
			eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
				_, tang := ghSetup(t, a)
				rhine := newSpace(t, tang, "Rhine")
				attach(t, tang, rhine, "a.txt")
				g.hold(step)
				defer g.release()
				tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
				<-g.at
				made := a.fake.Count("POST", "/user/repos")
				a.h.Close()
				g.release()
				a.restart(t)
				r := movesEnded(t, tang)
				if moveOf(t, r, rhine)["state"] != "done" {
					t.Fatalf("%s", r.raw)
				}
				if a.fake.Exists("tang-gh/petalbook-rhine-2") || a.fake.Exists("tang-gh/petalbook-rhine-assets-2") {
					t.Fatal("a second repository was made")
				}
				if got := a.fake.Count("POST", "/user/repos"); step != "own:run" && got != made {
					t.Fatalf("%d repositories asked for before the restart, %d after it", made, got)
				}
				toldMoved(t, tang, 1)
			})
		})
	}
}

// The platform's limit of new repositories is waited for.
func TestMovesWaitForThePlatformsLimit(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		rhine := newSpace(t, tang, "Rhine")
		g.hold("own:run")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		<-g.at
		a.fake.LimitUntil(a.clock.Now().Add(10 * time.Minute))
		g.release()
		deadline := time.Now().Add(30 * time.Second)
		for {
			r := tang.do("GET", movesPath, nil).want(t, 200, "")
			if s := r.body["summary"].(map[string]any); s["limitedUntil"] != nil {
				if s["waiting"] != float64(1) || s["failed"] != float64(0) || moveOf(t, r, rhine)["state"] != "waiting" {
					t.Fatalf("%s", r.raw)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no limit is told: %s", r.raw)
			}
			time.Sleep(20 * time.Millisecond)
		}
		a.clock.Advance(11 * time.Minute)
		a.restart(t)
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" || r.body["summary"].(map[string]any)["limitedUntil"] != nil {
			t.Fatalf("%s", r.raw)
		}
	})
}
