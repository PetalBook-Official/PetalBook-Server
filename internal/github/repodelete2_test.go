package github_test

import (
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The server deletes only the repository it made: not one in another account,
// even when GitHub would let the token reach it, and not one that is not the
// one made (the name was freed and taken again).
func TestDeletingARepositoryChecksItsAccountAndItsId(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOrg(t, st)
		o.installOrg("A1", "T1", "petal-team", "kaz-admin")
		r, p, err := create(t, o.world, "M1", "petal-team", "wiki")
		if err != nil {
			t.Fatal(err)
		}
		rm := connections.RepoRemover(o.svc)
		// The installation reaches a repository of another account, and the answer for it is 200.
		o.f.AddOrg("other-org")
		o.f.AddRepo("other-org", "y", false)
		o.f.ReachAll = true
		other := &connections.Repo{ID: o.f.RepoByName("other-org/y").ID, Owner: "other-org", Name: "y", FullName: "other-org/y"}
		if ok, err := rm.DeleteEmptyRepo(ctx, p, other); err == nil || ok {
			t.Fatalf("a repository of another account: deleted %v, %v", ok, err)
		}
		if o.f.RepoByName("other-org/y") == nil {
			t.Fatal("a repository of another account was deleted")
		}
		// The name is the made repository's, the id is not.
		wrong := *r
		wrong.ID++
		if ok, err := rm.DeleteEmptyRepo(ctx, p, &wrong); err == nil || ok {
			t.Fatalf("a repository with another id: deleted %v, %v", ok, err)
		}
		if o.f.RepoByName(r.FullName) == nil {
			t.Fatal("a repository that is not the one made was deleted")
		}
		if ok, err := rm.DeleteEmptyRepo(ctx, p, r); err != nil || !ok {
			t.Fatalf("the one made: %v %v", ok, err)
		}
	})
}
