package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"petalbook.app/server/internal/store/storetest"
)

func TestCreateContents(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, backend)
			out := filepath.Join(t.TempDir(), "site.zip")
			m, err := Create(context.Background(), s.options(out))
			if err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(out)
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("output: %v %v", fi, err)
			}
			zr, byName := readZip(t, out)
			if zr.File[0].Name != HeaderName || zr.File[len(zr.File)-1].Name != ManifestName {
				t.Fatalf("first %s, last %s", zr.File[0].Name, zr.File[len(zr.File)-1].Name)
			}
			var hdr Header
			zipJSON(t, byName[HeaderName], &hdr)
			if hdr.Format != 1 || hdr.DB != backend || hdr.Mode != "live" || hdr.Baseline == "" {
				t.Errorf("header %+v", hdr)
			}
			var man Manifest
			zipJSON(t, byName[ManifestName], &man)
			if len(man.Entries) != len(zr.File)-1 {
				t.Errorf("%d entries in the manifest, %d files in the zip", len(man.Entries), len(zr.File))
			}
			for _, want := range []string{"db/users.rows", "db/spaces.rows", "files/secret.key", "files/drop/D1", "files/known_hosts/S1", "files/lost-git/L1/HEAD",
				"spaces/S1/loose", "spaces/S1/git/config", "recycle/R1/loose", "spaces/S2/index.db"} {
				if byName[want] == nil {
					t.Errorf("no entry %s", want)
				}
			}
			for name := range byName {
				for _, bad := range []string{"published", "exports", "spaces/S4", "spaces/S3", "pending.journal", "petalbook.db", "cache/"} {
					if strings.Contains(name, bad) {
						t.Errorf("entry %s should not be there", name)
					}
				}
			}
			if f := byName["files/secret.key"]; f != nil && f.Mode().Perm() != 0o600 {
				t.Errorf("secret.key mode %v", f.Mode())
			}
			if man.Key.Source != "file" || len(man.Key.Fingerprint) != 32 {
				t.Errorf("key %+v", man.Key)
			}
			if len(man.Repos) != 2 {
				t.Fatalf("repos %+v", man.Repos)
			}
			for _, r := range man.Repos {
				if r.HeadOID != s.heads[r.ID] {
					t.Errorf("%s: HEAD %s, want %s", r.ID, r.HeadOID, s.heads[r.ID])
				}
			}
			if len(man.Evicted) != 1 || man.Evicted[0] != "S2" || len(man.Referenced) != 1 || man.Referenced[0] != "S3" {
				t.Errorf("evicted %v, referenced %v", man.Evicted, man.Referenced)
			}
			if len(man.Missing) != 1 || !strings.Contains(man.Missing[0], "S4") {
				t.Errorf("missing %v", man.Missing)
			}
			if m.Totals.Rows == 0 || len(m.Tables) < 90 {
				t.Errorf("totals %+v, %d tables", m.Totals, len(m.Tables))
			}
		})
	}
}

func TestCreateOutputRules(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	dir := t.TempDir()
	out := filepath.Join(dir, "site.zip")
	if _, err := Create(context.Background(), s.options(out)); err != nil {
		t.Fatal(err)
	}
	// An existing file is refused, and left alone, unless --force.
	before, _ := os.ReadFile(out)
	if _, err := Create(context.Background(), s.options(out)); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("existing file: %v", err)
	}
	if after, _ := os.ReadFile(out); !bytes.Equal(before, after) {
		t.Error("the existing file changed")
	}
	o := s.options(out)
	o.Force = true
	if _, err := Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	// A directory gets a file named for the time.
	o = s.options(dir)
	if _, err := Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	var named int
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "petalbook-backup-") && strings.HasSuffix(e.Name(), ".zip") {
			named++
		}
		if strings.Contains(e.Name(), "partial") {
			t.Errorf("a partial file is left: %s", e.Name())
		}
	}
	if named != 1 {
		t.Errorf("%d generated names in %v", named, ents)
	}
}

// failAfter fails a write once n bytes have gone through.
type failAfter struct {
	w io.Writer
	n int
}

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("disk full (injected)")
	}
	if len(p) > f.n {
		p = p[:f.n]
		n, _ := f.w.Write(p)
		f.n -= n
		return n, errors.New("disk full (injected)")
	}
	n, err := f.w.Write(p)
	f.n -= n
	return n, err
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	good := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(good)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(good)
	if err != nil {
		t.Fatal(err)
	}
	// Failures at the start, in the middle, and in the last bytes (the central directory).
	for _, after := range []int{0, 200, 20000, int(fi.Size()) / 2, int(fi.Size()) - 40} {
		dir := t.TempDir()
		o := s.options(filepath.Join(dir, "site.zip"))
		o.WrapOutput = func(w io.Writer) io.Writer { return &failAfter{w: w, n: after} }
		if _, err := Create(context.Background(), o); err == nil {
			t.Fatalf("a write failure after %d bytes was not reported", after)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 0 {
			t.Errorf("after a failure at %d: %v left", after, ents)
		}
	}
}

func TestCreateCancelledLeavesNothing(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	for _, phase := range []string{"before", "after the database"} {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		o := s.options(filepath.Join(dir, "site.zip"))
		if phase == "before" {
			cancel()
		} else {
			o.AfterDump = cancel
		}
		_, err := Create(ctx, o)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", phase, err)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 0 {
			t.Errorf("%s: %v left", phase, ents)
		}
	}
}

func TestCreateRefusesWhatIsNotADataDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// No database: nothing is made, not even the file.
	_, err := Create(context.Background(), CreateOptions{Data: dir, Out: filepath.Join(t.TempDir(), "x.zip"), Fast: true})
	if err == nil {
		t.Fatal("a directory without a database was backed up")
	}
	if _, err := os.Stat(filepath.Join(dir, "petalbook.db")); err == nil {
		t.Error("Create made a database")
	}
	if _, err := os.Stat(filepath.Join(dir, "secret.key")); err == nil {
		t.Error("Create made a key")
	}
	if _, err := Create(context.Background(), CreateOptions{Data: filepath.Join(dir, "missing"), Out: "-"}); err == nil {
		t.Error("a missing directory was backed up")
	}
}

// A big pack streams through a fixed buffer: the heap does not grow with it.
func TestCopyBigFileKeepsHeapFlat(t *testing.T) {
	if testing.Short() {
		t.Skip("copies 64 MiB")
	}
	f := filepath.Join(t.TempDir(), "pack")
	fh, err := os.Create(f)
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	for i := 0; i < 64; i++ {
		fh.Write(chunk)
	}
	fh.Close()
	z := newZipOut(io.Discard, testNow())
	cp := testCopier()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var peak uint64
	if err := z.put("pack", methodStore, 0o644, func(w io.Writer) error {
		src, err := os.Open(f)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = cp.copy(&peakWriter{w: w, peak: &peak}, src)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if grew := int64(after.HeapInuse) - int64(before.HeapInuse); grew > 32<<20 || int64(peak) > int64(before.HeapInuse)+32<<20 {
		t.Errorf("heap grew by %d MiB (peak %d MiB) copying 64 MiB", grew>>20, peak>>20)
	}
}

type peakWriter struct {
	w    io.Writer
	peak *uint64
	n    int
}

func (p *peakWriter) Write(b []byte) (int, error) {
	if p.n++; p.n%8 == 0 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.HeapInuse > *p.peak {
			*p.peak = m.HeapInuse
		}
	}
	return p.w.Write(b)
}

func jsonUnmarshal(d []byte, v any) error { return json.Unmarshal(d, v) }
func jsonMarshal(v any) []byte            { b, _ := json.MarshalIndent(v, "", " "); return b }
