// Package userstate is what one person's state is kept with: drafts,
// favourites, folder moves, the marks of notifications. The server's state
// database (internal/store) and the engine's own file run the same statements
// on it, so the two cannot answer differently.
//
// It is a leaf of the client set (internal/boundary): it imports database/sql
// and nothing of this module.
package userstate

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The ids the single-user server and the engine give their one person, their
// one space and its inbox. The rows of a person's state are keyed by them, so
// both hosts say the same.
const (
	// LocalUserID is the id of the one person.
	LocalUserID = "local"
	// LocalSpaceID is the id of the one space.
	LocalSpaceID = "default"
	// DefaultInbox is the folder quick notes go to unless another is chosen.
	DefaultInbox = "Inbox"
)

// ErrNotFound: the row asked for is not there.
var ErrNotFound = errors.New("not found")

func ms(t time.Time) int64     { return t.UnixMilli() }
func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// Q is what queries run on: the database, or a transaction of it.
type Q interface {
	Exec(ctx context.Context, query string, args ...any) (sql.Result, error)
	Query(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRow(ctx context.Context, query string, args ...any) *sql.Row
}
