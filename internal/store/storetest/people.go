package storetest

import (
	"context"
	"time"

	"petalbook.app/server/internal/store"
)

// InsertUserIn makes the account and, for an organisation (any tenant but the
// default, the personal home everyone is in), its membership there with the
// account's Role (member when empty), joined as the account was created. It
// adds no cap, audit row or cache: it is how a test says "this person is in
// that organisation".
func InsertUserIn(ctx context.Context, q store.Q, u store.User, tenant string) error {
	role := u.Role
	if tenant == "" || tenant == store.DefaultTenantID {
		return store.InsertUser(ctx, q, u)
	}
	if role == "" {
		role = "member"
	}
	u.Role = ""
	if err := store.InsertUser(ctx, q, u); err != nil {
		return err
	}
	now := u.Created
	if now.IsZero() {
		now = time.Now()
	}
	_, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: tenant, User: u.ID, Role: role, Via: store.ViaAdmin, Now: now})
	return err
}
