package api_test

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The safeguards of administrators' views of people and of exports (5.14, part
// 4, Core's docs/api.md "Administrators' views of people"): telling the person
// (admin.viewAs.notify), a second administrator's approval
// (admin.viewAs.approval) and a longer retention of the rows (audit.retentionDays).

type safeFx struct {
	*viewAsFx
	root2 *client // a second site administrator
	admA2 *client // a second administrator of A
	notes func(t *testing.T, c *client) string
}

func newSafeFx(t *testing.T, a *acc) *safeFx {
	t.Helper()
	f := &safeFx{viewAsFx: newViewAsFx(t, a)}
	f.root2 = a.addUser("root2", pw, "admin")
	inv := f.admA.do("POST", "/api/invites", map[string]any{"role": "admin"}).want(t, 201, "")
	f.admA2 = a.newClient("")
	f.admA2.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "adm-a2", "name": "Admin A2", "password": pw}).want(t, 201, "")
	f.notes = func(t *testing.T, c *client) string {
		return c.do("GET", "/api/notifications", nil).want(t, 200, "").raw
	}
	return f
}

func (f *safeFx) tenantSetting(t *testing.T, key string, value any) {
	t.Helper()
	f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/"+key, map[string]any{"value": value}).want(t, 200, "")
}

func (f *safeFx) viewPath() string { return "/api/admin/users/" + f.userA + "/view-as" }

func (f *safeFx) ask(c *client) result {
	return c.do("POST", f.viewPath(), map[string]any{"reason": "Support ticket 12"})
}

func TestNotifyAfterTellsThePersonWhenTheViewStarts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.notify", "after")
		r := f.ask(f.root).want(t, 200, "")
		n := f.notes(t, f.memA)
		if !strings.Contains(n, "viewed_as") || !strings.Contains(n, "Support ticket 12") || strings.Contains(n, "pending") {
			t.Fatalf("the person is not told once: %s", n)
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, r.body["id"].(string)).want(t, 200, "")
		// Nobody else is told, and a person of B (notice off) is not.
		if strings.Contains(f.notes(t, f.memB), "viewed_as") {
			t.Fatal("B's person was told")
		}
		f.start(t, f.root, f.userB)
		if strings.Contains(f.notes(t, f.memB), "viewed_as") {
			t.Fatal("B's person was told with the notice off")
		}
	})
}

func TestATenantMayOnlyTightenTheNotice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.root.putSetting("admin.viewAs.notify", "after").want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/admin.viewAs.notify", map[string]any{"value": "none"}).want(t, 409, "setting_restricted")
		f.tenantSetting(t, "admin.viewAs.notify", "before")
		// The site's value applies to B.
		f.ask(f.root).want(t, 202, "")
		f.root.do("POST", "/api/admin/users/"+f.userB+"/view-as", map[string]any{"reason": "x"}).want(t, 200, "")
		if !strings.Contains(f.notes(t, f.memB), "viewed_as") {
			t.Fatal("the site's notice does not reach B's people")
		}
	})
}

func TestNotifyBeforeWaitsForThePerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.notify", "before")
		r := f.ask(f.root).want(t, 202, "")
		id := r.body["id"].(string)
		if r.body["state"] != "waiting" || r.body["startsAt"] == nil {
			t.Fatalf("%s", r.raw)
		}
		// A waiting view grants nothing.
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 403, "view_as_ended")
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "waiting" || st.body["id"] != nil && st.body["until"] != nil {
			t.Fatalf("%s", st.raw)
		}
		// Asking again is the same request.
		if again := f.ask(f.root).want(t, 202, ""); again.body["id"] != id {
			t.Fatalf("a second request for the same person: %s", again.raw)
		}
		// The person sees the notice and the request, and nobody else does.
		n := f.notes(t, f.memA)
		if !strings.Contains(n, "viewed_as") || !strings.Contains(n, `"pending":true`) || !strings.Contains(n, id) {
			t.Fatalf("%s", n)
		}
		reqs := f.memA.do("GET", "/api/me/view-requests", nil).want(t, 200, "").body["requests"].([]any)
		if len(reqs) != 1 || reqs[0].(map[string]any)["id"] != id || reqs[0].(map[string]any)["by"].(map[string]any)["name"] == "" {
			t.Fatalf("%v", reqs)
		}
		if got := f.memB.do("GET", "/api/me/view-requests", nil).want(t, 200, "").body["requests"].([]any); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		// Only their own request can be answered.
		f.memB.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}).want(t, 404, "not_found")
		f.admA.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}).want(t, 404, "not_found")
		f.root.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}).want(t, 404, "not_found")
		f.memA.do("POST", "/api/me/view-requests/"+id, map[string]any{}).want(t, 400, "invalid")
		f.memA.do("POST", "/api/me/view-requests/"+fakeID, map[string]any{"agree": true}).want(t, 404, "not_found")

		f.memA.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}).want(t, 200, "")
		f.memA.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": false}).want(t, 409, "conflict")
		st := f.root.do("GET", f.viewPath(), nil).want(t, 200, "")
		if st.body["state"] != "started" || st.body["id"] != id || st.body["until"] == nil {
			t.Fatalf("%s", st.raw)
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		started := f.root.audit(t, "view_as_started")
		if len(started) != 1 || started[0]["detail"].(map[string]any)["consent"] != "agreed" || started[0]["user"] != f.userA {
			t.Fatalf("%v", started)
		}
		if len(f.memA.do("GET", "/api/me/view-requests", nil).want(t, 200, "").body["requests"].([]any)) != 0 {
			t.Fatal("an answered request is listed")
		}
		// The view ends like any other.
		f.root.do("DELETE", f.viewPath(), nil).want(t, 204, "")
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 403, "view_as_ended")
	})
}

func TestADeclinedViewNeverStarts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.notify", "before")
		id := f.ask(f.root).want(t, 202, "").body["id"].(string)
		f.memA.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": false}).want(t, 200, "")
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "declined" {
			t.Fatalf("%s", st.raw)
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 403, "view_as_ended")
		a.clock.Advance(25 * time.Hour)
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 403, "view_as_ended")
		a.auth.FlushAudit(context.Background())
		if len(f.root.audit(t, "view_as_started")) != 0 || len(f.root.audit(t, "view_as_declined")) != 1 {
			t.Fatal("a declined view is audited as declined and never as started")
		}
		// Asking again asks anew.
		if r := f.ask(f.root).want(t, 202, ""); r.body["id"] == id {
			t.Fatal("a declined request came back")
		}
	})
}

func TestAnUnansweredViewStartsAfterADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.notify", "before")
		id := f.ask(f.root).want(t, 202, "").body["id"].(string)
		a.clock.Advance(23 * time.Hour)
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "waiting" {
			t.Fatalf("%s", st.raw)
		}
		a.clock.Advance(90 * time.Minute)
		// The person's answer comes too late.
		f.memA.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": false}).want(t, 409, "conflict")
		st := f.root.do("GET", f.viewPath(), nil).want(t, 200, "")
		if st.body["state"] != "started" || st.body["id"] != id {
			t.Fatalf("%s", st.raw)
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		if s := f.root.audit(t, "view_as_started"); len(s) != 1 || s[0]["detail"].(map[string]any)["consent"] != "timeout" {
			t.Fatalf("%v", s)
		}
	})
}

func TestApprovalHoldsAViewUntilASecondAdministratorApproves(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.approval", true)
		r := f.ask(f.root).want(t, 409, "approval_pending")
		ap := r.body["approval"].(string)
		// Asking again is the same request; the view grants nothing.
		if f.ask(f.root).want(t, 409, "approval_pending").body["approval"] != ap {
			t.Fatal("a second approval for the same request")
		}
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "approval" || st.body["approval"] != ap {
			t.Fatalf("%s", st.raw)
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, ap).want(t, 403, "view_as_ended")

		// The requester can never approve their own; they do not see it in the list either.
		f.root.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 403, "forbidden")
		if l := f.root.do("GET", "/api/admin/approvals", nil).want(t, 200, "").body["approvals"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		// Another organisation's administrator, and a member, can neither see nor decide it.
		f.admB.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 404, "not_found")
		f.memA.do("GET", "/api/admin/approvals", nil).want(t, 403, "forbidden")
		f.memA.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 403, "forbidden")

		l := f.root2.do("GET", "/api/admin/approvals", nil).want(t, 200, "").body["approvals"].([]any)
		if len(l) != 1 {
			t.Fatalf("%v", l)
		}
		row := l[0].(map[string]any)
		if row["id"] != ap || row["kind"] != "view_as" || row["requester"].(map[string]any)["name"] == "" || row["subject"].(map[string]any)["id"] != f.userA || row["expires"] == nil || row["reason"] != "Support ticket 12" {
			t.Fatalf("%v", row)
		}
		// The requester may read it.
		if got := f.root.do("GET", "/api/admin/approvals/"+ap, nil).want(t, 200, ""); got.body["state"] != "pending" {
			t.Fatalf("%s", got.raw)
		}
		f.memA.do("GET", "/api/admin/approvals/"+ap, nil).want(t, 403, "forbidden")
		f.admB.do("GET", "/api/admin/approvals/"+ap, nil).want(t, 404, "not_found")

		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{}).want(t, 400, "invalid")
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 200, "")
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": false}).want(t, 409, "conflict")
		if got := f.root.do("GET", "/api/admin/approvals/"+ap, nil).want(t, 200, ""); got.body["state"] != "approved" || got.body["decidedBy"].(map[string]any)["name"] == "" {
			t.Fatalf("%s", got.raw)
		}
		// Nothing started yet: the same request goes on.
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, ap).want(t, 403, "view_as_ended")
		id := f.ask(f.root).want(t, 200, "").body["id"].(string)
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 200, "")
		// An approval is used once.
		f.ask(f.root).want(t, 409, "approval_pending")

		a.auth.FlushAudit(context.Background())
		d := f.root.audit(t, "approval_decided")
		if len(d) != 1 {
			t.Fatalf("%v", d)
		}
		dd := d[0]["detail"].(map[string]any)
		if dd["approved"] != true || dd["requester"].(map[string]any)["name"] == "" || dd["approver"].(map[string]any)["name"] == "" || dd["approver"].(map[string]any)["id"] == dd["requester"].(map[string]any)["id"] {
			t.Fatalf("%v", dd)
		}
		if len(f.root.audit(t, "approval_requested")) != 2 {
			t.Fatal("the requests are not audited")
		}
		s := f.root.audit(t, "view_as_started")
		if len(s) != 1 || s[0]["detail"].(map[string]any)["approvedBy"].(map[string]any)["name"] == "" || s[0]["detail"].(map[string]any)["approval"] != ap {
			t.Fatalf("%v", s)
		}
	})
}

func TestADeniedOrExpiredApprovalStartsNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.approval", true)
		ap := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": false}).want(t, 200, "")
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "denied" {
			t.Fatalf("%s", st.raw)
		}
		// Asking again asks anew.
		ap2 := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		if ap2 == ap {
			t.Fatal("a denied request came back")
		}
		a.clock.Advance(25 * time.Hour)
		if l := f.root2.do("GET", "/api/admin/approvals", nil).want(t, 200, "").body["approvals"].([]any); len(l) != 0 {
			t.Fatalf("an expired request is listed: %v", l)
		}
		f.root2.do("POST", "/api/admin/approvals/"+ap2, map[string]any{"approve": true}).want(t, 409, "conflict")
		if got := f.root.do("GET", "/api/admin/approvals/"+ap2, nil).want(t, 200, ""); got.body["state"] != "expired" {
			t.Fatalf("%s", got.raw)
		}
		ap3 := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		f.root2.do("POST", "/api/admin/approvals/"+ap3, map[string]any{"approve": true}).want(t, 200, "")
		// An approval that was given is good for a day.
		a.clock.Advance(25 * time.Hour)
		f.ask(f.root).want(t, 409, "approval_pending")
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, ap3).want(t, 403, "view_as_ended")
		a.auth.FlushAudit(context.Background())
		if len(f.root.audit(t, "view_as_started")) != 0 {
			t.Fatal("a view started without an approval")
		}
	})
}

func TestAnApprovalIsForTheRequesterAndThePerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.root.putSetting("admin.viewAs.approval", true).want(t, 200, "")
		ap := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 200, "")
		// Another administrator cannot use it, nor can it open another person's view.
		f.ask(f.root2).want(t, 409, "approval_pending")
		f.root.do("POST", "/api/admin/users/"+f.userB+"/view-as", map[string]any{"reason": "x"}).want(t, 409, "approval_pending")
		f.ask(f.root).want(t, 200, "")
	})
}

func TestApprovalAndNoticeTogetherApprovalFirst(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.approval", true)
		f.tenantSetting(t, "admin.viewAs.notify", "before")
		ap := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		// The person hears nothing before the approval.
		if strings.Contains(f.notes(t, f.memA), "viewed_as") || len(f.memA.do("GET", "/api/me/view-requests", nil).want(t, 200, "").body["requests"].([]any)) != 0 {
			t.Fatal("the person was asked before the approval")
		}
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 200, "")
		r := f.ask(f.root).want(t, 202, "")
		id := r.body["id"].(string)
		if !strings.Contains(f.notes(t, f.memA), `"pending":true`) {
			t.Fatal("the person was not asked after the approval")
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 403, "view_as_ended")
		f.memA.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}).want(t, 200, "")
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "started" {
			t.Fatalf("%s", st.raw)
		}
		f.root.do("GET", "/api/spaces", nil, viewAsHeader, id).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		s := f.root.audit(t, "view_as_started")
		if len(s) != 1 || s[0]["detail"].(map[string]any)["approval"] != ap || s[0]["detail"].(map[string]any)["consent"] != "agreed" {
			t.Fatalf("%v", s)
		}
	})
}

func TestAnExportOfAPersonsDataNeedsApproval(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		body := map[string]any{"user": f.userA}
		// Off: as before.
		f.root.do("POST", "/api/admin/exports", body).want(t, 202, "")
		f.tenantSetting(t, "admin.viewAs.approval", true)
		// Exports of spaces are not held.
		f.root.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, "")

		ap := f.root.do("POST", "/api/admin/exports", body).want(t, 409, "approval_pending").body["approval"].(string)
		before := len(f.root.do("GET", "/api/admin/exports", nil).want(t, 200, "").body["items"].([]any))
		f.root.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 403, "forbidden")
		// B's administrator cannot see it, nor can an administrator of A's only: the request was made across the site.
		f.admB.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 404, "not_found")
		f.admA2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 404, "not_found")
		l := f.root2.do("GET", "/api/admin/approvals", nil).want(t, 200, "").body["approvals"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["kind"] != "export" || l[0].(map[string]any)["subject"].(map[string]any)["id"] != f.userA {
			t.Fatalf("%v", l)
		}
		// A different request is not the approved one.
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 200, "")
		f.root.do("POST", "/api/admin/exports", map[string]any{"user": f.userA, "history": false, "spaces": []string{f.spaceA}}).want(t, 409, "approval_pending")
		if after := len(f.root.do("GET", "/api/admin/exports", nil).want(t, 200, "").body["items"].([]any)); after != before {
			t.Fatalf("an export was made without approval: %d -> %d", before, after)
		}
		f.root.do("POST", "/api/admin/exports", body).want(t, 202, "")
		// Used once.
		f.root.do("POST", "/api/admin/exports", body).want(t, 409, "approval_pending")
		a.auth.FlushAudit(context.Background())
		created := f.root.audit(t, "export_created")
		var found bool
		for _, row := range created {
			if d := row["detail"].(map[string]any); d["approval"] == ap {
				found = d["approvedBy"].(map[string]any)["name"] != ""
			}
		}
		if !found {
			t.Fatalf("the export does not name the approver: %v", created)
		}
		d := f.root.audit(t, "approval_decided")
		if len(d) != 1 || d[0]["detail"].(map[string]any)["kind"] != "export" {
			t.Fatalf("%v", d)
		}
	})
}

func TestApprovalIsHeldByTheTenantLayering(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		// The site forces it on: a tenant cannot turn it off.
		f.root.do("PUT", "/api/admin/settings/admin.viewAs.approval", map[string]any{"value": true, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/admin.viewAs.approval", map[string]any{"value": false}).want(t, 409, "setting_locked")
		f.ask(f.root).want(t, 409, "approval_pending")
	})
}

func TestARetentionOfViewRowsMayOnlyBeLengthened(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.root.putSetting("audit.retentionDays", 100).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/audit.retentionDays", map[string]any{"value": 50}).want(t, 409, "setting_restricted")
		f.tenantSetting(t, "audit.retentionDays", 400)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/audit.retentionDays", map[string]any{"value": 4000}).want(t, 400, "invalid")
	})
}

func TestAViewIsAuditedForTheOrganisationOfThePerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.start(t, f.root, f.userA)
		a.auth.FlushAudit(context.Background())
		var tenant string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT tenant_id FROM audit_log WHERE kind = 'view_as_started'`).Scan(&tenant); err != nil || tenant != f.tenA {
			t.Fatalf("the row of a view of A's person belongs to A: %q (%v)", tenant, err)
		}
	})
}

// A session on one organisation's host acts in that organisation only: it never decides another's request.
func TestASessionOnAnotherOrganisationsHostDecidesNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.approval", true)
		ap := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		onB := a.signedInOn(t, acmeHost, "root2")
		if l := onB.do("GET", "/api/admin/approvals", nil).want(t, 200, "").body["approvals"].([]any); len(l) != 0 {
			t.Fatalf("a session of B's host lists A's request: %v", l)
		}
		onB.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 404, "not_found")
		onB.do("GET", "/api/admin/approvals/"+ap, nil).want(t, 404, "not_found")
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 200, "")
	})
}

// The person answers from a session, and only about themselves.
func TestAPersonAnswersFromASessionOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.notify", "before")
		id := f.ask(f.root).want(t, 202, "").body["id"].(string)
		_, secret := mkToken(t, f.memA, "read", nil, f.spaceA)
		tok := a.bearer(secret, "")
		tok.do("GET", "/api/me/view-requests", nil).want(t, 403, "token_scope")
		tok.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}).want(t, 403, "token_scope")
		// In a view as the person, nothing of theirs is reached (so the administrator cannot answer for them).
		other := f.start(t, f.root2, f.userB)
		f.root2.do("POST", "/api/me/view-requests/"+id, map[string]any{"agree": true}, viewAsHeader, other).want(t, 403, "view_as_read_only")
		if st := f.root.do("GET", f.viewPath(), nil).want(t, 200, ""); st.body["state"] != "waiting" {
			t.Fatalf("%s", st.raw)
		}
	})
}

// audit.retentionDays reaches the trim: the site's days for every organisation, an organisation's longer ones for its own.
func TestRetentionDaysReachTheAuditTrim(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		p := a.auth.AuditRetention(context.Background())
		if p.ViewDays != 0 || len(p.ViewTenantDays) != 0 {
			t.Fatalf("%+v", p)
		}
		f.root.putSetting("audit.retentionDays", 30).want(t, 200, "")
		f.tenantSetting(t, "audit.retentionDays", 400)
		// A value no longer than the site's is not an organisation's own.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/audit.retentionDays", map[string]any{"value": 30}).want(t, 200, "")
		p = a.auth.AuditRetention(context.Background())
		if p.ViewDays != 30 || len(p.ViewTenantDays) != 1 || p.ViewTenantDays[f.tenA] != 400 {
			t.Fatalf("%+v", p)
		}
	})
}

// A site administrator acting in one organisation's scope holds nothing in another's.
func TestAnApproverActingInAnotherScopeDecidesNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSafeFx(t, a)
		f.tenantSetting(t, "admin.viewAs.approval", true)
		ap := f.ask(f.root).want(t, 409, "approval_pending").body["approval"].(string)
		inB := []string{scopeHeader, "tenant:" + f.tenB}
		if l := f.root2.do("GET", "/api/admin/approvals", nil, inB...).want(t, 200, "").body["approvals"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}, inB...).want(t, 404, "not_found")
		f.root2.do("GET", "/api/admin/approvals/"+ap, nil, inB...).want(t, 404, "not_found")
		f.root2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}, scopeHeader, "tenant:"+f.tenA).want(t, 404, "not_found")
	})
}
