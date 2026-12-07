package assetrepo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/assetcache"
)

// FetchTo puts the contents in files of a directory, in one request for what
// the cache does not have, and leaves the cache as it was.
func TestFetchToWritesFilesAndLeavesTheCache(t *testing.T) {
	run := &countRunner{}
	cache := newCache(t)
	r := openRepo(t, "back", remoteWith(t, 12), cache, run)
	var rels []string
	for rel := range r.Files() {
		rels = append(rels, rel)
	}
	// One file is in the cache already: it is copied from there.
	if f, _, err := r.Open(context.Background(), rels[0]); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	run.reset(nil)
	dir := t.TempDir()
	got, err := r.FetchTo(context.Background(), rels, dir)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := run.counts(); n != 1 {
		t.Errorf("%d fetches for 12 files", n)
	}
	if len(got) != len(rels) {
		t.Fatalf("%d files for %d", len(got), len(rels))
	}
	files := r.Files()
	for _, f := range got {
		b, err := os.ReadFile(f.Path)
		if err != nil || gitstore.BlobID(b) != files[f.Rel] || f.ID != files[f.Rel] || f.Size != int64(len(b)) {
			t.Fatalf("%s: %v", f.Rel, err)
		}
		if filepath.Dir(f.Path) != dir {
			t.Errorf("%s is outside the directory", f.Path)
		}
	}
	if cache.Has("back", files[rels[1]]) && cache.Has("back", files[rels[2]]) {
		t.Error("the files went through the cache")
	}
}

// A file larger than the cache's budget can be fetched all the same, and the
// memory it takes is a buffer, not the file.
func TestFetchToAFileLargerThanTheCache(t *testing.T) {
	remote := bigRemote(t, 40<<20)
	cache, err := assetcache.Open(assetcache.Options{Dir: t.TempDir(), Budget: func() int64 { return 1 << 20 }})
	if err != nil {
		t.Fatal(err)
	}
	r := openRepo(t, "big", remote, cache, nil)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got, err := r.FetchTo(context.Background(), []string{"p/big.bin"}, t.TempDir())
	runtime.ReadMemStats(&after)
	if err != nil || len(got) != 1 || got[0].Size != 40<<20 {
		t.Fatalf("%v %+v", err, got)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 10<<20 {
		t.Errorf("allocated %d MiB for 40 MiB", n>>20)
	}
	// What the contents are.
	f, _ := os.Open(got[0].Path)
	defer f.Close()
	if id, err := gitstore.BlobIDFrom(f, got[0].Size); err != nil || id != got[0].ID {
		t.Errorf("%v %s", err, id)
	}
}

// bigRemote is a bare repository with one file of size bytes.
func bigRemote(t *testing.T, size int) string {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "remote.git")
	os.MkdirAll(remote, 0o755)
	g := func(in *bytes.Buffer, args ...string) {
		c := exec.Command("git", append([]string{"-C", remote}, args...)...)
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
		if in != nil {
			c.Stdin = in
		}
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	g(nil, "init", "--bare", "-q", "-b", "main")
	g(nil, "config", "uploadpack.allowFilter", "true")
	g(nil, "config", "uploadpack.allowAnySHA1InWant", "true")
	var in bytes.Buffer
	in.WriteString("commit refs/heads/main\ncommitter T <t@x> 0 +0000\ndata 1\nx\n")
	fmt.Fprintf(&in, "M 100644 inline p/big.bin\ndata %d\n", size)
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i * 7)
	}
	in.Write(body)
	in.WriteString("\n")
	g(&in, "fast-import", "--quiet")
	return remote
}
