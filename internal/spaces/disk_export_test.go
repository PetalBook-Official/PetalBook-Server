package spaces

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// An export holds the files of today from the server's disk, from the recycle bin too,
// with the unsaved files of others left out, and lists one that is missing without
// waiting for it.
func TestTheExportOfASpaceHoldsItsFilesOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		// A wait for a missing file would outlast the test.
		f := newDiskFixture(t, st, func(o *Options) { o.AttachmentRetry = []time.Duration{time.Hour} })
		at := map[string]string{}
		for _, name := range []string{"saved", "secret", "nobodys", "gone", "removed"} {
			at[name] = f.put(name+".png", name)
		}
		pg, err := f.h.Space.Get(f.page)
		if err != nil {
			t.Fatal(err)
		}
		if pg, err = f.h.Space.Save(space.Author{}, f.page, pg.Rev, pg.Meta, "![x](/"+at["saved"]+")\n"); err != nil {
			t.Fatal(err)
		}
		d := store.Draft{SpaceID: f.in.ID, PageID: f.page, UserID: f.user.ID, BaseRev: pg.Rev, Meta: `{"title":"x"}`,
			Body: "![x](/" + at["saved"] + ") ![x](/" + at["secret"] + ")\n", Updated: f.clk.Now()}
		if _, err := store.PutDraft(ctx, st.Q(), d, "", time.Minute, time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f.fileOf(at["gone"])); err != nil {
			t.Fatal(err)
		}
		f.remove(at["removed"])
		src := store.ExportSource{Space: f.in.ID, SpaceID: f.in.ID, Name: "Notes"}
		check := func(what string, files map[string]string, res store.ExportResult, mine bool) {
			t.Helper()
			secret := ""
			if mine {
				secret = "secret"
			}
			if files[at["saved"]] != "saved" || files[at["nobodys"]] != "nobodys" || files[at["secret"]] != secret {
				t.Fatalf("%s: %q", what, files)
			}
			if _, there := files[at["removed"]]; there {
				t.Fatalf("%s: a removed file", what)
			}
			list := files[export.MissingFile]
			if res.Missing != 1 || !strings.Contains(list, at["gone"]) || strings.Contains(list, at["saved"]) {
				t.Fatalf("%s: %d\n%s", what, res.Missing, list)
			}
		}
		for _, history := range []bool{false, true} {
			files, res := exportedWith(t, f.m, st, "somebody else", src, history)
			check(fmt.Sprintf("open, history %v", history), files, res, false)
			if (files["history.bundle"] != "") != history {
				t.Fatalf("history %v", history)
			}
		}
		files, res := exported(t, f.m, st, f.user.ID, src)
		check("the maker's own", files, res, true)

		f.h.Release()
		it, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{By: f.user.ID, ByName: "kazuha"})
		if err != nil {
			t.Fatal(err)
		}
		src = store.ExportSource{Item: it.ID, SpaceID: f.in.ID, Name: "Notes"}
		for _, history := range []bool{false, true} {
			files, res = exportedWith(t, f.m, st, "somebody else", src, history)
			check(fmt.Sprintf("recycled, history %v", history), files, res, false)
		}
		// Without the text the files are still on the server.
		if err := os.RemoveAll(f.m.RecycleDir(it.ID) + "/space"); err != nil {
			t.Fatal(err)
		}
		files, _ = exported(t, f.m, st, "somebody else", src)
		if files[at["saved"]] != "" || files[at["nobodys"]] != "nobodys" || files[at["secret"]] != "" {
			// Named by the other's unsaved text, and no commit says it was saved.
			t.Fatalf("no clone: %q", files)
		}
	})
}

// exportedWith is exported, with or without the history.
func exportedWith(t *testing.T, m *Manager, st *store.Store, by string, src store.ExportSource, history bool) (map[string]string, store.ExportResult) {
	t.Helper()
	j, err := m.StartExport(ctx, ExportRequest{TenantID: store.DefaultTenantID, By: by, ByName: by, Sources: []store.ExportSource{src}, History: history})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.runner().WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
	if err != nil || got.State != store.JobDone {
		t.Fatalf("%+v %v", got, err)
	}
	zr, err := zip.OpenReader(m.ExportPath(got))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	files := map[string]string{}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		_, rel, _ := strings.Cut(zf.Name, "/")
		if _, twice := files[rel]; twice {
			t.Fatalf("%s is in the archive twice", rel)
		}
		files[rel] = string(b)
	}
	return files, store.ExportResultOf(got)
}

// 20,000 files: an export takes a row and an entry of the archive's list each, and
// never a file in memory.
func TestTheExportOfManyFilesKeepsLittleInMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("makes 20,000 files")
	}
	st := storetest.Open(t, "sqlite") // the memory is the same for both
	f := newDiskFixture(t, st)
	f.put("first.png", "AAA")
	const n, size = 20000, 4 << 10
	data := make([]byte, size)
	var files []store.Attachment
	for i := range n {
		a := store.Attachment{Object: fmt.Sprintf("%032x", i+1), Path: fmt.Sprintf("%s/a picture %05d.png", f.page, i), Bytes: size, BlobID: fmt.Sprintf("%040x", i), SHA256: "x"}
		if err := os.WriteFile(f.dir+"/attachments/"+f.in.ID+"/"+a.Object, data, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, a)
	}
	if err := store.WriteAttachments(ctx, st.Q(), f.in.ID, store.AttachmentsDisk, files, f.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinishAttachments(ctx, st.Q(), f.in.ID, store.AttachmentsDisk, files, nil, f.clk.Now()); err != nil {
		t.Fatal(err)
	}
	files = nil
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	heap := func() int64 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc)
	}
	runtime.GC()
	before, most, stop := heap(), int64(0), make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				most = max(most, heap())
			}
		}
	}()
	j, err := f.m.StartExport(ctx, ExportRequest{TenantID: store.DefaultTenantID, By: f.user.ID, ByName: "kazuha", Sources: []store.ExportSource{{Space: f.in.ID, SpaceID: f.in.ID, Name: "Notes"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.runner().WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-sampled
	got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
	if err != nil || got.State != store.JobDone {
		t.Fatalf("%+v %v", got, err)
	}
	zr, err := zip.OpenReader(f.m.ExportPath(got))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	held := 0
	for _, zf := range zr.File {
		if strings.Contains(zf.Name, "/assets/") {
			held++
		}
	}
	took := most - before
	t.Logf("%d files of %d MiB in all: the heap grew by %d KiB at most", held, n*size>>20, took>>10)
	if held != n+1 || took > 40<<20 {
		t.Fatalf("%d files, %d bytes", held, took)
	}
}
