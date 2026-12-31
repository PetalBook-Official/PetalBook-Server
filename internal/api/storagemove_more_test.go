package api_test

import (
	"context"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// One move per space, one per tenant at a time; and nothing else changes the
// space's remotes while it is moved.
func TestMovesAreOnePerSpaceAndOnePerTenantAtATime(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		s1 := mkServerSpace(t, f.memB, "First")
		s2 := mkServerSpace(t, f.memB, "Second")
		release := make(chan struct{})
		entered := make(chan string, 4)
		p.at("history", func(ctx context.Context, space string) error {
			entered <- space
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		j1 := startMove(f.memB, s1, "tenant").want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		select {
		case <-entered:
		case <-time.After(20 * time.Second):
			t.Fatal("the move did not start")
		}
		// The same space again, and a change of its remote, are refused while it is moved.
		startMove(f.memB, s1, "tenant").want(t, 409, "busy")
		startMove(f.admB, s1, "server").want(t, 409, "busy")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		f.memB.do("PUT", "/api/spaces/"+s1+"/remote", connectBody("file://"+remote)).want(t, 409, "busy")
		// Another space of the tenant waits its turn: one move per tenant at a time.
		j2 := startMove(f.memB, s2, "tenant").want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		time.Sleep(300 * time.Millisecond)
		if st := f.admB.do("GET", "/api/admin/jobs/"+j2, nil).want(t, 200, "").body["job"].(map[string]any)["state"]; st != "queued" {
			t.Fatalf("the second move of the tenant is %v", st)
		}
		if st := f.admB.do("GET", "/api/admin/jobs/"+j1, nil).want(t, 200, "").body["job"].(map[string]any)["state"]; st != "running" {
			t.Fatalf("the first is %v", st)
		}
		// Eviction does not take a space that is being moved.
		f.root.do("POST", "/api/admin/spaces/"+s1+"/evict", nil).want(t, 409, "")
		close(release)
		for _, j := range []string{j1, j2} {
			if got := waitJob(t, f.admB, j); got["state"] != "done" {
				t.Fatalf("%v", got)
			}
		}
		for _, s := range []string{s1, s2} {
			f.memB.do("GET", "/api/spaces/"+s+"/remote", nil).want(t, 200, "")
		}
	})
}

// A move that the server's stop cut short goes on after it: until the switch is
// recorded the space is where it was, and then everything is at the target, in
// the repository made before the stop.
func TestAMoveStoppedWithTheServerGoesOnAfterIt(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Stopped")
		pid := addPage(t, f.memB, sid, "One", "one\n")
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		// The run after the restart waits at the same step until it is let go.
		var runs atomic.Int32
		p.at("before-switch", func(ctx context.Context, space string) error {
			if runs.Add(1) == 1 {
				entered <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		j := startMove(f.memB, sid, "tenant").want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		select {
		case <-entered:
		case <-time.After(20 * time.Second):
			t.Fatal("the move did not start")
		}
		a.restart(t)
		f.memB.do("GET", "/api/spaces/"+sid+"/remote", nil).want(t, 404, "not_found")
		f.memB.do("GET", "/api/spaces/"+sid+"/storage/move", nil).want(t, 200, "")
		addPage(t, f.memB, sid, "Two", "two\n")
		close(release)
		if got := waitJob(t, f.admB, j); got["state"] != "done" {
			t.Fatalf("%v", got)
		}
		f.memB.do("GET", "/api/spaces/"+sid+"/remote", nil).want(t, 200, "")
		if b := f.memB.do("GET", "/api/spaces/"+sid+"/pages/"+pid, nil).want(t, 200, "").body["body"].(string); !strings.Contains(b, "one") {
			t.Fatalf("%q", b)
		}
		bare := a.fake.BareDir("acme-gh/stopped")
		if got := rg(t, bare, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(got, "Two") || !strings.Contains(got, "One") {
			t.Fatalf("the new repository has %s", got)
		}
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["spaces"] != float64(1) {
			t.Fatalf("%v", g)
		}
	})
}

// An evicted or partial space has its whole history fetched before it is pushed:
// the new repository has every version, not only the current ones.
func TestAPartialSpaceMovesWithItsWholeHistory(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 3)
		sid := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Partial Notes", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		// The cache state is recorded in the background.
		cache := func() any {
			return f.admB.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]
		}
		c := cache()
		for end := time.Now().Add(30 * time.Second); c != "partial" && time.Now().Before(end); c = cache() {
			time.Sleep(20 * time.Millisecond)
		}
		if c != "partial" {
			t.Fatalf("the clone is %v here, not partial", c)
		}
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		want := rg(t, remote, "rev-list", "--count", "main")
		bare := a.fake.BareDir("acme-gh/partial-notes")
		if got := rg(t, bare, "rev-list", "--count", "main"); got != want {
			t.Fatalf("the new repository has %s commits, the old %s", got, want)
		}
		// Every object of every version is there: nothing is missing in the new repository.
		rg(t, bare, "fsck", "--connectivity-only", "--no-dangling")
		if got := rg(t, bare, "rev-list", "--objects", "--all", "--missing=print"); strings.Contains(got, "?") {
			t.Fatalf("the new repository lacks objects:\n%s", got)
		}
		if got, want := rg(t, bare, "rev-parse", "main"), rg(t, remote, "rev-parse", "main"); got != want {
			t.Fatalf("the new repository is at %s, the old at %s", got, want)
		}
	})
}

// Many spaces at once: 3.5's bulk action move_storage, with a confirmation that
// shows where each is and where it goes, and what would refuse.
func TestSpacesMoveInBulkWithAConfirmation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		s1 := mkServerSpace(t, f.memB, "Bulk One")
		s2 := mkServerSpace(t, f.memB, "Bulk Two")
		at := mkAtTarget(f.memB, "Bulk Three").want(t, 201, "").body["id"].(string)
		addPage(t, f.memB, s1, "One", "one\n")
		addPage(t, f.memB, s2, "Two", "two\n")
		a.clock.Advance(time.Hour)
		confirm := func(c *client, spaces []string, mode any) result {
			return c.do("POST", "/api/admin/confirm", map[string]any{"action": "move_storage", "spaces": spaces, "mode": mode})
		}
		// What is not allowed is refused before any plan.
		confirm(f.admB, []string{s1}, "own").want(t, 400, "invalid")
		confirm(f.admB, []string{s1}, nil).want(t, 400, "invalid")
		confirm(f.memB, []string{s1}, "tenant").want(t, 403, "forbidden")
		confirm(f.admA, []string{s1}, "tenant").want(t, 404, "not_found")
		// The plan: each space with where it is, and the one that cannot go says why.
		c := confirm(f.admB, []string{s1, s2, at}, "tenant").want(t, 200, "")
		plan := c.body["plan"].([]any)
		if len(plan) != 3 {
			t.Fatalf("%s", c.raw)
		}
		for _, pl := range plan {
			l := pl.(map[string]any)
			want := "server"
			if l["space"].(map[string]any)["id"] == at {
				want = "tenant"
			}
			if l["action"] != "move_storage" || l["to"] != "tenant" || l["from"] != want {
				t.Fatalf("%v", l)
			}
		}
		bl := c.body["blockers"].([]any)
		if len(bl) != 1 || bl[0].(map[string]any)["space"] != at || bl[0].(map[string]any)["reason"] != "conflict" {
			t.Fatalf("%s", c.raw)
		}
		// The bulk job moves what it can, lists what it could not, and writes an audit row for each that moved.
		b := f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "")
		j := waitJob(t, f.admB, b.body["job"].(map[string]any)["id"].(string))
		failed := j["failed"].([]any)
		if j["state"] != "done" || j["done"] != float64(2) || len(failed) != 1 || failed[0].(map[string]any)["id"] != at || failed[0].(map[string]any)["code"] != "conflict" {
			t.Fatalf("%v", j)
		}
		// The bulk job has queued them: each is a job of its own.
		for _, s := range []string{s1, s2} {
			eventually(t, "the move of "+s, func() bool {
				j, ok := f.memB.do("GET", "/api/spaces/"+s+"/storage/move", nil).body["job"].(map[string]any)
				return ok && j["state"] == "done"
			})
			rm := f.memB.do("GET", "/api/spaces/"+s+"/remote", nil).want(t, 200, "")
			if rm.body["credential"].(map[string]any)["via"] != "tenant" {
				t.Fatalf("%s", rm.raw)
			}
		}
		if got := remoteFiles(t, a, "acme-gh/bulk-one"); !strings.Contains(got, ".md") {
			t.Fatalf("%s", got)
		}
		if rows := f.admB.audit(t, "space_storage_moved"); len(rows) != 2 {
			t.Fatalf("%v", rows)
		}
		// A token is for the plan it was made for: a space that moved since makes it stale.
		s3 := mkServerSpace(t, f.memB, "Bulk Four")
		c2 := confirm(f.admB, []string{s3}, "tenant").want(t, 200, "")
		if j := moved(t, f.memB, f.admB, s3, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": c2.body["confirm"]}).want(t, 409, "confirm_stale")
		// A token of another action is not a bulk move's, and one cannot be used twice.
		f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": c.body["confirm"]}).want(t, 404, "not_found")
	})
}

func TestTheMovesListOfATenant(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, target := targetFx(t, a, "")
		path := "/api/admin/tenants/" + f.tenB + "/storage/moves"
		srv := mkServerSpace(t, f.memB, "Server One")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		own := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Own One", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		at := mkAtTarget(f.memB, "Target One").want(t, 201, "").body["id"].(string)
		// New spaces go to the server: the ones elsewhere are offered a move.
		r := f.admB.do("GET", path, nil).want(t, 200, "")
		eff := r.body["effective"].(map[string]any)
		if eff["mode"] != "server" || eff["usable"] != true {
			t.Fatalf("%s", r.raw)
		}
		ids := func(r result) []string {
			var out []string
			for _, it := range items(t, r) {
				out = append(out, it["space"].(map[string]any)["id"].(string))
			}
			sort.Strings(out)
			return out
		}
		same := func(got []string, want ...string) {
			t.Helper()
			sort.Strings(want)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("%v, want %v", got, want)
			}
		}
		// (The fixture has a server space of B's own, f.spaceB: it is where new ones go now.)
		same(ids(r), own, at)
		it := items(t, r)[0]
		if it["to"] != "server" || it["space"].(map[string]any)["name"] == "" {
			t.Fatalf("%v", it)
		}
		// The tenant's default is its target now: the spaces on the server and the one of its own are offered.
		putMode(t, f.admB, "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"value": "tenant"})
		r = f.admB.do("GET", path, nil).want(t, 200, "")
		if eff := r.body["effective"].(map[string]any); eff["mode"] != "tenant" || eff["target"] != target {
			t.Fatalf("%s", r.raw)
		}
		same(ids(r), own, srv, f.spaceB)
		// ?mode= is the mode a space is in now; paged, in the order of the index.
		same(ids(f.admB.do("GET", path+"?mode=own", nil).want(t, 200, "")), own)
		var paged []string
		cursor := ""
		for {
			p := f.admB.do("GET", path+"?limit=1&cursor="+cursor, nil).want(t, 200, "")
			if len(items(t, p)) != 1 {
				t.Fatalf("%s", p.raw)
			}
			paged = append(paged, ids(p)...)
			if cursor, _ = p.body["next"].(string); cursor == "" {
				break
			}
		}
		sort.Strings(paged)
		same(paged, own, srv, f.spaceB)
		f.admB.do("GET", path+"?mode=elsewhere", nil).want(t, 400, "invalid")
		f.admB.do("GET", path+"?cursor=nonsense", nil).want(t, 400, "invalid")
		f.admB.do("GET", path+"?limit=0", nil).want(t, 400, "invalid")
		// Moved over, a space is not offered again.
		if j := moved(t, f.memB, f.admB, own, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		same(ids(f.admB.do("GET", path, nil).want(t, 200, "")), srv, f.spaceB)
		// Who may read it: the tenant's administrators, never its members or another tenant's.
		f.memB.do("GET", path, nil).want(t, 403, "forbidden")
		f.admA.do("GET", path, nil).want(t, 404, "not_found")
		f.root.do("GET", path, nil).want(t, 200, "")
		// With no target that works there is nothing to move to.
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 409, "conflict") // spaces are on it
		r = f.admA.do("GET", "/api/admin/tenants/"+f.tenA+"/storage/moves", nil).want(t, 200, "")
		if len(items(t, r)) != 0 || r.body["effective"].(map[string]any)["mode"] != "server" {
			t.Fatalf("%s", r.raw)
		}
	})
}
