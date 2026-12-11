package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The welcome pages' record of a person (Core's docs/api.md, "Welcome pages"): set once, never again, and read
// by one lookup.

func TestWelcomeIsGivenOnceAndNeverAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "W1", "w1", "member")
		w, err := store.GetWelcome(ctx, st.Q(), "W1")
		if err != nil || !w.Given.IsZero() || w.Tenant != "" || w.Tries != 0 || !w.Live {
			t.Fatalf("%+v %v", w, err)
		}
		if due, err := store.WelcomeDue(ctx, st.Q(), "W1"); err != nil || !due {
			t.Fatalf("a new account is due: %v %v", due, err)
		}
		at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
		if ok, err := store.MarkWelcomeGiven(ctx, st.Q(), "W1", at); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		// The second mark changes nothing, and keeps the first time.
		if ok, err := store.MarkWelcomeGiven(ctx, st.Q(), "W1", at.Add(time.Hour)); err != nil || ok {
			t.Fatalf("marked twice: %v %v", ok, err)
		}
		w, _ = store.GetWelcome(ctx, st.Q(), "W1")
		if !w.Given.Equal(at) {
			t.Fatalf("%v", w.Given)
		}
		if due, _ := store.WelcomeDue(ctx, st.Q(), "W1"); due {
			t.Fatal("an account that was dealt with is not due")
		}
		// A gave-up job after the mark counts for nothing.
		if err := store.WelcomeGaveUp(ctx, st.Q(), "W1"); err != nil {
			t.Fatal(err)
		}
		if w, _ = store.GetWelcome(ctx, st.Q(), "W1"); w.Tries != 0 {
			t.Fatalf("tries %d", w.Tries)
		}
	})
}

func TestWelcomeGivesUpAfterThreeTriesAndSkipsTheDisabledAndTheGone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "W2", "w2", "member")
		for i := 0; i < store.WelcomeMaxTries; i++ {
			if due, _ := store.WelcomeDue(ctx, st.Q(), "W2"); !due {
				t.Fatalf("not due after %d tries", i)
			}
			if err := store.WelcomeGaveUp(ctx, st.Q(), "W2"); err != nil {
				t.Fatal(err)
			}
		}
		if due, _ := store.WelcomeDue(ctx, st.Q(), "W2"); due {
			t.Fatal("still due after the tries ran out")
		}
		if due, err := store.WelcomeDue(ctx, st.Q(), "nobody"); err != nil || due {
			t.Fatalf("%v %v", due, err)
		}
		if _, err := store.GetWelcome(ctx, st.Q(), "nobody"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		mkUser(t, st, "W3", "w3", "member")
		if _, err := st.Q().Exec(ctx, `UPDATE users SET disabled = 1 WHERE id = 'W3'`); err != nil {
			t.Fatal(err)
		}
		if due, _ := store.WelcomeDue(ctx, st.Q(), "W3"); due {
			t.Fatal("a disabled account is not due")
		}
	})
}

func TestWelcomeRemembersTheOrganisationTheAccountWasMadeIn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "W4", "w4", "member")
		if err := store.SetWelcomeTenant(ctx, st.Q(), "W4", "ORG0000001"); err != nil {
			t.Fatal(err)
		}
		if w, _ := store.GetWelcome(ctx, st.Q(), "W4"); w.Tenant != "ORG0000001" {
			t.Fatalf("%+v", w)
		}
		if err := store.SetWelcomeTenant(ctx, st.Q(), "nobody", "x"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

func TestSpaceBriefSaysWhereASpaceBelongsAndWhetherItIsPersonal(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "W5", "w5", "member")
		now := time.Now()
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "SP00000001", "Shared", "", "", now); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "SP00000002", "My notes", "W5", "", now); err != nil {
			t.Fatal(err)
		}
		b, err := store.GetSpaceBrief(ctx, st.Q(), "SP00000001")
		if err != nil || b.Personal || b.Name != "Shared" || b.TenantID != store.DefaultTenantID {
			t.Fatalf("%+v %v", b, err)
		}
		if b, err = store.GetSpaceBrief(ctx, st.Q(), "SP00000002"); err != nil || !b.Personal {
			t.Fatalf("%+v %v", b, err)
		}
		if _, err := store.GetSpaceBrief(ctx, st.Q(), "gone"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if id, err := store.PersonalSpaceOf(ctx, st.Q(), "W5"); err != nil || id != "SP00000002" {
			t.Fatalf("%q %v", id, err)
		}
		if id, _ := store.PersonalSpaceOf(ctx, st.Q(), "nobody"); id != "" {
			t.Fatalf("%q", id)
		}
	})
}
