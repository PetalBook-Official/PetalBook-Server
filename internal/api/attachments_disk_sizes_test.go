package api_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// filesUnder adds up the files below dir as they are on the disk.
func filesUnder(t *testing.T, dir string) (n int64) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			n += fi.Size()
		}
		return nil
	})
	return n
}

// What the answers say of a space with attachments on the disk, and the quotas that
// refuse an upload of them.
func TestTheSizesAndLimitsOfAttachmentsOnTheDisk(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: pubOpts().api, spaces: func(o *spaces.Options) {
		o.AttachmentRetry = []time.Duration{time.Hour} // a wait for a missing file would outlast the test
	}}, func(t *testing.T, a *acc) {
		// The engine lists what was removed by the real clock, and removes nothing of the last week.
		a.clock.Advance(time.Since(a.clock.Now()) - 8*24*time.Hour)
		root := a.setup("kazuha", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Films"}).want(t, 201, "").body["id"].(string)
		base := spacePath(sid)
		pid := newPage(t, root, sid, "Watch")["id"].(string)
		data := []byte(film(filmSize))
		up := root.upload(base, pid, "film.mp4", data).want(t, 201, "").body["path"].(string)
		small := root.upload(base, pid, "a.png", []byte("AAA")).want(t, 201, "").body["path"].(string)
		disk := filepath.Join(a.mgr.DataDir(), "attachments", sid)
		if n := filesUnder(t, disk); n != int64(len(data))+3 {
			t.Fatalf("%d on the disk", n)
		}

		// The sizes of the space in the administration, and the usage of its owner.
		check := func(step string, attached, removed int64) {
			t.Helper()
			n, _, err := a.mgr.Resize(context.Background(), store.AllTenants(), sid)
			if err != nil {
				t.Fatal(err)
			}
			var item map[string]any
			var all float64
			for _, it := range root.do("GET", "/api/admin/spaces", nil).want(t, 200, "").body["items"].([]any) {
				s := it.(map[string]any)
				if s["id"] == sid {
					item = s
				}
				if s["counted"] == true && s["sizeBytes"] != nil && s["personal"] == false {
					all += s["sizeBytes"].(float64)
				}
			}
			st := item["storage"].(map[string]any)
			if item["sizeBytes"] != float64(n) || st["cloneBytes"] != float64(n-attached) || st["assets"] != "disk" || st["removedBytes"] != float64(removed) {
				t.Fatalf("%s: %d: %v %v", step, n, item["sizeBytes"], st)
			}
			use := root.do("GET", "/api/account/usage", nil).want(t, 200, "").body["bytes"].(map[string]any)
			u, err := store.GetUsage(context.Background(), a.st.Q(), store.UsageTenant, store.DefaultTenantID)
			if err != nil || use["used"].(float64) != float64(u.Bytes) || use["assets"].(float64) != float64(u.Assets) || u.Assets != attached || use["used"].(float64) < all {
				t.Fatalf("%s: %v, the tenant %+v, the spaces %v, %v", step, use, u, all, err)
			}
		}
		check("uploaded", int64(len(data))+3, 0)
		a.clock.Advance(8 * 24 * time.Hour)
		if got := root.do("POST", base+"/attachments/cleanup", map[string]any{"paths": []string{strings.TrimPrefix(up, "/")}}).want(t, 200, ""); len(got.body["removed"].([]any)) != 1 {
			t.Fatal(got.raw)
		}
		check("removed", 3, int64(len(data)))

		// A full quota refuses before a byte is written.
		used := root.do("GET", "/api/account/usage", nil).want(t, 200, "").body["bytes"].(map[string]any)["used"].(float64)
		root.putSetting("quota.bytesPerPerson", int64(used)+100).want(t, 200, "")
		before := filesUnder(t, filepath.Join(a.mgr.DataDir(), "attachments"))
		root.upload(base, pid, "big.png", make([]byte, 200)).want(t, 507, "quota_exceeded")
		if after := filesUnder(t, filepath.Join(a.mgr.DataDir(), "attachments")); after != before {
			t.Fatalf("%d bytes were written", after-before)
		}
		root.upload(base, pid, "small.png", make([]byte, 50)).want(t, 201, "")
		// Bringing a removed file back asks as an upload does. Who manages the space is told
		// what the removed ones still take.
		removed := func() any {
			for _, it := range root.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if s := it.(map[string]any); s["id"] == sid {
					return s["storage"].(map[string]any)["removedBytes"]
				}
			}
			return "no space"
		}
		back := map[string]any{"paths": []string{strings.TrimPrefix(up, "/")}}
		root.do("POST", base+"/attachments/restore", back).want(t, 507, "quota_exceeded")
		if got := removed(); got != float64(len(data)) {
			t.Fatalf("removedBytes %v", got)
		}
		root.putSetting("quota.bytesPerPerson", nil).want(t, 200, "")
		root.do("POST", base+"/attachments/restore", back).want(t, 200, "")
		if got := removed(); got != nil {
			t.Fatalf("removedBytes %v once it is back", got)
		}

		// A person's export of the pages does not wait for a file that is missing.
		pg := root.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		root.do("PUT", base+"/pages/"+pid, map[string]any{"meta": pg.body["meta"], "body": "[a](" + small + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
		at, err := store.AttachmentAt(context.Background(), a.st.Q(), sid, strings.TrimPrefix(strings.TrimPrefix(small, "/"), "assets/"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(disk, at.Object)); err != nil {
			t.Fatal(err)
		}
		job := root.do("POST", base+"/exports", map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if row := waitMyExport(t, root, job); row["state"] != "ready" || row["missing"] != float64(1) {
			t.Fatal(row)
		}
	})
}
