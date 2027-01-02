package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"petalbook.app/core/client/datalock"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
)

// RestoringMarker is a file in a data directory whose restore has not finished:
// the server refuses to start there.
const RestoringMarker = ".petalbook-restoring"

// RestoreOptions are what Restore is given.
type RestoreOptions struct {
	// Data is the new data directory: missing or empty. Database is the new state
	// database: a SQLite path that does not exist or an empty PostgreSQL database
	// ("" is Data/petalbook.db).
	Data, Database string
	// NoFsck skips the connectivity check of each repository. IgnoreKey restores
	// although the key is not the one the backup was made with.
	NoFsck, IgnoreKey bool
	// Progress gets a line per phase. Warn, if set, gets what is missing or damaged in
	// the backup before the work begins, and what the restore found damaged at its end.
	Progress, Warn io.Writer
	Now            func() time.Time

	// afterRename is a test seam: it runs once the directory is in place and the
	// marker is still there; an error stops the restore at that point.
	afterRename func() error
	// onStage is a test seam: it is told where the directory is built.
	onStage func(stage string)
	// flush is a test seam: what puts the restored directory on the disk.
	flush func(dir *os.File) error
	// wrapFile is a test seam: it wraps the file of each attachment.
	wrapFile func(io.Writer) io.Writer
	// noLinks is a test seam: it stands for a file system without hard links.
	noLinks bool
	// schema is a test seam: that of a later build.
	schema *store.Schema
}

func (o *RestoreOptions) link(from, to string) error {
	if o.noLinks {
		return errors.ErrUnsupported
	}
	return os.Link(from, to)
}

func (o *RestoreOptions) say(format string, a ...any) {
	if o.Progress != nil {
		fmt.Fprintf(o.Progress, format+"\n", a...)
	}
}

// Restore unpacks a backup into a new data directory and a new state database.
// Nothing is replaced: both must be empty. The directory is built beside its
// final place and moved there when whole, and until the database is loaded (for
// PostgreSQL, which is loaded after the move) the marker file keeps a server out. The
// rows of a backup of an earlier version are loaded into the tables of that version and
// upgraded in the same transaction. A
// repository that is damaged is restored as far as it goes and marked in the manifest
// that is returned (Manifest.Damaged).
func Restore(ctx context.Context, file string, o RestoreOptions) (*Manifest, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	a, err := openArchive(file)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	m := a.m
	schema := o.schema
	if schema == nil {
		schema = store.ThisSchema()
	}
	version, err := schemaOf(schema, m)
	if err != nil {
		return nil, err
	}
	if err := checkEnvKey(m, o.IgnoreKey); err != nil {
		return nil, err
	}

	if o.Warn != nil {
		for _, s := range m.Problems() {
			fmt.Fprintln(o.Warn, s)
		}
	}

	final, err := filepath.Abs(o.Data)
	if err != nil {
		return nil, err
	}
	if err := checkEmptyDir(final); err != nil {
		return nil, err
	}
	dbTarget, dbInStage := o.Database, o.Database == ""
	if !dbInStage {
		if err := store.CheckEmptyTarget(ctx, dbTarget); err != nil {
			return nil, err
		}
	}

	// The directory is made now and kept by the lock and the marker from the start, so
	// that nothing can start in it while it is filled; the files are built in a
	// directory inside it (the same file system, so that the last step is renames)
	// and moved up when whole.
	_, existed := os.Stat(final)
	createdFinal := existed != nil
	if err := os.MkdirAll(final, 0o755); err != nil {
		return nil, err
	}
	release, err := datalock.Acquire(ctx, final, 0, nil)
	if err != nil {
		if createdFinal {
			os.Remove(final)
		}
		return nil, err
	}
	// Opened before anything is written, so that the flush at the end hears of a write that failed.
	root, err := os.Open(final)
	if err != nil {
		release()
		return nil, err
	}
	defer root.Close()
	marker := filepath.Join(final, RestoringMarker)
	var rnd [6]byte
	rand.Read(rnd[:])
	stage := filepath.Join(final, ".restoring-"+hex.EncodeToString(rnd[:]))
	moved := false
	defer func() {
		if moved {
			release()
			return
		}
		// Nothing of the restore stays: the directory is as it was found.
		os.RemoveAll(stage)
		os.Remove(marker)
		os.Remove(filepath.Join(final, datalock.FileName))
		release()
		if createdFinal {
			os.Remove(final)
		}
	}()
	if err := os.WriteFile(marker, []byte("this restore has not finished; the server will not start here\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.Mkdir(stage, 0o755); err != nil {
		return nil, err
	}
	if o.onStage != nil {
		o.onStage(stage)
	}
	if dbInStage {
		dbTarget = filepath.Join(stage, "petalbook.db")
	}

	if err := extractFiles(ctx, a, stage, &o); err != nil {
		return nil, err
	}
	if m.Key.Source == secret.SourceFile && !o.IgnoreKey {
		fp, err := secret.FingerprintOfFile(stage)
		if err != nil {
			return nil, fmt.Errorf("the secret key in the backup: %w", err)
		}
		if fp != m.Key.Fingerprint {
			return nil, fmt.Errorf("the secret key in the backup does not match its fingerprint (use --ignore-key to restore anyway)")
		}
	}
	if err := extractAttachments(ctx, a, stage, &o); err != nil {
		return nil, err
	}
	damaged, err := extractRepos(ctx, a, stage, &o)
	if err != nil {
		return nil, err
	}

	var st *store.Store
	if dbInStage {
		if st, err = schema.OpenForRestore(ctx, dbTarget, version); err != nil {
			return nil, err
		}
		o.say("loading %d tables", len(m.Tables))
		err := loadDatabase(ctx, a, st, o.Now())
		st.Close()
		if err != nil {
			return nil, err
		}
	} else if st, err = schema.OpenForRestore(ctx, dbTarget, version); err != nil {
		return nil, err
	} else {
		defer st.Close()
	}

	moved = true // from here a failure leaves the marker
	if err := moveUp(stage, final); err != nil {
		return nil, fmt.Errorf("%w (%s keeps its %s marker)", err, final, RestoringMarker)
	}
	if o.afterRename != nil {
		if err := o.afterRename(); err != nil {
			return nil, err
		}
	}
	if !dbInStage {
		o.say("loading %d tables", len(m.Tables))
		if err := loadDatabase(ctx, a, st, o.Now()); err != nil {
			return nil, fmt.Errorf("%w (the directory %s keeps its %s marker: a server will not start on it; remove it and make the database empty to try again)", err, final, RestoringMarker)
		}
	}
	// The marker goes once everything is on the disk: a power cut could otherwise leave a
	// directory of empty files that a server would start on.
	if !dbInStage {
		if err := st.Close(); err != nil {
			return nil, fmt.Errorf("%w (%s keeps its %s marker)", err, final, RestoringMarker)
		}
		if st.Dialect() == store.SQLite {
			syncDir(filepath.Dir(dbTarget))
		}
	}
	flush := o.flush
	if flush == nil {
		flush = flushAll
	}
	if err := flush(root); err != nil {
		return nil, fmt.Errorf("the restored files could not be put on the disk: %w (%s keeps its %s marker: remove it and restore again)", err, final, RestoringMarker)
	}
	if err := os.Remove(marker); err != nil {
		return nil, err
	}
	syncDir(final)
	if o.Warn != nil {
		for _, r := range damaged {
			fmt.Fprintln(o.Warn, "damaged: "+r.problem())
		}
	}
	if version != schema.Version() {
		o.say("the database was of schema %d and was upgraded to %d", version, schema.Version())
	}
	o.say("restored %d spaces, %d from the recycle bin, %d evicted, and %d attachments, into %s", m.Totals.Spaces, m.Totals.Recycled, m.Totals.Evicted, m.Attachments.Files, final)
	if n := m.Attachments.InBucket; n > 0 {
		o.say("note: %d attachments are in the site's bucket and were not in the backup: the restored site reads them there", n)
	}
	if n := len(m.Uncommitted); n > 0 {
		o.say("note: %d spaces had changes that were not yet committed when the backup was made, and come back without them: %s", n, strings.Join(m.Uncommitted, ", "))
	}
	o.say("notice: %s", HoldNotice)
	return m, nil
}

// HoldNotice is printed when a site was restored.
const HoldNotice = "The restored server sends and publishes nothing by itself until an administrator lets it go: see what waits with 'petalbook backup held', let it go with 'petalbook backup release'. What was changed after the backup was made is gone: accounts that were deleted, sessions and tokens that were ended, people who were blocked and reports that were handled since then are as they were, and have to be done again."

// checkEnvKey checks, before any work, that a key that lives in the environment is
// there and is the one the backup was made with.
func checkEnvKey(m *Manifest, ignore bool) error {
	if m.Key.Source != secret.SourceEnv || ignore {
		return nil
	}
	fp, source, err := secret.Fingerprint("")
	if err != nil || source != secret.SourceEnv {
		return fmt.Errorf("the backup was made with a key from %s, which is not in the backup: set it to the same value (use --ignore-key to restore without it)", secret.EnvKey)
	}
	if fp != m.Key.Fingerprint {
		return fmt.Errorf("%s is not the key the backup was made with (use --ignore-key to restore anyway)", secret.EnvKey)
	}
	return nil
}

// checkEmptyDir accepts a directory that does not exist or holds nothing (lost+found
// aside).
func checkEmptyDir(dir string) error {
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() != "lost+found" {
			return fmt.Errorf("%s is not empty: restore into a new directory", dir)
		}
	}
	return nil
}

// moveUp moves what was built in stage up into final, which holds the lock file
// and the marker (left where they are), and removes stage.
func moveUp(stage, final string) error {
	ents, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() == RestoringMarker || e.Name() == datalock.FileName {
			continue
		}
		if err := os.Rename(filepath.Join(stage, e.Name()), filepath.Join(final, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(stage)
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// safeRel reports whether a name from a backup is a clean relative path.
func safeRel(rel string) bool {
	if rel == "" || path.IsAbs(rel) || path.Clean(rel) != rel {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." || part == "" || part == "." {
			return false
		}
	}
	return !strings.ContainsAny(rel, "\\\x00")
}

// extractFiles writes the plain files, and the indexes of evicted spaces and items.
func extractFiles(ctx context.Context, a *archive, stage string, o *RestoreOptions) error {
	o.say("restoring files")
	for _, e := range a.m.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		var dest string
		switch {
		case strings.HasPrefix(e.Name, "files/"):
			rel := strings.TrimPrefix(e.Name, "files/")
			if !safeRel(rel) || !fileRoots[strings.SplitN(rel, "/", 2)[0]] {
				return invalid("an entry %q is not a place a file may be restored to", e.Name)
			}
			dest = filepath.Join(stage, filepath.FromSlash(rel))
		case strings.HasPrefix(e.Name, "spaces/") && strings.HasSuffix(e.Name, "/index.db"):
			id := strings.TrimSuffix(strings.TrimPrefix(e.Name, "spaces/"), "/index.db")
			if !safeID.MatchString(id) {
				return invalid("an entry %q has no usable space id", e.Name)
			}
			dest = filepath.Join(stage, "cache", id, "index.db")
		case strings.HasPrefix(e.Name, "recycle/") && strings.HasSuffix(e.Name, "/index.db"):
			id := strings.TrimSuffix(strings.TrimPrefix(e.Name, "recycle/"), "/index.db")
			if !safeID.MatchString(id) {
				return invalid("an entry %q has no usable item id", e.Name)
			}
			dest = filepath.Join(stage, "recycle", id, "cache", "index.db")
		default:
			continue
		}
		rc, err := a.open(e.Name)
		if err != nil {
			return err
		}
		mode := fs.FileMode(e.Mode).Perm() & 0o700 // owner bits only, at least read and write
		mode |= 0o600
		err = writeFileFrom(dest, rc, mode)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// extractRepos rebuilds every repository of the backup, and returns those that are damaged.
func extractRepos(ctx context.Context, a *archive, stage string, o *RestoreOptions) (found []*RepoInfo, err error) {
	repos := append([]*RepoInfo(nil), a.m.Repos...)
	sort.Slice(repos, func(i, j int) bool { return repos[i].Prefix < repos[j].Prefix })
	for i, r := range repos {
		if !safeID.MatchString(r.ID) {
			return nil, invalid("a repository with the id %q", r.ID)
		}
		var dir string
		switch r.Kind {
		case "clone":
			if !isTryPrefix(r.Prefix, "spaces/"+r.ID) {
				return nil, invalid("a repository %q for space %q", r.Prefix, r.ID)
			}
			dir = filepath.Join(stage, "spaces", r.ID)
		case "recycled":
			if !isTryPrefix(r.Prefix, "recycle/"+r.ID) {
				return nil, invalid("a repository %q for item %q", r.Prefix, r.ID)
			}
			dir = filepath.Join(stage, "recycle", r.ID, "space")
		default:
			return nil, invalid("a repository of kind %q", r.Kind)
		}
		o.say("restoring %s (%d of %d)", r.Prefix, i+1, len(repos))
		err := restoreRepo(ctx, dir, r, a.repoSource(r.Prefix), o.NoFsck)
		var bad *damagedRepo
		if errors.As(err, &bad) {
			// Told at the end, with what create had found.
			if r.Damaged != "" {
				r.Damaged += "; "
			}
			r.Damaged += "restored as far as it goes: " + bad.what
			found = append(found, r)
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Prefix, err)
		}
	}
	// An item is brought back with every directory its row names.
	for _, id := range a.m.RecycleCaches {
		if !safeID.MatchString(id) {
			return nil, invalid("a recycle item with the id %q", id)
		}
		if err := os.MkdirAll(filepath.Join(stage, "recycle", id, "cache"), 0o755); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// loadDatabase loads every table of the backup into st.
func loadDatabase(ctx context.Context, a *archive, st *store.Store, now time.Time) error {
	tables := make([]store.LoadTable, len(a.m.Tables))
	for i, t := range a.m.Tables {
		tables[i] = store.LoadTable{Name: t.Name, Columns: t.Columns, Rows: t.Rows}
	}
	// When the backup was finished, by the clock of its machine: nothing in it is newer.
	made, err := time.Parse(time.RFC3339, a.m.Finished)
	if err != nil {
		return invalid("it does not say when it was made")
	}
	err = st.Load(ctx, a.m.Baseline, tables, func(table string) (io.ReadCloser, error) {
		return a.open("db/" + table + ".rows")
	}, made, now)
	if err != nil {
		return err
	}
	return store.HoldAnnouncements(ctx, st.Q(), now)
}
