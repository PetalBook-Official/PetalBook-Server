package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func (s *site) exec(t *testing.T, q string, a ...any) {
	t.Helper()
	if _, err := s.st.Q().Exec(context.Background(), q, a...); err != nil {
		t.Errorf("%s: %v", q, err)
	}
}

func move(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Error(err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Error(err)
	}
}

func putIndexFile(t *testing.T, path, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE pages(path TEXT, body TEXT); INSERT INTO pages VALUES ('a.md', '` + text + `')`); err != nil {
		t.Fatal(err)
	}
}

func indexText(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var body string
	if err := db.QueryRow(`SELECT body FROM pages`).Scan(&body); err != nil {
		t.Errorf("%s: %v", path, err)
	}
	return body
}

// backUpAndRestore makes a backup, checks it and restores it into a SQLite site.
func backUpAndRestore(t *testing.T, o CreateOptions) (*Manifest, *Manifest, string) {
	t.Helper()
	ctx := context.Background()
	m, err := Create(ctx, o)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := Verify(ctx, o.Out); err != nil {
		t.Fatalf("verify: %v", err)
	}
	data := filepath.Join(t.TempDir(), "d")
	r, err := Restore(ctx, o.Out, RestoreOptions{Data: data})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	return m, r, data
}

func about(lines []string, what string) string {
	var out []string
	for _, l := range lines {
		if strings.Contains(l, what) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "|")
}

// An item of the bin has the directories its row names after a restore: without its
// cache directory it could not be brought back. One of an evicted space keeps its index.
func TestRestoreGivesRecycleItemsTheirDirectories(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, backend)
			s.exec(t, `UPDATE recycle_items SET dirs = '["space","cache"]' WHERE id = 'R1'`)
			s.exec(t, `INSERT INTO recycle_items(id, tenant_id, kind, deleted_at, space_id, dirs) VALUES ('R5', '0000000000', 'space', 1, 'S5', '["cache"]')`)
			putIndexFile(t, filepath.Join(s.data, "recycle", "R5", "cache", "index.db"), "binned text")
			m, _, data := backUpAndRestore(t, s.options(filepath.Join(t.TempDir(), "site.zip")))
			for _, d := range []string{"R1/space", "R1/cache", "R5/cache"} {
				if !isDir(filepath.Join(data, "recycle", d)) {
					t.Errorf("recycle/%s is not there", d)
				}
			}
			if got := indexText(t, filepath.Join(data, "recycle", "R5", "cache", "index.db")); got != "binned text" {
				t.Errorf("the index of the evicted space in the bin: %q", got)
			}
			if l := about(m.Missing, "R1") + about(m.Missing, "R5"); l != "" {
				t.Errorf("missing: %s", l)
			}
		})
	}
}

// What moved between the database snapshot and its turn to be copied is looked for.
func TestCreateFindsWhatMovedAfterTheSnapshot(t *testing.T) {
	t.Parallel()
	head := func(t *testing.T, dir, want string) {
		t.Helper()
		if !isDir(filepath.Join(dir, ".git")) {
			t.Fatalf("%s was not restored", dir)
		}
		if got := g(t, dir, "rev-parse", "HEAD"); got != want {
			t.Errorf("HEAD %s, want %s", got, want)
		}
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, s *site)
		check  func(t *testing.T, s *site, m *Manifest, data string)
	}{
		"a space into the bin": {func(t *testing.T, s *site) {
			move(t, filepath.Join(s.data, "spaces", "S1"), filepath.Join(s.data, "recycle", "RX", "space"))
			s.exec(t, `INSERT INTO recycle_items(id, tenant_id, kind, deleted_at, space_id, dirs) VALUES ('RX', '0000000000', 'space', 1, 'S1', '["space","cache"]')`)
			s.exec(t, `DELETE FROM reports`)
			s.exec(t, `DELETE FROM spaces WHERE id = 'S1'`)
		}, func(t *testing.T, s *site, m *Manifest, data string) {
			head(t, filepath.Join(data, "spaces", "S1"), s.heads["S1"])
		}},
		"an item out of the bin": {func(t *testing.T, s *site) {
			move(t, filepath.Join(s.data, "recycle", "R1", "space"), filepath.Join(s.data, "spaces", "S9"))
		}, func(t *testing.T, s *site, m *Manifest, data string) {
			head(t, filepath.Join(data, "recycle", "R1", "space"), s.heads["R1"])
		}},
		"evicted": {func(t *testing.T, s *site) {
			s.exec(t, `UPDATE spaces SET cache_state = 'evicted' WHERE id = 'S1'`)
			putIndexFile(t, filepath.Join(s.data, "cache", "S1", "index.db"), "of S1")
			os.RemoveAll(filepath.Join(s.data, "spaces", "S1"))
		}, func(t *testing.T, s *site, m *Manifest, data string) {
			if got := indexText(t, filepath.Join(data, "cache", "S1", "index.db")); got != "of S1" {
				t.Errorf("index %q", got)
			}
			if !slices.Contains(m.Evicted, "S1") {
				t.Errorf("evicted %v", m.Evicted)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, backend := range storetest.Backends() {
				t.Run(backend, func(t *testing.T) {
					s := newSite(t, backend)
					o := s.options(filepath.Join(t.TempDir(), "site.zip"))
					o.AfterDump = func() { c.change(t, s) }
					m, _, data := backUpAndRestore(t, o)
					if l := about(m.Missing, "S1") + about(m.Missing, "R1"); l != "" {
						t.Errorf("missing: %s", l)
					}
					c.check(t, s, m, data)
				})
			}
		})
	}
}

// A clone that is replaced in place while it is copied is copied again.
func TestCreateCopiesAReplacedCloneAgain(t *testing.T) {
	t.Parallel()
	for _, times := range []int{1, 2} {
		t.Run(fmt.Sprint(times), func(t *testing.T) {
			t.Parallel()
			s := newSite(t, "sqlite")
			n := 0
			o := s.options(filepath.Join(t.TempDir(), "site.zip"))
			o.repoHooks = &repoHooks{afterRefs: func() {
				if n++; n > times {
					return
				}
				dir := filepath.Join(s.data, "spaces", "S1")
				if out, err := exec.Command("cp", "-a", dir, dir+".new").CombinedOutput(); err != nil {
					t.Errorf("%v %s", err, out)
				}
				os.RemoveAll(dir)
				move(t, dir+".new", dir)
			}}
			m, _, data := backUpAndRestore(t, o)
			if l := about(m.Missing, "S1"); l != "" {
				t.Fatalf("missing: %s", l)
			}
			if got := g(t, filepath.Join(data, "spaces", "S1"), "rev-parse", "HEAD"); got != s.heads["S1"] {
				t.Errorf("HEAD %s", got)
			}
		})
	}
}

func objectFile(t *testing.T, dir, rev string) string {
	t.Helper()
	oid := g(t, dir, "rev-parse", rev)
	return filepath.Join(dir, ".git", "objects", oid[:2], oid[2:])
}

func overwrite(t *testing.T, path, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.Chmod(path, 0o644)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A damaged repository stops neither the backup nor the restore of the others: what can
// be read of it is kept, and all three commands' callers are told.
func TestADamagedSpaceDoesNotStopTheSite(t *testing.T) {
	t.Parallel()
	pages := []string{"page0.md", "page1.md", "page2.md"}
	for name, c := range map[string]struct {
		damage  func(t *testing.T, dir string)
		files   []string // of the work tree afterwards
		unknown bool     // the connectivity check is off: only the restore finds it
	}{
		"a missing blob":             {func(t *testing.T, dir string) { os.Remove(objectFile(t, dir, "HEAD:page1.md")) }, []string{"page0.md", "page2.md"}, false},
		"a missing blob, not looked": {func(t *testing.T, dir string) { os.Remove(objectFile(t, dir, "HEAD:page1.md")) }, []string{"page0.md", "page2.md"}, true},
		"an empty blob":              {func(t *testing.T, dir string) { overwrite(t, objectFile(t, dir, "HEAD:page1.md"), "") }, []string{"page0.md", "page2.md"}, false},
		"an empty HEAD":              {func(t *testing.T, dir string) { overwrite(t, filepath.Join(dir, ".git", "HEAD"), "") }, pages, false},
		"an empty branch":            {func(t *testing.T, dir string) { overwrite(t, filepath.Join(dir, ".git", "refs", "heads", "main"), "") }, pages, false},
		"an empty newest commit": {func(t *testing.T, dir string) { overwrite(t, objectFile(t, dir, "HEAD"), "") },
			[]string{"page0.md", "page1.md"}, false},
		"alternates": {func(t *testing.T, dir string) {
			overwrite(t, filepath.Join(dir, ".git", "objects", "info", "alternates"), t.TempDir()+"\n")
		}, pages, false},
		"a pack index cut short": {func(t *testing.T, dir string) {
			g(t, dir, "repack", "-a", "-d", "-q")
			idx, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.idx"))
			overwrite(t, idx[0], "")
		}, nil, false},
		"a configuration of no sense": {func(t *testing.T, dir string) { overwrite(t, filepath.Join(dir, ".git", "config"), "[core\n") }, pages, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, "sqlite")
			dir := filepath.Join(s.data, "spaces", "S1")
			c.damage(t, dir)
			var warned bytes.Buffer
			o := s.options(filepath.Join(t.TempDir(), "site.zip"))
			o.NoFsck = c.unknown
			m, err := Create(context.Background(), o)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			named := func(m *Manifest) bool {
				for _, r := range m.Damaged() {
					if r.ID == "S1" && r.Kind == "clone" {
						return true
					}
				}
				return false
			}
			if named(m) == c.unknown {
				t.Errorf("damaged: %+v", m.Damaged())
			}
			if v, err := Verify(context.Background(), o.Out); err != nil || named(v) == c.unknown {
				t.Fatalf("verify: %v", err)
			}
			data := filepath.Join(t.TempDir(), "d")
			r, err := Restore(context.Background(), o.Out, RestoreOptions{Data: data, Warn: &warned, NoFsck: c.unknown})
			if err != nil {
				t.Fatalf("restore: %v", err)
			}
			if !named(r) || !r.Incomplete() || !strings.Contains(warned.String(), "damaged: space S1") {
				t.Errorf("the restore does not say it: %+v %s", r.Damaged(), warned.String())
			}
			out := filepath.Join(data, "spaces", "S1")
			for _, f := range pages {
				if _, err := os.Stat(filepath.Join(out, f)); (err == nil) != slices.Contains(c.files, f) {
					t.Errorf("%s: %v", f, err)
				}
			}
			if len(c.files) > 0 {
				// Nothing but the lost files differs: a server would not take it for changes.
				for _, l := range strings.Split(g(t, out, "status", "--porcelain"), "\n") {
					if l != "" && !strings.HasPrefix(strings.TrimSpace(l), "D page1.md") {
						t.Errorf("status %q", l)
					}
				}
			}
			// The others are whole.
			if h := g(t, filepath.Join(data, "recycle", "R1", "space"), "rev-parse", "HEAD"); h != s.heads["R1"] {
				t.Errorf("R1 at %s", h)
			}
			if _, err := os.Stat(filepath.Join(data, RestoringMarker)); err == nil {
				t.Error("the marker is left")
			}
		})
	}
}

// A damaged repository in the bin, and a plain file that cannot be read, do not stop it either.
func TestOtherDamageDoesNotStopTheSite(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	overwrite(t, filepath.Join(s.data, "recycle", "R1", "space", ".git", "HEAD"), "")
	overwrite(t, filepath.Join(s.data, "cache", "S2", "index.db"), "this is not a database, it is some text")
	want := 1
	if os.Getuid() != 0 {
		os.Chmod(filepath.Join(s.data, "avatars", "users", "U1.png"), 0)
		want = 2
	}
	m, _, data := backUpAndRestore(t, s.options(filepath.Join(t.TempDir(), "site.zip")))
	if d := m.Damaged(); len(d) != 1 || d[0].ID != "R1" || d[0].Kind != "recycled" {
		t.Errorf("damaged %+v", d)
	}
	if h := g(t, filepath.Join(data, "recycle", "R1", "space"), "rev-parse", "HEAD"); h != s.heads["R1"] {
		t.Errorf("R1 at %s", h)
	}
	if want == 2 && about(m.Missing, "U1.png") == "" {
		t.Errorf("the unreadable picture is not named: %v", m.Missing)
	}
	if !slices.Contains(m.Referenced, "S2") {
		t.Errorf("the evicted space without a usable index: %v", m.Referenced)
	}
}

// A whole site has nothing to tell; a journal of saved, uncommitted text is named.
func TestCreateNamesSpacesWithUncommittedText(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	s.exec(t, `DELETE FROM spaces WHERE id = 'S4'`)
	s.exec(t, `DELETE FROM recycle_items WHERE id = 'R2'`)
	var said bytes.Buffer
	o := s.options(filepath.Join(t.TempDir(), "a.zip"))
	o.Progress = &said
	m, err := Create(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if m.Incomplete() || len(m.Problems()) != 0 || len(m.Uncommitted) != 0 {
		t.Errorf("a whole site: %v %v", m.Problems(), m.Uncommitted)
	}
	overwrite(t, filepath.Join(s.data, "cache", "S1", "pending.journal"), "x")
	o.Out = filepath.Join(t.TempDir(), "b.zip")
	if m, err = Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Uncommitted, []string{"S1"}) || m.Incomplete() {
		t.Errorf("uncommitted %v, problems %v", m.Uncommitted, m.Problems())
	}
	if !strings.Contains(said.String(), "not yet committed") || !strings.Contains(said.String(), "S1") {
		t.Errorf("the summary does not say it:\n%s", said.String())
	}
}

// The restored files are put on the disk before the marker goes, and it stays when that fails.
func TestRestoreFlushesBeforeTheMarkerGoes(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	file := filepath.Join(t.TempDir(), "site.zip")
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	for _, external := range []bool{false, true} {
		for _, fail := range []error{nil, errors.New("the disk failed")} {
			data := filepath.Join(t.TempDir(), "d")
			o := RestoreOptions{Data: data}
			db := filepath.Join(data, "petalbook.db")
			if external {
				db = filepath.Join(t.TempDir(), "state.db")
				o.Database = db
			}
			var once sync.Once
			flushed := false
			o.flush = func(d *os.File) error {
				once.Do(func() {
					flushed = true
					if d.Name() != data {
						t.Errorf("flushed %s", d.Name())
					}
					for _, p := range []string{RestoringMarker, "secret.key", "spaces/S1/.git/HEAD"} {
						if _, err := os.Stat(filepath.Join(data, p)); err != nil {
							t.Errorf("at the flush: %v", err)
						}
					}
					st, err := store.Open(context.Background(), db)
					if err != nil {
						t.Fatal(err)
					}
					defer st.Close()
					if _, held := st.Held(); !held {
						t.Error("the database was not loaded at the flush")
					}
				})
				return fail
			}
			_, err := Restore(context.Background(), file, o)
			if !errors.Is(err, fail) || !flushed {
				t.Errorf("flushed %v: %v", flushed, err)
			}
			if _, err := os.Stat(filepath.Join(data, RestoringMarker)); (err == nil) != (fail != nil) {
				t.Errorf("the marker after %v: %v", fail, err)
			}
		}
	}
}

// Where the system has no call for a whole file system, every file and folder is flushed.
func TestFlushTree(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	overwrite(t, filepath.Join(dir, "a", "b", "c"), "x")
	overwrite(t, filepath.Join(dir, "k"), "x")
	os.Chmod(filepath.Join(dir, "k"), 0o444)
	os.Symlink("nowhere", filepath.Join(dir, "link"))
	var got []string
	if err := flushTree(dir, func(f *os.File) error {
		rel, _ := filepath.Rel(dir, f.Name())
		got = append(got, filepath.ToSlash(rel))
		return f.Sync()
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{".", "a", "a/b", "a/b/c", "k"}) {
		t.Errorf("flushed %v", got)
	}
	stop := errors.New("no")
	if err := flushTree(dir, func(*os.File) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("a failed flush: %v", err)
	}
}

// What is missing, and a key that is not there, is said before the work of a restore begins.
func TestRestoreNamesWhatIsMissingFirst(t *testing.T) {
	s := newSite(t, "sqlite")
	os.Remove(filepath.Join(s.data, "secret.key"))
	t.Setenv("PETALBOOK_SECRET_KEY", "")
	file := filepath.Join(t.TempDir(), "site.zip")
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	var warned bytes.Buffer
	var first string
	_, err := Restore(context.Background(), file, RestoreOptions{Data: filepath.Join(t.TempDir(), "d"), Warn: &warned, onStage: func(string) { first = warned.String() }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first, "missing: space S4") || !strings.Contains(first, "no secret.key") {
		t.Errorf("before the work: %q", first)
	}
}
