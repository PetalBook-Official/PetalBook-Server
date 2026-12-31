package api_test

import "testing"

// What the web app words a move by is told to who is signed in: how far a
// repository of one's own is asked for, and how long a moved space waits.
func TestSettingsSayTheRemoteScopeAndTheMoveCooldown(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		people := map[string]*client{"site": f.root, "A's member": f.memA, "B's administrator": f.admB, "B's member": f.memB}
		check := func(scope string, hours float64) {
			t.Helper()
			for who, c := range people {
				r := c.do("GET", "/api/settings", nil).want(t, 200, "")
				for key, want := range map[string]any{"storage.remotes.scope": scope, "storage.moveCooldownHours": hours} {
					// The value alone: no layer below the site's can change it.
					if s := settingOf(t, r, key); s["effective"] != want || len(s) != 2 {
						t.Errorf("%s: %s is %v, want %v", who, key, s, want)
					}
				}
				// The rest of the site's storage policy stays with its administrators.
				for _, it := range r.body["settings"].([]any) {
					switch key := it.(map[string]any)["key"]; key {
					case "storage.remotes.require", "storage.remotes.graceDays", "storage.hosts", "storage.localSpaces.maxBytes":
						t.Errorf("%s is told %v", who, key)
					}
				}
			}
		}
		check("new", 24)
		tag := f.memB.do("GET", "/api/settings", nil).want(t, 200, "").resp.Header.Get("ETag")
		f.root.putSetting("storage.remotes.scope", "all").want(t, 200, "")
		f.root.putSetting("storage.moveCooldownHours", 0).want(t, 200, "")
		// A client that kept the answer is given the new one.
		f.memB.do("GET", "/api/settings", nil, "If-None-Match", tag).want(t, 200, "")
		check("all", 0)
		a.newClient("").do("GET", "/api/settings", nil).want(t, 401, "unauthenticated")
	})
}
