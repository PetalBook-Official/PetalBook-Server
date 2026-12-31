package store_test

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/store/upgrade"
)

// The rules of internal/store/upgrade/upgrade.go, each with what to do about it.
func TestTheSchemaHasItsNumber(t *testing.T) {
	t.Parallel()
	c := store.ThisSchema()
	first, err := c.With(upgrade.FirstSchema) // for its hash
	if err != nil {
		t.Fatal(err)
	}
	if len(upgrade.Released) == 0 {
		if len(upgrade.Steps) != 0 {
			t.Error("there is a step before the first release: edit schema.sql, and run make schema-sample")
		} else if first.Hash() != c.Hash() {
			t.Error("schema.sql has changed: run make schema-sample, and commit what it writes")
		}
	} else {
		if first.Hash() != upgrade.Released[0] {
			t.Error("samples/first.sql has changed after the release: put it back")
		}
		if len(upgrade.Steps) == 0 && c.Hash() != upgrade.Released[0] {
			t.Error("schema.sql has changed after a release: it needs a step in internal/store/upgrade")
		}
	}
	if n := len(upgrade.Steps); n > 0 && upgrade.Steps[n-1].Schema != c.Hash() {
		t.Errorf("schema.sql has the hash %s and the last step says %s: a change that no release has yet belongs to the last step, which then says %[1]s; any other needs a step of its own", c.Hash(), upgrade.Steps[n-1].Schema)
	}
	seen := map[string]bool{}
	for v := upgrade.First; v <= c.Version(); v++ {
		if h := c.HashOf(v); !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(h) || seen[h] {
			t.Errorf("schema %d has the hash %q", v, h)
		} else {
			seen[h] = true
		}
	}
	for i, h := range upgrade.Released {
		if v := upgrade.First + i; v > c.Version() || c.HashOf(v) != h {
			t.Errorf("schema %d is not the one that was released (%s): what a release has is never changed, add a step", v, h)
		}
	}
	if tag := os.Getenv("PETALBOOK_RELEASE"); regexp.MustCompile(`^v[1-9]`).MatchString(tag) && len(upgrade.Released) != len(upgrade.Steps)+1 {
		t.Errorf("%s has a schema that upgrade.Released does not: add %q as its last line, or no later version can upgrade the databases of this one", tag, c.Hash())
	}
}

// open opens a database for the start of a server of a build.
func openUp(c *store.Schema, target, copies string) (*store.Store, error) {
	return c.Open(ctx, target, &store.UpgradeOptions{CopyDir: copies})
}

// copyOfThis is the name of the copy of a database of this build.
var copyOfThis = fmt.Sprintf("schema-%d.db.gz", store.ThisSchema().Version())

// unpacked is what gunzip makes of a copy.
func unpacked(t *testing.T, copy string) string {
	t.Helper()
	f, err := os.Open(copy)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := f.Stat(); err != nil || fi.Size() > int64(len(raw))/2 {
		t.Errorf("the copy has %d bytes, unpacked %d (%v)", fi.Size(), len(raw), err)
	}
	p := filepath.Join(t.TempDir(), "petalbook.db")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustOpen(t *testing.T, c *store.Schema, target, copies string) *store.Store {
	t.Helper()
	st, err := openUp(c, target, copies)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func each(t *testing.T, fn func(t *testing.T, backend string)) {
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			fn(t, backend)
		})
	}
}

// madeUpgraded makes a database of the first version and has the steps of c run on it.
func madeUpgraded(t *testing.T, c *store.Schema, backend string) *store.Store {
	t.Helper()
	target := storetest.Target(t, backend, false)
	st, err := c.OpenForRestore(ctx, target, upgrade.First)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	return mustOpen(t, c, target, "")
}

// sameStructure checks that a database has the tables of a new one of c.
func sameStructure(t *testing.T, st *store.Store, c *store.Schema) {
	t.Helper()
	x, y := storetest.Structure(t, st), structureOf(t, c, st.Dialect())
	if x == y {
		return
	}
	in := func(text string) map[string]bool {
		m := map[string]bool{}
		for _, l := range strings.Split(text, "\n") {
			m[l] = true
		}
		return m
	}
	for l := range in(x) {
		if !in(y)[l] {
			t.Errorf("only it has       %s", l)
		}
	}
	for l := range in(y) {
		if !in(x)[l] {
			t.Errorf("only a new one has %s", l)
		}
	}
}

// The first schema and all steps make what schema.sql makes. (A column that is added
// comes last in its table, so it is last in schema.sql too.)
func TestTheStepsMakeTheSchema(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]*store.Schema{"this build": store.ThisSchema(), "a later one": storetest.Later(t)} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, backend string) {
				sameStructure(t, madeUpgraded(t, c, backend), c)
			})
		})
	}
}

// structures are those of new databases, by build and kind of database: they are always
// the same, and making one takes a while.
var structures sync.Map

func structureOf(t *testing.T, c *store.Schema, d store.Dialect) string {
	t.Helper()
	key := string(d) + c.Hash()
	if text, ok := structures.Load(key); ok {
		return text.(string)
	}
	text := storetest.Structure(t, mustOpen(t, c, storetest.Target(t, string(d), d == store.SQLite), ""))
	structures.Store(key, text)
	return text
}

// The comparison sees what a step forgot.
func TestStructureSeesWhatAStepForgot(t *testing.T) {
	t.Parallel()
	const whole = `CREATE TABLE extra_of (id BIGINT PRIMARY KEY);
CREATE TABLE extra (a TEXT COLLATE "C" NOT NULL DEFAULT 'x' CHECK (a <> ''), b BIGINT REFERENCES extra_of(id) ON DELETE CASCADE);
CREATE INDEX extra_b ON extra(b) WHERE b > 1`
	each(t, func(t *testing.T, backend string) {
		st := mustOpen(t, store.ThisSchema(), storetest.Target(t, backend, false), "")
		made := func(text string) string {
			t.Helper()
			for _, q := range append(strings.Split(text, ";"), "") {
				if backend == "sqlite" {
					q = strings.ReplaceAll(q, `COLLATE "C"`, "COLLATE BINARY")
				}
				if q == "" {
					break
				}
				if _, err := st.Q().Exec(ctx, q); err != nil {
					t.Fatal(q, err)
				}
			}
			out := storetest.Structure(t, st)
			for _, q := range []string{`DROP TABLE extra`, `DROP TABLE extra_of`} {
				if _, err := st.Q().Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			return out
		}
		want := made(whole)
		if made(whole) != want {
			t.Error("the same tables compare as different")
		}
		for name, change := range map[string][2]string{
			"an index":      {";\nCREATE INDEX extra_b ON extra(b) WHERE b > 1", ""},
			"its condition": {" WHERE b > 1", ""},
			"a default":     {" DEFAULT 'x'", ""},
			"a check":       {" CHECK (a <> '')", ""},
			"a cascade":     {" ON DELETE CASCADE", ""},
			"a NOT NULL":    {" NOT NULL", ""},
			"the collation": {` COLLATE "C"`, ""},
			"the order": {`a TEXT COLLATE "C" NOT NULL DEFAULT 'x' CHECK (a <> ''), b BIGINT REFERENCES extra_of(id) ON DELETE CASCADE`,
				`b BIGINT REFERENCES extra_of(id) ON DELETE CASCADE, a TEXT COLLATE "C" NOT NULL DEFAULT 'x' CHECK (a <> '')`},
		} {
			text := strings.Replace(whole, change[0], change[1], 1)
			if text == whole || made(text) == want {
				t.Errorf("%s is not seen", name)
			}
		}
	})
}

// older is a database of this build, which is an earlier one to storetest.Later, with
// rows of its own; all is what is in it.
func older(t *testing.T, backend string) (target string, all *dumped) {
	t.Helper()
	target = storetest.Target(t, backend, true)
	st, err := store.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedDump(t, st, backend == "sqlite")
	mkUser(t, st, "U1", "ada", "admin")
	for _, q := range []string{
		`INSERT INTO groups(id, name, name_key, source, created, updated) VALUES ('G1', 'Readers', 'readers', 'local', 1, 1)`,
		`INSERT INTO group_members(group_id, user_id, created) VALUES ('G1', 'U1', 1)`,
		`INSERT INTO space_groups(space_id, group_id, role, created) VALUES ('S1', 'G1', 'viewer', 1)`,
	} {
		if _, err := st.Q().Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	return target, dumpAll(t, target)
}

// unchanged checks that the database is the one it was, for the build it is of.
func unchanged(t *testing.T, target string, was *dumped) {
	t.Helper()
	now := dumpAll(t, target) // refuses one of another version
	for name, rows := range was.data {
		if sortedRows(t, was, name) != sortedRows(t, now, name) {
			t.Errorf("table %s has changed: %d bytes, it had %d", name, len(now.data[name]), len(rows))
		}
	}
	st, err := store.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sameStructure(t, st, store.ThisSchema())
}

// checkLater checks a database of older after the upgrade: every row is there, and the
// steps have done what they do.
func checkLater(t *testing.T, st *store.Store) {
	t.Helper()
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM users WHERE id = 'U1' AND username = 'ada'`:                                    1,
		`SELECT COUNT(*) FROM groups WHERE id = 'G1' AND name = 'Readers'`:                                   1,
		`SELECT COUNT(*) FROM group_members WHERE group_id = 'G1' AND user_id = 'U1'`:                        1,
		`SELECT COUNT(*) FROM space_groups WHERE group_id = 'G1' AND space_id = 'S1'`:                        1,
		`SELECT COUNT(*) FROM spaces`:                                                                        2,
		`SELECT COUNT(*) FROM remote_hosts WHERE note <> 'none'`:                                             0,
		`SELECT COUNT(*) FROM remote_hosts h LEFT JOIN host_notes n ON n.host = h.host WHERE n.host IS NULL`: 0,
		`SELECT COUNT(*) FROM host_notes WHERE note LIKE 'LINE%BREAK%'`:                                      1,
	} {
		if n := count(t, st, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	// The foreign keys are enforced again.
	if _, err := st.Q().Exec(ctx, `INSERT INTO group_members(group_id, user_id, created) VALUES ('nobody', 'U1', 1)`); err == nil {
		t.Error("a member of a group that does not exist was stored")
	}
	if _, err := st.Q().Exec(ctx, `INSERT INTO groups(id, name, name_key, source, created, updated) VALUES ('G2', 'x', 'x', 'nowhere', 1, 1)`); err == nil {
		t.Error("the new rule for groups is not in force")
	}
}

func TestAnOlderDatabaseIsUpgradedAtTheStartOfAServer(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, backend string) {
		later, copies := storetest.Later(t), t.TempDir()
		target, was := older(t, backend)

		// Not by a command: a server of the version before may run on it.
		if _, err := later.Open(ctx, target, nil); !errors.Is(err, store.ErrOlder) || !strings.Contains(err.Error(), "start the server") {
			t.Fatalf("%v", err)
		}
		unchanged(t, target, was)

		st := mustOpen(t, later, target, copies)
		checkLater(t, st)
		sameStructure(t, st, later)
		if n := count(t, st, `SELECT COUNT(*) FROM schema_baseline`); n != 4 {
			t.Errorf("%d versions are noted", n)
		}
		st.Close()

		// The copy is the database as it was, and the version before runs on it.
		ents, _ := os.ReadDir(copies)
		if len(ents) != 1 || ents[0].Name() != copyOfThis {
			t.Fatalf("the copies: %v", ents)
		}
		kept := filepath.Join(copies, copyOfThis)
		if fi, err := os.Stat(kept); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%v %v", fi, err)
		}
		db := unpacked(t, kept)
		if backend == "sqlite" {
			unchanged(t, db, was)
		} else {
			now := dumpAll(t, db)
			for name := range was.data {
				if sortedRows(t, was, name) != sortedRows(t, now, name) {
					t.Errorf("table %s of the copy is another", name)
				}
			}
			old, err := store.Open(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			sameStructure(t, old, store.ThisSchema())
			old.Close()
		}

		// The next start has nothing to do, a command works, and the version before is
		// told, and changes nothing.
		os.Remove(kept)
		mustOpen(t, later, target, copies).Close()
		if ents, _ := os.ReadDir(copies); len(ents) != 0 {
			t.Errorf("a copy without an upgrade: %v", ents)
		}
		if st, err := later.Open(ctx, target, nil); err != nil {
			t.Error(err)
		} else {
			st.Close()
		}
		for range 2 {
			if _, err := openUp(store.ThisSchema(), target, copies); !errors.Is(err, store.ErrNewer) || !strings.Contains(err.Error(), "newer version") {
				t.Fatalf("a newer database: %v", err)
			}
		}
		if _, err := store.OpenSnapshot(ctx, target); !errors.Is(err, store.ErrNewer) {
			t.Errorf("a snapshot of a newer database: %v", err)
		}
		if ents, _ := os.ReadDir(copies); len(ents) != 0 {
			t.Errorf("a copy of a newer database: %v", ents)
		}
		checkLater(t, mustOpen(t, later, target, ""))
	})
}

// A step that cannot be done, for whatever reason, leaves the database as it was, also
// what the steps before it did; a build that can goes on from there.
func TestAStepThatFailsLeavesTheDatabaseAsItWas(t *testing.T) {
	t.Parallel()
	bad := map[string]upgrade.Step{
		"SQL":              {SQL: `DELETE FROM drafts; INSERT INTO nowhere VALUES (1);`},
		"Go":               {Go: func(context.Context, upgrade.Q, bool) error { return errors.New("it cannot be") }},
		"a row left alone": {SQL: "-- dialect: sqlite\nDELETE FROM users;\n-- dialect: postgres\nALTER TABLE group_members ADD CHECK (created > 5);"},
		"a full disk": {Go: func(ctx context.Context, q upgrade.Q, postgres bool) error {
			if postgres {
				return errors.New("only on SQLite")
			}
			for _, s := range []string{`PRAGMA max_page_count = 1`, `CREATE TABLE more (a)`, `INSERT INTO more VALUES (zeroblob(1000000))`} {
				if _, err := q.Exec(ctx, s); err != nil {
					return err
				}
			}
			return nil
		}},
	}
	for name, step := range bad {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, backend string) {
				step := step
				step.Name = name
				target, was := older(t, backend)
				copies := t.TempDir()
				for n := range 2 { // as a container that is started again and again
					if n > 0 && name != "SQL" {
						return
					}
					_, err := openUp(storetest.Later(t, step), target, copies)
					if err == nil || !strings.Contains(err.Error(), "is as it was") || !strings.Contains(err.Error(), fmt.Sprintf("schema %d (%s)", store.ThisSchema().Version()+4, name)) && name != "a row left alone" {
						t.Fatalf("%v", err)
					}
					unchanged(t, target, was)
					if ents, _ := os.ReadDir(copies); len(ents) != 0 {
						t.Fatalf("left: %v", ents)
					}
				}
				checkLater(t, mustOpen(t, storetest.Later(t), target, copies))
			})
		})
	}
}

// With no room for the copy the server does not begin, and says what to do.
func TestNoUpgradeWithoutRoomForTheCopy(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, backend string) {
		target, was := older(t, backend)
		o := store.UpgradeOptions{CopyDir: filepath.Join(t.TempDir(), "copies"), Free: func(string) (uint64, bool) { return 65 << 20, true }}
		_, err := storetest.Later(t).Open(ctx, target, &o)
		if err == nil || !strings.Contains(err.Error(), "65 MB free") || !strings.Contains(err.Error(), "--upgrade-copy=false") {
			t.Fatalf("%v", err)
		}
		unchanged(t, target, was)
		o.CopyDir = ""
		st, err := storetest.Later(t).Open(ctx, target, &o)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		checkLater(t, st)
	})
}

// Two servers that start at the same time: one upgrades, the other finds it done. (On
// SQLite, where a data directory has one server anyway, it waits for a while only.)
func TestTwoServersUpgradeOnce(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, backend string) {
		target, _ := older(t, backend)
		var mu sync.Mutex
		ran := 0
		later := storetest.Later(t, upgrade.Step{Name: "count", Go: func(context.Context, upgrade.Q, bool) error {
			mu.Lock()
			defer mu.Unlock()
			ran++
			return nil
		}})
		var wg sync.WaitGroup
		for range 4 {
			copies := t.TempDir()
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, err := openUp(later, target, copies)
				if err != nil && backend == "sqlite" && strings.Contains(err.Error(), "another process is using the database") {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				defer st.Close()
				checkLater(t, st)
			}()
		}
		wg.Wait()
		if ran != 1 {
			t.Errorf("the steps ran %d times", ran)
		}
	})
}

const upgradeHelper = "PETALBOOK_UPGRADE_HELPER"

// TestUpgradeHelper is the other process of TestAnUpgradeThatIsKilled: it says when it is
// in the middle, and waits there.
func TestUpgradeHelper(t *testing.T) {
	target, copies, ok := strings.Cut(os.Getenv(upgradeHelper), "\n")
	if !ok {
		t.Skip("only run by TestAnUpgradeThatIsKilled")
	}
	openUp(storetest.Later(t, upgrade.Step{Name: "wait", Go: func(ctx context.Context, q upgrade.Q, _ bool) error {
		if _, err := q.Exec(ctx, `DELETE FROM group_members`); err != nil {
			return err
		}
		os.Stdout.WriteString("in the middle\n")
		time.Sleep(10 * time.Minute)
		return errors.New("nobody killed it")
	}}), target, copies)
}

// One that finds the database in use for longer than it waits says so.
func TestAnUpgradeOfADatabaseInUse(t *testing.T) {
	t.Parallel()
	target, was := older(t, "sqlite")
	st, err := store.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Tx(ctx, func(store.Q) error {
		_, err := openUp(storetest.Later(t), target, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "another process is using the database") {
			t.Errorf("%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	unchanged(t, target, was)
}

func TestAnUpgradeThatIsKilled(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, backend string) {
		target, was := older(t, backend)
		copies := t.TempDir()
		for range 2 {
			cmd := osexec.Command(os.Args[0], "-test.run=^TestUpgradeHelper$")
			cmd.Env = append(os.Environ(), upgradeHelper+"="+target+"\n"+copies)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if line, err := bufio.NewReader(out).ReadString('\n'); line != "in the middle\n" {
				t.Errorf("%q %v", line, err)
			}
			// Meanwhile a command is told at once, and does not wait.
			short, done := context.WithTimeout(ctx, time.Minute)
			if _, err := storetest.Later(t).Open(short, target, nil); !errors.Is(err, store.ErrOlder) {
				t.Errorf("a command during the upgrade: %v", err)
			}
			done()
			cmd.Process.Kill()
			cmd.Wait()
			unchanged(t, target, was)
		}
		checkLater(t, mustOpen(t, storetest.Later(t), target, copies))
		if ents, _ := os.ReadDir(copies); len(ents) != 1 {
			t.Errorf("the copies: %v", ents)
		}
	})
}

// A server that is told to stop in the middle does, and the database is as it was.
func TestAnUpgradeThatIsStopped(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, backend string) {
		target, was := older(t, backend)
		stop, cancel := context.WithCancel(ctx)
		defer cancel()
		later := storetest.Later(t, upgrade.Step{Name: "stop", Go: func(ctx context.Context, q upgrade.Q, _ bool) error {
			cancel()
			_, err := q.Exec(ctx, `DELETE FROM group_members`)
			return err
		}})
		if _, err := later.Open(stop, target, &store.UpgradeOptions{CopyDir: t.TempDir()}); err == nil {
			t.Fatal("it went on")
		}
		unchanged(t, target, was)
	})
}

// The rows of a dump of an earlier version go into the tables of that version, and the
// steps run on them, from either database into either.
func TestADumpOfAnEarlierVersionIsLoadedAndUpgraded(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, from string) {
		each(t, func(t *testing.T, to string) {
			later := storetest.Later(t)
			_, d := older(t, from)
			if to == "postgres" { // which takes no text that is not UTF-8
				if from == "sqlite" {
					t.Skip("the dump has text that PostgreSQL refuses; TestSamples goes this way")
				}
			}
			target := storetest.Target(t, to, false)
			st, err := later.OpenForRestore(ctx, target, store.ThisSchema().Version())
			if err != nil {
				t.Fatal(err)
			}
			load := func(open func(string) (io.ReadCloser, error)) error {
				return st.Load(ctx, d.baseline, d.tables, open, time.Now(), time.Now())
			}
			// A stream that breaks off in the middle leaves nothing of it.
			if err := load(func(name string) (io.ReadCloser, error) {
				if name == "groups" {
					return nil, errors.New("it breaks off")
				}
				return d.open(name)
			}); err == nil || count(t, st, `SELECT COUNT(*) FROM users`) != 0 {
				t.Fatalf("half a dump: %v", err)
			}
			if err := load(d.open); err != nil {
				t.Fatal(err)
			}
			st.Close()
			if st, err = later.Open(ctx, target, nil); err != nil { // the restore has upgraded it
				t.Fatal(err)
			}
			defer st.Close()
			checkLater(t, st)
			sameStructure(t, st, later)
			if _, held := st.Held(); !held {
				t.Error("the restored site is not held")
			}
		})
	})
}

// The copy may have been unpacked where it is and the server started on that, to go
// back: it is the database then, and neither the next upgrade nor time takes it away.
func TestACopyInUseIsNotRemoved(t *testing.T) {
	t.Parallel()
	target, was := older(t, "sqlite")
	copies := t.TempDir()
	used := filepath.Join(copies, strings.TrimSuffix(copyOfThis, ".gz"))
	if err := store.VacuumInto(ctx, target, used); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveOldCopies(copies, time.Now().Add(2*store.CopyAge)); err != nil {
		t.Error(err)
	}
	unchanged(t, used, was)
	checkLater(t, mustOpen(t, storetest.Later(t), used, copies))
	unchanged(t, unpacked(t, filepath.Join(copies, copyOfThis)), was)
}

func TestOldCopiesAreRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	for name, age := range map[string]time.Duration{"schema-1.db.gz": store.CopyAge + time.Hour, "schema-1.db.partial": store.CopyAge + time.Hour,
		"schema-1.db.partial-wal": store.CopyAge + time.Hour, "schema-1.db.gz.partial": store.CopyAge + time.Hour, "schema-2.db.gz": store.CopyAge - time.Hour, "mine.db": 2 * store.CopyAge} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if store.CopyAge != 7*24*time.Hour {
		t.Error("the copies are kept for", store.CopyAge)
	}
	if err := store.RemoveOldCopies(dir, now); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 || ents[0].Name() != "mine.db" || ents[1].Name() != "schema-2.db.gz" {
		t.Errorf("%v", ents)
	}
	if err := store.RemoveOldCopies(filepath.Join(dir, "none"), now); err != nil {
		t.Error(err)
	}
}

// olderWith is older on PostgreSQL, with rows made by the statement; it skips without one.
func olderWith(t *testing.T, insert string) (target string, size uint64) {
	t.Helper()
	for _, backend := range storetest.Backends() {
		if backend == "sqlite" {
			continue
		}
		target, _ = older(t, backend)
		st, err := store.Open(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.Q().Exec(ctx, insert); err != nil {
			t.Fatal(err)
		}
		if err := st.Q().QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&size); err != nil {
			t.Fatal(err)
		}
		return target, size
	}
	t.Skip("no PostgreSQL")
	return "", 0
}

// A limit that the role or the address sets on the time of a statement stops neither the
// upgrade nor the copy before it.
func TestAnUpgradeIsNotStoppedByAStatementTimeout(t *testing.T) {
	for _, copies := range []string{"", t.TempDir()} {
		target, _ := olderWith(t, `INSERT INTO audit_log(id, at, kind, detail) SELECT 'z'||i, 1, 'x', repeat(md5(i::text), 20) FROM generate_series(1, 80000) i`)
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		st, err := openUp(storetest.Later(t), target+sep+"statement_timeout=200", copies)
		if err != nil {
			t.Errorf("with a copy: %v: %v", copies != "", err)
			continue
		}
		st.Close()
	}
}

// PostgreSQL keeps long texts compressed and the copy does not: the room that is asked for is
// enough for what the copy takes at its largest.
func TestTheRoomForACopyOfCompressedTextsIsEnough(t *testing.T) {
	target, size := olderWith(t, `INSERT INTO audit_log(id, at, kind, detail) SELECT 'z'||i, 1, 'x', b FROM generate_series(1, 8000) i,
		LATERAL (SELECT string_agg((ARRAY['the','page','says','that','a','garden','needs','water','every','other','morning','before','eight'])[1+floor(random()*13)::int], ' ') b FROM generate_series(1, 2000+i%2)) x`)
	open := func(free uint64, dir string) (*store.Store, error) {
		return storetest.Later(t).Open(ctx, target, &store.UpgradeOptions{CopyDir: dir, Free: func(string) (uint64, bool) { return free, true }})
	}
	_, err := open(2*size+64<<20, t.TempDir())
	var free, need uint64
	if err == nil {
		t.Fatal("the size PostgreSQL has was thought to be enough")
	}
	if _, serr := fmt.Sscanf(err.Error()[strings.Index(err.Error(), " has ")+1:], "has %d MB free, and %d MB are needed", &free, &need); serr != nil {
		t.Fatal(err, serr)
	}
	dir := t.TempDir()
	stop, done := make(chan struct{}), make(chan uint64)
	go func() {
		var peak uint64
		for {
			var sum uint64
			files, _ := filepath.Glob(filepath.Join(dir, "*"))
			for _, f := range files {
				if fi, err := os.Stat(f); err == nil {
					sum += uint64(fi.Size())
				}
			}
			peak = max(peak, sum)
			select {
			case <-stop:
				done <- peak
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	st, err := open((need+1)<<20, dir)
	close(stop)
	peak := <-done
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	t.Logf("PostgreSQL has %d MB; %d MB were asked for, up to %d MB taken", size>>20, need, peak>>20)
	if peak > need<<20 {
		t.Errorf("the copy took %d MB, %d MB were asked for", peak>>20, need)
	}
}
