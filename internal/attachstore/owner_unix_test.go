//go:build linux

package attachstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const ownerHelper = "ATTACHSTORE_OWNER_HELPER"

// TestOwnerHelper is root, or the server's user, in TestALockRootTookFirst. It works in
// the current folder: the server's user may not come to it from above.
func TestOwnerHelper(t *testing.T) {
	const server = 7
	step := os.Getenv(ownerHelper)
	if step == "" {
		t.Skip("only run by TestALockRootTookFirst")
	}
	be := func() {
		for _, err := range []error{syscall.Setgroups(nil), syscall.Setgid(server), syscall.Setuid(server)} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch step {
	case "make": // the server makes the folder; the files of the lock are not there yet
		if err := os.Chown(".", server, server); err != nil {
			t.Fatal(err)
		}
		be()
		if _, err := Open("attachments", Options{New: true}); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{lockFile, turnFile} {
			os.Remove(filepath.Join("attachments", name))
		}
	case "backup", "sweep":
		if step == "sweep" {
			be()
		}
		id, err := (&Store{dir: "attachments"}).readID()
		if err != nil {
			t.Fatal(err)
		}
		s, err := Open("attachments", Options{StoreID: id})
		if err != nil {
			t.Fatal(err)
		}
		take := s.ShareDeletes
		if step == "sweep" {
			take = s.LockDeletes
		}
		l, err := take(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Release(); err != nil {
			t.Fatal(err)
		}
	case "link": // a file of root's with another name is not given away
		if err := os.WriteFile("roots", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join("attachments", lockFile))
		if err := os.Link("roots", filepath.Join("attachments", lockFile)); err != nil {
			t.Fatal(err)
		}
		f, err := openLockFile(filepath.Join("attachments", lockFile))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		fi, err := os.Stat("roots")
		if err != nil || fi.Sys().(*syscall.Stat_t).Uid != 0 {
			t.Fatalf("given to another: %+v %v", fi, err)
		}
	case "clean":
		if err := os.RemoveAll("attachments"); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(".", 0, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// A backup that root makes before the first delete leaves a lock the server can take.
func TestALockRootTookFirst(t *testing.T) {
	t.Parallel()
	// (Some systems, those of GitHub's checks among them, make the namespace and give no rights in it.)
	probe := exec.Command("unshare", "-r", "--map-auto", "sh", "-c", "chown 7:7 . && chown 0:0 .")
	probe.Dir = t.TempDir()
	if err := probe.Run(); err != nil {
		t.Skip("needs a user namespace with several users: ", err)
	}
	dir := t.TempDir()
	run := func(step string) {
		t.Helper()
		cmd := exec.Command("unshare", "-r", "--map-auto", os.Args[0], "-test.run=^TestOwnerHelper$")
		cmd.Dir, cmd.Env = dir, append(os.Environ(), ownerHelper+"="+step)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", step, err, out)
		}
	}
	defer run("clean")
	for _, step := range []string{"make", "backup", "sweep", "link"} {
		run(step)
	}
}
