package assetrepo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
)

// What the attachment repository does for the removal of attachments no page
// refers to: it removes a file only when the file is still what the caller
// judged, makes one commit on the latest state of the remote, and puts a
// removed file back from the remote's history.

var bo = gitstore.Identity{Name: "Bo", Email: "bo@example.test"}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Other", "-c", "user.email=o@example.test", "-c", "commit.gpgsign=false"}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// change commits files on the remote as somebody else (an empty content removes the file).
func change(t *testing.T, remote string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "other")
	gitOut(t, t.TempDir(), "clone", "-q", remote, dir)
	gitOut(t, dir, "checkout", "-q", "-B", "main")
	for rel, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if data == "" {
			os.Remove(p)
			continue
		}
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-qm", "other")
	gitOut(t, dir, "push", "-q", "origin", "main")
}

func tracked(t *testing.T, remote string) []string {
	t.Helper()
	out := gitOut(t, remote, "ls-tree", "-r", "--name-only", "main")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func TestAFileReplacedSinceItWasJudgedIsNotRemoved(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 3)
	r := openRepo(t, "sp", remote, newCache(t), nil)
	ctx := context.Background()
	// The caller looked at p/f0.bin and p/f1.bin; before the removal somebody
	// puts other contents at p/f0.bin: that is a different (new) file.
	change(t, remote, map[string]string{"p/f0.bin": "a new file at the old path"})
	commit, err := r.RemoveFiles(ctx, []string{"p/f0.bin", "p/f1.bin"}, "Remove 2 attachments", bo, bo)
	if err != nil || commit == "" {
		t.Fatalf("%q %v", commit, err)
	}
	if got := strings.Join(tracked(t, remote), ","); got != "p/f0.bin,p/f2.bin" {
		t.Fatalf("the attachment repository has %s", got)
	}
	if got := gitOut(t, remote, "show", "main:p/f0.bin"); got != "a new file at the old path" {
		t.Fatalf("the new file was touched: %q", got)
	}
}

func TestAFileTheCallerNeverSawIsNotRemoved(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 2)
	r := openRepo(t, "sp", remote, newCache(t), nil)
	ctx := context.Background()
	// A file arrives at a path the caller asked about while it was not there.
	change(t, remote, map[string]string{"p/new.bin": "arrived meanwhile"})
	commit, err := r.RemoveFiles(ctx, []string{"p/new.bin"}, "Remove an attachment", bo, bo)
	if err != nil || commit != "" {
		t.Fatalf("%q %v", commit, err)
	}
	if !contains(tracked(t, remote), "p/new.bin") {
		t.Fatal("a file nobody judged was removed")
	}
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}

func TestRemovingEveryFileLeavesAnEmptyRepositoryThatCanStillBeRestored(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 2)
	cache := newCache(t)
	r := openRepo(t, "sp", remote, cache, nil)
	ctx := context.Background()
	msg := space.RemovalMessage([]space.AttachmentFile{{Path: "assets/p/f0.bin"}, {Path: "assets/p/f1.bin"}}, "")
	commit, err := r.RemoveFiles(ctx, []string{"p/f0.bin", "p/f1.bin"}, msg, bo, bo)
	if err != nil || commit == "" {
		t.Fatalf("%q %v", commit, err)
	}
	if got := tracked(t, remote); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
	if r.Count() != 0 {
		t.Fatalf("the table has %d files", r.Count())
	}
	rs, err := r.Removals(ctx)
	if err != nil || len(rs) != 2 || rs[0].Commit != commit || rs[0].By != "Bo" {
		t.Fatalf("%+v %v", rs, err)
	}
	// The contents are not in the cache (never read): restoring fetches them.
	want := gitOut(t, remote, "rev-parse", "main~1:p/f0.bin")
	var files []space.AssetRestore
	for _, x := range rs {
		if x.Rel == "p/f0.bin" {
			files = append(files, space.AssetRestore{Rel: x.Rel, Commit: x.Commit})
		}
	}
	got, err := r.RestoreFiles(ctx, files, space.RestoreMessage([]space.AttachmentFile{{Path: "assets/p/f0.bin"}}, ""), bo, bo)
	if err != nil || got == "" {
		t.Fatalf("%q %v", got, err)
	}
	if id := gitOut(t, remote, "rev-parse", "main:p/f0.bin"); id != want {
		t.Fatalf("restored %s, was %s", id, want)
	}
	if _, ok := r.Lookup("p/f0.bin"); !ok {
		t.Fatal("the table does not have the restored file")
	}
	if r.Count() != 1 {
		t.Fatalf("the table has %d files", r.Count())
	}
	// It is there again, so it cannot be restored again, and nothing is pushed.
	tip := gitOut(t, remote, "rev-parse", "main")
	if _, err := r.RestoreFiles(ctx, files, "x", bo, bo); !errors.Is(err, space.ErrExists) {
		t.Fatalf("%v", err)
	}
	if gitOut(t, remote, "rev-parse", "main") != tip {
		t.Fatal("a refused restore pushed")
	}
}

func TestARestoreOfAFileTheCommitDidNotRemoveIsNotFound(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 2)
	r := openRepo(t, "sp", remote, newCache(t), nil)
	ctx := context.Background()
	commit, err := r.RemoveFiles(ctx, []string{"p/f0.bin"}, space.RemovalMessage([]space.AttachmentFile{{Path: "assets/p/f0.bin"}}, ""), bo, bo)
	if err != nil || commit == "" {
		t.Fatalf("%q %v", commit, err)
	}
	tip := gitOut(t, remote, "rev-parse", "main")
	_, err = r.RestoreFiles(ctx, []space.AssetRestore{{Rel: "p/never.bin", Commit: commit}}, "x", bo, bo)
	if !errors.Is(err, space.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	// Not a commit at all.
	if _, err = r.RestoreFiles(ctx, []space.AssetRestore{{Rel: "p/f0.bin", Commit: "--upload-pack=x"}}, "x", bo, bo); !errors.Is(err, space.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if gitOut(t, remote, "rev-parse", "main") != tip {
		t.Fatal("a refused restore pushed")
	}
}

func TestACleanupWithTheRemoteGoneRemovesNothing(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 2)
	r := openRepo(t, "sp", remote, newCache(t), nil)
	ctx := context.Background()
	if err := os.Rename(remote, remote+".away"); err != nil {
		t.Fatal(err)
	}
	_, err := r.RemoveFiles(ctx, []string{"p/f0.bin"}, "Remove an attachment", bo, bo)
	var ue *space.UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("want unavailable, got %v", err)
	}
	if _, ok := r.Lookup("p/f0.bin"); !ok {
		t.Fatal("the table lost the file")
	}
	if err := os.Rename(remote+".away", remote); err != nil {
		t.Fatal(err)
	}
	if !contains(tracked(t, remote), "p/f0.bin") {
		t.Fatal("the file went")
	}
}

func TestACleanupOnAClosedRepositoryDoesNothing(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 1)
	r := openRepo(t, "sp", remote, newCache(t), nil)
	r.CloseWait()
	ctx := context.Background()
	var ue *space.UnavailableError
	if _, err := r.RemoveFiles(ctx, []string{"p/f0.bin"}, "x", bo, bo); !errors.As(err, &ue) {
		t.Fatalf("%v", err)
	}
	if _, err := r.RestoreFiles(ctx, []space.AssetRestore{{Rel: "p/f0.bin", Commit: strings.Repeat("a", 40)}}, "x", bo, bo); !errors.As(err, &ue) {
		t.Fatalf("%v", err)
	}
	if !contains(tracked(t, remote), "p/f0.bin") {
		t.Fatal("the file went")
	}
}

func TestListingAndAddedFollowTheTable(t *testing.T) {
	t.Parallel()
	remote := remoteWith(t, 3)
	cache := newCache(t)
	r := openRepo(t, "sp", remote, cache, nil)
	ctx := context.Background()
	ls := r.Listing()
	if len(ls) != 3 || ls[0].Rel != "p/f0.bin" {
		t.Fatalf("%+v", ls)
	}
	added, err := r.Added(ctx)
	if err != nil || len(added) != 3 || !added["p/f1.bin"].Equal(added["p/f0.bin"]) || added["p/f0.bin"].Year() != 1970 {
		t.Fatalf("%v %v", added, err)
	}
	// A file added again later is as old as its last adding.
	change(t, remote, map[string]string{"p/late.bin": "late"})
	if _, _, err := r.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	added, _ = r.Added(ctx)
	if added["p/late.bin"].Year() < 2026 || len(added) != 4 {
		t.Fatalf("%v", added)
	}
	// The size is the cached one when there is one, else not known (0 in the listing).
	f, _, err := r.Open(ctx, "p/late.bin")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, l := range r.Listing() {
		want := int64(0)
		if l.Rel == "p/late.bin" {
			want = 4
		}
		if l.Bytes != want {
			t.Fatalf("%s: %d bytes, want %d", l.Rel, l.Bytes, want)
		}
	}
}
