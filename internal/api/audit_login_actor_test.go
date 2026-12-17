package api_test

import (
	"encoding/csv"
	"strings"
	"testing"
)

// A successful sign-in names the person who signed in as the actor, so the audit's actor filter, its CSV and
// the person's own rows find it; a refused one names nobody (the typed name is in username).
func TestSignInRowsNameTheirActor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		a.addUser("tang", pw, "member")
		tang := mustUserID(t, a, "tang")
		c := a.newClient("203.0.113.91")
		c.do("POST", "/api/login", bad("tang")).want(t, 401, "")
		c.do("POST", "/api/login", good("tang")).want(t, 200, "")

		rows := admin.audit(t, "login")
		var mine []map[string]any
		for _, r := range rows {
			if r["user"] == tang {
				mine = append(mine, r)
			}
		}
		if len(mine) == 0 {
			t.Fatal("no sign-in row")
		}
		for _, r := range mine {
			if r["actor"] != tang {
				t.Fatalf("the sign-in's actor: %v", r)
			}
		}
		// The filters find the person's sign-ins by actor and by user alike.
		for _, q := range []string{"actor=", "user="} {
			items := admin.do("GET", "/api/admin/audit?limit=200&kind=login&"+q+tang, nil).want(t, 200, "").body["items"].([]any)
			if len(items) != len(mine) || items[0].(map[string]any)["actor"] != tang {
				t.Fatalf("%s: %v", q, items)
			}
		}
		// The CSV carries it.
		raw := admin.do("GET", "/api/admin/audit/download?kind=login&actor="+tang, nil).want(t, 200, "").raw
		cells, err := csv.NewReader(strings.NewReader(raw)).ReadAll()
		if err != nil || len(cells) != len(mine)+1 || cells[1][6] != tang || cells[1][7] != tang {
			t.Fatalf("%v: %v\n%s", err, cells, raw)
		}
		// A refused sign-in has no actor; its typed name stays in username.
		failed := admin.audit(t, "login_failed")
		if len(failed) == 0 {
			t.Fatal("no login_failed row")
		}
		for _, r := range failed {
			if r["actor"] != nil || r["username"] != "tang" {
				t.Fatalf("login_failed: %v", r)
			}
		}
	})
}
