// Package storetest opens state databases for tests. A test that touches the
// database runs once on SQLite and, when PETALBOOK_TEST_POSTGRES holds a
// postgres:// URL, once more on PostgreSQL in a database of its own that is
// dropped afterwards, so the suite can be repeated and run in parallel.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"petalbook.app/server/internal/store"
)

// EnvPostgres names the variable that switches the PostgreSQL runs on.
const EnvPostgres = "PETALBOOK_TEST_POSTGRES"

// EnvPostgresOnly, set to 1 together with EnvPostgres, leaves out the SQLite
// half of Each. scripts/test-postgres.sh sets it: the ordinary test run has
// done the SQLite half already, under the race detector.
const EnvPostgresOnly = "PETALBOOK_TEST_POSTGRES_ONLY"

// Backends names the databases a test runs on: "sqlite", unless only
// PostgreSQL is asked for, and "postgres" when a URL is given.
func Backends() []string {
	var out []string
	if postgresDSN() == "" || os.Getenv(EnvPostgresOnly) != "1" {
		out = append(out, "sqlite")
	}
	if postgresDSN() != "" {
		out = append(out, "postgres")
	}
	return out
}

// Each runs fn as a subtest per available database.
func Each(t *testing.T, fn func(t *testing.T, st *store.Store)) {
	t.Helper()
	for _, backend := range Backends() {
		t.Run(backend, func(t *testing.T) { fn(t, Open(t, backend)) })
	}
}

func postgresDSN() string {
	return os.Getenv(EnvPostgres)
}

// Open returns a fresh store with the schema made on the named backend; it is closed, and
// for PostgreSQL its database dropped, when the test ends.
func Open(t testing.TB, backend string) *store.Store {
	t.Helper()
	ctx := context.Background()
	if backend == "postgres" {
		return openPostgres(ctx, t)
	}
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, sqliteTemplate(t), 0o600); err != nil {
		t.Fatal(err)
	}
	// The copy has the schema made already, so Open only checks its baseline
	// and loads the tenant state, as a start of the server on an existing
	// database does.
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// Making the schema of a fresh SQLite database takes longer than a test that
// uses it, most of all under the race detector, so it is done once per test
// binary: every test gets a copy of that file. (store.Open on an empty path
// still makes it; PostgreSQL has a template of its own, below.)
var template struct {
	once sync.Once
	data []byte
	err  error
}

func sqliteTemplate(t testing.TB) []byte {
	t.Helper()
	template.once.Do(func() { template.data, template.err = buildTemplate() })
	if template.err != nil {
		t.Fatal(template.err)
	}
	return template.data
}

func buildTemplate() ([]byte, error) {
	dir, err := os.MkdirTemp("", "petalbook-state-template-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "state.db")
	ctx := context.Background()
	st, err := store.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	// Everything in the main file, so that it is the whole database.
	if _, err := st.Q().Exec(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		st.Close()
		return nil, err
	}
	if err := st.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func openPostgres(ctx context.Context, t testing.TB) *store.Store {
	// The copy has the schema made already, so Open only checks its baseline
	// and loads the tenant state, as on SQLite.
	target := PostgresDSN(t, true)
	st, err := store.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// PostgresDSN makes a database of its own on the PostgreSQL server of
// PETALBOOK_TEST_POSTGRES and returns its URL; the test is skipped when that is
// not set. With schema it is a copy of the template with the schema made;
// without, it is empty. It is dropped when the test ends.
func PostgresDSN(t testing.TB, withSchema bool) string {
	t.Helper()
	ctx := context.Background()
	dsn := postgresDSN()
	if dsn == "" {
		t.Skip(EnvPostgres + " is not set")
	}
	var b [6]byte
	rand.Read(b[:])
	name := "pbtest_" + hex.EncodeToString(b[:])
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin.SetMaxOpenConns(1)
	create := `CREATE DATABASE ` + name
	if withSchema {
		tmpl, err := postgresTemplate(ctx, dsn)
		if err != nil {
			admin.Close()
			t.Fatal(err)
		}
		create += ` TEMPLATE ` + tmpl
	}
	if _, err := admin.ExecContext(ctx, create); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	drop := func() {
		admin.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
		admin.Close()
	}
	target, err := inDatabase(dsn, name)
	if err != nil {
		drop()
		t.Fatal(err)
	}
	t.Cleanup(drop)
	return target
}

// Target is the place of a fresh state database on the named backend: a path
// for SQLite, a URL for PostgreSQL. With schema it is made and closed; without,
// nothing is there yet (SQLite: no file; PostgreSQL: no tables).
func Target(t testing.TB, backend string, withSchema bool) string {
	t.Helper()
	if backend == "postgres" {
		return PostgresDSN(t, withSchema)
	}
	path := filepath.Join(t.TempDir(), "state.db")
	if withSchema {
		if err := os.WriteFile(path, sqliteTemplate(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// inDatabase is dsn with its database replaced by name.
func inDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	return u.String(), nil
}

// Making the schema on PostgreSQL takes a quarter of a second of the server's
// time, and dropping it a tenth: more than most tests that use it, and the
// server does little else while a few thousand tests each do both. So the
// schema is made once per baseline, in a database of its own that every test
// copies (CREATE DATABASE ... TEMPLATE). The template is named after the
// baseline's hash and is left in the cluster: the next test binary, and the
// next run against the same cluster, find it there. Test binaries that start
// together take turns making it. It takes no connections, since a session in
// it would refuse every copy.
//
// The hash covers schema.sql, not the rows makeSchema adds. A cluster made for
// the run (scripts/test-postgres.sh, CI) never has an old template; on a server
// that is kept, drop the pbtmpl_ databases after changing those rows (they are
// marked as templates: ALTER DATABASE ... IS_TEMPLATE false first). The user
// needs CREATEDB.
var pgTemplate struct {
	once sync.Once
	name string
	err  error
}

func postgresTemplate(ctx context.Context, dsn string) (string, error) {
	pgTemplate.once.Do(func() { pgTemplate.name, pgTemplate.err = buildPostgresTemplate(ctx, dsn) })
	return pgTemplate.name, pgTemplate.err
}

func buildPostgresTemplate(ctx context.Context, dsn string) (string, error) {
	name := "pbtmpl_" + store.BaselineHash()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		return "", err
	}
	defer admin.Close()
	// One session: the advisory lock belongs to it.
	conn, err := admin.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(727274002)`); err != nil {
		return "", err
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(727274002)`)
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM pg_database WHERE datname = $1`, name).Scan(&n); err != nil {
		return "", err
	}
	if n == 1 {
		return name, nil
	}
	// Made under another name and renamed when whole, so a run that was killed
	// half way leaves nothing that passes for the template.
	building := name + "_new"
	// (A run killed between the two statements below leaves it marked.)
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM pg_database WHERE datname = $1`, building).Scan(&n); err != nil {
		return "", err
	}
	if n == 1 {
		if _, err := conn.ExecContext(ctx, `ALTER DATABASE `+building+` WITH IS_TEMPLATE false`); err != nil {
			return "", err
		}
	}
	if _, err := conn.ExecContext(ctx, `DROP DATABASE IF EXISTS `+building+` WITH (FORCE)`); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, `CREATE DATABASE `+building); err != nil {
		return "", err
	}
	target, err := inDatabase(dsn, building)
	if err != nil {
		return "", err
	}
	st, err := store.Open(ctx, target)
	if err != nil {
		return "", err
	}
	if err := st.Close(); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, `ALTER DATABASE `+building+` WITH ALLOW_CONNECTIONS false IS_TEMPLATE true`); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, `ALTER DATABASE `+building+` RENAME TO `+name); err != nil {
		return "", err
	}
	return name, nil
}
