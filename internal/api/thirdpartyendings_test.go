package api_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// approved is an authorization a person approved whose code nothing has redeemed yet.
type approved struct {
	cid, code, verifier string
}

func approveOnly(t *testing.T, a *acc, c *client, access string, spaces ...string) approved {
	t.Helper()
	cid := registerClient(t, a, "Waiting helper")
	v, ch := pkcePair("w")
	return approved{cid, approve(t, c, params(cid, ch), access, spaces...), v}
}

func (p approved) redeem(t *testing.T, a *acc) result {
	t.Helper()
	return exchange(t, a, p.cid, p.code, p.verifier)
}

func TestAnApprovedCodeEndsWithTheRest(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		refused := func(p approved) {
			t.Helper()
			if r := p.redeem(t, a); r.code != 400 || r.body["error"] != "invalid_grant" {
				t.Fatalf("an ended approval was redeemed: %d %s", r.code, r.raw)
			}
		}
		listed := func() int {
			t.Helper()
			return len(objects(t, f.memA.do("GET", "/api/account/grants", nil).want(t, 200, "").body["grants"]))
		}

		p := approveOnly(t, a, f.memA, "write", f.spaceA)
		// Not a connection yet: in no list and no count.
		if listed() != 1 {
			t.Fatal("an approval that was not redeemed is listed")
		}
		if got := f.admA.do("GET", "/api/admin/third-party/apps", nil).want(t, 200, ""); fmt.Sprint(got.body["total"]) != "map[apps:1 grants:1 people:1]" {
			t.Fatal(got.raw)
		}
		if got := f.admA.do("GET", spacePath(f.spaceA)+"/third-party", nil).want(t, 200, ""); got.body["grants"] != float64(1) {
			t.Fatal(got.raw)
		}
		// The administrator's disconnect ends it, and counts only what was connected.
		if r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(1) {
			t.Fatal(r.raw)
		}
		refused(p)

		p = approveOnly(t, a, f.memA, "write", f.spaceA)
		if r := f.memA.do("DELETE", "/api/account/grants", nil).want(t, 200, ""); r.body["ended"] != float64(0) {
			t.Fatal(r.raw)
		}
		refused(p)

		p = approveOnly(t, a, f.memA, "write", f.spaceA)
		if r := f.admA.do("DELETE", spacePath(f.spaceA)+"/third-party/grants?all=true", nil).want(t, 200, ""); r.body["removed"] != float64(0) {
			t.Fatal(r.raw)
		}
		refused(p)

		// One with another space is redeemed for what it holds then.
		p = approveOnly(t, a, f.memA, "write", f.spaceA, f.own)
		f.admA.do("DELETE", spacePath(f.spaceA)+"/third-party/grants?all=true", nil).want(t, 200, "")
		r := p.redeem(t, a).want(t, 200, "")
		use := a.bearer(r.body["access_token"].(string), "")
		f.write(use, f.own).ok(t)
		f.write(use, f.spaceA).refused(t, "token_scope")
		if listed() != 1 {
			t.Fatal("the redeemed grant is not listed")
		}
	})
}

func TestIdleConnectionsAreNotCountedAsEnded(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		old := a.clock.Now().Add(-200 * 24 * time.Hour)
		if err := store.InsertOAuthGrant(context.Background(), a.st.Q(), store.OAuthGrant{ID: "IDLE000001", UserID: f.userA, TenantID: f.tenA, ClientID: "c", ClientName: "Old",
			Access: "read", Resource: mcpRes, Created: old, LastUsed: old, RefreshHash: "x", Spaces: []store.TokenSpace{{ID: f.spaceA}}}); err != nil {
			t.Fatal(err)
		}
		if r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(1) {
			t.Fatal(r.raw)
		}
		f.admA.do("POST", "/api/admin/third-party/disconnect?tenant="+f.tenB, map[string]any{"all": true}).want(t, 404, "not_found")
		if r := f.admA.do("GET", "/api/admin/grants?tenant="+f.tenB, nil); r.body["message"] != "That organization was not found." {
			t.Fatal(r.raw)
		}
	})
}

func TestAnAppThatIsOnlyNotListedIsBlockedByNobody(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		f.org(t, "thirdParty.apps", map[string]any{"mode": "listed", "allow": []any{"other.example"}})
		m := appsOf(t, f.admA.do("GET", "/api/admin/third-party/apps", nil).want(t, 200, ""))["@local"]
		if m["allowed"] != false || m["blockedBy"] != nil {
			t.Fatal(m)
		}
	})
}

func TestASpacesLevelGoesWithTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		f.space(t, f.spaceA, "off")
		reader := f.admA
		level := func() {
			t.Helper()
			got := reader.do("GET", spacePath(f.spaceA)+"/third-party", nil).want(t, 200, "").body["access"].(map[string]any)
			if got["value"] != "off" || got["effective"] != "off" {
				t.Fatal(got)
			}
			f.write(f.oauth(), f.spaceA).refused(t, "token_scope")
		}
		level()
		rev := func() int64 {
			t.Helper()
			n, err := store.SettingsRev(context.Background(), a.st.Q())
			if err != nil {
				t.Fatal(err)
			}
			return n
		}

		t.Run("recycle bin", func(t *testing.T) {
			before := rev()
			item := f.admA.do("DELETE", "/api/admin/spaces/"+f.spaceA, nil).want(t, 200, "").body["id"].(string)
			recycled := rev()
			if recycled <= before {
				t.Fatal("the settings revision did not move when the space went")
			}
			// Whatever reads the spaces' values meanwhile finds none of it.
			f.memA.do("GET", spacePath(f.own)+"/third-party", nil).want(t, 200, "")
			f.admA.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
			if rev() <= recycled {
				t.Fatal("the settings revision did not move when the space came back")
			}
			level()
		})
		t.Run("takeover", func(t *testing.T) {
			f.root.do("POST", "/api/admin/spaces/"+f.spaceA+"/takeover", map[string]any{"reason": "a test"}).want(t, 204, "")
			reader = f.root
			level()
		})
		t.Run("another organization", func(t *testing.T) {
			r := f.root.do("POST", "/api/admin/spaces/"+f.spaceA+"/move-tenant", map[string]any{"tenant": f.tenB, "owner": f.userB}).want(t, 202, "")
			if j := waitJob(t, f.root, r.body["job"].(map[string]any)["id"].(string)); j["state"] != "done" {
				t.Fatal(j)
			}
			got := f.memB.do("GET", spacePath(f.spaceA)+"/third-party", nil).want(t, 200, "")
			if got.body["access"].(map[string]any)["value"] != "off" {
				t.Fatal(got.raw)
			}
		})
	})
}

func TestASpaceTakenOutReachesThoseWithoutAccessUnsaid(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newSpaceThirdPartyFx(t, a)
		f.admA.do("DELETE", spacePath(f.spaceA)+"/members/"+f.userA, nil).want(t, 204, "")
		f.admA.do("DELETE", "/api/admin/groups/"+f.groupA+"/members/"+f.userA, nil).want(t, 204, "")
		for _, q := range []string{"?app=one.example", "?all=true"} {
			if r := f.admA.do("DELETE", f.path+"/grants"+q, nil).want(t, 200, ""); r.body["removed"] != float64(0) {
				t.Fatal(q, r.raw)
			}
		}
		if n := toldOf(t, f.memA); len(n) != 0 {
			t.Fatal(n)
		}
		// None of it comes back with them.
		f.admA.adds(t, f.spaceA, "mem-a", "editor")
		if r, rows := f.spaceGrants(t, ""); len(rows) != 0 {
			t.Fatal(r.raw)
		}
		f.memA.reverify(t)
		if got := grantOf(t, f.memA, "one.example")["spaces"]; strings.Contains(fmt.Sprint(got), f.spaceA) {
			t.Fatal(got)
		}
	})
}

func TestATokenIsCountedAsEndedOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		ctx := context.Background()
		now := a.clock.Now()
		insert := func(id string, expires time.Time) {
			t.Helper()
			if err := store.InsertAPIToken(ctx, a.st.Q(), store.APIToken{ID: id, UserID: f.userA, TenantID: f.tenA, Name: id, Prefix: id, Hash: id, Access: "read",
				Created: now.Add(-48 * time.Hour), Expires: expires, Spaces: []store.TokenSpace{{ID: f.spaceA}}}); err != nil {
				t.Fatal(err)
			}
		}
		said := func() int {
			t.Helper()
			return strings.Count(f.root.do("GET", "/api/admin/audit?kind=token_revoked&limit=200", nil).want(t, 200, "").raw, `"token":`)
		}
		insert("GONE000001", now.Add(-time.Hour))
		f.admA.do("DELETE", "/api/admin/tokens/GONE000001", nil).want(t, 204, "")
		if said() != 0 || len(toldOf(t, f.memA)) != 0 {
			t.Fatal("an expired token was written down as revoked")
		}
		for i := range 40 {
			insert(fmt.Sprintf("LIVE%06d", i), time.Time{})
		}
		// The fixture's own are live too.
		live := len(objects(t, f.admA.do("GET", "/api/admin/tokens?limit=200", nil).want(t, 200, "").body["items"])) - 1
		var wg sync.WaitGroup
		ended := make([]float64, 6)
		for i := range ended {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := f.admA.do("POST", "/api/admin/tokens/revoke", map[string]any{"all": true})
				ended[i], _ = r.body["ended"].(float64)
			}()
		}
		wg.Wait()
		total := 0.0
		for _, n := range ended {
			total += n
		}
		if int(total) != live || said() != live {
			t.Fatalf("ended %v, %d written down", ended, said())
		}
	})
}

func TestALockShutsNothingTheSiteBlocks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		site := map[string]any{"mode": "any", "allow": []any{}, "block": []any{"bad.example"}}
		f.root.do("PUT", "/api/admin/settings/thirdParty.apps", map[string]any{"value": site, "base": map[string]any{"mode": "any", "allow": []any{}, "block": []any{}}}).want(t, 200, "")
		f.org(t, "thirdParty.apps", map[string]any{"mode": "any", "block": []any{"x.example"}})
		effective := func() {
			t.Helper()
			r := f.admA.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, "")
			for _, m := range objects(t, r.body["settings"]) {
				if m["key"] == "thirdParty.apps" {
					got := fmt.Sprint(m["effective"])
					if !strings.Contains(got, "bad.example") || !strings.Contains(got, "x.example") {
						t.Fatal(got)
					}
				}
			}
		}
		effective()
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/thirdParty.apps", map[string]any{"siteLock": true}).want(t, 200, "")
		effective()
		apps, err := f.s.Apps(context.Background(), f.tenA)
		if err != nil {
			t.Fatal(err)
		}
		for _, app := range []string{"bad.example", "x.example"} {
			if ok, _ := apps.Allows(app); ok {
				t.Fatal("a lock opened", app)
			}
		}
	})
}

func TestABlockIsJudgedByWhatIsInEffect(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newAdminThirdPartyFx(t, a)
		none := map[string]any{"mode": "any", "allow": []any{}, "block": []any{}}
		block := map[string]any{"app": "one.example", "block": true}
		f.org(t, "thirdParty.apps", map[string]any{"mode": "any", "block": []any{"one.example"}})
		if _, err := f.s.Apps(context.Background(), f.tenA); err != nil {
			t.Fatal(err)
		}
		// Another server took the entry out: this one's memory still has it.
		if err := store.PutLayeredFields(context.Background(), a.st.Q(), store.LayeredRow{Layer: "tenant", LayerID: f.tenA, Key: "thirdParty.apps",
			Value: `{"mode":"any","allow":[],"block":[]}`, Updated: a.clock.Now()}, true, false); err != nil {
			t.Fatal(err)
		}
		f.admA.do("POST", "/api/admin/third-party/disconnect", block).want(t, 200, "")
		row, err := store.GetLayered(context.Background(), a.st.Q(), "tenant", f.tenA, "thirdParty.apps", store.SourceManual)
		if err != nil || !strings.Contains(row.Value, "one.example") {
			t.Fatal(row, err)
		}

		// The organization's list is out of effect under the site's lock: nothing is ended.
		grantAt(t, a, f.memA, "two.example", "read", f.spaceA)
		f.org(t, "thirdParty.apps", map[string]any{"mode": "any", "block": []any{}})
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/thirdParty.apps", map[string]any{"siteRule": map[string]any{"value": none, "lower": map[string]any{"mode": "lock"}}}).want(t, 200, "")
		for _, app := range []string{"two.example", "three.example"} {
			if app == "three.example" {
				// An entry that is stored but not in effect is no block either.
				if err := store.PutLayeredFields(context.Background(), a.st.Q(), store.LayeredRow{Layer: "tenant", LayerID: f.tenA, Key: "thirdParty.apps",
					Value: `{"mode":"any","allow":[],"block":["three.example"]}`, Updated: a.clock.Now()}, true, false); err != nil {
					t.Fatal(err)
				}
			}
			f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"app": app, "block": true}).want(t, 409, "setting_locked")
		}
		if got := appsOf(t, f.admA.do("GET", "/api/admin/third-party/apps", nil).want(t, 200, ""))["two.example"]; got == nil {
			t.Fatal("a grant was ended though nothing was blocked")
		}
	})
}
