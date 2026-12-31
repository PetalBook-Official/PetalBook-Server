package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/connections/conntest"
	"petalbook.app/server/internal/spaces"
)

// Attachments that take longer to arrive than a reader waits for them, and
// attachments that cannot be had, in exports and in moves (Core's docs/api.md,
// "Exports and downloads").

// shortWait makes a reader's wait for a fetch end soon. The test that calls it
// is not parallel: the wait is the whole package's.
func shortWait(t *testing.T) {
	old := space.FetchWait
	space.FetchWait = 50 * time.Millisecond
	t.Cleanup(func() { space.FetchWait = old })
}

type slowFx struct {
	a          *acc
	root       *client
	fake       *s3fake.Server
	sid, base  string
	page       string
	film, pict string // the names of the files
	want       string // the film
}

// slowBucket is a space with a page of a film and a picture, both in a bucket
// that the cache keeps nothing of.
func slowBucket(t *testing.T, a *acc) *slowFx {
	t.Helper()
	fake := s3fake.New()
	t.Cleanup(fake.Close)
	root := a.setup("kazuha", pw)
	root.putSetting("storage.advanced.attachmentCacheMode", "none").want(t, 200, "")
	root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
	root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
	remote := filterRemote(t)
	pushVersions(t, remote, 1)
	f := &slowFx{a: a, root: root, fake: fake, want: film(200 << 10)}
	f.sid = root.do("POST", "/api/spaces", map[string]any{"name": "Films", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
	f.base = "/api/spaces/" + f.sid
	f.page = mkPage(t, root, f.sid, "Watch", "x", nil)
	up, pic := uploadAsset(t, root, f.sid, f.page, "film.mp4", []byte(f.want)), uploadAsset(t, root, f.sid, f.page, "p.png", []byte("\x89PNG\x00picture"))
	f.film, f.pict = up[strings.LastIndex(up, "/")+1:], pic[strings.LastIndex(pic, "/")+1:]
	pg := root.do("GET", f.base+"/pages/"+f.page, nil).want(t, 200, "")
	root.do("PUT", f.base+"/pages/"+f.page, map[string]any{"meta": pg.body["meta"], "body": "[film](" + up + ")\n![p](" + pic + ")\n", "baseRev": pg.body["rev"]}).want(t, 200, "")
	return f
}

// cold empties the cache and sets how the bucket answers.
func (f *slowFx) cold(x conntest.FileFaults) {
	f.a.mgr.AssetCache().DropSpace(f.sid)
	f.fake.FailGets(&x)
}

// export makes an export and gives its row and files: a person's in the format,
// the administration's for "archive".
func (f *slowFx) export(t *testing.T, format string) (map[string]any, map[string]string) {
	t.Helper()
	if format == "archive" {
		id := jobOfExport(f.root.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.sid}}).want(t, 202, ""))
		row := waitExport(t, f.root, id)
		return row, unzipped(t, []byte(f.root.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 200, "").raw))
	}
	id := jobIDOf(f.root.do("POST", f.base+"/exports", map[string]any{"format": format}).want(t, 202, ""))
	row := waitMine(t, f.root, id)
	return row, unzipped(t, []byte(f.root.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "").raw))
}

func fileNamed(files map[string]string, end string) (string, bool) {
	for name, b := range files {
		if strings.HasSuffix(name, end) {
			return b, true
		}
	}
	return "", false
}

var exportFormats = []string{"md", "site", "archive"}

func TestAnExportWaitsForAnAttachmentThatTakesLong(t *testing.T) {
	shortWait(t)
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		f := slowBucket(t, a)
		for _, format := range exportFormats {
			f.cold(conntest.FileFaults{Wait: 400 * time.Millisecond})
			row, files := f.export(t, format)
			if row["state"] != "ready" || len(row["warnings"].([]any)) != 0 {
				t.Errorf("%s: %v", format, row)
			}
			if b, _ := fileNamed(files, f.film); b != f.want {
				t.Errorf("%s: the film has %d bytes of %d", format, len(b), len(f.want))
			}
			if _, ok := fileNamed(files, f.pict); !ok {
				t.Errorf("%s: the picture is missing", format)
			}
		}
	})
}

// slowGit makes the fetches of file contents take a while.
type slowGit struct {
	netSwitch
	mu3  sync.Mutex
	wait time.Duration
}

func (g *slowGit) slow(d time.Duration) { g.mu3.Lock(); g.wait = d; g.mu3.Unlock() }

func (g *slowGit) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	g.mu3.Lock()
	wait := g.wait
	g.mu3.Unlock()
	if sub, _ := gitstore.Subcommand(c.Args); sub == "fetch" && wait > 0 {
		for _, arg := range c.Args {
			if arg == "--stdin" {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return "", "", ctx.Err()
				}
			}
		}
	}
	return g.netSwitch.Run(ctx, c)
}

func TestAMoveToTheServerWaitsForAttachmentsThatTakeLong(t *testing.T) {
	shortWait(t)
	g := &slowGit{}
	o := moveOpts(&moveProbe{})
	hook := o.spaces
	o.spaces = func(s *spaces.Options) { hook(s); s.RemoteRunner = g }
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		defer g.slow(0)
		f, _ := targetFx(t, a, "")
		f.root.putSetting("storage.advanced.attachmentCacheMode", "none").want(t, 200, "")
		sid := mkAtTarget(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		p := addPage(t, f.memB, sid, "One", "x\n")
		var paths []string
		for _, n := range []string{"a.mp4", "b.mp4"} {
			paths = append(paths, f.memB.upload("/api/spaces/"+sid, p, n, []byte(n+film(100<<10))).want(t, 201, "").body["path"].(string))
		}
		a.mgr.AssetCache().DropSpace(sid)
		g.slow(400 * time.Millisecond)
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		for i, n := range []string{"a.mp4", "b.mp4"} {
			if code, _, b := fileGet(f.memB, "/api/spaces/"+sid+"/files/"+strings.TrimPrefix(paths[i], "/")); code != 200 || b != n+film(100<<10) {
				t.Fatalf("%s: %d, %d bytes", n, code, len(b))
			}
		}
		if n := a.mgr.AssetCache().Total(); n != 0 {
			t.Fatalf("%d bytes stay in the cache", n)
		}
	})
}

// A bucket that fails for a moment is asked again; one that goes on failing
// leaves the file out, and the export says so wherever it is seen.
func TestAnExportSaysWhatItCouldNotInclude(t *testing.T) {
	t.Parallel()
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		f := slowBucket(t, a)
		for _, format := range exportFormats {
			// (Two of the bucket client's own tries are one of the export's.)
			f.cold(conntest.FileFaults{Status: 503, Times: 3})
			if row, files := f.export(t, format); row["missing"] != 0.0 || len(row["warnings"].([]any)) != 0 || len(anyList(row["lacks"])) != 0 || row["errorCode"] != "" {
				t.Errorf("%s after a short failure: %v", format, row)
			} else if b, _ := fileNamed(files, f.film); b != f.want {
				t.Errorf("%s after a short failure: the film has %d bytes", format, len(b))
			}
			f.cold(conntest.FileFaults{Status: 503})
			row, files := f.export(t, format)
			if row["state"] != "ready" || row["missing"] != 2.0 || !strings.Contains(strings.Join(anyStrings(row["warnings"]), "\n"), f.film) {
				t.Errorf("%s: %v", format, row)
			}
			// One object a line: the administration's says why, and each line is that in English;
			// a person's lines are only paths.
			lacks := lacksOf(t, row)
			for i, l := range lacks {
				line := row["warnings"].([]any)[i].(string)
				if format != "archive" {
					if l != (export.Lack{}) {
						t.Errorf("%s: lack %d is %+v", format, i, l)
					}
					continue
				}
				if l.Code != export.LackBucket || l.Space == "" || !strings.HasPrefix(l.Path, "assets/") || line != l.Line() {
					t.Errorf("%s: lack %d is %+v, the line %q", format, i, l, line)
				}
			}
			list, ok := fileNamed(files, "/NOT-INCLUDED.txt")
			if format == "archive" && list != export.LackList(lacks, "") {
				t.Errorf("%s: the list is %q", format, list)
			}
			if !ok || !strings.Contains(list, f.film) || !strings.Contains(list, f.pict) || !strings.Contains(list, "未") {
				t.Errorf("%s: the list is %q", format, list)
			}
		}
		// The notices: also of the administration's export, which says nothing of
		// one that is whole.
		var admin, person int
		eventually(t, "the notices", func() bool {
			admin, person = 0, 0
			for _, it := range f.root.do("GET", "/api/notifications?kind=export_ready", nil).want(t, 200, "").body["items"].([]any) {
				p := it.(map[string]any)["payload"].(map[string]any)
				if p["missing"] == 2.0 && p["admin"] == true {
					admin++
				} else if p["missing"] == 2.0 {
					person++
				}
			}
			return admin == 1 && person == 2
		})
	})
}

// Attachments outside the server are not in the export of a space in the
// recycle bin, and it says which those of a bucket are.
func TestTheExportOfARecycledSpaceSaysWhatItLacks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
		f := slowBucket(t, a)
		item := f.root.do("DELETE", "/api/admin/spaces/"+f.sid, nil).want(t, 200, "").body["id"].(string)
		id := jobOfExport(f.root.do("POST", "/api/admin/exports", map[string]any{"items": []string{item}}).want(t, 202, ""))
		row := waitExport(t, f.root, id)
		files := unzipped(t, []byte(f.root.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 200, "").raw))
		list, _ := fileNamed(files, "/NOT-INCLUDED.txt")
		if row["missing"] != 2.0 || len(row["warnings"].([]any)) != 2 || !strings.Contains(list, f.film) || !strings.Contains(list, f.pict) {
			t.Fatalf("%v; the list is %q", row, list)
		}
		lacks := lacksOf(t, row)
		for i, l := range lacks {
			if l.Code != export.LackRecycledBucket || l.Space == "" || !strings.HasPrefix(l.Path, "assets/") || row["warnings"].([]any)[i] != l.Line() {
				t.Fatalf("lack %d is %+v in %v", i, l, row)
			}
		}
		if list != export.LackList(lacks, "") || row["errorCode"] != "" {
			t.Fatalf("%v; the list is %q", row, list)
		}
	})
}

// With a cache that keeps nothing a small export is downloaded directly all the
// same, and one that is too large says so.
func TestADirectExportWithoutACache(t *testing.T) {
	t.Parallel()
	o := bucketOpts()
	o.api = func(o *api.Options) { o.ExportLimits = api.ExportLimits{Bytes: 1 << 20} }
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := slowBucket(t, a)
		for _, q := range []string{"folder=&format=md", "folder=&format=site", "page=" + f.page + "&format=md", "page=" + f.page + "&format=html"} {
			f.cold(conntest.FileFaults{})
			if p := f.root.do("GET", f.base+"/export/plan?"+q, nil).want(t, 200, ""); p.body["mode"] != "stream" {
				t.Errorf("%s: %s", q, p.raw)
			}
			files := unzipped(t, []byte(f.root.do("GET", f.base+"/export?"+q, nil).want(t, 200, "").raw))
			if b, _ := fileNamed(files, f.film); b != f.want {
				t.Errorf("%s: the film has %d bytes", q, len(b))
			}
		}
		pg := f.root.do("GET", f.base+"/pages/"+f.page, nil).want(t, 200, "")
		up := uploadAsset(t, f.root, f.sid, f.page, "long.mp4", []byte("long"+film(2<<20)))
		f.root.do("PUT", f.base+"/pages/"+f.page, map[string]any{"meta": pg.body["meta"], "body": "[long](" + up + ")\n", "baseRev": pg.body["rev"]}).want(t, 200, "")
		r := f.root.do("GET", f.base+"/export?format=md&page="+f.page, nil).want(t, 413, "export_too_large")
		if !strings.Contains(r.raw, "too large") || !strings.Contains(r.raw, "folder of the page") {
			t.Error(r.raw)
		}
	})
}

// anyList is v as a list, empty when it is none.
func anyList(v any) []any {
	l, _ := v.([]any)
	return l
}

// lacksOf are the lacks of an export's row: there is one for each line of its warnings.
func lacksOf(t *testing.T, row map[string]any) []export.Lack {
	t.Helper()
	b, err := json.Marshal(row["lacks"])
	if err != nil {
		t.Fatal(err)
	}
	var out []export.Lack
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != len(anyList(row["warnings"])) {
		t.Fatalf("%d lacks for the warnings of %v", len(out), row)
	}
	return out
}
