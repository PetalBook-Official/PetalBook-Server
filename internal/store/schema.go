package store

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/store/upgrade"
)

// schema.sql is the schema of a new database. Every version of it that a release
// has carries a number, and a database records which it is of: the last row of
// schema_baseline has the number (id) and the hash of the schema's statements. A
// database of an earlier release is brought to this one by the steps of
// internal/store/upgrade (upgrade.go); one of a development build in between, whose
// hash no version has, is refused, and so is a newer one.
//
// Until the first release there is one version, First, and schema.sql is edited in
// place: a database made from any other is refused.

//go:embed schema.sql
var schemaSQL string

// The refusals of a database that is not of this build's schema.
var (
	// ErrOtherBaseline: a development build made it, whose schema no release has.
	ErrOtherBaseline = errors.New("this database was made by an earlier development build of PetalBook (another schema baseline); recreate it: delete the SQLite file, or drop and create the PostgreSQL database")
	// ErrNewer: a later version made it, or upgraded it.
	ErrNewer = errors.New("the database is of a newer version of PetalBook than this one, which cannot use it; nothing in it was changed. Start the newer version again, or go back to a copy or a backup from before the upgrade")
	// ErrOlder: this build upgrades it, but only when the server starts.
	ErrOlder = errors.New("the database is of an earlier version of PetalBook; start the server once with this version, which upgrades it, or use the version the server ran so far")
	// ErrTooOld: the steps from its version on are not in this build any more.
	ErrTooOld = errors.New("the database is of a version of PetalBook that this one no longer upgrades; upgrade to an earlier version in between first (the release notes say which)")
)

// statement is one statement of the schema, and the database it is for ("" for
// both).
type statement struct {
	sql     string
	dialect Dialect
}

// dialectMark is the comment line that makes the next statement run on one
// database only: "-- dialect: postgres" or "-- dialect: sqlite".
const dialectMark = "-- dialect:"

// splitStatements cuts a schema at semicolons, dropping comment lines. A
// dialect mark applies to the statement that starts after it.
func splitStatements(text string) ([]statement, error) {
	var out []statement
	var cur []string
	var mark Dialect
	flush := func() {
		if s := strings.TrimSpace(strings.Join(cur, "\n")); s != "" {
			out = append(out, statement{sql: s, dialect: mark})
			mark = ""
		}
		cur = nil
	}
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, dialectMark) {
			d := Dialect(strings.TrimSpace(strings.TrimPrefix(t, dialectMark)))
			if d != SQLite && d != Postgres {
				return nil, fmt.Errorf("unknown dialect %q", d)
			}
			if strings.TrimSpace(strings.Join(cur, "\n")) != "" {
				return nil, fmt.Errorf("a dialect mark inside a statement: %q", t)
			}
			mark = d
			continue
		}
		if strings.HasPrefix(t, "--") {
			continue
		}
		for {
			before, after, found := strings.Cut(l, ";")
			cur = append(cur, before)
			if !found {
				break
			}
			flush()
			l = after
		}
	}
	flush()
	return out, nil
}

// forDialect is a statement as the database d runs it: PostgreSQL runs the file
// as written; SQLite compares text bytewise with its built-in BINARY collation,
// which is what COLLATE "C" means on PostgreSQL.
func (st statement) forDialect(d Dialect) (string, bool) {
	if st.dialect != "" && st.dialect != d {
		return "", false
	}
	if d == SQLite {
		return strings.ReplaceAll(st.sql, `COLLATE "C"`, `COLLATE BINARY`), true
	}
	return st.sql, true
}

// sqlFor is the statement's text on d, whatever database it was marked for.
func (st statement) sqlFor(d Dialect) string {
	st.dialect = ""
	text, _ := st.forDialect(d)
	return text
}

// hashOf is the hash of a schema: that of the statements as written (comments and
// blank lines do not count), so a change of a comment is none of the schema.
func hashOf(stmts []statement) string {
	h := sha256.New()
	for _, st := range stmts {
		fmt.Fprintf(h, "%s\x00%s\x00", st.dialect, st.sql)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// BaselineHash is the hash of the schema this build makes and opens.
func BaselineHash() string { return ThisSchema().Hash() }

// Schema is what a build knows of the versions of the database: the schema it makes,
// the first version it upgrades from and the steps in between.
type Schema struct {
	text        string // of the current version, as schema.sql has it
	stmts       []statement
	first       int
	firstText   string
	firstStmts  []statement
	steps       []upgrade.Step
	stepStmts   [][]statement
	hashes      []string // of the versions from first on
	tablesCache sync.Map // version -> map[string][]string (Tables)
}

// ThisSchema is the schema of this build.
var ThisSchema = sync.OnceValue(func() *Schema {
	firstText := upgrade.FirstSchema
	if len(upgrade.Steps) == 0 {
		firstText = schemaSQL // the first version is the one that is edited
	}
	c, err := newSchema(schemaSQL, upgrade.First, firstText, upgrade.Steps)
	if err != nil {
		panic(err)
	}
	return c
})

func newSchema(text string, first int, firstText string, steps []upgrade.Step) (*Schema, error) {
	c := &Schema{text: text, first: first, firstText: firstText, steps: steps}
	var err error
	if c.stmts, err = splitStatements(text); err != nil {
		return nil, fmt.Errorf("schema.sql: %w", err)
	}
	if c.firstStmts, err = splitStatements(firstText); err != nil {
		return nil, fmt.Errorf("the first schema: %w", err)
	}
	c.hashes = append(c.hashes, hashOf(c.firstStmts))
	for _, st := range steps {
		stmts, err := splitStatements(st.SQL)
		if err != nil {
			return nil, fmt.Errorf("the step %q: %w", st.Name, err)
		}
		c.stepStmts = append(c.stepStmts, stmts)
		c.hashes = append(c.hashes, st.Schema)
	}
	// What the last step says is checked by a test; a new database is made from
	// schema.sql, and an upgraded one has to be the same.
	c.hashes[len(steps)] = hashOf(c.stmts)
	return c, nil
}

// With is the schema of a later build: these steps after those of c, and what
// schema.sql has become with them. It is for tests.
func (c *Schema) With(text string, steps ...upgrade.Step) (*Schema, error) {
	return newSchema(text, c.first, c.firstText, append(slices.Clone(c.steps), steps...))
}

// Text is schema.sql.
func (c *Schema) Text() string { return c.text }

// Version is the number of the schema this build makes and opens.
func (c *Schema) Version() int { return c.first + len(c.steps) }

// Hash is its hash.
func (c *Schema) Hash() string { return c.HashOf(c.Version()) }

// HashOf is the hash of a version, from the first on.
func (c *Schema) HashOf(v int) string { return c.hashes[v-c.first] }

// Check says whether this build can open a database of a version, or restore a backup
// of one: nil when it is the current one, ErrOlder when the steps lead from it to the
// current one, and otherwise why not.
func (c *Schema) Check(version int, hash string) error {
	var err error
	switch {
	case version > c.Version():
		err = ErrNewer
	case version < c.first:
		err = ErrTooOld
	case hash != c.HashOf(version):
		err = ErrOtherBaseline
	case version < c.Version():
		err = ErrOlder
	default:
		return nil
	}
	if err == ErrOtherBaseline {
		return err
	}
	return fmt.Errorf("%w (it has schema %d, this version %d)", err, version, c.Version())
}

// errNoSchema: the database is empty.
var errNoSchema = errors.New("the database has no tables")

// readVersion reads of which version the database is; errNoSchema for an empty one.
func (s *Store) readVersion(ctx context.Context, q Q) (version int, hash string, err error) {
	tables, err := s.tableNames(ctx, q)
	if err != nil {
		return 0, "", err
	}
	if len(tables) == 0 {
		return 0, "", errNoSchema
	}
	if !tables["schema_baseline"] {
		return 0, "", ErrOtherBaseline
	}
	if err := q.QueryRow(ctx, lastBaseline).Scan(&version, &hash); err != nil {
		return 0, "", fmt.Errorf("reading the schema baseline: %w", err)
	}
	return version, hash, nil
}

// lastBaseline reads the version of a database: each upgrade adds a row.
const lastBaseline = `SELECT id, hash FROM schema_baseline ORDER BY id DESC LIMIT 1`

// checkVersion is Check of the database.
func (s *Store) checkVersion(ctx context.Context, q Q) (version int, err error) {
	version, hash, err := s.readVersion(ctx, q)
	if err != nil {
		return 0, err
	}
	return version, s.schema.Check(version, hash)
}

// prepareSchema makes the schema in an empty database, or checks that a database that
// has one is of this version. With up it upgrades one of an earlier version. On
// PostgreSQL two servers starting together take turns.
func (s *Store) prepareSchema(ctx context.Context, up *UpgradeOptions) error {
	// Read first, outside a transaction: this neither waits for a server that upgrades
	// the database now nor gets in its way.
	_, err := s.checkVersion(ctx, s.Q())
	if errors.Is(err, errNoSchema) {
		err = s.Tx(ctx, func(q Q) error {
			if err := s.lockSchema(ctx, q, nil); err != nil {
				return err
			}
			if _, err := s.checkVersion(ctx, q); !errors.Is(err, errNoSchema) {
				return err // another process has made it meanwhile
			}
			return s.makeSchema(ctx, q)
		})
	}
	if errors.Is(err, ErrOlder) && up != nil {
		return s.upgrade(ctx, *up)
	}
	return err
}

// tableNames lists the tables of the database (on PostgreSQL, of the schema in
// use).
func (s *Store) tableNames(ctx context.Context, q Q) (map[string]bool, error) {
	stmt := `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`
	if s.dialect == Postgres {
		stmt = `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`
	}
	rows, err := q.Query(ctx, stmt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// run runs those of the statements that are for this database.
func (s *Store) run(ctx context.Context, q Q, stmts []statement) error {
	for _, st := range stmts {
		text, ok := st.forDialect(s.dialect)
		if !ok {
			continue
		}
		if _, err := q.Exec(ctx, text); err != nil {
			return fmt.Errorf("%w in %.80q", err, text)
		}
	}
	return nil
}

// noteVersion records that the database is of a version now.
func (s *Store) noteVersion(ctx context.Context, q Q, version int) error {
	_, err := q.Exec(ctx, `INSERT INTO schema_baseline(id, hash, made) VALUES (?, ?, ?)`, version, s.schema.HashOf(version), ms(time.Now()))
	return err
}

const makeBaseline = `CREATE TABLE schema_baseline (id BIGINT PRIMARY KEY, hash TEXT COLLATE "C" NOT NULL, made BIGINT NOT NULL)`

// makeSchema runs schema.sql in an empty database, makes the rows every
// database starts with (the default tenant, with the time it was made, and its
// usage row) and records the version.
func (s *Store) makeSchema(ctx context.Context, q Q) error {
	if err := s.run(ctx, q, s.schema.stmts); err != nil {
		return fmt.Errorf("schema.sql: %w", err)
	}
	now := ms(time.Now())
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenants(id, slug, name, name_key, disabled, created, updated, origin) VALUES (?, ?, 'Default', ?, 0, ?, ?, 'default')`,
			[]any{DefaultTenantID, DefaultTenantSlug, FoldName("Default"), now, now}},
		{`INSERT INTO usage(kind, id, tenant_id) VALUES ('tenant', ?, ?)`, []any{DefaultTenantID, DefaultTenantID}},
		{statement{sql: makeBaseline}.sqlFor(s.dialect), nil},
	} {
		if _, err := q.Exec(ctx, st.sql, st.args...); err != nil {
			return err
		}
	}
	return s.noteVersion(ctx, q, s.schema.Version())
}
