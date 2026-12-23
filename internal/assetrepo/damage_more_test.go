package assetrepo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"petalbook.app/core/engine/gitstore"
)

// What cannot be read is not damage.
func TestACloneThatCannotBeReadIsNotDamaged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permissions do not stop root")
	}
	for _, pattern := range []string{"HEAD", "refs", "objects", "objects/pack/*.pack", "objects/pack/*.idx"} {
		t.Run(pattern, func(t *testing.T) {
			r := openRepo(t, "s", remoteWith(t, 3), newCache(t), nil)
			files, _ := filepath.Glob(filepath.Join(r.Dir(), ".git", pattern))
			if len(files) == 0 {
				t.Fatal("no such file")
			}
			for _, p := range files {
				fi, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, 0); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(p, fi.Mode())
			}
			if what := r.Damage(context.Background()); what != "" {
				t.Fatalf("taken for damage: %s", what)
			}
		})
	}
}

// holdFsck runs fsck until its context ends.
type holdFsck struct{ in chan struct{} }

func (h holdFsck) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(c.Args); sub == "fsck" {
		close(h.in)
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	return gitstore.RunReal(ctx, c)
}

// Closing the repository ends the look at it (the test hangs otherwise).
func TestClosingTheRepositoryEndsTheLookAtIt(t *testing.T) {
	run := holdFsck{make(chan struct{})}
	r := openRepo(t, "s", remoteWith(t, 1), newCache(t), run)
	ctx, cancel := context.WithTimeout(context.Background(), testLimit)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); r.Damage(ctx) }()
	<-run.in
	r.CloseWait()
	<-done
	if ctx.Err() != nil {
		t.Fatal("the look went on until its own time ran out")
	}
}

const testLimit = 5e9
