package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A request moves from the states the caller names and no other, before its deadline: of two
// answers to one request exactly one wins, and a deadline that has passed decides nothing.
func TestAccessRequestsMoveOnlyFromTheStatesNamedBeforeTheirDeadline(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		for _, id := range []string{"R1", "R2"} {
			if err := store.InsertUser(ctx, st.Q(), store.User{ID: id, Username: id, Name: id, Role: "member", Created: now}); err != nil {
				t.Fatal(err)
			}
		}
		r := store.AccessRequest{ID: "va_1", Tenant: store.DefaultTenantID, Kind: store.AccessViewAs, Requester: "R1", Subject: "R2", Key: "s:R2", Reason: "why",
			State: store.AccessApproval, Notify: "before", Created: now, Expires: now.Add(24 * time.Hour)}
		if err := store.InsertAccessRequest(ctx, st.Q(), r); err != nil {
			t.Fatal(err)
		}
		got, err := store.FindAccessRequest(ctx, st.Q(), "R1", store.AccessViewAs, "s:R2")
		if err != nil || got.ID != "va_1" || got.Notify != "before" || got.State != store.AccessApproval || !got.Expires.Equal(r.Expires) {
			t.Fatalf("%+v %v", got, err)
		}
		// After the deadline nothing moves it; a state that is not named moves nothing.
		if ok, err := store.MoveAccessRequest(ctx, st.Q(), "va_1", []string{store.AccessApproval}, store.AccessReady, now.Add(25*time.Hour), store.AccessChange{}); err != nil || ok {
			t.Fatalf("moved after the deadline: %v %v", ok, err)
		}
		if ok, err := store.MoveAccessRequest(ctx, st.Q(), "va_1", []string{store.AccessConsent}, store.AccessStarted, time.Time{}, store.AccessChange{}); err != nil || ok {
			t.Fatalf("moved from a state it was not in: %v %v", ok, err)
		}
		// Two answers: one wins.
		ch := store.AccessChange{Approver: "R2", Decided: now, Expires: now.Add(48 * time.Hour)}
		if ok, err := store.MoveAccessRequest(ctx, st.Q(), "va_1", []string{store.AccessApproval}, store.AccessReady, now, ch); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if ok, err := store.MoveAccessRequest(ctx, st.Q(), "va_1", []string{store.AccessApproval}, store.AccessDenied, now, ch); err != nil || ok {
			t.Fatalf("a second answer won: %v %v", ok, err)
		}
		got, _ = store.GetAccessRequest(ctx, st.Q(), "va_1")
		if got.State != store.AccessReady || got.Approver != "R2" || !got.Expires.Equal(now.Add(48*time.Hour)) {
			t.Fatalf("%+v", got)
		}
		// What is over is not found for the requester; the last one still is.
		if _, err := store.MoveAccessRequest(ctx, st.Q(), "va_1", []string{store.AccessReady}, store.AccessStarted, time.Time{}, store.AccessChange{Started: now}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FindAccessRequest(ctx, st.Q(), "R1", store.AccessViewAs, "s:R2"); err == nil {
			t.Fatal("a used request is open")
		}
		if l, err := store.LastAccessRequest(ctx, st.Q(), "R1", store.AccessViewAs, "s:R2"); err != nil || l.State != store.AccessStarted || l.Started.IsZero() {
			t.Fatalf("%+v %v", l, err)
		}
		// Old requests are pruned.
		if err := store.PruneAccessRequests(ctx, st.Q(), now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetAccessRequest(ctx, st.Q(), "va_1"); err == nil {
			t.Fatal("an old request was kept")
		}
	})
}
