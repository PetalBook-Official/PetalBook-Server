package github_test

import (
	"os/exec"
	"strings"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What a failed try left is used again only when it is the very repository (in
// the plan's own account, with that name and id), private as asked and empty.
// Nothing is ever deleted for it.
func TestOnlyTheVeryEmptyRepositoryIsOfferedForANewTry(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		ru := connections.RepoReuser(o.svc)
		offered := func(repo *connections.Repo, private bool) bool {
			t.Helper()
			got, err := ru.EmptyRepo(ctx, p, repo, private)
			if err != nil {
				t.Fatal(err)
			}
			return got != nil
		}
		if !offered(r, true) || offered(r, false) {
			t.Fatal("the empty private repository")
		}
		// The installation reaches a repository of another account.
		o.f.AddOrg("other-org")
		o.f.AddRepo("other-org", "y", true)
		o.f.ReachAll = true
		if offered(&connections.Repo{ID: o.f.RepoByName("other-org/y").ID, FullName: "other-org/y"}, true) {
			t.Fatal("a repository of another account")
		}
		wrong := *r
		wrong.ID++
		if offered(&wrong, true) || offered(&connections.Repo{ID: r.ID, FullName: "petal-team/gone"}, true) {
			t.Fatal("not the one that was made")
		}
		commit(t, o.world, r.FullName)
		if offered(r, true) {
			t.Fatal("a repository with content")
		}
		if o.f.Count("DELETE", "/repos/") != 0 {
			t.Fatal("something was deleted")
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

// While a repository is emptied its name goes to another one: the credential
// is for the repository with the id, so the other one is out of its reach.
func TestEmptyingNeverReachesARepositoryThatTookTheName(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		o.f.AppPerms = creationOnly()
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		fill := func() {
			commit(t, o.world, "petal-team/wiki")
			for _, b := range []string{"one", "two"} {
				if out, err := exec.Command("git", "--git-dir", o.f.BareDir("petal-team/wiki"), "branch", b, "main").CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
		}
		fill()
		swapped := false
		o.f.RefChange = func(string, string, string) int {
			if !swapped {
				swapped = true
				o.f.DeleteRepo("petal-team/wiki")
				o.f.AddRepo("petal-team", "wiki", true)
				fill()
			}
			return 0
		}
		if err := o.svc.EmptyOrgRepo(ctx, p, r, "gone"); err == nil || !swapped {
			t.Fatalf("no error (%v)", swapped)
		}
		out, err := exec.Command("git", "--git-dir", o.f.BareDir("petal-team/wiki"), "for-each-ref", "--format=%(refname)").Output()
		if err != nil || strings.Join(strings.Fields(string(out)), " ") != "refs/heads/main refs/heads/one refs/heads/two" {
			t.Fatalf("the other repository has %q", out)
		}
	})
}
