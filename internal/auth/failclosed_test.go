package auth

import (
	"context"
	"errors"
	"testing"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// An error loading a person's memberships refuses the sign-in or the session check: no gate is ever read as the
// personal home's for want of the memberships (the interim rule of 3.7 fails closed).
func TestAFailureToLoadMembershipsRefusesNeverFallsBackToTheHome(t *testing.T) {
	t.Parallel()
	s := &Service{entryHook: func(context.Context, string) (*store.User, authz.Subject, error) {
		return nil, authz.Subject{}, errors.New("the database is away")
	}}
	u := &store.User{ID: "U1", Role: "member"}
	ctx := context.Background()
	if _, err := s.heldTo(ctx, u); err == nil {
		t.Fatal("heldTo answered without the memberships")
	}
	if !s.localRefusedUser(ctx, &secState{}, u) {
		t.Fatal("a password or passkey sign-in goes on without the memberships")
	}
	if !s.passkeyRoleHeldBy(ctx, &secState{}, u) {
		t.Fatal("a passkey is not asked for without the memberships")
	}
	if idle, max := s.lifetimesOfPerson(ctx, &secState{}, u); idle > 0 || max > 0 {
		t.Fatalf("a session keeps lifetimes of %v and %v without the memberships", idle, max)
	}
}
