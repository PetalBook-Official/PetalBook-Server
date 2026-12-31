package spaces

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// put writes a file of a clone that nobody commits.
func put(t *testing.T, root, rel, data string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// ignoring is a space that follows a remote with the .gitignore, closed and
// long unused.
func ignoring(t *testing.T, st *store.Store, ignore string, mod ...func(*Options)) (*rm, Info, string) {
	t.Helper()
	f := remoteManager(t, st, mod...)
	remote := filterBare(t)
	seedRemote(t, remote, 1)
	push(t, remote, ".gitignore", ignore)
	in, h := f.connected("Notes", remote)
	h.Release()
	f.idle(400 * 24 * time.Hour)
	return f, in, f.root(in.ID)
}

// What a .gitignore hides is on no remote: a clone that has such a file is the
// only place it is in.
func TestACloneWithAnIgnoredFileIsNotEvicted(t *testing.T) {
	t.Parallel()
	for name, rel := range map[string]string{
		"beside the pages":     "Notes/only-here.ign",
		"in a hidden folder":   "hidden/deep/er.md",
		"with a line in it":    "Notes/two\nlines.ign",
		"in a repository":      "hidden/other/.git/config",
		"in an ignored folder": "Notes.ign/.keep",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f, in, root := ignoring(t, st, "*.ign\n/hidden/\n")
				p := put(t, root, rel, "ONLY HERE")
				err := f.m.Evict(ctx, in.ID, EvictOptions{})
				if b, rerr := os.ReadFile(p); rerr != nil || string(b) != "ONLY HERE" {
					t.Fatalf("the file: %q %v (%v)", b, rerr, err)
				}
				mustBusy(t, err, root, "1 file(s) no commit has")
				if err := f.m.EvictRound(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(p); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				// The empty folders that are left are no reason.
				if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// Of a repository inside the space the commit has the id alone, and Git may be
// told to say nothing of it.
func TestAFileInThePlaceOfASubmoduleIsNotEvicted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		dir := filepath.Join(t.TempDir(), "other")
		runGit(t, t.TempDir(), "clone", "-q", remote, dir)
		put(t, dir, ".gitmodules", "[submodule \"mod\"]\n\tpath = mod\n\turl = https://example.test/mod.git\n\tignore = all\n")
		runGit(t, dir, "add", ".gitmodules")
		runGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+runGit(t, dir, "rev-parse", "HEAD")+",mod")
		runGit(t, dir, "commit", "-qm", "a repository inside")
		runGit(t, dir, "push", "-q", "origin", "HEAD:main")
		in, h := f.connected("Notes", remote)
		h.Release()
		f.idle(400 * 24 * time.Hour)
		root := f.root(in.ID)
		if err := os.RemoveAll(filepath.Join(root, "mod")); err != nil {
			t.Fatal(err)
		}
		p := put(t, root, "mod", "ONLY HERE")
		mustBusy(t, f.m.Evict(ctx, in.ID, EvictOptions{}), root, "no commit has")
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
	})
}

// The folder of a clone may be a link to one on another disk.
func TestTheFilesOfALinkedCloneAreLookedAt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, in, root := ignoring(t, st, "*.ign\n")
		p := put(t, root, "Notes/x.ign", "ONLY HERE")
		away := filepath.Join(t.TempDir(), "clone")
		if err := os.Rename(root, away); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(away, root); err != nil {
			t.Fatal(err)
		}
		mustBusy(t, f.m.Evict(ctx, in.ID, EvictOptions{}), root, `("Notes/x.ign")`)
		os.Remove(p)
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
	})
}

// A folder that cannot be looked into may have one.
func TestACloneWithAFolderThatCannotBeReadIsNotEvicted(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var logs logBuf
		f, in, root := ignoring(t, st, "/hidden/\n", func(o *Options) { o.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
		p := put(t, root, "hidden/x", "ONLY HERE")
		if err := os.Chmod(filepath.Dir(p), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(filepath.Dir(p), 0o755) })
		err := f.m.Evict(ctx, in.ID, EvictOptions{})
		mustBusy(t, err, root, `could not be looked at: "hidden": permission denied`)
		if strings.Contains(err.Error(), root) {
			t.Fatalf("it tells where the clone is: %v", err)
		}
		// Once it can be read, what is in it is another reason.
		if err := os.Chmod(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		mustBusy(t, f.m.Evict(ctx, in.ID, EvictOptions{}), root, "no commit has")
		if n := strings.Count(logs.String(), "a clone is kept"); n != 2 {
			t.Fatalf("told %d times:\n%s", n, logs.String())
		}
	})
}

// The one file of its own that the server leaves in a clone is half of a write
// that a stop cut short. It keeps no clone, and neither does a file that is
// committed although a rule hides it.
func TestWhatTheServerLeavesInACloneDoesNotKeepIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		push(t, remote, "Notes/kept.ign", "COMMITTED")
		push(t, remote, ".gitignore", "*.ign\n")
		in, h := f.connected("Notes", remote)
		h.Release()
		f.idle(400 * 24 * time.Hour)
		root := f.root(in.ID)
		put(t, root, "Notes/"+gitstore.TempMark+"0123456789abcdef", "HAL")
		put(t, root, "."+"Page.md"+gitstore.TempMark+"01", "HAL")
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
	})
}

// noTrees is a Git that cannot be started to list a tree, while it is set.
type noTrees struct {
	gitstore.Runner
	on atomic.Bool
}

func (n *noTrees) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "ls-tree" && n.on.Load() {
		return "", "", &fs.PathError{Op: "fork/exec", Path: "/usr/bin/git", Err: syscall.EAGAIN}
	}
	return n.Runner.Run(c, cmd)
}

// A Git that fails says nothing of the files of the clone.
func TestAGitThatFailsIsNoReasonToSeeToTheFiles(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var logs logBuf
		var git noTrees
		f, in, root := ignoring(t, st, "*.ign\n", func(o *Options) {
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			git.Runner = o.RemoteRunner
			o.RemoteRunner = &git
		})
		git.on.Store(true)
		mustBusy(t, f.m.Evict(ctx, in.ID, EvictOptions{}), root, "could not be looked at")
		if strings.Contains(logs.String(), "a clone is kept") {
			t.Fatal(logs.String())
		}
		git.on.Store(false)
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
	})
}

// An operator is told why a clone stays, once and not with every round.
func TestAKeptCloneIsLoggedOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var logs logBuf
		f, in, root := ignoring(t, st, "*.ign\n", func(o *Options) { o.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
		told := func() int { return strings.Count(logs.String(), "a clone is kept") }
		rounds := func(want int) {
			t.Helper()
			for range 3 {
				if err := f.m.EvictRound(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if n := told(); n != want {
				t.Fatalf("told %d times, want %d:\n%s", n, want, logs.String())
			}
		}
		a := put(t, root, "a.ign", "A")
		rounds(1)
		if s := logs.String(); !strings.Contains(s, in.ID) || !strings.Contains(s, "a.ign") {
			t.Fatal(s)
		}
		b := put(t, root, "b.ign", "B")
		rounds(1)
		os.Remove(a)
		os.Remove(b)
		// Looked at and found without such files, although it is not let go: the
		// next time is told again.
		gone := f.root(in.ID) + ".remote"
		remote := mustRemote(t, st, in.ID).URL
		dir := strings.TrimPrefix(remote, "file://")
		if err := os.Rename(dir, gone); err != nil {
			t.Fatal(err)
		}
		rounds(1)
		if err := os.Rename(gone, dir); err != nil {
			t.Fatal(err)
		}
		put(t, root, "a.ign", "A")
		rounds(2)
		os.Remove(a)
		rounds(2)
		if _, err := os.Stat(root); err == nil {
			t.Fatal("the clone is still there")
		}
	})
}

// BenchmarkOnlyHere is what the check of one clone takes with ten thousand files.
func BenchmarkOnlyHere(b *testing.B) {
	root := b.TempDir()
	runQuiet := func(args ...string) {
		if out, err := newGit(root, args...).CombinedOutput(); err != nil {
			b.Fatalf("%v: %s", err, out)
		}
	}
	for i := range 10_000 {
		p := filepath.Join(root, fmt.Sprintf("Folder %03d", i/100), fmt.Sprintf("Page %05d.md", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf("page %d\n", i)), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	runQuiet("init", "-q", "-b", "main")
	runQuiet("add", "-A")
	runQuiet("-c", "user.name=a", "-c", "user.email=a@example.test", "commit", "-q", "-m", "all")
	repo := gitstore.New(gitstore.Options{Dir: root})
	b.Run("before", func(b *testing.B) {
		for b.Loop() {
			if files, err := repo.Untracked(ctx); err != nil || len(files) != 0 {
				b.Fatal(files, err)
			}
		}
	})
	b.Run("now", func(b *testing.B) {
		for b.Loop() {
			if files, err := onlyHere(ctx, repo, repo.Head(ctx), root); err != nil || len(files) != 0 {
				b.Fatal(files, err)
			}
		}
	})
}
