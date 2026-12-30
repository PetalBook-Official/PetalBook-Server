package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"petalbook.app/core/client/datalock"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
)

// KeyNotice is printed when a backup is made: the file holds the key.
const KeyNotice = "The backup holds the server's secret key: anyone who has the file can open every sealed secret and token in it, as with the data directory itself. It is not encrypted; keep it private, and encrypt it before it leaves this machine (for example: petalbook backup create -o - | age -r KEY > site.zip.age)."

// CreateOptions are what Create is given.
type CreateOptions struct {
	// Data is the data directory (accounts mode). Database is the state database,
	// a SQLite path or a postgres:// URL ("" is Data/petalbook.db).
	Data, Database string
	// Out is a path, a directory (a file named for the time is made in it) or "-"
	// for Stdout.
	Out    string
	Stdout io.Writer
	// Overwrite replaces an existing file at Out.
	Overwrite bool
	// Offline takes the data lock first (so that no server runs) and refuses a
	// space with changes that were not yet committed.
	Offline  bool
	LockWait time.Duration
	// Fast does not rest between chunks, for a quiet machine.
	Fast bool
	// NoFsck skips the connectivity check of each repository.
	NoFsck bool
	// Version is the program's version, for the header.
	Version string
	// Progress, if set, gets a line every ProgressEvery (10 s by default) and the
	// summary.
	Progress      io.Writer
	ProgressEvery time.Duration
	Logger        *slog.Logger

	// Test seams.
	Now        func() time.Time
	AfterDump  func()                    // after the database snapshot is closed
	WrapOutput func(io.Writer) io.Writer // wraps the file or stream written to
	repoHooks  *repoHooks
}

// retrySuffix marks the entries of a repository that was copied again (tryPrefix).
const retrySuffix = ".retry"

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
var safeFile = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,200}$`)

// progress is what the progress lines say.
type progress struct {
	phase atomic.Value // string
	done  atomic.Int64
	total atomic.Int64
	bytes atomic.Int64 // written to the output so far
}

func (p *progress) set(phase string, total int) {
	p.phase.Store(phase)
	p.done.Store(0)
	p.total.Store(int64(total))
}

// Create makes a backup of a live data directory. See the README.
func Create(ctx context.Context, o CreateOptions) (*Manifest, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Out == "" {
		return nil, errors.New("no output: give a file, a directory, or - for standard output")
	}
	if fi, err := os.Stat(o.Data); err != nil || !fi.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return nil, fmt.Errorf("data directory %s: %w", o.Data, err)
	}
	db := o.Database
	if db == "" {
		db = filepath.Join(o.Data, "petalbook.db")
	}
	mode := "live"
	if o.Offline {
		mode = "offline"
		release, err := datalock.Acquire(ctx, o.Data, o.LockWait, o.Logger)
		if err != nil {
			return nil, err
		}
		defer release()
		if err := checkJournals(o.Data); err != nil {
			return nil, err
		}
	}
	fp, source, err := secret.Fingerprint(o.Data)
	if err != nil {
		return nil, fmt.Errorf("the secret key: %w", err)
	}
	clearScratch(o.Data)
	var warnings []string
	_, fileErr := os.Stat(filepath.Join(o.Data, secret.FileName))
	switch {
	case source == secret.SourceEnv && fileErr == nil:
		warnings = append(warnings, "PETALBOOK_SECRET_KEY is set in this environment and "+secret.FileName+" exists in the data directory too: the backup records the key from the environment and does not hold "+secret.FileName+" (a server started without the variable uses the file)")
	case source == secret.SourceNone:
		warnings = append(warnings, "the data directory has no "+secret.FileName+" and "+secret.EnvKey+" is not set in this environment: the backup holds no key. If the server runs with "+secret.EnvKey+" set, that value is not in the backup; keep it apart, a restore needs it")
	}
	started := o.Now()
	out, err := openOutput(o.Out, o.Stdout, o.Overwrite, started)
	if err != nil {
		return nil, err
	}
	var sink io.Writer = out.w
	if o.WrapOutput != nil {
		sink = o.WrapOutput(sink)
	}
	b := &builder{o: o, db: db, mode: mode, started: started, prog: &progress{}}
	b.prog.phase.Store("starting")
	b.key = KeyInfo{Source: source, Fingerprint: fp}
	b.warnings = warnings
	switch {
	case o.Out == "-":
		b.tmpBase = o.Data
	case isDir(o.Out):
		b.tmpBase = o.Out
	default:
		b.tmpBase = filepath.Dir(o.Out)
	}
	var m *Manifest
	var runErr error
	stopReports := b.reportEvery()
	lowprio.Run(func() { m, runErr = b.run(ctx, sink) })
	stopReports()
	if runErr == nil {
		runErr = out.commit()
	}
	if runErr != nil {
		out.abort()
		if ctx.Err() != nil {
			runErr = ctx.Err()
		}
		return nil, runErr
	}
	if o.Progress != nil {
		b.summary(m, out.path())
	}
	return m, nil
}

// checkJournals refuses an offline backup of a directory a crash left changes in
// that were not committed: a server has to start on it once and be stopped.
func checkJournals(data string) error {
	matches, _ := filepath.Glob(filepath.Join(data, "cache", "*", "pending.journal"))
	var bad []string
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && fi.Size() > 0 {
			bad = append(bad, filepath.Base(filepath.Dir(m)))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("spaces with changes that were not committed (a crash left them): %s; start the server on this directory once and stop it, then make the backup", strings.Join(bad, ", "))
	}
	return nil
}

type builder struct {
	o       CreateOptions
	db      string
	mode    string
	started time.Time
	key     KeyInfo
	prog    *progress
	copier  *copier
	// warnings are what the person should know; tmpBase is where scratch files go
	// (beside the output, never the system's temporary directory).
	warnings []string
	tmpBase  string
	known    map[string]bool // recycle items of the snapshot
	z        *zipOut
	m        *Manifest
}

func (b *builder) warn(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	b.m.Missing = append(b.m.Missing, msg)
	if b.o.Progress != nil {
		fmt.Fprintln(b.o.Progress, "warning:", msg)
	}
}

// note records what changed while the backup was made and lost nothing.
func (b *builder) note(format string, a ...any) {
	if msg := fmt.Sprintf(format, a...); !slices.Contains(b.m.Notes, msg) {
		b.m.Notes = append(b.m.Notes, msg)
	}
}

func (b *builder) run(ctx context.Context, sink io.Writer) (*Manifest, error) {
	cw := &progWriter{w: sink, n: &b.prog.bytes}
	b.z = newZipOut(cw, b.started)
	var pacer *lowprio.Pacer
	if !b.o.Fast {
		pacer = &lowprio.Pacer{}
	}
	b.copier = newCopier(ctx, pacer)
	b.copier.sink = func() error { return cw.err }
	b.m = &Manifest{Started: b.started.UTC().Format(time.RFC3339)}
	b.m.Key = b.key
	b.m.Warnings = append(b.m.Warnings, b.warnings...)

	// The database, first and quickly: the snapshot is closed before the long part.
	b.prog.set("database", 0)
	snap, src, err := b.openSnapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("state database: %w", err)
	}
	defer src.release()
	b.m.Header = Header{Format: FormatVersion, Petalbook: b.o.Version, Created: b.started.UTC().Format(time.RFC3339),
		DB: string(snap.Dialect()), Baseline: snap.Baseline(), Mode: b.mode}
	if err := b.z.putJSON(HeaderName, b.m.Header); err != nil {
		snap.Close()
		return nil, err
	}
	facts, err := b.dumpDatabase(ctx, snap)
	snap.Close()
	if err != nil {
		return nil, err
	}
	if b.o.AfterDump != nil {
		b.o.AfterDump()
	}

	// What is on disk: the attachments, first, since their deletes wait for it, then the
	// key, the plain files and the repositories.
	if err := b.copyAttachments(ctx, src, facts.attachments); err != nil {
		return nil, err
	}
	src.release()
	b.prog.set("files", 0)
	if err := b.copyFiles(ctx, facts); err != nil {
		return nil, err
	}
	if err := b.copyRepos(ctx, facts); err != nil {
		return nil, err
	}

	b.m.Finished = b.o.Now().UTC().Format(time.RFC3339)
	b.m.Totals.Files = 0
	for _, e := range b.z.entries {
		if strings.HasPrefix(e.Name, "files/") {
			b.m.Totals.Files++
		}
	}
	b.m.Entries = append([]Entry(nil), b.z.entries...)
	b.m.Totals.Bytes = b.z.bytes
	sort.Strings(b.m.Missing)
	if err := b.z.putJSON(ManifestName, b.m); err != nil {
		return nil, err
	}
	if err := b.z.zw.Close(); err != nil {
		return nil, err
	}
	return b.m, nil
}

// dbFacts are the names the database holds that the disk phase looks for.
type dbFacts struct {
	spaces  []spaceRow
	recycle []recycleRow
	drop    []string
	feed    []string
	reports []string
	// attachments are the files on the server's disk, by space.
	attachments []attachment
}

type spaceRow struct{ id, state string }

type recycleRow struct{ id, space, dirs string }

func (b *builder) dumpDatabase(ctx context.Context, snap *store.Snapshot) (*dbFacts, error) {
	tables, err := store.DumpTables()
	if err != nil {
		return nil, err
	}
	b.prog.set("database", len(tables))
	for _, t := range tables {
		var td store.TableDump
		if err := b.z.put("db/"+t+".rows", methodDeflate, 0o644, func(w io.Writer) error {
			var err error
			if _, empty := emptyTables[t]; empty {
				td, err = snap.DumpNoRows(ctx, t)
				return err
			}
			td, err = snap.DumpTable(ctx, t, w)
			return err
		}); err != nil {
			return nil, fmt.Errorf("table %s: %w", t, err)
		}
		b.m.Tables = append(b.m.Tables, TableInfo{Name: t, Columns: td.Columns, Rows: td.Rows})
		b.m.Totals.Rows += td.Rows
		b.prog.done.Add(1)
	}
	f := &dbFacts{}
	if err := queryStrings(ctx, snap, `SELECT id, cache_state FROM spaces ORDER BY id`, 2, func(v []string) {
		f.spaces = append(f.spaces, spaceRow{v[0], v[1]})
	}); err != nil {
		return nil, err
	}
	if err := queryStrings(ctx, snap, `SELECT id, space_id, dirs FROM recycle_items ORDER BY id`, 3, func(v []string) { f.recycle = append(f.recycle, recycleRow{v[0], v[1], v[2]}) }); err != nil {
		return nil, err
	}
	if err := queryStrings(ctx, snap, `SELECT id FROM drop_items WHERE kind = 'file' ORDER BY id`, 1, func(v []string) { f.drop = append(f.drop, v[0]) }); err != nil {
		return nil, err
	}
	if err := queryStrings(ctx, snap, `SELECT screenshot FROM feedback WHERE screenshot <> '' UNION SELECT id || '.' || ext FROM feedback_uploads`, 1, func(v []string) { f.feed = append(f.feed, v[0]) }); err != nil {
		return nil, err
	}
	sort.Strings(f.feed)
	if err := queryStrings(ctx, snap, `SELECT files FROM report_copies WHERE files <> '[]'`, 1, func(v []string) {
		for _, name := range store.CopyFileNames(v[0]) {
			f.reports = append(f.reports, name)
		}
	}); err != nil {
		return nil, err
	}
	sort.Strings(f.reports)
	f.reports = slices.Compact(f.reports)
	if err := b.listAttachments(ctx, snap, f); err != nil {
		return nil, err
	}
	return f, nil
}

func queryStrings(ctx context.Context, snap *store.Snapshot, q string, n int, add func([]string)) error {
	rows, err := snap.Rows(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		vals := make([]string, n)
		ptrs := make([]any, n)
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		add(vals)
	}
	return rows.Err()
}

// copyFiles copies the key and the plain files the rows of the snapshot name.
func (b *builder) copyFiles(ctx context.Context, f *dbFacts) error {
	if b.key.Source == secret.SourceFile {
		if err := b.putFile(ctx, "files/"+secret.FileName, filepath.Join(b.o.Data, secret.FileName)); err != nil {
			return err
		}
	}
	for _, dir := range []string{"lost-git", "known_hosts", "avatars"} {
		if err := b.putTree(ctx, dir); err != nil {
			return err
		}
	}
	for _, name := range f.reports {
		if !safeFile.MatchString(name) {
			b.warn("file %q of a report has no usable name", name)
			continue
		}
		if err := b.putFile(ctx, "files/"+moderation.Dir+"/"+name, filepath.Join(b.o.Data, moderation.Dir, name)); err != nil {
			return err
		}
	}
	for _, id := range f.drop {
		if !safeID.MatchString(id) {
			b.warn("drop item %q has no usable file name", id)
			continue
		}
		if err := b.putFile(ctx, "files/drop/"+id, filepath.Join(b.o.Data, "drop", id)); err != nil {
			return err
		}
	}
	for _, name := range f.feed {
		if !safeFile.MatchString(name) {
			b.warn("feedback file %q has no usable name", name)
			continue
		}
		if err := b.putFile(ctx, "files/feedback/"+name, filepath.Join(b.o.Data, "feedback", name)); err != nil {
			return err
		}
	}
	return nil
}

// putFile adds a plain file as an entry; a file that is gone or cannot be read is
// recorded. The key alone must be there.
func (b *builder) putFile(ctx context.Context, name, path string) error {
	what := strings.TrimPrefix(name, "files/")
	isKey := what == secret.FileName
	f, err := os.Open(path)
	if err != nil && isKey {
		return err
	}
	if errors.Is(err, fs.ErrNotExist) {
		b.warn("%s is not on disk", what)
		return nil
	}
	if err != nil {
		b.warn("%s cannot be read (%s)", what, reason(err))
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		b.warn("%s is not a regular file", what)
		return nil
	}
	err = b.z.put(name, methodDeflate, fi.Mode().Perm(), b.copier.from(f))
	if err == nil || isKey {
		return err
	}
	if ferr := b.copier.fatal(); ferr != nil {
		return ferr
	}
	b.warn("%s could not be read to its end (%s)", what, reason(err))
	return nil
}

// putTree adds every regular file under DATA/<dir> as files/<dir>/....
func (b *builder) putTree(ctx context.Context, dir string) error {
	root := filepath.Join(b.o.Data, dir)
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				b.warn("%s cannot be read (%s)", dir, reason(err))
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(b.o.Data, p)
		if err != nil {
			return err
		}
		return b.putFile(ctx, "files/"+filepath.ToSlash(rel), p)
	})
}

func vacuumInto(src, dst string) error {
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
	_, err = db.Exec(`VACUUM INTO '` + strings.ReplaceAll(dst, `'`, `''`) + `'`)
	return err
}

// reportEvery starts the progress lines and returns what stops them.
func (b *builder) reportEvery() func() {
	if b.o.Progress == nil {
		return func() {}
	}
	every := b.o.ProgressEvery
	if every <= 0 {
		every = 10 * time.Second
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				phase, _ := b.prog.phase.Load().(string)
				fmt.Fprintf(b.o.Progress, "%s: %d of %d, %d bytes written\n", phase, b.prog.done.Load(), b.prog.total.Load(), b.prog.bytes.Load())
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (b *builder) summary(m *Manifest, path string) {
	w := b.o.Progress
	where := path
	if where == "" {
		where = "standard output"
	}
	fmt.Fprintf(w, "backup written to %s (%s, %s database)\n", where, m.Mode, m.DB)
	t := m.Totals
	fmt.Fprintf(w, "%d tables (%d rows), %d spaces, %d from the recycle bin, %d evicted (index only), %d on their remote only, %d files, %d attachments, %d bytes before compression\n",
		len(m.Tables), t.Rows, t.Spaces, t.Recycled, t.Evicted, t.Referenced, t.Files, m.Attachments.Files, t.Bytes)
	for _, s := range m.Problems() {
		fmt.Fprintln(w, s)
	}
	for _, s := range m.Notes {
		fmt.Fprintln(w, "note:", s)
	}
	if n := len(m.Uncommitted); n > 0 {
		fmt.Fprintf(w, "note: %d spaces had changes that were saved and not yet committed; those changes are not in the backup: %s\n", n, strings.Join(m.Uncommitted, ", "))
	}
	fmt.Fprintln(w, "notice:", KeyNotice)
}

// progWriter counts what is written, for the progress lines.
type progWriter struct {
	w   io.Writer
	n   *atomic.Int64
	err error // the first one: the output cannot be written any more
}

func (p *progWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n.Add(int64(n))
	if err != nil && p.err == nil {
		p.err = err
	}
	return n, err
}

// clearScratch removes the scratch directories a stream backup of an earlier run
// may have left in the data directory (it was killed): those older than an hour,
// since a younger one may belong to a backup that is running now.
func clearScratch(data string) {
	ents, _ := filepath.Glob(filepath.Join(data, ".petalbook-backup-tmp-*"))
	for _, e := range ents {
		if fi, err := os.Stat(e); err == nil && fi.IsDir() && time.Since(fi.ModTime()) > time.Hour {
			os.RemoveAll(e)
		}
	}
}
