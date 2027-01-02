package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/store/upgrade"
)

// The samples are a database and a backup of the first schema that has a number, made
// up and with a row in every table: what every later build has to open and to restore.
// "make schema-sample" makes them anew, which is for the time before the first release.
var updateSamples = flag.Bool("update-samples", false, "make the samples of the first schema anew (make schema-sample)")

const (
	samples     = "../store/upgrade/samples"
	sampleSpace = "0123456789"
	otherPerson = "9876543210"
	samplePage  = "# A page\n\nSome words.\n"
	sampleFile  = "an attachment\n"
	sampleMail  = "not a password of anything"
)

func TestWriteSamples(t *testing.T) {
	if !*updateSamples {
		t.Skip("only for make schema-sample")
	}
	if len(upgrade.Released) != 0 {
		t.Fatal("the first schema is released, and its samples stay as they are: a change of schema.sql needs a step in internal/store/upgrade")
	}
	needGit(t)
	ctx, c := context.Background(), store.ThisSchema()
	put := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(samples, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d bytes", name, len(data))
	}

	data := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(data, rel)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	write(secret.FileName, strings.Repeat("5a", 32)+"\n")
	target := filepath.Join(data, "petalbook.db")
	st, err := store.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := secrets.Of(st, secret.NewBox(data)).Set(ctx, st.Q(), "", secrets.MailPassword, sampleMail, sampleSpace); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{sampleSpace, otherPerson} { // one blocks the other
		if err := store.InsertUser(ctx, st.Q(), store.User{ID: id, Username: "u" + id, Name: "Somebody", Role: "member", Created: time.UnixMilli(1)}); err != nil {
			t.Fatal(err)
		}
	}
	files, err := attachstore.Open(filepath.Join(data, attachmentsDir), attachstore.Options{New: true})
	if err != nil {
		t.Fatal(err)
	}
	object := attachstore.NewObjectID()
	out, err := files.Put(ctx, sampleSpace, []attachstore.File{{Object: object, Data: []byte(sampleFile), Hash: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range c.DumpTables() {
		fillTable(t, st, name, map[string]any{
			"attachments.object_id": object, "attachments.state": store.AttachmentLive, "attachments.sha256": out[0].SHA256, "attachments.bytes": len(sampleFile),
			"attachment_store.store_id": files.ID(),
			"remotes.role":              store.RoleAssets,
		})
	}
	if t.Failed() {
		t.FailNow()
	}
	write("feedback/"+sampleSpace+".png", "a picture")
	repo := filepath.Join(data, "spaces", sampleSpace)
	os.MkdirAll(repo, 0o755)
	g(t, repo, "init", "-q", "-b", "main", ".")
	commitFile(t, repo, "page.md", samplePage)

	var first []string
	for _, l := range strings.Split(c.Text(), "\n") {
		if l = strings.TrimRight(l, " "); l != "" && (!strings.HasPrefix(strings.TrimSpace(l), "--") || strings.HasPrefix(l, "-- dialect:")) {
			first = append(first, l)
		}
	}
	put("first.sql", []byte(strings.Join(first, "\n")+"\n"))

	small := filepath.Join(t.TempDir(), "state.db")
	if err := store.VacuumInto(ctx, target, small); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(small)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if _, err := z.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	put("state.db.gz", b.Bytes())

	site := filepath.Join(t.TempDir(), "site.zip")
	m, err := Create(ctx, CreateOptions{Data: data, Out: site, Fast: true, Version: "sample"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Incomplete() {
		t.Fatalf("the sample is not whole: %v", m.Problems())
	}
	if raw, err = os.ReadFile(site); err != nil {
		t.Fatal(err)
	}
	put("site.zip", raw)
}

var (
	oneOf    = regexp.MustCompile(`\b(\w+) IN \(([^)]*)\)`)
	ofLength = regexp.MustCompile(`length\((\w+)\) = 10`)
)

// fillTable puts a row into a table that has none: a value in each column that has to have
// one, of a kind that the table's rules allow. A table with rules that are more than that
// needs its columns named here.
func fillTable(t *testing.T, st *store.Store, table string, values map[string]any) {
	t.Helper()
	for name, v := range map[string]any{
		"person_blocks.blocked":             otherPerson,
		"provider_installations.owner_user": sampleSpace, "github_pending_claims.owner_user": sampleSpace,
	} {
		if _, ok := values[name]; !ok {
			values[name] = v
		}
	}
	ctx := context.Background()
	var n int
	if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n > 0 {
		return
	}
	var text string
	if err := st.Q().QueryRow(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&text); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]string{}
	for _, m := range oneOf.FindAllStringSubmatch(text, -1) {
		for _, v := range strings.Split(m[2], ",") {
			if v = strings.Trim(strings.TrimSpace(v), "'"); v != "" && allowed[m[1]] == "" {
				allowed[m[1]] = v
			}
		}
	}
	for _, m := range ofLength.FindAllStringSubmatch(text, -1) {
		allowed[m[1]] = "2027-01-01"
	}
	rows, err := st.Q().Query(ctx, `SELECT c.name, c.type, c."notnull" OR c.pk > 0, c.dflt_value IS NOT NULL, coalesce(f."table", ''), coalesce(f."to", '')
		FROM pragma_table_info(?) c LEFT JOIN pragma_foreign_key_list(?) f ON f."from" = c.name`, table, table)
	if err != nil {
		t.Fatal(err)
	}
	type column struct {
		name, kind, parent, key string
		needed, byDefault       bool
	}
	var columns []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.name, &c.kind, &c.needed, &c.byDefault, &c.parent, &c.key); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, c)
	}
	rows.Close()
	var names []string
	var args []any
	for _, c := range columns {
		v, given := values[table+"."+c.name]
		switch {
		case slices.Contains(names, c.name): // it is in two foreign keys
			continue
		case given:
		case !c.needed || c.byDefault:
			continue
		case c.parent != "":
			if err := st.Q().QueryRow(ctx, `SELECT `+c.key+` FROM `+c.parent+` ORDER BY 1 LIMIT 1`).Scan(&v); err != nil {
				t.Fatalf("%s.%s: %v", table, c.name, err)
			}
		case allowed[c.name] != "":
			v = allowed[c.name]
		case c.kind == "BIGINT":
			v = 1
		case c.name == "id" || strings.HasSuffix(c.name, "_id"):
			v = sampleSpace
		default:
			v = c.name
		}
		names, args = append(names, c.name), append(args, v)
	}
	if _, err := st.Q().Exec(ctx, fmt.Sprintf(`INSERT INTO %s(%s) VALUES (?%s)`, table, strings.Join(names, ", "), strings.Repeat(", ?", len(names)-1)), args...); err != nil {
		t.Errorf("%s: %v (give the columns a value in fillTable)", table, err)
	}
}

// sampleDatabase is a copy of the sample of the database.
func sampleDatabase(t *testing.T) string {
	t.Helper()
	f, err := os.Open(filepath.Join(samples, "state.db.gz"))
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
	p := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const stale = "%v\n(before the first release: run make schema-sample after a change of schema.sql, and commit what it writes)"

// Every build opens the sample database and restores the sample backup, as this build
// and as a later one, and all of it is there.
func TestSamplesOpenAndRestore(t *testing.T) {
	t.Parallel()
	needGit(t)
	ctx := context.Background()
	for name, c := range map[string]*store.Schema{"this build": store.ThisSchema(), "a later one": storetest.Later(t)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, err := c.Open(ctx, sampleDatabase(t), &store.UpgradeOptions{CopyDir: t.TempDir()})
			if err != nil {
				t.Fatalf(stale, err)
			}
			defer st.Close()
			first, err := c.Tables(ctx, upgrade.First)
			if err != nil {
				t.Fatal(err)
			}
			for _, table := range store.ThisSchema().DumpTables() {
				if first[table] == nil {
					continue // it came later
				}
				var n int
				if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
					t.Error(err)
				} else if n == 0 {
					t.Errorf("the sample has no row in %s", table)
				}
			}

			site := filepath.Join(samples, "site.zip")
			if m, err := verify(ctx, site, c); err != nil {
				t.Fatalf(stale, err)
			} else if m.Incomplete() {
				t.Error(m.Problems())
			}
			for _, backend := range storetest.Backends() {
				t.Run(backend, func(t *testing.T) {
					o := RestoreOptions{schema: c}
					data, target, err := restoreSite(t, site, backend, o)
					if err != nil {
						t.Fatal(err)
					}
					if target == "" {
						target = filepath.Join(data, "petalbook.db")
					}
					back, err := c.Open(ctx, target, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer back.Close()
					// What a restore changes: finished exports expire, the site is held and
					// no announcement mail goes on by itself; and what a backup leaves out.
					sameTables(t, st, back, "jobs", "site_records", "daily_cache", "announcement_mail")
					fresh := storetest.Target(t, backend, false)
					made, err := c.Open(ctx, fresh, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer made.Close()
					if storetest.Structure(t, back) != storetest.Structure(t, made) {
						t.Error("the restored database has other tables than a new one")
					}
					// A value that the server of then has sealed opens with the key of the backup.
					if v, ok, err := secrets.Of(back, secret.NewBoxWithKey([32]byte(bytes.Repeat([]byte{0x5a}, 32)))).Open(ctx, back.Q(), "", secrets.MailPassword); err != nil || !ok || v != sampleMail {
						t.Errorf("the sealed secret: %q %v %v", v, ok, err)
					}
					if key, err := os.ReadFile(filepath.Join(data, secret.FileName)); err != nil || strings.TrimSpace(string(key)) != strings.Repeat("5a", 32) {
						t.Errorf("the key: %q %v", key, err)
					}
					if text := g(t, filepath.Join(data, "spaces", sampleSpace), "show", "HEAD:page.md"); text != strings.TrimSpace(samplePage) {
						t.Errorf("the page: %q", text)
					}
					var object string
					if err := back.Q().QueryRow(ctx, `SELECT object_id FROM attachments`).Scan(&object); err != nil {
						t.Fatal(err)
					}
					if text, err := os.ReadFile(filepath.Join(data, attachmentsDir, sampleSpace, object)); err != nil || string(text) != sampleFile {
						t.Errorf("the attachment: %q %v", text, err)
					}
				})
			}
		})
	}
}

// A backup of a newer version is refused before anything is made, and the words are about
// the version and not the file.
func TestANewerBackupIsRefused(t *testing.T) {
	t.Parallel()
	c := store.ThisSchema()
	for name, change := range map[string]func(d []byte) []byte{
		"its database": func(d []byte) []byte {
			d = bytes.Replace(d, []byte(c.Hash()), []byte("fedcba9876543210"), 1)
			return bytes.Replace(d, []byte(fmt.Sprintf(`"schema": %d,`, c.Version())), []byte(fmt.Sprintf(`"schema": %d,`, c.Version()+1)), 1)
		},
		"its format": func(d []byte) []byte {
			return bytes.Replace(d, []byte(fmt.Sprintf(`"format": %d,`, FormatVersion)), []byte(fmt.Sprintf(`"format": %d,`, FormatVersion+1)), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "newer.zip")
			s := newSite(t, "sqlite")
			good := filepath.Join(t.TempDir(), "good.zip")
			if _, err := Create(context.Background(), s.options(good)); err != nil {
				t.Fatal(err)
			}
			rewrite(t, good, p, func(n string, d []byte) []byte {
				if n == HeaderName || n == ManifestName {
					return change(d)
				}
				return d
			})
			_, verr := Verify(context.Background(), p)
			data := filepath.Join(t.TempDir(), "d")
			_, rerr := Restore(context.Background(), p, RestoreOptions{Data: data, Now: time.Now})
			for _, err := range []error{verr, rerr} {
				if !Unreadable(err) || errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "made by a newer version of PetalBook") || !strings.Contains(err.Error(), "use that version") {
					t.Errorf("%v", err)
				}
			}
			if fileExists(data) {
				t.Error("the refused restore left a directory")
			}
		})
	}
}
