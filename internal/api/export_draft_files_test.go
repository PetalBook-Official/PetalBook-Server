package api_test

import (
	"slices"
	"strings"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/spaces"
)

// The administration's export leaves out an attachment that only another person's draft refers to, wherever the
// attachments are kept, and nothing else: not one a saved page has too, not one of the maker's own draft, and
// not one that nothing refers to.
func TestAnExportLeavesOutTheFilesOnlyOthersDraftsHave(t *testing.T) {
	t.Parallel()
	for _, kept := range []string{"space", "repository"} {
		t.Run(kept, func(t *testing.T) {
			t.Parallel()
			o := accOpts{spaces: func(o *spaces.Options) { o.RemotePolicy = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true} }}
			eachAccounts(t, o, func(t *testing.T, a *acc) {
				f := newTenFx(t, a)
				sid := f.memA.do("POST", "/api/spaces", map[string]any{"name": "Trip"}).want(t, 201, "").body["id"].(string)
				f.memA.adds(t, sid, "adm-a", "editor")
				base := "/api/spaces/" + sid
				if kept == "repository" {
					f.memA.do("PUT", base+"/remote", connectBody("file://"+bareRemote(t))).want(t, 200, "")
					f.memA.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
				}
				pid := f.memA.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Day one"}, "body": "x\n"}).want(t, 201, "").body["id"].(string)
				url := base + "/pages/" + pid
				at := map[string]string{}
				names := []string{"saved", "both", "secret", "secret cover", "mine", "nobodys", "property"}
				for _, name := range names {
					at[name] = f.memA.upload(base, pid, name+".png", []byte(string(pngBytes)+"<"+name+">")).want(t, 201, "").body["path"].(string)
				}
				show := func(names ...string) string {
					var b strings.Builder
					for _, name := range names {
						b.WriteString("![x](<" + at[name] + ">)\n\n")
					}
					return b.String()
				}
				rev := func() any { return f.memA.do("GET", url, nil).want(t, 200, "").body["rev"] }
				// A property of the saved page, which another person's draft of the page repeats.
				saved := draftBody(rev(), "Day one", show("saved", "both"))
				saved["meta"].(map[string]any)["spec"] = "/" + at["property"]
				version := f.memA.do("PUT", url+"/draft", saved).want(t, 200, "").body["version"]
				f.memA.do("POST", url+"/commit", map[string]any{"version": version}).want(t, 200, "")
				m := draftBody(rev(), "Day one", show("both", "secret", "mine"))
				m["meta"].(map[string]any)["cover"] = at["secret cover"]
				m["meta"].(map[string]any)["spec"] = "/" + at["property"]
				f.memA.do("PUT", url+"/draft", m).want(t, 200, "")
				f.admA.draft(url, rev(), "Day one", show("mine")).want(t, 200, "")

				check := func(what string, c *client, body map[string]any, left ...string) {
					t.Helper()
					id := exportJob(c.do("POST", "/api/admin/exports", body).want(t, 202, ""))
					done := waitExport(t, c, id)
					if done["state"] != "ready" {
						t.Fatalf("%s: %v", what, done)
					}
					files := unzipped(t, []byte(c.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 200, "").raw))
					for _, name := range names {
						has := false
						for file, data := range files {
							has = has || (!strings.HasSuffix(file, "history.bundle") && strings.Contains(data, "<"+name+">"))
						}
						if has == slices.Contains(left, name) {
							t.Errorf("%s: %q is in the export: %v", what, name, has)
						}
					}
					for _, name := range left {
						if strings.Contains(files["Trip-"+sid+"/NOT-INCLUDED.txt"], name) {
							t.Errorf("%s: the list of what is missing names %q", what, name)
						}
					}
				}
				check("the organisation's administrator", f.admA, map[string]any{"spaces": []string{sid}}, "secret", "secret cover")
				check("the site's administrator", f.root, map[string]any{"spaces": []string{sid}}, "secret", "secret cover", "mine")
				check("with the history", f.root, map[string]any{"spaces": []string{sid}, "history": true}, "secret", "secret cover", "mine")
				if kept == "repository" {
					return // the files of a repository are not in the export of a space in the recycle bin
				}
				item := f.admA.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string)
				check("the recycle bin", f.admA, map[string]any{"items": []string{item}}, "secret", "secret cover")
				check("the recycle bin, the site's", f.root, map[string]any{"items": []string{item}}, "secret", "secret cover", "mine")
			})
		})
	}
}
