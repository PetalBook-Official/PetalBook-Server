package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/userstate"
	"petalbook.app/server/internal/userstate/userstatetest"
)

// The server's state database keeps a person's own state with the statements of
// internal/userstate, on SQLite and on PostgreSQL, and answers as the engine's
// own file does: the same suite runs on both.
//
// It does not run in parallel: its part on two writers of one draft sets a hook
// that every PutDraft of the binary would meet.
func TestUserStateConformsToTheSharedSuite(t *testing.T) {
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			userstatetest.Run(t, func(t *testing.T) userstatetest.Backend {
				st := storetest.Open(t, backend)
				return userstatetest.Backend{
					Q: st.Q(),
					Tx: func(ctx context.Context, lockUser string, fn func(q userstate.Q) error) error {
						return st.Tx(ctx, func(q store.Q) error {
							// The person's row is the lock of their favourites.
							if lockUser != "" {
								if err := store.LockFavorites(ctx, q, lockUser); err != nil {
									return err
								}
							}
							return fn(q)
						})
					},
					Seed: func(t *testing.T, r userstatetest.Rows) {
						t.Helper()
						now := time.Now()
						for _, id := range r.Users {
							mkUser(t, st, id, strings.ToLower(id), "member")
						}
						for _, id := range r.Spaces {
							mkSpace(t, st, id, strings.ToLower(id))
						}
						for _, id := range r.Tenants {
							if err := store.InsertTenant(ctx, st.Q(), store.Tenant{ID: id, Slug: strings.ToLower(id), Name: id, Created: now, Updated: now}); err != nil {
								t.Fatal(err)
							}
						}
					},
				}
			})
		})
	}
}

// The server's registry of notification kinds names the kinds userstate does,
// in the same order, so that what the shared handlers accept as a filter is
// what the server produces.
func TestTheRegistryHasTheKindNamesOfUserstate(t *testing.T) {
	t.Parallel()
	var names []string
	for _, k := range store.NotifyKinds {
		names = append(names, k.Kind)
	}
	if !slices.Equal(names, userstate.NotifyKindNames) {
		t.Fatalf("store.NotifyKinds names %v, userstate.NotifyKindNames %v", names, userstate.NotifyKindNames)
	}
}
