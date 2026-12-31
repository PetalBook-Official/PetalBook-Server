package backup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/store"
)

// The attachments the server keeps on its own disk (internal/attachstore): the file of
// every row of the snapshot that is live, or removed and still to be brought back. Rows
// that are being written or deleted come along without a file, and those in the site's
// bucket have theirs there.
//
// A space's files are one entry, attachments/<space>, stored without compression: for
// each file the 16 bytes of its object id, its contents in chunks (a uvarint length, then
// that many bytes) and the length 0. Objects that share a file on the disk (the same
// contents in one space) have the contents once: in place of its own each further one has
// the length sameAs and the 16 bytes of the id of one before it in the entry, whose
// contents are what its row says. One entry per file would cost a few hundred bytes of
// memory for each, in the list at the end of a ZIP and in the manifest, for whoever
// writes or reads it. What each file has to be is in its row, so nothing is said twice.

const (
	// attachmentsDir is the folder in the data directory, and the entries' prefix.
	attachmentsDir = "attachments"
	// attachmentChunk is the longest chunk.
	attachmentChunk = copyBufSize
	// sameAs, in place of the first chunk's length, says that the contents are another
	// file's; no chunk is that long.
	sameAs = attachmentChunk + 1
	// sharedAtOnce is how many files with the same contents are remembered for those that
	// share one: there are more when a file has all the links it may.
	sharedAtOnce = 16
	// maxNamed is how many files that are missing or different are named; a disk that is
	// not mounted has all of them.
	maxNamed = 100
	// restFiles is after how many files the copy rests: a rest after each small one would
	// be too short to be taken.
	restFiles = 64
	// deletesTurn is how long the lock for deletes is left free before a backup takes it
	// (shareDeletes): several times what a delete that waits needs to notice.
	deletesTurn = 300 * time.Millisecond
)

// AttachmentInfo is what the manifest records of the attachments.
type AttachmentInfo struct {
	Files int   `json:"files"` // in the backup
	Bytes int64 `json:"bytes"`
	// Missing are those a row names that are not in the backup, Different those that are
	// in it as they were found, which is not what their row says.
	Missing   int `json:"missing,omitempty"`
	Different int `json:"different,omitempty"`
	// InBucket are those in the site's bucket, which a backup does not hold.
	InBucket int64 `json:"in_bucket,omitempty"`
}

// attachment is a file as its row has it; there may be very many.
type attachment struct {
	object [16]byte
	sum    [sha256.Size]byte // all zero where the row has none
	size   int64
	space  string // shared by the files of a space
}

// newAttachment reads the values of a row; ok is false for an object id that is none.
func newAttachment(object, space string, size int64, sum string) (f attachment, ok bool) {
	f.space, f.size = space, size
	if len(sum) == hex.EncodedLen(len(f.sum)) {
		if _, err := hex.Decode(f.sum[:], []byte(sum)); err != nil {
			f.sum = [sha256.Size]byte{}
		}
	}
	if !attachstore.ValidObjectID(object) {
		return f, false
	}
	hex.Decode(f.object[:], []byte(object))
	return f, true
}

// --- create ------------------------------------------------------------------------------

// attachmentSource is where Create takes the files from.
type attachmentSource struct {
	id      string             // of the folder, as the database says it; "" for none
	st      *attachstore.Store // nil when the folder cannot be used
	why     error              // then the reason
	release func()             // gives the lock for deletes back; more than once is allowed
}

// openSnapshot takes the snapshot of the database with the deletes of attachment files
// held off, from before it on: whatever its rows name stays until the caller releases
// the source. The id of the folder is in the database, so it is read before; a site
// whose first attachment came in between is begun again.
func (b *builder) openSnapshot(ctx context.Context) (*store.Snapshot, *attachmentSource, error) {
	id, err := b.storeID(ctx)
	if err != nil {
		return nil, nil, err
	}
	for {
		src, err := b.holdDeletes(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		snap, err := store.OpenSnapshot(ctx, b.db)
		if err != nil {
			src.release()
			return nil, nil, err
		}
		now, err := snapStoreID(ctx, snap)
		if err == nil && now == id {
			return snap, src, nil
		}
		snap.Close()
		src.release()
		if err != nil {
			return nil, nil, err
		}
		id = now
	}
}

func (b *builder) storeID(ctx context.Context) (string, error) {
	snap, err := store.OpenSnapshot(ctx, b.db)
	if err != nil {
		return "", err
	}
	defer snap.Close()
	return snapStoreID(ctx, snap)
}

func snapStoreID(ctx context.Context, snap *store.Snapshot) (id string, err error) {
	err = queryStrings(ctx, snap, `SELECT store_id FROM attachment_store WHERE id = 1`, 1, func(v []string) { id = v[0] })
	return id, err
}

// holdDeletes opens the folder with this id and takes the lock for deletes. A folder that
// cannot be used does not stop the backup of the rest: its files are reported when their
// turn comes. Nor does a lock that cannot be had (a file system without locks): a file
// that is deleted meanwhile is then reported as missing.
func (b *builder) holdDeletes(ctx context.Context, id string) (*attachmentSource, error) {
	src := &attachmentSource{id: id, release: func() {}}
	if id == "" {
		src.why = errors.New("the database names no folder for them")
		return src, nil
	}
	if src.st, src.why = attachstore.Open(filepath.Join(b.o.Data, attachmentsDir), attachstore.Options{StoreID: id}); src.why != nil {
		src.st = nil
		return src, nil
	}
	b.prog.set("waiting for deletes of attachments, or another backup, to end", 0)
	lock, err := shareDeletes(ctx, src.st)
	switch {
	case ctx.Err() != nil:
		if err == nil {
			lock.Release()
		}
		return nil, ctx.Err()
	case err != nil:
		b.m.Warnings = append(b.m.Warnings, "deletes of attachments could not be held off while the backup was made: "+reason(err))
	default:
		src.release = func() { lock.Release() }
	}
	b.prog.set("database", 0)
	return src, nil
}

// shareDeletes takes the lock for deletes as backups share it, and lets a delete that
// waits go first. Backups that overlap would otherwise hold it between them for ever, and
// one that follows another at once would often be faster than the delete. So a backup
// waits until nobody holds the lock (it takes it alone, for a moment), leaves it free for
// deletesTurn, and only then shares it. Every backup that shares the lock has seen it free
// shortly before, so none joins one that is well under way: the lock is free for that
// long between any two rounds of backups, and a delete that waits asks for it several
// times in it.
func shareDeletes(ctx context.Context, st *attachstore.Store) (*attachstore.Lock, error) {
	free, err := st.LockDeletes(ctx)
	if err != nil {
		return nil, err
	}
	if err := free.Release(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(deletesTurn):
	}
	return st.ShareDeletes(ctx)
}

// listAttachments reads which files the backup has to hold, by space.
func (b *builder) listAttachments(ctx context.Context, snap *store.Snapshot, f *dbFacts) error {
	rows, err := snap.Rows(ctx, `SELECT object_id, space_id, bytes, sha256 FROM attachments WHERE place = 'disk' AND (state IN ('live', 'removed')
		OR state = 'deleting' AND EXISTS (SELECT 1 FROM missing_attachments m WHERE m.space_id = attachments.space_id AND m.blob_id = attachments.blob_id)) ORDER BY space_id, object_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	space := ""
	for rows.Next() {
		var object, in, sum string
		var size int64
		if err := rows.Scan(&object, &in, &size, &sum); err != nil {
			return err
		}
		if in != space {
			space = in
		}
		a, ok := newAttachment(object, space, size, sum)
		if !ok {
			b.m.Attachments.Missing++
			b.warn("attachment %q of space %s has no usable name", object, space)
			continue
		}
		f.attachments = append(f.attachments, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return queryStrings(ctx, snap, `SELECT COUNT(*) FROM attachments WHERE place = 'bucket' AND state IN ('live', 'removed')`, 1, func(v []string) {
		fmt.Sscan(v[0], &b.m.Attachments.InBucket)
	})
}

// lostFile is a file that is missing or different, and why.
type lostFile struct {
	attachment
	why string
}

// copyAttachments copies the files. One that is missing, or is not what its row says, is
// recorded and does not stop the others.
func (b *builder) copyAttachments(ctx context.Context, src *attachmentSource, files []attachment) error {
	info := &b.m.Attachments
	if n := info.InBucket; n > 0 {
		b.note("%d attachments are in the site's bucket: the backup has their names and not the files", n)
	}
	if len(files) == 0 {
		return nil
	}
	b.prog.set("attachments", len(files))
	if src.st == nil {
		info.Missing += len(files)
		b.warn("attachments: %d files are not in the backup: %s", len(files), reason(src.why))
		return nil
	}
	// The lock is held meanwhile, so the copy rests in proportion to its work and not
	// longer because the machine is busy.
	cp := newCopier(ctx, nil)
	cp.sink = b.copier.sink
	if b.copier.pacer != nil {
		cp.pacer = &lowprio.Pacer{Busy: func() bool { return false }}
	}
	var lost []lostFile
	n := 0
	tell := func(f attachment, count *int, why string) {
		*count++
		if n++; n <= maxNamed {
			lost = append(lost, lostFile{f, why})
		}
	}
	for len(files) > 0 {
		space := files[0].space
		end := slices.IndexFunc(files, func(f attachment) bool { return f.space != space })
		if end < 0 {
			end = len(files)
		}
		if page.ValidID(space) {
			if err := b.z.put(attachmentsDir+"/"+space, methodStore, 0o600, func(w io.Writer) error {
				return b.copySpaceAttachments(cp, w, src.st, files[:end], tell)
			}); err != nil {
				return err
			}
		} else {
			for _, f := range files[:end] {
				tell(f, &info.Missing, "is of a space whose id is none")
			}
		}
		files = files[end:]
	}
	if n > maxNamed {
		b.warn("attachments: %d files are missing or not what was stored; the first %d are named", n, maxNamed)
	}
	paths := b.attachmentPaths(ctx, lost)
	for _, l := range lost {
		b.warn("attachment %s of space %s %s", paths[l.object], l.space, l.why)
	}
	return ctx.Err()
}

func (b *builder) copySpaceAttachments(cp *copier, w io.Writer, st *attachstore.Store, files []attachment, tell func(attachment, *int, string)) error {
	info := &b.m.Attachments
	twins := withTwins(files)
	copied := map[[sha256.Size]byte][]sharedFile{} // whole, and with a twin
	for i, f := range files {
		if i%restFiles == restFiles-1 {
			if err := cp.rest(); err != nil {
				return err
			}
		}
		if err := cp.fatal(); err != nil {
			return err
		}
		b.prog.done.Add(1)
		in, fi, err := st.Open(f.space, hex.EncodeToString(f.object[:]))
		if err != nil {
			why := "cannot be read (" + reason(err) + ")"
			if errors.Is(err, fs.ErrNotExist) {
				why = "is not on disk"
			}
			tell(f, &info.Missing, why)
			continue
		}
		if _, err := w.Write(f.object[:]); err != nil {
			in.Close()
			return err
		}
		if at := slices.IndexFunc(copied[f.sum], func(c sharedFile) bool { return os.SameFile(c.fi, fi) }); at >= 0 && fi.Size() == f.size {
			in.Close()
			if _, err := w.Write(slices.Concat(sameHead, copied[f.sum][at].object[:])); err != nil {
				return err
			}
			info.Files++
			info.Bytes += f.size
			continue
		}
		out := &chunkWriter{w: w, h: sha256.New()}
		_, err = cp.copy(out, in)
		in.Close()
		if ferr := cp.fatal(); ferr != nil {
			return ferr
		}
		if _, werr := w.Write([]byte{0}); werr != nil {
			return werr
		}
		info.Files++
		info.Bytes += out.n
		switch {
		case out.is(f): // whole, whatever the reading ended with
			if twins[i] && len(copied[f.sum]) < sharedAtOnce {
				copied[f.sum] = append(copied[f.sum], sharedFile{f.object, fi})
			}
		case err != nil:
			tell(f, &info.Different, "could not be read to its end ("+reason(err)+")")
		case out.n != f.size:
			tell(f, &info.Different, fmt.Sprintf("has %d bytes and not the %d that were stored; the backup has it as it is", out.n, f.size))
		default:
			tell(f, &info.Different, "is not what was stored (another SHA-256); the backup has it as it is")
		}
	}
	return nil
}

// sharedFile is a file that was copied, for those that are the same one on the disk.
type sharedFile struct {
	object [16]byte
	fi     fs.FileInfo
}

// withTwins says which of the files have, by their rows, the contents of another of them.
func withTwins(files []attachment) []bool {
	by := make([]int32, len(files))
	for i := range by {
		by[i] = int32(i)
	}
	slices.SortFunc(by, func(a, b int32) int { return bytes.Compare(files[a].sum[:], files[b].sum[:]) })
	twins := make([]bool, len(files))
	for i := 1; i < len(by); i++ {
		if files[by[i]].sum == files[by[i-1]].sum {
			twins[by[i]], twins[by[i-1]] = true, true
		}
	}
	return twins
}

// attachmentPaths are the paths of these files, asked of the database now: the rows are
// still there, since nothing is deleted meanwhile. One that is not found is told by its id.
func (b *builder) attachmentPaths(ctx context.Context, files []lostFile) map[[16]byte]string {
	paths := map[[16]byte]string{}
	if len(files) == 0 {
		return paths
	}
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = hex.EncodeToString(f.object[:])
		paths[f.object] = ids[i]
	}
	if snap, err := store.OpenSnapshot(ctx, b.db); err == nil {
		defer snap.Close()
		// The ids are hex digits, so they go into the statement as they are.
		queryStrings(ctx, snap, `SELECT object_id, path FROM attachments WHERE object_id IN ('`+strings.Join(ids, `', '`)+`')`, 2, func(v []string) {
			if f, ok := newAttachment(v[0], "", 0, ""); ok {
				paths[f.object] = v[1]
			}
		})
	}
	return paths
}

// chunkWriter writes a file's contents as chunks, hashing them. The length 0 that ends
// them is the caller's to write.
type chunkWriter struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	done := 0
	for done < len(p) {
		part := p[done:min(len(p), done+attachmentChunk)]
		var head [binary.MaxVarintLen64]byte
		if _, err := c.w.Write(head[:binary.PutUvarint(head[:], uint64(len(part)))]); err != nil {
			return done, err
		}
		n, err := c.w.Write(part)
		c.h.Write(part[:n])
		c.n += int64(n)
		done += n
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

func (c *chunkWriter) is(f attachment) bool {
	return c.n == f.size && [sha256.Size]byte(c.h.Sum(nil)) == f.sum
}

// --- verify and restore --------------------------------------------------------------------

// eachRow reads the rows of a table of the backup: value gives a column's.
func (a *archive) eachRow(table string, columns []string, fn func(value []any) error) error {
	i := slices.IndexFunc(a.m.Tables, func(t TableInfo) bool { return t.Name == table })
	if i < 0 {
		return invalid("the table %s is missing", table)
	}
	have := a.m.Tables[i].Columns
	at := make([]int, len(columns))
	for i, c := range columns {
		if at[i] = slices.Index(have, c); at[i] < 0 {
			return invalid("the table %s has no column %s", table, c)
		}
	}
	rc, err := a.open("db/" + table + ".rows")
	if err != nil {
		return err
	}
	defer rc.Close()
	rr := store.NewRowReader(rc, len(have))
	value := make([]any, len(columns))
	for {
		row, err := rr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return invalid("table %s: %v", table, err)
		}
		for i, j := range at {
			value[i] = row[j]
		}
		if err := fn(value); err != nil {
			return err
		}
	}
}

// attachmentStoreID is the id of the folder, "" where the site had none.
func (a *archive) attachmentStoreID() (string, error) {
	id := ""
	err := a.eachRow("attachment_store", []string{"store_id"}, func(v []any) error {
		id, _ = v[0].(string)
		if !attachstore.ValidObjectID(id) {
			return invalid("the folder of attachments has the id %q", id)
		}
		return nil
	})
	return id, err
}

// attachments reads the files of attachments and gives each to file, which need not read
// it to its end; one that shares the contents of an object given before comes with that
// object, same, and without a reader. It checks both ways: every file has its row, and the rows without a file,
// or with another than they say, are as many as the manifest admits.
func (a *archive) attachments(ctx context.Context, file func(space, object, same string, r io.Reader) error) error {
	type row struct {
		attachment
		seen, whole bool
	}
	rows := map[[16]byte]*row{}
	var got AttachmentInfo
	spaces := map[string]string{}
	// A copy that is given up is there too where a missing file's list names it.
	listed := map[[2]string]bool{}
	if slices.ContainsFunc(a.m.Tables, func(t TableInfo) bool { return t.Name == "missing_attachments" }) {
		if err := a.eachRow("missing_attachments", []string{"space_id", "blob_id"}, func(v []any) error {
			space, _ := v[0].(string)
			blob, _ := v[1].(string)
			listed[[2]string{space, blob}] = true
			return nil
		}); err != nil {
			return err
		}
	}
	if err := a.eachRow("attachments", []string{"object_id", "space_id", "bytes", "sha256", "place", "state", "blob_id"}, func(v []any) error {
		in, _ := v[1].(string)
		blob, _ := v[6].(string)
		given := v[5] == store.AttachmentDeleting && listed[[2]string{in, blob}]
		if v[4] != store.AttachmentsDisk || v[5] != store.AttachmentLive && v[5] != store.AttachmentRemoved && !given {
			return nil
		}
		object, _ := v[0].(string)
		space, _ := v[1].(string)
		size, _ := v[2].(int64)
		sum, _ := v[3].(string)
		if _, ok := spaces[space]; !ok {
			spaces[space] = space
		}
		f, ok := newAttachment(object, spaces[space], size, sum)
		if !ok {
			got.Missing++
			return nil
		}
		rows[f.object] = &row{attachment: f}
		return nil
	}); err != nil {
		return err
	}
	one := func(br *bufio.Reader, space string) error {
		var id [16]byte
		if _, err := io.ReadFull(br, id[:]); err == io.EOF {
			return io.EOF
		} else if err != nil {
			return invalid("the attachments of space %s: %v", space, err)
		}
		object := hex.EncodeToString(id[:])
		f := rows[id]
		if f == nil || f.space != space {
			return invalid("the attachment %s of space %s has no row", object, space)
		}
		if f.seen {
			return invalid("the attachment %s of space %s is there twice", object, space)
		}
		f.seen = true
		if head, err := br.Peek(len(sameHead)); err == nil && bytes.Equal(head, sameHead) {
			br.Discard(len(sameHead))
			var other [16]byte
			if _, err := io.ReadFull(br, other[:]); err != nil {
				return invalid("the attachments of space %s: %v", space, unexpected(err))
			}
			g := rows[other]
			if g == nil || g == f || !g.whole || g.space != space {
				return invalid("the attachment %s of space %s has the contents of %x, which is not before it as it was stored", object, space, other)
			}
			if err := file(space, object, hex.EncodeToString(other[:]), nil); err != nil {
				return err
			}
			got.Files++
			got.Bytes += g.size
			if f.whole = g.size == f.size && g.sum == f.sum; !f.whole {
				got.Different++
			}
			return nil
		}
		r := &chunkReader{br: br, h: sha256.New()}
		if err := file(space, object, "", r); err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
		got.Files++
		got.Bytes += r.n
		if f.whole = r.n == f.size && [sha256.Size]byte(r.h.Sum(nil)) == f.sum; !f.whole {
			got.Different++
		}
		return nil
	}
	br := bufio.NewReaderSize(nil, 256<<10)
	for _, e := range a.m.Entries {
		space, ok := strings.CutPrefix(e.Name, attachmentsDir+"/")
		if !ok {
			continue
		}
		if !page.ValidID(space) {
			return invalid("an entry %q has no usable space id", e.Name)
		}
		if err := func() error {
			rc, err := a.open(e.Name)
			if err != nil {
				return err
			}
			defer rc.Close()
			br.Reset(rc)
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := one(br, space); err == io.EOF {
					return nil
				} else if err != nil {
					return err
				}
			}
		}(); err != nil {
			return err
		}
	}
	for _, f := range rows {
		if !f.seen {
			got.Missing++
		}
	}
	want := a.m.Attachments
	want.InBucket = 0
	if got != want {
		return invalid("the attachments and their rows disagree: %d files with %d bytes, %d missing and %d different, the manifest says %d with %d, %d and %d",
			got.Files, got.Bytes, got.Missing, got.Different, want.Files, want.Bytes, want.Missing, want.Different)
	}
	return nil
}

// sameHead is sameAs as it is written.
var sameHead = binary.AppendUvarint(nil, sameAs)

// chunkReader reads one file's chunks, hashing them; io.EOF after the length 0. Its other
// errors say that the backup is not valid.
type chunkReader struct {
	br   *bufio.Reader
	h    hash.Hash
	n    int64
	left uint64
	done bool
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if c.left == 0 {
		n, err := binary.ReadUvarint(c.br)
		switch {
		case err != nil:
			return 0, invalid("attachments: %v", unexpected(err))
		case n > attachmentChunk:
			return 0, invalid("attachments: a chunk of %d bytes", n)
		case n == 0:
			c.done = true
			return 0, io.EOF
		}
		c.left = n
	}
	n, err := c.br.Read(p[:min(uint64(len(p)), c.left)])
	c.h.Write(p[:n])
	c.n += int64(n)
	c.left -= uint64(n)
	if err != nil {
		return n, invalid("attachments: %v", unexpected(err))
	}
	return n, nil
}

// extractAttachments makes the folder of attachments with the id the database has, so that
// a server on the restored site takes it for its own, and the files in it. A site that had
// no folder gets none: its server makes one. The files are put on the disk with
// everything else, before the marker goes.
func extractAttachments(ctx context.Context, a *archive, stage string, o *RestoreOptions) error {
	id, err := a.attachmentStoreID()
	if err != nil {
		return err
	}
	dir := filepath.Join(stage, attachmentsDir)
	if id != "" {
		if _, err := attachstore.MakeRestored(dir, id); err != nil {
			return fmt.Errorf("the folder of attachments: %w", err)
		}
	}
	if n := a.m.Attachments.Files; n > 0 {
		o.say("restoring %d attachments", n)
	}
	buf := make([]byte, 256<<10)
	made := ""
	return a.attachments(ctx, func(space, object, same string, r io.Reader) error {
		if id == "" {
			return invalid("it has attachments and no id of their folder")
		}
		if space != made {
			if err := os.Mkdir(filepath.Join(dir, space), 0o700); err != nil {
				return err
			}
			made = space
		}
		if same != "" {
			from := filepath.Join(dir, space, same)
			if o.link(from, filepath.Join(dir, space, object)) == nil {
				return nil
			}
			// A file system without links, or a file with all it may have.
			f, err := os.Open(from)
			if err != nil {
				return err
			}
			defer f.Close()
			r = f
		}
		f, err := os.OpenFile(filepath.Join(dir, space, object), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		var w io.Writer = struct{ io.Writer }{f} // so that buf is used
		if o.wrapFile != nil {
			w = o.wrapFile(w)
		}
		_, err = io.CopyBuffer(w, r, buf)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	})
}
