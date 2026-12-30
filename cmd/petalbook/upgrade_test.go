package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/backup"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A later version started on the data of this one: it upgrades the database, keeps a copy
// and serves what was there; this one is then refused on it, the server and the commands.
func TestServeUpgradesTheDatabaseOfAnEarlierVersion(t *testing.T) {
	needGit(t)
	if _, err := exec.LookPath("gunzip"); err != nil {
		t.Skip("gunzip is not installed")
	}
	t.Parallel()
	copyName := fmt.Sprintf("schema-%d.db.gz", store.ThisSchema().Version())
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := startSite(t, backend)
			id := s.addPage("Kept", "over the upgrade\n")
			if err := s.srv.stop(); err != nil {
				t.Fatal(err)
			}
			c := serveConfig{data: s.data, database: s.db, schema: storetest.Later(t), upgradeCopy: true}
			later := start(t, c)
			s.b.base = later.base
			if code, r := s.b.do("GET", "/api/spaces/"+s.sid+"/pages/"+id, nil); code != 200 {
				t.Errorf("the page after the upgrade: %d %v", code, r)
			}
			checkDecided(t, s.data)
			for _, want := range []string{"is upgraded before the server starts", copyName, `step="a rule for groups"`, "the database is upgraded"} {
				if !strings.Contains(later.log.String(), want) {
					t.Errorf("the log does not say %q:\n%s", want, later.log)
				}
			}
			if err := later.stop(); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(s.data, backup.UpgradeCopies, copyName)
			if _, err := os.Stat(kept); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := runServe(ctx, serveConfig{data: s.data, database: s.db, listen: "127.0.0.1:0", lockWait: 10 * time.Second})
			if !errors.Is(err, store.ErrNewer) {
				t.Errorf("the version before on it: %v", err)
			}
			args := []string{"user", "list", "--data", s.data}
			if s.db != "" {
				args = append(args, "--database", s.db)
			}
			if _, err := run(t, args...); err == nil || !strings.Contains(err.Error(), "newer version of PetalBook") {
				t.Errorf("a command of the version before: %v", err)
			}
			// Going back, as the README says: the copy becomes petalbook.db.
			db := filepath.Join(s.data, "petalbook.db")
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err := os.Remove(db + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			raw, err := exec.Command("gunzip", "-c", kept).Output()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(db, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			back := start(t, serveConfig{data: s.data})
			s.b.base = back.base
			if code, r := s.b.do("GET", "/api/spaces/"+s.sid+"/pages/"+id, nil); code != 200 {
				t.Errorf("the page on the copy: %d %v", code, r)
			}
		})
	}
}
