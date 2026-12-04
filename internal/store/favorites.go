package store

import (
	"context"
)

// LockFavorites makes the rest of the transaction the only one changing the
// favourites of this person in this space: the user's row is the lock (see
// lockRow).
func LockFavorites(ctx context.Context, q Q, userID string) error {
	return lockRow(ctx, q, "users", userID)
}
