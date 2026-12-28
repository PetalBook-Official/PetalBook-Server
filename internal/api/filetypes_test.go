package api_test

import (
	"archive/zip"
	"bytes"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
)

// Which types may be attached (docs/api.md, "Which types may be attached"): each way a new file comes in.

const typesKey = "/settings/attachments.types"

func siteTypes(c *client, mode string, types ...string) result {
	body := obj{"value": types}
	if mode != "" {
		body["lower"] = obj{"mode": mode}
	}
	return c.do("PUT", "/api/admin"+typesKey, body)
}

func typesOfSpace(t *testing.T, c *client, sid string, head ...string) []string {
	t.Helper()
	for _, s := range c.do("GET", "/api/spaces", nil, head...).want(t, 200, "").body["spaces"].([]any) {
		if s := s.(obj); s["id"] == sid {
			var out []string
			l, _ := s["attachmentTypes"].([]any)
			for _, e := range l {
				out = append(out, e.(string))
			}
			return out
		}
	}
	t.Fatalf("no space %s", sid)
	return nil
}

func refusedType(t *testing.T, r result, name, ext string) {
	t.Helper()
	r.want(t, 415, "file_type_not_allowed")
	l, _ := r.body["allowed"].([]any)
	if r.body["name"] != name || r.body["type"] != ext || len(l) == 0 || slices.Contains(l, any("@shown")) {
		t.Fatalf("%s", r.raw)
	}
}

// The organization the space is in decides, the type is asked before the size, and every way of the web says the same.
func TestAttachmentTypesOfTheSpacesOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		org := "/api/admin/tenants/" + f.shareOrg.id + typesKey
		upload := func(c *client, name string) result {
			return c.do("POST", f.path("/pages/"+f.id+"/assets?name="+name), "bytes", "Content-Type", "application/octet-stream")
		}
		// The default: what a page can show.
		if got := typesOfSpace(t, f.mem, f.sid, "X-PetalBook-Tenant", f.shareOrg.id); len(got) != 18 || got[0] != "png" {
			t.Fatalf("%v", got)
		}
		refusedType(t, upload(f.mem, "report.docx"), "report.docx", "docx")
		refusedType(t, upload(f.mem, "LICENSE"), "LICENSE", "")
		upload(f.mem, "ok.PNG").want(t, 201, "")

		for _, bad := range [][]string{{}, {"tar.gz"}} {
			f.root.do("PUT", org, obj{"value": bad}).want(t, 400, "invalid")
		}
		r := f.root.do("PUT", org, obj{"value": []string{".DOCX", "png", "@shown"}}).want(t, 200, "")
		if !strings.Contains(r.raw, `["@shown","docx"]`) {
			t.Fatalf("not normalized: %s", r.raw)
		}
		upload(f.mem, "report.docx").want(t, 201, "")
		// A personal space follows the site, not the organization.
		own := f.mem.personalSpace()
		if got := typesOfSpace(t, f.mem, own, "X-PetalBook-Tenant", store.DefaultTenantID); slices.Contains(got, "docx") {
			t.Fatalf("the organization's rule in a personal space: %v", got)
		}

		// Held to the site's, the organization may only take types away.
		siteTypes(f.root, "tighten", "@shown", "zip").want(t, 200, "")
		f.root.do("PUT", org, obj{"value": []string{"@shown", "docx"}}).want(t, 409, "setting_restricted")
		f.root.do("PUT", org, obj{"value": []string{"png"}}).want(t, 200, "")
		refusedType(t, upload(f.mem, "a.jpg"), "a.jpg", "jpg")
		siteTypes(f.root, "lock", "*").want(t, 200, "")
		upload(f.mem, "report.exe").want(t, 201, "")
		upload(f.mem, "LICENSE").want(t, 201, "")
		if got := typesOfSpace(t, f.mem, f.sid, "X-PetalBook-Tenant", f.shareOrg.id); !slices.Equal(got, []string{"*"}) {
			t.Fatalf("%v", got)
		}
	})
}

func TestAttachmentTypeIsAskedBeforeTheSizeAndOnASharedPage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.root.do("PUT", "/api/admin/tenants/"+f.shareOrg.id+"/settings/files.maxBytes", obj{"value": 3}).want(t, 200, "")
		refusedType(t, f.mem.do("POST", f.path("/pages/"+f.id+"/assets?name=a.zip"), "too large", "Content-Type", "application/octet-stream"), "a.zip", "zip")
		f.mem.do("POST", f.path("/pages/"+f.id+"/assets?name=a.png"), "too large", "Content-Type", "application/octet-stream").want(t, 413, "file_too_large")

		f.openToBy(t, "organization")
		f.mem.do("PUT", f.sharing(f.id), obj{"who": "organization", "access": "edit"}).want(t, 200, "")
		got := f.mate.do("GET", f.shared(""), nil).want(t, 200, "")
		if l, _ := got.body["attachmentTypes"].([]any); len(l) != 18 {
			t.Fatalf("%s", got.raw)
		}
		refusedType(t, f.mate.do("POST", f.shared("/assets?name=a.zip"), "too large", "Content-Type", "application/octet-stream"), "a.zip", "zip")
	})
}

func TestAttachmentTypeKeepsAFileInTheDropArea(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		// The drop area itself takes every type.
		fl := dropFile(c, "notes.zip", []byte("PK")).want(t, 201, "").body
		space := c.personalSpace()
		count := func() int {
			return len(c.do("GET", "/api/spaces/"+space+"/pages", nil).want(t, 200, "").body["items"].([]any))
		}
		before := count()
		refusedType(t, c.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil), "notes.zip", "zip")
		if count() != before || len(dropIDs(dropList(t, c, ""))) != 1 {
			t.Fatal("a page was made, or the item went")
		}
		siteTypes(c, "", "zip").want(t, 200, "")
		c.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil).want(t, 200, "")
	})
}

func TestAttachmentTypesForADevice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		id := newPage(t, tm.owner, tm.sid, "Alpha")["id"].(string)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		a.flush(tm.sid)
		// The device is told the types, and by another word of heads that they changed.
		d.keep(tm.sid).want(t, 200, "")
		rules := d.headOf(tm.sid, 0)["rules"]
		info := d.ask("GET", "/api/app/copies/"+tm.sid, nil).want(t, 200, "")
		if l, _ := info.body["attachmentTypes"].([]any); len(l) != 18 || rules == nil {
			t.Fatalf("%v %s", rules, info.raw)
		}
		siteTypes(root, "", "@shown", "zip").want(t, 200, "")
		if got := d.headOf(tm.sid, 0)["rules"]; got == rules {
			t.Fatalf("the word did not change: %v", got)
		}
		at := "assets/" + id + "/r.docx"
		doc := obj{"path": at, "sha256": d.stage("document")}
		r := d.apply(tm.sid, "chg-1", doc).want(t, 415, "file_type_not_allowed")
		if r.body["path"] != at || r.body["type"] != "docx" || r.body["name"] == nil || r.body["allowed"] == nil {
			t.Fatalf("%s", r.raw)
		}
		siteTypes(root, "", "*").want(t, 200, "")
		d.apply(tm.sid, "chg-2", doc).want(t, 200, "")
		siteTypes(root, "", "@shown").want(t, 200, "")
		// The change that was made is answered as made, and what is there with these bytes is not judged again.
		d.apply(tm.sid, "chg-2", doc).want(t, 200, "")
		d.apply(tm.sid, "chg-3", doc).want(t, 200, "")
		d.apply(tm.sid, "chg-4", obj{"path": "assets/" + id + "/other.docx", "sha256": d.stage("another")}).want(t, 415, "file_type_not_allowed")
	})
}

func TestAnImportLeavesOutWhatTheSpaceDoesNotTake(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for name, data := range map[string]string{"a.md": "[doc](r.docx) ![p](p.png)\n", "r.docx": "doc", "p.png": "png"} {
			w, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(data))
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		r := c.do("POST", "/api/spaces/"+c.personalSpace()+"/import", b.String(), "Content-Type", "application/octet-stream").want(t, 200, "")
		if n, _ := r.body["refusedTypes"].(map[string]any); n["docx"] != float64(1) || !strings.Contains(r.raw, `"file_type_not_allowed"`) {
			t.Fatalf("%s", r.raw)
		}
	})
}

// Content that is certainly not of the type the name says is refused at each of the server's own ways in.
func TestContentOfAnotherTypeIsRefused(t *testing.T) {
	t.Parallel()
	const archive = "PK\x03\x04 the rest"
	mismatch := func(t *testing.T, r result) {
		t.Helper()
		r.want(t, 415, "file_content_mismatch")
		if n, _ := r.body["name"].(string); !strings.HasSuffix(n, "p.png") || r.body["type"] != "png" || r.body["allowed"] != nil {
			t.Fatalf("%s", r.raw)
		}
	}
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		mismatch(t, f.mem.do("POST", f.path("/pages/"+f.id+"/assets?name=p.png"), archive, "Content-Type", "application/octet-stream"))
		f.openToBy(t, "organization")
		f.mem.do("PUT", f.sharing(f.id), obj{"who": "organization", "access": "edit"}).want(t, 200, "")
		mismatch(t, f.mate.do("POST", f.shared("/assets?name=p.png"), archive, "Content-Type", "application/octet-stream"))
		f.mate.do("POST", f.shared("/assets?name=p.png"), "png", "Content-Type", "application/octet-stream").want(t, 201, "")
	})
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		it := dropFile(c, "p.png", []byte(archive)).want(t, 201, "").body
		pages := func() int {
			return len(c.do("GET", "/api/spaces/"+c.personalSpace()+"/pages", nil).want(t, 200, "").body["items"].([]any))
		}
		before := pages()
		mismatch(t, c.do("POST", "/api/drop/"+it["id"].(string)+"/inbox", nil))
		if pages() != before || len(dropIDs(dropList(t, c, ""))) != 1 {
			t.Fatal("a page was made, or the item went")
		}
		siteTypes(c, "", "*").want(t, 200, "")
		c.do("POST", "/api/drop/"+it["id"].(string)+"/inbox", nil).want(t, 200, "")
	})
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		id := newPage(t, tm.owner, tm.sid, "Alpha")["id"].(string)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		a.flush(tm.sid)
		d.keep(tm.sid).want(t, 200, "")
		at := "assets/" + id + "/p.png"
		file := obj{"path": at, "sha256": d.stage(archive)}
		r := d.apply(tm.sid, "chg-1", file).want(t, 415, "file_content_mismatch")
		if r.body["path"] != at || r.body["type"] != "png" || r.body["allowed"] != nil {
			t.Fatalf("%s", r.raw)
		}
		siteTypes(root, "", "*").want(t, 200, "")
		d.apply(tm.sid, "chg-2", file).want(t, 200, "")
		siteTypes(root, "", "@shown").want(t, 200, "")
		// Made already, and there already.
		d.apply(tm.sid, "chg-2", file).want(t, 200, "")
		d.apply(tm.sid, "chg-3", file).want(t, 200, "")
	})
}
