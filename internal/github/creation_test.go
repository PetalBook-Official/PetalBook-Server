package github_test

// Creating repositories: with the "Repository creation" permission or the old
// Administration one, and with what a failed try left.

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func creationOnly() map[string]string {
	return map[string]string{"repository_creation": "write", "contents": "write", "metadata": "read"}
}

func TestRepositoriesAreMadeWithEitherPermission(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		for name, perms := range map[string]map[string]string{
			"new":  creationOnly(),
			"old":  {"administration": "write", "contents": "write", "metadata": "read"},
			"both": {"repository_creation": "write", "administration": "write", "contents": "write", "metadata": "read"},
		} {
			o.f.AppPerms = perms
			r, p, err := create(t, o.world, "M1", "petal-team", name)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if _, err := o.svc.ChooseCredential(ctx, p, r); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		o.f.AppPerms = map[string]string{"contents": "write", "metadata": "read"}
		_, _, err := create(t, o.world, "M1", "petal-team", "neither")
		if code(err) != "app_missing_permission" || strings.Join(lacking(err), ",") != "repository_creation" || o.f.Exists("petal-team/neither") {
			t.Fatalf("%v %v", err, lacking(err))
		}
	})
}

func TestAPersonMakesARepositoryWithRepositoryCreationOnly(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.AppPerms = creationOnly()
		for _, owner := range []string{"tang", "kazuhahub"} {
			if _, _, err := create(t, w, "U1", owner, "notes"); err != nil {
				t.Fatalf("%s: %v", owner, err)
			}
		}
		v, err := w.svc.Recheck(ctx)
		if err != nil || len(v.Missing) != 0 {
			t.Fatalf("%v %v", v, err)
		}
	})
}

// lacking is the permissions an answer names as missing.
func lacking(err error) []string {
	var he *connections.Error
	if errors.As(err, &he) {
		return he.Missing
	}
	return nil
}

// commit gives a repository of the fake a first commit.
func commit(t *testing.T, w *world, full string) {
	t.Helper()
	bare := w.f.BareDir(full)
	cmd := exec.CommandContext(context.Background(), "git", "--git-dir", bare, "update-ref", "refs/heads/main", commitOf(t, bare))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestTheEmptyRepositoryAFailedTryLeftIsUsedAgain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		w := o.world
		w.f.AppPerms = creationOnly()
		w.user("U2", "other")
		w.f.AddUser("other")
		w.f.AddMember("kazuhahub", "other")
		w.connect("U2", "other")
		for _, c := range []struct{ user, owner string }{{"U1", "tang"}, {"U1", "kazuhahub"}, {"M1", "petal-team"}} {
			r, _, err := create(t, w, c.user, c.owner, "left")
			if err != nil {
				t.Fatal(err)
			}
			// Not remembered as ours: the name is taken.
			if _, _, err := create(t, w, c.user, c.owner, "left"); code(err) != "name_taken" {
				t.Fatalf("%s: a repository nobody remembers: %v", c.owner, err)
			}
			if err := w.svc.RecordLeftover(ctx, c.user, r, "Notes"); err != nil {
				t.Fatal(err)
			}
			// Somebody else's try does not take it.
			if c.owner == "kazuhahub" {
				if _, _, err := create(t, w, "U2", c.owner, "left"); code(err) != "name_taken" {
					t.Fatalf("another person: %v", err)
				}
			}
			again, _, err := create(t, w, c.user, c.owner, "Left")
			if err != nil || again.ID != r.ID || again.FullName != r.FullName {
				t.Fatalf("%s: %+v %v", c.owner, again, err)
			}
			// Taken for this try: a second one at the same time does not get it.
			if _, _, err := create(t, w, c.user, c.owner, "left"); code(err) != "name_taken" {
				t.Fatalf("%s: used twice: %v", c.owner, err)
			}
			// One with content is never used.
			if err := w.svc.RecordLeftover(ctx, c.user, r, "Notes"); err != nil {
				t.Fatal(err)
			}
			commit(t, w, r.FullName)
			if _, _, err := create(t, w, c.user, c.owner, "left"); code(err) != "name_taken" {
				t.Fatalf("%s: a repository with content: %v", c.owner, err)
			}
		}
		// The name was freed and taken by another repository: not ours.
		r, _, err := create(t, w, "U1", "tang", "swapped")
		if err != nil {
			t.Fatal(err)
		}
		wrong := *r
		wrong.ID += 1000
		if err := w.svc.RecordLeftover(ctx, "U1", &wrong, "Notes"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := create(t, w, "U1", "tang", "swapped"); code(err) != "name_taken" {
			t.Fatalf("another id: %v", err)
		}
		// A public one is not handed to a request for a private one.
		p, err := w.svc.PlanCreate(ctx, "U1", "tang")
		if err != nil {
			t.Fatal(err)
		}
		pub, err := w.svc.CreateRepo(ctx, p, connections.NewRepoSpec{Name: "open"})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.svc.RecordLeftover(ctx, "U1", pub, "Notes"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := create(t, w, "U1", "tang", "open"); code(err) != "name_taken" {
			t.Fatalf("public: %v", err)
		}
	})
}

// The answer names every permission the token was asked with and lacks.
func TestAMissingPermissionToLookAtARepositoryIsNamed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		o.f.AppPerms = map[string]string{"repository_creation": "write", "metadata": "read"}
		if _, err := o.svc.EmptyRepo(ctx, p, r, true); code(err) != "app_missing_permission" || strings.Join(lacking(err), ",") != "contents" {
			t.Fatalf("%v: %v", err, lacking(err))
		}
	})
}

// Deleting what a failed try made: only where the installation may, only the
// very repository, and only while it is empty.
func TestOnlyTheVeryEmptyRepositoryIsDeleted(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		try := func(repo *connections.Repo, want connections.Removal) {
			t.Helper()
			if got, err := o.svc.DeleteEmptyRepo(ctx, p, repo); err != nil || got != want {
				t.Fatalf("%v, want %v: %v", got, want, err)
			}
		}
		all := o.f.AppPerms
		o.f.AppPerms = creationOnly()
		try(r, connections.RemovalNotAllowed)
		o.f.AppPerms = all
		// Another repository has the name by now, or it is in another account.
		o.f.AddOrg("other-org")
		o.f.AddRepo("other-org", "y", true)
		o.f.AddRepo("petal-team", "second", true)
		o.f.ReachAll = true
		try(&connections.Repo{ID: r.ID, FullName: "petal-team/second"}, connections.RemovalNotAllowed)
		try(&connections.Repo{ID: o.f.RepoByName("other-org/y").ID, FullName: "other-org/y"}, connections.RemovalNotAllowed)
		if o.f.Count("DELETE", "/repos/") != 0 {
			t.Fatal("something was deleted")
		}
		commit(t, o.world, r.FullName)
		try(r, connections.RemovalNotEmpty)
		r2, p2, err := create(t, o.world, "M1", "petal-team", "empty")
		if err != nil {
			t.Fatal(err)
		}
		p = p2
		try(r2, connections.RemovalDone)
		if o.f.Exists("petal-team/empty") || !o.f.Exists("petal-team/wiki") || !o.f.Exists("petal-team/second") {
			t.Fatal("not the one that was made")
		}
	})
}

// What GitHub says in a refusal stays out of the errors of the server's own
// calls: they are logged, and are in a job's result.
func TestAnErrorOfTheSitesCallsDoesNotRepeatGitHub(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		o.f.FailDelete = func(string, string) int { return 403 }
		o.f.FailContents = func(string, string) int { return 403 }
		_, read := o.svc.ReadRepoFile(ctx, p, r, "x")
		_, empty := o.svc.DeleteEmptyRepo(ctx, p, r)
		for _, err := range []error{read, empty, o.svc.DeleteOrgRepo(ctx, p, r)} {
			if err == nil || !strings.HasPrefix(err.Error(), "GitHub refused the request (status 403)") {
				t.Fatalf("%v", err)
			}
		}
	})
}
