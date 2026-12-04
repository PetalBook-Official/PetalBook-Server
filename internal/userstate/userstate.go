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
)

// Q is what queries run on: the database, or a transaction of it.
type Q interface {
	Exec(ctx context.Context, query string, args ...any) (sql.Result, error)
	Query(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRow(ctx context.Context, query string, args ...any) *sql.Row
}
