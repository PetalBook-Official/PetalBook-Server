package store

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Upgrading a database of an earlier release, at the start of the server
// (docs/design/database.md, "5.6 Upgrading the database"). All of it is one
// transaction on both databases: whatever stops it, the database is as it was, for
// the next start or for the version before.

// UpgradeOptions are for a start of the server (Schema.Open).
type UpgradeOptions struct {
	// CopyDir is where a copy of the database as it was is kept, for going back to the
	// version before; "" makes none. It is a SQLite file, in gzip, for a PostgreSQL
	// database too: the version before runs on it when it is unpacked, or moves it back
	// with a backup and a restore.
	CopyDir string
	// Free is the room on the disk of a directory; false where it cannot be said.
	Free   func(dir string) (uint64, bool)
	Logger *slog.Logger
}

// CopyAge is how long the copies are kept: they are for going back soon after an
// upgrade, take room, and people who are deleted are still in them.
const CopyAge = 7 * 24 * time.Hour

// copyRoom is what has to be free beside the copy itself.
const copyRoom = 64 << 20

func copyName(version int) string { return fmt.Sprintf("schema-%d.db.gz", version) }

func (s *Store) upgrade(ctx context.Context, o UpgradeOptions) error {
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	began, from, kept, steps := time.Now(), 0, "", false
	err := s.changeSchema(ctx, func(q Q) error {
		if err := s.lockSchema(ctx, q, log); err != nil {
			return err
		}
		var err error
		if from, err = s.checkVersion(ctx, q); !errors.Is(err, ErrOlder) {
			return err // another process has upgraded it meanwhile
		}
		steps = true
		log.Info("the database is of an earlier version and is upgraded before the server starts; stopping meanwhile leaves it as it was", "from", from, "to", s.schema.Version())
		if o.CopyDir != "" {
			if kept, err = s.keepCopy(ctx, from, o); err != nil {
				return err
			}
			log.Info("a copy of the database as it was is kept", "file", kept, "days", int(CopyAge/(24*time.Hour)))
		}
		return s.runSteps(ctx, q, from, s.schema.Version(), log)
	})
	if !steps {
		return err
	}
	var unsure *commitError
	if errors.As(err, &unsure) {
		return fmt.Errorf("the upgrade of the database from schema %d to %d could not be finished; start the server again: %w", from, s.schema.Version(), err)
	}
	if err != nil {
		if kept != "" {
			os.Remove(kept) // the database itself is that
		}
		return fmt.Errorf("the database could not be upgraded from schema %d to %d and is as it was: %w", from, s.schema.Version(), err)
	}
	log.Info("the database is upgraded", "from", from, "to", s.schema.Version(), "took", time.Since(began).Round(time.Millisecond))
	return nil
}

// runSteps runs the steps from a version to another, in the transaction of
// changeSchema.
func (s *Store) runSteps(ctx context.Context, q Q, from, to int, log *slog.Logger) error {
	for v := from + 1; v <= to; v++ {
		i := v - s.schema.first - 1
		step := s.schema.steps[i]
		if log != nil {
			log.Info("upgrading the database", "schema", v, "step", step.Name)
		}
		err := s.run(ctx, q, s.schema.stepStmts[i])
		if err == nil && step.Go != nil {
			err = step.Go(ctx, q, s.dialect == Postgres)
		}
		if err == nil {
			err = s.noteVersion(ctx, q, v)
		}
		if err != nil {
			return fmt.Errorf("schema %d (%s): %w", v, step.Name, err)
		}
	}
	return nil
}

// makeVersion makes the schema of an earlier version in an empty database, with no
// row but those of schema_baseline: the rows of a dump are to come.
func (s *Store) makeVersion(ctx context.Context, q Q, version int) error {
	err := s.run(ctx, q, s.schema.firstStmts)
	if err == nil {
		err = s.run(ctx, q, []statement{{sql: makeBaseline}})
	}
	if err == nil {
		err = s.noteVersion(ctx, q, s.schema.first)
	}
	if err != nil {
		return fmt.Errorf("the first schema: %w", err)
	}
	return s.runSteps(ctx, q, s.schema.first, version, nil)
}

// commitError: the transaction was to be committed, and whether it was is not known.
type commitError struct{ error }

func (e *commitError) Unwrap() error { return e.error }

// changeSchema runs fn in a transaction that may change tables. On SQLite, dropping a
// table deletes its rows first, and with the foreign keys enforced those of other
// tables that name them; they are off for it (which only works outside a transaction)
// and checked at its end.
func (s *Store) changeSchema(ctx context.Context, fn func(Q) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if s.dialect == SQLite {
		if err := foreignKeys(ctx, conn, false); err != nil {
			return err
		}
		defer func() {
			if ferr := foreignKeys(context.WithoutCancel(ctx), conn, true); err == nil {
				err = ferr
			}
		}()
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		if s.dialect == SQLite && ctx.Err() == nil && strings.Contains(err.Error(), "SQLITE_BUSY") {
			return fmt.Errorf("another process is using the database, and may be upgrading it; stop it, or wait for it, and start again: %w", err)
		}
		return err
	}
	defer tx.Rollback()
	if err := fn(bound{s: s, r: tx, tx: &txFacts{}}); err != nil {
		return err
	}
	if s.dialect == SQLite {
		var table, parent string
		var row sql.NullInt64
		var key int
		switch err := tx.QueryRowContext(ctx, `PRAGMA foreign_key_check`).Scan(&table, &row, &parent, &key); {
		case err == nil:
			return fmt.Errorf("a row of %s names one of %s that does not exist", table, parent)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return &commitError{err}
	}
	return nil
}

// foreignKeys has a SQLite connection enforce them or not.
func foreignKeys(ctx context.Context, conn *sql.Conn, on bool) error {
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA foreign_keys = %d`, b2i(on))); err != nil {
		return err
	}
	var is bool
	if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&is); err != nil {
		return err
	}
	if is != on {
		return errors.New("SQLite did not change whether it enforces the foreign keys")
	}
	return nil
}

// lockSchema has the processes that make or upgrade the schema of a PostgreSQL
// database take turns, for the rest of the transaction. (On SQLite a transaction
// has the database alone.) Limits that the server or the role sets on the time of a
// statement or a transaction do not apply to it; waiting for a table that another
// session uses has one, so that a start says what is wrong instead of hanging.
func (s *Store) lockSchema(ctx context.Context, q Q, log *slog.Logger) error {
	if s.dialect != Postgres {
		return nil
	}
	const lock = 727274001
	if err := liftLimits(ctx, q.Query); err != nil {
		return err
	}
	var got bool
	if err := q.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(?)`, lock).Scan(&got); err != nil {
		return err
	}
	if !got {
		if log != nil {
			log.Info("another process makes or upgrades the database; waiting for it")
		}
		if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(?)`, lock); err != nil {
			return err
		}
	}
	_, err := q.Exec(ctx, `SET LOCAL lock_timeout = '60s'`)
	return err
}

// liftLimits takes the limits on the time of a statement off the PostgreSQL transaction that
// query is of.
func liftLimits(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error)) error {
	rows, err := query(ctx, `SELECT set_config(name, '0', true) FROM pg_settings
		WHERE name IN ('statement_timeout', 'lock_timeout', 'idle_in_transaction_session_timeout', 'transaction_timeout')`)
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	return errors.Join(rows.Err(), rows.Close())
}

// --- the copy --------------------------------------------------------------------------

// keepCopy writes a copy of the database, which is of this version and which nobody
// changes meanwhile, and returns its path. The file has its name only when it is whole
// and on the disk.
func (s *Store) keepCopy(ctx context.Context, version int, o UpgradeOptions) (path string, err error) {
	if err := os.MkdirAll(o.CopyDir, 0o700); err != nil {
		return "", err
	}
	path = filepath.Join(o.CopyDir, copyName(version))
	plain, packed := strings.TrimSuffix(path, ".gz")+".partial", path+".partial"
	// What an earlier start left: of a database that this one has replaced, or of the
	// same one before a stop. The database itself is whole.
	if err := errors.Join(removeDatabase(plain), removeDatabase(packed), removeDatabase(path)); err != nil {
		return "", err
	}
	if err := s.roomForCopy(ctx, o); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			removeDatabase(plain)
			removeDatabase(packed)
			err = fmt.Errorf("the copy of the database that is kept: %w", err)
		}
	}()
	f, err := os.OpenFile(plain, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) // it holds what the database does
	if err != nil {
		return "", err
	}
	defer f.Close()
	if s.dialect == SQLite {
		err = VacuumInto(ctx, s.file, plain)
	} else {
		err = s.copyToSQLite(ctx, version, plain)
	}
	if fi, serr := os.Stat(plain + "-wal"); err == nil && serr == nil && fi.Size() > 0 {
		err = errors.New("SQLite could not write all of it into the file") // and closing it does not say so
	}
	if err == nil {
		err = pack(ctx, f, packed)
	}
	if err != nil {
		return "", err
	}
	// The room of the unpacked one is needed for the upgrade.
	if err := errors.Join(f.Close(), removeDatabase(plain)); err != nil {
		return "", err
	}
	if err := os.Rename(packed, path); err != nil {
		return "", err
	}
	if d, err := os.Open(o.CopyDir); err == nil {
		d.Sync()
		d.Close()
	}
	return path, nil
}

// pack writes a file in gzip to dst, which must not exist, and has it on the disk.
func pack(ctx context.Context, from io.Reader, dst string) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err != nil {
		return err
	}
	for err == nil && ctx.Err() == nil {
		_, err = io.CopyN(z, from, 16<<20)
	}
	if err != nil && err != io.EOF {
		return err
	}
	return errors.Join(ctx.Err(), z.Close(), f.Sync(), f.Close())
}

// roomForCopy refuses to begin where the disk would be full in the middle. For a while
// the copy is there twice, unpacked and packed, which may be no smaller; after that, on
// SQLite, the upgrade itself may write as much as the database again.
func (s *Store) roomForCopy(ctx context.Context, o UpgradeOptions) error {
	if o.Free == nil {
		return nil
	}
	free, ok := o.Free(o.CopyDir)
	if !ok {
		return nil
	}
	var size uint64
	var err error
	if s.dialect == SQLite {
		err = s.Q().QueryRow(ctx, `SELECT page_count * page_size FROM pragma_page_count, pragma_page_size`).Scan(&size)
	} else {
		size, err = s.unpackedSize(ctx)
	}
	if err != nil {
		return err
	}
	if need := 2*size + copyRoom; free < need {
		return fmt.Errorf("a copy of the database is kept before it is upgraded, and there is no room for it: %s has %d MB free, and %d MB are needed. Make room, or make a copy or a backup of your own and start with --upgrade-copy=false", o.CopyDir, free>>20, need>>20)
	}
	return nil
}

// unpackedSize is about what the rows and indexes of a PostgreSQL database take in a SQLite
// file. PostgreSQL keeps long texts compressed, SQLite does not: its own size says too little.
func (s *Store) unpackedSize(ctx context.Context) (size uint64, err error) {
	err = s.Tx(ctx, func(q Q) error {
		if err := liftLimits(ctx, q.Query); err != nil {
			return err
		}
		tables, err := s.tableNames(ctx, q)
		if err != nil {
			return err
		}
		for name := range tables {
			var n uint64
			if err := q.QueryRow(ctx, `SELECT COALESCE(SUM(octet_length(t::text)), 0)::bigint + pg_indexes_size('`+name+`'::regclass) FROM `+name+` t`).Scan(&n); err != nil {
				return err
			}
			size += n
		}
		return nil
	})
	return size, err
}

// VacuumInto writes a consistent copy of the SQLite database src, which may be in use,
// to dst: a path where nothing or an empty file is.
func VacuumInto(ctx context.Context, src, dst string) error {
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(10000)")
	abs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `VACUUM INTO '`+strings.ReplaceAll(dst, `'`, `''`)+`'`)
	return err
}

// copyToSQLite writes the rows of a PostgreSQL database, read in one snapshot, into a
// SQLite database of the same version at dst.
func (s *Store) copyToSQLite(ctx context.Context, version int, dst string) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := liftLimits(ctx, tx.QueryContext); err != nil {
		return err
	}
	snap := &Snapshot{tx: tx, dialect: Postgres}
	to, err := s.schema.connect(dst)
	if err != nil {
		return err
	}
	err = to.changeSchema(ctx, func(q Q) error {
		if err := to.makeVersion(ctx, q, version); err != nil {
			return err
		}
		tables, err := to.tableNames(ctx, q)
		if err != nil {
			return err
		}
		delete(tables, "schema_baseline")
		for name := range tables {
			if _, err := q.Exec(ctx, `DELETE FROM `+name); err != nil { // what a step put there
				return err
			}
			if err := copyTable(ctx, snap, q, name); err != nil {
				return fmt.Errorf("table %s: %w", name, err)
			}
		}
		return nil
	})
	return errors.Join(err, to.Close())
}

func copyTable(ctx context.Context, from *Snapshot, to Q, name string) error {
	head, err := from.DumpNoRows(ctx, name)
	if err != nil {
		return err
	}
	r, w := io.Pipe()
	var sent TableDump
	done := make(chan struct{})
	go func() {
		defer close(done)
		var err error
		sent, err = from.DumpTable(ctx, name, w)
		w.CloseWithError(err)
	}()
	n, err := loadRows(ctx, to, name, head.Columns, r)
	r.Close()
	<-done
	if err == nil && n != sent.Rows {
		err = fmt.Errorf("%d of %d rows", n, sent.Rows)
	}
	return err
}

// removeDatabase removes a SQLite file and what belongs to it.
func removeDatabase(path string) error {
	var errs []error
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoveOldCopies removes the copies in dir that are older than CopyAge, and what is left
// of unfinished ones. A copy that was unpacked there has another name, and stays.
func RemoveOldCopies(dir string, now time.Time) error {
	var errs []error
	for _, pattern := range []string{"schema-*.db.gz", "schema-*.partial*"} {
		files, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return err
		}
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil && now.Sub(fi.ModTime()) > CopyAge {
				errs = append(errs, removeDatabase(f))
			}
		}
	}
	return errors.Join(errs...)
}
