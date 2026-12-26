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
func DumpTables() ([]string, error) {
	stmts, _, err := baseline()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, st := range stmts {
		if m := createTable.FindStringSubmatch(st.sql); m != nil {
			out = append(out, m[1])
		}
	}
	return out, nil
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
	hash    string
}

// TableDump is what a dump of one table found.
type TableDump struct {
	Columns []string
	Rows    int64
}

// OpenSnapshot opens the database at target (as Open takes it) for reading
// only, and begins the snapshot. It never creates a file or a schema, and
// refuses a database made from another baseline.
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
	if strings.HasPrefix(target, "postgres://") || strings.HasPrefix(target, "postgresql://") {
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
	// The first read pins the snapshot (SQLite) and checks the baseline.
	var have string
	if err := tx.QueryRowContext(ctx, `SELECT hash FROM schema_baseline WHERE id = 1`).Scan(&have); err != nil {
		snap.Close()
		return nil, fmt.Errorf("this is not a PetalBook state database, or it was made by an earlier build: %w", err)
	}
	if want := BaselineHash(); have != want {
		snap.Close()
		return nil, ErrOtherBaseline
	}
	snap.hash = have
	return snap, nil
}

// Dialect says which database the snapshot is of.
func (s *Snapshot) Dialect() Dialect { return s.dialect }

// Baseline is the hash of the schema the database was made from.
func (s *Snapshot) Baseline() string { return s.hash }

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
	if strings.HasPrefix(target, "postgres://") || strings.HasPrefix(target, "postgresql://") {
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
	if err := CheckEmptyTarget(ctx, target); err != nil {
		return nil, err
	}
	var s *Store
	var err error
	if strings.HasPrefix(target, "postgres://") || strings.HasPrefix(target, "postgresql://") {
		s, err = openPostgres(target)
	} else {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		s, err = openSQLite(target)
	}
	if err != nil {
		return nil, redact(err, target)
	}
	if err := s.prepareSchema(ctx); err != nil {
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
// dump, in one transaction: the rows the schema starts with are deleted (in
// reverse table order), then every table is inserted in schema order, and each
// table's count is checked against the one the dump recorded. baseline is the
// hash the dump was made from. open returns the stream of one table. Exports
// that were finished are marked to expire: their files are not in the dump. The
// site is held in the same transaction (hold.go): made is when the backup was
// begun, and what is older than now, or than the backup by a clock that ran ahead
// of this one, came with it.
func (s *Store) Load(ctx context.Context, baseline string, tables []LoadTable, open func(table string) (io.ReadCloser, error), made, now time.Time) error {
	if want := BaselineHash(); baseline != want {
		return fmt.Errorf("the backup was made from schema baseline %s, this build has %s: %w", baseline, want, ErrOtherBaseline)
	}
	order, err := DumpTables()
	if err != nil {
		return err
	}
	byName := map[string]LoadTable{}
	for _, t := range tables {
		byName[t.Name] = t
	}
	for _, name := range order {
		if _, ok := byName[name]; !ok {
			return fmt.Errorf("the backup has no table %s", name)
		}
	}
	if len(byName) != len(order) {
		return fmt.Errorf("the backup has %d tables, this build has %d", len(byName), len(order))
	}
	return s.Tx(ctx, func(q Q) error {
		for i := len(order) - 1; i >= 0; i-- {
			if _, err := q.Exec(ctx, `DELETE FROM `+order[i]); err != nil {
				return err
			}
		}
		for _, name := range order {
			if err := loadTable(ctx, q, byName[name], open); err != nil {
				return fmt.Errorf("table %s: %w", name, err)
			}
		}
		if _, err := q.Exec(ctx, `UPDATE jobs SET expires = ? WHERE kind = 'export' AND state = 'done'`, ms(now)); err != nil {
			return err
		}
		since := now
		if made.After(since) {
			since = made.Add(time.Second)
		}
		return putHold(ctx, q, Hold{Since: since, Backup: made}, now)
	})
}

func loadTable(ctx context.Context, q Q, t LoadTable, open func(string) (io.ReadCloser, error)) error {
	if len(t.Columns) == 0 {
		return errors.New("no columns recorded")
	}
	// Only columns the table has: the names go into the statement.
	probe, err := q.Query(ctx, `SELECT * FROM `+t.Name+` LIMIT 0`)
	if err != nil {
		return err
	}
	tableCols, err := probe.Columns()
	probe.Close()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, c := range tableCols {
		known[c] = true
	}
	for _, c := range t.Columns {
		if !known[c] {
			return fmt.Errorf("the backup has a column %q that the table does not", c)
		}
	}
	rc, err := open(t.Name)
	if err != nil {
		return err
	}
	defer rc.Close()
	rr := NewRowReader(rc, len(t.Columns))
	batch := min(loadBatch, loadParams/len(t.Columns))
	if batch < 1 {
		batch = 1
	}
	head := `INSERT INTO ` + t.Name + `(` + strings.Join(t.Columns, ", ") + `) VALUES `
	one := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(t.Columns)), ", ") + ")"
	var total int64
	for {
		args, n, err := readBatch(rr, batch, loadBytes)
		if err != nil && err != io.EOF {
			return err
		}
		if n > 0 {
			text := head + strings.TrimSuffix(strings.Repeat(one+", ", n), ", ")
			if _, err := q.Exec(ctx, text, args...); err != nil {
				return err
			}
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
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
