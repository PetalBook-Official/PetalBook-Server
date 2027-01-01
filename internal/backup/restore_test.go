package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/datalock"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func hasBackend(name string) bool {
	for _, b := range storetest.Backends() {
		if b == name {
			return true
		}
	}
	return false
}

// rowsOf is every row of a table as text, sorted.
func rowsOf(t *testing.T, st *store.Store, table string) []string {
	t.Helper()
	rows, err := st.Q().Query(context.Background(), `SELECT * FROM `+table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%#v", vals))
	}
	sort.Strings(out)
	return out
}

func sameTables(t *testing.T, a, b *store.Store, skip ...string) {
	t.Helper()
	names, _ := store.DumpTables()
	for _, n := range names {
		if slices.Contains(skip, n) {
			continue
		}
		if x, y := rowsOf(t, a, n), rowsOf(t, b, n); strings.Join(x, "\n") != strings.Join(y, "\n") {
			t.Errorf("table %s differs:\n%v\n%v", n, x, y)
		}
	}
}

func exportJob(t *testing.T, s *site) {
	t.Helper()
	if _, err := s.st.Q().Exec(context.Background(), `INSERT INTO jobs(id, tenant_id, kind, state, created, updated, expires) VALUES ('J1', '0000000000', 'export', 'done', 1, 1, 0)`); err != nil {
		t.Fatal(err)
	}
}

// restored is a restore into a new directory and a new database of the named backend.
func restoreSite(t *testing.T, file, backend string, o RestoreOptions) (string, string, error) {
	t.Helper()
	o.Data = filepath.Join(t.TempDir(), "data")
	if backend == "sqlite" {
		o.Database = "" // in the directory
	} else {
		o.Database = storetest.Target(t, backend, false)
	}
	_, err := Restore(context.Background(), file, o)
	return o.Data, o.Database, err
}

func TestRestoreRoundTrip(t *testing.T) {
	t.Parallel()
	pairs := [][2]string{{"sqlite", "sqlite"}}
	if hasBackend("postgres") {
		pairs = append(pairs, [2]string{"postgres", "postgres"}, [2]string{"sqlite", "postgres"}, [2]string{"postgres", "sqlite"})
	}
	if !hasBackend("sqlite") {
		pairs = pairs[1:2] // PostgreSQL only
	}
	for _, p := range pairs {
		from, to := p[0], p[1]
		t.Run(from+" to "+to, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, from)
			exportJob(t, s)
			file := filepath.Join(t.TempDir(), "site.zip")
			if _, err := Create(context.Background(), s.options(file)); err != nil {
				t.Fatal(err)
			}
			if _, err := Verify(context.Background(), file); err != nil {
				t.Fatalf("verify: %v", err)
			}
			data, target, err := restoreSite(t, file, to, RestoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if target == "" {
				target = filepath.Join(data, "petalbook.db")
			}
			if _, err := os.Stat(filepath.Join(data, RestoringMarker)); err == nil {
				t.Error("the marker is still there")
			}
			if ents, _ := filepath.Glob(data + ".restoring-*"); len(ents) != 0 {
				t.Errorf("staging left: %v", ents)
			}
			dst, err := store.Open(context.Background(), target)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			sameTables(t, s.st, dst, "jobs", "daily_cache", "site_records")
			if n := rowsOf(t, dst, "daily_cache"); len(n) != 0 {
				t.Errorf("the cache of daily sentences was restored: %v", n)
			}
			if v, _, err := store.GetRecord(context.Background(), dst.Q(), "k"); err != nil || v != "bad text" {
				t.Errorf("the record k is %q, %v", v, err)
			}
			if _, held := dst.Held(); !held {
				t.Error("the restored site is not held")
			}
			var expires int64
			if err := dst.Q().QueryRow(context.Background(), `SELECT expires FROM jobs WHERE id = 'J1'`).Scan(&expires); err != nil || expires == 0 {
				t.Errorf("the finished export does not expire: %d %v", expires, err)
			}

			for _, sp := range []struct{ rel, id string }{{"spaces/S1", "S1"}, {"recycle/R1/space", "R1"}} {
				dir := filepath.Join(data, filepath.FromSlash(sp.rel))
				if got := g(t, dir, "rev-parse", "HEAD"); got != s.heads[sp.id] {
					t.Errorf("%s: HEAD %s, want %s", sp.rel, got, s.heads[sp.id])
				}
				if st := g(t, dir, "status", "--porcelain"); st != "" {
					t.Errorf("%s: %s", sp.rel, st)
				}
				g(t, dir, "fsck", "--connectivity-only", "--no-dangling")
			}
			if b, _ := os.ReadFile(filepath.Join(data, "spaces", "S1", "page2.md")); string(b) != "# page 2\n" {
				t.Errorf("page2.md: %q", b)
			}
			idx, err := sql.Open("sqlite", "file:"+filepath.Join(data, "cache", "S2", "index.db")+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			var body string
			if err := idx.QueryRow(`SELECT body FROM pages`).Scan(&body); err != nil || body != "indexed text" {
				t.Errorf("index of the evicted space: %q %v", body, err)
			}
			idx.Close()
			for rel, want := range map[string]string{"drop/D1": "bytes", "reports/" + reportFile: "img", "known_hosts/S1": "host ssh-ed25519 AAAA\n", "lost-git/L1/HEAD": "ref: refs/heads/main\n", "avatars/users/U1.png": "\x89PNG avatar", "avatars/tenants/T1.webp": "RIFF avatar"} {
				if b, err := os.ReadFile(filepath.Join(data, rel)); err != nil || string(b) != want {
					t.Errorf("%s: %q %v", rel, b, err)
				}
			}
			for _, rel := range []string{"published", "exports", "spaces/S3", "spaces/S4", "cache/S1", "ip-places", "device-blobs"} {
				if _, err := os.Stat(filepath.Join(data, rel)); err == nil {
					t.Errorf("%s was restored", rel)
				}
			}
			a, _ := os.ReadFile(filepath.Join(s.data, "secret.key"))
			b, err := os.ReadFile(filepath.Join(data, "secret.key"))
			if err != nil || !bytes.Equal(a, b) {
				t.Errorf("secret.key: %v", err)
			}
			if fi, _ := os.Stat(filepath.Join(data, "secret.key")); fi.Mode().Perm() != 0o600 {
				t.Errorf("secret.key mode %v", fi.Mode())
			}
			// What was sealed with the key opens with the restored one.
			f1, _, _ := secret.Fingerprint(s.data)
			f2, _, _ := secret.Fingerprint(data)
			if f1 != f2 || f1 == "" {
				t.Errorf("fingerprints %q %q", f1, f2)
			}
			// The lock is free again.
			rel, err := datalock.Acquire(context.Background(), data, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			rel()
		})
	}
}

func TestRestoreRefusesNonEmptyTargets(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, backend)
			file := filepath.Join(t.TempDir(), "site.zip")
			if _, err := Create(context.Background(), s.options(file)); err != nil {
				t.Fatal(err)
			}
			// A directory with something in it.
			full := t.TempDir()
			os.WriteFile(filepath.Join(full, "x"), []byte("x"), 0o644)
			if _, err := Restore(context.Background(), file, RestoreOptions{Data: full, Database: storetest.Target(t, backend, false)}); err == nil || !strings.Contains(err.Error(), "not empty") {
				t.Errorf("a full directory: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(full, "x")); string(b) != "x" {
				t.Error("the directory was changed")
			}
			// An empty directory is taken, lost+found aside.
			empty := t.TempDir()
			os.Mkdir(filepath.Join(empty, "lost+found"), 0o700)
			// A database that has a schema.
			_, err := Restore(context.Background(), file, RestoreOptions{Data: empty, Database: s.target})
			if !errors.Is(err, store.ErrTargetNotEmpty) {
				t.Errorf("a database with tables: %v", err)
			}
			if ents, _ := os.ReadDir(empty); len(ents) != 1 {
				t.Errorf("a refused restore left %v", ents)
			}
			if ents, _ := filepath.Glob(empty + ".restoring-*"); len(ents) != 0 {
				t.Errorf("staging left: %v", ents)
			}
		})
	}
}

// rewrite copies a backup with every entry passed through mutate (nil data drops it).
func rewrite(t *testing.T, src, dst string, mutate func(name string, data []byte) []byte) {
	t.Helper()
	zr, err := zip.OpenReader(src)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(out)
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		data = mutate(f.Name, data)
		if data == nil {
			continue
		}
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Store})
		w.Write(data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	out.Close()
}

func TestBrokenBackupsAreRefusedByVerifyAndRestore(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	good := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(good)); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(good)
	broken := map[string]func(t *testing.T) string{
		"a flipped byte in a table": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			rewrite(t, good, p, func(n string, d []byte) []byte {
				if n == "db/spaces.rows" {
					d[len(d)/2] ^= 0xff
				}
				return d
			})
			return p
		},
		"a flipped byte in a loose object": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			rewrite(t, good, p, func(n string, d []byte) []byte {
				if n == "spaces/S1/loose" {
					d[len(d)-3] ^= 0x01
				}
				return d
			})
			return p
		},
		"a flipped byte in the file itself": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			c := append([]byte(nil), raw...)
			// Inside the data of an entry: a byte of a local header the reader does
			// not use, or of the padding of one, changes no content.
			zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range zr.File {
				if f.Name == "db/users.rows" {
					off, err := f.DataOffset()
					if err != nil {
						t.Fatal(err)
					}
					c[off+int64(f.CompressedSize64)/2] ^= 0x40
				}
			}
			os.WriteFile(p, c, 0o600)
			return p
		},
		"no manifest": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			rewrite(t, good, p, func(n string, d []byte) []byte {
				if n == ManifestName {
					return nil
				}
				return d
			})
			return p
		},
		"a file cut short": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			os.WriteFile(p, raw[:len(raw)*2/3], 0o600)
			return p
		},
		"an entry the manifest does not know": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			rewrite(t, good, p, func(n string, d []byte) []byte {
				if n == "db/users.rows" {
					return append(d, 0)
				}
				return d
			})
			return p
		},
		"a ref to an object that is not there": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			rewrite(t, good, p, func(n string, d []byte) []byte {
				if n == ManifestName {
					return bytes.Replace(d, []byte(s.heads["S1"]), []byte(strings.Repeat("a", 40)), -1)
				}
				return d
			})
			return p
		},
		"not a zip": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "b.zip")
			os.WriteFile(p, []byte("hello"), 0o600)
			return p
		},
	}
	for name, mk := range broken {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := mk(t)
			if _, err := Verify(context.Background(), p); err == nil {
				t.Error("verify accepted it")
			}
			parent := t.TempDir()
			data := filepath.Join(parent, "data")
			_, err := Restore(context.Background(), p, RestoreOptions{Data: data})
			if err == nil {
				t.Error("restore accepted it")
			}
			if ents, _ := os.ReadDir(parent); len(ents) != 0 {
				t.Errorf("a refused restore left %v", ents)
			}
		})
	}
	// And the good one passes both.
	if _, err := Verify(context.Background(), good); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyTruncatedStream(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	var cut bytes.Buffer
	o := s.options("-")
	o.Stdout = &cut
	o.WrapOutput = func(w io.Writer) io.Writer { return &failAfter{w: w, n: 10000} }
	if _, err := Create(context.Background(), o); err == nil {
		t.Fatal("a stream that failed was reported as made")
	}
	p := filepath.Join(t.TempDir(), "cut.zip")
	os.WriteFile(p, cut.Bytes(), 0o600)
	if _, err := Verify(context.Background(), p); err == nil {
		t.Error("a cut-off stream was accepted")
	}
	// A whole stream is a backup.
	var whole bytes.Buffer
	o = s.options("-")
	o.Stdout = &whole
	if _, err := Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, whole.Bytes(), 0o600)
	if _, err := Verify(context.Background(), p); err != nil {
		t.Errorf("a whole stream: %v", err)
	}
}

func TestRestoreRefusesAnotherBaseline(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	good := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(good)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "other.zip")
	base := store.BaselineHash()
	rewrite(t, good, p, func(n string, d []byte) []byte {
		if n == HeaderName || n == ManifestName {
			return bytes.ReplaceAll(d, []byte(base), []byte("0123456789abcdef"))
		}
		return d
	})
	_, err := Restore(context.Background(), p, RestoreOptions{Data: filepath.Join(t.TempDir(), "d")})
	if !errors.Is(err, store.ErrOtherBaseline) || !strings.Contains(err.Error(), "use the build that made it") || strings.Contains(err.Error(), "delete") {
		t.Fatalf("%v", err)
	}
	// One from before a table was there says the same to verify, and not that it is damaged.
	old := filepath.Join(t.TempDir(), "old.zip")
	rewrite(t, p, old, func(n string, d []byte) []byte {
		switch n {
		case "db/attachments.rows":
			return nil
		case ManifestName:
			var m Manifest
			if err := jsonUnmarshal(d, &m); err != nil {
				t.Fatal(err)
			}
			m.Entries = slices.DeleteFunc(m.Entries, func(e Entry) bool { return e.Name == "db/attachments.rows" })
			m.Tables = slices.DeleteFunc(m.Tables, func(t TableInfo) bool { return t.Name == "attachments" })
			return jsonMarshal(m)
		}
		return d
	})
	if _, err := Verify(context.Background(), old); !errors.Is(err, store.ErrOtherBaseline) || errors.Is(err, ErrInvalid) {
		t.Fatalf("verify: %v", err)
	}
}

// The settings of another schema may be ones this build does not read, and a
// switch it does not read counts for nothing: such a backup is refused whole,
// with nothing written where it was to go.
func TestABackupOfAnotherSchemaNeverComesBackWithASwitchUnread(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	for _, key := range []string{"features.mcp", "features.tokens"} {
		if err := store.PutLayered(context.Background(), s.st.Q(), store.LayeredRow{Layer: "site", Key: key, Value: "false", Updated: time.UnixMilli(1)}); err != nil {
			t.Fatal(err)
		}
	}
	good := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(good)); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other.zip")
	base := store.BaselineHash()
	rewrite(t, good, other, func(n string, d []byte) []byte {
		if n == HeaderName || n == ManifestName {
			return bytes.ReplaceAll(d, []byte(base), []byte("9809a5cb6bad3592"))
		}
		return d
	})
	data := filepath.Join(t.TempDir(), "d")
	if _, err := Restore(context.Background(), other, RestoreOptions{Data: data}); !errors.Is(err, store.ErrOtherBaseline) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, "petalbook.db")); !os.IsNotExist(err) {
		t.Fatal("a database was written:", err)
	}
}

func TestRestoreKeyChecks(t *testing.T) {
	// Not parallel: it sets the environment.
	s := newSite(t, "sqlite")
	good := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(good)); err != nil {
		t.Fatal(err)
	}
	// A key file that is not the one the backup recorded.
	bad := filepath.Join(t.TempDir(), "bad.zip")
	rewrite(t, good, bad, func(n string, d []byte) []byte {
		if n == ManifestName {
			var m Manifest
			if err := jsonUnmarshal(d, &m); err != nil {
				t.Fatal(err)
			}
			m.Key.Fingerprint = strings.Repeat("0", 32)
			return jsonMarshal(m)
		}
		return d
	})
	if _, err := Restore(context.Background(), bad, RestoreOptions{Data: filepath.Join(t.TempDir(), "d")}); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Errorf("a wrong fingerprint: %v", err)
	}
	if _, err := Restore(context.Background(), bad, RestoreOptions{Data: filepath.Join(t.TempDir(), "d"), IgnoreKey: true}); err != nil {
		t.Errorf("--ignore-key: %v", err)
	}

	// A key in the environment is not in the backup, and must be given again.
	envSite := newSite(t, "sqlite")
	os.Remove(filepath.Join(envSite.data, "secret.key"))
	t.Setenv(secret.EnvKey, "the one key")
	envFile := filepath.Join(t.TempDir(), "env.zip")
	m, err := Create(context.Background(), envSite.options(envFile))
	if err != nil {
		t.Fatal(err)
	}
	if m.Key.Source != "env" {
		t.Fatalf("key %+v", m.Key)
	}
	zr, byName := readZip(t, envFile)
	_ = zr
	if byName["files/secret.key"] != nil {
		t.Error("the key from the environment was written to the backup")
	}
	if _, err := Restore(context.Background(), envFile, RestoreOptions{Data: filepath.Join(t.TempDir(), "d")}); err != nil {
		t.Errorf("the same key: %v", err)
	}
	t.Setenv(secret.EnvKey, "another key")
	if _, err := Restore(context.Background(), envFile, RestoreOptions{Data: filepath.Join(t.TempDir(), "d")}); err == nil {
		t.Error("another key was accepted")
	}
	t.Setenv(secret.EnvKey, "")
	d := filepath.Join(t.TempDir(), "d")
	if _, err := Restore(context.Background(), envFile, RestoreOptions{Data: d}); err == nil || !strings.Contains(err.Error(), secret.EnvKey) {
		t.Errorf("no key: %v", err)
	}
	if _, err := os.Stat(d); err == nil {
		t.Error("a refused restore made the directory")
	}
	if _, err := Restore(context.Background(), envFile, RestoreOptions{Data: d, IgnoreKey: true}); err != nil {
		t.Errorf("--ignore-key without the key: %v", err)
	}
}

// With the database elsewhere, the directory is moved into place before the
// database is loaded, and keeps its marker until it is.
func TestRestoreMarkerStaysWhileTheDatabaseIsNotLoaded(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	file := filepath.Join(t.TempDir(), "site.zip")
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "data")
	db := filepath.Join(t.TempDir(), "state.db")
	stop := errors.New("crash")
	_, err := Restore(context.Background(), file, RestoreOptions{Data: data, Database: db, afterRename: func() error { return stop }})
	if !errors.Is(err, stop) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(filepath.Join(data, RestoringMarker)); err != nil {
		t.Errorf("no marker after a restore that stopped: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "spaces", "S1", ".git")); err != nil {
		t.Errorf("the directory is not in place: %v", err)
	}
	// Whole: the marker is gone.
	data2 := filepath.Join(t.TempDir(), "data")
	if _, err := Restore(context.Background(), file, RestoreOptions{Data: data2, Database: filepath.Join(t.TempDir(), "state.db")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data2, RestoringMarker)); err == nil {
		t.Error("marker left after a whole restore")
	}
}

func TestCreateOffline(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	// A server holds the directory.
	rel, err := datalock.Acquire(context.Background(), s.data, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	o := s.options(filepath.Join(t.TempDir(), "a.zip"))
	o.Offline = true
	if _, err := Create(context.Background(), o); !errors.Is(err, datalock.ErrLocked) {
		t.Errorf("offline beside a server: %v", err)
	}
	// ...but a live backup is not stopped by it.
	if _, err := Create(context.Background(), s.options(filepath.Join(t.TempDir(), "b.zip"))); err != nil {
		t.Errorf("live beside a server: %v", err)
	}
	rel()
	o.LockWait = 10 * time.Second // (a git child forked meanwhile may hold the lock for a moment)
	// A journal a crash left.
	os.MkdirAll(filepath.Join(s.data, "cache", "S1"), 0o755)
	os.WriteFile(filepath.Join(s.data, "cache", "S1", "pending.journal"), []byte("x"), 0o600)
	if _, err := Create(context.Background(), o); err == nil || !strings.Contains(err.Error(), "S1") {
		t.Errorf("offline with a journal: %v", err)
	}
	os.Remove(filepath.Join(s.data, "cache", "S1", "pending.journal"))
	m, err := Create(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if m.Mode != "offline" {
		t.Errorf("mode %s", m.Mode)
	}
}

// The directory is built inside the target, on its own file system, and the
// marker outlives the move: it goes only when everything is in place.
func TestRestoreStagesInsideTheTargetAndKeepsTheMarkerUntilDone(t *testing.T) {
	t.Parallel()
	s := newSite(t, "sqlite")
	file := filepath.Join(t.TempDir(), "site.zip")
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "data")
	var stage string
	var markerAtMove bool
	_, err := Restore(context.Background(), file, RestoreOptions{Data: data,
		onStage: func(p string) { stage = p },
		afterRename: func() error {
			_, err := os.Stat(filepath.Join(data, RestoringMarker))
			markerAtMove = err == nil
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(stage) != data {
		t.Errorf("staged in %s, not inside %s", stage, data)
	}
	if !markerAtMove {
		t.Error("the marker was gone before the directory was in place")
	}
	if _, err := os.Stat(filepath.Join(data, RestoringMarker)); err == nil {
		t.Error("marker left")
	}
	if ents, _ := filepath.Glob(filepath.Join(data, ".restoring-*")); len(ents) != 0 {
		t.Errorf("staging left: %v", ents)
	}
	// A failed restore into an empty directory that exists leaves it as it was.
	bad := filepath.Join(t.TempDir(), "bad.zip")
	rewrite(t, file, bad, func(n string, d []byte) []byte {
		if n == "db/spaces.rows" {
			d[len(d)/2] ^= 0xff
		}
		return d
	})
	empty := t.TempDir()
	if _, err := Restore(context.Background(), bad, RestoreOptions{Data: empty}); err == nil {
		t.Fatal("a damaged backup was restored")
	}
	if ents, _ := os.ReadDir(empty); len(ents) != 0 {
		t.Errorf("a failed restore left %v", ents)
	}
	// ...and into one that does not exist, nothing is made.
	gone := filepath.Join(t.TempDir(), "new")
	if _, err := Restore(context.Background(), bad, RestoreOptions{Data: gone}); err == nil {
		t.Fatal("restored")
	}
	if _, err := os.Stat(gone); err == nil {
		t.Error("a failed restore made the directory")
	}
}
