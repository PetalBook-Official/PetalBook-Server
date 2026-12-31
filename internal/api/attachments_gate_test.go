package api_test

import (
	"fmt"
	"net/url"
	"path"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// overdueAttachments puts the site's attachments past their last day, with
// nothing asked of the notes.
func overdueAttachments(t *testing.T, a *acc) {
	t.Helper()
	for key, value := range map[string]string{settings.StorageAssetsSeparate: "true", settings.StorageAssetsScope: `"all"`, settings.StorageAssetsGraceDays: "0"} {
		if err := store.PutLayeredFields(t.Context(), a.st.Q(), store.LayeredRow{Layer: string(settings.Site), Key: key, Value: value, Updated: a.clock.Now()}, true, false); err != nil {
			t.Fatal(err)
		}
	}
	settings.Of(a.st).Invalidate()
	if _, err := a.mgr.StoragePolicyChanged(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.clock.Advance(time.Minute)
}

func wantAssetsOverdue(t *testing.T, what string, r result) {
	t.Helper()
	if r.code != 409 || r.body["error"] != "remote_required" || r.body["about"] != "assets" || r.body["reason"] != "overdue" || r.body["deadline"] == nil {
		t.Fatalf("%s: %d %s", what, r.code, r.raw)
	}
}

// Past the last day for an attachment repository, attachments are neither added
// nor replaced, whatever the way in. They are still taken out and brought back,
// and pages are written as before.
func TestOverdueAttachmentsAreRefusedInEveryWayIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		root := f.root
		sid := root.personalSpace()
		base := "/api/spaces/" + sid
		pid := newPage(t, root, sid, "Alpha")["id"].(string)
		kept := uploadAsset(t, root, sid, pid, "kept.png", pngBytes)
		item := dropFile(root, "dropped.png", pngBytes).want(t, 201, "").body
		d := newDevice(t, a, root, "write", sid)
		// A space has attachments once its size is measured.
		for _, id := range []string{sid, f.sid} {
			if _, _, err := a.mgr.Resize(t.Context(), store.AllTenants(), id); err != nil {
				t.Fatal(err)
			}
		}
		overdueAttachments(t, a)

		wantAssetsOverdue(t, "upload", root.upload(base, pid, "new.png", pngBytes))
		wantAssetsOverdue(t, "shared upload", nina.do("POST", f.shared("/assets?name=new.png"), "new bytes", "Content-Type", "application/octet-stream"))
		pages := inboxPages(t, root, sid)
		wantAssetsOverdue(t, "drop to inbox", root.do("POST", "/api/drop/"+item["id"].(string)+"/inbox", nil))
		if inboxPages(t, root, sid) != pages {
			t.Fatal("a refused move to the inbox left a page")
		}
		imp := base + "/import?name=" + url.QueryEscape("notes.zip")
		wantAssetsOverdue(t, "import", root.do("POST", imp, string(zipOf(t, map[string]string{"One.md": "![x](x.png)\n", "x.png": string(pngBytes)})), "Content-Type", "application/octet-stream"))
		if r := root.do("POST", imp, string(zipOf(t, map[string]string{"Two.md": "words\n"})), "Content-Type", "application/octet-stream"); r.code >= 300 {
			t.Fatalf("an import without attachments: %d %s", r.code, r.raw)
		}
		if r := root.do("POST", base+"/import?name=Three.md", "words\n", "Content-Type", "application/octet-stream"); r.code >= 300 {
			t.Fatalf("an import of a page: %d %s", r.code, r.raw)
		}
		ans := d.apply(sid, "change-1", obj{"path": "assets/" + pid + "/dev.png", "content": "bytes"})
		wantAssetsOverdue(t, "device", result{code: ans.code, body: ans.body, raw: string(ans.raw)})

		// Taking one out and bringing it back stay allowed.
		old := "assets/" + pid + "/" + path.Base(kept)
		root.do("POST", base+"/attachments/cleanup", map[string]any{"all": true}).want(t, 200, "")
		root.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{old}}).want(t, 409, "exists") // there is one already
		a.flush(sid)
		d.apply(sid, "change-2", obj{"path": old, "deleted": true, "base": obj{"commit": a.tip(sid), "path": old, "blob": gitstore.BlobID(pngBytes)}}).want(t, 200, "")
		// Bringing one back is not refused for the last day either.
		root.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{"assets/" + pid + "/never.png"}}).want(t, 404, "not_found")

		// The list of spaces says what is not done, and filters by it.
		list := func(query string) map[string]map[string]any {
			out := map[string]map[string]any{}
			for _, it := range root.do("GET", "/api/admin/spaces"+query, nil).want(t, 200, "").body["items"].([]any) {
				x := it.(map[string]any)
				out[x["id"].(string)] = x["storage"].(map[string]any)
			}
			return out
		}
		st := list("")[sid]
		note, _ := st["assetsRemote"].(map[string]any)
		if note == nil || note["overdue"] != true || note["deadline"] == nil || fmt.Sprint(st["missing"]) != "[assets]" {
			t.Fatalf("the space in the list: %v", st)
		}
		for query, has := range map[string]bool{"?missing=assets": true, "?missing=any": true, "?missing=notes": false} {
			if _, ok := list(query)[sid]; ok != has {
				t.Fatalf("%s: listed %v", query, ok)
			}
		}
		root.do("GET", "/api/admin/spaces?missing=all", nil).want(t, 400, "invalid")

		// The pages are written as before.
		newPage(t, root, sid, "Beta")
	})
}
