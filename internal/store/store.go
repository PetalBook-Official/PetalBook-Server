// Package store is the state database: users, sign-in, spaces and drafts. It
// runs on SQLite (the default, one file) and PostgreSQL with one schema and one
// set of queries: only TEXT and BIGINT columns, times as Unix milliseconds,
// booleans as 0/1, and "?" placeholders that are rewritten for PostgreSQL.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // PostgreSQL driver
	"modernc.org/sqlite"

	"petalbook.app/core/client/userstate"
)

// Dialect names the database in use.
type Dialect string

const (
	SQLite   Dialect = "sqlite"
	Postgres Dialect = "postgres"
)

// Errors the callers map to answers.
var (
	ErrNotFound = userstate.ErrNotFound
	ErrExists   = errors.New("already exists")
)

// Store is safe for concurrent use.
type Store struct {
	// observe is told of every statement, for tests (ObserveQueries).
	observe atomic.Pointer[func(string)]
	// pushDue is told when a row is written that is to be pushed (OnPushDue).
	pushDue atomic.Pointer[func(at time.Time)]

	db *sql.DB
	// rdb is SQLite's pool of read-only connections (nil on PostgreSQL), which
	// the reads outside a transaction use (see Q).
	rdb     *sql.DB
	dialect Dialect
	// schema is what this build knows of the versions of the database (schema.go).
	schema *Schema
	// file is the path of a SQLite database.
	file    string
	rebinds sync.Map // query -> rewritten query (PostgreSQL only)
	// people is what NoteActive and NoteWrite remember of who was written lately.
	people noted
	// clients is what the usage overview remembers of who was counted today (clientusage.go).
	clients countedToday
	// settled is told what a committed transaction changed in what spaces count (OnUsageSettled).
	settled func(ctx context.Context, touched []Touched)
	// tenantState is which tenants are disabled (see TenantDisabled).
	tenantState atomic.Pointer[tenantState]
	// customRoles is whether any custom role may exist (see CustomRoles).
	customRoles atomic.Bool
	// customRolesRead is when the roles table was last looked at while no role was known (unix ms), and
	// roleGate says whether a tenant has the feature custom roles (see SetRoleGate).
	customRolesRead atomic.Int64
	roleGate        atomic.Pointer[func(ctx context.Context, tenant string) bool]
	// localeWarning is what is wrong with a PostgreSQL database's locale ("" when
	// nothing is; see LocaleWarning).
	localeWarning string
	// shared holds one object per kind that every user of the store must share
	// (see Shared).
	shared sync.Map
	// hold is that of a restored site (hold.go), nil on every other.
	hold atomic.Pointer[holdState]
}

// Shared returns the one object of a kind that belongs to this store, making it
// with make the first time: the layered settings and the secrets are one cache
// each, however many services read them.
func (s *Store) Shared(kind string, make func() any) any {
	if v, ok := s.shared.Load(kind); ok {
		return v
	}
	v, _ := s.shared.LoadOrStore(kind, make())
	return v
}

// Q is what queries run on: the database, or a transaction of it. It is the
// client set's (userstate.Q), so that the statements of a person's own state
// run on the server's database and on the engine's file alike.
type Q = userstate.Q

type runner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type bound struct {
	s *Store
	r runner
	// reads, when set, runs the plain SELECTs (see Q).
	reads runner
	// tx, set on the handle of a transaction of Tx, collects what is told after it commits.
	tx *txFacts
}

// txFacts is what a transaction says to the code that owns the quotas once it has
// committed: whose usage a change of where a space lives (and so of what it counts)
// reached (see Store.OnUsageSettled).
type txFacts struct{ touched []Touched }

// OnUsageSettled sets what is told, after the transaction that made it commits, that a
// space started or stopped counting its bytes (it moved to storage of the person's own,
// or back): the people and tenants whose rows the change reached. The quota service
// looks at them again, so that a space is read only no longer than its row is over.
// Set it before serving; nil for none.
func (s *Store) OnUsageSettled(f func(ctx context.Context, touched []Touched)) { s.settled = f }

// noteTouched remembers, in the transaction q is, that the space's counted bytes changed.
func noteTouched(ctx context.Context, q Q, spaceID string) error {
	b, ok := q.(bound)
	if !ok || b.tx == nil {
		return nil
	}
	r, err := readSpaceUsage(ctx, q, spaceID)
	if err != nil {
		return err
	}
	b.tx.touched = append(b.tx.touched, Touched{UserID: r.user, TenantID: r.tenant})
	return nil
}

func (b bound) Exec(ctx context.Context, q string, a ...any) (sql.Result, error) {
	b.s.observed(q)
	return b.r.ExecContext(ctx, b.s.rebind(q), a...)
}
func (b bound) Query(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	b.s.observed(q)
	return b.reader(q).QueryContext(ctx, b.s.rebind(q), a...)
}
func (b bound) QueryRow(ctx context.Context, q string, a ...any) *sql.Row {
	b.s.observed(q)
	return b.reader(q).QueryRowContext(ctx, b.s.rebind(q), a...)
}

// ObserveQueries has f told of every statement run from here on, for tests that
// count them; nil stops it.
func (s *Store) ObserveQueries(f func(query string)) {
	if f == nil {
		s.observe.Store(nil)
		return
	}
	s.observe.Store(&f)
}

func (s *Store) observed(q string) {
	if f := s.observe.Load(); f != nil {
		(*f)(q)
	}
}

// reader is where a query runs: a plain SELECT on the read pool when there is
// one, anything else (a PRAGMA, a statement with RETURNING) on r.
func (b bound) reader(q string) runner {
	if b.reads != nil && isPlainSelect(q) {
		return b.reads
	}
	return b.r
}

// isPlainSelect reports whether q is a SELECT, which a read-only connection can
// run.
func isPlainSelect(q string) bool {
	q = strings.TrimSpace(q)
	return len(q) > 6 && strings.EqualFold(q[:6], "SELECT") && !strings.Contains(q, "FOR UPDATE") && !strings.Contains(q, "FOR NO KEY UPDATE") && !strings.Contains(q, "FOR SHARE")
}

// Q runs queries outside a transaction.
//
// On SQLite its SELECTs run on a pool of read-only connections (readConns),
// beside the one connection that writes, so that reads do not wait in line
// behind writes and each other; its other statements run on the writer. In WAL
// mode a read sees every write committed before it starts, so a caller that
// writes and then reads, each on Q, reads what it wrote. The rule: what must be
// read in the same state as a write (read, decide, write; or a write and a read
// that must not see a later write between them) runs in one Tx, which is on the
// writer, reads and all. A read on Q while the same goroutine holds a Tx open
// sees the database without that transaction's writes (on PostgreSQL as
// well); a Tx is used through its own Q only.
func (s *Store) Q() Q {
	if s.rdb != nil {
		return bound{s: s, r: s.db, reads: s.rdb}
	}
	return bound{s: s, r: s.db}
}

// Stats reports the statistics of the pool of connections that writes (on
// PostgreSQL, the only one).
func (s *Store) Stats() sql.DBStats { return s.db.Stats() }

// Dialect reports which database this is.
func (s *Store) Dialect() Dialect { return s.dialect }

// Close closes the database.
func (s *Store) Close() error {
	if s.rdb != nil {
		s.rdb.Close()
	}
	return s.db.Close()
}

// Tx runs fn in a transaction: committed when it returns nil, rolled back
// otherwise. Inside fn use only the Q it is given. On SQLite the store has one
// connection that writes, so a write on s.Q() inside fn would wait for the
// transaction forever (and a read on s.Q() would not see fn's writes).
func (s *Store) Tx(ctx context.Context, fn func(Q) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	facts := &txFacts{}
	if err := fn(bound{s: s, r: tx, tx: facts}); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(facts.touched) > 0 && s.settled != nil {
		s.settled(context.WithoutCancel(ctx), facts.touched)
	}
	return nil
}

// atomically runs fn in one transaction: a new one when q is the database
// itself, or q when it already is a transaction.
func atomically(ctx context.Context, q Q, fn func(Q) error) error {
	if b, ok := q.(bound); ok {
		if _, isDB := b.r.(*sql.DB); isDB {
			return b.s.Tx(ctx, fn)
		}
	}
	return fn(q)
}

// guarded is atomically for a function whose failure the caller may survive:
// when q already is the caller's transaction, fn runs under a savepoint that
// is rolled back when fn fails. A failed statement (a unique violation) aborts
// a PostgreSQL transaction, so without it the caller could not go on with its
// transaction; and on both databases fn's earlier writes go with it.
func guarded(ctx context.Context, q Q, fn func(Q) error) error {
	if b, ok := q.(bound); ok {
		if _, isDB := b.r.(*sql.DB); isDB {
			return b.s.Tx(ctx, fn)
		}
	}
	if _, err := q.Exec(ctx, `SAVEPOINT guarded`); err != nil {
		return err
	}
	if err := fn(q); err != nil {
		if _, rerr := q.Exec(ctx, `ROLLBACK TO SAVEPOINT guarded`); rerr != nil {
			return errors.Join(err, rerr)
		}
		if _, rerr := q.Exec(ctx, `RELEASE SAVEPOINT guarded`); rerr != nil {
			return errors.Join(err, rerr)
		}
		return err
	}
	_, err := q.Exec(ctx, `RELEASE SAVEPOINT guarded`)
	return err
}

// isPostgres reports whether q runs on PostgreSQL.
func isPostgres(q Q) bool {
	b, ok := q.(bound)
	return ok && b.s.dialect == Postgres
}

// rebind rewrites ? placeholders to $1, $2... for PostgreSQL.
func (s *Store) rebind(q string) string {
	if s.dialect != Postgres {
		return q
	}
	if v, ok := s.rebinds.Load(q); ok {
		return v.(string)
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
		} else {
			b.WriteByte(q[i])
		}
	}
	s.rebinds.Store(q, b.String())
	return b.String()
}

// Open opens the state database at target, and makes its schema when it is empty.
// target is a postgres:// or postgresql:// URL, or the path of a SQLite file
// (created if missing). A database of an earlier version is refused with ErrOlder:
// a server that still runs on it must not have it changed under it, so only a start
// of the server upgrades one (Schema.Open). The error never contains the password
// of a URL.
func Open(ctx context.Context, target string) (*Store, error) {
	return ThisSchema().Open(ctx, target, nil)
}

// Open is the package's Open for a build with this schema. With up, which is for the
// start of a server, a database of an earlier version is upgraded first.
func (c *Schema) Open(ctx context.Context, target string, up *UpgradeOptions) (*Store, error) {
	s, err := c.connect(target)
	if err != nil {
		return nil, redact(err, target)
	}
	for _, step := range []func() error{
		func() error { return s.prepareSchema(ctx, up) },
		func() error { return s.loadTenantState(ctx) },
		func() error { return s.loadCustomRoles(ctx) },
		func() error { return s.loadHold(ctx) },
	} {
		if err := step(); err != nil {
			s.Close()
			return nil, redact(err, target)
		}
	}
	return s, nil
}

// connect connects to the database at target and looks at nothing in it.
func (c *Schema) connect(target string) (s *Store, err error) {
	if isPostgresURL(target) {
		s, err = openPostgres(target)
	} else {
		s, err = openSQLite(target)
	}
	if err == nil {
		s.schema = c
	}
	return s, err
}

func isPostgresURL(target string) bool {
	return strings.HasPrefix(target, "postgres://") || strings.HasPrefix(target, "postgresql://")
}

func openSQLite(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("no database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// A file: URI keeps characters such as ? and # in the path from being
	// read as options. One connection writes: SQLite has one writer anyway,
	// and this way a write never fails with SQLITE_BUSY inside the process.
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	// FULL: a draft answered with 200 must survive a power cut, as a file
	// written by 1.1 did. (The index is a cache and keeps NORMAL.)
	q.Add("_pragma", "synchronous(FULL)")
	// On Apple systems a plain fsync leaves the data in the disk's own cache; elsewhere these two change nothing.
	q.Add("_pragma", "fullfsync(1)")
	q.Add("_pragma", "checkpoint_fullfsync(1)")
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "foreign_keys(1)")
	// With a pool of readers the log may never find a moment with no reader
	// in it, so it is not restarted and only grows. Past this size it is cut
	// back to it whenever it does restart.
	q.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", walSizeLimit))
	q.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	// The read pool: the same file, read only. It is opened after the writer
	// has made the file and switched it to WAL.
	r := url.Values{}
	r.Add("_pragma", "busy_timeout(10000)")
	r.Add("_pragma", "foreign_keys(1)")
	r.Add("_pragma", "query_only(1)")
	ru := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: r.Encode()}
	rdb, err := sql.Open("sqlite", ru.String())
	if err != nil {
		db.Close()
		return nil, err
	}
	rdb.SetMaxOpenConns(readConns)
	rdb.SetMaxIdleConns(readConns)
	return &Store{db: db, rdb: rdb, dialect: SQLite, file: abs}, nil
}

// readConns is the size of SQLite's read pool.
const readConns = 4

// walSizeLimit is the size the write-ahead log is cut back to when it restarts.
const walSizeLimit = 64 << 20

// Checkpoint moves what the write-ahead log holds into the database file, as
// far as the readers allow (PASSIVE: it never waits for a reader or blocks a
// writer), so that the log can restart. SQLite checkpoints by itself after
// 1000 pages, but only as far as the oldest reader; this is the periodic one
// that catches up. It does nothing on PostgreSQL.
func (s *Store) Checkpoint(ctx context.Context) error {
	if s.dialect != SQLite {
		return nil
	}
	var busy, logFrames, done int
	return s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &logFrames, &done)
}

func openPostgres(dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	// As many idle as open: Go keeps 2 by default, so a burst of requests
	// closed the connections it had just opened and the next burst opened them
	// again (a TCP and TLS handshake and a backend start each).
	db.SetMaxIdleConns(20)
	db.SetConnMaxLifetime(30 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, dialect: Postgres}
	locale, err := databaseLocale(ctx, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	s.localeWarning = localeProblem(locale)
	return s, nil
}

// LocaleWarning says what is wrong with the locale of a PostgreSQL database, or
// is "" when nothing is (and always on SQLite). Every text column of the schema
// is COLLATE "C", so what the store sorts and compares does not depend on it;
// but a database whose default collation is not bytewise sorts any other text
// (an expression, a literal) differently from SQLite, and lower() and upper()
// follow its LC_CTYPE. The server logs this at start; README.md says how
// to make the database.
func (s *Store) LocaleWarning() string { return s.localeWarning }

// databaseLocale reads the locale columns of the current database from
// pg_database: datcollate, datctype and, where the server has them,
// datlocprovider (15) and datlocale (17).
func databaseLocale(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT * FROM pg_database WHERE datname = current_database()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if !rows.Next() {
		return out, rows.Err()
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	for i, c := range cols {
		switch c {
		case "datcollate", "datctype", "datlocprovider", "datlocale":
			if vals[i] != nil {
				out[c] = fmt.Sprint(vals[i])
			}
		}
	}
	return out, rows.Err()
}

// localeProblem is the warning for a database's locale columns, "" when it
// sorts text bytewise: the builtin provider (any of its locales sorts by code
// point, which is byte order in UTF-8), or libc with C, POSIX or C.UTF-8.
func localeProblem(l map[string]string) string {
	bytewise := func(v string) bool {
		return v == "C" || v == "POSIX" || strings.HasPrefix(v, "C.")
	}
	switch l["datlocprovider"] {
	case "b":
		return ""
	case "i":
		return "the database uses an ICU locale (" + l["datlocale"] + "); PetalBook's text columns sort bytewise (COLLATE \"C\") anyway, " +
			"but make the database with LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' (see README.md, PostgreSQL) so that nothing else depends on the locale"
	}
	if bytewise(l["datcollate"]) && bytewise(l["datctype"]) {
		return ""
	}
	return "the database's locale is LC_COLLATE " + l["datcollate"] + ", LC_CTYPE " + l["datctype"] + "; PetalBook's text columns sort bytewise (COLLATE \"C\") anyway, " +
		"but make the database with LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' (see README.md, PostgreSQL) so that nothing else depends on the locale"
}

// redact removes the target, and the password inside it, from an error text.
func redact(err error, target string) error {
	msg := err.Error()
	if target != "" {
		msg = strings.ReplaceAll(msg, target, "<database>")
	}
	if u, perr := url.Parse(target); perr == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			msg = strings.ReplaceAll(msg, pw, "xxxxx")
		}
	}
	return &redacted{"database: " + msg, err}
}

// redacted says msg. The error it was made of can be asked for (errors.Is) and not
// be had, as its text may hold the password.
type redacted struct {
	msg string
	err error
}

func (e *redacted) Error() string        { return e.msg }
func (e *redacted) Is(target error) bool { return errors.Is(e.err, target) }

// UniqueOn reports whether err is a unique-constraint violation, and which
// columns or constraint it names (for example "users.username" on SQLite,
// "users_username_key" on PostgreSQL), in lower case.
func UniqueOn(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return strings.ToLower(pe.ConstraintName), pe.Code == "23505"
	}
	var se *sqlite.Error
	if errors.As(err, &se) || strings.Contains(err.Error(), "UNIQUE constraint failed") {
		msg := err.Error()
		if i := strings.Index(msg, "UNIQUE constraint failed:"); i >= 0 {
			on := msg[i+len("UNIQUE constraint failed:"):]
			if j := strings.Index(on, " ("); j >= 0 { // the driver's "(2067)" code
				on = on[:j]
			}
			return strings.ToLower(strings.TrimSpace(on)), true
		}
	}
	return "", false
}

// IsUnique reports a unique-constraint violation of any kind.
func IsUnique(err error) bool { _, ok := UniqueOn(err); return ok }

func ms(t time.Time) int64     { return t.UnixMilli() }
func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }
func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
