package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Owners are counted through groups when a person is taken out of an
// organisation: a space that a group owns, with another person in the group,
// has another owner; a group of the person alone is no one else.
func TestOwnersAreCountedThroughGroupsWhenTakingAPersonOut(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		if err := storetest.InsertUserIn(ctx, q, store.User{ID: "Uo", Username: "uo", Name: "uo", Role: "member", Created: now}, tenB); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sb", "Ub", "owner", now); err != nil {
			t.Fatal(err)
		}
		if got, err := store.SoleOwnedSpaces(ctx, q, tenB, "Ub"); err != nil || len(got) != 1 || got[0] != "Sb" {
			t.Fatalf("a direct owner alone: %v %v", got, err)
		}
		// A group of theirs alone owns it too: still theirs alone.
		if err := store.AddSpaceGroup(ctx, q, "Sb", "Gb", "owner", now); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, created) VALUES ('Gb', 'Ub', ?)`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, "Ub"); !errors.Is(err, store.ErrHeirRequired) {
			t.Fatalf("a group of the person alone is no other owner: %v", err)
		}
		// Another person in the group is an owner through it.
		if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, created) VALUES ('Gb', 'Uo', ?)`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if got, err := store.SoleOwnedSpaces(ctx, q, tenB, "Ub"); err != nil || len(got) != 0 {
			t.Fatalf("an owner through the group: %v %v", got, err)
		}
		// Unless they cannot act: a disabled person is not one.
		if _, err := q.Exec(ctx, `UPDATE users SET disabled = 1 WHERE id = 'Uo'`); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.SoleOwnedSpaces(ctx, q, tenB, "Ub"); len(got) != 1 {
			t.Fatalf("a disabled owner is not another: %v", got)
		}
	})
}

// A space owned only through a group of the person's, which they are not a
// direct member of, is theirs alone to hand on as well.
func TestAGroupOnlyOwnedSpaceIsInThePlanOfTheOnlyPersonOfItsGroup(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		if err := store.AddSpaceGroup(ctx, q, "Sb", "Gb", "owner", now); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, created) VALUES ('Gb', 'Ub', ?)`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		plan, err := store.PlanMembershipRemoval(ctx, q, tenB, "Ub", "", nil)
		if err != nil || len(plan.NeedsHeir) != 1 || plan.NeedsHeir[0].ID != "Sb" || plan.Groups != 1 {
			t.Fatalf("%+v %v", plan, err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, "Ub"); !errors.Is(err, store.ErrHeirRequired) {
			t.Fatalf("%v", err)
		}
	})
}

// The sole-owner check is made under the space's lock: an owner change that
// holds the lock and takes the other owner away is seen by the removal, which
// waits for it and then refuses.
func TestTheSoleOwnerCheckWaitsForAConcurrentOwnerChange(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		if err := storetest.InsertUserIn(ctx, q, store.User{ID: "Uo", Username: "uo", Name: "uo", Role: "member", Created: now}, tenB); err != nil {
			t.Fatal(err)
		}
		for _, u := range []string{"Ub", "Uo"} {
			if err := store.AddMember(ctx, q, "Sb", u, "owner", now); err != nil {
				t.Fatal(err)
			}
		}
		started, done := make(chan struct{}), make(chan error, 1)
		err := st.Tx(ctx, func(tx store.Q) error {
			if err := store.LockSpace(ctx, tx, "Sb"); err != nil {
				return err
			}
			go func() {
				close(started)
				done <- store.RemoveMembership(ctx, st.Q(), tenB, "Ub")
			}()
			<-started
			time.Sleep(200 * time.Millisecond) // the removal is waiting for the lock (or the write lock)
			select {
			case err := <-done:
				t.Errorf("the removal did not wait for the change: %v", err)
			default:
			}
			_, err := tx.Exec(ctx, `DELETE FROM space_members WHERE space_id = 'Sb' AND user_id = 'Uo'`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, store.ErrHeirRequired) {
			t.Fatalf("it saw the owners before the change: %v", err)
		}
	})
}

// Taking a person out ends their tokens and grants bound to the organisation
// (and no other), with the spaces they name there.
func TestTakingAPersonOutEndsTheirCredentialsOfThatOrganisationOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		addMember(t, st, tenC, "Ub", "member")
		for i, tn := range []string{tenB, tenC} {
			id := []string{"TokB", "TokC"}[i]
			if _, err := q.Exec(ctx, `INSERT INTO api_tokens(id, user_id, tenant_id, name, prefix, hash, access, created) VALUES (?, 'Ub', ?, 'n', 'p', ?, 'read', ?)`, id, tn, "h"+id, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Exec(ctx, `INSERT INTO api_token_spaces(token_id, space_id) VALUES (?, ?)`, id, map[string]string{tenB: "Sb", tenC: "Sc"}[tn]); err != nil {
				t.Fatal(err)
			}
		}
		out, err := store.RemoveMembershipFull(ctx, q, tenB, "Ub", false, now)
		if err != nil || len(out.Tokens) != 1 || out.Tokens[0] != "TokB" {
			t.Fatalf("%+v %v", out, err)
		}
		var revoked int64
		if err := q.QueryRow(ctx, `SELECT revoked FROM api_tokens WHERE id = 'TokB'`).Scan(&revoked); err != nil || revoked == 0 {
			t.Fatalf("B's token is not revoked: %d %v", revoked, err)
		}
		if err := q.QueryRow(ctx, `SELECT revoked FROM api_tokens WHERE id = 'TokC'`).Scan(&revoked); err != nil || revoked != 0 {
			t.Fatalf("C's token was touched: %d %v", revoked, err)
		}
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM api_token_spaces WHERE token_id = 'TokB'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("the spaces B's token named remain: %d %v", n, err)
		}
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM api_token_spaces WHERE token_id = 'TokC'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("C's token lost its space: %d %v", n, err)
		}
	})
}
