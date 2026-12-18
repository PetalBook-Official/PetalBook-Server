package api_test

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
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

// An administrator's view of a space they are not a member of is a read, not a
// way to take a copy: exports are refused in it (the administrators' own
// exports are for that), and nothing is written to the audit as a download.
func TestExportIsRefusedInAnAdminView(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/spaces/" + f.spaceA
		id := f.admA.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Plan"}, "body": "hello\n"}).want(t, 201, "").body["id"].(string)
		if _, err := a.auth.CreateUser(t.Context(), auth.CreateParams{Username: "adm-a2", Role: "admin", Password: pw, TenantID: f.tenA}); err != nil {
			t.Fatal(err)
		}
		other := a.newClient("")
		other.do("POST", "/api/login", map[string]any{"identifier": "adm-a2", "password": pw}).want(t, 200, "")
		urls := []string{base + "/export/plan?page=" + id + "&format=md", base + "/export?page=" + id + "&format=md", base + "/export?folder=&format=md"}
		for _, u := range urls {
			other.do("GET", u, nil).want(t, 403, "no_permission")
		}
		other.do("POST", "/api/admin/spaces/"+f.spaceA+"/view", map[string]any{"reason": "a request"}).want(t, 200, "")
		other.do("GET", base+"/pages/"+id, nil).want(t, 200, "") // the view reads
		for _, u := range urls {
			other.do("GET", u, nil).want(t, 403, "export_forbidden")
		}
		a.auth.FlushAudit(t.Context())
		for _, k := range []string{"export_created", "page_downloaded"} {
			if n := len(f.admA.audit(t, k)); n != 0 {
				t.Errorf("%s rows: %d", k, n)
			}
		}
	})
}

// httpGet is a GET to a server that really listens (a stream can then be left
// unread, or cut), as the person the client is.
func (c *client) httpGet(t *testing.T, base, path string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest("GET", base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = strings.TrimPrefix(strings.TrimPrefix(c.a.public, "https://"), "http://")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	for _, ck := range c.cookies {
		req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
	}
	return http.DefaultClient.Do(req)
}

// bigPage makes a page of the space that holds 24 MB of pictures nobody compresses,
// as the owner.
func bigPage(t *testing.T, owner *client, base string) string {
	t.Helper()
	id := owner.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Big"}, "body": "x\n"}).want(t, 201, "").body["id"].(string)
	body := ""
	for _, n := range []string{"a.png", "b.png", "c.png"} {
		data := make([]byte, 8<<20)
		_, _ = rand.Read(data)
		r := owner.upload(base, id, n, data).want(t, 201, "")
		body += "![](" + r.body["path"].(string) + ")\n"
	}
	pg := owner.do("GET", base+"/pages/"+id, nil).want(t, 200, "").body
	owner.do("PUT", base+"/pages/"+id, map[string]any{"baseRev": pg["rev"], "meta": pg["meta"], "body": body}).want(t, 200, "")
	return id
}

// One streamed export for a person: a second is 429 with Retry-After while the
// first is being sent, the place comes back when the reader goes away, and the
// plan has a place of its own, so it is not refused behind a download.
func TestExportPlacesAreTakenAndFreed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/spaces/" + f.spaceA
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/audit.downloads", map[string]any{"value": true}).want(t, 200, "")
		id := bigPage(t, f.admA, base)
		srv := httptest.NewServer(a.h)
		t.Cleanup(srv.Close)
		dl := base + "/export?page=" + id + "&format=md"

		first, err := f.admA.httpGet(t, srv.URL, dl)
		if err != nil || first.StatusCode != 200 {
			t.Fatalf("first: %v %v", err, first)
		}
		buf := make([]byte, 16)
		_, _ = io.ReadFull(first.Body, buf) // and no more: the server is left writing
		second, err := f.admA.httpGet(t, srv.URL, dl)
		if err != nil {
			t.Fatal(err)
		}
		second.Body.Close()
		if second.StatusCode != 429 || second.Header.Get("Retry-After") == "" {
			t.Errorf("second: %d, Retry-After %q", second.StatusCode, second.Header.Get("Retry-After"))
		}
		// Another person has their own place, and a plan has its own.
		plan, err := f.admA.httpGet(t, srv.URL, base+"/export/plan?page="+id+"&format=md")
		if err != nil {
			t.Fatal(err)
		}
		plan.Body.Close()
		if plan.StatusCode != 200 {
			t.Errorf("plan beside a download: %d", plan.StatusCode)
		}
		// The reader goes away: the place is free again.
		first.Body.Close()
		deadline := time.Now().Add(10 * time.Second)
		for {
			third, err := f.admA.httpGet(t, srv.URL, dl)
			if err != nil {
				t.Fatal(err)
			}
			third.Body.Close()
			if third.StatusCode == 200 {
				break
			}
			if third.StatusCode != 429 || time.Now().After(deadline) {
				t.Fatalf("after the reader left: %d", third.StatusCode)
			}
			time.Sleep(50 * time.Millisecond)
		}
		// A download that was cut is in the audit as such.
		a.auth.FlushAudit(t.Context())
		cut := false
		for _, r := range f.admA.audit(t, "page_downloaded") {
			if r["detail"].(map[string]any)["outcome"] == "cut" {
				cut = true
			}
		}
		if !cut {
			t.Errorf("no cut row among %d", len(f.admA.audit(t, "page_downloaded")))
		}
	})
}

// A token reaches the space it was made for, and no other; a person who is
// suspended in the organization is no longer let in.
func TestExportRefusesATokenOfAnotherSpaceAndASuspendedMember(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/spaces/" + f.spaceA
		id := f.admA.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Plan"}, "body": "hello\n"}).want(t, 201, "").body["id"].(string)
		dl := base + "/export?page=" + id + "&format=md"
		plan := base + "/export/plan?page=" + id + "&format=md"
		// The token of A's member is for space A: it may.
		f.tokA.do("GET", plan, nil).want(t, 200, "")
		f.tokA.do("GET", dl, nil).want(t, 200, "")
		// One made for their own space is not for this one.
		own := f.memA.do("POST", "/api/spaces", map[string]any{"name": "Own"}).want(t, 201, "").body["id"].(string)
		r := f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "own", "access": "read", "spaces": []string{own}}).want(t, 201, "")
		other := a.newClient("")
		other.headers["Authorization"] = "Bearer " + r.body["secret"].(string)
		for _, u := range []string{plan, dl} {
			if got := other.do("GET", u, nil); got.code != 403 && got.code != 404 {
				t.Errorf("a token of another space: %d %s", got.code, got.raw)
			}
		}
		// A suspended member is told nothing of the space.
		f.memA.do("GET", dl, nil).want(t, 200, "")
		suspend(t, a, f.tenA, f.userA)
		for _, u := range []string{plan, dl} {
			if got := f.memA.do("GET", u, nil); got.code != 404 {
				t.Errorf("a suspended member exports: %d %s", got.code, got.raw)
			}
		}
	})
}
