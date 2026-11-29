package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// realSpaceAtTarget makes a space of tenant B in a repository of acme-gh made
// through the organisation's installation, and marks it as made at the target.
func realSpaceAtTarget(t *testing.T, a *acc, f *tenFx, name, target string) string {
	t.Helper()
	id := f.memB.do("POST", "/api/spaces", map[string]any{"name": name, "storage": ghSync(map[string]any{"owner": "acme-gh", "name": "r-" + strings.ToLower(name[:2])})}).want(t, 201, "").body["id"].(string)
	if _, err := a.st.Q().Exec(t.Context(), `UPDATE remotes SET target_id = ? WHERE space_id = ? AND role = 'content'`, target, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func deliverAll(t *testing.T, a *acc) {
	t.Helper()
	for _, e := range a.fake.Events() {
		deliverGitHub(t, a, e).want(t, 204, "")
	}
}

func waitTarget(t *testing.T, c *client, tenant, state string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		g := targetOf(t, c.do("GET", tpath(tenant), nil).want(t, 200, ""))
		if g["state"] == state {
			return g
		}
		if time.Now().After(deadline) {
			t.Fatalf("the target stayed %v", g)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A suspension or a disconnect that lands between the check of a PUT and its
// write is not overwritten with "ok".
func TestAPutDoesNotOverwriteWhatLandedWhileItWasChecking(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		// GitHub suspends the installation just after the PUT's check.
		once := true
		a.ghsvc.SetVerifyHook(func() {
			if !once {
				return
			}
			once = false
			a.clock.Advance(time.Second)
			a.fake.Suspend(inst, "adm-b-gh")
			deliverAll(t, a)
		})
		g := targetOf(t, putTarget(f.admB, f.tenB, inst, "x").want(t, 200, ""))
		if g["state"] != "broken" || g["reason"] != "suspended" || g["prefix"] != "x" {
			t.Fatalf("%v", g)
		}
		a.ghsvc.SetVerifyHook(nil)
		a.fake.Unsuspend(inst, "adm-b-gh")
		deliverAll(t, a)
		waitTarget(t, f.admB, f.tenB, "ok")
		// The installation is disconnected just after the check of the first target of the tenant.
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 204, "")
		once = true
		a.ghsvc.SetVerifyHook(func() {
			if !once {
				return
			}
			once = false
			f.admB.do("DELETE", "/api/admin/github/installations/"+itoa(inst), nil).want(t, 200, "")
		})
		g = targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		if g["state"] != "broken" || g["reason"] != "not_installed" {
			t.Fatalf("%v", g)
		}
	})
}

// A refused re-check after an unsuspend, or after a reinstall, is tried again
// later and not dropped.
func TestAReCheckThatTheOutboundShareRefusedIsTriedAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		a.ghsvc.SetTargetRetry(20 * time.Millisecond)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/rate.outboundPerMinute", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "") // spends the minute's one request
		// Suspended and lifted within the minute: the re-check is refused, the target stays broken ...
		a.fake.Suspend(inst, "adm-b-gh")
		deliverAll(t, a)
		a.fake.Unsuspend(inst, "adm-b-gh")
		deliverAll(t, a)
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["state"] != "broken" {
			t.Fatalf("%v", g)
		}
		// ... until the share has a request again.
		a.clock.Advance(time.Minute + time.Second)
		waitTarget(t, f.admB, f.tenB, "ok")
		// Uninstalled and installed again within the minute: not left "checking" for good.
		a.fake.Uninstall(inst, "adm-b-gh")
		deliverAll(t, a)
		a.fake.Install("acme-gh", "all")
		installGitHub(t, a, f.admB, "/api/admin/github/install", map[string]any{"account": "acme-gh"}, "adm-b-gh", "acme-gh")
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["state"] == "ok" {
			t.Fatalf("%v", g)
		}
		a.clock.Advance(time.Minute + time.Second)
		g := waitTarget(t, f.admB, f.tenB, "ok")
		if g["installation"] != float64(a.fake.InstallationOn("acme-gh")) {
			t.Fatalf("%v", g)
		}
	})
}

// Disconnecting an installation audits only the targets it changed.
func TestDisconnectingAuditsOnlyTargetsThatChanged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		rows := func() int {
			a.auth.FlushAudit(t.Context())
			return rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'storage_target_changed' AND detail LIKE '%disconnect%'`)
		}
		// Already broken for the reason a disconnect gives: nothing changes, nothing is audited.
		if err := store.RecordStorageTargetCheck(t.Context(), a.st.Q(), tg["id"].(string), store.TargetBroken, store.TargetNotInstalled, "", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		f.admB.do("DELETE", "/api/admin/github/installations/"+itoa(inst), nil).want(t, 200, "")
		if n := rows(); n != 0 {
			t.Fatalf("%d rows for a target that did not change", n)
		}
		// A working target is audited once.
		inst = connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg = targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		f.admB.do("DELETE", "/api/admin/github/installations/"+itoa(inst), nil).want(t, 200, "")
		if n := rows(); n != 1 {
			t.Fatalf("%d rows", n)
		}
	})
}
