package gitstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// keep3 is a KeepTree that kept everything it found, as ref, files, error.
func keep3(k Kept, err error) (string, int, error) {
	if err == nil && len(k.Unkept) > 0 {
		err = fmt.Errorf("not kept: %+v", k.Unkept)
	}
	return k.Ref, k.Files, err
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
	ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-ab12cd"))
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
	ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-aaaaaa"))
	if err != nil || ref != "" || n != 0 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	if refs, _ := f.r.UnpushedRefs(ctx); len(refs) != 0 {
		t.Fatalf("%v", refs)
	}
	// An empty tree is the same, and is never a deletion of everything.
	empty := t.TempDir()
	if ref, n, err := keep3(f.r.KeepTree(ctx, empty, f.tip, "", "20261201-100000-bbbbbb")); err != nil || ref != "" || n != 0 {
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
	ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, f.older, "20261201-100000-cccccc"))
	if err != nil || ref == "" || n != 1 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	if !strings.Contains(f.show(t, ref, "a.md"), "edited") || !strings.Contains(f.show(t, ref, "b.md"), "bravo") {
		t.Fatal("b.md should stay as the tip has it, a.md should be the edit")
	}
	// Without the last good commit the old b.md is a change like any other.
	if _, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-dddddd")); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	// A last good commit this clone does not have is no reason to drop anything.
	if _, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, strings.Repeat("1", 40), "20261201-100000-eeeeee")); err != nil || n != 2 {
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
	ref1, n1, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", name))
	if err != nil {
		t.Fatal(err)
	}
	commit := f.r.CommitOf(ctx, ref1)
	ref2, n2, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", name))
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
	if ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-111111")); err != nil || ref != "" || n != 0 {
		t.Fatalf("%q %d %v", ref, n, err)
	}
	// A file whose name only looks like one stays.
	write(t, f.src, ".petalbook-notes.md", "mine")
	ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-222222"))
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
	ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, f.older, "20261201-100000-333333"))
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
	ref, n, err := keep3(f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-444444"))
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

// Names are passed to Git in forms that hold any byte: a newline, a quote, a
// backslash, a tab or bytes that are not UTF-8 in a name are kept like any other.
func TestKeepTreeKeepsFilesWhateverTheirNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	names := []string{"new\nline.md", `quo"te.md`, `back\slash.md`, "tab\there.md", "caf\xe9.md", "d/\xff\xfe.md", "\"starts with a quote.md"}
	for i, n := range names {
		write(t, f.src, n, fmt.Sprintf("file %d\n", i))
	}
	k, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-555555")
	if err != nil || len(k.Unkept) != 0 || k.Ref == "" || k.Files != len(names) {
		t.Fatalf("%+v %v", k, err)
	}
	for i, n := range names {
		if got := f.show(t, k.Ref, n); got != fmt.Sprintf("file %d", i) {
			t.Fatalf("%q holds %q", n, got)
		}
	}
	// The files of the tip are there as it has them, and nothing else changed.
	changes, err := f.r.DiffNames(ctx, f.tip, f.r.CommitOf(ctx, k.Ref))
	if err != nil || len(changes) != len(names) {
		t.Fatalf("%+v %v", changes, err)
	}
}

// One entry that cannot be kept does not stop the others: the rest is kept and
// it is reported, every time.
func TestKeepTreeKeepsTheRestAndReportsWhatItCannotKeep(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("a file cannot be made unreadable to root")
	}
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	write(t, f.src, "new.md", "kept\n")
	write(t, f.src, "locked.md", "cannot be read\n")
	write(t, f.src, "shut/inside.md", "cannot be listed\n")
	if err := syscall.Mkfifo(filepath.Join(f.src, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	// d is a folder of the tip, so the file d goes under the rescued folder; a
	// file the tree has at that place itself has no place left.
	os.RemoveAll(filepath.Join(f.src, "d"))
	write(t, f.src, "d", "a file where the tip has a folder\n")
	write(t, f.src, RescuedDir+"/d/x.md", "inside a file that is kept\n")
	os.Chmod(filepath.Join(f.src, "locked.md"), 0)
	os.Chmod(filepath.Join(f.src, "shut"), 0)
	t.Cleanup(func() {
		os.Chmod(filepath.Join(f.src, "locked.md"), 0o644)
		os.Chmod(filepath.Join(f.src, "shut"), 0o755)
	})
	want := []string{RescuedDir + "/d/x.md", "locked.md", "pipe", "shut"}
	for i := 0; i < 2; i++ {
		k, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-666666")
		if err != nil || k.Ref == "" || k.Files != 2 {
			t.Fatalf("%+v %v", k, err)
		}
		if got := UnkeptPaths(k.Unkept, 10); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("not kept: %q, want %q", got, want)
		}
		if f.show(t, k.Ref, "new.md") != "kept" || !strings.Contains(f.show(t, k.Ref, RescuedDir+"/d"), "a file where") {
			t.Fatal("what could be kept was not")
		}
		if !strings.Contains(f.show(t, k.Ref, "d/c.md"), "charlie") {
			t.Fatal("something the tip has was replaced")
		}
	}
}

// A file keeps its executable bit; a link is kept as a link, never followed.
func TestKeepTreeKeepsTheExecutableBitAndLinksAsTheyAre(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKeepFixture(t, false)
	f.like(t)
	write(t, f.src, "run.sh", "#!/bin/sh\n")
	os.Chmod(filepath.Join(f.src, "run.sh"), 0o755)
	os.Chmod(filepath.Join(f.src, "a.md"), 0o755) // as the tip has it, but executable now
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("not in the tree\n"), 0o644)
	for link, target := range map[string]string{"to-a": "a.md", "out": outside, "nowhere": "gone/x.md"} {
		if err := os.Symlink(target, filepath.Join(f.src, link)); err != nil {
			t.Fatal(err)
		}
	}
	k, err := f.r.KeepTree(ctx, f.src, f.tip, "", "20261201-100000-777777")
	if err != nil || len(k.Unkept) != 0 || k.Files != 5 {
		t.Fatalf("%+v %v", k, err)
	}
	modes := map[string]string{}
	for _, rec := range strings.Split(sh(t, f.r.Dir(), "ls-tree", "-r", k.Ref), "\n") {
		meta, p, _ := strings.Cut(rec, "\t")
		modes[p] = strings.Fields(meta)[0]
	}
	want := map[string]string{"run.sh": "100755", "a.md": "100755", "b.md": "100644", "to-a": "120000", "out": "120000", "nowhere": "120000"}
	for p, m := range want {
		if modes[p] != m {
			t.Fatalf("%s is %s, want %s (%v)", p, modes[p], m, modes)
		}
	}
	if got := f.show(t, k.Ref, "out"); got != outside {
		t.Fatalf("a link was followed: %q", got)
	}
	// A file as the tip has it, of the same kind, is left out.
	g := newKeepFixture(t, false)
	g.like(t)
	os.Chmod(filepath.Join(g.src, "a.md"), 0o644)
	if k, err := g.r.KeepTree(ctx, g.src, g.tip, "", "20261201-100000-888888"); err != nil || k.Ref != "" {
		t.Fatalf("%+v %v", k, err)
	}
}

// A submodule of the tip is never replaced by a file: what the tree has there
// goes under the rescued folder.
func TestKeepTreeNeverReplacesASubmoduleOfTheTip(t *testing.T) {
	t.Parallel()
	needGit(t)
	ctx := context.Background()
	remote := filterRemote(t)
	o := other(t, remote)
	write(t, o, "a.md", "alpha\n")
	sh(t, o, "add", ".")
	sh(t, o, "commit", "-qm", "1")
	sh(t, o, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("ab", 20)+",sub")
	sh(t, o, "commit", "-qm", "2")
	sh(t, o, "push", "-q", "origin", "HEAD:main")
	r := newClone(t, fileURL(remote), nil)
	if err := r.Fetch(ctx, "main", true); err != nil {
		t.Fatal(err)
	}
	tip := r.RemoteTip(ctx, "main")
	gitlink := func(ref string) string {
		for _, rec := range strings.Split(sh(t, r.Dir(), "ls-tree", ref), "\n") {
			if strings.HasSuffix(rec, "\tsub") {
				return rec
			}
		}
		return ""
	}
	want := gitlink(tip)
	if !strings.HasPrefix(want, "160000 commit") {
		t.Fatalf("the tip has no submodule: %q", want)
	}
	// The submodule's own files, and a file where the submodule is.
	inside := filepath.Join(t.TempDir(), "inside")
	write(t, inside, "a.md", "alpha\n")
	write(t, inside, "sub/file.md", "in the submodule\n")
	write(t, inside, "sub/.git", "gitdir: ../.git/modules/sub\n")
	instead := filepath.Join(t.TempDir(), "instead")
	write(t, instead, "a.md", "alpha\n")
	write(t, instead, "sub", "a file where the submodule is\n")
	for i, c := range []struct{ src, at string }{{inside, RescuedDir + "/sub/file.md"}, {instead, RescuedDir + "/sub"}} {
		k, err := r.KeepTree(ctx, c.src, tip, "", fmt.Sprintf("20261201-100000-99999%d", i))
		if err != nil || len(k.Unkept) != 0 || k.Files != 1 {
			t.Fatalf("%+v %v", k, err)
		}
		if got := gitlink(k.Ref); got != want {
			t.Fatalf("the submodule is now %q", got)
		}
		if !strings.Contains(sh(t, r.Dir(), "show", k.Ref+":"+c.at), "submodule") {
			t.Fatalf("%s is not kept", c.at)
		}
	}
}
