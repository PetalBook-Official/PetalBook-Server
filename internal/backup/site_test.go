package backup

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func init() {
	lowprio.KeepPriority(true)
	lowprio.IgnoreLoad(true)
}

// site is a small data directory with a state database: a local space with
// pages, an evicted one with its index, an archived one, one that has no clone
// at all, a recycle item with a space, a file in the drop area, a key.
type site struct {
	backend string
	data    string
	target  string
	st      *store.Store
	heads   map[string]string // space id -> HEAD at the time of building
}

func newSite(t *testing.T, backend string) *site {
	t.Helper()
	needGit(t)
	ctx := context.Background()
	s := &site{backend: backend, data: t.TempDir(), heads: map[string]string{}}
	s.target = storetest.Target(t, backend, true)
	st, err := store.Open(ctx, s.target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s.st = st
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := st.Q().Exec(ctx, q, a...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users(id, username, name, created) VALUES ('U1', 'ada', 'Ada', 1)`)
	for _, sp := range [][3]string{{"S1", "Notes", ""}, {"S2", "Evicted", "evicted"}, {"S3", "Archived", "archived"}, {"S4", "Gone", ""}} {
		exec(`INSERT INTO spaces(id, name, created, cache_state) VALUES (?, ?, 1, ?)`, sp[0], sp[1], sp[2])
	}
	exec(`INSERT INTO recycle_items(id, tenant_id, kind, deleted_at, space_id) VALUES ('R1', '0000000000', 'space', 1, 'S9')`)
	exec(`INSERT INTO recycle_items(id, tenant_id, kind, deleted_at, space_id, dirs) VALUES ('R2', '0000000000', 'space', 1, 'S8', '["space","cache"]')`)
	exec(`INSERT INTO recycle_items(id, tenant_id, kind, deleted_at, dirs) VALUES ('R3', '0000000000', 'tenant', 1, '[]')`)
	exec(`INSERT INTO drop_items(id, user_id, kind, name, bytes, created, fresh) VALUES ('D1', 'U1', 'file', 'a.txt', 5, 1, 1)`)
	exec(`INSERT INTO drop_items(id, user_id, kind, body, bytes, created, fresh) VALUES ('D2', 'U1', 'text', 'hello', 5, 1, 1)`)
	exec(`INSERT INTO site_records(key, value, updated) VALUES ('k', 'bad ' || 'text', 1)`)

	// S1: a clone with a few pages.
	repo := filepath.Join(s.data, "spaces", "S1")
	os.MkdirAll(repo, 0o755)
	g(t, repo, "init", "-q", "-b", "main", ".")
	for i := 0; i < 3; i++ {
		commitFile(t, repo, fmt.Sprintf("page%d.md", i), fmt.Sprintf("# page %d\n", i))
	}
	s.heads["S1"] = g(t, repo, "rev-parse", "HEAD")
	// R1: a space in the bin.
	rrepo := filepath.Join(s.data, "recycle", "R1", "space")
	os.MkdirAll(rrepo, 0o755)
	g(t, rrepo, "init", "-q", "-b", "main", ".")
	commitFile(t, rrepo, "old.md", "binned\n")
	s.heads["R1"] = g(t, rrepo, "rev-parse", "HEAD")
	// S2: an index only.
	cache := filepath.Join(s.data, "cache", "S2")
	os.MkdirAll(cache, 0o755)
	idx, err := sql.Open("sqlite", "file:"+filepath.Join(cache, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Exec(`CREATE TABLE pages(path TEXT, body TEXT); INSERT INTO pages VALUES ('a.md', 'indexed text')`); err != nil {
		t.Fatal(err)
	}
	idx.Close()
	// A journal on S1 that an online backup leaves out.
	os.MkdirAll(filepath.Join(s.data, "cache", "S1"), 0o755)
	// Plain files.
	write := func(rel, content string) {
		p := filepath.Join(s.data, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("drop/D1", "bytes")
	write("avatars/users/U1.png", "\x89PNG avatar")
	write("avatars/tenants/T1.webp", "RIFF avatar")
	write("known_hosts/S1", "host ssh-ed25519 AAAA\n")
	write("lost-git/L1/HEAD", "ref: refs/heads/main\n")
	write("published/ignored.html", "<p>derived</p>")
	write("exports/ignored.zip", "finished export")
	if _, err := secret.NewBox(s.data).Derive("x"); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *site) options(out string) CreateOptions {
	return CreateOptions{Data: s.data, Database: s.target, Out: out, Fast: true, Version: "test"}
}

// readZip opens a backup file and returns its entries by name.
func readZip(t *testing.T, path string) (*zip.ReadCloser, map[string]*zip.File) {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { zr.Close() })
	m := map[string]*zip.File{}
	for _, f := range zr.File {
		m[f.Name] = f
	}
	return zr, m
}

func zipJSON(t *testing.T, f *zip.File, v any) {
	t.Helper()
	rc, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	data, _ := io.ReadAll(rc)
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}
