package store

// A logical dump of the state database, for the site backup (internal/backup):
// one stream of rows per table, read in one read-only transaction, and the
// matching load into an empty database of either dialect. The dump never opens
// the database through Open: that would make a schema in a wrong target.

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ErrTargetNotEmpty is the refusal of restoring into a database that has tables
// (or, for SQLite, a file).
var ErrTargetNotEmpty = errors.New("the database is not empty: restore into a new SQLite file or an empty PostgreSQL database")

var createTable = regexp.MustCompile(`(?i)^CREATE TABLE ([a-z_][a-z0-9_]*)`)
var tableName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// DumpTables are the tables a dump holds, in the order of schema.sql, which is
// an order that foreign keys allow rows to be loaded in. schema_baseline is not
// one: a database makes its own.
func DumpTables() ([]string, error) { return ThisSchema().DumpTables(), nil }

// DumpTables is the package's DumpTables for a build with this schema.
func (c *Schema) DumpTables() []string {
	var out []string
	for _, st := range c.stmts {
		if m := createTable.FindStringSubmatch(st.sql); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

// Tables are the tables of a version and their columns: what a dump of it has.
func (c *Schema) Tables(ctx context.Context, version int) (map[string][]string, error) {
	if v, ok := c.tablesCache.Load(version); ok {
		return v.(map[string][]string), nil
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dialect: SQLite, schema: c}
	out := map[string][]string{}
	err = s.changeSchema(ctx, func(q Q) error {
		var err error
		if version == c.Version() {
			err = s.run(ctx, q, c.stmts)
		} else {
			err = s.makeVersion(ctx, q, version)
		}
		if err != nil {
			return err
		}
		tables, err := s.tableNames(ctx, q)
		delete(tables, "schema_baseline")
		for name := range tables {
			if out[name], err = columnsOf(ctx, q, name); err != nil {
				return err
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	c.tablesCache.Store(version, out)
	return out, nil
}

func columnsOf(ctx context.Context, q Q, table string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT * FROM `+table+` LIMIT 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rows.Columns()
}

// --- the row codec ---------------------------------------------------------------------

// Each value is a tag byte: 0 NULL, 1 an integer (zig-zag varint), 2 text (uvarint
// length, then the bytes). Not JSON: SQLite text may hold bytes that are not UTF-8.
const (
	tagNull = 0
	tagInt  = 1
	tagText = 2
)

// maxValue is the longest text a row may hold when read back (a damaged length must
// not ask for the memory of the machine).
const maxValue = 1 << 30

// RowWriter writes rows in the dump's codec.
type RowWriter struct {
	w   *bufio.Writer
	buf [binary.MaxVarintLen64]byte
}

// NewRowWriter returns a writer of rows to w. Flush it when done.
func NewRowWriter(w io.Writer) *RowWriter { return &RowWriter{w: bufio.NewWriterSize(w, 64<<10)} }

// Write writes one row: values are nil, int64 (or int), string or []byte (text).
func (rw *RowWriter) Write(vals []any) error {
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			rw.w.WriteByte(tagNull)
		case int64:
			rw.putInt(x)
		case int:
			rw.putInt(int64(x))
		case string:
			rw.putText(len(x))
			rw.w.WriteString(x)
		case []byte:
			rw.putText(len(x))
			rw.w.Write(x)
		default:
			return fmt.Errorf("a value of type %T cannot be dumped", v)
		}
	}
	return nil
}

func (rw *RowWriter) putInt(x int64) {
	rw.w.WriteByte(tagInt)
	n := binary.PutVarint(rw.buf[:], x)
	rw.w.Write(rw.buf[:n])
}

func (rw *RowWriter) putText(n int) {
	rw.w.WriteByte(tagText)
	k := binary.PutUvarint(rw.buf[:], uint64(n))
	rw.w.Write(rw.buf[:k])
}

// Flush writes what is buffered and reports the first error of any write.
func (rw *RowWriter) Flush() error { return rw.w.Flush() }

// RowReader reads rows the RowWriter wrote.
type RowReader struct {
	r     *bufio.Reader
	ncols int
}

// NewRowReader returns a reader of rows of ncols values from r.
func NewRowReader(r io.Reader, ncols int) *RowReader {
	return &RowReader{r: bufio.NewReaderSize(r, 64<<10), ncols: ncols}
}

// Next returns the next row, or io.EOF after the last. A stream that ends inside
// a row is io.ErrUnexpectedEOF. Text comes back as string.
func (rr *RowReader) Next() ([]any, error) {
	row := make([]any, rr.ncols)
	for i := range row {
		tag, err := rr.r.ReadByte()
		if err != nil {
			if err == io.EOF && i > 0 {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		switch tag {
		case tagNull:
		case tagInt:
			v, err := binary.ReadVarint(rr.r)
			if err != nil {
				return nil, eofInside(err)
			}
			row[i] = v
		case tagText:
			n, err := binary.ReadUvarint(rr.r)
			if err != nil {
				return nil, eofInside(err)
			}
			if n > maxValue {
				return nil, fmt.Errorf("a value of %d bytes: the dump is damaged", n)
			}
			b := make([]byte, n)
			if _, err := io.ReadFull(rr.r, b); err != nil {
				return nil, eofInside(err)
			}
			row[i] = string(b)
		default:
			return nil, fmt.Errorf("unknown value tag %d: the dump is damaged", tag)
		}
	}
	return row, nil
}

func eofInside(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// --- the snapshot ----------------------------------------------------------------------

// Snapshot is a read-only view of a state database at one moment: one
// transaction (SQLite: one WAL snapshot; PostgreSQL: REPEATABLE READ, READ ONLY,
// as pg_dump takes it). Close it as soon as the dump is written, so that the
// WAL is not pinned and the PostgreSQL horizon is not held back.
type Snapshot struct {
	db      *sql.DB
	tx      *sql.Tx
	dialect Dialect
	version int
	hash    string
}

// TableDump is what a dump of one table found.
type TableDump struct {
	Columns []string
	Rows    int64
}

// OpenSnapshot opens the database at target (as Open takes it) for reading
// only, and begins the snapshot. It never creates a file or a schema, and
// refuses a database of another version.
func OpenSnapshot(ctx context.Context, target string) (*Snapshot, error) {
	s, err := openSnapshot(ctx, target)
	if err != nil {
		return nil, redact(err, target)
	}
	return s, nil
}

func openSnapshot(ctx context.Context, target string) (*Snapshot, error) {
	var db *sql.DB
	var opts *sql.TxOptions
	var dialect Dialect
	var err error
	if isPostgresURL(target) {
		dialect = Postgres
		db, err = sql.Open("pgx", target)
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	} else {
		dialect = SQLite
		if target == "" {
			return nil, errors.New("no database path")
		}
		abs, aerr := filepath.Abs(target)
		if aerr != nil {
			return nil, aerr
		}
		if _, serr := os.Stat(abs); serr != nil {
			return nil, serr
		}
		q := url.Values{}
		q.Set("mode", "ro")
		q.Add("_pragma", "busy_timeout(10000)")
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}
		db, err = sql.Open("sqlite", u.String())
	}
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, err
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		db.Close()
		return nil, err
	}
	snap := &Snapshot{db: db, tx: tx, dialect: dialect}
	// The first read pins the snapshot (SQLite) and checks the version.
	if err := tx.QueryRowContext(ctx, lastBaseline).Scan(&snap.version, &snap.hash); err != nil {
		snap.Close()
		return nil, fmt.Errorf("this is not a PetalBook state database, or it was made by an earlier build: %w", err)
	}
	if err := ThisSchema().Check(snap.version, snap.hash); err != nil {
		snap.Close()
		return nil, err
	}
	return snap, nil
}

// Dialect says which database the snapshot is of.
func (s *Snapshot) Dialect() Dialect { return s.dialect }

// Baseline is the hash of the schema the database was made from.
func (s *Snapshot) Baseline() string { return s.hash }

// Version is the number of that schema.
func (s *Snapshot) Version() int { return s.version }

// Rows runs a read in the snapshot (no placeholders: write the values in).
func (s *Snapshot) Rows(ctx context.Context, query string) (*sql.Rows, error) {
	return s.tx.QueryContext(ctx, query)
}

// DumpTable writes every row of a table to w in the codec and says what it wrote.
func (s *Snapshot) DumpTable(ctx context.Context, table string, w io.Writer) (TableDump, error) {
	if !tableName.MatchString(table) {
		return TableDump{}, fmt.Errorf("bad table name %q", table)
	}
	rows, err := s.tx.QueryContext(ctx, `SELECT * FROM `+table)
	if err != nil {
		return TableDump{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return TableDump{}, err
	}
	rw := NewRowWriter(w)
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	d := TableDump{Columns: cols}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return d, err
		}
		if err := rw.Write(vals); err != nil {
			return d, fmt.Errorf("%s: %w", table, err)
		}
		d.Rows++
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	return d, rw.Flush()
}

// DumpNoRows is DumpTable for a table whose rows are left out: its columns, and no row.
func (s *Snapshot) DumpNoRows(ctx context.Context, table string) (TableDump, error) {
	if !tableName.MatchString(table) {
		return TableDump{}, fmt.Errorf("bad table name %q", table)
	}
	rows, err := s.tx.QueryContext(ctx, `SELECT * FROM `+table+` WHERE 1 = 0`)
	if err != nil {
		return TableDump{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	return TableDump{Columns: cols}, err
}

// Close ends the snapshot and closes the database.
func (s *Snapshot) Close() error {
	s.tx.Rollback()
	return s.db.Close()
}

// --- the load --------------------------------------------------------------------------

// CheckEmptyTarget refuses a database that is not empty: a SQLite path where
// something exists, a PostgreSQL database that has tables.
func CheckEmptyTarget(ctx context.Context, target string) error {
	if isPostgresURL(target) {
		s, err := openPostgres(target)
		if err != nil {
			return redact(err, target)
		}
		defer s.Close()
		tables, err := s.tableNames(ctx, s.Q())
		if err != nil {
			return redact(err, target)
		}
		if len(tables) > 0 {
			return ErrTargetNotEmpty
		}
		return nil
	}
	if target == "" {
		return errors.New("no database path")
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Lstat(target + suffix); err == nil {
			return fmt.Errorf("%s exists: %w", target+suffix, ErrTargetNotEmpty)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// OpenForRestore makes the schema in an empty database at target and opens it
// for Load. It refuses a database that has anything in it.
func OpenForRestore(ctx context.Context, target string) (*Store, error) {
	c := ThisSchema()
	return c.OpenForRestore(ctx, target, c.Version())
}

// OpenForRestore is the package's OpenForRestore for a dump of a version: the schema is
// made as that version has it.
func (c *Schema) OpenForRestore(ctx context.Context, target string, version int) (*Store, error) {
	if err := CheckEmptyTarget(ctx, target); err != nil {
		return nil, err
	}
	if !isPostgresURL(target) {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
	}
	s, err := c.connect(target)
	if err != nil {
		return nil, redact(err, target)
	}
	if version == c.Version() {
		err = s.prepareSchema(ctx, nil)
	} else {
		err = s.changeSchema(ctx, func(q Q) error {
			if err := s.lockSchema(ctx, q, nil); err != nil {
				return err
			}
			if _, _, err := s.readVersion(ctx, q); !errors.Is(err, errNoSchema) {
				return errors.Join(ErrTargetNotEmpty, err)
			}
			return s.makeVersion(ctx, q, version)
		})
	}
	if err != nil {
		s.Close()
		return nil, redact(err, target)
	}
	return s, nil
}

// LoadTable describes the rows of one table a Load reads.
type LoadTable struct {
	Name    string
	Columns []string
	Rows    int64
}

// loadBatch is how many rows one INSERT carries at most, and loadParams the most
// parameters of one (both databases take far more). loadBytes bounds the texts of
// one: a batch ends with the row that reaches it, so large drafts are not held in
// memory together, and PostgreSQL never gets a message near its limit of 1 GB.
const (
	loadBatch  = 500
	loadParams = 30000
	loadBytes  = 4 << 20
)

// Load replaces the rows of a database made by OpenForRestore with the rows of a
// dump, in one transaction: the rows the schema starts with are deleted, then every
// table is inserted, in the order of tables, which is that of the schema the dump was
// made from (DumpTables) and one the foreign keys allow, and each table's count is
// checked against the one the dump recorded. Then the steps bring a dump of an earlier
// version to this one, in the same transaction. baseline is the hash the dump was made
// from. open returns the stream of one table. Exports
// that were finished are marked to expire: their files are not in the dump. The
// site is held in the same transaction (hold.go): made is when the backup was
// begun, and what is older than now, or than the backup by a clock that ran ahead
// of this one, came with it.
func (s *Store) Load(ctx context.Context, baseline string, tables []LoadTable, open func(table string) (io.ReadCloser, error), made, now time.Time) error {
	version, have, err := s.readVersion(ctx, s.Q())
	if err != nil {
		return err
	}
	if baseline != have {
		return fmt.Errorf("the backup was made from schema baseline %s, this database has %s: %w", baseline, have, ErrOtherBaseline)
	}
	load := func(q Q) error {
		if err := s.replaceRows(ctx, q, tables, open); err != nil {
			return err
		}
		// From here on the tables are those of this version, which the statements are about.
		if err := s.runSteps(ctx, q, version, s.schema.Version(), nil); err != nil {
			return fmt.Errorf("upgrading the restored database: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE jobs SET expires = ? WHERE kind = 'export' AND state = 'done'`, ms(now)); err != nil {
			return err
		}
		since := now
		if made.After(since) {
			since = made.Add(time.Second)
		}
		return putHold(ctx, q, Hold{Since: since, Backup: made}, now)
	}
	if version == s.schema.Version() {
		return s.Tx(ctx, load)
	}
	return s.changeSchema(ctx, load)
}

// replaceRows deletes what is in the tables of the database and loads those of a dump,
// which have to be the same.
func (s *Store) replaceRows(ctx context.Context, q Q, tables []LoadTable, open func(table string) (io.ReadCloser, error)) error {
	names, err := s.tableNames(ctx, q)
	if err != nil {
		return err
	}
	delete(names, "schema_baseline")
	want := len(names)
	for _, t := range tables {
		if !names[t.Name] {
			return fmt.Errorf("the backup has a table %q that its schema does not, or has it twice", t.Name)
		}
		delete(names, t.Name)
	}
	for name := range names {
		return fmt.Errorf("the backup has no table %s (it has %d of %d)", name, len(tables), want)
	}
	for i := len(tables) - 1; i >= 0; i-- {
		if _, err := q.Exec(ctx, `DELETE FROM `+tables[i].Name); err != nil {
			return err
		}
	}
	for _, t := range tables {
		if err := loadTable(ctx, q, t, open); err != nil {
			return fmt.Errorf("table %s: %w", t.Name, err)
		}
	}
	return nil
}

func loadTable(ctx context.Context, q Q, t LoadTable, open func(string) (io.ReadCloser, error)) error {
	rc, err := open(t.Name)
	if err != nil {
		return err
	}
	defer rc.Close()
	total, err := loadRows(ctx, q, t.Name, t.Columns, rc)
	if err != nil {
		return err
	}
	if total != t.Rows {
		return fmt.Errorf("%d rows read, %d recorded", total, t.Rows)
	}
	var have int64
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM `+t.Name).Scan(&have); err != nil {
		return err
	}
	if have != t.Rows {
		return fmt.Errorf("%d rows loaded, %d recorded", have, t.Rows)
	}
	return nil
}

// loadRows inserts the rows of a stream into a table and says how many they were.
func loadRows(ctx context.Context, q Q, table string, columns []string, r io.Reader) (total int64, err error) {
	if len(columns) == 0 {
		return 0, errors.New("no columns recorded")
	}
	// Only columns the table has: the names go into the statement.
	known, err := columnsOf(ctx, q, table)
	if err != nil {
		return 0, err
	}
	for _, c := range columns {
		if !slices.Contains(known, c) {
			return 0, fmt.Errorf("the backup has a column %q that the table does not", c)
		}
	}
	rr := NewRowReader(r, len(columns))
	batch := max(1, min(loadBatch, loadParams/len(columns)))
	head := `INSERT INTO ` + table + `(` + strings.Join(columns, ", ") + `) VALUES `
	one := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ") + ")"
	for {
		args, n, err := readBatch(rr, batch, loadBytes)
		if err != nil && err != io.EOF {
			return total, err
		}
		if n > 0 {
			text := head + strings.TrimSuffix(strings.Repeat(one+", ", n), ", ")
			if _, err := q.Exec(ctx, text, args...); err != nil {
				return total, err
			}
			total += int64(n)
		}
		if err == io.EOF {
			return total, nil
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}

// readBatch reads rows until there are maxRows of them or their texts reach maxBytes.
// It returns their values one after the other and how many rows they are; io.EOF comes
// with the last ones.
func readBatch(rr *RowReader, maxRows, maxBytes int) (args []any, n int, err error) {
	for size := 0; n < maxRows && size < maxBytes; n++ {
		row, err := rr.Next()
		if err != nil {
			return args, n, err
		}
		for _, v := range row {
			if s, ok := v.(string); ok {
				size += len(s)
			}
		}
		args = append(args, row...)
	}
	return args, n, nil
}
