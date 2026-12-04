package localstate_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"petalbook.app/server/internal/localstate"
	"petalbook.app/server/internal/userstate"
	"petalbook.app/server/internal/userstate/userstatetest"
)

var ctx = context.Background()

// The file keeps state as the server's database does: the same suite runs on both.
func TestConformsToUserstate(t *testing.T) {
	t.Parallel()
	userstatetest.Run(t, func(t *testing.T) userstatetest.Backend {
		s, err := localstate.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return userstatetest.Backend{Q: s.Q(), Tx: s.Tx}
	})
}

func TestTheFileKeepsItsStateAndItsVersion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "local.db")
	s, err := localstate.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := userstate.PutDraft(ctx, s.Q(), userstate.Draft{SpaceID: "default", PageID: "P", UserID: "local", BaseRev: "r", Meta: "{}", Body: "b", Updated: time.Now()}, "", time.Minute, time.Hour); err != nil {
		t.Fatal(err)
	}
	made := time.Date(2026, 12, 1, 1, 2, 3, 4000000, time.UTC)
	if c, err := s.Created(ctx, made); err != nil || !c.Equal(made) {
		t.Fatalf("created: %v %v", c, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = localstate.Open(ctx, path)
	if err != nil {
		t.Fatalf("opened again: %v", err)
	}
	if d, err := userstate.GetDraft(ctx, s.Q(), "default", "P", "local"); err != nil || d.Body != "b" {
		t.Fatalf("the draft is kept: %v %v", d, err)
	}
	if c, err := s.Created(ctx, made.Add(time.Hour)); err != nil || !c.Equal(made) {
		t.Fatalf("created is kept from the first time: %v %v", c, err)
	}
	var v int
	if err := s.Q().QueryRow(ctx, `PRAGMA user_version`).Scan(&v); err != nil || v != localstate.Version {
		t.Fatalf("user_version %d %v", v, err)
	}
	s.Close()

	// A file of another version is refused and left as it is.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := localstate.Open(ctx, path); err == nil || !strings.Contains(err.Error(), "version 99") {
		t.Fatalf("a newer file: %v", err)
	}
}

func TestAFileThatIsNotAnEnginesIsRefused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "other.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE users (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := localstate.Open(ctx, path); err == nil || !strings.Contains(err.Error(), "not an engine's state") {
		t.Fatalf("%v", err)
	}
	if _, err := localstate.Open(ctx, ""); err == nil {
		t.Fatal("no path")
	}
}
