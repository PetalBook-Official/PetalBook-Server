package github_test

import (
	"os/exec"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A failed creation deletes the repository it made only while it has no commit,
// and only one in the plan's own account.
func TestOnlyAnEmptyRepositoryTheRequestMadeIsDeleted(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		// The topics are set with the repository.
		r2, err := o.svc.CreateRepo(ctx, p, connections.NewRepoSpec{Name: "topics", Private: true, Topics: []string{"petalbook"}})
		if err != nil {
			t.Fatal(err)
		}
		if tp := o.f.Topics(r2.FullName); len(tp) != 1 || tp[0] != "petalbook" {
			t.Fatalf("topics %v", tp)
		}
		rm := connections.RepoRemover(o.svc)
		// One that has a commit stays.
		bare := o.f.BareDir(r.FullName)
		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"--git-dir", bare}, args...)...)
			cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		run("update-ref", "refs/heads/main", commitOf(t, bare))
		if ok, err := rm.DeleteEmptyRepo(ctx, p, r); err != nil || ok {
			t.Fatalf("a repository with a commit: deleted %v, %v", ok, err)
		}
		if o.f.RepoByName(r.FullName) == nil {
			t.Fatal("a repository with a commit was deleted")
		}
		// An empty one goes.
		if ok, err := rm.DeleteEmptyRepo(ctx, p, r2); err != nil || !ok {
			t.Fatalf("an empty repository: deleted %v, %v", ok, err)
		}
		if o.f.RepoByName(r2.FullName) != nil {
			t.Fatal("an empty repository was kept")
		}
		// A repository outside the plan's account is refused, whatever its state.
		other := &connections.Repo{ID: 7, Owner: "elsewhere", Name: "x", FullName: "elsewhere/x"}
		if _, err := rm.DeleteEmptyRepo(ctx, p, other); err == nil {
			t.Fatal("a repository of another account was reached")
		}
	})
}

func commitOf(t *testing.T, bare string) string {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", bare, "hash-object", "-t", "tree", "-w", "--stdin")
	cmd.Stdin = nil
	tree, err := cmd.Output()
	if err != nil {
		t.Fatalf("tree: %v", err)
	}
	c := exec.Command("git", "--git-dir", bare, "commit-tree", "-m", "x", string(tree[:len(tree)-1]))
	c.Env = append(c.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	out, err := c.Output()
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	return string(out[:len(out)-1])
}
