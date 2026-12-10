package api_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The automatic cleanup's setting at the space layer, through the API (Core's
// docs/api.md, "Attachments no page refers to", "Automatic cleanup"): who reads and
// changes it, what a layer above locks or caps, and the audit row.
func TestTheAutomaticCleanupOfASpaceIsSetByThoseWhoManageItUnlessALayerAboveLocksIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		url := "/api/spaces/" + tm.sid + "/attachments/auto-cleanup"

		// Everyone who reads sees the default: off, 30 days, nothing locked.
		r := tm.viewer.do("GET", url, nil).want(t, 200, "")
		if r.body["enabled"] != nil || r.body["days"] != nil || r.body["effective"].(map[string]any)["enabled"] != false ||
			r.body["effective"].(map[string]any)["days"] != float64(30) || r.body["enabledLocked"] != false || r.body["daysMax"] != float64(365) ||
			r.body["enabledBy"] != "default" || r.body["daysBy"] != "default" {
			t.Fatal(r.raw)
		}
		tm.outsider.do("GET", url, nil).want(t, 404, "not_found")

		// Only those who manage change it; a token never.
		for _, c := range []*client{tm.editor, tm.viewer} {
			c.do("PUT", url, map[string]any{"enabled": true}).want(t, 403, "no_permission")
		}
		_, secret := mkToken(t, tm.owner, "write", nil, tm.sid)
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + secret
		tok.do("PUT", url, map[string]any{"enabled": true}).want(t, 403, "token_scope")
		for _, body := range []any{map[string]any{}, map[string]any{"other": 1}, map[string]any{"enabled": "yes"}, map[string]any{"days": 6}, map[string]any{"days": 366}} {
			tm.owner.do("PUT", url, body).want(t, 400, "invalid")
		}
		r = tm.owner.do("PUT", url, map[string]any{"enabled": true, "days": 14}).want(t, 200, "")
		if r.body["enabled"] != true || r.body["days"] != float64(14) || r.body["enabledBy"] != "space" {
			t.Fatal(r.raw)
		}
		// The viewer sees it; the row of the state database is the space's own.
		own, err := store.GetAutoClean(context.Background(), a.st.Q(), tm.sid)
		if err != nil || own.Enabled == nil || !*own.Enabled || own.Days == nil || *own.Days != 14 {
			t.Fatalf("%+v %v", own, err)
		}
		a.auth.FlushAudit(context.Background())
		if rows := auditOf(t, admin, "attachments_auto_cleanup_changed"); len(rows) != 1 {
			t.Fatalf("%d audit rows", len(rows))
		}

		// The site locks it on for everyone, with 45 days at most 60.
		ctx := context.Background()
		svc := settings.Of(a.st)
		if _, err := svc.SetSite(ctx, settings.AttachmentsAutoCleanup, settings.Change{HasValue: true, Value: true, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}); err != nil {
			t.Fatal(err)
		}
		max := int64(60)
		if _, err := svc.SetSite(ctx, settings.AttachmentsAutoCleanupDays, settings.Change{HasValue: true, Value: int64(45), HasLower: true, Lower: &settings.Lower{Mode: settings.Restrict, Max: &max}}); err != nil {
			t.Fatal(err)
		}
		r = tm.owner.do("GET", url, nil).want(t, 200, "")
		if r.body["enabledLocked"] != true || r.body["enabledBy"] != "site" || r.body["daysLocked"] != false || r.body["daysMax"] != float64(60) {
			t.Fatal(r.raw)
		}
		// The lock decides the switch; the space's own days count while they are within the maximum. Writing a locked value is refused, clearing is not.
		if eff := r.body["effective"].(map[string]any); eff["enabled"] != true || eff["days"] != float64(14) {
			t.Fatal(r.raw)
		}
		tm.owner.do("PUT", url, map[string]any{"enabled": false}).want(t, 409, "setting_locked")
		tm.owner.do("PUT", url, map[string]any{"days": 90}).want(t, 409, "setting_restricted")
		tm.owner.do("PUT", url, map[string]any{"days": 60}).want(t, 200, "")
		tm.owner.do("PUT", url, map[string]any{"enabled": nil}).want(t, 200, "")
	})
}
