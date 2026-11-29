package api_test

import (
	"testing"
	"time"
)

// The GitHub host must be one the server allows (storage.hosts): a set is refused
// with a reason, and a target whose host stops being allowed is broken by its next check.
func TestTheStorageTargetHonoursTheAllowedHosts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		f.root.do("PUT", "/api/admin/settings/storage.hosts", map[string]any{"value": []string{"gitlab.example.test"}}).want(t, 200, "")
		r := putTarget(f.admB, f.tenB, inst, "x").want(t, 400, "invalid")
		if r.body["reason"] != "host_not_allowed" {
			t.Fatalf("%s", r.raw)
		}
		c := targetOf(t, f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, ""))
		if c["state"] != "broken" || c["reason"] != "host_not_allowed" || c["prefix"] != "" {
			t.Fatalf("%v", c)
		}
		f.root.do("PUT", "/api/admin/settings/storage.hosts", map[string]any{"value": []string{"*"}}).want(t, 200, "")
		a.clock.Advance(time.Minute + time.Second)
		if c = targetOf(t, f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, "")); c["state"] != "ok" {
			t.Fatalf("%v", c)
		}
	})
}
