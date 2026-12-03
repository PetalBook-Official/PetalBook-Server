package gitstore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// keepFixture is a clone checked out at the remote's tip, which holds a.md,
// b.md and d/c.md, and a directory of files that stands for a work tree that
// survived the loss of its repository.
type keepFixture struct {
	r      *Repo
	remote string
	tip    string
	older  string // the commit before the tip: b.md said "old\n" there
	src    string
}

func newKeepFixture(t *testing.T, partial bool) *keepFixture {
	t.Helper()
	needGit(t)
	ctx := context.Background()
	remote := filterRemote(t)
	o := other(t, remote)
	write(t, o, "a.md", "id: A\n\nalpha\n")
	write(t, o, "b.md", "id: B\n\nold\n")
	write(t, o, "d/c.md", "id: C\n\ncharlie\n")
	sh(t, o, "add", ".")
	sh(t, o, "commit", "-qm", "1")
	older := sh(t, o, "rev-parse", "HEAD")
	write(t, o, "b.md", "id: B\n\nbravo\n")
	sh(t, o, "commit", "-qam", "2")
	sh(t, o, "push", "-q", "origin", "HEAD:main")

	r := newClone(t, fileURL(remote), nil)
	if partial {
		if err := r.FetchFiltered(ctx, "main", true); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := r.Fetch(ctx, "main", true); err != nil {
			t.Fatal(err)
		}
		if err := r.ResetHard(ctx, r.RemoteTip(ctx, "main")); err != nil {
			t.Fatal(err)
		}
	}
	return &keepFixture{r: r, remote: remote, tip: r.RemoteTip(ctx, "main"), older: older, src: filepath.Join(t.TempDir(), "lost")}
}

// like writes the files of the tip into src, so that a test changes only what it is about.
func (f *keepFixture) like(t *testing.T) {
	t.Helper()
	write(t, f.src, "a.md", "id: A\n\nalpha\n")
	write(t, f.src, "b.md", "id: B\n\nbravo\n")
	write(t, f.src, "d/c.md", "id: C\n\ncharlie\n")
}

func (f *keepFixture) show(t *testing.T, ref, path string) string {
	t.Helper()
	return sh(t, f.r.Dir(), "show", ref+":"+path)
}

func TestKeepTreeKeepsAddedAndChangedFilesAndNeverADeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	remoteRefs := sh(t, f.remote, "for-each-ref")
	// a.md is as it is, b.md was changed, new.md is only here, and d/c.md is missing.
	write(t, f.src, "a.md", "id: A\n\nalpha\n")
	write(t, f.src, "b.md", "id: B\n\nmy edit\n")
	write(t, f.src, "new.md", "id: N\n\nwritten here\n")
	ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-ab12cd")
	if err != nil {
		t.Fatal(err)
	}
	if ref != "refs/petalbook/unpushed/20261201-100000-ab12cd" || n != 2 {
		t.Fatalf("%q %d", ref, n)
	}
	got := f.show(t, ref, "b.md")
	if !strings.Contains(got, "my edit") || !strings.Contains(f.show(t, ref, "new.md"), "written here") {
		t.Fatalf("the changed and the added file are not kept: %q", got)
	}
	// d/c.md is not in the lost tree, and is not a deletion in the kept commit.
	if !strings.Contains(f.show(t, ref, "d/c.md"), "charlie") {
		t.Fatal("a file missing from the lost tree was dropped")
	}
	changes, err := f.r.DiffNames(ctx, f.tip, f.r.CommitOf(ctx, ref))
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 {
		t.Fatalf("%+v", changes)
	}
	for _, c := range changes {
		if c.Status == 'D' {
			t.Fatalf("a deletion: %+v", c)
		}
	}
	if parent := sh(t, f.r.Dir(), "rev-parse", ref+"^"); parent != f.tip {
		t.Fatalf("the kept commit is not on the tip: %s", parent)
	}
	// Nothing about the branch, the work tree or the remote moved.
	if f.r.Head(ctx) != f.tip || sh(t, f.remote, "for-each-ref") != remoteRefs {
		t.Fatal("the repository or the remote moved")
	}
	if b, _ := os.ReadFile(filepath.Join(f.r.Dir(), "b.md")); !strings.Contains(string(b), "bravo") {
		t.Fatal("the work tree of the clone was touched")
	}
}

func TestKeepTreeOfATreeEqualToTheTipKeepsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-aaaaaa")
	if err != nil || ref != "" || n != 0 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	if refs, _ := f.r.UnpushedRefs(ctx); len(refs) != 0 {
		t.Fatalf("%v", refs)
	}
	// An empty tree is the same, and is never a deletion of everything.
	empty := t.TempDir()
	if ref, n, err := f.r.KeepTree(ctx, empty, f.tip, "", "20261201-100000-bbbbbb"); err != nil || ref != "" || n != 0 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
}

func TestKeepTreeLeavesOutFilesEqualToLastGood(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	// b.md is as it was at the last good commit (the remote moved on since);
	// a.md was changed here and is kept.
	write(t, f.src, "b.md", "id: B\n\nold\n")
	write(t, f.src, "a.md", "id: A\n\nedited\n")
	ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, f.older, "20261201-100000-cccccc")
	if err != nil || ref == "" || n != 1 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	if !strings.Contains(f.show(t, ref, "a.md"), "edited") || !strings.Contains(f.show(t, ref, "b.md"), "bravo") {
		t.Fatal("b.md should stay as the tip has it, a.md should be the edit")
	}
	// Without the last good commit the old b.md is a change like any other.
	if _, n, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-dddddd"); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	// A last good commit this clone does not have is no reason to drop anything.
	if _, n, err := f.r.KeepTree(ctx, f.src, f.tip, strings.Repeat("1", 40), "20261201-100000-eeeeee"); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
}

func TestKeepTreeTwiceWithOneNameMakesOneRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	write(t, f.src, "new.md", "id: N\n\nhere\n")
	name := "20261201-100000-ffffff"
	ref1, n1, err := f.r.KeepTree(ctx, f.src, f.tip, "", name)
	if err != nil {
		t.Fatal(err)
	}
	commit := f.r.CommitOf(ctx, ref1)
	ref2, n2, err := f.r.KeepTree(ctx, f.src, f.tip, "", name)
	if err != nil || ref2 != ref1 || n2 != n1 || f.r.CommitOf(ctx, ref2) != commit {
		t.Fatalf("%q %d %v", ref2, n2, err)
	}
	if refs, _ := f.r.UnpushedRefs(ctx); len(refs) != 1 {
		t.Fatalf("%v", refs)
	}
}

func TestKeepTreeLeavesServerTempFilesOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	// What the server writes next to a file before it moves it into place, and a repository inside the tree.
	write(t, f.src, ".petalbook-w-0123456789abcdef", "half written")
	write(t, f.src, "d/.c.md.petalbook-w-fedcba9876543210", "half written")
	write(t, f.src, "sub/.git/config", "[core]\n")
	if ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-111111"); err != nil || ref != "" || n != 0 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	// A file whose name only looks like one stays.
	write(t, f.src, ".petalbook-notes.md", "mine")
	ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-222222")
	if err != nil || n != 1 || !strings.Contains(f.show(t, ref, ".petalbook-notes.md"), "mine") {
		t.Fatalf("%q %d %v", ref, n, err)
	}
}

// The contents of the files of old versions are not in a partial clone, and
// nothing here may go and fetch them.
func TestKeepTreeWorksInAPartialClone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, true)
	before, err := f.r.MissingEverything(ctx, f.tip)
	if err != nil || len(before) != 4 {
		t.Fatalf("the clone should hold no contents: %v %v", before, err)
	}
	f.like(t)
	write(t, f.src, "b.md", "id: B\n\nmy edit\n")
	ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, f.older, "20261201-100000-333333")
	if err != nil || n != 1 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	after, _ := f.r.MissingEverything(ctx, f.tip)
	if len(after) != len(before) {
		t.Fatalf("nothing of the tip may have come in: %d still missing", len(after))
	}
}

// A file where the tip has a folder, or a folder where it has a file, would
// replace what the tip has: it is kept under a folder of its own instead.
func TestKeepTreeNeverReplacesWhatTheTipHasWithAnotherKindOfEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	write(t, f.src, "d", "a file where the tip has a folder")
	write(t, f.src, "a.md/inside.md", "a folder where the tip has a file")
	ref, n, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-444444")
	if err != nil || n != 2 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	if !strings.Contains(f.show(t, ref, "d/c.md"), "charlie") || !strings.Contains(f.show(t, ref, "a.md"), "alpha") {
		t.Fatal("something the tip has was replaced")
	}
	if !strings.Contains(f.show(t, ref, RescuedDir+"/d"), "a file where") || !strings.Contains(f.show(t, ref, RescuedDir+"/a.md/inside.md"), "a folder where") {
		t.Fatal("the files were not kept")
	}
}

func TestAFetchOfABranchTheRemoteLacksIsToldFromOneThatCannotBeReached(t *testing.T) {
	t.Parallel()
	needGit(t)
	ctx := context.Background()
	remote := bareRemote(t) // empty: it has no main
	r := newClone(t, remote, nil)
	err := r.Fetch(ctx, "main", true)
	if err == nil || !IsNoBranch(err) {
		t.Fatalf("an empty remote has no branch: %v", err)
	}
	gone := newClone(t, filepath.Join(t.TempDir(), "nowhere.git"), nil)
	if err := gone.Fetch(ctx, "main", true); err == nil || IsNoBranch(err) {
		t.Fatalf("a remote that is not there is not a missing branch: %v", err)
	}
}
