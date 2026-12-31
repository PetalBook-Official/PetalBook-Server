package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// telling says whether a goroutine is in the hourly loop that tells of the last
// days for repositories.
func telling() bool {
	buf := make([]byte, 8<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "storagedue.(*Teller).Run(")
}

// The server looks once an hour while it serves, and no longer once it stopped.
// Not parallel: the goroutines looked at are the whole program's.
func TestServeRunsTheHourlyTellingUntilItStops(t *testing.T) {
	if telling() {
		t.Fatal("a server of another test is still telling")
	}
	srv := start(t, serveConfig{data: filepath.Join(tempDir(t), "data"), commitIdle: time.Hour, commitMax: time.Hour})
	for end := time.Now().Add(10 * time.Second); !telling(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("serve did not start the telling")
		}
	}
	if err := srv.stop(); err != nil {
		t.Fatal(err)
	}
	if telling() {
		t.Fatal("the telling outlived the server")
	}
}
