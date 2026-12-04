// Package localstate is the engine's own database: one SQLite file that keeps
// what is a person's, not the space's (drafts, favourites, folder moves, the
// marks of notifications). It runs the statements of internal/userstate, the
// same ones the server's state database runs, so the two answer alike.
//
// It is a leaf of the client set (internal/boundary): it imports the engine's
// SQLite driver and userstate, and nothing else of this module. Its rows are
// keyed by space from the start, with no foreign keys: the space is a
// directory, not a row, and what a row names may be gone.
package localstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite"

	"petalbook.app/server/internal/userstate"
)

// Version is the schema this build writes and reads (PRAGMA user_version).
// A file with another version is refused, never changed: a newer one was made
// by a newer engine.
const Version = 1

// schema makes the tables. Text compares as bytes (SQLite's own default), as
// the server's tables are made to.
const schema = `
CREATE TABLE meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE drafts (
  space_id TEXT NOT NULL,
  page_id  TEXT NOT NULL,
  user_id  TEXT NOT NULL,
  base_rev TEXT NOT NULL,
  meta     TEXT NOT NULL,
  body     TEXT NOT NULL,
  version  TEXT NOT NULL DEFAULT '',
  created  INTEGER NOT NULL,
  updated  INTEGER NOT NULL,
  held     INTEGER NOT NULL DEFAULT 0,
  due      INTEGER NOT NULL,
  PRIMARY KEY (space_id, page_id, user_id)
);
CREATE INDEX drafts_due ON drafts(held, due);
CREATE INDEX drafts_user ON drafts(user_id);

CREATE TABLE favorites (
  user_id  TEXT NOT NULL,
  space_id TEXT NOT NULL,
  kind     TEXT NOT NULL,
  target   TEXT NOT NULL,
  position INTEGER NOT NULL,
  created  INTEGER NOT NULL,
  PRIMARY KEY (user_id, space_id, kind, target)
);
CREATE INDEX favorites_order ON favorites(user_id, space_id, position);
CREATE INDEX favorites_space ON favorites(space_id);

CREATE TABLE folder_moves (
  space_id  TEXT NOT NULL,
  from_path TEXT NOT NULL,
  to_path   TEXT NOT NULL,
  created   INTEGER NOT NULL,
  PRIMARY KEY (space_id, from_path, to_path)
);

-- Nothing writes a row in this version (the server's producers are not
-- here); the shared read path needs the table, and a later version puts
-- notices of its own in it.
CREATE TABLE notifications (
  id        TEXT PRIMARY KEY,
  user_id   TEXT NOT NULL,
  tenant_id TEXT NOT NULL,
  kind      TEXT NOT NULL,
  ref       TEXT NOT NULL DEFAULT '',
  payload   TEXT NOT NULL DEFAULT '{}',
  created   INTEGER NOT NULL,
  read_at   INTEGER
);
CREATE INDEX notifications_user ON notifications(user_id, id DESC);
CREATE INDEX notifications_unread ON notifications(user_id) WHERE read_at IS NULL;
CREATE INDEX notifications_tenant ON notifications(tenant_id);

CREATE TABLE notification_seen (
  user_id TEXT NOT NULL,
  key     TEXT NOT NULL,
  sig     TEXT NOT NULL,
  seen    INTEGER NOT NULL,
  PRIMARY KEY (user_id, key)
);
`

// State is the engine's database. It is safe for concurrent use.
type State struct {
	db *sql.DB
}

// Open opens the file, making it when it is new. A file made by another
// version of the schema is an error.
func Open(ctx context.Context, path string) (*State, error) {
	if path == "" {
		return nil, errors.New("localstate: no database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// A file: URI keeps characters such as ? and # in the path from being read
	// as options. One connection does everything: SQLite has one writer anyway,
	// and this way a write never fails with SQLITE_BUSY inside the process.
	// FULL: a draft answered with 200 must survive a power cut.
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "busy_timeout(10000)")
	q.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &State{db: db}
	if err := s.prepare(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("localstate: %s: %w", abs, err)
	}
	return s, nil
}

// prepare makes the schema in a file that has none, and refuses one made by
// another version.
func (s *State) prepare(ctx context.Context) error {
	return s.Tx(ctx, "", func(q userstate.Q) error {
		var v int
		if err := q.QueryRow(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
			return err
		}
		switch {
		case v == Version:
			return nil
		case v != 0:
			return fmt.Errorf("the file is of schema version %d; this engine reads version %d", v, Version)
		}
		var tables int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tables); err != nil {
			return err
		}
		if tables != 0 {
			return errors.New("the file is not an engine's state: it has tables and no schema version")
		}
		if _, err := q.Exec(ctx, schema); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `PRAGMA user_version = `+strconv.Itoa(Version))
		return err
	})
}

// Close closes the file.
func (s *State) Close() error { return s.db.Close() }

// runner is what a database and a transaction both are.
type runner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type bound struct{ r runner }

func (b bound) Exec(ctx context.Context, q string, a ...any) (sql.Result, error) {
	return b.r.ExecContext(ctx, q, a...)
}

func (b bound) Query(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	return b.r.QueryContext(ctx, q, a...)
}

func (b bound) QueryRow(ctx context.Context, q string, a ...any) *sql.Row {
	return b.r.QueryRowContext(ctx, q, a...)
}

// Q runs queries outside a transaction. Never call it inside the function of
// Tx: the one connection is the transaction's.
func (s *State) Q() userstate.Q { return bound{s.db} }

// Tx runs fn in one transaction, committed when it returns nil. The file has
// one writer and a transaction takes it when it begins, so two transactions of
// a person cannot interleave and lockUser has nothing more to do. fn is given
// the transaction alone, so nothing it does can read a setting while it is open.
func (s *State) Tx(ctx context.Context, lockUser string, fn func(q userstate.Q) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(bound{tx}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Created is when the file was made, which is when the person came to be:
// the first time it is asked, it is now (as now says) and kept.
func (s *State) Created(ctx context.Context, now time.Time) (time.Time, error) {
	var created time.Time
	err := s.Tx(ctx, "", func(q userstate.Q) error {
		if _, err := q.Exec(ctx, `INSERT INTO meta(key, value) VALUES ('created', ?) ON CONFLICT (key) DO NOTHING`, strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
			return err
		}
		var raw string
		if err := q.QueryRow(ctx, `SELECT value FROM meta WHERE key = 'created'`).Scan(&raw); err != nil {
			return err
		}
		ms, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return err
		}
		created = time.UnixMilli(ms).UTC()
		return nil
	})
	return created, err
}
