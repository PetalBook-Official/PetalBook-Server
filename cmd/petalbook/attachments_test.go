package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// attSite is a data directory and its database, with attachments made as the server
// makes them: the row, then the file, then the row says it is there.
type attSite struct {
	t      testing.TB
	data   string
	target string // the database
	pg     bool
	st     *store.Store
	files  *attachstore.Store
}

func newAttSite(t testing.TB, backend string) *attSite {
	t.Helper()
	dir := t.TempDir()
	s := &attSite{t: t, data: filepath.Join(dir, "data")}
	if err := os.MkdirAll(s.data, 0o700); err != nil {
		t.Fatal(err)
	}
	s.target = filepath.Join(s.data, "petalbook.db")
	if backend == "postgres" {
		s.target, s.pg = storetest.PostgresDSN(t, false), true
	}
	st, err := store.Open(context.Background(), s.target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s.st = st
	return s
}

// folder makes the folder of the attachments and records it.
func (s *attSite) folder() {
	s.t.Helper()
	files, err := attachstore.Open(filepath.Join(s.data, "attachments"), attachstore.Options{New: true})
	s.must(err)
	_, err = store.SetAttachmentStoreID(context.Background(), s.st.Q(), files.ID())
	s.must(err)
	s.files = files
}

func (s *attSite) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *attSite) space() string {
	s.t.Helper()
	if s.files == nil {
		s.folder()
	}
	id := page.NewID(time.Now())
	s.must(store.InsertSpace(context.Background(), s.st.Q(), "", id, id, "", "", store.AttachmentsDisk, time.Now()))
	return id
}

// write makes the row and the file and leaves the row saying it is being written.
func (s *attSite) write(space, path, content string) store.Attachment {
	s.t.Helper()
	ctx, object := context.Background(), attachstore.NewObjectID()
	a := store.Attachment{Object: object, SpaceID: space, Path: path, Bytes: int64(len(content)), BlobID: "blob-" + object}
	s.must(store.WriteAttachments(ctx, s.st.Q(), space, store.AttachmentsDisk, []store.Attachment{a}, time.Now()))
	_, err := s.files.Put(ctx, space, []attachstore.File{{Object: object, Data: []byte(content)}})
	s.must(err)
	a.SHA256 = sha(content)
	return a
}

func (s *attSite) add(space, path, content string) store.Attachment {
	s.t.Helper()
	a := s.write(space, path, content)
	_, err := store.FinishAttachments(context.Background(), s.st.Q(), space, store.AttachmentsDisk, []store.Attachment{a}, nil, time.Now())
	s.must(err)
	return a
}

func (s *attSite) remove(a store.Attachment) {
	s.t.Helper()
	s.must(store.RemoveAttachments(context.Background(), s.st.Q(), a.SpaceID, []string{a.Object}, "u", "r", time.Now()))
}

func (s *attSite) file(a store.Attachment) string {
	return filepath.Join(s.data, "attachments", a.SpaceID, a.Object)
}

// discard deletes a removed file as the sweeper does: the row says so, the file goes,
// then the row.
func (s *attSite) discard(a store.Attachment) {
	s.t.Helper()
	ctx := context.Background()
	s.must(store.GiveUpAttachment(ctx, s.st.Q(), store.DueAttachment{Object: a.Object, SpaceID: a.SpaceID, State: store.AttachmentRemoved}, time.Now().Add(store.AttachmentUndoFor+time.Hour)))
	s.must(s.files.Delete(a.SpaceID, a.Object))
	s.must(store.AttachmentGone(ctx, s.st.Q(), a.Object))
}

func (s *attSite) args(more ...string) []string {
	args := []string{"attachments", "check", "--data", s.data}
	if s.pg {
		args = append(args, "--database", s.target)
	}
	return append(args, more...)
}

// check runs the command: what it printed, and its exit status.
func (s *attSite) check(more ...string) (stdout, stderr string, code int) {
	s.t.Helper()
	root := newRoot()
	var out, errb strings.Builder
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(s.args(more...))
	err := root.Execute()
	code = exitCode(err)
	if code == 1 {
		errb.WriteString(err.Error())
	}
	return out.String(), errb.String(), code
}

// want runs the check and compares the status and the lines of what was found.
func (s *attSite) want(code int, lines []string, more ...string) {
	s.t.Helper()
	stdout, stderr, got := s.check(more...)
	if got != code {
		s.t.Fatalf("%v: exit status %d, not %d\n%s%s", more, got, code, stdout, stderr)
	}
	found := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if code != 1 {
		found = found[:len(found)-1] // the summary
	}
	if len(found) != len(lines) {
		s.t.Fatalf("%v: %d findings, not %d:\n%s", more, len(found), len(lines), stdout)
	}
	for _, l := range lines {
		if !strings.Contains(stdout, l+"\n") {
			s.t.Errorf("%v: no line %q in:\n%s", more, l, stdout)
		}
	}
}

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func eachAttSite(t *testing.T, fn func(t *testing.T, s *attSite)) {
	t.Helper()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) { fn(t, newAttSite(t, backend)) })
	}
}

// tree is every file below dir with its size, mode and time of change.
func tree(t testing.TB, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(&b, p, fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func (s *attSite) rows() string {
	s.t.Helper()
	rows, err := s.st.Q().Query(context.Background(), `SELECT object_id, space_id, path, state, bytes, sha256, due FROM attachments ORDER BY object_id`)
	s.must(err)
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var o, sp, p, st, sum string
		var n, due int64
		s.must(rows.Scan(&o, &sp, &p, &st, &n, &sum, &due))
		fmt.Fprintln(&b, o, sp, p, st, n, sum, due)
	}
	s.must(rows.Err())
	return b.String()
}

func TestAttachmentsCheckFindsWhatIsWrong(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		one, two := s.space(), s.space()
		whole := s.add(one, "a/whole.png", "whole")
		gone := s.add(one, "a/gone.png", "gone")
		short := s.add(one, "a/short.png", "short")
		other := s.add(two, "b/other.png", "other")
		binned := s.add(two, "b/removed.png", "removed")
		s.remove(binned)
		// Rows that are being written or deleted need no file, and their files are known.
		s.write(one, "a/writing.png", "half")
		s.must(os.Remove(s.file(s.write(one, "a/not-yet.png", "x"))))
		deleting := s.add(two, "b/deleting.png", "going")
		s.remove(deleting)
		s.must(store.GiveUpAttachment(context.Background(), s.st.Q(), store.DueAttachment{Object: deleting.Object, State: store.AttachmentRemoved}, time.Now().Add(store.AttachmentUndoFor+time.Hour)))

		s.want(0, nil)
		s.want(0, nil, "--read")

		s.must(os.Remove(s.file(gone)))
		s.must(os.Truncate(s.file(short), 2))
		s.must(os.WriteFile(s.file(other), []byte("OTHER"), 0o600))
		s.must(os.Remove(s.file(binned)))
		extra := attachstore.NewObjectID()
		s.must(os.WriteFile(filepath.Join(s.data, "attachments", one, extra), []byte("nobody's"), 0o600))
		// A file of another space's folder is not the one of the row.
		moved := s.file(store.Attachment{SpaceID: two, Object: whole.Object})
		s.must(os.WriteFile(moved, []byte("whole"), 0o600))
		s.must(os.WriteFile(filepath.Join(s.data, "attachments", two, "notes.txt"), []byte("odd"), 0o600))
		s.must(os.Symlink("nowhere", filepath.Join(s.data, "attachments", two, "link")))

		at := func(space, path string) string { return fmt.Sprintf("space %s, path %q", space, path) }
		always := []string{
			"missing: " + at(one, "a/gone.png"),
			"missing: " + at(two, "b/removed.png") + " (removed)",
			"wrong size: " + at(one, "a/short.png") + ": 2 bytes, not 5",
			fmt.Sprintf("unknown file: space %s, %q: 8 bytes, SHA-256 %s", one, extra, sha("nobody's")),
			fmt.Sprintf("unknown file: space %s, %q: 5 bytes, SHA-256 %s", two, whole.Object, sha("whole")),
			fmt.Sprintf("unknown file: space %s, \"notes.txt\": 3 bytes, SHA-256 %s", two, sha("odd")),
			fmt.Sprintf("not a plain file: space %s, \"link\"", two),
		}
		before, rows := tree(t, filepath.Join(s.data, "attachments")), s.rows()
		s.want(3, always)
		s.want(3, append([]string{"wrong contents: " + at(two, "b/other.png") + ": SHA-256 " + sha("OTHER") + ", not " + sha("other")}, always...), "--read")
		if after := tree(t, filepath.Join(s.data, "attachments")); after != before {
			t.Errorf("the folder changed:\n%s\n%s", before, after)
		}
		if after := s.rows(); after != rows {
			t.Errorf("the rows changed:\n%s\n%s", rows, after)
		}

		// One space.
		s.want(3, []string{always[0], always[2], always[3]}, "--space", one, "--read")
		s.want(3, []string{always[1], always[4], always[5], always[6]}, "--space", two)
		if _, stderr, code := s.check("--space", page.NewID(time.Now())); code != 1 || !strings.Contains(stderr, "is in use, and no attachment of it is known") {
			t.Errorf("a space that is not there: %d %q", code, stderr)
		}
		if _, stderr, code := s.check("--space", "../x"); code != 1 {
			t.Errorf("no id of a space: %d %q", code, stderr)
		}

		// As JSON.
		stdout, stderr, code := s.check("--json", "--read")
		var got struct {
			Findings []struct {
				Problem, Space, Path, Name, State, SHA256 string
				Bytes, Found                              *int64
			}
			Files, Bytes, OnDisk int64
			Error                string
		}
		if err := json.Unmarshal([]byte(stdout), &got); err != nil || code != 3 || got.Error != "" {
			t.Fatalf("%d %v %s%s", code, err, stdout, stderr)
		}
		count := map[string]int{}
		for _, f := range got.Findings {
			count[f.Problem]++
			switch f.Problem {
			case "size":
				if f.Path != "a/short.png" || *f.Bytes != 5 || *f.Found != 2 || f.Space != one || f.State != "live" {
					t.Errorf("%+v", f)
				}
			case "unknown":
				if f.Name == "" || len(f.SHA256) != 64 {
					t.Errorf("%+v", f)
				}
			}
		}
		if want := "map[contents:1 irregular:1 missing:2 size:1 unknown:3]"; fmt.Sprint(count) != want {
			t.Errorf("%v, not %s", count, want)
		}
		if got.Files != 5 || got.Bytes != 5+4+5+5+7 || got.OnDisk != 9 {
			t.Errorf("checked %d files of %d bytes, %d on the disk", got.Files, got.Bytes, got.OnDisk)
		}
	})
}

// A folder that is not the database's is not looked into, and nothing is made.
func TestAttachmentsCheckWithoutTheFolder(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		// No attachment was ever kept on the disk: nothing to look at.
		s.want(0, nil)
		if _, err := os.Lstat(filepath.Join(s.data, "attachments")); err == nil {
			t.Fatal("the folder was made")
		}
		a := s.add(s.space(), "a.png", "a")
		dir := filepath.Join(s.data, "attachments")
		away := dir + ".away"
		s.must(os.Rename(dir, away))
		for _, more := range [][]string{nil, {"--json"}, {"--space", a.SpaceID}} {
			stdout, stderr, code := s.check(more...)
			if code != 1 || !strings.Contains(stderr, "cannot be looked into") || !strings.Contains(stderr, "is the disk mounted?") {
				t.Errorf("not there: %d %q %q", code, stdout, stderr)
			}
			s.noPaths(stdout + stderr)
			if len(more) == 1 && more[0] == "--json" {
				var got struct {
					Findings []any
					Error    string
				}
				if err := json.Unmarshal([]byte(stdout), &got); err != nil || got.Findings == nil || !strings.Contains(got.Error, "is the disk mounted?") {
					t.Errorf("as JSON: %v %q", err, stdout)
				}
			} else if stdout != "" {
				t.Errorf("it said %q", stdout)
			}
		}
		if _, err := os.Lstat(dir); err == nil {
			t.Fatal("the folder was made")
		}
		s.must(os.Mkdir(dir, 0o700)) // the empty folder a disk is mounted on
		if _, stderr, code := s.check(); code != 1 || !strings.Contains(stderr, "is the disk mounted?") {
			t.Errorf("empty: %d %q", code, stderr)
		}
		s.must(os.WriteFile(filepath.Join(dir, "store-id"), []byte(attachstore.NewObjectID()+"\n"), 0o600))
		if _, stderr, code := s.check(); code != 1 || !strings.Contains(stderr, "store-id is another") {
			t.Errorf("another database's: %d %q", code, stderr)
		}
		s.must(os.RemoveAll(dir))
		s.must(os.Rename(away, dir))
		s.want(0, nil)
		// The record of the folder is lost, and there are rows.
		_, err := s.st.Q().Exec(context.Background(), `DELETE FROM attachment_store`)
		s.must(err)
		if _, stderr, code := s.check(); code != 1 || !strings.Contains(stderr, "names no folder") {
			t.Errorf("no record: %d %q", code, stderr)
		}
		// And with no rows either, a folder with files is some other database's.
		_, err = s.st.Q().Exec(context.Background(), `DELETE FROM attachments`)
		s.must(err)
		if _, stderr, code := s.check(); code != 1 || !strings.Contains(stderr, "names no folder") {
			t.Errorf("files without a record: %d %q", code, stderr)
		}
	})
}

// A check never makes a database.
func TestAttachmentsCheckWithoutADatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stdout, stderr, err := runSplit(t, "attachments", "check", "--data", dir, "--json")
	if exitCode(err) != 1 {
		t.Fatalf("%v", err)
	}
	var got struct {
		Findings []any
		Error    string
	}
	if jerr := json.Unmarshal([]byte(stdout), &got); jerr != nil || got.Findings == nil || got.Error == "" {
		t.Errorf("as JSON: %v %q", jerr, stdout)
	}
	if said := stdout + stderr + err.Error(); strings.Contains(said, dir) {
		t.Errorf("a path of the server: %q", said)
	}
	if got, _ := os.ReadDir(dir); len(got) != 0 {
		t.Errorf("it made %v", got)
	}
}

// What looks wrong is looked at again: what the server did meanwhile is not reported.
func TestAttachmentsCheckLooksTwice(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		space := s.space()
		gone := s.add(space, "gone.png", "gone")
		back := s.add(space, "back.png", "back")
		s.remove(gone)
		s.remove(back)
		// The sweeper has taken the file between the row being read and the file.
		s.must(os.Rename(s.file(back), s.file(back)+".away"))
		s.must(os.Remove(s.file(gone)))
		stray := filepath.Join(s.data, "attachments", space, attachstore.NewObjectID())
		s.must(os.WriteFile(stray, []byte("x"), 0o600))
		var suspects []string
		var found []attachmentFinding
		c := attachmentCheck{data: s.data, database: s.target, read: true,
			found: func(f attachmentFinding) error { found = append(found, f); return nil },
			step: func(at, object string) {
				switch {
				case at == "row" && object == gone.Object:
					s.must(store.GiveUpAttachment(context.Background(), s.st.Q(), store.DueAttachment{Object: object, State: store.AttachmentRemoved}, time.Now().Add(store.AttachmentUndoFor+time.Hour)))
				case at == "row" && object == back.Object:
					s.must(os.Rename(s.file(back)+".away", s.file(back)))
				case at == "file" && object == filepath.Base(stray):
					s.must(os.Remove(stray))
				default:
					return
				}
				suspects = append(suspects, at)
			}}
		if _, err := c.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(suspects) != 3 || len(found) != 0 {
			t.Errorf("suspected %v, reported %+v", suspects, found)
		}
	})
}

// Uploads, removals and deletes go on while the check runs.
func TestAttachmentsCheckWhileTheServerWorks(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		spaces := []string{s.space(), s.space()}
		for i := range 60 {
			s.add(spaces[i%2], fmt.Sprintf("kept-%d", i), "kept")
		}
		ctx, stop := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		var turns int
		wg.Add(1)
		go func() {
			defer wg.Done()
			var waiting []store.Attachment
			for ; ctx.Err() == nil && !t.Failed(); turns++ {
				a := s.add(spaces[turns%2], "new-"+strconv.Itoa(turns), "new "+strconv.Itoa(turns))
				s.remove(a)
				waiting = append(waiting, a)
				if len(waiting) > 3 {
					s.discard(waiting[0])
					waiting = waiting[1:]
				}
				time.Sleep(time.Millisecond)
			}
		}()
		for range 15 {
			if stdout, stderr, code := s.check("--read"); code != 0 {
				t.Errorf("%d\n%s%s", code, stdout, stderr)
				break
			}
		}
		stop()
		wg.Wait()
		if turns < 5 {
			t.Errorf("only %d files came and went", turns)
		}
	})
}

// envMany switches on the measure with 100,000 files: making them takes a while.
const envMany = "PETALBOOK_TEST_MANY_FILES"

// The check keeps no list: with ten times the files it holds no more.
func TestAttachmentsCheckMemoryStaysFlat(t *testing.T) {
	if os.Getenv(envMany) != "1" {
		t.Skip("set " + envMany + "=1 to measure with 100,000 files")
	}
	eachAttSite(t, func(t *testing.T, s *attSite) {
		ctx := context.Background()
		s.folder()
		const perSpace = 100
		content := "x"
		sum := sha(content)
		spaces := 0
		// grow adds spaces of 100 files each, without flushing each file.
		grow := func(to int) {
			for ; spaces < to; spaces += 100 {
				s.must(s.st.Tx(ctx, func(q store.Q) error {
					for range 100 {
						id := page.NewID(time.Now())
						if err := store.InsertSpace(ctx, q, "", id, id, "", "", store.AttachmentsDisk, time.Now()); err != nil {
							return err
						}
						dir := filepath.Join(s.data, "attachments", id)
						if err := os.Mkdir(dir, 0o700); err != nil {
							return err
						}
						for i := range perSpace {
							object := attachstore.NewObjectID()
							if err := os.WriteFile(filepath.Join(dir, object), []byte(content), 0o600); err != nil {
								return err
							}
							if _, err := q.Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created) VALUES (?, ?, ?, 'disk', 'live', 1, 'b', ?, 1)`,
								object, id, fmt.Sprintf("assets/page/%d.png", i), sum); err != nil {
								return err
							}
						}
					}
					return nil
				}))
			}
		}
		measure := func() (peak int64) {
			var m runtime.MemStats
			live := func() int64 {
				runtime.GC()
				runtime.ReadMemStats(&m)
				return int64(m.HeapAlloc)
			}
			before, steps := live(), 0
			c := attachmentCheck{data: s.data, database: s.target, read: true,
				found: func(f attachmentFinding) error { return fmt.Errorf("found %+v", f) },
				step: func(at, _ string) {
					if at == "batch" {
						if steps++; steps%5 == 0 {
							peak = max(peak, live()-before)
						}
					}
				}}
			start := time.Now()
			got, err := c.run(ctx)
			s.must(err)
			if got.files != int64(spaces*perSpace) || got.onDisk != got.files || steps < 10 {
				t.Fatalf("%+v, %d batches", got, steps)
			}
			t.Logf("%d files in %d spaces: %v, at most %d KiB more on the heap than before; the command by itself: %s", got.files, spaces, time.Since(start).Round(time.Millisecond), peak/1024, s.residentAlone())
			return peak
		}
		grow(100)
		small := measure()
		grow(1000)
		if large := measure(); large > small+1<<20 {
			t.Errorf("the memory grew with the files: %d bytes for 10,000, %d for 100,000", small, large)
		}
	})
}

// envChild holds the arguments of a check to be run by a process of its own.
const envChild = "PETALBOOK_TEST_CHECK_ARGS"

// residentAlone runs the check in a process of its own and says how much memory that
// one had at most.
func (s *attSite) residentAlone() string {
	s.t.Helper()
	args, err := json.Marshal(s.args("--read"))
	s.must(err)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAttachmentsCheckChild$", "-test.v")
	cmd.Env = append(os.Environ(), envChild+"="+string(args))
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("%v\n%s", err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if peak, ok := strings.CutPrefix(l, "VmHWM:"); ok {
			return "peak resident " + strings.TrimSpace(peak)
		}
	}
	return "resident size not known here"
}

// TestAttachmentsCheckChild is that process.
func TestAttachmentsCheckChild(t *testing.T) {
	var args []string
	if json.Unmarshal([]byte(os.Getenv(envChild)), &args) != nil {
		t.Skip("run by the measure of the memory")
	}
	root := newRoot()
	root.SetOut(io.Discard)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	status, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(status), "\n") {
		if strings.HasPrefix(l, "VmHWM:") {
			fmt.Println(l)
		}
	}
}

// noPaths fails when the output names a path of the server, or has a character
// that could steer a terminal.
func (s *attSite) noPaths(said string) {
	s.t.Helper()
	if strings.Contains(said, s.data) || strings.Contains(said, filepath.Dir(s.data)) {
		s.t.Errorf("a path of the server: %q", said)
	}
	for _, r := range said {
		if r != '\n' && unicode.IsControl(r) {
			s.t.Errorf("a control character %U: %q", r, said)
			return
		}
	}
}

// needModes skips where a mode of 000 keeps nobody out.
func needModes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps this user out of nothing")
	}
}

func (s *attSite) lock(name string, back os.FileMode) {
	s.t.Helper()
	s.must(os.Chmod(name, 0))
	s.t.Cleanup(func() { os.Chmod(name, back) })
}

// A folder of a space that is a link or a file is said, and the rest is looked at.
func TestAttachmentsCheckFolderThatIsNone(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		one, two := s.space(), s.space()
		a := s.add(one, "a.png", "a")
		s.add(two, "b.png", "b")
		dir := filepath.Join(s.data, "attachments", one)
		away := filepath.Join(t.TempDir(), "away")
		s.must(os.Rename(dir, away))
		for name, put := range map[string]func() error{
			"a link": func() error { return os.Symlink(away, dir) },
			"a file": func() error { return os.WriteFile(dir, nil, 0o600) },
		} {
			t.Log(name)
			s.must(put())
			want := []string{fmt.Sprintf("not a plain file: space %s, path %q", one, a.Path), "not a folder: space " + one}
			s.want(3, want)
			s.want(3, want, "--space", one)
			s.want(0, nil, "--space", two)
			s.must(os.Remove(dir))
		}
	})
}

// What cannot be read is said without the server's paths, and a name of the disk
// is quoted.
func TestAttachmentsCheckSaysNoPaths(t *testing.T) {
	t.Parallel()
	needModes(t)
	eachAttSite(t, func(t *testing.T, s *attSite) {
		space := s.space()
		a := s.add(space, "a.png", "a")
		s.lock(s.file(a), 0o600)
		locked := filepath.Join(s.data, "attachments", space, attachstore.NewObjectID())
		s.must(os.WriteFile(locked, []byte("x"), 0o600))
		s.lock(locked, 0o600)
		odd := "odd\n\x1b[31m\u009b2J\x7f"
		s.must(os.WriteFile(filepath.Join(s.data, "attachments", space, odd), []byte("odd"), 0o600))
		s.must(os.WriteFile(filepath.Join(s.data, "attachments", odd), []byte("odd"), 0o600))
		s.want(3, []string{
			fmt.Sprintf("cannot be read: space %s, path %q: permission denied", space, a.Path),
			fmt.Sprintf("cannot be read: space %s, %q: permission denied", space, filepath.Base(locked)),
			fmt.Sprintf("unknown file: space %s, %q: 3 bytes, SHA-256 %s", space, odd, sha("odd")),
			fmt.Sprintf("unknown file: %q: 3 bytes, SHA-256 %s", odd, sha("odd")),
		}, "--read")
		stdout, stderr, _ := s.check("--read")
		s.noPaths(stdout + stderr)
		stdout, stderr, _ = s.check("--read", "--json")
		s.noPaths(stdout + stderr)
		var got struct {
			Findings []struct{ Name, Reason string }
		}
		s.must(json.Unmarshal([]byte(stdout), &got))
		names := 0
		for _, f := range got.Findings {
			if f.Name == odd {
				names++
			}
		}
		if len(got.Findings) != 4 || names != 2 {
			t.Errorf("%+v", got)
		}
	})
}

// A folder that cannot be read does not end the walk, and the check ends with 1.
func TestAttachmentsCheckFolderThatCannotBeRead(t *testing.T) {
	t.Parallel()
	needModes(t)
	eachAttSite(t, func(t *testing.T, s *attSite) {
		var spaces, strays []string
		for range 3 {
			space := s.space()
			s.add(space, "a.png", "a")
			stray := attachstore.NewObjectID()
			s.must(os.WriteFile(filepath.Join(s.data, "attachments", space, stray), []byte("x"), 0o600))
			spaces, strays = append(spaces, space), append(strays, stray)
		}
		shut := spaces[1]
		s.lock(filepath.Join(s.data, "attachments", shut), 0o700)
		for _, more := range [][]string{nil, {"--json"}, {"--space", shut}} {
			stdout, stderr, code := s.check(more...)
			s.noPaths(stdout + stderr)
			if code != 1 || !strings.Contains(stderr, "could not be read") || !strings.Contains(stdout, shut) {
				t.Fatalf("%v: %d %q %q", more, code, stdout, stderr)
			}
			if len(more) > 0 && more[0] == "--space" {
				continue
			}
			for _, i := range []int{0, 2} {
				if !strings.Contains(stdout, strays[i]) {
					t.Errorf("%v: the folder of %s was not looked at: %q", more, spaces[i], stdout)
				}
			}
			if len(more) == 0 && !strings.Contains(stdout, "cannot be read: space "+shut+": permission denied\n") {
				t.Errorf("%q", stdout)
			}
		}
	})
}

// Small pages, so that every list is read in several: each thing is said once.
func TestAttachmentsCheckInPages(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		one, two := s.space(), s.space()
		var lost, strays []string // space and path, or space and name
		for _, space := range []string{one, two} {
			var gone []store.Attachment
			var objects []string
			for i := range 7 {
				a := s.add(space, fmt.Sprintf("live-%d", i), "x")
				b := s.add(space, fmt.Sprintf("removed-%d", i), "x")
				gone, objects = append(gone, a, b), append(objects, b.Object)
				s.add(space, fmt.Sprintf("whole-%d", i), "x")
			}
			// Removed together, at one and the same moment.
			s.must(store.RemoveAttachments(context.Background(), s.st.Q(), space, objects, "u", "r", time.Now()))
			for _, a := range gone {
				s.must(os.Remove(s.file(a)))
				lost = append(lost, space+" "+a.Path)
			}
			for range 7 {
				stray := attachstore.NewObjectID()
				s.must(os.WriteFile(filepath.Join(s.data, "attachments", space, stray), []byte("x"), 0o600))
				strays = append(strays, space+" "+stray)
			}
		}
		// 100: all the names of files fit in the last page.
		for _, size := range []int{2, 3, 100} {
			for _, only := range []string{"", one} {
				got := map[string]int{}
				c := attachmentCheck{data: s.data, database: s.target, space: only, pageSize: size,
					found: func(f attachmentFinding) error {
						k := f.Space + " " + f.Path + f.Name
						if got[k]++; got[k] > 1 {
							return errors.New("said twice: " + k) // or a page that comes again would never end
						}
						return nil
					}}
				sums, err := c.run(context.Background())
				s.must(err)
				want := map[string]int{}
				for _, k := range append(slices.Clone(lost), strays...) {
					if strings.HasPrefix(k, only) {
						want[k] = 1
					}
				}
				wantSums := attachmentTotals{files: 42, bytes: 42, onDisk: 28, found: 42}
				if only != "" {
					wantSums = attachmentTotals{files: 21, bytes: 21, onDisk: 14, found: 21}
				}
				if !maps.Equal(got, want) || sums != wantSums {
					t.Errorf("pages of %d, space %q: %+v, not %+v; %d said, not %d: %v", size, only, sums, wantSums, len(got), len(want), got)
				}
			}
		}
	})
}

// everything is every row of the tables of the attachments and every file, contents
// and all.
func (s *attSite) everything() string {
	s.t.Helper()
	var b strings.Builder
	for _, table := range []string{"attachments", "attachment_store", "attachment_sweep"} {
		rows, err := s.st.Q().Query(context.Background(), `SELECT * FROM `+table+` ORDER BY 1`)
		s.must(err)
		cols, err := rows.Columns()
		s.must(err)
		for rows.Next() {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			s.must(rows.Scan(ptrs...))
			fmt.Fprintln(&b, table, vals)
		}
		s.must(rows.Err())
		rows.Close()
	}
	dir := filepath.Join(s.data, "attachments")
	b.WriteString(tree(s.t, dir))
	s.must(filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		content, err := os.ReadFile(p)
		fmt.Fprintf(&b, "%s %x\n", p, sha256.Sum256(content))
		return err
	}))
	return b.String()
}

// No attachment and no record of one is changed, whatever the check finds.
func TestAttachmentsCheckChangesNothing(t *testing.T) {
	t.Parallel()
	eachAttSite(t, func(t *testing.T, s *attSite) {
		space := s.space()
		s.add(space, "whole", "whole")
		s.must(os.Remove(s.file(s.add(space, "gone", "gone"))))
		binned := s.add(space, "removed", "removed")
		s.remove(binned)
		s.write(space, "writing", "half")
		_, _, err := store.SweepRound(context.Background(), s.st.Q(), time.Now())
		s.must(err)
		s.must(os.WriteFile(filepath.Join(s.data, "attachments", space, attachstore.NewObjectID()), []byte("x"), 0o600))
		before := s.everything()
		s.check("--read")
		s.check("--json", "--space", space)
		if after := s.everything(); after != before {
			t.Errorf("something changed:\n%s\n%s", before, after)
		}
	})
}
