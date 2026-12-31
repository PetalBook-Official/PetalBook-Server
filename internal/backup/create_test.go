package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"petalbook.app/server/internal/secret"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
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
			for _, want := range []string{"db/users.rows", "db/spaces.rows", "files/secret.key", "files/drop/D1", "files/reports/" + reportFile, "files/avatars/users/U1.png", "files/avatars/tenants/T1.webp", "files/known_hosts/S1", "files/lost-git/L1/HEAD",
				"spaces/S1/loose", "spaces/S1/git/config", "recycle/R1/loose", "spaces/S2/index.db"} {
				if byName[want] == nil {
					t.Errorf("no entry %s", want)
				}
			}
			for name := range byName {
				for _, bad := range []string{"published", "exports", "spaces/S4", "spaces/S3", "pending.journal", "petalbook.db", "cache/", "ip-places", "device-blobs", "ffffffffffffffff"} {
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
			// S4 has no clone and no state; R2 is a space of the bin whose directory is not there (R3 holds none).
			if len(man.Missing) != 2 || !strings.Contains(strings.Join(man.Missing, "|"), "S4") || !strings.Contains(strings.Join(man.Missing, "|"), "R2") {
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
	// An existing file is refused, and left alone, unless --overwrite.
	before, _ := os.ReadFile(out)
	if _, err := Create(context.Background(), s.options(out)); err == nil || !strings.Contains(err.Error(), "--overwrite") {
		t.Fatalf("existing file: %v", err)
	}
	if after, _ := os.ReadFile(out); !bytes.Equal(before, after) {
		t.Error("the existing file changed")
	}
	o := s.options(out)
	o.Overwrite = true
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

// failAtEnd fails the write that holds the last record of a zip file.
type failAtEnd struct{ w io.Writer }

func (f failAtEnd) Write(p []byte) (int, error) {
	if i := bytes.LastIndex(p, []byte("PK\x05\x06")); i >= 0 {
		n, _ := f.w.Write(p[:i])
		return n, errors.New("disk full (injected)")
	}
	return f.w.Write(p)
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
	// Failures at the start, in the middle, and at the record that ends the file (-1): two backups of one site
	// differ by some bytes, so no number of bytes says where that is.
	for _, after := range []int{0, 200, 20000, int(fi.Size()) / 2, -1} {
		dir := t.TempDir()
		o := s.options(filepath.Join(dir, "site.zip"))
		o.WrapOutput = func(w io.Writer) io.Writer {
			if after < 0 {
				return failAtEnd{w}
			}
			return &failAfter{w: w, n: after}
		}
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

// moveSpace is a repoHooks that moves space S1 as the first repository is copied.
func moveSpace(t *testing.T, s *site, how string) *repoHooks {
	var once sync.Once
	return &repoHooks{afterRefs: func() {
		once.Do(func() {
			work := filepath.Join(s.data, "spaces", "S1")
			switch how {
			case "to the bin":
				to := filepath.Join(s.data, "recycle", "RNEW")
				os.MkdirAll(to, 0o755)
				if err := os.Rename(work, filepath.Join(to, "space")); err != nil {
					t.Error(err)
				}
			case "evicted":
				os.MkdirAll(filepath.Join(s.data, "cache", "S1"), 0o755)
				idx := filepath.Join(s.data, "cache", "S1", "index.db")
				data, _ := os.ReadFile(filepath.Join(s.data, "cache", "S2", "index.db"))
				if err := os.WriteFile(idx, data, 0o600); err != nil {
					t.Error(err)
				}
				if err := os.RemoveAll(work); err != nil {
					t.Error(err)
				}
			default:
				if err := os.RemoveAll(work); err != nil {
					t.Error(err)
				}
			}
		})
	}}
}

// A space that is moved away while its repository is copied is found where it
// went, or is reported as missing: the backup never holds a repository without its objects.
func TestCreateSpaceMovedWhileCopied(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"to the bin", "evicted", "removed"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, "sqlite")
			file := filepath.Join(t.TempDir(), "site.zip")
			o := s.options(file)
			o.repoHooks = moveSpace(t, s, how)
			m, err := Create(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			var got *RepoInfo
			for _, r := range m.Repos {
				if r.ID == "S1" || r.HeadOID == s.heads["S1"] {
					got = r
				}
			}
			joined := strings.Join(m.Missing, "|")
			switch how {
			case "to the bin":
				if got == nil || got.Kind != "clone" || got.ID != "S1" {
					t.Errorf("not stored as the space: %+v", m.Repos)
				}
			case "evicted":
				if got != nil || len(m.Evicted) != 2 {
					t.Errorf("evicted %v repos %+v", m.Evicted, m.Repos)
				}
			default:
				if got != nil || !strings.Contains(joined, "S1") {
					t.Errorf("repo %+v missing %v", got, m.Missing)
				}
			}
			if _, err := Verify(context.Background(), file); err != nil {
				t.Fatalf("verify: %v", err)
			}
			data := filepath.Join(t.TempDir(), "d")
			if _, err := Restore(context.Background(), file, RestoreOptions{Data: data}); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if how == "to the bin" {
				// The database says the space lives at spaces/S1: it is there, with its content.
				dir := filepath.Join(data, "spaces", "S1")
				if h := g(t, dir, "rev-parse", "HEAD"); h != s.heads["S1"] {
					t.Errorf("HEAD %s, want %s", h, s.heads["S1"])
				}
				if b, _ := os.ReadFile(filepath.Join(dir, "page2.md")); string(b) != "# page 2\n" {
					t.Errorf("page2.md: %q", b)
				}
				if _, err := os.Stat(filepath.Join(data, "recycle", "RNEW")); err == nil {
					t.Error("an item the database does not know was restored")
				}
			}
		})
	}
}

// What an earlier backup to a stream left in the data directory is removed when
// it is old; a fresh one may belong to a backup that is running.
func TestCreateClearsOldScratchDirectories(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	old := filepath.Join(s.data, ".petalbook-backup-tmp-old")
	fresh := filepath.Join(s.data, ".petalbook-backup-tmp-fresh")
	for _, d := range []string{old, fresh} {
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "index.db"), []byte("x"), 0o600)
	}
	past := time.Now().Add(-3 * time.Hour)
	os.Chtimes(old, past, past)
	o := s.options("-")
	o.Stdout = io.Discard
	if _, err := Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the old scratch directory is still there")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a fresh scratch directory was removed")
	}
}

// Not parallel: it sets the environment.
func TestCreateNeedsNothingFromTMPDIR(t *testing.T) {
	s := newSite(t, "sqlite")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))
	out := t.TempDir()
	if _, err := Create(context.Background(), s.options(filepath.Join(out, "a.zip"))); err != nil {
		t.Fatalf("the index copy used the system's temporary directory: %v", err)
	}
	if _, err := Create(context.Background(), func() CreateOptions { o := s.options("-"); o.Stdout = io.Discard; return o }()); err != nil {
		t.Fatalf("to a stream: %v", err)
	}
	if ents, _ := os.ReadDir(out); len(ents) != 1 {
		t.Errorf("left beside the backup: %v", ents)
	}
	if ents, _ := filepath.Glob(filepath.Join(s.data, ".petalbook-backup-*")); len(ents) != 0 {
		t.Errorf("left in the data directory: %v", ents)
	}
}

func TestVacuumIntoOddPaths(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	dir := filepath.Join(t.TempDir(), "a?b#c d%20e'f")
	os.MkdirAll(dir, 0o755)
	src := filepath.Join(dir, "index.db")
	data, _ := os.ReadFile(filepath.Join(s.data, "cache", "S2", "index.db"))
	os.WriteFile(src, data, 0o600)
	dst := filepath.Join(dir, "copy?.db")
	if err := store.VacuumInto(context.Background(), src, dst); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Size() == 0 {
		t.Fatalf("%v", err)
	}
}

// Not parallel: it sets the environment.
func TestCreateSaysWhichKeyItRecorded(t *testing.T) {
	s := newSite(t, "sqlite")
	mk := func() *Manifest {
		m, err := Create(context.Background(), s.options(filepath.Join(t.TempDir(), "a.zip")))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	t.Setenv(secret.EnvKey, "")
	if m := mk(); len(m.Warnings) != 0 || m.Key.Source != "file" {
		t.Errorf("a key file and no environment: %+v %v", m.Key, m.Warnings)
	}
	t.Setenv(secret.EnvKey, "from the environment")
	m := mk()
	if m.Key.Source != "env" || !strings.Contains(strings.Join(m.Warnings, "|"), "secret.key") || !strings.Contains(strings.Join(m.Warnings, "|"), "environment") {
		t.Errorf("both: %+v %v", m.Key, m.Warnings)
	}
	t.Setenv(secret.EnvKey, "")
	os.Remove(filepath.Join(s.data, "secret.key"))
	m = mk()
	if m.Key.Source != "none" || !strings.Contains(strings.Join(m.Warnings, "|"), secret.EnvKey) {
		t.Errorf("neither: %+v %v", m.Key, m.Warnings)
	}
}
