package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/spaces"
)

// Milestone 3.5, the storage pressure controller through the API (docs/api.md,
// "Storage pressure"): the site administrators' endpoint, and what everyone
// else is told in the critical band, which is nothing about storage.

const pressureGiB = int64(1 << 30)

// pressureOpts gives the manager a disk of 100 GiB, all of it free, and no
// controller loop of its own: a test runs the rounds.
func pressureOpts() accOpts {
	return accOpts{spaces: func(o *spaces.Options) {
		o.EvictEvery = -1
		o.DiskUsage = func(string) (uint64, uint64, bool) { return uint64(100 * pressureGiB), uint64(100 * pressureGiB), true }
	}}
}

// fill makes the server's clones weigh n bytes by the stored size of one space,
// and runs a round of the controller on it.
func fill(t *testing.T, a *acc, space string, n int64) {
	t.Helper()
	if _, err := a.st.Q().Exec(context.Background(), `UPDATE spaces SET size_bytes = ?, index_bytes = 0 WHERE id = ?`, n, space); err != nil {
		t.Fatal(err)
	}
	if err := a.mgr.PressureRound(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestThePressureEndpointIsForSiteAdministratorsAndHasTheContractsShape(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		sid := f.root.do("POST", "/api/spaces", map[string]any{"name": "Big"}).want(t, 201, "").body["id"].(string)
		fill(t, a, sid, pressureGiB*3/4) // 75%: elevated

		// Only the server's administrators; nobody else, and nobody not signed in.
		f.memB.do("GET", "/api/admin/storage/pressure", nil).want(t, 403, "forbidden")
		f.admB.do("GET", "/api/admin/storage/pressure", nil).want(t, 403, "forbidden")
		a.newClient("").do("GET", "/api/admin/storage/pressure", nil).want(t, 401, "")

		r := f.root.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "")
		keys := func(m map[string]any) string {
			var ks []string
			for k := range m {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			return strings.Join(ks, ",")
		}
		if got, want := keys(r.body), "advanced,allocatedBytes,attachmentCacheCapBytes,band,budget,diskFreeBytes,mode,next,overcommitted,partialSync,pressure,recent,reserveBytes,since,slowed,top,used,usedBytes,waits"; got != want {
			t.Fatalf("keys %s\nwant %s\n%s", got, want, r.raw)
		}
		if got := keys(r.body["used"].(map[string]any)); got != "attachmentCache,attachments,clones,exports,indexes,recycle,temp" {
			t.Fatalf("used: %s", got)
		}
		if got := keys(r.body["budget"].(map[string]any)); got != "bytes,fromDisk" {
			t.Fatalf("budget: %s", got)
		}
		if got := keys(r.body["waits"].(map[string]any)); got != "opens,restoreP95Seconds,restoreShare" {
			t.Fatalf("waits: %s", got)
		}
		used := r.body["used"].(map[string]any)
		if r.body["band"] != "elevated" || r.body["mode"] != "auto" || r.body["slowed"] != false || r.body["overcommitted"] != false || r.body["partialSync"] == nil ||
			r.body["budget"].(map[string]any)["bytes"] != float64(pressureGiB) || r.body["budget"].(map[string]any)["fromDisk"] != false ||
			used["clones"] != float64(pressureGiB*3/4) || r.body["usedBytes"].(float64) < float64(pressureGiB*3/4) ||
			r.body["diskFreeBytes"] != float64(100*pressureGiB) || r.body["reserveBytes"] != float64(2*pressureGiB) ||
			r.body["attachmentCacheCapBytes"] != float64(pressureGiB/10/2) /* 10% of the budget, halved from elevated */ {
			t.Fatal(r.raw)
		}
		if p := r.body["pressure"].(float64); p < 0.75 || p > 0.76 {
			t.Fatalf("pressure %v", p)
		}
		if _, ok := r.body["since"].(string); !ok || len(r.body["recent"].([]any)) != 0 || len(r.body["next"].([]any)) != 0 || len(r.body["partialSync"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
		// Overcommitted: the tenants' totals together are over the budget.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteLock": true, "value": 2 * pressureGiB}).want(t, 200, "")
		a.clock.Advance(2 * time.Minute) // the sum is a minute old at most
		r = f.root.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "")
		if r.body["allocatedBytes"] != float64(2*pressureGiB) || r.body["overcommitted"] != true {
			t.Fatal(r.raw)
		}
		// The band is the one thing the settings page of a tenant never carries, nor does its storage.
		for _, c := range []*client{f.admB, f.memB} {
			for _, p := range []string{"/api/admin/storage", "/api/admin/usage", "/api/admin/dashboard"} {
				if res := c.do("GET", p, nil); res.code == 200 {
					for _, w := range []string{`"band"`, `"pressure"`, `"siteBudget"`, `"reserveBytes"`, `"diskFreeBytes"`, `"attachmentCacheCapBytes"`} {
						if strings.Contains(res.raw, w) {
							t.Errorf("%s shows %s to a tenant's person: %s", p, w, res.raw)
						}
					}
				}
			}
		}
	})
}

func TestTheStorageSettingsAreAuditedAndTheOldOnesAreRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		root := f.root
		root.putSetting("storage.siteBudget", 5*pressureGiB).want(t, 200, "")
		root.putSetting("storage.advanced.preset", "aggressive").want(t, 200, "")
		root.putSetting("storage.advanced.preset", nil).want(t, 200, "")
		root.putSetting("storage.advanced.bands.high", 60).want(t, 400, "invalid") // under elevated (70)
		root.putSetting("cache.assetsBytes", 1<<30).want(t, 400, "invalid")
		root.putSetting("signin.perMinute", 11).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		rows, err := a.st.Q().Query(context.Background(), `SELECT kind, detail FROM audit_log WHERE kind IN ('storage_settings_changed', 'setting_changed') ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var kind, detail string
			if err := rows.Scan(&kind, &detail); err != nil {
				t.Fatal(err)
			}
			got = append(got, kind+" "+detail)
		}
		joined := strings.Join(got, "\n")
		for _, want := range []string{`storage_settings_changed {"from"`, `"key":"storage.siteBudget"`, `"to":{"value":5368709120`, `"key":"storage.advanced"`, `"preset":"aggressive"`} {
			if !strings.Contains(joined, want) {
				t.Errorf("no %s in\n%s", want, joined)
			}
		}
		if n := strings.Count(joined, "storage_settings_changed"); n != 3 {
			t.Errorf("%d storage_settings_changed rows, want 3 (budget, preset, preset reset)\n%s", n, joined)
		}
		for _, line := range got {
			if strings.HasPrefix(line, "setting_changed ") && strings.Contains(line, `"key":"storage.`) {
				t.Errorf("a storage setting is audited as an ordinary one: %s", line)
			}
		}
		// Tenant admins cannot touch them (the site's keys have no tenant layer).
		f.admB.do("PUT", "/api/admin/settings/storage.siteBudget", map[string]any{"value": 2 * pressureGiB}).want(t, 403, "forbidden")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/cache.assetsBytes", map[string]any{"value": 1}).want(t, 400, "invalid")
	})
}

func pressureZip(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, c := range files {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(c))
	}
	zw.Close()
	return buf.String()
}

func TestInTheCriticalBandUploadsAndNewSpacesAreRefusedAndTextIsNever(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		type who struct {
			name string
			c    *client
			// extra is what the answer holds besides error and action.
			extra map[string]any
		}
		callers := []who{
			{"a person", f.memB, nil},
			{"an organisation's administrator", f.admB, map[string]any{"notified": true}},
			{"a site administrator", f.root, map[string]any{"cause": "storage"}},
		}
		spaceOf, pageOf := map[string]string{}, map[string]string{}
		for _, w := range callers {
			sid := w.c.do("POST", "/api/spaces", map[string]any{"name": "Mine " + w.name}).want(t, 201, "").body["id"].(string)
			spaceOf[w.name] = sid
			pageOf[w.name] = w.c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "first"}}).want(t, 201, "").body["id"].(string)
		}
		// Normal: an upload and a new space work.
		oct := []string{"Content-Type", "application/octet-stream"}
		f.memB.do("POST", "/api/spaces/"+spaceOf["a person"]+"/pages/"+pageOf["a person"]+"/assets?name=a.png", "png-bytes", oct...).want(t, 201, "")

		fill(t, a, spaceOf["a person"], pressureGiB*97/100)
		if !a.mgr.Critical() {
			t.Fatal("the server is not in the critical band")
		}
		for _, w := range callers {
			refused := func(r result, action string) {
				t.Helper()
				if r.code != 503 || r.body["error"] != "temporarily_unavailable" || r.body["action"] != action {
					t.Fatalf("%s, %s: %d %s", w.name, action, r.code, r.raw)
				}
				if got := r.resp.Header.Get("Retry-After"); got != "300" {
					t.Fatalf("%s: Retry-After %q", w.name, got)
				}
				want := 2 + len(w.extra)
				if len(r.body) != want {
					t.Fatalf("%s: the body is %s", w.name, r.raw)
				}
				for k, v := range w.extra {
					if r.body[k] != v {
						t.Fatalf("%s: %s is %v in %s", w.name, k, r.body[k], r.raw)
					}
				}
				// Nothing in the answer names storage, a budget or capacity, but for the site's own.
				if w.extra["cause"] == nil {
					for _, word := range []string{"storage", "budget", "capacity", "disk", "full", "pressure", "band"} {
						if strings.Contains(strings.ToLower(r.raw), word) {
							t.Fatalf("%s: the answer says %q: %s", w.name, word, r.raw)
						}
					}
				}
			}
			sid, pid := spaceOf[w.name], pageOf[w.name]
			refused(w.c.do("POST", "/api/spaces/"+sid+"/pages/"+pid+"/assets?name=b.png", "png-bytes", oct...), "upload_attachment")
			refused(w.c.do("POST", "/api/spaces", map[string]any{"name": "Another"}), "create_space")
			// An import that carries attachments (a zip) is refused; Markdown alone is not.
			refused(w.c.do("POST", "/api/spaces/"+sid+"/import?name=x.zip", pressureZip(t, map[string]string{"a.md": "# A\n\ntext\n", "img.png": "bytes"}), oct...), "upload_attachment")
			w.c.do("POST", "/api/spaces/"+sid+"/import?name=note.md", "# A note\n\ntext\n", oct...).want(t, 200, "")
			// Text saves are never refused: a page is made, changed and its body replaced.
			r := w.c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "while critical"}, "body": "words\n"}).want(t, 201, "")
			id := r.body["id"].(string)
			w.c.do("GET", "/api/spaces/"+sid+"/pages/"+id, nil).want(t, 200, "")
		}
		// It lifts with the pressure, with the hysteresis: 0.90 stays, 0.84 ends.
		fill(t, a, spaceOf["a person"], pressureGiB*90/100)
		if !a.mgr.Critical() {
			t.Fatal("critical ended at 90%, above the 85% it ends at")
		}
		fill(t, a, spaceOf["a person"], pressureGiB*84/100)
		if a.mgr.Critical() {
			t.Fatal("critical did not end at 84%")
		}
		f.memB.do("POST", "/api/spaces", map[string]any{"name": "Another"}).want(t, 201, "")
		f.memB.do("POST", "/api/spaces/"+spaceOf["a person"]+"/pages/"+pageOf["a person"]+"/assets?name=c.png", "png-bytes", oct...).want(t, 201, "")
	})
}

func TestTheCriticalBandHoldsAtItsStartAfterARestartOfTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "A"}).want(t, 201, "").body["id"].(string)
		fill(t, a, sid, pressureGiB*98/100)
		// A new manager over the same database reads the band it was in.
		m2, err := spaces.NewAccounts(spaces.Options{Store: a.st, DataDir: a.dir + "/data2", Serve: true, Committer: "Svc <svc@example.test>"})
		if err != nil {
			t.Fatal(err)
		}
		defer m2.Close()
		if !m2.Critical() {
			t.Fatal("a server that stopped in the critical band starts without refusing")
		}
	})
}

func TestThePressureEndpointListsTheRemoteHostsAndWhatTheyCanDo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		get := func() []any {
			return f.root.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "").body["partialSync"].([]any)
		}
		if got := get(); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		book := remotehosts.Of(a.st)
		at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
		for _, h := range []struct{ host, partial string }{{"github.com", "yes"}, {"git.example.org:8443", "no"}, {"a.example.net", "unknown"}} {
			if err := book.Put(context.Background(), h.host, h.partial, at); err != nil {
				t.Fatal(err)
			}
		}
		got := get()
		want := []string{"a.example.net unknown", "git.example.org:8443 no", "github.com yes"}
		if len(got) != len(want) {
			t.Fatalf("%v", got)
		}
		for i, g := range got {
			row := g.(map[string]any)
			if len(row) != 3 || row["host"].(string)+" "+row["partial"].(string) != want[i] || row["checked"] != "2026-11-20T10:00:00Z" {
				t.Fatalf("%v", got)
			}
		}
		// Site administrators only, as the rest of the page.
		f.admB.do("GET", "/api/admin/storage/pressure", nil).want(t, 403, "forbidden")
	})
}
