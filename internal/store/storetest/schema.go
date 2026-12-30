package storetest

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/upgrade"
)

// Later is the schema of a later build, for the tests of upgrades: this one's, and
// three steps after it that change tables in the ways that real ones will.
//
//   - a column in a table that is there (remote_hosts.note);
//   - a table (host_notes), filled from another one, in Go;
//   - a rule for a table whose rows other tables name (groups), which on SQLite means
//     to make the table again;
//
// and any that are given.
func Later(t testing.TB, more ...upgrade.Step) *store.Schema {
	t.Helper()
	c := store.ThisSchema()
	text := c.Text()
	change := func(old, new string) {
		t.Helper()
		if strings.Count(text, old) != 1 {
			t.Fatalf("schema.sql has %q %d times: the steps for tests (storetest.Later) need another place", old, strings.Count(text, old))
		}
		text = strings.Replace(text, old, new, 1)
	}
	_, block, ok := strings.Cut(text, "\nCREATE TABLE remote_hosts (")
	if block, _, _ = strings.Cut(block, "\n);"); !ok {
		t.Fatal("schema.sql has no remote_hosts")
	}
	change(block+"\n);", block+",\n  note TEXT COLLATE \"C\" NOT NULL DEFAULT 'none'\n);")

	const notes = `
CREATE TABLE host_notes (
  host TEXT COLLATE "C" PRIMARY KEY,
  note TEXT COLLATE "C" NOT NULL
);
CREATE INDEX host_notes_note ON host_notes(note) WHERE note <> '';
`
	text += notes

	_, groups, ok := strings.Cut(text, "\nCREATE TABLE groups (")
	if groups, _, _ = strings.Cut(groups, "\n);"); !ok {
		t.Fatal("schema.sql has no groups")
	}
	const rule = "CHECK (source <> 'nowhere')"
	change(groups+"\n);", groups+",\n  "+rule+"\n);")

	steps := append([]upgrade.Step{{
		Name: "a note for each host",
		SQL:  `ALTER TABLE remote_hosts ADD COLUMN note TEXT COLLATE "C" NOT NULL DEFAULT 'none';`,
	}, {
		Name: "the notes of the hosts",
		SQL:  notes,
		Go: func(ctx context.Context, q upgrade.Q, _ bool) error {
			rows, err := q.Query(ctx, `SELECT host FROM remote_hosts`)
			if err != nil {
				return err
			}
			var hosts []string
			for rows.Next() {
				var h string
				if err := rows.Scan(&h); err != nil {
					return err
				}
				hosts = append(hosts, h)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			for _, h := range hosts {
				if _, err := q.Exec(ctx, `INSERT INTO host_notes(host, note) VALUES (?, ?)`, h, strings.ToUpper(h)); err != nil {
					return err
				}
			}
			return rows.Err()
		},
	}, {
		Name: "a rule for groups",
		SQL: "-- dialect: sqlite\nCREATE TABLE groups_new (" + groups + ",\n  " + rule + "\n);\n" +
			"-- dialect: sqlite\nINSERT INTO groups_new SELECT * FROM groups;\n" +
			"-- dialect: sqlite\nDROP TABLE groups;\n" +
			"-- dialect: sqlite\nALTER TABLE groups_new RENAME TO groups;\n" +
			"-- dialect: postgres\nALTER TABLE groups ADD " + rule + ";\n",
	}}, more...)
	for i := range steps {
		if steps[i].Schema == "" {
			steps[i].Schema = fmt.Sprintf("test%012d", i)
		}
	}
	later, err := c.With(text, steps...)
	if err != nil {
		t.Fatal(err)
	}
	return later
}

// Structure is what the tables of a database are, as text: their columns in order, the
// constraints, the indexes, and whatever else has a name. Two databases with the same
// structure take and refuse the same rows and have the same indexes, however they were
// made.
func Structure(t testing.TB, st *store.Store) string {
	t.Helper()
	if st.Dialect() == store.Postgres {
		return strings.Join([]string{
			lines(t, st, `SELECT c.relname, row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum), a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, a.attidentity, a.attgenerated,
				coalesce(co.collname, ''), coalesce(pg_get_expr(d.adbin, d.adrelid), '')
				FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid LEFT JOIN pg_collation co ON co.oid = a.attcollation
				LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
				WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped`),
			// (Not the NOT NULLs, which are above: PostgreSQL 18 gives them names.)
			lines(t, st, `SELECT conrelid::regclass, conname, convalidated, pg_get_constraintdef(oid) FROM pg_constraint
				WHERE connamespace = current_schema()::regnamespace AND contype <> 'n'`),
			lines(t, st, `SELECT tablename, indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema()`),
			lines(t, st, `SELECT relname, relkind, relpersistence, coalesce(reloptions::text, '') FROM pg_class WHERE relnamespace = current_schema()::regnamespace`),
			lines(t, st, `SELECT tgrelid::regclass, pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal`),
			lines(t, st, `SELECT proname, prosrc FROM pg_proc WHERE pronamespace = current_schema()::regnamespace`),
		}, "\n")
	}
	var out []string
	rows, err := st.Q().Query(context.Background(), `SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_master`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, name, table, text string
		if err := rows.Scan(&kind, &name, &table, &text); err != nil {
			t.Fatal(err)
		}
		text = blanks.ReplaceAllString(sqlComment.ReplaceAllString(text, " "), " ")
		if kind != "table" {
			// The table's name has quotes after a rename.
			out = append(out, strings.Join([]string{kind, name, table, strings.ReplaceAll(text, `"`, "")}, "|"))
			continue
		}
		// SQLite keeps the words a table was made with, and puts a column that is added
		// after the rules of the table: so they are compared as a set, and the order of
		// the columns by itself.
		open, end := strings.Index(text, "("), strings.LastIndex(text, ")")
		if open < 0 || end < open {
			t.Fatalf("the table %s: %s", name, text)
		}
		for _, part := range parts(text[open+1 : end]) {
			out = append(out, "table|"+name+"|"+part)
		}
		out = append(out, "table|"+name+"|options|"+strings.TrimSpace(text[end+1:]))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return strings.Join(out, "\n") + "\n" +
		lines(t, st, `SELECT m.name, x.cid, x.name FROM sqlite_master m, pragma_table_xinfo(m.name) x WHERE m.type = 'table'`)
}

var (
	sqlComment = regexp.MustCompile(`--[^\n]*`)
	blanks     = regexp.MustCompile(`\s+`)
)

// parts cuts what is between the parentheses of a CREATE TABLE at its commas.
func parts(text string) (out []string) {
	depth, from, quoted := 0, 0, false
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			out = append(out, strings.TrimSpace(text[from:i]))
			from = i + 1
		}
	}
	return append(out, strings.TrimSpace(text[from:]))
}

// lines are the rows of a query as text, sorted.
func lines(t testing.TB, st *store.Store, query string) string {
	t.Helper()
	rows, err := st.Q().Query(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimSuffix(fmt.Sprintln(vals...), "\n"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return strings.Join(out, "\n") + "\n"
}
