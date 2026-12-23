package assetrepo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A partial clone, one that never fetched and one whose remote is gone are all
// whole: only what is wrong with the files of the clone counts.
func TestOnlyADamagedCloneIsFoundDamaged(t *testing.T) {
	ctx := context.Background()
	remote := remoteWith(t, 3)
	r := openRepo(t, "s", remote, newCache(t), nil)
	if what := r.Damage(ctx); what != "" {
		t.Fatalf("a partial clone: %s", what)
	}
	if err := os.Rename(remote, remote+".gone"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Refresh(ctx, true); err == nil {
		t.Fatal("fetched from a remote that is gone")
	}
	if what := r.Damage(ctx); what != "" {
		t.Fatalf("with the remote gone: %s", what)
	}
	fresh, err := Open(ctx, Options{Space: "f", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), AllowUnsafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if what := fresh.Damage(ctx); what != "" {
		t.Fatalf("a clone that never fetched: %s", what)
	}
}

// Git takes a directory with an empty HEAD for none and uses the repository
// above it: nothing is written there.
func TestACloneWithAnEmptyHeadLeavesARepositoryAboveItAlone(t *testing.T) {
	ctx := context.Background()
	above := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", above).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	config, err := os.ReadFile(filepath.Join(above, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	o := Options{Space: "s", Dir: filepath.Join(above, "meta"), URL: "file://" + remoteWith(t, 1), Cache: newCache(t), AllowUnsafe: true}
	r, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := os.WriteFile(filepath.Join(o.Dir, ".git", "HEAD"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, o); !errors.Is(err, ErrDamaged) {
		t.Fatalf("open: %v", err)
	}
	if now, _ := os.ReadFile(filepath.Join(above, ".git", "config")); string(now) != string(config) {
		t.Fatalf("the repository above was changed:\n%s", now)
	}
}
