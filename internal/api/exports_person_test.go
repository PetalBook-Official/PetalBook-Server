package api_test

import (
	"slices"
	"testing"
)

// An export of a person's data made in an organisation's scope (docs/api.md,
// "Exports"): the person is the organisation's when they are a member of it, in
// any state (accounts belong to the person), and the export holds that
// organisation's spaces of theirs only.

type personExportFx struct {
	*safeFx
	spaceDualA, spaceDualB string
}

// newPersonExportFx makes "dual" (a member of A and of B) a space in each, and
// a second administrator for each organisation to approve.
func newPersonExportFx(t *testing.T, a *acc) *personExportFx {
	t.Helper()
	f := &personExportFx{safeFx: newSafeFx(t, a)}
	f.spaceDualA = f.dualA.do("POST", "/api/spaces", map[string]any{"name": "Dual in A"}).want(t, 201, "").body["id"].(string)
	f.spaceDualB = f.dualB.do("POST", "/api/spaces", map[string]any{"name": "Dual in B"}).want(t, 201, "").body["id"].(string)
	return f
}

// exportHolds is the space ids of the export that a POST made.
func (f *personExportFx) exportHolds(t *testing.T, c *client, job string, extra ...string) []string {
	t.Helper()
	var out []string
	for _, it := range c.do("GET", "/api/admin/exports", nil, extra...).want(t, 200, "").body["items"].([]any) {
		e := it.(map[string]any)
		if e["id"] != job {
			continue
		}
		for _, sp := range e["spaces"].([]any) {
			out = append(out, sp.(map[string]any)["spaceId"].(string))
		}
		slices.Sort(out)
		return out
	}
	t.Fatalf("export %s is not listed", job)
	return nil
}

func jobOfExport(r result) string { return r.body["job"].(map[string]any)["id"].(string) }

func TestATenantAdministratorExportsTheirMemberInTheirOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, manyExports, func(t *testing.T, a *acc) {
		f := newPersonExportFx(t, a)
		// A member who owns nothing (an editor of a space of A's): nothing to hold, as across the site.
		f.admA.do("POST", "/api/admin/exports", map[string]any{"user": f.userA}).want(t, 400, "invalid")
		// A person of two organisations: A's spaces only, never B's or the personal one.
		job := jobOfExport(f.admA.do("POST", "/api/admin/exports", map[string]any{"user": f.userDual}).want(t, 202, ""))
		if got := f.exportHolds(t, f.admA, job); !slices.Equal(got, []string{f.spaceDualA}) {
			t.Fatalf("the export holds %v, want only A's space %s", got, f.spaceDualA)
		}
		// B's administrator sees the person through B, and gets B's space only.
		job = jobOfExport(f.admB.do("POST", "/api/admin/exports", map[string]any{"user": f.userDual}).want(t, 202, ""))
		if got := f.exportHolds(t, f.admB, job); !slices.Equal(got, []string{f.spaceDualB}) {
			t.Fatalf("the export holds %v, want only B's space %s", got, f.spaceDualB)
		}
	})
}

func TestATenantAdministratorCannotExportAPersonOfAnotherOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newPersonExportFx(t, a)
		f.admA.do("POST", "/api/admin/exports", map[string]any{"user": f.userB}).want(t, 404, "user_not_found")
		f.admB.do("POST", "/api/admin/exports", map[string]any{"user": f.userA}).want(t, 404, "user_not_found")
		f.admA.do("POST", "/api/admin/exports", map[string]any{"user": fakeID}).want(t, 404, "user_not_found")
		// A site administrator acting in A reaches A's people only.
		inA := []string{scopeHeader, "tenant:" + f.tenA}
		f.root.do("POST", "/api/admin/exports", map[string]any{"user": f.userB}, inA...).want(t, 404, "user_not_found")
	})
}

func TestASiteAdministratorActingInAnOrganisationExportsItsSpacesOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newPersonExportFx(t, a)
		inA := []string{scopeHeader, "tenant:" + f.tenA}
		job := jobOfExport(f.root.do("POST", "/api/admin/exports", map[string]any{"user": f.userDual}, inA...).want(t, 202, ""))
		if got := f.exportHolds(t, f.root, job, inA...); !slices.Equal(got, []string{f.spaceDualA}) {
			t.Fatalf("the export holds %v, want only A's space %s", got, f.spaceDualA)
		}
		// Across the site, all of the person's spaces (the personal one too).
		job = jobOfExport(f.root.do("POST", "/api/admin/exports", map[string]any{"user": f.userDual}).want(t, 202, ""))
		got := f.exportHolds(t, f.root, job)
		for _, id := range []string{f.spaceDualA, f.spaceDualB} {
			if !slices.Contains(got, id) {
				t.Fatalf("the site's export holds %v, want %s too", got, id)
			}
		}
	})
}

func TestAnApprovalOfAnExportInAnOrganisationHoldsThereOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newPersonExportFx(t, a)
		f.tenantSetting(t, "admin.viewAs.approval", true)
		body := map[string]any{"user": f.userDual}
		ap := f.admA.do("POST", "/api/admin/exports", body).want(t, 409, "approval_pending").body["approval"].(string)
		// The requester cannot approve; a second administrator of A can.
		f.admA.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 403, "forbidden")
		f.admA2.do("POST", "/api/admin/approvals/"+ap, map[string]any{"approve": true}).want(t, 200, "")
		count := func() int {
			return len(f.root.do("GET", "/api/admin/exports", nil).want(t, 200, "").body["items"].([]any))
		}
		before := count()
		// A site administrator across the site asks anew: A's approval is not theirs.
		again := f.root.do("POST", "/api/admin/exports", body).want(t, 409, "approval_pending").body["approval"].(string)
		if again == ap || count() != before {
			t.Fatal("an approval of an organisation was used across the site")
		}
		// The administrator who asked in A uses theirs, once.
		f.admA.do("POST", "/api/admin/exports", body).want(t, 202, "")
		f.admA.do("POST", "/api/admin/exports", body).want(t, 409, "approval_pending")
	})
}
