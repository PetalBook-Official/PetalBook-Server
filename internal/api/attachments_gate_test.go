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

// wantNothingTold is the storage policy's refusal as who is in from outside reads it.
func wantNothingTold(t *testing.T, what string, r result) {
	t.Helper()
	for key := range r.body {
		if key != "error" && key != "message" && key != "requestId" {
			t.Fatalf("%s: %s is told: %s", what, key, r.raw)
		}
	}
	if r.code != 409 || r.body["error"] != "remote_required" || r.body["message"] != "Nothing can be added or saved here at the moment." {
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
		wantNothingTold(t, "shared upload", nina.do("POST", f.shared("/assets?name=new.png"), "new bytes", "Content-Type", "application/octet-stream"))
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

		// The space itself says it too, and nothing of the notes, which are asked nothing.
		for _, it := range root.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
			x := it.(map[string]any)
			if x["id"] != sid {
				continue
			}
			storage := x["storage"].(map[string]any)
			of, _ := storage["assetsRemote"].(map[string]any)
			if _, has := storage["remote"]; !has || storage["remote"] != nil || of == nil || of["overdue"] != true || of["deadline"] == nil || of["required"] != "any" {
				t.Fatalf("the space: %v", storage)
			}
		}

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

// Past the last day for the notes' repository a space is read only, except that
// attachments are still taken out and brought back, and a person's preferences,
// which are in their own space, are still kept.
func TestAnOverdueSpaceStillGivesUpItsAttachmentsAndKeepsPreferences(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		// The engine removes nothing of the last week by the real clock.
		a.clock.Advance(time.Since(a.clock.Now()) - 8*24*time.Hour)
		root := a.setup("kazuha", pw)
		// A space made now keeps its attachments on the server's disk.
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Films"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := newPage(t, root, sid, "Alpha")["id"].(string)
		kept := "assets/" + pid + "/" + path.Base(uploadAsset(t, root, sid, pid, "kept.png", pngBytes))
		gone := "assets/" + pid + "/" + path.Base(uploadAsset(t, root, sid, pid, "gone.png", pngBytes))
		d := newDevice(t, a, root, "write", sid)
		a.flush(sid)
		for key, value := range map[string]string{settings.StorageRemotesScope: `"all"`, settings.StorageRemotesGraceDays: "0"} {
			if err := store.PutLayeredFields(t.Context(), a.st.Q(), store.LayeredRow{Layer: string(settings.Site), Key: key, Value: value, Updated: a.clock.Now()}, true, false); err != nil {
				t.Fatal(err)
			}
		}
		settings.Of(a.st).Invalidate()
		if _, err := a.mgr.StoragePolicyChanged(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(time.Minute)

		refused := func(what string, r result) {
			t.Helper()
			if r.code != 409 || r.body["error"] != "remote_required" || r.body["reason"] != "overdue" || r.body["about"] != nil {
				t.Fatalf("%s: %d %s", what, r.code, r.raw)
			}
		}
		refused("a new page", root.do("POST", base+"/pages", map[string]any{"title": "Beta"}))
		refused("an upload", root.upload(base, pid, "new.png", pngBytes))
		ans := d.apply(sid, "change-1", obj{"path": "assets/" + pid + "/dev.png", "content": "bytes"})
		refused("a device's new file", result{code: ans.code, body: ans.body, raw: string(ans.raw)})

		// A device's change that only takes attachments out is let through.
		d.apply(sid, "change-2", obj{"path": gone, "deleted": true, "base": obj{"commit": a.tip(sid), "path": gone, "blob": gitstore.BlobID(pngBytes)}}).want(t, 200, "")
		c := root.do("POST", base+"/attachments/cleanup", map[string]any{"paths": []string{kept}}).want(t, 200, "")
		if removed, _ := c.body["removed"].([]any); len(removed) != 1 {
			t.Fatalf("cleanup: %s", c.raw)
		}
		root.do("POST", base+"/attachments/restore", map[string]any{"paths": []string{kept}}).want(t, 200, "")

		r := root.do("PATCH", "/api/prefs", map[string]any{"set": map[string]any{"theme": "dark"}}).want(t, 200, "")
		if r.body["personal"] != true {
			t.Fatalf("the preferences: %s", r.raw)
		}
	})
}

// Who has a space only by its link is told nothing of what the storage policy asks of
// it, for its pages or for its attachments.
func TestALinkTellsNothingOfWhatIsAskedOfTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		stranger := a.addUser("stranger", pw, "member")
		nina.do("POST", f.shared("/assets?name=kept.png"), string(pngBytes), "Content-Type", "application/octet-stream").want(t, 201, "")
		if _, _, err := a.mgr.Resize(t.Context(), store.AllTenants(), f.sid); err != nil {
			t.Fatal(err)
		}
		link, key := f.openByLink(t, "edit")
		stranger.openLink(link, key).want(t, 200, "")
		a.level(t, "all")
		overdueAttachments(t, a)
		member := theSpace(t, f.mem.do("GET", "/api/spaces/"+f.sid, nil))["storage"].(map[string]any)
		if member["remote"] == nil || member["assetsRemote"] == nil {
			t.Fatalf("a member is told both: %v", member)
		}
		sp := theSpace(t, stranger.do("GET", "/api/spaces/"+f.sid, nil))
		st, ok := sp["storage"].(map[string]any)
		if !ok || st["remote"] != nil || st["assetsRemote"] != nil {
			t.Fatalf("by the link: %v", sp["storage"])
		}

		// Their writes are refused without a word of why; a member is told.
		base := "/api/spaces/" + f.sid
		octet := []string{"Content-Type", "application/octet-stream"}
		page := map[string]any{"meta": map[string]any{"title": "New"}, "body": "x\n"}
		wantNothingTold(t, "by the link, an upload", stranger.do("POST", base+"/pages/"+f.id+"/assets?name=new.png", "new bytes", octet...))
		wantNothingTold(t, "by the invitation, an upload", nina.do("POST", f.shared("/assets?name=new.png"), "new bytes", octet...))
		wantAssetsOverdue(t, "a member's upload", f.mem.do("POST", base+"/pages/"+f.id+"/assets?name=new.png", "new bytes", octet...))
		shared := nina.do("GET", f.shared(""), nil).want(t, 200, "")
		askRepositories(t, a, "all", 0)
		a.clock.Advance(time.Minute)
		wantNothingTold(t, "by the link, a new page", stranger.do("POST", base+"/pages", page))
		wantNothingTold(t, "by the invitation, a save", nina.do("PUT", f.shared(""), edited(shared, "more\n")))
		r := f.mem.do("POST", base+"/pages", page)
		if r.code != 409 || r.body["error"] != "remote_required" || r.body["reason"] == nil || r.body["require"] == nil {
			t.Fatalf("a member's new page: %d %s", r.code, r.raw)
		}
	})
}
