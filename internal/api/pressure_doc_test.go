package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
)

func TestStorageAdvancedIsOneDocumentMergedByEachWrite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		put := func(doc any) result {
			return root.do("PUT", "/api/admin/settings/storage.advanced", map[string]any{"value": doc})
		}
		stored := func() map[string]any {
			return root.siteValue("storage.advanced").(map[string]any)
		}
		put(map[string]any{"preset": "aggressive", "evictDays": 20, "bands": map[string]any{"elevated": 65}}).want(t, 200, "")
		put(map[string]any{"mode": "manual", "bands": map[string]any{"high": 82}}).want(t, 200, "")
		st := stored()
		bands := st["bands"].(map[string]any)
		if st["preset"] != "aggressive" || st["mode"] != "manual" || st["evictDays"] != float64(20) || bands["elevated"] != float64(65) || bands["high"] != float64(82) || len(st) != 4 {
			t.Fatalf("a write is merged, the fields left out keep their values: %v", st)
		}
		// null resets a field (to its preset's value) and removes it from the stored document.
		put(map[string]any{"evictDays": nil, "bands": map[string]any{"elevated": nil}}).want(t, 200, "")
		st = stored()
		if _, ok := st["evictDays"]; ok || st["bands"].(map[string]any)["high"] != float64(82) || st["bands"].(map[string]any)["elevated"] != nil {
			t.Fatalf("%v", st)
		}
		put(map[string]any{"bands": nil}).want(t, 200, "")
		if _, ok := stored()["bands"]; ok {
			t.Fatalf("%v", stored())
		}
		// Refusals leave the document as it was.
		for _, bad := range []any{map[string]any{"nope": 1}, map[string]any{"evictDays": 0}, map[string]any{"preset": "reckless"}, map[string]any{"bands": map[string]any{"high": 50}}, "text", map[string]any{"prefetch": map[string]any{"concurrency": 17}}} {
			put(bad).want(t, 400, "invalid")
		}
		if st = stored(); st["preset"] != "aggressive" || st["mode"] != "manual" || len(st) != 2 {
			t.Fatalf("%v", st)
		}
		// The effective values, preset and hand-set fields worked out, are in the pressure answer.
		r := root.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "")
		adv := r.body["advanced"].(map[string]any)
		if adv["preset"] != "aggressive" || adv["mode"] != "manual" || adv["evictDays"] != float64(14) || adv["evictDaysElevated"] != float64(7) || adv["protectHours"] != float64(24) ||
			adv["bands"].(map[string]any)["critical"] != float64(92) {
			t.Fatalf("%v", adv)
		}
		root.putSetting("storage.siteBudget", nil).want(t, 200, "")
		root.putSetting("storage.siteBudget", "much").want(t, 400, "invalid")
	})
}

func TestThePressureListsTheTopTenantsAndSpacesFromHigh(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		small := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Small"}).want(t, 201, "").body["id"].(string)
		big := f.root.do("POST", "/api/spaces", map[string]any{"name": "Big"}).want(t, 201, "").body["id"].(string)
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE spaces SET size_bytes = ? WHERE id = ?`, pressureGiB/10, small); err != nil {
			t.Fatal(err)
		}
		fill(t, a, big, pressureGiB*6/10)
		r := f.root.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "")
		top := r.body["top"].(map[string]any)
		if len(top["tenants"].([]any)) != 0 || len(top["spaces"].([]any)) != 0 {
			t.Fatalf("elevated lists the top: %s", r.raw)
		}
		fill(t, a, big, pressureGiB*8/10)
		r = f.root.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "")
		top = r.body["top"].(map[string]any)
		sp, tn := top["spaces"].([]any), top["tenants"].([]any)
		if r.body["band"] != "high" || len(sp) != 2 || sp[0].(map[string]any)["id"] != big || sp[0].(map[string]any)["name"] != "Big" || sp[0].(map[string]any)["bytes"] != float64(pressureGiB*8/10) ||
			sp[1].(map[string]any)["id"] != small || len(tn) != 2 || tn[0].(map[string]any)["bytes"].(float64) < tn[1].(map[string]any)["bytes"].(float64) {
			t.Fatalf("%s", r.raw)
		}
		found := false
		for _, x := range tn {
			if x.(map[string]any)["id"] == f.tenB && x.(map[string]any)["name"] == "Acme" {
				found = true
			}
		}
		if !found {
			t.Fatalf("the tenant of the small space is not listed: %s", r.raw)
		}
	})
}

func TestTheCriticalBandMailsTheSiteAdministratorsOnceADayAndNobodyElse(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "ops", Role: "admin", SiteAdmin: true, Password: pw, Email: "ops@example.test", EmailVerified: true}); err != nil {
			t.Fatal(err)
		}
		verifiedUser(t, a, "tenant-person", "person@example.test")
		f.root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		sid := f.root.do("POST", "/api/spaces", map[string]any{"name": "Big"}).want(t, 201, "").body["id"].(string)
		fill(t, a, sid, pressureGiB*97/100)
		m := lastTo(t, srv, "ops@example.test")
		if !strings.Contains(m.Subject, "nearly full") || !strings.Contains(m.Text, "97%") {
			t.Fatalf("%+v", m)
		}
		a.clock.Advance(time.Hour)
		fill(t, a, sid, pressureGiB*97/100) // inside the day: no second message
		a.clock.Advance(24 * time.Hour)
		fill(t, a, sid, pressureGiB*97/100)
		srv.Wait(2)
		n := 0
		for _, msg := range srv.Messages() {
			if msg.To == "ops@example.test" && strings.Contains(msg.Subject, "nearly full") {
				n++
			}
			if msg.To == "person@example.test" {
				t.Fatalf("a person who is not a site administrator was mailed: %+v", msg)
			}
		}
		if n != 2 {
			t.Fatalf("%d alerts, want 2 (one now, one after the day)", n)
		}
	})
}
