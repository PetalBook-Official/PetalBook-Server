package api_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// An export holds the drafts of the person who makes it and nobody else's: not their text, not their name.
func TestAnExportHoldsTheMakersDraftsOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		var spaceIDs, folders []string
		for _, name := range []string{"Trip", "Garden"} {
			sid := f.memA.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
			f.memA.adds(t, sid, "adm-a", "editor")
			base := "/api/spaces/" + sid
			pg := f.memA.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Day one"}, "body": "we walked\n"}).want(t, 201, "")
			url := base + "/pages/" + pg.body["id"].(string)
			f.memA.draft(url, pg.body["rev"], "Day one", "members secret words\n").want(t, 200, "")
			f.admA.draft(url, pg.body["rev"], "Day one", "administrators own words\n").want(t, 200, "")
			spaceIDs, folders = append(spaceIDs, sid), append(folders, name+"-"+sid+"/")
		}
		// check downloads an export and looks at each space's drafts.json: own is the only draft in it, "" for none.
		check := func(t *testing.T, c *client, id, own string) {
			t.Helper()
			if done := waitExport(t, c, id); done["state"] != "ready" {
				t.Fatalf("%v", done)
			}
			files := unzipped(t, []byte(c.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 200, "").raw))
			for name, data := range files {
				if strings.Contains(data, "members secret words") {
					t.Fatalf("%s holds another person's draft", name)
				}
			}
			for _, folder := range folders {
				raw := files[folder+"drafts.json"]
				var drafts []map[string]any
				if err := json.Unmarshal([]byte(raw), &drafts); err != nil || drafts == nil {
					t.Fatalf("%sdrafts.json: %v %q", folder, err, raw)
				}
				if strings.Contains(raw, "mem-a") {
					t.Fatalf("%sdrafts.json names another person: %s", folder, raw)
				}
				if own == "" && len(drafts) != 0 {
					t.Fatalf("%sdrafts.json: %s", folder, raw)
				}
				if own != "" && (len(drafts) != 1 || drafts[0]["username"] != own || !strings.Contains(drafts[0]["body"].(string), "administrators own words")) {
					t.Fatalf("%sdrafts.json: %s", folder, raw)
				}
			}
		}
		export := func(c *client, body map[string]any) string {
			return exportJob(c.do("POST", "/api/admin/exports", body).want(t, 202, ""))
		}

		// The organisation's administrator, who has drafts there, and the site's, who has none.
		first := export(f.admA, map[string]any{"spaces": spaceIDs})
		check(t, f.admA, first, "adm-a")
		check(t, f.root, export(f.root, map[string]any{"spaces": spaceIDs, "history": true}), "")

		// The console's confirmed export of several spaces.
		f.admA.reverify(t)
		tok := f.admA.do("POST", "/api/admin/confirm", map[string]any{"action": "export", "spaces": spaceIDs}).want(t, 200, "").body["confirm"].(string)
		f.admA.do("POST", "/api/admin/bulk", map[string]any{"confirm": tok}).want(t, 202, "")
		var bulk string
		eventually(t, "the bulk export is queued", func() bool {
			return a.st.Q().QueryRow(t.Context(), `SELECT id FROM jobs WHERE kind = 'export' AND capacity = 'tenant_admin' AND tenant_id = ? AND id <> ?`, f.tenA, first).Scan(&bulk) == nil
		})
		check(t, f.admA, bulk, "adm-a")

		// From the recycle bin.
		var items []string
		for _, sid := range spaceIDs {
			items = append(items, f.admA.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string))
		}
		check(t, f.admA, export(f.admA, map[string]any{"items": items}), "adm-a")
		check(t, f.root, export(f.root, map[string]any{"items": items}), "")
	})
}
