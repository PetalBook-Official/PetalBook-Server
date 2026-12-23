package spaces

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// oldBase leaves in sp a text kept for merging two days ago, and returns its file.
func oldBase(t *testing.T, sp *space.Space) string {
	t.Helper()
	dir := filepath.Join(sp.StateDir(), "merge-bases")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "0123456789abcdef0123456789-0000000000000000000000000000000000000000")
	if err := os.WriteFile(name, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(name, at, at); err != nil {
		t.Fatal(err)
	}
	return name
}

// The texts kept for merging go after a day also in a space that stays open.
func TestOpenSpacesDropOldMergeBases(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u := addUser(t, st, "U1", "kazuha")
		a, err := m.Create(ctx, u.ID, "A")
		if err != nil {
			t.Fatal(err)
		}
		h, err := m.Open(ctx, u, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		name := oldBase(t, h.Space)
		m.Trim()
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("the old text is still there: %v", err)
		}
	})
}

func TestTheSingleSpaceDropsOldMergeBases(t *testing.T) {
	t.Parallel()
	needGit(t)
	sp, err := space.Open(space.Options{Root: filepath.Join(t.TempDir(), "s"), Name: "Mine", CommitIdle: time.Hour, CommitMax: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	m, err := NewSingle(ctx, storetest.Open(t, "sqlite"), sp, nil)
	if err != nil {
		t.Fatal(err)
	}
	name := oldBase(t, sp)
	m.Trim()
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("the old text is still there: %v", err)
	}
}
