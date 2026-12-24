package assetrepo

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"testing"
	"time"

	"petalbook.app/server/internal/assetcache"
)

// A page with fifty pictures and the smallest cache: one request brings them
// all, and all of them can be read, more than the cache holds as they are.
func TestFiftyPicturesAndASmallCache(t *testing.T) {
	const budget = 16 << 20
	// Long enough that a busy machine starts all fifty reads within it.
	old := batchWindow
	batchWindow = 300 * time.Millisecond
	t.Cleanup(func() { batchWindow = old })
	for _, mode := range []string{assetcache.ModeSmall, assetcache.ModeNone} {
		t.Run(mode, func(t *testing.T) {
			cache, err := assetcache.Open(assetcache.Options{Dir: t.TempDir(), Budget: func() int64 { return budget },
				Rule: func() assetcache.Rule { return assetcache.Rule{Mode: mode, MaxFile: 5 << 20, Days: 7} }})
			if err != nil {
				t.Fatal(err)
			}
			remote := remoteWith(t, 0)
			var in bytes.Buffer
			in.WriteString("commit refs/heads/main\ncommitter T <t@x> 0 +0000\ndata 1\nx\nfrom refs/heads/main^0\n")
			for i := 0; i < 50; i++ {
				body := fmt.Sprintf("%0500000d", i)
				fmt.Fprintf(&in, "M 100644 inline p/f%d.png\ndata %d\n%s\n", i, len(body), body)
			}
			c := exec.Command("git", "-C", remote, "fast-import", "--quiet")
			c.Stdin = &in
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			run := &netRunner{}
			r := openRepo(t, "fifty", remote, cache, run)
			run.reset()
			for i, err := range openAll(r, relsOf(r)) {
				if err != nil {
					t.Fatalf("%d: %v", i, err)
				}
			}
			if n, what := run.total(); n != 1 {
				t.Fatalf("%d requests %s", n, what)
			}
			if n := cache.Total(); n > budget || mode == assetcache.ModeNone && n != 0 {
				t.Fatalf("the cache holds %d", n)
			}
			// The sizes are known from now on, also when the contents are gone.
			cache.DropSpace("fifty")
			if info, _ := r.Lookup("p/f0.png"); info.Size != 500000 {
				t.Fatalf("size %d", info.Size)
			}
			// A size that proves wrong is unknown again, and learned anew.
			info, _ := r.Lookup("p/f0.png")
			r.Forget(info.ID)
			if info, _ := r.Lookup("p/f0.png"); info.Size != -1 {
				t.Fatalf("size %d after it was taken back", info.Size)
			}
			// More than the cache may hold, a file is read all the same.
			f, _, err := r.Open(context.Background(), "p/f1.png")
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
		})
	}
}
