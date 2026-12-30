package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// dumped is a whole dump held in memory.
type dumped struct {
	baseline string
	tables   []store.LoadTable
	data     map[string][]byte
}

func (d *dumped) open(table string) (io.ReadCloser, error) {
	b, ok := d.data[table]
	if !ok {
		return nil, fmt.Errorf("no stream for %s", table)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func dumpAll(t *testing.T, target string) *dumped {
	t.Helper()
	snap, err := store.OpenSnapshot(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	names, err := store.DumpTables()
	if err != nil {
		t.Fatal(err)
	}
	d := &dumped{baseline: snap.Baseline(), data: map[string][]byte{}}
	for _, n := range names {
		var b bytes.Buffer
		td, err := snap.DumpTable(context.Background(), n, &b)
		if err != nil {
			t.Fatalf("dump %s: %v", n, err)
		}
		d.tables = append(d.tables, store.LoadTable{Name: n, Columns: td.Columns, Rows: td.Rows})
		d.data[n] = b.Bytes()
	}
	return d
}

// loadInto restores a dump into an empty target of any dialect and closes the store.
func loadInto(t *testing.T, d *dumped, target string) error {
	t.Helper()
	st, err := store.OpenForRestore(context.Background(), target)
	if err != nil {
		return err
	}
	defer st.Close()
	return st.Load(context.Background(), d.baseline, d.tables, d.open, time.Now(), time.Now())
}

// tableRows is every row of a table as text, sorted: rows compare as a set.
func tableRows(t *testing.T, st *store.Store, table string) []string {
	t.Helper()
	query := `SELECT * FROM ` + table
	if table == "site_records" {
		query += ` WHERE key <> 'restore_hold'` // a load writes it (hold.go)
	}
	rows, err := st.Q().Query(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		for _, v := range vals {
			switch x := v.(type) {
			case nil:
				sb.WriteString("NULL|")
			case []byte:
				fmt.Fprintf(&sb, "t%q|", string(x))
			default:
				fmt.Fprintf(&sb, "%T:%v|", x, x)
			}
		}
		out = append(out, sb.String())
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func sameDatabases(t *testing.T, a, b *store.Store) {
	t.Helper()
	names, _ := store.DumpTables()
	for _, n := range names {
		ra, rb := tableRows(t, a, n), tableRows(t, b, n)
		if strings.Join(ra, "\n") != strings.Join(rb, "\n") {
			t.Errorf("table %s differs:\n%v\n%v", n, ra, rb)
		}
	}
}

// seedDump puts rows of the awkward kinds into a database: NULLs, the extremes
// of int64, empty text, multi-byte text, and (when raw) text that is not UTF-8.
func seedDump(t *testing.T, st *store.Store, raw bool) {
	t.Helper()
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := st.Q().Exec(context.Background(), q, a...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO spaces(id, name, created, size_bytes, icon, attachments) VALUES (?, ?, ?, ?, ?, 'git')`, "S1", "one", math.MaxInt64, nil, "")
	exec(`INSERT INTO spaces(id, name, created, size_bytes, icon_small, attachments) VALUES (?, ?, ?, ?, ?, 'git')`, "S2", "二 ✓ two", math.MinInt64, math.MaxInt64, "e:🌸")
	exec(`INSERT INTO remote_hosts(host, checked) VALUES (?, ?)`, "", 0)
	exec(`INSERT INTO remote_hosts(host, checked) VALUES (?, ?)`, "line\nbreak\ttab", -1)
	if raw {
		exec(`INSERT INTO remote_hosts(host, checked) VALUES (?, ?)`, "bad\xff\xfeutf8", 7)
	}
	exec(`INSERT INTO site_records(key, value, updated) VALUES (?, ?, ?)`, "k", strings.Repeat("x", 100000), 1)
}

func TestDumpLoadRoundTrip(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			srcTarget := storetest.Target(t, backend, true)
			src, err := store.Open(ctx, srcTarget)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			seedDump(t, src, backend == "sqlite")
			d := dumpAll(t, srcTarget)

			dstTarget := storetest.Target(t, backend, false)
			if err := loadInto(t, d, dstTarget); err != nil {
				t.Fatal(err)
			}
			dst, err := store.Open(ctx, dstTarget)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			sameDatabases(t, src, dst)
			// The dump has rows, so the comparison above was not of two empty sets.
			if got := tableRows(t, dst, "remote_hosts"); len(got) < 2 {
				t.Errorf("remote_hosts: %v", got)
			}
		})
	}
}

func TestDumpLoadAcrossDialects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, pair := range [][2]string{{"sqlite", "postgres"}, {"postgres", "sqlite"}} {
		from, to := pair[0], pair[1]
		t.Run(from+" to "+to, func(t *testing.T) {
			t.Parallel()
			if !hasBackend("postgres") {
				t.Skip("PostgreSQL is not set up")
			}
			srcTarget := storetest.Target(t, from, true)
			src, err := store.Open(ctx, srcTarget)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			seedDump(t, src, false)
			d := dumpAll(t, srcTarget)
			dstTarget := storetest.Target(t, to, false)
			if err := loadInto(t, d, dstTarget); err != nil {
				t.Fatal(err)
			}
			dst, err := store.Open(ctx, dstTarget)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			sameDatabases(t, src, dst)
		})
	}
}

func hasBackend(name string) bool {
	for _, b := range storetest.Backends() {
		if b == name {
			return true
		}
	}
	return false
}

// A dump taken while another goroutine writes pairs of rows (one transaction
// each, two tables) never holds half a pair.
func TestDumpSnapshotUnderWrites(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			target := storetest.Target(t, backend, true)
			st, err := store.Open(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					name := fmt.Sprintf("p%06d", i)
					err := st.Tx(ctx, func(q store.Q) error {
						if _, err := q.Exec(ctx, `INSERT INTO remote_hosts(host, checked) VALUES (?, 1)`, name); err != nil {
							return err
						}
						_, err := q.Exec(ctx, `INSERT INTO site_records(key, value, updated) VALUES (?, '', 1)`, name)
						return err
					})
					if err != nil {
						t.Error(err)
						return
					}
				}
			}()
			// Let some pairs in first, then dump a few times while it writes.
			time.Sleep(50 * time.Millisecond)
			for round := 0; round < 5; round++ {
				d := dumpAll(t, target)
				a := countRows(t, d, "remote_hosts")
				b := countRows(t, d, "site_records")
				if a != b {
					t.Errorf("round %d: %d usernames but %d records: half a pair", round, a, b)
				}
			}
			close(stop)
			wg.Wait()
		})
	}
}

func countRows(t *testing.T, d *dumped, table string) int64 {
	t.Helper()
	for _, lt := range d.tables {
		if lt.Name == table {
			return lt.Rows
		}
	}
	t.Fatalf("no table %s", table)
	return 0
}

func TestDumpRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			target := storetest.Target(t, backend, true)
			d := dumpAll(t, target)

			// Another baseline.
			dst := storetest.Target(t, backend, false)
			st, err := store.OpenForRestore(ctx, dst)
			if err != nil {
				t.Fatal(err)
			}
			err = st.Load(ctx, "0123456789abcdef", d.tables, d.open, time.Now(), time.Now())
			if !errors.Is(err, store.ErrOtherBaseline) {
				t.Errorf("Load with another baseline: %v", err)
			}
			st.Close()

			// A target that has a schema is refused, and so is one that has a file.
			if _, err := store.OpenForRestore(ctx, target); !errors.Is(err, store.ErrTargetNotEmpty) {
				t.Errorf("OpenForRestore on a made database: %v", err)
			}
			if err := store.CheckEmptyTarget(ctx, dst); !errors.Is(err, store.ErrTargetNotEmpty) && backend == "sqlite" {
				t.Errorf("CheckEmptyTarget on a restored SQLite file: %v", err)
			}

			// A snapshot never makes a database.
			if backend == "sqlite" {
				missing := target + ".none"
				if _, err := store.OpenSnapshot(ctx, missing); err == nil {
					t.Error("OpenSnapshot made or opened a missing file")
				}
			}

			// A table missing from the dump, and a count that is wrong.
			dst2 := storetest.Target(t, backend, false)
			st2, err := store.OpenForRestore(ctx, dst2)
			if err != nil {
				t.Fatal(err)
			}
			defer st2.Close()
			if err := st2.Load(ctx, d.baseline, d.tables[1:], d.open, time.Now(), time.Now()); err == nil {
				t.Error("Load accepted a dump with a table missing")
			}
			bad := append([]store.LoadTable(nil), d.tables...)
			bad[0].Rows++
			if err := st2.Load(ctx, d.baseline, bad, d.open, time.Now(), time.Now()); err == nil {
				t.Error("Load accepted a wrong row count")
			}
		})
	}
}

func TestRowCodec(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	w := store.NewRowWriter(&b)
	rows := [][]any{
		{nil, int64(0), ""},
		{int64(math.MaxInt64), int64(math.MinInt64), "a\x00b\xff"},
		{[]byte("bytes"), 5, "é"},
	}
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	r := store.NewRowReader(bytes.NewReader(b.Bytes()), 3)
	want := [][]any{
		{nil, int64(0), ""},
		{int64(math.MaxInt64), int64(math.MinInt64), "a\x00b\xff"},
		{"bytes", int64(5), "é"},
	}
	for i, wr := range want {
		got, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(got...) != fmt.Sprint(wr...) {
			t.Errorf("row %d: %v, want %v", i, got, wr)
		}
	}
	if _, err := r.Next(); err != io.EOF {
		t.Errorf("after the last row: %v", err)
	}
	// Cut anywhere inside: never a clean end.
	for n := 1; n < b.Len(); n++ {
		r := store.NewRowReader(bytes.NewReader(b.Bytes()[:n]), 3)
		var err error
		for err == nil {
			_, err = r.Next()
		}
		if err == io.EOF && !cleanBoundary(b.Bytes(), n, 3) {
			t.Fatalf("a dump cut at %d of %d reads as complete", n, b.Len())
		}
	}
}

// cleanBoundary reports whether a cut at n is between two rows.
func cleanBoundary(all []byte, n, cols int) bool {
	r := store.NewRowReader(bytes.NewReader(all), cols)
	total := 0
	for {
		before := total
		if _, err := r.Next(); err != nil {
			return false
		}
		total = rowLen(all, before, cols)
		if total == n {
			return true
		}
		if total > n {
			return false
		}
	}
}

// rowLen is where the row that starts at off ends.
func rowLen(all []byte, off, cols int) int {
	i := off
	for c := 0; c < cols; c++ {
		tag := all[i]
		i++
		switch tag {
		case 1:
			for all[i]&0x80 != 0 {
				i++
			}
			i++
		case 2:
			n, shift := 0, 0
			for all[i]&0x80 != 0 {
				n |= int(all[i]&0x7f) << shift
				shift += 7
				i++
			}
			n |= int(all[i]) << shift
			i++
			i += n
		}
	}
	return i
}

// sortedRows are the rows of a table of a dump as text, sorted: rows compare as a set.
func sortedRows(t *testing.T, d *dumped, table string) string {
	t.Helper()
	for _, lt := range d.tables {
		if lt.Name != table {
			continue
		}
		rr := store.NewRowReader(bytes.NewReader(d.data[table]), len(lt.Columns))
		var out []string
		for {
			row, err := rr.Next()
			if err == io.EOF {
				sort.Strings(out)
				return strings.Join(append(out, lt.Columns...), "\n")
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%#v", row))
		}
	}
	t.Fatalf("no table %s", table)
	return ""
}
