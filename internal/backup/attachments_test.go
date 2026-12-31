package backup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Three spaces with attachments on the disk; the last is in the recycle bin.
const attA, attB, attBin = "0123456789", "ABCDEFGHJK", "ZZZZZZZZZZ"

// attachSite is a site whose attachments are on the disk, with what a server does to them.
type attachSite struct {
	*site
	files *attachstore.Store
}

func newAttachSite(t *testing.T, backend string) *attachSite {
	t.Helper()
	s := &attachSite{site: newSite(t, backend)}
	// S4 has no clone, which makes every backup of a site an incomplete one.
	s.exec(t, `DELETE FROM spaces WHERE id = 'S4'`)
	s.exec(t, `DELETE FROM recycle_items WHERE id = 'R2'`)
	var err error
	if s.files, err = attachstore.Open(filepath.Join(s.data, "attachments"), attachstore.Options{New: true}); err != nil {
		t.Fatal(err)
	}
	s.exec(t, `INSERT INTO attachment_store(id, store_id) VALUES (1, ?)`, s.files.ID())
	return s
}

// add makes an attachment as the server does: the row, the file, the row live.
func (s *attachSite) add(space, path, contents string) (string, error) {
	ctx, id := context.Background(), attachstore.NewObjectID()
	if _, err := s.st.Q().Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES (?, ?, ?, 'disk', 'writing', ?, 'b', '', 1, ?)`,
		id, space, path, len(contents), time.Now().Add(time.Hour).UnixMilli()); err != nil {
		return "", err
	}
	out, err := s.files.Put(ctx, space, []attachstore.File{{Object: id, Data: []byte(contents), Hash: true}})
	if err != nil {
		return "", err
	}
	_, err = s.st.Q().Exec(ctx, `UPDATE attachments SET state = 'live', sha256 = ?, due = 0 WHERE object_id = ? AND state = 'writing'`, out[0].SHA256, id)
	return id, err
}

func (s *attachSite) mustAdd(t *testing.T, space, path, contents string) string {
	t.Helper()
	id, err := s.add(space, path, contents)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (s *attachSite) state(t *testing.T, id, state string, due time.Time) {
	t.Helper()
	s.exec(t, `UPDATE attachments SET state = ?, due = ? WHERE object_id = ?`, state, due.UnixMilli(), id)
}

func (s *attachSite) file(space, id string) string {
	return filepath.Join(s.data, "attachments", space, id)
}

// sweep deletes what is due, as the sweeper does: under the lock for deletes, the file
// before the row.
func (s *attachSite) sweep(ctx context.Context) error {
	l, err := s.files.LockDeletes(ctx)
	if err != nil {
		return err
	}
	defer l.Release()
	bg, now := context.Background(), time.Now().UnixMilli()
	if _, err := s.st.Q().Exec(bg, `UPDATE attachments SET state = 'deleting' WHERE state = 'removed' AND due <= ?`, now); err != nil {
		return err
	}
	rows, err := s.st.Q().Query(bg, `SELECT space_id, object_id FROM attachments WHERE state = 'deleting'`)
	if err != nil {
		return err
	}
	var refs []attachstore.Ref
	for rows.Next() {
		var r attachstore.Ref
		if err := rows.Scan(&r.Space, &r.Object); err != nil {
			return err
		}
		refs = append(refs, r)
	}
	rows.Close()
	for i, err := range s.files.DeleteBatch(refs) {
		if err != nil {
			return err
		}
		if _, err := s.st.Q().Exec(bg, `DELETE FROM attachments WHERE object_id = ?`, refs[i].Object); err != nil {
			return err
		}
	}
	return nil
}

// checkRestoredAttachments compares a restored site with itself, file by file: the folder is the
// database's, every live and removed row has its file, except those named, and there is
// no other file. It returns how many there are.
func checkRestoredAttachments(t *testing.T, data, target string, except ...string) int {
	t.Helper()
	ctx := context.Background()
	if target == "" {
		target = filepath.Join(data, "petalbook.db")
	}
	st, err := store.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var id string
	if err := st.Q().QueryRow(ctx, `SELECT store_id FROM attachment_store WHERE id = 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(data, "attachments")
	files, err := attachstore.Open(dir, attachstore.Options{StoreID: id})
	if err != nil {
		t.Fatalf("a server does not take the restored folder: %v", err)
	}
	rows, err := st.Q().Query(ctx, `SELECT object_id, space_id, bytes, sha256 FROM attachments WHERE place = 'disk' AND state IN ('live', 'removed')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	known := map[string]bool{}
	for rows.Next() {
		var object, space, sum string
		var size int64
		if err := rows.Scan(&object, &space, &size, &sum); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(except, object) {
			continue
		}
		known[space+"/"+object] = true
		f, _, err := files.Open(space, object)
		if err != nil {
			t.Errorf("%s/%s: %v", space, object, err)
			continue
		}
		b, _ := io.ReadAll(f)
		f.Close()
		if h := sha256.Sum256(b); int64(len(b)) != size || hex.EncodeToString(h[:]) != sum {
			t.Errorf("%s/%s is not what its row says", space, object)
		}
	}
	if err := files.List(ctx, func(e attachstore.Entry) error {
		if e.Problem != nil || !known[e.Space+"/"+e.Name] && !slices.Contains(except, e.Name) {
			t.Errorf("a file no row names: %+v", e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if err == nil && fi.Mode().Perm() != want {
			t.Errorf("%s has mode %v", p, fi.Mode())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return len(known)
}

// Uploads, removals and deletes go on while the backup is made: what is restored is the
// site at the snapshot, every file of it whole.
func TestAttachmentsWhileTheSiteWorks(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := newAttachSite(t, backend)
			text := func() string { return strings.Repeat(fmt.Sprint(rand.Uint64()), 1+rand.IntN(4000)) }
			var ids []string
			for i := range 90 {
				ids = append(ids, s.mustAdd(t, []string{attA, attB, attBin}[i%3], fmt.Sprintf("%d.bin", i), text()))
			}
			s.mustAdd(t, attA, "empty.txt", "")
			s.mustAdd(t, attA, "large.bin", strings.Repeat("0123456789abcdef", 200_000)) // over three chunks
			// Rows that come without a file.
			writing := s.mustAdd(t, attA, "half.bin", "half a fi")
			s.state(t, writing, "writing", time.Now().Add(time.Hour))
			s.exec(t, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created) VALUES (?, ?, 'b.png', 'bucket', 'live', 5, 'b', 'x', 1)`, attachstore.NewObjectID(), attB)

			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			var wg sync.WaitGroup
			var swept, uploaded atomic.Int64
			work := func(every time.Duration, fn func(i int) error) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; ctx.Err() == nil; i++ {
						if err := fn(i); err != nil && ctx.Err() == nil {
							t.Error(err)
							return
						}
						time.Sleep(every)
					}
				}()
			}
			work(time.Millisecond, func(i int) error {
				_, err := s.add(attA, fmt.Sprintf("new-%d", i), text())
				uploaded.Add(1)
				return err
			})
			work(5*time.Millisecond, func(int) error {
				err := s.sweep(ctx)
				if err == nil {
					swept.Add(1)
				}
				return err
			})

			o := s.options(filepath.Join(t.TempDir(), "site.zip"))
			before := int64(0)
			o.AfterDump = func() {
				// All the snapshot has is taken away and due at once; the sweeper has time for it.
				for i, id := range ids {
					s.state(t, id, []string{"removed", "deleting"}[i%2], time.Now().Add(-time.Second))
				}
				before = swept.Load()
				time.Sleep(200 * time.Millisecond)
				if n := swept.Load(); n > before+1 { // one round may have been counted late
					t.Errorf("%d rounds of deletes while the files are copied", n-before)
				}
			}
			var after int64
			o.repoHooks = &repoHooks{beforeRefs: func() {
				// The repositories take long, and hold nothing off.
				for end := time.Now().Add(10 * time.Second); swept.Load() <= before+1 && time.Now().Before(end); {
					time.Sleep(5 * time.Millisecond)
				}
				after = swept.Load()
			}}
			m, err := Create(context.Background(), o)
			stop()
			wg.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if m.Incomplete() || len(m.Warnings) > 0 {
				t.Errorf("missing %v, warnings %v", m.Missing, m.Warnings)
			}
			if after <= before+1 {
				t.Error("deletes waited for the repositories too")
			}
			if m.Attachments.Files < 92 || m.Attachments.InBucket != 1 || !strings.Contains(strings.Join(m.Notes, "|"), "bucket") {
				t.Errorf("%+v, notes %v", m.Attachments, m.Notes)
			}
			if _, err := os.Stat(s.file(attA, ids[0])); err == nil {
				t.Error("nothing was deleted: the test does not show anything")
			}
			if _, err := Verify(context.Background(), o.Out); err != nil {
				t.Fatal(err)
			}
			for _, to := range storetest.Backends() {
				data, target, err := restoreSite(t, o.Out, to, RestoreOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if n := checkRestoredAttachments(t, data, target); n != m.Attachments.Files {
					t.Errorf("%d files restored, %d in the backup", n, m.Attachments.Files)
				}
				if _, err := os.Stat(filepath.Join(data, "attachments", attA, writing)); err == nil {
					t.Error("a file that was being written was restored")
				}
			}
			t.Logf("%d uploads, %d rounds of deletes, %+v", uploaded.Load(), swept.Load(), m.Attachments)
		})
	}
}

// One file that is missing and one that changed do not stop the rest, and everyone is told.
func TestAttachmentsMissingAndChanged(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := newAttachSite(t, backend)
			s.mustAdd(t, attA, "good.png", "as it was")
			gone := s.mustAdd(t, attA, "gone.png", "lost")
			changed := s.mustAdd(t, attB, "changed.png", "as it was")
			short := s.mustAdd(t, attB, "short.png", "as it was")
			if err := errors.Join(os.Remove(s.file(attA, gone)), os.WriteFile(s.file(attB, changed), []byte("as it isn"), 0o600), os.Truncate(s.file(attB, short), 2)); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "site.zip")
			m, err := Create(context.Background(), s.options(file))
			if err != nil {
				t.Fatal(err)
			}
			if a := m.Attachments; a.Files != 3 || a.Missing != 1 || a.Different != 2 || !m.Incomplete() || len(m.Missing) != 3 {
				t.Errorf("%+v, %v", a, m.Missing)
			}
			for what, want := range map[string]string{"gone.png": "not on disk", "changed.png": "SHA-256", "short.png": "2 bytes"} {
				if l := about(m.Missing, what); !strings.Contains(l, want) {
					t.Errorf("%s: %q", what, l)
				}
			}
			if m, err := Verify(context.Background(), file); err != nil || !m.Incomplete() {
				t.Fatalf("verify: %v", err)
			}
			var warned bytes.Buffer
			data, target, err := restoreSite(t, file, backend, RestoreOptions{Warn: &warned})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(warned.String(), "gone.png") {
				t.Errorf("the restore does not tell: %s", &warned)
			}
			if n := checkRestoredAttachments(t, data, target, gone, changed, short); n != 1 {
				t.Errorf("%d whole files", n)
			}
			if b, _ := os.ReadFile(filepath.Join(data, "attachments", attB, changed)); string(b) != "as it isn" {
				t.Errorf("the changed file came back as %q", b)
			}
		})
	}
}

// A disk that is not mounted, or is another's, costs the attachments and not the backup;
// they are not all named, and the folder there is left as it is.
func TestAttachmentsOfAFolderThatIsNotTheirs(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, storetest.Backends()[0])
	for i := range maxNamed + 20 {
		s.mustAdd(t, attA, fmt.Sprintf("%03d.png", i), "x")
	}
	dir := filepath.Join(s.data, "attachments")
	back := func(want int, named int) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "site.zip")
		m, err := Create(context.Background(), s.options(file))
		if err != nil {
			t.Fatal(err)
		}
		if m.Attachments.Missing != want || len(m.Missing) != named {
			t.Errorf("%+v, %d lines: %.300q", m.Attachments, len(m.Missing), m.Missing)
		}
		if _, err := Verify(context.Background(), file); err != nil {
			t.Error(err)
		}
		if _, _, err := restoreSite(t, file, "sqlite", RestoreOptions{}); err != nil {
			t.Error(err)
		}
	}
	os.RemoveAll(filepath.Join(dir, attA))
	back(maxNamed+20, maxNamed+1)
	move(t, dir, dir+".away")
	os.Mkdir(dir, 0o755)
	back(maxNamed+20, 1)
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("the backup made %v in an empty folder", ents)
	}
}

// A backup whose attachments and rows disagree is refused, in both directions.
func TestAttachmentsAndRowsHaveToAgree(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, "sqlite")
	s.mustAdd(t, attA, "a.png", "aaaa")
	id := s.mustAdd(t, attB, "b.png", "bbbb")
	good := filepath.Join(t.TempDir(), "good.zip")
	if _, err := Create(context.Background(), s.options(good)); err != nil {
		t.Fatal(err)
	}
	raw, _ := hex.DecodeString(id)
	entry := "attachments/" + attB
	for name, change := range map[string]func([]byte) []byte{
		"no file":        func([]byte) []byte { return []byte{} },
		"twice":          func(d []byte) []byte { return append(d, d...) },
		"no row":         func(d []byte) []byte { return append(d, append(bytes.Repeat([]byte{7}, 16), 1, 'x', 0)...) },
		"other contents": func(d []byte) []byte { return bytes.Replace(d, []byte("bbbb"), []byte("bbbc"), 1) },
		"cut off":        func(d []byte) []byte { return d[:len(d)-3] },
		"no end":         func(d []byte) []byte { return d[:len(d)-1] },
		"half a name":    func(d []byte) []byte { return append(d, raw[:5]...) },
		"a long chunk":   func(d []byte) []byte { return append(slices.Clone(raw), 0xff, 0xff, 0xff, 0x7f) },
	} {
		p := filepath.Join(t.TempDir(), "bad.zip")
		rewriteWhole(t, good, p, entry, change)
		if _, err := Verify(context.Background(), p); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: verify: %v", name, err)
		}
		data := filepath.Join(t.TempDir(), "d")
		if _, err := Restore(context.Background(), p, RestoreOptions{Data: data}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: restore: %v", name, err)
		}
		if _, err := os.Stat(data); err == nil {
			t.Errorf("%s: the refused restore left something", name)
		}
	}
}

// rewriteWhole is a copy of a backup with one entry changed and the manifest made to fit it.
func rewriteWhole(t *testing.T, src, dst, entry string, change func([]byte) []byte) {
	t.Helper()
	var sum string
	var size int
	rewrite(t, src, dst+".1", func(name string, d []byte) []byte {
		if name != entry {
			return d
		}
		d = change(slices.Clone(d))
		h := sha256.Sum256(d)
		sum, size = hex.EncodeToString(h[:]), len(d)
		return d
	})
	rewrite(t, dst+".1", dst, func(name string, d []byte) []byte {
		if name != ManifestName {
			return d
		}
		var m Manifest
		if err := jsonUnmarshal(d, &m); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(m.Entries, func(e Entry) bool { return e.Name == entry })
		m.Entries[i].SHA256, m.Entries[i].Size = sum, int64(size)
		return jsonMarshal(m)
	})
}

const stopHelper = "PETALBOOK_BACKUP_STOP_HELPER"

// TestStopHelper is the other process of TestAttachmentsWhenTheProcessIsKilled: it makes
// or restores a backup, says so when it is in the middle of the files, and waits there.
func TestStopHelper(t *testing.T) {
	arg := strings.Split(os.Getenv(stopHelper), "\n")
	if len(arg) != 3 {
		t.Skip("only run by TestAttachmentsWhenTheProcessIsKilled")
	}
	wait := func(w io.Writer) io.Writer {
		return &callAfter{w: w, n: 2_000_000, fn: func() {
			os.Stdout.WriteString("in the middle\n")
			time.Sleep(time.Minute)
		}}
	}
	if what, data, file := arg[0], arg[1], arg[2]; what == "create" {
		Create(context.Background(), CreateOptions{Data: data, Out: file, Fast: true, WrapOutput: wait})
	} else {
		var one io.Writer
		Restore(context.Background(), file, RestoreOptions{Data: data, wrapFile: func(w io.Writer) io.Writer {
			f := &swapWriter{w}
			if one == nil {
				one = wait(f)
			}
			one.(*callAfter).w = f
			return one
		}})
	}
}

type swapWriter struct{ io.Writer }

// A process that is killed in the middle of the files: the lock for deletes goes with it,
// what it left of a backup is no backup, and no server or restore takes the directory it
// left for a whole one.
func TestAttachmentsWhenTheProcessIsKilled(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, "sqlite")
	for i := range 20 {
		s.mustAdd(t, attA, fmt.Sprint(i), strings.Repeat("x", 300_000))
	}
	// The other process finds the database in the directory.
	if _, err := s.st.Q().Exec(context.Background(), `VACUUM INTO '`+filepath.Join(s.data, "petalbook.db")+`'`); err != nil {
		t.Fatal(err)
	}
	killed := func(what, data, file string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestStopHelper$")
		cmd.Env = append(os.Environ(), stopHelper+"="+what+"\n"+data+"\n"+file)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(out).ReadString('\n')
		if line != "in the middle\n" {
			t.Errorf("%s said %q: %v", what, line, err)
		}
		if what == "create" {
			short, done := context.WithTimeout(context.Background(), 100*time.Millisecond)
			if err := s.sweep(short); !errors.Is(err, attachstore.ErrLocked) {
				t.Errorf("a delete while the files are copied: %v", err)
			}
			done()
		}
		cmd.Process.Kill()
		cmd.Wait()
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "site.zip")
	killed("create", s.data, file)
	short, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := s.sweep(short); err != nil {
		t.Errorf("the lock after a killed backup: %v", err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".site.zip.partial-*"))
	if len(left) != 1 || fileExists(file) {
		t.Fatalf("a killed backup left %v", left)
	}
	if _, err := Verify(context.Background(), left[0]); !errors.Is(err, ErrInvalid) {
		t.Errorf("half a backup: %v", err)
	}
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "d")
	killed("restore", data, file)
	if !fileExists(filepath.Join(data, RestoringMarker)) {
		t.Error("a killed restore left no marker: a server would start there")
	}
	if _, err := Restore(context.Background(), file, RestoreOptions{Data: data}); err == nil {
		t.Error("restored over half a restore")
	}
	os.RemoveAll(data)
	if _, err := Restore(context.Background(), file, RestoreOptions{Data: data}); err != nil {
		t.Fatal(err)
	}
	if n := checkRestoredAttachments(t, data, ""); n != 20 {
		t.Errorf("%d files", n)
	}
}

// A stop in the middle of the files leaves nothing, of a backup or a restore, and the lock
// for deletes is given back; so does a disk that is full.
func TestAttachmentsStoppedInTheMiddle(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, "sqlite")
	for i := range 20 {
		s.mustAdd(t, attA, fmt.Sprint(i), strings.Repeat("x", 300_000))
	}
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	o := s.options(filepath.Join(dir, "site.zip"))
	o.WrapOutput = func(w io.Writer) io.Writer { return &callAfter{w: w, n: 2_000_000, fn: cancel} }
	if _, err := Create(ctx, o); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("left: %v", ents)
	}
	short, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := s.sweep(short); err != nil {
		t.Errorf("the lock after a stopped backup: %v", err)
	}

	o = s.options(filepath.Join(dir, "site.zip"))
	if _, err := Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	// Stopped, and a disk that is full.
	for _, full := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		data := filepath.Join(t.TempDir(), "d")
		want := error(context.Canceled)
		if full {
			want = syscall.ENOSPC
		}
		written := 0
		_, err := Restore(ctx, o.Out, RestoreOptions{Data: data, wrapFile: func(w io.Writer) io.Writer {
			return writerFunc(func(p []byte) (int, error) {
				if written += len(p); written > 2_000_000 {
					if full {
						return 0, &fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}
					}
					cancel()
				}
				return w.Write(p)
			})
		}})
		if !errors.Is(err, want) || errors.Is(err, ErrInvalid) {
			t.Errorf("full %v: %v", full, err)
		}
		if _, err := os.Stat(data); err == nil {
			t.Errorf("full %v: the restore left something", full)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// callAfter calls fn once n bytes have gone through.
type callAfter struct {
	w  io.Writer
	n  int
	fn func()
}

func (c *callAfter) Write(p []byte) (int, error) {
	if c.n > 0 && c.n <= len(p) {
		c.fn()
	}
	c.n -= len(p)
	return c.w.Write(p)
}

// A data directory that has a folder of attachments already is refused, as with any
// other folder, and the folder is left alone.
func TestAttachmentsAreNotRestoredOverAFolder(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, "sqlite")
	s.mustAdd(t, attA, "a.png", "aaaa")
	file := filepath.Join(t.TempDir(), "site.zip")
	if _, err := Create(context.Background(), s.options(file)); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	other := filepath.Join(data, "attachments", attA, "other")
	os.MkdirAll(filepath.Dir(other), 0o700)
	os.WriteFile(other, []byte("mine"), 0o600)
	if _, err := Restore(context.Background(), file, RestoreOptions{Data: data}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(other); string(b) != "mine" {
		t.Error("the folder that was there changed")
	}
}

// Backups that overlap, or follow each other at once, leave a delete its turn.
func TestBackupsLeaveDeletesATurn(t *testing.T) {
	t.Parallel()
	files, err := attachstore.Open(filepath.Join(t.TempDir(), "attachments"), attachstore.Options{New: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var copies atomic.Int64
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 40 * time.Millisecond)
			for ctx.Err() == nil {
				l, err := shareDeletes(ctx, files)
				if err != nil {
					if ctx.Err() == nil {
						t.Error(err)
					}
					return
				}
				copies.Add(1)
				time.Sleep(120 * time.Millisecond)
				l.Release()
			}
		}()
	}
	defer wg.Wait()
	defer stop()
	for i := range 5 {
		// A round is the turn and the copies; ten are far more than a delete needs.
		wait, done := context.WithTimeout(ctx, 20*time.Second)
		l, err := files.LockDeletes(wait)
		done()
		if err != nil {
			t.Fatalf("delete %d: %v, after %d copies", i, err, copies.Load())
		}
		l.Release()
		for n := copies.Load(); copies.Load() == n && ctx.Err() == nil; {
			time.Sleep(time.Millisecond) // and the deletes leave the backups theirs
		}
	}
}

// The files of many attachments are not kept in memory, nor much about each.
func TestManyAttachmentsKeepTheHeapFlat(t *testing.T) {
	if testing.Short() {
		t.Skip("makes 10,000 files")
	}
	// With 100,000 files it was 16 MiB for a backup, 14 for a check and 12 for a restore.
	const n, limit = 10_000, 10
	s := newAttachSite(t, "sqlite")
	contents := bytes.Repeat([]byte("the same in all of them. "), 100) // 24 MiB together
	sum := sha256.Sum256(contents)
	ctx := context.Background()
	if err := s.st.Tx(ctx, func(q store.Q) error {
		src := ""
		for i := range n {
			id, space := attachstore.NewObjectID(), []string{attA, attB}[i%2]
			p := s.file(space, id)
			os.MkdirAll(filepath.Dir(p), 0o700)
			if i%1000 < 2 { // a file has only so many links
				if err := os.WriteFile(p, contents, 0o600); err != nil {
					return err
				}
				src = p
			} else if err := os.Link(src, p); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created) VALUES (?, ?, ?, 'disk', 'live', ?, 'b', ?, 1)`,
				id, space, fmt.Sprintf("pictures/of a usual length/%d.png", i), len(contents), hex.EncodeToString(sum[:])); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	flat := func(what string, fn func() error) {
		t.Helper()
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		before := m.HeapAlloc
		stop, done := make(chan struct{}), make(chan struct{})
		var peak uint64 // of what is in use after a collection
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
				}
				var m runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc)
			}
		}()
		start := time.Now()
		err := fn()
		took := time.Since(start)
		close(stop)
		<-done
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		grew := (int64(peak) - int64(before)) >> 20
		t.Logf("%s: %d MiB more, %v", what, grew, took)
		if grew > limit {
			t.Errorf("%s: the heap grew by %d MiB for %d files", what, grew, n)
		}
	}
	file := filepath.Join(t.TempDir(), "site.zip")
	flat("create", func() error { _, err := Create(ctx, s.options(file)); return err })
	flat("verify", func() error { _, err := Verify(ctx, file); return err })
	flat("restore", func() error {
		_, err := Restore(ctx, file, RestoreOptions{Data: filepath.Join(t.TempDir(), "d")})
		return err
	})
}

// A copy that is given up and is all there may be of a missing file is in the backup.
func TestTheCopyOfAMissingFileIsInTheBackup(t *testing.T) {
	t.Parallel()
	s := newAttachSite(t, "sqlite")
	kept := s.mustAdd(t, attA, "a.png", "aaaa")
	gone := s.mustAdd(t, attB, "b.png", "bbbb")
	s.exec(t, `UPDATE attachments SET blob_id = 'k' WHERE object_id = ?`, kept)
	for _, id := range []string{kept, gone} {
		s.state(t, id, "deleting", time.Now().Add(time.Hour))
	}
	s.exec(t, `INSERT INTO missing_attachments(space_id, path, bytes, blob_id, untold) VALUES (?, 'p/a.png', 4, 'k', 0)`, attA)
	out := filepath.Join(t.TempDir(), "b.zip")
	if _, err := Create(context.Background(), s.options(out)); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "d")
	if _, err := Restore(context.Background(), out, RestoreOptions{Data: data}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(data, "attachments", attA, kept)); err != nil || string(b) != "aaaa" {
		t.Fatal(string(b), err)
	}
	if _, err := os.Stat(filepath.Join(data, "attachments", attB, gone)); !os.IsNotExist(err) {
		t.Fatal("a copy that is only given up is in the backup", err)
	}
}
