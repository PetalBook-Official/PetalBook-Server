package api_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Attachments on the server's disk through the API: every way to read them, a device,
// a file that is missing and a disk that is full.
func TestAttachmentsOnTheDiskThroughTheAPI(t *testing.T) {
	t.Parallel()
	var free atomic.Uint64
	free.Store(1 << 40)
	eachAccounts(t, accOpts{api: pubOpts().api, spaces: func(o *spaces.Options) {
		o.NewSpacesOnDisk = true
		o.AttachmentRetry = []time.Duration{time.Millisecond}
		o.DiskUsage = func(string) (uint64, uint64, bool) { return 1 << 41, free.Load(), true }
	}}, func(t *testing.T, a *acc) {
		free.Store(1 << 40)
		root := a.setup("kazuha", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Films"}).want(t, 201, "").body["id"].(string)
		base := spacePath(sid)
		pid := newPage(t, root, sid, "Watch")["id"].(string)
		want := film(filmSize)
		up := root.upload(base, pid, "film.mp4", []byte(want)).want(t, 201, "").body["path"].(string)
		pg := root.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		root.do("PUT", base+"/pages/"+pid, map[string]any{"meta": pg.body["meta"], "body": "[film](" + up + ")", "baseRev": pg.body["rev"]}).want(t, 200, "")
		path := base + "/files/" + strings.TrimPrefix(up, "/")
		_, h, _ := fileGet(root, path)
		tag := h.Get("ETag")
		none := func() int { return 0 }
		passes(t, a, root, path, tag, want, none)

		goPublic(t, root, sid, "films", nil)
		pub := publishPage(t, a, root, sid, pid, "")["url"].(string)
		visitor := a.newClient("203.0.113.9")
		_, _, page := fileGet(visitor, pub[strings.Index(pub, "/p/"):])
		end := strings.Index(page, `.mp4"`)
		if end < 0 {
			t.Fatalf("no link to the film in %s", page)
		}
		href := page[strings.LastIndex(page[:end], `"`)+1 : end+4]
		if !strings.HasPrefix(href, "/") {
			href = "/p/films/" + strings.TrimLeft(href, "./")
		}
		passes(t, a, visitor, href, tag, want, none)

		link, key := linkOf(t, root.do("PUT", base+"/pages/"+pid+"/sharing", pageGeneral("anyone")).want(t, 200, ""))
		guest := a.newClient("203.0.113.10")
		guest.openLink(link, key).want(t, 200, "")
		shared := sharedPath(sid, pid, "/files"+up)
		passes(t, a, guest, shared, tag, want, none)

		// A device sends one, and takes both.
		d := newDevice(t, a, root, "write", sid)
		at := "assets/" + pid + "/photo.jpg"
		send := obj{"path": at, "sha256": d.stage("photo")}
		d.apply(sid, "chg-1", send).want(t, 200, "")
		if code, _, b := fileGet(root, base+"/files/"+at); code != 200 || b != "photo" {
			t.Fatalf("what the device sent: %d %q", code, b)
		}
		below := func(p string) string { return strings.TrimPrefix(strings.TrimPrefix(p, "/"), "assets/") }
		take := func(paths ...string) (names []string) {
			t.Helper()
			r := d.ask("POST", "/api/app/spaces/"+sid+"/files", obj{"paths": paths}).want(t, 200, "")
			for tr := tar.NewReader(bytes.NewReader(r.raw)); ; {
				f, err := tr.Next()
				if errors.Is(err, io.EOF) {
					return names
				} else if err != nil {
					t.Fatal(err)
				}
				names = append(names, f.Name)
			}
		}
		if got := take(below(up), below(at)); len(got) != 2 {
			t.Fatalf("%q", got)
		}

		// The file is missing: 503 for everybody, never "there is none", and the device
		// still gets the others.
		file := func(p string) string {
			t.Helper()
			r, err := store.AttachmentAt(t.Context(), a.st.Q(), sid, below(p))
			if err != nil {
				t.Fatal(err)
			}
			return filepath.Join(a.mgr.DataDir(), "attachments", sid, r.Object)
		}
		if err := os.Remove(file(at)); err != nil {
			t.Fatal(err)
		}
		if got := take(below(up), below(at)); len(got) != 1 || got[0] != below(up) {
			t.Fatalf("%q", got)
		}
		if r := d.ask("POST", "/api/app/spaces/"+sid+"/files", obj{"paths": []string{below(at)}}); r.code != http.StatusServiceUnavailable {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		away := file(up)
		if err := os.Rename(away, away+".away"); err != nil {
			t.Fatal(err)
		}
		for name, c := range map[string]*client{path: root, href: visitor, shared: guest} {
			if code, h, body := fileGet(c, name); code != http.StatusServiceUnavailable || h.Get("Cache-Control") != "no-store" || strings.Contains(body, a.mgr.DataDir()) {
				t.Errorf("%s: %d %v %q", name, code, h, body)
			}
		}
		if err := os.Rename(away+".away", away); err != nil {
			t.Fatal(err)
		}
		passes(t, a, visitor, href, tag, want, none)
		if n, _ := a.mgr.LostAttachments(); n != 2 {
			t.Errorf("%d are counted as missing", n)
		}
		// The device sends it again under another change, and it is back.
		d.apply(sid, "chg-2", send).want(t, 200, "")
		if code, _, b := fileGet(root, base+"/files/"+at); code != 200 || b != "photo" {
			t.Fatalf("sent again: %d %q", code, b)
		}

		// No room: 507, and what is there is still served.
		free.Store(0)
		root.upload(base, pid, "more.png", []byte("more")).want(t, http.StatusInsufficientStorage, "insufficient_storage")
		passes(t, a, root, path, tag, want, none)
		free.Store(1 << 40)

		// The export of the pages holds them, and says so when one is missing.
		for _, lost := range []bool{false, true} {
			if lost {
				if err := os.Remove(file(up)); err != nil {
					t.Fatal(err)
				}
			}
			job := root.do("POST", base+"/exports", map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
			row := waitMyExport(t, root, job)
			found := false
			for _, b := range unzipped(t, []byte(root.do("GET", "/api/exports/"+job+"/download", nil).want(t, 200, "").raw)) {
				found = found || b == want
			}
			if row["state"] != "ready" || found == lost || (row["missing"] != float64(0)) != lost {
				t.Errorf("lost %v: %v, the film is in it: %v", lost, row, found)
			}
		}
	})
}
