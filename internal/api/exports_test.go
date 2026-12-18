package api_test

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
)

// Exports of a space (Core's docs/api.md, "Exports and downloads"): who may
// take one (exports.members), who is refused, and the rows it leaves.
func TestExportsFollowThePolicyAndAreAudited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/spaces/" + f.spaceA
		id := f.admA.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Plan"}, "body": "hello\n"}).want(t, 201, "").body["id"].(string)
		f.admA.do("POST", base+"/pages", map[string]any{"folder": "Docs", "meta": map[string]any{"title": "Inner"}, "body": "x\n"}).want(t, 201, "")
		// mem-a reads and writes; make a reader of them for this test.
		f.admA.do("PATCH", base+"/members/"+f.userA, map[string]any{"role": "viewer"}).want(t, 200, "")
		page := base + "/export?page=" + id + "&format=md"
		plan := base + "/export/plan?page=" + id + "&format=md"
		folder := base + "/export?folder=Docs&format=md"

		// Not in the space: the space is not there.
		f.memB.do("GET", plan, nil).want(t, 404, "")
		f.memB.do("GET", page, nil).want(t, 404, "")

		// At readers (the default) a viewer takes a page, byte for byte, and a folder.
		r := f.memA.do("GET", plan, nil).want(t, 200, "")
		if r.body["mode"] != "stream" || r.body["type"] != "text/markdown" {
			t.Fatal(r.raw)
		}
		r = f.memA.do("GET", page, nil).want(t, 200, "")
		if !strings.Contains(r.raw, "hello") {
			t.Fatal(r.raw)
		}
		cd := r.resp.Header.Get("Content-Disposition")
		if !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, `filename="Plan.md"`) || !strings.Contains(cd, "filename*=UTF-8''Plan.md") {
			t.Fatalf("Content-Disposition: %q", cd)
		}
		r = f.memA.do("GET", folder, nil).want(t, 200, "")
		zr, err := zip.NewReader(bytes.NewReader([]byte(r.raw)), int64(len(r.raw)))
		if err != nil || len(zr.File) == 0 {
			t.Fatalf("not a zip: %v", err)
		}
		f.memA.do("GET", base+"/export?page="+id+"&folder=Docs&format=md", nil).want(t, 400, "invalid")
		f.memA.do("GET", base+"/export?page="+id+"&format=zip", nil).want(t, 400, "invalid")

		// The list of spaces says whether the person may.
		canExport := func(c *client) bool {
			for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if s.(map[string]any)["id"] == f.spaceA {
					return s.(map[string]any)["canExport"] == true
				}
			}
			t.Fatal("space not listed")
			return false
		}
		if !canExport(f.memA) {
			t.Fatal("canExport false at readers")
		}

		// A view as a person never takes a file out.
		f.admA.do("GET", plan, nil, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")
		f.admA.do("GET", page, nil, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")

		// Audit: a page is a download (off until the tenant turns the category on), a folder is created.
		a.auth.FlushAudit(t.Context())
		if n := len(f.admA.audit(t, "export_created")); n != 1 {
			t.Fatalf("export_created rows: %d", n)
		}
		if n := len(f.admA.audit(t, "page_downloaded")); n != 0 {
			t.Fatalf("page_downloaded with the category off: %d", n)
		}
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/audit.downloads", map[string]any{"value": true}).want(t, 200, "")
		f.memA.do("GET", page, nil).want(t, 200, "")
		a.auth.FlushAudit(t.Context())
		rows := f.admA.audit(t, "page_downloaded")
		if len(rows) != 1 || rows[0]["category"] != "downloads" || rows[0]["actor"] != f.userA {
			t.Fatalf("page_downloaded: %v", rows)
		}
		created := f.admA.audit(t, "export_created")[0]
		if d := created["detail"].(map[string]any); created["category"] != "data" || d["scope"] != "folder" || d["format"] != "md" {
			t.Fatalf("export_created: %v", created)
		}

		// At managers a viewer is refused (the web hides the choices), and a manager is not.
		set := "/api/admin/tenants/" + f.tenA + "/settings/exports.members"
		f.admA.do("PUT", set, map[string]any{"value": "managers"}).want(t, 200, "")
		f.memA.do("GET", plan, nil).want(t, 403, "export_forbidden")
		f.memA.do("GET", page, nil).want(t, 403, "export_forbidden")
		if canExport(f.memA) {
			t.Fatal("canExport true at managers for a viewer")
		}
		f.admA.do("GET", page, nil).want(t, 200, "")
		if !canExport(f.admA) {
			t.Fatal("canExport false for a manager at managers")
		}
		// Off: nobody, a manager included.
		f.admA.do("PUT", set, map[string]any{"value": "off"}).want(t, 200, "")
		f.admA.do("GET", page, nil).want(t, 403, "export_forbidden")
		f.admA.do("GET", folder, nil).want(t, 403, "export_forbidden")
	})
}

// A site's value is a floor a tenant may tighten, never loosen.
func TestExportsMembersTightenAcrossLayers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		site := "/api/admin/settings/exports.members"
		tenant := "/api/admin/tenants/" + f.tenA + "/settings/exports.members"
		f.root.do("PUT", site, map[string]any{"value": "managers", "lower": map[string]any{"mode": "tighten"}}).want(t, 200, "")
		f.admA.do("PUT", tenant, map[string]any{"value": "readers"}).want(t, 409, "setting_restricted")
		r := f.admA.do("PUT", tenant, map[string]any{"value": "off"}).want(t, 200, "")
		if r.body["effective"] != "off" {
			t.Fatal(r.raw)
		}
		// The site goes stricter than the tenant: the site's is in effect.
		f.root.do("PUT", site, map[string]any{"value": "off"}).want(t, 200, "")
		s := settingOf(t, f.admA.do("GET", "/api/admin/tenants/"+f.tenA+"/settings", nil).want(t, 200, ""), "exports.members")
		if s["effective"] != "off" {
			t.Fatalf("%v", s)
		}
	})
}

// An export larger than the server streams is 413, not a long download.
func TestExportsOverTheLimitAre413(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportLimits = api.ExportLimits{Files: 2} }}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/spaces/" + f.spaceA
		for _, n := range []string{"one", "two", "three"} {
			f.admA.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": n}, "body": n + "\n"}).want(t, 201, "")
		}
		r := f.admA.do("GET", base+"/export/plan?folder=&format=md", nil).want(t, 200, "")
		if r.body["mode"] != "job" || r.body["files"] != float64(3) {
			t.Fatal(r.raw)
		}
		f.admA.do("GET", base+"/export?folder=&format=md", nil).want(t, 413, "export_too_large")
	})
}
