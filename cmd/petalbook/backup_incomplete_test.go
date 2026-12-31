package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func exitCode(err error) int {
	var ee exitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.code
	}
	return 1
}

// A backup that lacks a space, or the key, says so to everyone who handles it, also with
// --quiet, and has an exit status of its own.
func TestAnIncompleteBackupIsTold(t *testing.T) {
	needGit(t)
	t.Setenv("PETALBOOK_SECRET_KEY", "")
	s := startSite(t, "sqlite")
	s.addPage("One", "one\n")
	waitCommitted(t, filepath.Join(s.data, "spaces", s.sid), 1)
	if err := s.srv.stop(); err != nil {
		t.Fatal(err)
	}
	dir := tempDir(t)
	step := func(name string, args ...string) (string, int) {
		t.Helper()
		stdout, stderr, err := runSplit(t, args...)
		if err != nil && exitCode(err) == 1 {
			t.Fatalf("%s: %v\n%s", name, err, stderr)
		}
		if strings.Contains(stdout, "missing:") {
			t.Errorf("%s: a problem on standard output: %s", name, stdout)
		}
		return stderr, exitCode(err)
	}
	all := func(name string) (told []string, codes []int) {
		file := filepath.Join(dir, name+".zip")
		for _, args := range [][]string{
			{"backup", "create", "--data", s.data, "-o", file, "--fast", "--quiet"},
			{"backup", "verify", file, "--quiet"},
			{"backup", "restore", file, "--data", filepath.Join(dir, name), "--quiet"},
		} {
			out, code := step(name+" "+args[1], args...)
			told, codes = append(told, out), append(codes, code)
		}
		return told, codes
	}
	if told, codes := all("whole"); strings.Join(told, "") != "" || fmt.Sprint(codes) != "[0 0 0]" {
		t.Errorf("a whole backup: %v %q", codes, told)
	}

	key := filepath.Join(s.data, "secret.key")
	if err := os.Rename(key, key+".away"); err != nil {
		t.Fatal(err)
	}
	told, codes := all("nokey")
	for i, out := range told {
		if !strings.Contains(out, "secret.key") {
			t.Errorf("step %d does not tell that the key is not in it: %q", i, out)
		}
	}
	if fmt.Sprint(codes) != "[0 0 0]" {
		t.Errorf("a backup of a site whose key is kept apart: %v", codes)
	}
	os.Rename(key+".away", key)

	st, err := store.Open(context.Background(), filepath.Join(s.data, "petalbook.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Q().Exec(context.Background(), `INSERT INTO spaces(id, name, created, attachments) VALUES ('LOST', 'Lost', 1, 'git')`)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	told, codes = all("lost")
	for i, out := range told {
		if !strings.Contains(out, "missing: space LOST") {
			t.Errorf("step %d does not name the missing space: %q", i, out)
		}
	}
	if fmt.Sprint(codes) != "[3 3 3]" {
		t.Errorf("an incomplete backup: %v", codes)
	}

	// An attachment on the server's disk whose file is gone.
	st, err = store.Open(context.Background(), filepath.Join(s.data, "petalbook.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DELETE FROM spaces WHERE id = 'LOST'`,
		`INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created) VALUES ('00112233445566778899aabbccddeeff', '` + s.sid + `', 'gone.png', 'disk', 'live', 3, 'b', 's', 1)`,
	} {
		if _, err := st.Q().Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	files, err := attachstore.Open(filepath.Join(s.data, "attachments"), attachstore.Options{New: true})
	if err == nil {
		_, err = st.Q().Exec(context.Background(), `INSERT INTO attachment_store(id, store_id) VALUES (1, ?)`, files.ID())
	}
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	told, codes = all("attachment")
	for i, out := range told {
		if !strings.Contains(out, "missing: attachment gone.png of space "+s.sid) {
			t.Errorf("step %d does not name the missing attachment: %q", i, out)
		}
	}
	if fmt.Sprint(codes) != "[3 3 3]" {
		t.Errorf("a backup without an attachment: %v", codes)
	}
	if _, err := attachstore.Open(filepath.Join(dir, "attachment", "attachments"), attachstore.Options{StoreID: files.ID()}); err != nil {
		t.Errorf("the restored folder: %v", err)
	}
}

// A space that was deleted before the backup is brought back from the bin of the restored
// server, before and after the release, and its page is read.
func TestARestoredServerBringsSpacesBackFromTheBin(t *testing.T) {
	needGit(t)
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := startSite(t, backend)
			type binned struct{ space, page, item string }
			var bin []binned
			for i := range 2 {
				code, r := s.b.do("POST", "/api/spaces", map[string]any{"name": fmt.Sprintf("Binned %d", i)})
				if code != 201 {
					t.Fatalf("%d %v", code, r)
				}
				id := r["id"].(string)
				code, r = s.b.do("POST", "/api/spaces/"+id+"/pages", map[string]any{"meta": map[string]any{"title": "Inside"}, "body": "text in the bin\n"})
				if code != 201 {
					t.Fatalf("%d %v", code, r)
				}
				bin = append(bin, binned{space: id, page: r["id"].(string)})
				if code, r := s.b.do("DELETE", "/api/admin/spaces/"+id, map[string]any{}); code >= 300 {
					t.Fatalf("delete: %d %v", code, r)
				}
			}
			code, r := s.b.do("GET", "/api/admin/recycle", nil)
			if code != 200 {
				t.Fatalf("%d %v", code, r)
			}
			for _, v := range r["items"].([]any) {
				it := v.(map[string]any)
				for i := range bin {
					if fmt.Sprint(it) != "" && strings.Contains(fmt.Sprint(it), bin[i].space) {
						bin[i].item = it["id"].(string)
					}
				}
			}
			file, data2, db2 := filepath.Join(tempDir(t), "site.zip"), filepath.Join(tempDir(t), "restored"), ""
			create := []string{"backup", "create", "--data", s.data, "-o", file, "--fast"}
			restore := []string{"backup", "restore", file, "--data", data2}
			release := []string{"backup", "release", "--data", data2}
			if backend == "postgres" {
				db2 = storetest.PostgresDSN(t, false)
				create, restore, release = append(create, "--database", s.db), append(restore, "--database", db2), append(release, "--database", db2)
			}
			for _, args := range [][]string{create, restore} {
				if out, err := run(t, args...); err != nil {
					t.Fatalf("%v: %v\n%s", args[:2], err, out)
				}
			}
			s.srv.stop()
			srv := start(t, serveConfig{data: data2, database: db2, commitIdle: 30 * time.Millisecond, commitMax: 100 * time.Millisecond, draftIdle: time.Hour, draftMax: 2 * time.Hour})
			b := &browser{t: t, base: srv.base}
			if code, r := b.do("POST", "/api/login", map[string]any{"identifier": s.name, "password": backupPassword}); code != 200 {
				t.Fatalf("sign in: %d %v", code, r)
			}
			for i, x := range bin {
				if i == 1 {
					if out, err := run(t, release...); err != nil {
						t.Fatalf("%v %s", err, out)
					}
				}
				if code, r := b.do("POST", "/api/admin/recycle/"+x.item+"/restore", map[string]any{}); code != 200 {
					t.Errorf("bringing back space %d: %d %v", i, code, r)
					continue
				}
				if code, r := b.do("GET", "/api/spaces/"+x.space+"/pages/"+x.page, nil); code != 200 || !strings.Contains(fmt.Sprint(r["body"]), "text in the bin") {
					t.Errorf("its page: %d %v", code, r)
				}
			}
		})
	}
}
