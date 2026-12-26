package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/backup"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/store/storetest"
)

func init() {
	lowprio.KeepPriority(true)
	lowprio.IgnoreLoad(true)
}

const backupPassword = "a long enough password"

// siteOf is a running accounts server with a signed-in administrator.
type siteOf struct {
	srv  *running
	b    *browser
	data string
	db   string // the --database value ("" for the file in the directory)
	sid  string // the administrator's own space
	name string // the administrator's username, which the server makes
}

func startSite(t *testing.T, backend string) *siteOf {
	t.Helper()
	s := &siteOf{data: filepath.Join(tempDir(t), "data")}
	if backend == "postgres" {
		s.db = storetest.PostgresDSN(t, false)
	}
	s.srv = start(t, serveConfig{data: s.data, database: s.db, commitIdle: 30 * time.Millisecond, commitMax: 100 * time.Millisecond, draftIdle: time.Hour, draftMax: 2 * time.Hour})
	m := regexp.MustCompile(`link=\S*/setup#(\S+)`).FindStringSubmatch(s.srv.log.String())
	if m == nil {
		t.Fatalf("no set-up link in the log:\n%s", s.srv.log)
	}
	s.b = &browser{t: t, base: s.srv.base}
	code, made := s.b.do("POST", "/api/setup", map[string]any{"token": strings.Trim(m[1], `"`), "name": "Kazuha Z", "password": backupPassword})
	if code != 201 {
		t.Fatalf("%d %v", code, made)
	}
	s.name = made["user"].(map[string]any)["username"].(string)
	_, r := s.b.do("GET", "/api/spaces", nil)
	s.sid = r["spaces"].([]any)[0].(map[string]any)["id"].(string)
	return s
}

func (s *siteOf) addPage(title, body string) string {
	s.b.t.Helper()
	code, r := s.b.do("POST", "/api/spaces/"+s.sid+"/pages", map[string]any{"meta": map[string]any{"title": title}, "body": body})
	if code != 201 {
		s.b.t.Fatalf("%d %v", code, r)
	}
	return r["id"].(string)
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// waitCommitted waits until the space has a commit and nothing is left uncommitted (the
// pages are written to the work tree as they are saved, and committed after a moment).
func waitCommitted(t *testing.T, dir string, pages int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, _ := exec.Command("git", "-C", dir, "rev-list", "--count", "HEAD").Output()
		st, _ := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
		if n, _ := strconv.Atoi(strings.TrimSpace(string(out))); n >= 1 && len(bytes.TrimSpace(st)) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pages were not committed: %s %s", out, st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestBackupRoundTrip(t *testing.T) {
	needGit(t)
	t.Parallel()
	pairs := [][2]string{{"sqlite", "sqlite"}}
	if hasPG() {
		pairs = append(pairs, [2]string{"postgres", "postgres"}, [2]string{"sqlite", "postgres"}, [2]string{"postgres", "sqlite"})
	}
	if !hasSQLite() {
		pairs = pairs[1:2]
	}
	for _, p := range pairs {
		from, to := p[0], p[1]
		t.Run(from+" to "+to, func(t *testing.T) {
			t.Parallel()
			s := startSite(t, from)
			ids := map[string]string{}
			for i := 0; i < 3; i++ {
				title := fmt.Sprintf("Page %d", i)
				ids[title] = s.addPage(title, fmt.Sprintf("body of page %d\n", i))
			}
			if code, r := s.b.do("POST", "/api/drop", map[string]any{"kind": "text", "text": "carried over"}); code != 201 {
				t.Fatalf("drop: %d %v", code, r)
			}
			srcDir := filepath.Join(s.data, "spaces", s.sid)
			waitCommitted(t, srcDir, 3)

			// The backup is made while the server runs and pages keep arriving.
			file := filepath.Join(tempDir(t), "site.zip")
			var stop atomic.Bool
			var wg sync.WaitGroup
			var written atomic.Int64
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; !stop.Load(); i++ {
					if code, _ := s.b.do("POST", "/api/spaces/"+s.sid+"/pages", map[string]any{"meta": map[string]any{"title": fmt.Sprintf("Live %d", i)}, "body": "x\n"}); code == 201 {
						written.Add(1)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			for written.Load() < 3 {
				time.Sleep(10 * time.Millisecond)
			}
			args := []string{"backup", "create", "--data", s.data, "-o", file, "--fast"}
			if s.db != "" {
				args = append(args, "--database", s.db)
			}
			out, err := run(t, args...)
			stop.Store(true)
			wg.Wait()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, want := range []string{"backup written to", "secret key", "age"} {
				if !strings.Contains(out, want) {
					t.Errorf("the summary lacks %q:\n%s", want, out)
				}
			}
			if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("%v %v", fi, err)
			}
			if out, err := run(t, "backup", "verify", file); err != nil || !strings.HasPrefix(out, "ok:") {
				t.Fatalf("verify: %v\n%s", err, out)
			}
			waitCommitted(t, srcDir, 3)
			srcHead := gitIn(t, srcDir, "rev-parse", "HEAD")

			// Restore into a new directory and database of the other kind.
			data2 := filepath.Join(tempDir(t), "restored")
			args = []string{"backup", "restore", file, "--data", data2}
			db2 := ""
			if to == "postgres" {
				db2 = storetest.PostgresDSN(t, false)
				args = append(args, "--database", db2)
			}
			if out, err := run(t, args...); err != nil {
				t.Fatalf("restore: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(data2, backup.RestoringMarker)); err == nil {
				t.Error("the marker is left")
			}
			// Every restored HEAD is a commit that existed, and the repository is whole.
			dst := filepath.Join(data2, "spaces", s.sid)
			head := gitIn(t, dst, "rev-parse", "HEAD")
			gitIn(t, srcDir, "cat-file", "-e", head+"^{commit}")
			gitIn(t, dst, "fsck", "--connectivity-only", "--no-dangling")
			if st := gitIn(t, dst, "status", "--porcelain"); st != "" {
				t.Errorf("restored work tree: %s", st)
			}
			if head != srcHead {
				// The live pages written during the backup may be the difference: the
				// restored HEAD must then be an ancestor of the source's.
				gitIn(t, srcDir, "merge-base", "--is-ancestor", head, srcHead)
			}

			// Start the server on it: the same person signs in, the pages read back.
			s.srv.stop()
			srv2 := start(t, serveConfig{data: data2, database: db2, commitIdle: time.Hour, commitMax: time.Hour, draftIdle: time.Hour, draftMax: 2 * time.Hour})
			b2 := &browser{t: t, base: srv2.base}
			if code, r := b2.do("POST", "/api/login", map[string]any{"identifier": s.name, "password": backupPassword}); code != 200 {
				t.Fatalf("sign in: %d %v", code, r)
			}
			for title, id := range ids {
				code, r := b2.do("GET", "/api/spaces/"+s.sid+"/pages/"+id, nil)
				if code != 200 || !strings.Contains(fmt.Sprint(r["body"]), "body of page") {
					t.Errorf("%s: %d %v", title, code, r)
				}
			}
			if code, r := b2.do("GET", "/api/drop", nil); code != 200 || !strings.Contains(fmt.Sprint(r), "carried over") {
				t.Errorf("drop: %d %v", code, r)
			}
		})
	}
}

func hasPG() bool {
	for _, b := range storetest.Backends() {
		if b == "postgres" {
			return true
		}
	}
	return false
}

func hasSQLite() bool {
	for _, b := range storetest.Backends() {
		if b == "sqlite" {
			return true
		}
	}
	return false
}

func TestBackupOfflineAndRefusals(t *testing.T) {
	needGit(t)
	t.Parallel()
	s := startSite(t, "sqlite")
	s.addPage("One", "one\n")
	waitCommitted(t, filepath.Join(s.data, "spaces", s.sid), 1)
	dir := tempDir(t)
	file := filepath.Join(dir, "off.zip")

	// While the server runs, --offline is refused with the lock's own message.
	if _, err := run(t, "backup", "create", "--data", s.data, "-o", file, "--offline", "--fast", "--quiet"); err == nil || !strings.Contains(err.Error(), "another PetalBook process") {
		t.Fatalf("offline beside a server: %v", err)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("a refused backup left a file")
	}
	if err := s.srv.stop(); err != nil {
		t.Fatal(err)
	}
	// (Waiting a moment: a git child that another test forked while the server held the
	// lock keeps the lock until it execs.)
	if out, err := run(t, "backup", "create", "--data", s.data, "-o", file, "--offline", "--lock-wait", "10s", "--fast", "--quiet"); err != nil || out != "" {
		t.Fatalf("offline after stop: %v %q", err, out)
	}
	// An existing file is not replaced without --overwrite.
	if _, err := run(t, "backup", "create", "--data", s.data, "-o", file, "--fast", "--quiet"); err == nil || !strings.Contains(err.Error(), "--overwrite") {
		t.Errorf("existing file: %v", err)
	}
	if _, err := run(t, "backup", "create", "--data", s.data, "-o", file, "--fast", "--quiet", "--overwrite"); err != nil {
		t.Errorf("--overwrite: %v", err)
	}
	// A directory that is not a data directory: nothing is made in it.
	empty := tempDir(t)
	if _, err := run(t, "backup", "create", "--data", empty, "-o", filepath.Join(dir, "none.zip"), "--fast", "--quiet"); err == nil {
		t.Error("an empty directory was backed up")
	}
	if ents, _ := os.ReadDir(empty); len(ents) != 0 {
		t.Errorf("backup made %v in the directory it was asked about", ents)
	}

	// Restore refuses a directory with something in it, and a database that has a schema.
	if _, err := run(t, "backup", "restore", file, "--data", s.data); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("restore into a used directory: %v", err)
	}
	if _, err := run(t, "backup", "restore", file, "--data", filepath.Join(tempDir(t), "d"), "--database", filepath.Join(s.data, "petalbook.db")); err == nil {
		t.Error("restore into an existing database")
	}

	// serve refuses a directory whose restore did not finish.
	marked := filepath.Join(tempDir(t), "marked")
	os.MkdirAll(marked, 0o755)
	os.WriteFile(filepath.Join(marked, backup.RestoringMarker), nil, 0o600)
	err := runServe(context.Background(), serveConfig{data: marked, listen: "127.0.0.1:0", logger: nil})
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("serve on a marked directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(marked, "petalbook.db")); err == nil {
		t.Error("serve made a database in a marked directory")
	}
}

func TestBackupStreamAndVerifyExitCode(t *testing.T) {
	needGit(t)
	t.Parallel()
	s := startSite(t, "sqlite")
	s.addPage("One", "one\n")
	waitCommitted(t, filepath.Join(s.data, "spaces", s.sid), 1)
	stdout, stderr, err := runSplit(t, "backup", "create", "--data", s.data, "-o", "-", "--fast")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stdout, "PK") || strings.Contains(stdout, "backup written") {
		t.Fatalf("standard output is not the bare ZIP (%d bytes)", len(stdout))
	}
	if !strings.Contains(stderr, "backup written to standard output") {
		t.Errorf("stderr: %s", stderr)
	}
	good := filepath.Join(tempDir(t), "stream.zip")
	os.WriteFile(good, []byte(stdout), 0o600)
	if _, _, err := runSplit(t, "backup", "verify", good); err != nil {
		t.Fatalf("a whole stream: %v", err)
	}
	// A cut-off stream, and a damaged file: exit status 1 and the reason on stderr.
	for name, data := range map[string][]byte{"cut": []byte(stdout[:len(stdout)/2]), "flipped": flipInEntry(t, []byte(stdout), "db/users.rows")} {
		p := filepath.Join(tempDir(t), name+".zip")
		os.WriteFile(p, data, 0o600)
		_, errOut, err := runSplit(t, "backup", "verify", p)
		var ee exitError
		if !errors.As(err, &ee) || ee.code != 1 || !strings.Contains(errOut, "invalid") {
			t.Errorf("%s: %v %q", name, err, errOut)
		}
		if _, err := run(t, "backup", "restore", p, "--data", filepath.Join(tempDir(t), "d")); err == nil {
			t.Errorf("%s was restored", name)
		}
	}
}

// flipInEntry flips one bit inside the stored data of an entry of a ZIP.
func flipInEntry(t *testing.T, zipBytes []byte, name string) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == name {
			off, err := f.DataOffset()
			if err != nil {
				t.Fatal(err)
			}
			c := append([]byte(nil), zipBytes...)
			c[off+int64(f.CompressedSize64)/2] ^= 0x20
			return c
		}
	}
	t.Fatalf("no entry %s", name)
	return nil
}

func TestBackupHelp(t *testing.T) {
	t.Parallel()
	out, err := run(t, "backup", "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"secret key", "0600", "age", "last commit", "--offline", "referenced", "PostgreSQL", "reported", "limited time"} {
		if !strings.Contains(out, want) {
			t.Errorf("the help does not mention %q", want)
		}
	}
	for _, sub := range []string{"create", "verify", "restore", "held", "release"} {
		if !strings.Contains(out, sub) {
			t.Errorf("the help does not list %s", sub)
		}
	}
}
