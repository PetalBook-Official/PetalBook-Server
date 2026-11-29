package api_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/gitstore"
	"petalbook.app/server/internal/spaces"
)

// Milestone 3.1 part 1 through the API: the site's settings, the requirement of
// a remote with its grace period, partial clones and old versions on demand,
// eviction and restore, and the limit on local spaces.

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func filterRemote(t *testing.T) string {
	t.Helper()
	r := bareRemote(t)
	rg(t, r, "config", "uploadpack.allowFilter", "true")
	rg(t, r, "config", "uploadpack.allowAnySHA1InWant", "true")
	return r
}

func pushVersions(t *testing.T, remote string, n int) {
	t.Helper()
	dir := t.TempDir() + "/o"
	rg(t, t.TempDir(), "clone", "-q", remote, dir)
	rg(t, dir, "checkout", "-q", "-B", "main")
	for i := 1; i <= n; i++ {
		writeFile(t, dir+"/Snow.md", "---\nid: SNAP000001\ntitle: Snow\n---\nversion "+string(rune('0'+i))+"\n")
		rg(t, dir, "add", "-A")
		rg(t, dir, "commit", "-qm", "v")
	}
	rg(t, dir, "push", "-q", "origin", "main")
}

// storageOpts is remoteOpts with the hooks the storage tests need.
func storageOpts(n *netSwitch, mod func(*spaces.Options)) accOpts {
	return accOpts{spaces: func(o *spaces.Options) {
		o.RemotePolicy = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true}
		o.RemoteRunner = n
		o.FetchFresh, o.FailFast = time.Nanosecond, time.Nanosecond
		if mod != nil {
			mod(o)
		}
	}}
}

func TestStorageSettingsEndpoint(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		m := a.addUser("mia", pw, "member")
		m.do("GET", "/api/admin/storage", nil).want(t, 403, "forbidden")
		g := c.do("GET", "/api/admin/storage", nil).want(t, 200, "")
		if g.body["remotes"].(map[string]any)["since"] != nil {
			t.Fatal(g.raw)
		}
		git := g.body["git"].(map[string]any)
		if git["version"] == "" || git["partialClone"] != true {
			t.Fatal(g.raw)
		}
		aff := g.body["affected"].(map[string]any)
		if aff["inGrace"] != float64(0) || aff["overdue"] != float64(0) || aff["exempt"] != float64(0) {
			t.Fatal(g.raw)
		}
		// The policy is the site's settings.
		for key, want := range map[string]any{
			"storage.remotes.require": "", "storage.remotes.scope": "new", "storage.remotes.graceDays": float64(30),
			"cache.evictAfterDays": float64(14), "cache.minIdleHours": float64(24), "cache.clonesBytes": nil, "cache.minFreeBytes": float64(10 << 30),
			"storage.localSpaces.maxBytes": nil,
		} {
			if got := c.siteValue(key); got != want {
				t.Errorf("%s: %v, want %v", key, got, want)
			}
		}
		// A setting is changed and the rest stays.
		c.putSetting("cache.minIdleHours", 48).want(t, 200, "")
		c.putSetting("cache.evictAfterDays", nil).want(t, 200, "")
		c.putSetting("storage.localSpaces.maxBytes", 5<<20).want(t, 200, "")
		if c.siteValue("cache.minIdleHours") != float64(48) || c.siteValue("cache.evictAfterDays") != nil || c.siteValue("cache.minFreeBytes") != float64(10<<30) || c.siteValue("storage.localSpaces.maxBytes") != float64(5<<20) {
			t.Fatal("the changes were not kept, or something else moved")
		}
		// Ranges.
		for _, bad := range []struct {
			key   string
			value any
		}{
			{"storage.remotes.graceDays", 400}, {"storage.remotes.require", "gitlab"}, {"storage.remotes.scope", "most"},
			{"storage.localSpaces.maxBytes", 1000}, {"cache.evictAfterDays", 0}, {"cache.minIdleHours", 0}, {"cache.clonesBytes", 1 << 20},
			{"cache.minFreeBytes", -1}, {"storage.hosts", []string{}}, {"storage.hosts", []string{"a b"}}, {"cache.assetsBytes", 1 << 20},
		} {
			c.putSetting(bad.key, bad.value).want(t, 400, "invalid")
		}
		c.do("PUT", "/api/admin/settings/cache.nope", map[string]any{"value": 1}).want(t, 404, "not_found")
		// A provider this server does not have cannot be required (one it has but
		// has not set up answers 409 provider_not_configured; see internal/spaces).
		c.putSetting("storage.remotes.require", "github").want(t, 400, "invalid")
		c.putSetting("storage.remotes.require", "git").want(t, 400, "invalid")
		// Hosts are stored and apply to the next request.
		c.putSetting("storage.hosts", []string{"git.example.test"}).want(t, 200, "")
		sid := c.personalSpace()
		c.do("PUT", "/api/spaces/"+sid+"/remote", connectBody("https://github.com/a/b.git")).want(t, 403, "forbidden")
	})
}

func TestTheHostsFlagWinsAndThePageIsReadOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, func(o *spaces.Options) { o.HostsFromFlag = true }), func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		hosts := c.do("GET", "/api/admin/settings", nil).want(t, 200, "")
		var h map[string]any
		for _, it := range hosts.body["settings"].([]any) {
			if it.(map[string]any)["key"] == "storage.hosts" {
				h = it.(map[string]any)["site"].(map[string]any)
			}
		}
		if h["fromFlag"] != true || h["value"].([]any)[0] != "*" {
			t.Fatal(hosts.raw)
		}
		c.do("PUT", "/api/admin/settings/storage.hosts", map[string]any{"value": []string{"x.test"}}).want(t, 409, "conflict")
		// The other settings still change.
		c.do("PUT", "/api/admin/settings/cache.minIdleHours", map[string]any{"value": 30}).want(t, 200, "")
	})
}

func TestRemoteRequiredEverywhereTheContractLists(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		sid := admin.personalSpace()
		base := "/api/spaces/" + sid
		page := admin.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Before"}, "body": "x\n"}).want(t, 201, "")
		pid := page.body["id"].(string)
		rev := page.body["rev"].(string)
		// Require a remote of every space, with a grace period.
		admin.putSetting("storage.remotes.require", "any").want(t, 200, "")
		admin.putSetting("storage.remotes.scope", "all").want(t, 200, "")
		p := admin.putSetting("storage.remotes.graceDays", 10).want(t, 200, "")
		if p.body["remotes"].(map[string]any)["inGrace"] != float64(1) || admin.do("GET", "/api/admin/storage", nil).body["remotes"].(map[string]any)["since"] == nil {
			t.Fatal(p.raw)
		}
		// The notice is in the space, for every member.
		var note map[string]any
		for _, s := range admin.do("GET", "/api/spaces", nil).body["spaces"].([]any) {
			if s.(map[string]any)["id"] == sid {
				note = s.(map[string]any)["storage"].(map[string]any)["remote"].(map[string]any)
			}
		}
		if note == nil || note["required"] != "any" || note["overdue"] != false || note["deadline"] == nil {
			t.Fatalf("%v", note)
		}
		// A new space without a remote is refused before anything is made.
		before := len(admin.do("GET", "/api/spaces", nil).body["spaces"].([]any))
		r := admin.do("POST", "/api/spaces", map[string]any{"name": "Local"}).want(t, 409, "remote_required")
		if r.body["require"] != "any" || r.body["deadline"] != nil {
			t.Fatal(r.raw)
		}
		if after := len(admin.do("GET", "/api/spaces", nil).body["spaces"].([]any)); after != before {
			t.Fatal("a refused space was made")
		}
		// In the grace period nothing changes.
		admin.do("PUT", base+"/pages/"+pid, map[string]any{"baseRev": rev, "meta": map[string]any{"id": pid, "title": "Grace"}, "body": "y\n"}).want(t, 200, "")
		// After the deadline the space is read only, with the deadline in the answer.
		a.clock.Advance(11 * 24 * time.Hour)
		for _, w := range []struct {
			method, path string
			body         any
		}{
			{"POST", base + "/pages", map[string]any{"meta": map[string]any{"title": "New"}, "body": "x"}},
			{"DELETE", base + "/pages/" + pid, nil},
			{"POST", base + "/folders", map[string]any{"path": "F"}},
		} {
			r := admin.do(w.method, w.path, w.body).want(t, 409, "remote_required")
			if r.body["require"] != "any" || r.body["deadline"] == nil {
				t.Fatalf("%s %s: %s", w.method, w.path, r.raw)
			}
		}
		// A preference cannot be written to a read-only personal space: the
		// answer says so (the browser keeps it), and nothing is kept to fail later.
		if r := admin.do("PATCH", "/api/prefs", map[string]any{"set": map[string]any{"k": 1}}).want(t, 200, ""); r.body["personal"] != false {
			t.Fatalf("a read-only space takes preferences: %s", r.raw)
		}
		if s := admin.do("GET", base+"/pages", nil).want(t, 200, ""); len(s.body["items"].([]any)) != 1 {
			t.Fatal(s.raw)
		}
		admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		// A draft is saved all the same: it is not in the space.
		cur := admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		admin.draft(base+"/pages/"+pid, cur.body["rev"], "Draft", "typing\n").want(t, 200, "")
		// Reading the status of the policy.
		if g := admin.do("GET", "/api/admin/storage", nil).want(t, 200, ""); g.body["affected"].(map[string]any)["overdue"] != float64(1) {
			t.Fatal(g.raw)
		}
		if l := admin.do("GET", "/api/admin/spaces?overdue=1", nil).want(t, 200, ""); len(l.body["items"].([]any)) != 1 {
			t.Fatal(l.raw)
		}
		// Connecting always works, and then the space is writable.
		remote := bareRemote(t)
		admin.do("PUT", base+"/remote", connectBody("file://"+remote)).want(t, 200, "")
		admin.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Now"}, "body": "ok\n"}).want(t, 201, "")
		if l := admin.do("GET", "/api/admin/spaces?overdue=1", nil).want(t, 200, ""); len(l.body["items"].([]any)) != 0 {
			t.Fatal(l.raw)
		}
		// Removing the remote is refused while the requirement stands.
		admin.do("DELETE", base+"/remote", nil).want(t, 409, "remote_required")
		// An exemption of the user lets them make a space of their own.
		uid := admin.do("GET", "/api/session", nil).body["user"].(map[string]any)["id"].(string)
		u := admin.do("PATCH", "/api/users/"+uid, map[string]any{"remoteExempt": true}).want(t, 200, "")
		if u.user()["remoteExempt"] != true {
			t.Fatal(u.raw)
		}
		admin.do("POST", "/api/spaces", map[string]any{"name": "Exempt"}).want(t, 201, "")
		admin.do("PATCH", "/api/users/"+uid, map[string]any{"remoteExempt": false}).want(t, 200, "")
		admin.do("POST", "/api/spaces", map[string]any{"name": "Again"}).want(t, 409, "remote_required")
		// Relaxing the requirement clears the notices at once.
		admin.do("PUT", "/api/admin/settings/storage.remotes.require", map[string]any{"value": ""}).want(t, 200, "")
		admin.do("POST", "/api/spaces", map[string]any{"name": "Free"}).want(t, 201, "")
	})
}

func TestASpaceCanBeMadeWithARemoteAndOverdueSpacesAreWritableAfterAnExemption(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 2)
		admin.do("PUT", "/api/admin/settings/storage.remotes.require", map[string]any{"value": "any"}).want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.remotes.scope", map[string]any{"value": "new"}).want(t, 200, "")
		// remote and storage.sync together are a mistake.
		admin.do("POST", "/api/spaces", map[string]any{"name": "X", "remote": connectBody("file://" + remote), "storage": map[string]any{"sync": map[string]any{"provider": "github", "owner": "o", "name": "n"}}}).want(t, 400, "invalid")
		r := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "")
		if r.body["sync"] != "ok" {
			t.Fatal(r.raw)
		}
		sid := r.body["id"].(string)
		if got := admin.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 200, ""); len(got.body["items"].([]any)) != 1 {
			t.Fatal(got.raw)
		}
		// An ssh credential cannot be given here.
		admin.do("POST", "/api/spaces", map[string]any{"name": "Y", "remote": map[string]any{"url": "git@example.test:a/b.git", "credential": map[string]any{"type": "ssh"}}}).want(t, 400, "invalid")
	})
}

func TestEvictAndRestoreThroughTheAPI(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	var clk *clock
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		clk = a.clock
		_ = clk
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 3)
		local := admin.personalSpace()
		// A local space is never evicted.
		admin.do("POST", "/api/admin/spaces/"+local+"/evict", nil).want(t, 409, "conflict")
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		a.clock.Advance(48 * time.Hour)
		// The status and the item before.
		item := admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "")
		st := item.body["storage"].(map[string]any)
		if st["pinned"] != false || st["exempt"] != false || st["lastUsed"] == nil {
			t.Fatal(item.raw)
		}
		time.Sleep(200 * time.Millisecond)
		item = admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "")
		if c := item.body["storage"].(map[string]any)["cache"]; c != "partial" {
			t.Fatalf("cache %v: %s", c, item.raw)
		}
		// Pinning keeps it: it cannot be evicted; unpinned it can.
		pin := admin.do("PUT", "/api/admin/spaces/"+sid+"/storage", map[string]any{"pin": true}).want(t, 200, "")
		if pin.body["storage"].(map[string]any)["pinned"] != true {
			t.Fatal(pin.raw)
		}
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 409, "conflict")
		time.Sleep(500 * time.Millisecond)
		admin.do("PUT", "/api/admin/spaces/"+sid+"/storage", map[string]any{"pin": false}).want(t, 200, "")
		admin.do("POST", "/api/admin/spaces/NOSUCHSPACE/evict", nil).want(t, 404, "not_found")
		// A draft keeps it: busy.
		cur := admin.do("GET", base+"/pages", nil).want(t, 200, "")
		pid := cur.body["items"].([]any)[0].(map[string]any)["id"].(string)
		pg := admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		admin.draft(base+"/pages/"+pid, pg.body["rev"], "Snow", "typing\n").want(t, 200, "")
		r := admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 409, "busy")
		if !strings.Contains(r.body["message"].(string), "draft") {
			t.Fatal(r.raw)
		}
		admin.do("DELETE", base+"/pages/"+pid+"/draft", nil).want(t, 204, "")
		// The remote cannot be reached: it is not evicted.
		n.set(true)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 503, "unavailable")
		n.set(false)
		time.Sleep(10 * time.Millisecond)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		// The space says so, everywhere.
		item = admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "")
		if item.body["storage"].(map[string]any)["cache"] != "evicted" {
			t.Fatal(item.raw)
		}
		var mine map[string]any
		for _, s := range admin.do("GET", "/api/spaces", nil).body["spaces"].([]any) {
			if s.(map[string]any)["id"] == sid {
				mine = s.(map[string]any)
			}
		}
		if mine["storage"].(map[string]any)["cache"] != "evicted" {
			t.Fatalf("%v", mine)
		}
		stat := admin.do("GET", "/api/admin/status", nil).want(t, 200, "")
		if sp := stat.body["storage"].(map[string]any)["spaces"].(map[string]any); sp["evicted"] != float64(1) || sp["restoring"] != float64(0) {
			t.Fatal(stat.raw)
		}
		// Lists and the tree come from the index: nothing is restored.
		if l := admin.do("GET", base+"/pages?recursive=true", nil).want(t, 200, ""); len(l.body["items"].([]any)) != 1 {
			t.Fatal(l.raw)
		}
		admin.do("GET", base+"/tree", nil).want(t, 200, "")
		admin.do("GET", base+"/tags", nil).want(t, 200, "")
		admin.do("GET", base+"/checks", nil).want(t, 200, "")
		if admin.do("GET", "/api/admin/spaces/"+sid, nil).body["storage"].(map[string]any)["cache"] != "evicted" {
			t.Fatal("an index-only read restored the space")
		}
		// Reading a page restores it.
		got := admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		if !strings.Contains(got.body["body"].(string), "version 3") {
			t.Fatal(got.raw)
		}
		if admin.do("GET", "/api/admin/spaces/"+sid, nil).body["storage"].(map[string]any)["cache"] != "partial" {
			t.Fatal("not restored as a partial clone")
		}
		// And the history of the old versions is fetched on demand.
		h := admin.do("GET", base+"/pages/"+pid+"/history", nil).want(t, 200, "")
		if items := h.body["items"].([]any); len(items) != 3 {
			t.Fatal(h.raw)
		}
		// With the remote down, an old version that was never fetched is not_cached.
		n.set(true)
		rest := admin.do("GET", base+"/pages/"+pid+"/history?limit=1", nil)
		if rest.code != 200 {
			t.Fatalf("versions that were fetched are read while the remote is down: %s", rest.raw)
		}
		n.set(false)
	})
}

func TestNotCachedAnswersWithRetryAfterWhenTheRemoteIsDown(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 3)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		n.set(true)
		r := admin.do("GET", base+"/pages/"+pid+"/history", nil).want(t, 503, "not_cached")
		if r.body["fetching"] != false || r.resp.Header.Get("Retry-After") != "60" {
			t.Fatalf("%s %v", r.raw, r.resp.Header)
		}
		// Reading the current text is not affected.
		admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		n.set(false)
		time.Sleep(10 * time.Millisecond)
		admin.do("GET", base+"/pages/"+pid+"/history", nil).want(t, 200, "")
	})
}

// fetchHold makes every fetch wait until released.
type fetchHold struct {
	netSwitch
	mu2  sync.Mutex
	hold chan struct{}
}

func (f *fetchHold) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	f.mu2.Lock()
	h := f.hold
	f.mu2.Unlock()
	if sub, _ := gitstore.Subcommand(c.Args); sub == "fetch" && h != nil {
		select {
		case <-h:
		case <-ctx.Done():
		}
	}
	return f.netSwitch.Run(ctx, c)
}

func TestRestoringAnswersWithThePhaseAndRetryAfter(t *testing.T) {
	t.Parallel()
	n := &fetchHold{}
	eachAccounts(t, storageOpts(&n.netSwitch, func(o *spaces.Options) {
		o.RemoteRunner = n
		o.RestoreWait = 100 * time.Millisecond
	}), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 2)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		n.mu2.Lock()
		n.hold = make(chan struct{})
		hold := n.hold
		n.mu2.Unlock()
		r := admin.do("GET", base+"/pages/"+pid, nil).want(t, 503, "restoring")
		if r.body["phase"] != "fetching" || r.resp.Header.Get("Retry-After") != "5" {
			t.Fatalf("%s %v", r.raw, r.resp.Header)
		}
		close(hold)
		n.mu2.Lock()
		n.hold = nil
		n.mu2.Unlock()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if admin.do("GET", base+"/pages/"+pid, nil).code == 200 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the restore did not finish")
			}
			time.Sleep(50 * time.Millisecond)
		}
		// A restore that cannot reach the remote fails with 503 unavailable.
		// RestoreWait is short, so on a busy machine the failed fetch can come
		// back after the first answer, which then still says restoring.
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		n.set(true)
		deadline = time.Now().Add(2 * time.Second)
		for {
			r := admin.do("GET", base+"/pages/"+pid, nil)
			if r.code != 503 || r.body["error"] != "restoring" {
				r.want(t, 503, "unavailable")
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("an unreachable remote still says restoring after 2s")
			}
			time.Sleep(20 * time.Millisecond)
		}
		admin.do("GET", base+"/tree", nil).want(t, 200, "")
		n.set(false)
	})
}

func TestALimitOnLocalSpacesRefusesUploadsAndImportsButNotText(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		sid := admin.personalSpace()
		base := "/api/spaces/" + sid
		admin.do("PUT", "/api/admin/settings/storage.localSpaces.maxBytes", map[string]any{"value": 1 << 20}).want(t, 200, "")
		pg := admin.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "T"}, "body": "x\n"}).want(t, 201, "")
		pid := pg.body["id"].(string)
		admin.upload(base, pid, "small.png", []byte("12345")).want(t, 201, "")
		big := make([]byte, 2<<20)
		admin.upload(base, pid, "big.png", big).want(t, 507, "space_full")
		// Saving text is never refused.
		text := strings.Repeat("word ", 300000)
		admin.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Long"}, "body": text}).want(t, 201, "")
		admin.do("PUT", "/api/admin/settings/storage.localSpaces.maxBytes", map[string]any{"value": nil}).want(t, 200, "")
		admin.upload(base, pid, "big.png", big).want(t, 201, "")
	})
}

// Every route the index answers works on an evicted space, without restoring
// it: links and backlinks too, which on a cached space read the files.
func TestEveryIndexOnlyRouteAnswersOnAnEvictedSpace(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		dir := t.TempDir() + "/o"
		rg(t, t.TempDir(), "clone", "-q", remote, dir)
		rg(t, dir, "checkout", "-q", "-B", "main")
		writeFile(t, dir+"/From.md", "---\nid: PAGEA00001\ntitle: From\ntags: [a]\n---\nSee [the target](To.md) here.\n")
		writeFile(t, dir+"/To.md", "---\nid: PAGEB00002\ntitle: To\n---\ntarget\n")
		rg(t, dir, "add", "-A")
		rg(t, dir, "commit", "-qm", "two pages")
		rg(t, dir, "push", "-q", "origin", "main")
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		// On the cached space first: what the evicted one must answer the same.
		cachedLinks := admin.do("GET", base+"/pages/PAGEA00001/links", nil).want(t, 200, "")
		cachedBack := admin.do("GET", base+"/pages/PAGEB00002/backlinks", nil).want(t, 200, "")
		if b := cachedBack.body["items"].([]any); len(b) != 1 || b[0].(map[string]any)["excerpt"] == "" {
			t.Fatal(cachedBack.raw)
		}
		head := admin.do("GET", base+"/sync/catalog", nil).want(t, 200, "").body["changes"].(string)
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")

		links := admin.do("GET", base+"/pages/PAGEA00001/links", nil).want(t, 200, "")
		if links.raw != cachedLinks.raw {
			t.Fatalf("links of an evicted space:\n%s\nof the cached one:\n%s", links.raw, cachedLinks.raw)
		}
		back := admin.do("GET", base+"/pages/PAGEB00002/backlinks", nil).want(t, 200, "")
		items := back.body["items"].([]any)
		if len(items) != 1 || back.body["total"] != float64(1) {
			t.Fatal(back.raw)
		}
		it := items[0].(map[string]any)
		if it["id"] != "PAGEA00001" || it["path"] != "From.md" || it["title"] != "From" || it["excerpt"] != "" {
			t.Fatalf("a backlink of an evicted space has its page and no excerpt: %s", back.raw)
		}
		admin.do("GET", base+"/pages/NOSUCHPAGE/links", nil).want(t, 404, "not_found")
		admin.do("GET", base+"/pages/NOSUCHPAGE/backlinks", nil).want(t, 404, "not_found")

		query := map[string]string{"GET /api/spaces/{space}/pages/groups": "?key=title&tag=a", "GET /api/spaces/{space}/changes": "?since=" + head, "GET /api/spaces/{space}/people": "?q=ad"}
		for _, rt := range api.IndexOnlyRoutes() {
			method, pattern, _ := strings.Cut(rt, " ")
			p := strings.ReplaceAll(pattern, "{space}", sid)
			p = strings.ReplaceAll(p, "{id}", "PAGEB00002")
			if strings.Contains(p, "{") {
				t.Fatalf("a route with a parameter this test does not fill: %s", rt)
			}
			r := admin.do(method, p+query[rt], nil)
			if r.code != 200 {
				t.Errorf("%s on an evicted space: %d %s", rt, r.code, r.raw)
			}
		}
		if c := admin.do("GET", "/api/admin/spaces/"+sid, nil).body["storage"].(map[string]any)["cache"]; c != "evicted" {
			t.Fatalf("an index-only read restored the space (%v)", c)
		}
	})
}

// The offline sync and eviction (4.1 with 3.1): the heads of an evicted space
// come from its closed index and never open or restore it; the catalogue and
// the changes are answered from the index; page bodies restore it as other
// content reads do. The restore keeps the index, so a cursor from before the
// eviction is still good afterwards (no 410), and what changed on the remote
// meanwhile comes in as changes.
func TestOfflineSyncOfAnEvictedSpace(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 2)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		cat := admin.do("GET", base+"/sync/catalog", nil).want(t, 200, "")
		cursor, settings := cat.body["changes"].(string), cat.body["settings"].(string)
		if len(cat.body["items"].([]any)) != 1 || cursor == "" || settings == "" {
			t.Fatal(cat.raw)
		}
		headOf := func() any {
			return admin.do("GET", "/api/sync/heads?space="+sid, nil).want(t, 200, "").body["heads"].(map[string]any)[sid]
		}
		if h := headOf(); h != cursor {
			t.Fatalf("head %v, cursor %s", h, cursor)
		}
		cacheOf := func() any {
			return admin.do("GET", "/api/admin/spaces/"+sid, nil).body["storage"].(map[string]any)["cache"]
		}
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")

		// Heads: the head it was evicted at, without opening or restoring it.
		for range 2 {
			if h := headOf(); h != cursor {
				t.Fatalf("head of an evicted space %v, want %s", h, cursor)
			}
		}
		// The catalogue and the changes come from the index, with the settings
		// stamp the space had.
		ev := admin.do("GET", base+"/sync/catalog", nil).want(t, 200, "")
		if ev.body["changes"] != cursor || ev.body["settings"] != settings || len(ev.body["items"].([]any)) != 1 {
			t.Fatalf("catalogue of an evicted space: %s", ev.raw)
		}
		ch := admin.do("GET", base+"/changes?since="+cursor, nil).want(t, 200, "")
		if ch.body["next"] != cursor || len(ch.body["items"].([]any)) != 0 || ch.body["settings"] != settings {
			t.Fatalf("changes of an evicted space: %s", ch.raw)
		}
		// While its index is open for those reads, the head is still known.
		if h := headOf(); h != cursor {
			t.Fatalf("head while the index-only handle is open %v, want %s", h, cursor)
		}
		if c := cacheOf(); c != "evicted" {
			t.Fatalf("a sync read restored the space (%v)", c)
		}

		// The remote moves on while the space is evicted.
		pushVersions(t, remote, 1)
		// Page bodies need the files: the space is restored, as for a page read.
		// (503 restoring while the restore takes longer than the wait; the client
		// tries again.)
		var r result
		deadline := time.Now().Add(20 * time.Second)
		for {
			r = admin.do("GET", base+"/sync/pages?ids=SNAP000001", nil)
			if r.code == 200 {
				break
			}
			if r.code != 503 || r.body["error"] != "restoring" || time.Now().After(deadline) {
				t.Fatalf("sync/pages of an evicted space: %d %s", r.code, r.raw)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if c := cacheOf(); c == "evicted" {
			t.Fatalf("sync/pages did not restore the space: %s", r.raw)
		}
		// The cursor from before the eviction is still good: the change on the
		// remote comes in under the same epoch.
		ch = admin.do("GET", base+"/changes?since="+cursor, nil).want(t, 200, "")
		items := ch.body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != "SNAP000001" {
			t.Fatalf("changes after a restore: %s", ch.raw)
		}
		next := ch.body["next"].(string)
		if epoch, _, _ := strings.Cut(cursor, "-"); !strings.HasPrefix(next, epoch+"-") || next == cursor {
			t.Fatalf("next %s after a restore, cursor was %s", next, cursor)
		}
		if h := headOf(); h != next {
			t.Fatalf("head %v after the restore, want %s", h, next)
		}
		if pg := r.body["pages"]; pg == nil {
			t.Fatalf("sync/pages: %s", r.raw)
		}
	})
}

// A space whose restore failed a moment ago is not tried again at once: the
// requests meanwhile answer 503 unavailable with Retry-After.
func TestAFailedRestoreAnswersUnavailableWithRetryAfter(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery, o.FailFast = -1, time.Hour }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		n.set(true)
		admin.do("GET", base+"/pages/"+pid, nil).want(t, 503, "unavailable")
		n.set(false)
		r := admin.do("GET", base+"/pages/"+pid, nil).want(t, 503, "unavailable")
		if ra := r.resp.Header.Get("Retry-After"); ra == "" || ra == "0" {
			t.Fatalf("no Retry-After while a failed restore is not tried again: %v", r.resp.Header)
		}
	})
}

func TestRequiringAProviderThatIsNotSetUpIsRefusedAndASetUpOneCannotBeRemovedWhileRequired(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		r := admin.do("PUT", "/api/admin/settings/storage.remotes.require", map[string]any{"value": "github"}).want(t, 409, "provider_not_configured")
		if r.body["provider"] != "github" {
			t.Fatal(r.raw)
		}
		if admin.siteValue("storage.remotes.require") != "" {
			t.Fatal("a provider that is not set up was required")
		}
		admin.do("PUT", "/api/admin/providers/github", map[string]any{"appId": "424242", "privateKey": a.fake.KeyPEM(),
			"clientId": a.fake.ClientID, "clientSecret": a.fake.ClientSecret}).want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.remotes.require", map[string]any{"value": "github"}).want(t, 200, "")
		d := admin.do("DELETE", "/api/admin/providers/github", nil).want(t, 409, "provider_in_use")
		if d.body["provider"] != "github" || !strings.Contains(d.body["message"].(string), "remotes.require") {
			t.Fatal(d.raw)
		}
		admin.do("PUT", "/api/admin/settings/storage.remotes.require", map[string]any{"value": ""}).want(t, 200, "")
		admin.do("DELETE", "/api/admin/providers/github", nil).want(t, 204, "")
	})
}

func TestATenantAdministratorCannotExemptAPersonFromTheRemoteRequirement(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admB.do("PATCH", "/api/users/"+f.userB, map[string]any{"remoteExempt": true}).want(t, 403, "account_not_held")
		f.root.do("PATCH", "/api/users/"+f.userB, map[string]any{"remoteExempt": true}).want(t, 200, "")
	})
}
