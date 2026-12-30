package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

// The check of the attachments the server keeps on its own disk: every row that is
// live or removed has its file, and every file has a row. No attachment and no record
// is changed, and it may run beside the server: it takes no lock and looks a second
// time at what seems wrong. Rows and names of files are dealt with a few at a time,
// so it takes no more memory for more files. No output names a path of the server.

const (
	// checkPage is how many rows, or names of files, are dealt with at a time.
	checkPage = 500
	// exitFound is the exit status when the check found something.
	exitFound = 3
)

// What a finding says is wrong.
const (
	findingMissing    = "missing"
	findingSize       = "size"
	findingContents   = "contents"
	findingUnreadable = "unreadable"
	findingIrregular  = "irregular"
	findingUnknown    = "unknown"
)

// attachmentFinding is one thing that is wrong: with a row (it has a path) or with
// something in the folder that no row names (it has a name).
type attachmentFinding struct {
	Problem string `json:"problem"`
	Space   string `json:"space,omitempty"`
	Path    string `json:"path,omitempty"`
	Name    string `json:"name,omitempty"`
	Object  string `json:"object,omitempty"`
	State   string `json:"state,omitempty"`
	// Bytes is what the row says, or what an unknown file has; Found what the file of a row has.
	Bytes *int64 `json:"bytes,omitempty"`
	Found *int64 `json:"found,omitempty"`
	// SHA256 is the one of the file, Expected the one of the row.
	SHA256   string `json:"sha256,omitempty"`
	Expected string `json:"expected,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func (f attachmentFinding) String() string {
	var at []string
	if f.Space != "" {
		space := f.Space
		if !page.ValidID(space) {
			space = fmt.Sprintf("%q", space)
		}
		at = append(at, "space "+space)
	}
	switch {
	case f.Path != "":
		at = append(at, fmt.Sprintf("path %q", f.Path))
	case f.Name != "":
		at = append(at, fmt.Sprintf("%q", f.Name))
	}
	where := strings.Join(at, ", ")
	if f.State == store.AttachmentRemoved {
		where += " (removed)"
	}
	switch f.Problem {
	case findingSize:
		return fmt.Sprintf("wrong size: %s: %d bytes, not %d", where, *f.Found, *f.Bytes)
	case findingContents:
		return fmt.Sprintf("wrong contents: %s: SHA-256 %s, not %s", where, f.SHA256, f.Expected)
	case findingUnreadable:
		return fmt.Sprintf("cannot be read: %s: %s", where, f.Reason)
	case findingIrregular:
		if f.Path == "" && f.Name == "" {
			return "not a folder: " + where
		}
		return "not a plain file: " + where
	case findingUnknown:
		if f.Bytes == nil {
			return "unknown folder: " + where
		}
		return fmt.Sprintf("unknown file: %s: %d bytes, SHA-256 %s", where, *f.Bytes, f.SHA256)
	}
	return f.Problem + ": " + where
}

// attachmentTotals is what was looked at: the rows and their bytes, the entries of the
// folders, and how many findings there are.
type attachmentTotals struct{ files, bytes, onDisk, found int64 }

type attachmentCheck struct {
	data, database, space string
	read                  bool
	found                 func(attachmentFinding) error
	// pageSize is checkPage when 0; tests make it small.
	pageSize int
	// step, for tests, is called before a second look at a row ("row") or a file
	// ("file"), and after each page ("batch").
	step func(at, object string)

	q    store.Q
	st   *attachstore.Store
	buf  []byte
	sums attachmentTotals
	// unread counts the folders of spaces that could not be read.
	unread int
}

func (c *attachmentCheck) at(at, object string) {
	if c.step != nil {
		c.step(at, object)
	}
}

func (c *attachmentCheck) report(f attachmentFinding) error {
	c.sums.found++
	return c.found(f)
}

// run checks. An error means that it could not look, all of it or the rest of it.
func (c *attachmentCheck) run(ctx context.Context) (attachmentTotals, error) {
	c.sums, c.unread = attachmentTotals{}, 0
	if c.pageSize == 0 {
		c.pageSize = checkPage
	}
	if c.space != "" && !page.ValidID(c.space) {
		return c.sums, fmt.Errorf("%q is no id of a space", c.space)
	}
	target := c.database
	if target == "" {
		target = filepath.Join(c.data, "petalbook.db")
	}
	// An error of the system names the file, so the database is looked for here.
	if !strings.HasPrefix(target, "postgres://") && !strings.HasPrefix(target, "postgresql://") {
		if _, err := os.Stat(target); err != nil {
			return c.sums, fmt.Errorf("state database: %w", err)
		}
	}
	// The snapshot makes neither a file nor a schema, and refuses another layout: what
	// Open would not.
	snap, err := store.OpenSnapshot(ctx, target)
	if err != nil {
		return c.sums, fmt.Errorf("state database: %w", err)
	}
	snap.Close()
	db, err := store.Open(ctx, target)
	if err != nil {
		return c.sums, fmt.Errorf("state database: %w", err)
	}
	defer db.Close()
	c.q = db.Q()
	dir := filepath.Join(c.data, "attachments")
	if err := c.knownSpace(ctx, dir); err != nil {
		return c.sums, err
	}
	id, err := c.storeID(ctx, dir)
	if err != nil || id == "" {
		return c.sums, err
	}
	c.st, err = attachstore.Open(dir, attachstore.Options{StoreID: id})
	if err != nil {
		return c.sums, fmt.Errorf("the folder of attachments cannot be looked into: %w", err)
	}
	if err := c.rows(ctx); err != nil {
		return c.sums, err
	}
	if err := c.files(ctx); err != nil {
		return c.sums, err
	}
	// A disk that went away meanwhile has not been looked at.
	if err := c.st.Check(); err != nil {
		return c.sums, err
	}
	if c.unread > 0 {
		return c.sums, fmt.Errorf("%d folders of spaces could not be read, so the check is not complete", c.unread)
	}
	return c.sums, nil
}

// clean is what err says without a path of the server.
func (c *attachmentCheck) clean(err error) string {
	msg := err.Error()
	var pe *fs.PathError
	if errors.As(err, &pe) {
		msg = strings.ReplaceAll(msg, pe.Error(), pe.Err.Error())
	}
	// The errors of the folder put the path after what they say.
	for _, known := range []error{attachstore.ErrNotMounted, attachstore.ErrNoID, attachstore.ErrOtherID} {
		if errors.Is(err, known) {
			if i := strings.Index(msg, known.Error()); i >= 0 {
				return msg[:i+len(known.Error())]
			}
		}
	}
	if errors.Is(err, attachstore.ErrNotRegular) {
		if i := strings.Index(msg, attachstore.ErrNotRegular.Error()); i >= 0 {
			msg = msg[:i+len(attachstore.ErrNotRegular.Error())]
		}
	}
	if abs, aerr := filepath.Abs(c.data); aerr == nil {
		msg = strings.ReplaceAll(msg, abs, "DATA")
	}
	// Whatever else looks like one, such as a socket of the database.
	return absolutePath.ReplaceAllString(msg, "${1}<path>")
}

var absolutePath = regexp.MustCompile(`(^|[\s"'(=\[])/[^\s"':)\]]+`)

// knownSpace refuses an id that nothing knows, so that a typo does not pass for a
// space with nothing wrong.
func (c *attachmentCheck) knownSpace(ctx context.Context, dir string) error {
	if c.space == "" {
		return nil
	}
	_, err := store.SpaceAttachments(ctx, c.q, c.space)
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// One that is in the recycle bin or purged has no row of its own.
	var n int
	if err := c.q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM attachments WHERE space_id = ? LIMIT 1) a`, c.space).Scan(&n); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, c.space)); n == 0 && err != nil {
		return fmt.Errorf("no space %s is in use, and no attachment of it is known", c.space)
	}
	return nil
}

// storeID is the id the database names for the folder, "" when there is none and
// nothing that would need one.
func (c *attachmentCheck) storeID(ctx context.Context, dir string) (string, error) {
	id, err := store.AttachmentStoreID(ctx, c.q)
	if !errors.Is(err, store.ErrNotFound) {
		return id, err
	}
	rows, err := store.AnyOnDisk(ctx, c.q)
	if err != nil {
		return "", err
	}
	folders, err := hasFolders(dir)
	if err != nil {
		return "", err
	}
	if !rows && !folders {
		return "", nil
	}
	// The first upload may have come in between.
	id, err = store.AttachmentStoreID(ctx, c.q)
	if errors.Is(err, store.ErrNotFound) {
		return "", errors.New("the database names no folder of attachments, yet its rows or DATA/attachments hold some: is it the database of this data directory?")
	}
	return id, err
}

// hasFolders says whether dir has a folder in it, as of a space.
func hasFolders(dir string) (bool, error) {
	d, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(checkPage)
		for _, e := range entries {
			if e.IsDir() && page.ValidID(e.Name()) {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// --- every row has its file -------------------------------------------------------------

type checkRow struct {
	object, space, path, state, sha256 string
	bytes                              int64
}

const checkCols = `SELECT object_id, space_id, path, state, sha256, bytes FROM attachments WHERE place = 'disk' AND `

func (c *attachmentCheck) rows(ctx context.Context) error {
	if c.space == "" {
		return c.pages(ctx, func(last checkRow) (string, []any) {
			return checkCols + `state IN ('live', 'removed') AND object_id > ? ORDER BY object_id LIMIT ?`, []any{last.object, c.pageSize}
		})
	}
	// One space is read by the indexes of its live and its removed files.
	if err := c.pages(ctx, func(last checkRow) (string, []any) {
		return checkCols + `space_id = ? AND state = 'live' AND path > ? ORDER BY path LIMIT ?`, []any{c.space, last.path, c.pageSize}
	}); err != nil {
		return err
	}
	// The removed ones are read in one pass: their index does not give an order to page by
	// (many are removed at one moment), and each page would sort all of them again. So a
	// query is open while their files are looked at, for this one space.
	n := 0
	return c.query(ctx, checkCols+`space_id = ? AND state = 'removed'`, []any{c.space}, func(rows *sql.Rows) error {
		r, err := scanCheckRow(rows)
		if err != nil {
			return err
		}
		if n++; n%c.pageSize == 0 {
			c.at("batch", "")
		}
		return c.row(ctx, r)
	})
}

func scanCheckRow(rows *sql.Rows) (r checkRow, err error) {
	err = rows.Scan(&r.object, &r.space, &r.path, &r.state, &r.sha256, &r.bytes)
	return r, err
}

// pages checks the rows a query gives, page after page: next makes the query from the
// last row of the page before. No query is open while files are read.
func (c *attachmentCheck) pages(ctx context.Context, next func(last checkRow) (string, []any)) error {
	var last checkRow
	list := make([]checkRow, 0, c.pageSize)
	for {
		list = list[:0]
		stmt, args := next(last)
		if err := c.query(ctx, stmt, args, func(rows *sql.Rows) error {
			r, err := scanCheckRow(rows)
			list = append(list, r)
			return err
		}); err != nil {
			return err
		}
		for _, r := range list {
			if err := c.row(ctx, r); err != nil {
				return err
			}
		}
		if len(list) < c.pageSize {
			return nil
		}
		last = list[len(list)-1]
		c.at("batch", "")
	}
}

func (c *attachmentCheck) query(ctx context.Context, stmt string, args []any, scan func(*sql.Rows) error) error {
	rows, err := c.q.Query(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c *attachmentCheck) row(ctx context.Context, r checkRow) error {
	c.sums.files++
	c.sums.bytes += r.bytes
	f, err := c.examine(ctx, r)
	if err != nil || f == nil {
		return err
	}
	c.at("row", r.object)
	if f, err = c.examine(ctx, r); err != nil || f == nil {
		return err
	}
	// A file is deleted only after its row has left these states, and none comes back:
	// a row that is still in one now had no right to lack its file a moment ago.
	err = c.q.QueryRow(ctx, `SELECT state FROM attachments WHERE object_id = ?`, r.object).Scan(&f.State)
	if errors.Is(err, sql.ErrNoRows) || err == nil && f.State != store.AttachmentLive && f.State != store.AttachmentRemoved {
		return nil
	}
	if err != nil {
		return err
	}
	return c.report(*f)
}

// examine looks at the file of a row: nil when it is as the row says.
func (c *attachmentCheck) examine(ctx context.Context, r checkRow) (*attachmentFinding, error) {
	found := func(problem string) *attachmentFinding {
		return &attachmentFinding{Problem: problem, Space: r.space, Path: r.path, Object: r.object, Bytes: &r.bytes}
	}
	unreadable := func(err error) *attachmentFinding {
		f := found(findingUnreadable)
		f.Reason = c.clean(err)
		return f
	}
	file, fi, err := c.st.Open(r.space, r.object)
	switch {
	case errors.Is(err, attachstore.ErrWrongStore):
		return nil, err
	case errors.Is(err, fs.ErrNotExist):
		return found(findingMissing), nil
	case errors.Is(err, attachstore.ErrNotRegular):
		return found(findingIrregular), nil
	case err != nil:
		return unreadable(err), nil
	}
	defer file.Close()
	if size := fi.Size(); size != r.bytes {
		f := found(findingSize)
		f.Found = &size
		return f, nil
	}
	if !c.read {
		return nil, nil
	}
	sum, _, err := c.hash(ctx, file)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return unreadable(err), nil
	case sum != r.sha256:
		f := found(findingContents)
		f.SHA256, f.Expected = sum, r.sha256
		return f, nil
	}
	return nil, nil
}

// hash is the SHA-256 and the size of what r has, read with one buffer.
func (c *attachmentCheck) hash(ctx context.Context, r io.Reader) (string, int64, error) {
	if c.buf == nil {
		c.buf = make([]byte, 256<<10)
	}
	h, size := sha256.New(), int64(0)
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		n, err := r.Read(c.buf)
		h.Write(c.buf[:n])
		size += int64(n)
		if errors.Is(err, io.EOF) {
			return hex.EncodeToString(h.Sum(nil)), size, nil
		}
		if err != nil {
			return "", 0, err
		}
	}
}

// --- every file has a row ---------------------------------------------------------------

func (c *attachmentCheck) files(ctx context.Context) error {
	batch := make([]attachstore.Entry, 0, c.pageSize)
	flush := func() error {
		err := c.entries(ctx, batch)
		batch = batch[:0]
		c.at("batch", "")
		return err
	}
	take := func(e attachstore.Entry) error {
		c.sums.onDisk++
		batch = append(batch, e)
		if len(batch) < c.pageSize {
			return nil
		}
		return flush()
	}
	var err error
	if c.space != "" {
		err = c.folder(ctx, c.space, take)
	} else {
		err = c.folders(ctx, take)
	}
	if err != nil {
		return err
	}
	return flush()
}

// folders goes through the folder of the attachments itself, one space's folder after
// the other, so that one that cannot be read does not end the walk.
func (c *attachmentCheck) folders(ctx context.Context, take func(attachstore.Entry) error) error {
	d, err := os.Open(filepath.Join(c.data, "attachments"))
	if err != nil {
		return fmt.Errorf("reading the folder of attachments: %w", err)
	}
	defer d.Close()
	for {
		list, err := d.ReadDir(c.pageSize)
		for _, e := range list {
			switch {
			case page.ValidID(e.Name()):
				if ferr := c.folder(ctx, e.Name(), take); ferr != nil {
					return ferr
				}
			case !storesOwn(e):
				if ferr := take(attachstore.Entry{Space: e.Name()}); ferr != nil {
					return ferr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("reading the folder of attachments: %w", err)
		}
	}
}

// storesOwn says whether e, beside the folders of the spaces, is the store's: what
// attachstore.List passes over.
func storesOwn(e fs.DirEntry) bool {
	switch name := e.Name(); name {
	case "store-id", "deletes.lock", "deletes.next":
		return true
	case "lost+found":
		return e.IsDir()
	default:
		left, _ := filepath.Match("store-id.*.tmp", name)
		return left
	}
}

// folder lists the folder of one space. What is wrong with that one folder is reported.
func (c *attachmentCheck) folder(ctx context.Context, space string, take func(attachstore.Entry) error) error {
	var failed error
	err := c.st.ListSpace(ctx, space, func(e attachstore.Entry) error {
		failed = take(e)
		return failed
	})
	switch {
	case failed != nil:
		return failed
	case err == nil || ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, attachstore.ErrWrongStore):
		return err
	case errors.Is(err, attachstore.ErrNotRegular):
		return c.report(attachmentFinding{Problem: findingIrregular, Space: space})
	case errors.Is(err, fs.ErrNotExist):
		return nil // a purged space's, removed meanwhile
	}
	c.unread++
	return c.report(attachmentFinding{Problem: findingUnreadable, Space: space, Reason: c.clean(err)})
}

// entries reports those of the batch that no row names.
func (c *attachmentCheck) entries(ctx context.Context, batch []attachstore.Entry) error {
	objects := make([]string, 0, len(batch))
	for _, e := range batch {
		if attachstore.ValidObjectID(e.Name) {
			objects = append(objects, e.Name)
		}
	}
	known, err := c.spacesOf(ctx, objects)
	if err != nil {
		return err
	}
	for _, e := range batch {
		if e.Name != "" && known[e.Name] == e.Space {
			continue
		}
		c.at("file", e.Name)
		if attachstore.ValidObjectID(e.Name) {
			// The row is there before the file and goes after it: a file that is
			// there after this and had no row has none.
			again, err := c.spacesOf(ctx, []string{e.Name})
			if err != nil {
				return err
			}
			if again[e.Name] == e.Space {
				continue
			}
		}
		f, err := c.stray(ctx, e)
		if err != nil {
			return err
		}
		if f == nil {
			continue
		}
		if err := c.report(*f); err != nil {
			return err
		}
	}
	return nil
}

// spacesOf is the space of the row of each of these objects that has one.
func (c *attachmentCheck) spacesOf(ctx context.Context, objects []string) (map[string]string, error) {
	out := make(map[string]string, len(objects))
	if len(objects) == 0 {
		return out, nil
	}
	args := make([]any, len(objects))
	for i, o := range objects {
		args[i] = o
	}
	stmt := `SELECT object_id, space_id FROM attachments WHERE place = 'disk' AND object_id IN (?` + strings.Repeat(", ?", len(objects)-1) + `)`
	err := c.query(ctx, stmt, args, func(rows *sql.Rows) error {
		var object, space string
		err := rows.Scan(&object, &space)
		out[object] = space
		return err
	})
	return out, err
}

// stray describes something in the folder that no row names, nil when it has gone. An
// entry without a name is beside the folders of the spaces.
func (c *attachmentCheck) stray(ctx context.Context, e attachstore.Entry) (*attachmentFinding, error) {
	f := &attachmentFinding{Problem: findingUnknown, Space: e.Space, Name: e.Name}
	name := filepath.Join(c.data, "attachments", e.Space, e.Name)
	if e.Name == "" {
		f.Space, f.Name = "", e.Space
	}
	fi, err := os.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		f.Problem, f.Reason = findingUnreadable, c.clean(err)
		return f, nil
	case fi.IsDir() && e.Name == "":
		return f, nil
	case !fi.Mode().IsRegular():
		f.Problem = findingIrregular
		return f, nil
	}
	file, err := os.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		defer file.Close()
		var size int64
		f.SHA256, size, err = c.hash(ctx, file)
		f.Bytes = &size
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		f.Problem, f.Reason = findingUnreadable, c.clean(err)
	}
	return f, nil
}

// --- the command ------------------------------------------------------------------------

func newAttachments() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attachments",
		Short: "Look after the attachments kept on the server's disk",
	}
	cmd.AddCommand(newAttachmentsCheck())
	return cmd
}

func newAttachmentsCheck() *cobra.Command {
	var (
		c      attachmentCheck
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "check --data DIR",
		Short: "Compare the attachments on the server's disk with the database",
		Long: `Check the attachments kept on the server's disk (DIR/attachments): every
attachment the database names, a removed one that can still be brought back too,
has its file with the right size, and every file there is one the database names.
--read also reads each file and compares its SHA-256. A file nobody knows is named
with its SHA-256. Attachments kept in a repository or a bucket are not looked at.

No attachment and no record is changed, and it works while the server runs: what
looks wrong is looked at a second time before it is said.

Exit status 0 means that nothing is wrong, 3 that something was found, 1 that it
could not look (no database, a disk that is not mounted, another database's folder),
or not at everything: a folder of a space that cannot be read is named, the others
are checked, and the status is 1. With --json the object is printed then too, with
"error".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd)
			defer stop()
			out := &checkOutput{w: cmd.OutOrStdout(), json: asJSON}
			c.found = out.finding
			sums, err := c.run(ctx)
			var said string
			if err != nil {
				said = c.clean(err)
			}
			if werr := out.end(sums, said); err == nil {
				err = werr
			}
			switch {
			case err != nil:
				return errors.New(c.clean(err))
			case sums.found > 0:
				return exitError{exitFound}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&c.data, "data", "", "the data directory of the server (required)")
	cmd.Flags().StringVar(&c.database, "database", "", "state database, if not DATA/petalbook.db: a SQLite path or a postgres:// URL")
	cmd.Flags().StringVar(&c.space, "space", "", "only the attachments of the space with this id")
	cmd.Flags().BoolVar(&c.read, "read", false, "also read every file and compare its SHA-256")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one JSON object")
	cmd.MarkFlagRequired("data")
	return cmd
}

// checkOutput prints each finding as it comes. With json the object is opened by the
// first one and closed at the end, with what was looked at and why it stopped.
type checkOutput struct {
	w      io.Writer
	json   bool
	opened bool
}

func (o *checkOutput) finding(f attachmentFinding) error {
	if !o.json {
		_, err := fmt.Fprintln(o.w, f)
		return err
	}
	b, err := printable(f)
	if err != nil {
		return err
	}
	sep := ",\n"
	if !o.opened {
		o.opened, sep = true, "{\"findings\":[\n"
	}
	_, err = fmt.Fprintf(o.w, "%s%s", sep, b)
	return err
}

// printable is v as JSON with the control characters JSON leaves as they are escaped,
// so that none reaches a terminal.
func printable(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for _, r := range string(b) {
		if unicode.IsControl(r) {
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	return out.Bytes(), nil
}

// end prints the totals. As text a check that could not look says nothing here.
func (o *checkOutput) end(sums attachmentTotals, failed string) error {
	if failed != "" && !o.json {
		return nil
	}
	if !o.json {
		verdict := "nothing is wrong"
		if sums.found > 0 {
			verdict = fmt.Sprintf("%d findings", sums.found)
		}
		_, err := fmt.Fprintf(o.w, "checked %d attachments (%d bytes) and %d files on the disk: %s\n", sums.files, sums.bytes, sums.onDisk, verdict)
		return err
	}
	tail := struct {
		Files  int64  `json:"files"`
		Bytes  int64  `json:"bytes"`
		OnDisk int64  `json:"onDisk"`
		Found  int64  `json:"found"`
		Error  string `json:"error,omitempty"`
	}{sums.files, sums.bytes, sums.onDisk, sums.found, failed}
	b, err := printable(tail)
	if err != nil {
		return err
	}
	head := "\n],"
	if !o.opened {
		head = "{\"findings\":[],"
	}
	_, err = fmt.Fprintf(o.w, "%s%s\n", head, b[1:])
	return err
}
