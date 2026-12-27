package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A person's own deletion of their account (docs/api.md, "Deleting your own account"): the row that holds it.

func TestAnAccountDeletionIsScheduledStartedAndCanceledByItsRow(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkUser(t, st, "A", "alice", "member")
		mkUser(t, st, "B", "bob", "member")
		now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		due := now.Add(7 * 24 * time.Hour)
		if err := store.ScheduleAccountDeletion(ctx, q, "A", now, due); err != nil {
			t.Fatal(err)
		}
		d, err := store.GetAccountDeletion(ctx, q, "A")
		if err != nil || !d.Due.Equal(due) || !d.Next.Equal(due) || !d.Asked.Equal(now) || !d.Started.IsZero() {
			t.Fatalf("%+v %v", d, err)
		}
		if _, err := store.GetAccountDeletion(ctx, q, "B"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("bob has none: %v", err)
		}
		// Nothing is due before its day; at its day, it is.
		if ids, err := store.DueAccountDeletions(ctx, q, due.Add(-time.Second), 10); err != nil || len(ids) != 0 {
			t.Fatalf("%v %v", ids, err)
		}
		if ids, err := store.DueAccountDeletions(ctx, q, due, 10); err != nil || len(ids) != 1 || ids[0] != "A" {
			t.Fatalf("%v %v", ids, err)
		}
		// Starting before it is due does nothing.
		if ok, err := store.StartAccountDeletion(ctx, q, "A", due.Add(-time.Second), store.AccountDeletion{MailTo: "a@example.test"}); err != nil || ok {
			t.Fatalf("started early: %v %v", ok, err)
		}
		// A cancel while nothing is under way removes it; a second finds none.
		if _, ok, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if _, ok, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil || ok {
			t.Fatalf("canceled twice: %v %v", ok, err)
		}
		// Asked again and started: a sign-in no longer cancels it, and asking again changes nothing.
		if err := store.ScheduleAccountDeletion(ctx, q, "A", now, due); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.StartAccountDeletion(ctx, q, "A", due, store.AccountDeletion{MailTo: "a@example.test", MailName: "Alice", MailUser: "alice", MailLang: "en-US"}); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if _, ok, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil || ok {
			t.Fatalf("an attempt under way was canceled: %v %v", ok, err)
		}
		if err := store.ScheduleAccountDeletion(ctx, q, "A", now, due.Add(time.Hour)); !errors.Is(err, store.ErrDeletionStarted) {
			t.Fatalf("asked again under way: %v", err)
		}
		// A start again (a run cut short) keeps its first time and its mail.
		if ok, err := store.StartAccountDeletion(ctx, q, "A", due.Add(time.Hour), store.AccountDeletion{MailTo: "other@example.test"}); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		d, _ = store.GetAccountDeletion(ctx, q, "A")
		if !d.Started.Equal(due) || d.MailTo != "a@example.test" || d.MailUser != "alice" || d.MailLang != "en-US" || d.MailName != "Alice" {
			t.Fatalf("%+v", d)
		}
		// A blocker ends the attempt (a sign-in cancels again) and moves the next try a day on; told once per reason.
		if isNew, err := store.BlockAccountDeletion(ctx, q, "A", "last_admin", due.Add(24*time.Hour)); err != nil || !isNew {
			t.Fatalf("%v %v", isNew, err)
		}
		if isNew, err := store.BlockAccountDeletion(ctx, q, "A", "last_admin", due.Add(48*time.Hour)); err != nil || isNew {
			t.Fatalf("the same reason again is not new: %v %v", isNew, err)
		}
		d, _ = store.GetAccountDeletion(ctx, q, "A")
		if !d.Started.IsZero() || d.Blocked != "last_admin" || !d.Next.Equal(due.Add(48*time.Hour)) || !d.Due.Equal(due) {
			t.Fatalf("%+v", d)
		}
		if ids, _ := store.DueAccountDeletions(ctx, q, due.Add(time.Hour), 10); len(ids) != 0 {
			t.Fatalf("a blocked deletion is tried a day later: %v", ids)
		}
		if m, err := store.AccountDeletionsDue(ctx, q, []string{"A", "B"}); err != nil || len(m) != 1 || !m["A"].Due.Equal(due) {
			t.Fatalf("%v %v", m, err)
		}
		if _, ok, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil || !ok {
			t.Fatalf("a blocked deletion is canceled by a sign-in: %v %v", ok, err)
		}
		if err := store.FinishAccountDeletion(ctx, q, "A"); err != nil {
			t.Fatal(err)
		}
	})
}

// A deletion that Apple's notice causes never takes the place of one that waits; one the person asks for does.
func TestADeletionThatAppleCausesMovesNoOther(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		mkUser(t, st, "A", "alice", "member")
		now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		by := func(at, due time.Time, want bool) {
			t.Helper()
			if ok, err := store.ScheduleAppleDeletion(ctx, q, "A", at, due); err != nil || ok != want {
				t.Fatalf("%v %v", ok, err)
			}
		}
		is := func(cause string, asked, due time.Time) {
			t.Helper()
			d, err := store.GetAccountDeletion(ctx, q, "A")
			if err != nil || d.Cause != cause || !d.Asked.Equal(asked) || !d.Due.Equal(due) || !d.Next.Equal(due) {
				t.Fatalf("%+v %v", d, err)
			}
		}
		first, later := now.Add(30*24*time.Hour), now.Add(40*24*time.Hour)
		by(now, first, true)
		by(now.Add(time.Hour), later, false)
		by(now, now, false)
		is(store.DeletionByApple, now, first)
		if err := store.ScheduleAccountDeletion(ctx, q, "A", now, later); err != nil {
			t.Fatal(err)
		}
		is("", now, later)
		by(now, first, false)
		is("", now, later)
		if cause, ok, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil || !ok || cause != "" {
			t.Fatalf("%q %v %v", cause, ok, err)
		}
		by(now, first, true)
		if m, err := store.AccountDeletionsDue(ctx, q, []string{"A"}); err != nil || m["A"].Cause != store.DeletionByApple {
			t.Fatalf("%v %v", m, err)
		}
		if cause, ok, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil || !ok || cause != store.DeletionByApple {
			t.Fatalf("%q %v %v", cause, ok, err)
		}
	})
}

// The only active administrator of an organisation that has other active members blocks their own deletion; one
// who shares the role, or who is alone there, does not.
func TestTheSoleAdministratorOfAnOrganisationWithMembersIsFound(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		twoTenants(t, st)
		mkUser(t, st, "X", "xavier", "member")
		mkUser(t, st, "Y", "yolanda", "member")
		addMember(t, st, tenA, "X", "admin") // Globex: Ua is a member too
		addMember(t, st, tenB, "X", "admin") // Acme: Ub is a member too, and Y is a second administrator
		addMember(t, st, tenB, "Y", "admin")
		orgs, err := store.SoleAdminOrgs(ctx, q, "X")
		if err != nil || len(orgs) != 1 || orgs[0].ID != tenA || orgs[0].Slug != "globex" || orgs[0].Name != "Globex" {
			t.Fatalf("%+v %v", orgs, err)
		}
		// The other administrator suspended: X is the only active one of Acme now.
		if _, err := q.Exec(ctx, `UPDATE tenant_members SET state = 'suspended' WHERE tenant_id = ? AND user_id = 'Y'`, tenB); err != nil {
			t.Fatal(err)
		}
		if orgs, _ := store.SoleAdminOrgs(ctx, q, "X"); len(orgs) != 2 {
			t.Fatalf("%+v", orgs)
		}
		// Alone in an organisation, nobody is left to manage: no blocker.
		if _, err := q.Exec(ctx, `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id IN ('Ua')`, tenA); err != nil {
			t.Fatal(err)
		}
		if orgs, _ := store.SoleAdminOrgs(ctx, q, "X"); len(orgs) != 1 || orgs[0].ID != tenB {
			t.Fatalf("%+v", orgs)
		}
	})
}

func TestAddressLeavingFollowsTheDeletionOfItsPerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
		for _, u := range []store.User{{ID: "A", Username: "a", Email: "Ann@example.test"}, {ID: "B", Username: "b", Email: "ben@example.test"}} {
			u.Name, u.EmailVerified, u.Role, u.Created = u.ID, true, "member", now
			if err := store.InsertUser(ctx, q, u); err != nil {
				t.Fatal(err)
			}
		}
		check := func(email string, want bool) {
			t.Helper()
			if got, err := store.AddressLeaving(ctx, q, email); err != nil || got != want {
				t.Fatalf("%q: %v %v, want %v", email, got, err, want)
			}
		}
		check("ann@example.test", false)
		if err := store.ScheduleAccountDeletion(ctx, q, "A", now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		check("ann@example.test", true)
		check("Ann@Example.test", true)
		check("ben@example.test", false)
		check("nobody@example.test", false)
		check("", false)
		if _, _, err := store.CancelAccountDeletion(ctx, q, "A"); err != nil {
			t.Fatal(err)
		}
		check("ann@example.test", false)
	})
}
