package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const inUse = "another PetalBook process is using the directory"

func TestSecondServeOnTheSameDataDirectoryWaitsThenExits(t *testing.T) {
	needGit(t)
	data := filepath.Join(tempDir(t), "data")
	first := start(t, serveConfig{data: data, commitIdle: time.Hour, commitMax: time.Hour})
	began := time.Now()
	_, err := run(t, "serve", "--data", data, "--listen", "127.0.0.1:0", "--lock-wait", "700ms")
	if err == nil || !strings.Contains(err.Error(), inUse) {
		t.Fatalf("%v", err)
	}
	if time.Since(began) < 600*time.Millisecond {
		t.Fatalf("gave up after %v, before --lock-wait", time.Since(began))
	}
	// The lock file is in the data directory.
	if _, err := os.Stat(filepath.Join(data, ".petalbook-lock")); err != nil {
		t.Fatal(err)
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestServeWaitsForTheOldProcessOfARestart(t *testing.T) {
	needGit(t)
	data := filepath.Join(tempDir(t), "data")
	first := start(t, serveConfig{data: data, commitIdle: time.Hour, commitMax: time.Hour})
	go func() {
		time.Sleep(700 * time.Millisecond)
		first.stop()
	}()
	// Held by the first when this starts; ready once the first has stopped.
	second := start(t, serveConfig{data: data, lockWait: 30 * time.Second, commitIdle: time.Hour, commitMax: time.Hour})
	if err := second.stop(); err != nil {
		t.Fatal(err)
	}
}

func TestSecondServeOnTheSameSpaceExitsAndTheLockIsNotInTheWorkTree(t *testing.T) {
	needGit(t)
	dir := filepath.Join(tempDir(t), "notes")
	first := start(t, serveConfig{space: dir, committer: "T <t@example.test>", commitIdle: time.Hour, commitMax: time.Hour})
	_, err := run(t, "serve", "--space", dir, "--listen", "127.0.0.1:0", "--lock-wait", "0")
	if err == nil || !strings.Contains(err.Error(), inUse) {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", ".petalbook-lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".petalbook-lock")); err == nil {
		t.Fatal("the lock file is in the work tree")
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
}

// The commands of petalbook user, security, token and draft work on the state
// database only and are meant to run beside the server (see "petalbook user
// --help"): they do not take the lock, so a running server does not stop them.
func TestAdminCommandsStillWorkWhileServeHoldsTheDirectory(t *testing.T) {
	needGit(t)
	data := filepath.Join(tempDir(t), "data")
	first := start(t, serveConfig{data: data, commitIdle: time.Hour, commitMax: time.Hour})
	if _, err := run(t, "user", "list", "--data", data); err != nil {
		t.Fatalf("user list while serving: %v", err)
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
}
