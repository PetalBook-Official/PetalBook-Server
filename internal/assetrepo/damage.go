package assetrepo

// A power cut can leave files of the meta repository empty, and Git then
// neither opens nor fetches it again, although everything it held is on the
// remote. The look at the clone here is local: it asks nothing of the remote,
// so what the network or a credential does cannot make a clone look damaged.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"petalbook.app/core/engine/gitstore"
)

// ErrDamaged: the meta repository cannot be used as it is.
var ErrDamaged = errors.New("the clone of the attachment repository is damaged")

type headState int

const (
	headOK      headState = iota // or nothing can be said: there is no .git folder, or it cannot be read
	headMissing                  // git init writes it again
	headBroken                   // git init leaves it, and Git then looks for a repository further up
)

func readHead(dir string) headState {
	gd := filepath.Join(dir, ".git")
	if !isDir(gd) {
		return headOK
	}
	b, err := os.ReadFile(filepath.Join(gd, "HEAD"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return headMissing
	case err != nil:
		return headOK
	}
	s := strings.TrimSpace(string(b))
	if strings.HasPrefix(s, "ref: refs/") || commitID.MatchString(s) {
		return headOK
	}
	return headBroken
}

// A check that failed for one of these says something of the machine, not of
// the clone.
var notDamage = []string{"permission denied", "no space left", "disk quota", "read-only file system", "too many open files",
	"cannot allocate memory", "out of memory", "unable to create thread", "resource temporarily unavailable", "input/output error"}

// unreadable reports whether something of the .git folder is there and cannot
// be opened: Git says of that what it says of a damaged one.
func unreadable(gd string) bool {
	bad := false
	filepath.WalkDir(gd, func(p string, e fs.DirEntry, err error) error {
		if err == nil && (e.IsDir() || e.Type().IsRegular()) {
			var f *os.File
			if f, err = os.Open(p); err == nil {
				f.Close()
			}
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			bad = true
			return filepath.SkipAll
		}
		if e != nil && e.IsDir() && e.Name() == "petalbook-scratch" {
			return filepath.SkipDir // comes and goes, and is not the clone
		}
		return nil
	})
	return bad
}

// Damage says what is wrong with the meta repository at dir, "" when nothing
// is found, or nothing can be told. It reads HEAD and has Git walk from the
// refs to every commit and tree (the contents a partial clone leaves on its
// promisor remote are not missing to it), then lists the tree of the branch's
// tip: to fsck, what an unreadable pack of a partial clone held counts as
// left on the remote.
func Damage(ctx context.Context, dir, branch string, run gitstore.Runner) string {
	if gd := filepath.Join(dir, ".git"); !isDir(gd) || unreadable(gd) {
		return ""
	}
	switch readHead(dir) {
	case headMissing:
		return "HEAD is missing"
	case headBroken:
		return "HEAD is empty or not a reference"
	}
	git := gitstore.New(gitstore.Options{Dir: dir, Runner: run})
	if what := judge(ctx, "git fsck", git.CheckConnectivity(ctx)); what != "" {
		return what
	}
	tip := git.RemoteTip(ctx, branch)
	if tip == "" {
		return ""
	}
	_, err := git.ListTree(ctx, tip) // local: nothing is fetched for it
	return judge(ctx, "git ls-tree", err)
}

// judge says what the failure of a check says is wrong with the clone, "" for
// none, or one that is not the clone's.
func judge(ctx context.Context, check string, err error) string {
	var ge *gitstore.GitError
	if err == nil || ctx.Err() != nil || !errors.As(err, &ge) || ge.ExitCode() <= 0 {
		return "" // not run, or stopped
	}
	low := strings.ToLower(ge.Stderr)
	for _, s := range notDamage {
		if strings.Contains(low, s) {
			return ""
		}
	}
	line, _, _ := strings.Cut(strings.TrimSpace(ge.Stderr), "\n")
	return fmt.Sprintf("%s ended with %d: %s", check, ge.ExitCode(), gitstore.Scrub(line))
}

// Damage is the package's Damage of this repository's directory, while nothing
// fetches into it. "" for a closed repository, and closing it ends the look.
func (r *Repo) Damage(ctx context.Context) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	done, ok := r.lockForLook(ctx)
	if !ok {
		return ""
	}
	defer done()
	return Damage(ctx, r.o.Dir, r.o.Branch, r.o.Runner)
}

// lockForLook takes opMu and one of the server's places for looks, and waits
// for neither while it holds the other: a look that waits for its repository
// keeps no place from others, and one that waits for a place keeps nothing
// from its repository. done gives both back; false when ctx ends first.
func (r *Repo) lockForLook(ctx context.Context) (done func(), ok bool) {
	for {
		r.opMu.Lock()
		if ctx.Err() != nil || r.ctx.Err() != nil {
			r.opMu.Unlock()
			return nil, false
		}
		if r.o.Looks == nil {
			return r.opMu.Unlock, true
		}
		select {
		case r.o.Looks <- struct{}{}:
			return func() { <-r.o.Looks; r.opMu.Unlock() }, true
		default:
		}
		r.opMu.Unlock()
		if r.lookWaits != nil {
			r.lookWaits()
		}
		select {
		case r.o.Looks <- struct{}{}:
			<-r.o.Looks // one is free: try for both again
		case <-ctx.Done():
			return nil, false
		}
	}
}

// Closed reports whether the repository was closed: a look at it says nothing.
func (r *Repo) Closed() bool { return r.ctx.Err() != nil }

// failed tells the owner of the repository that an operation on it did not
// work, unless its caller or Close stopped it.
func (r *Repo) failed(err error) {
	if err != nil && r.o.OnFailure != nil && r.ctx.Err() == nil && !errors.Is(err, context.Canceled) {
		r.o.OnFailure()
	}
}
