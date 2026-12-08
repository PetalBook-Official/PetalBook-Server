package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// The server on one space (--space) holds the space's lock, so a lock file
// git left in a crash long ago is removed when it opens the space, as in
// accounts mode, unless a git works in the folder.
func TestSingleUserRemovesStaleGitLocks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("elsewhere any git on the machine (another test's) keeps the locks")
	}
	dir := filepath.Join(tempDir(t), "notes")
	c := serveConfig{space: dir, committer: "T <t@example.test>", commitIdle: time.Hour, commitMax: time.Hour, draftIdle: time.Hour, draftMax: 2 * time.Hour}
	if err := start(t, c).stop(); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	srv := start(t, c)
	if _, err := os.Stat(lock); err == nil {
		t.Fatalf("the stale index.lock is still there\n%s", srv.log)
	}
}
