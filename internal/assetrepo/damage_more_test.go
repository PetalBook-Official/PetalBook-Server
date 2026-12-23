package assetrepo

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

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

// A look that waits for one of the server's places holds nothing that the
// repository's operations need, and closing the repository ends the wait.
func TestALookThatWaitsForAPlaceHoldsNothingUp(t *testing.T) {
	r := openRepo(t, "s", remoteWith(t, 1), newCache(t), nil)
	r.o.Looks = make(chan struct{}, 1)
	r.o.Looks <- struct{}{}
	waits := make(chan struct{})
	r.lookWaits = sync.OnceFunc(func() { close(waits) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	looked := make(chan struct{})
	go func() { defer close(looked); r.Damage(ctx) }()
	<-waits
	for _, step := range []struct {
		what string
		f    func()
	}{
		{"a refresh", func() { r.Refresh(context.Background(), true) }},
		{"closing", r.CloseWait},
		{"the look", func() { <-looked }}, // it ends with the closing
	} {
		done := make(chan struct{})
		go func() { defer close(done); step.f() }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Errorf("%s waits for a place", step.what)
			cancel()
			<-done
		}
	}
}
