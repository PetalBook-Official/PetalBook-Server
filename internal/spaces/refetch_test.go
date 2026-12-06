package spaces

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space that follows a remote whose repository (.git) is gone from the
// server's copy, and whose directory is not (refetch.go). Every test runs on
// SQLite and, when PETALBOOK_TEST_POSTGRES is set, on PostgreSQL.

// lose removes the repository from the clone of a space that was made by
// evictable, lets edit change what is left of the work tree, and opens a
// manager as the server does at its start.
func (f *rm) lose(root string, edit func(root string), mods ...func(*Options)) {
	f.t.Helper()
	f.m.Close()
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		f.t.Fatal(err)
	}
	if edit != nil {
		edit(root)
	}
	f.m = f.open(append([]func(*Options){serving}, mods...)...)
}

// mineAndChanged adds a page only the lost tree has and changes another one.
func mineAndChanged(root string) {
	os.WriteFile(filepath.Join(root, "Mine.md"), []byte(pageFile("MINE000001", "Mine", "written here\n")), 0o644)
	os.WriteFile(filepath.Join(root, "Other.md"), []byte(pageFile("ETHR000001", "Other", "changed here\n")), 0o644)
}

func (f *rm) asides(id string) []string {
	ents, _ := os.ReadDir(filepath.Join(f.m.lostGitDir(), id))
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// keptRefs are the refs under refs/petalbook/unpushed/ of the clone in place.
func keptRefs(t *testing.T, root string) []string {
	t.Helper()
	out := runGit(t, root, "for-each-ref", "--format=%(refname)", "refs/petalbook/unpushed/")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func count(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Q().QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func refetchRows(t *testing.T, st *store.Store) int {
	return count(t, st, `SELECT COUNT(*) FROM audit_log WHERE kind = 'space_refetched'`)
}

func noticesTo(t *testing.T, st *store.Store, user string) int {
	return count(t, st, `SELECT COUNT(*) FROM notifications WHERE kind = 'space_refetched' AND user_id = ?`, user)
}

func (f *rm) remoteRow(id string) *store.Remote {
	f.t.Helper()
	r, err := store.GetRemote(ctx, f.st.Q(), id, store.RoleContent)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *rm) body(h *Handle, id string) string {
	f.t.Helper()
	p, err := h.Space.Get(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return p.Body
}

func TestARemoteSpaceWithoutGitIsRefetchedAndAnIdenticalTreeKeepsNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		tip := runGit(t, remote, "rev-parse", "main")
		f.lose(root, nil)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatalf("a space with a remote and no repository is refused: %v", err)
		}
		defer h.Release()
		if got := f.body(h, "SNAP000001"); got != "version 2\n" {
			t.Fatalf("%q", got)
		}
		if !hasGit(root) || runGit(t, root, "rev-parse", "HEAD") != tip {
			t.Fatal("the space is not at the remote's tip")
		}
		if refs := keptRefs(t, root); len(refs) != 0 {
			t.Fatalf("an identical tree kept %v", refs)
		}
		if len(f.asides(in.ID)) != 0 {
			t.Fatalf("the tree set aside is still there: %v", f.asides(in.ID))
		}
		if c := cacheOf(t, st, in.ID); c == store.CacheEvicted || c == "" {
			t.Fatalf("cache %q", c)
		}
		if r := f.remoteRow(in.ID); r.State != store.RemoteOK {
			t.Fatalf("the remote is %s (%s)", r.State, r.LastError)
		}
		// The owner is told once, with nothing kept.
		if refetchRows(t, st) != 1 || noticesTo(t, st, f.user.ID) != 1 {
			t.Fatalf("%d audit rows, %d notices", refetchRows(t, st), noticesTo(t, st, f.user.ID))
		}
		var payload string
		st.Q().QueryRow(ctx, `SELECT payload FROM notifications WHERE kind = 'space_refetched'`).Scan(&payload)
		var p struct {
			Space string
			Ref   string
			Files int
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil || p.Space != "Notes" || p.Ref != "" || p.Files != 0 {
			t.Fatalf("%s %v", payload, err)
		}
	})
}

func TestAnEmptyDirectoryWithoutGitIsRefetched(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, func(root string) {
			ents, _ := os.ReadDir(root)
			for _, e := range ents {
				os.RemoveAll(filepath.Join(root, e.Name()))
			}
		})
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if got := f.body(h, "SNAP000001"); got != "version 2\n" {
			t.Fatalf("%q", got)
		}
		if len(keptRefs(t, root)) != 0 || len(f.asides(in.ID)) != 0 || refetchRows(t, st) != 1 {
			t.Fatalf("%v %v %d", keptRefs(t, root), f.asides(in.ID), refetchRows(t, st))
		}
	})
}

func TestFilesOnlyInTheLostTreeAreKeptAsARescuedRefAndNeverPushed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		refsBefore := runGit(t, remote, "for-each-ref")
		f.lose(root, mineAndChanged)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		// The work tree is what the remote has: nothing of the lost tree is in it.
		if _, err := h.Space.Get("MINE000001"); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("a page of the lost tree is in the space: %v", err)
		}
		if got := f.body(h, "ETHR000001"); got != "other\n" {
			t.Fatalf("%q", got)
		}
		if runGit(t, root, "status", "--porcelain") != "" {
			t.Fatal("the work tree differs from the tip")
		}
		// It is kept in a ref, in the server's clone only.
		refs := keptRefs(t, root)
		if len(refs) != 1 {
			t.Fatalf("%v", refs)
		}
		if !strings.Contains(runGit(t, root, "show", refs[0]+":Mine.md"), "written here") || !strings.Contains(runGit(t, root, "show", refs[0]+":Other.md"), "changed here") {
			t.Fatal("the files of the lost tree are not in the ref")
		}
		if !strings.Contains(runGit(t, root, "show", refs[0]+":Tang/Snow.md"), "version 2") {
			t.Fatal("a file the lost tree lacks is not in the ref as the tip has it")
		}
		if len(f.asides(in.ID)) != 0 {
			t.Fatalf("the tree set aside outlived its ref: %v", f.asides(in.ID))
		}
		// Never pushed: the remote is where it was, and stays so through a push of its own.
		if got := runGit(t, remote, "for-each-ref"); got != refsBefore {
			t.Fatalf("the remote moved:\n%s\n%s", refsBefore, got)
		}
		if err := f.m.PullNow(ctx, in.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "After"}}}); err != nil {
			t.Fatal(err)
		}
		files := runGit(t, remote, "ls-tree", "-r", "--name-only", "main")
		if !strings.Contains(files, "After.md") || strings.Contains(files, "Mine.md") {
			t.Fatalf("%s", files)
		}
		if strings.Contains(runGit(t, remote, "for-each-ref"), "petalbook") {
			t.Fatal("the kept ref reached the remote")
		}
		// The remote says so, stays saying so, and the space is not evicted while the ref exists.
		r := f.remoteRow(in.ID)
		if r.State != store.RemoteError || r.ErrorKind != space.KindRescued || !strings.Contains(r.LastError, refs[0]) {
			t.Fatalf("%+v", r)
		}
		f.idle(72 * time.Hour)
		h.Release()
		if err := f.m.Evict(ctx, in.ID, EvictOptions{AdminRequest: true}); !errors.Is(err, ErrBusy) {
			t.Fatalf("a space with a rescued ref was evicted: %v", err)
		}
		if !exists(root) {
			t.Fatal("the clone went")
		}
	})
}

func TestAFileMissingFromTheLostTreeIsNotADeletion(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		tip := runGit(t, remote, "rev-parse", "main")
		// Only deletions: nothing is kept at all.
		f.lose(root, func(root string) {
			os.Remove(filepath.Join(root, "Other.md"))
			os.RemoveAll(filepath.Join(root, "Tang"))
		})
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if f.body(h, "ETHR000001") != "other\n" || f.body(h, "SNAP000001") != "version 2\n" {
			t.Fatal("a file the lost tree lacked is not there")
		}
		if len(keptRefs(t, root)) != 0 || runGit(t, remote, "rev-parse", "main") != tip {
			t.Fatal("a deletion was kept or pushed")
		}
		h.Release()
		// A deletion next to a file that is kept: the ref has the tip plus that file, and nothing taken away.
		f.lose(root, func(root string) {
			os.Remove(filepath.Join(root, "Other.md"))
			os.WriteFile(filepath.Join(root, "Mine.md"), []byte(pageFile("MINE000001", "Mine", "x\n")), 0o644)
		})
		h, err = f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		refs := keptRefs(t, root)
		if len(refs) != 1 {
			t.Fatalf("%v", refs)
		}
		if got := runGit(t, root, "diff", "--name-status", tip, refs[0]); got != "A\tMine.md" {
			t.Fatalf("the ref differs from the tip by %q", got)
		}
		if runGit(t, remote, "rev-parse", "main") != tip {
			t.Fatal("the remote moved")
		}
	})
}

func TestARestoreWithAJournalLeftOpensWritable(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"the directory is gone", "the repository is gone"} {
		t.Run(how, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := remoteManager(t, st)
				remote := filterBare(t)
				seedRemote(t, remote, 2)
				in, root := f.evictable(remote)
				_, state := f.m.paths(in.ID)
				// A change the lost clone had begun, from a commit the new clone does not have.
				journal := leftJournal()
				edit := func(root string) {
					if how == "the directory is gone" {
						os.RemoveAll(root)
					}
					if err := os.WriteFile(filepath.Join(state, "pending.journal"), journal, 0o644); err != nil {
						t.Fatal(err)
					}
					os.WriteFile(filepath.Join(state, "tx-5.blob"), []byte("staged"), 0o644)
				}
				f.lose(root, edit)
				// What the state directory holds when the space is opened again: the
				// restore has cleared it by then, not the open that follows.
				var mu sync.Mutex
				var atOpen []string
				f.m.opt.OpenHook = func(string) {
					mu.Lock()
					atOpen = append(atOpen, space.StateClean(state))
					mu.Unlock()
				}
				h, err := f.m.Open(ctx, f.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				mu.Lock()
				if len(atOpen) == 0 || atOpen[0] != "" {
					t.Fatalf("the journal of the clone that is gone was still there when the space opened: %q", atOpen)
				}
				mu.Unlock()
				if why := space.StateClean(state); why != "" {
					t.Fatal(why)
				}
				if _, err := os.Stat(filepath.Join(state, "tx-5.blob")); !os.IsNotExist(err) {
					t.Fatal("staged content of the lost clone is still there")
				}
				// Writable: not held up by a change it cannot take back.
				if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Written"}}}); err != nil {
					t.Fatalf("the space is refused changes: %v", err)
				}
				if !strings.Contains(runGit(t, remote, "ls-tree", "-r", "--name-only", "main"), "Written.md") {
					t.Fatal("the change was not pushed")
				}
				// The count is in what the owners are told, when they are.
				if how == "the repository is gone" {
					var detail string
					st.Q().QueryRow(ctx, `SELECT detail FROM audit_log WHERE kind = 'space_refetched'`).Scan(&detail)
					var d struct{ JournalRecords int }
					if err := json.Unmarshal([]byte(detail), &d); err != nil || d.JournalRecords != 3 {
						t.Fatalf("%s %v", detail, err)
					}
				}
			})
		})
	}
}

// leftJournal is what a clone that is gone left: a change begun from a commit
// no other clone has, naming a page it had written.
func leftJournal() []byte {
	return journalFile(
		`{"op":"rp","rev":"`+strings.Repeat("a", 40)+`"}`,
		`{"op":"x","tx":1,"pn":1}`,
		`{"op":"p","tx":1,"p":"Other.md","old":"`+strings.Repeat("c", 40)+`","rev":"`+strings.Repeat("d", 40)+`","d":"written\n"}`,
	)
}

// journalFile is a journal of these records, framed as the space writes them.
func journalFile(recs ...string) []byte {
	var b bytes.Buffer
	table := crc32.MakeTable(crc32.Castagnoli)
	for i, r := range recs {
		seq := uint64(i + 1)
		var sq [8]byte
		binary.BigEndian.PutUint64(sq[:], seq)
		sum := crc32.Update(crc32.Checksum(sq[:], table), table, []byte(r))
		fmt.Fprintf(&b, "%08x %08x %016x %s\n", len(r), sum, seq, r)
	}
	return b.Bytes()
}

func TestDraftsSurviveARefetchAndAreStaleWhenTheFileDiffers(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		base, err := h.Space.Get("ETHR000001")
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		d := store.Draft{SpaceID: in.ID, PageID: "ETHR000001", UserID: f.user.ID, BaseRev: base.Rev, Meta: `{"title":"Other"}`, Body: "my draft\n", Updated: f.clk.Now()}
		if _, err := store.PutDraft(ctx, st.Q(), d, "", time.Minute, time.Hour); err != nil {
			t.Fatal(err)
		}
		// Meanwhile the page moved on at the remote.
		push(t, remote, "Other.md", pageFile("ETHR000001", "Other", "moved on\n"))
		f.lose(root, mineAndChanged)
		h, err = f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		got, err := store.GetDraft(ctx, st.Q(), in.ID, "ETHR000001", f.user.ID)
		if err != nil || got.Body != "my draft\n" || got.BaseRev != base.Rev {
			t.Fatalf("%+v %v", got, err)
		}
		now, _ := h.Space.Get("ETHR000001")
		if now.Rev == got.BaseRev || now.Body != "moved on\n" {
			t.Fatalf("the draft is not behind the file: %+v", now)
		}
	})
}

func TestARefetchThatCannotReachTheRemoteKeepsTheTreeAsideAndBacksOff(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		down := func(o *Options) { o.FailFast = time.Hour }
		f := remoteManager(t, st, down)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged, down)
		f.r.setDown(true)
		_, err := f.m.Open(ctx, f.user, in.ID)
		var rf *RestoreFailed
		if !errors.As(err, &rf) {
			t.Fatalf("%v", err)
		}
		fetches := f.r.fetchCount()
		// The next request is answered at once, with when to come back, and does not try again.
		_, err = f.m.Open(ctx, f.user, in.ID)
		if !errors.As(err, &rf) || rf.RetryAfter <= 0 || f.r.fetchCount() != fetches {
			t.Fatalf("%v (retry after %v, %d fetches, were %d)", err, rf.RetryAfter, f.r.fetchCount(), fetches)
		}
		// Nothing was lost: the tree is aside, whole, and the space says evicted.
		aside := f.asides(in.ID)
		if len(aside) != 1 {
			t.Fatalf("%v", aside)
		}
		if b, err := os.ReadFile(filepath.Join(f.m.lostGitDir(), in.ID, aside[0], "Mine.md")); err != nil || !strings.Contains(string(b), "written here") {
			t.Fatalf("%q %v", b, err)
		}
		if exists(root) || cacheOf(t, st, in.ID) != store.CacheEvicted {
			t.Fatalf("the space is not evicted: %q", cacheOf(t, st, in.ID))
		}
		if r := f.remoteRow(in.ID); r.State != store.RemoteOffline {
			t.Fatalf("the remote is %s", r.State)
		}
		// What the index answers is still answered.
		ih, err := f.m.OpenIndex(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := pageIDs(t, ih.Space); len(got) != 2 {
			t.Fatalf("%v", got)
		}
		ih.Release()
		// The remote comes back and the back-off ends: the tree set aside is kept, then removed.
		f.r.setDown(false)
		f.m.opt.FailFast = time.Millisecond
		time.Sleep(20 * time.Millisecond)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if len(keptRefs(t, root)) != 1 || len(f.asides(in.ID)) != 0 {
			t.Fatalf("%v %v", keptRefs(t, root), f.asides(in.ID))
		}
	})
}

func TestARefetchFromARemoteWithoutTheBranchShowsAnError(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged)
		runGit(t, remote, "branch", "-m", "main", "elsewhere")
		_, err := f.m.Open(ctx, f.user, in.ID)
		var rf *RestoreFailed
		if !errors.As(err, &rf) || !strings.Contains(rf.Msg, "no branch main") {
			t.Fatalf("%v", err)
		}
		r := f.remoteRow(in.ID)
		if r.State != store.RemoteError || !strings.Contains(r.LastError, "no branch main") {
			t.Fatalf("%+v", r)
		}
		if len(f.asides(in.ID)) != 1 || exists(root) {
			t.Fatal("the tree set aside is not as it was left")
		}
	})
}

// The error a restore records for a missing branch lasts while the branch is
// missing, and a restore that then succeeds takes back exactly that: the space
// is OK again, in memory and in its row, and can be evicted again.
func TestAMissingBranchShowsAnErrorUntilARestoreSucceeds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
		runGit(t, remote, "branch", "-m", "main", "elsewhere")
		_, err := f.m.Open(ctx, f.user, in.ID)
		var rf *RestoreFailed
		if !errors.As(err, &rf) || !strings.Contains(rf.Msg, "no branch main") {
			t.Fatalf("%v", err)
		}
		if r := f.remoteRow(in.ID); r.State != store.RemoteError || !strings.Contains(r.LastError, "no branch main") {
			t.Fatalf("%+v", r)
		}
		if info, _ := f.m.List(ctx, f.user.ID); info[0].Sync != store.RemoteError {
			t.Fatalf("the list says %q", info[0].Sync)
		}
		runGit(t, remote, "branch", "-m", "elsewhere", "main")
		f.m.opt.FailFast = time.Millisecond
		time.Sleep(20 * time.Millisecond)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r := f.remoteRow(in.ID); r.State != store.RemoteOK || r.ErrorKind != "" || r.LastError != "" {
			t.Fatalf("the row still says %+v", r)
		}
		if rs, _ := h.Space.Remote(); rs.State != space.RemoteOK || rs.Error != "" {
			t.Fatalf("the space still says %+v", rs)
		}
		if info, _ := f.m.List(ctx, f.user.ID); info[0].Sync != store.RemoteOK && info[0].Sync != "" {
			t.Fatalf("the list says %q", info[0].Sync)
		}
		if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "After"}}}); err != nil {
			t.Fatal(err)
		}
		h.Release()
		f.idle(72 * time.Hour)
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatalf("a space restored after its branch came back is not evicted: %v", err)
		}
		if exists(root) {
			t.Fatal("the clone is still there")
		}
	})
}

// A restore that succeeds takes back only the error a missing branch left: an
// error that says something else stays.
func TestARestoreLeavesAnErrorItDidNotRecord(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, _ := f.evictable(remote)
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
		cur := f.remoteRow(in.ID)
		if err := store.UpdateRemoteStatus(ctx, st.Q(), in.ID, store.RoleContent, store.RemoteStatus{
			State: store.RemoteError, ErrorKind: space.KindClone, LastError: "Something else.", LastGood: cur.LastGood,
		}, f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if r := f.remoteRow(in.ID); r.State != store.RemoteError || r.LastError != "Something else." {
			t.Fatalf("%+v", r)
		}
	})
}

func TestRequestsDuringARefetchAnswerRestoring(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged)
		// The fetch is held below, so the restore stays in its fetching phase;
		// the wait only has to outlast getting there (100 ms did not always,
		// on a busy runner, and the answer said "waiting").
		f.m.opt.RestoreWait = 2 * time.Second
		f.r.mu.Lock()
		f.r.hold = make(chan struct{})
		hold := f.r.hold
		f.r.entered = make(chan struct{}, 8)
		f.r.mu.Unlock()
		_, err := f.m.Open(ctx, f.user, in.ID)
		var rs *RestoringError
		if !errors.As(err, &rs) || rs.Phase != "fetching" {
			t.Fatalf("want restoring in the fetching phase, got %v", err)
		}
		if info, _ := f.m.List(ctx, f.user.ID); info[0].Cache != "restoring" {
			t.Fatalf("the space says %q", info[0].Cache)
		}
		close(hold)
		f.r.mu.Lock()
		f.r.hold = nil
		f.r.mu.Unlock()
		deadline := time.Now().Add(10 * time.Second)
		for !hasGit(root) {
			if time.Now().After(deadline) {
				t.Fatal("the re-fetch did not go on")
			}
			time.Sleep(20 * time.Millisecond)
		}
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
	})
}

func TestARefetchCutShortAtEachStepEndsTheSameAtTheNextStart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"refetch:aside", "refetch:marked", "refetch:kept", "refetch:journal", "refetch:placed", "refetch:told"} {
		t.Run(step, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var crash string
				hook := func(o *Options) {
					o.EvictHook = func(s string) error {
						if s == crash {
							return errors.New("crash at " + s)
						}
						return nil
					}
				}
				f := remoteManager(t, st, hook)
				remote := filterBare(t)
				seedRemote(t, remote, 2)
				in, root := f.evictable(remote)
				refsBefore := runGit(t, remote, "for-each-ref")
				_, state := f.m.paths(in.ID)
				f.lose(root, func(root string) {
					mineAndChanged(root)
					os.WriteFile(filepath.Join(state, "pending.journal"), leftJournal(), 0o644)
				}, hook)
				crash = step
				if _, err := f.m.Open(ctx, f.user, in.ID); err == nil {
					t.Fatalf("the re-fetch did not stop at %s", step)
				}
				f.m.Close()
				crash = ""
				m2 := f.open(serving, hook)
				h, err := m2.Open(ctx, f.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				if got := f.body(h, "ETHR000001"); got != "other\n" {
					t.Fatalf("%q", got)
				}
				if _, err := h.Space.Get("MINE000001"); !errors.Is(err, space.ErrNotFound) {
					t.Fatalf("a page of the lost tree is in the space: %v", err)
				}
				if runGit(t, root, "status", "--porcelain") != "" {
					t.Fatal("the work tree differs from the tip")
				}
				refs := keptRefs(t, root)
				if len(refs) != 1 || !strings.Contains(runGit(t, root, "show", refs[0]+":Mine.md"), "written here") {
					t.Fatalf("%v", refs)
				}
				if ents, _ := os.ReadDir(filepath.Join(m2.lostGitDir(), in.ID)); len(ents) != 0 {
					t.Fatalf("%d trees are still set aside", len(ents))
				}
				if space.StateClean(state) != "" {
					t.Fatal("the journal is not empty")
				}
				if refetchRows(t, st) < 1 || noticesTo(t, st, f.user.ID) < 1 {
					t.Fatalf("%d audit rows, %d notices", refetchRows(t, st), noticesTo(t, st, f.user.ID))
				}
				if r := f.remoteRow(in.ID); r.State != store.RemoteError || r.ErrorKind != space.KindRescued {
					t.Fatalf("%+v", r)
				}
				if c := cacheOf(t, st, in.ID); c == store.CacheEvicted {
					t.Fatalf("cache %q", c)
				}
				if runGit(t, remote, "for-each-ref") != refsBefore {
					t.Fatal("the remote moved")
				}
			})
		})
	}
}

// A tree set aside is removed only when its ref resolves in the repository that
// is in place: here the ref is taken away by hand before the start finishes, and
// the start keeps the tree again (KeepTree is idempotent by name) before it
// removes it.
func TestAnAsideTreeWhoseRefIsGoneIsKeptAgainBeforeItIsRemoved(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var crash string
		hook := func(o *Options) {
			o.EvictHook = func(s string) error {
				if s == crash {
					return errors.New("crash at " + s)
				}
				return nil
			}
		}
		f := remoteManager(t, st, hook)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged, hook)
		crash = "refetch:placed"
		if _, err := f.m.Open(ctx, f.user, in.ID); err == nil {
			t.Fatal("no crash")
		}
		f.m.Close()
		refs := keptRefs(t, root)
		if len(refs) != 1 {
			t.Fatalf("%v", refs)
		}
		runGit(t, root, "update-ref", "-d", refs[0])
		crash = ""
		m2 := f.open(serving, hook)
		if got := keptRefs(t, root); len(got) != 1 || got[0] != refs[0] || !strings.Contains(runGit(t, root, "show", refs[0]+":Mine.md"), "written here") {
			t.Fatalf("the tree was not kept again: %v", got)
		}
		if ents, _ := os.ReadDir(filepath.Join(m2.lostGitDir(), in.ID)); len(ents) != 0 || refetchRows(t, st) != 1 {
			t.Fatalf("%d left, %d audit rows", len(ents), refetchRows(t, st))
		}
	})
}

// An entry of the lost tree that cannot be read does not stop the re-fetch: the
// rest is kept (names of any bytes too), the tree stays set aside as the only
// copy of that entry, the owners are told so once, and the starts that follow
// do nothing more, also after the notice was cleared.
func TestAnEntryThatCannotBeKeptLeavesTheTreeAsideAndIsToldOnce(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("a file cannot be made unreadable to root")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, func(root string) {
			mineAndChanged(root)
			os.WriteFile(filepath.Join(root, "new\nline.md"), []byte("a newline\n"), 0o644)
			os.WriteFile(filepath.Join(root, "caf\xe9.md"), []byte("not UTF-8\n"), 0o644)
			os.WriteFile(filepath.Join(root, "locked.md"), []byte("cannot be read\n"), 0)
		})
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatalf("one entry that cannot be read stops the re-fetch: %v", err)
		}
		refs := keptRefs(t, root)
		if len(refs) != 1 {
			t.Fatalf("%v", refs)
		}
		for p, want := range map[string]string{"Mine.md": "written here", "new\nline.md": "a newline", "caf\xe9.md": "not UTF-8"} {
			if !strings.Contains(runGit(t, root, "show", refs[0]+":"+p), want) {
				t.Fatalf("%q is not kept", p)
			}
		}
		aside := f.asides(in.ID)
		if len(aside) != 1 {
			t.Fatalf("the tree set aside went with an entry only it holds: %v", aside)
		}
		locked := filepath.Join(f.m.lostGitDir(), in.ID, aside[0], "locked.md")
		t.Cleanup(func() { os.Chmod(locked, 0o644) })
		if _, err := os.Lstat(locked); err != nil {
			t.Fatal(err)
		}
		r := f.remoteRow(in.ID)
		if r.State != store.RemoteError || r.ErrorKind != space.KindRescued || !strings.Contains(r.LastError, refs[0]) ||
			!strings.Contains(r.LastError, "could not be kept (locked.md)") || !strings.Contains(r.LastError, "lost-git/"+in.ID+"/"+aside[0]) {
			t.Fatalf("%+v", r)
		}
		var detail string
		st.Q().QueryRow(ctx, `SELECT detail FROM audit_log WHERE kind = 'space_refetched'`).Scan(&detail)
		var d struct {
			Unkept      int
			UnkeptPaths []string
			Asides      []struct {
				Name   string
				Unkept int
			}
		}
		if err := json.Unmarshal([]byte(detail), &d); err != nil || d.Unkept != 1 || len(d.UnkeptPaths) != 1 || d.UnkeptPaths[0] != "locked.md" ||
			len(d.Asides) != 1 || d.Asides[0].Name != aside[0] || d.Asides[0].Unkept != 1 {
			t.Fatalf("%s %v", detail, err)
		}
		// The owner clears the notice; two starts follow.
		if _, err := f.m.Sync(ctx, h); err != nil {
			t.Fatal(err)
		}
		h.Release()
		if r := f.remoteRow(in.ID); r.State != store.RemoteOK {
			t.Fatalf("the notice was not cleared: %+v", r)
		}
		for i := 0; i < 2; i++ {
			f.m.Close()
			f.m = f.open(serving)
			if refetchRows(t, st) != 1 || noticesTo(t, st, f.user.ID) != 1 {
				t.Fatalf("start %d: %d audit rows, %d notices", i, refetchRows(t, st), noticesTo(t, st, f.user.ID))
			}
			if r := f.remoteRow(in.ID); r.State != store.RemoteOK {
				t.Fatalf("start %d: the state was set again: %+v", i, r)
			}
			if got := f.asides(in.ID); len(got) != 1 || got[0] != aside[0] {
				t.Fatalf("start %d: %v", i, got)
			}
		}
	})
}

// A tree set aside that kept nothing is removed by the start after a stop that
// came after the clone was in place, whether or not the owners were told yet;
// they are told once.
func TestAnAsideTreeThatKeptNothingIsRemovedAtTheNextStart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"refetch:placed", "refetch:told"} {
		t.Run(step, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var crash string
				hook := func(o *Options) {
					o.EvictHook = func(s string) error {
						if s == crash {
							return errors.New("crash at " + s)
						}
						return nil
					}
				}
				f := remoteManager(t, st, hook)
				remote := filterBare(t)
				seedRemote(t, remote, 2)
				in, root := f.evictable(remote)
				f.lose(root, nil, hook)
				crash = step
				if _, err := f.m.Open(ctx, f.user, in.ID); err == nil {
					t.Fatalf("the re-fetch did not stop at %s", step)
				}
				f.m.Close()
				crash = ""
				m2 := f.open(serving, hook)
				if ents, _ := os.ReadDir(filepath.Join(m2.lostGitDir(), in.ID)); len(ents) != 0 {
					t.Fatalf("%d trees are still set aside", len(ents))
				}
				if len(keptRefs(t, root)) != 0 || refetchRows(t, st) != 1 || noticesTo(t, st, f.user.ID) != 1 {
					t.Fatalf("%v, %d audit rows, %d notices", keptRefs(t, root), refetchRows(t, st), noticesTo(t, st, f.user.ID))
				}
				if r := f.remoteRow(in.ID); r.State != store.RemoteOK {
					t.Fatalf("%+v", r)
				}
			})
		})
	}
}

// A tree set aside whose ref exists and whose removal fails is told about once:
// the starts that follow, also after an owner cleared the notice, write no
// audit row and no notification again and do not set the state again.
func TestATreeSetAsideIsToldAboutOnce(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("a removal cannot be made to fail for root")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var crash string
		hook := func(o *Options) {
			o.EvictHook = func(s string) error {
				if s == crash {
					return errors.New("crash at " + s)
				}
				return nil
			}
		}
		f := remoteManager(t, st, hook)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged, hook)
		crash = "refetch:told"
		if _, err := f.m.Open(ctx, f.user, in.ID); err == nil {
			t.Fatal("no crash")
		}
		f.m.Close()
		crash = ""
		if refetchRows(t, st) != 1 || len(keptRefs(t, root)) != 1 {
			t.Fatalf("%d audit rows, %v", refetchRows(t, st), keptRefs(t, root))
		}
		// The tree cannot be removed.
		dir := filepath.Join(f.m.lostGitDir(), in.ID)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		f.m = f.open(serving, hook)
		if refetchRows(t, st) != 1 || noticesTo(t, st, f.user.ID) != 1 || len(f.asides(in.ID)) != 1 {
			t.Fatalf("%d audit rows, %d notices, %v", refetchRows(t, st), noticesTo(t, st, f.user.ID), f.asides(in.ID))
		}
		// The owner clears the notice.
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Sync(ctx, h); err != nil {
			t.Fatal(err)
		}
		h.Release()
		if r := f.remoteRow(in.ID); r.State != store.RemoteOK {
			t.Fatalf("%+v", r)
		}
		for i := 0; i < 2; i++ {
			f.m.Close()
			f.m = f.open(serving, hook)
			if refetchRows(t, st) != 1 || noticesTo(t, st, f.user.ID) != 1 {
				t.Fatalf("start %d: %d audit rows, %d notices", i, refetchRows(t, st), noticesTo(t, st, f.user.ID))
			}
			if r := f.remoteRow(in.ID); r.State != store.RemoteOK {
				t.Fatalf("start %d: the state was set again: %+v", i, r)
			}
		}
		// Once it can be removed, it is.
		os.Chmod(dir, 0o755)
		f.m.Close()
		f.m = f.open(serving, hook)
		if got := f.asides(in.ID); len(got) != 0 || refetchRows(t, st) != 1 {
			t.Fatalf("%v, %d audit rows", got, refetchRows(t, st))
		}
	})
}

func TestTheStartDoesNotRecordADirectoryWithoutGitAsFull(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.m.Close()
		os.RemoveAll(filepath.Join(root, ".git"))
		// Recorded as a clone: the start sees what is on disk.
		f.m = f.open(serving)
		if c := cacheOf(t, st, in.ID); c != store.CacheEvicted {
			t.Fatalf("a directory with no repository is recorded %q at the start", c)
		}
		// Recorded as evicted, with the directory there: it is not whole.
		f.m.Close()
		f.m = f.open(serving)
		if c := cacheOf(t, st, in.ID); c != store.CacheEvicted {
			t.Fatalf("a directory with no repository is recorded %q at the start", c)
		}
		// A space with no remote is not touched.
		if exists(filepath.Join(f.dir, "lost-git")) {
			if ents, _ := os.ReadDir(filepath.Join(f.dir, "lost-git")); len(ents) != 0 {
				t.Fatal("something was set aside at the start")
			}
		}
	})
}

func TestARefetchWritesAnAuditRowAndTellsOnlyActiveOwners(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		editor := addUser(t, st, "U2", "editor")
		gone := addUser(t, st, "U3", "gone")
		if err := store.AddMember(ctx, st.Q(), in.ID, editor.ID, "editor", f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, st.Q(), in.ID, gone.ID, "owner", f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.SetDisabled(ctx, st.Q(), gone.ID, true); err != nil {
			t.Fatal(err)
		}
		f.lose(root, mineAndChanged)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if refetchRows(t, st) != 1 {
			t.Fatalf("%d audit rows", refetchRows(t, st))
		}
		if noticesTo(t, st, f.user.ID) != 1 || noticesTo(t, st, editor.ID) != 0 || noticesTo(t, st, gone.ID) != 0 {
			t.Fatalf("owner %d, editor %d, disabled owner %d", noticesTo(t, st, f.user.ID), noticesTo(t, st, editor.ID), noticesTo(t, st, gone.ID))
		}
		var detail string
		st.Q().QueryRow(ctx, `SELECT detail FROM audit_log WHERE kind = 'space_refetched'`).Scan(&detail)
		var d struct {
			Space string
			Ref   string
			Files int
		}
		if err := json.Unmarshal([]byte(detail), &d); err != nil || d.Space != in.ID || d.Files != 2 || !strings.HasPrefix(d.Ref, "refs/petalbook/unpushed/") {
			t.Fatalf("%s %v", detail, err)
		}
	})
}

func TestPurgingASpaceRemovesWhatWasSetAsideForIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRbFix(t, st)
		f.m.SetRecycleDays(func(context.Context) (int, error) { return 30, nil })
		a := f.fullSpace("olive", "edith", "mia")
		b := f.fullSpaceNamed("p1", "p2", "p3", "Second")
		aside := func(id string) string {
			return filepath.Join(f.m.lostGitDir(), id, "20261201-100000-abcdef", "Mine.md")
		}
		for _, id := range []string{a.ID, b.ID} {
			if err := os.MkdirAll(filepath.Dir(aside(id)), 0o755); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(aside(id), []byte("x"), 0o644)
		}
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), a.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// In the bin it is kept: restoring the space gives it back.
		if !pathExists(aside(a.ID)) {
			t.Fatal("what was set aside went when the space went to the bin")
		}
		f.advance(31 * 24 * time.Hour)
		if n, err := f.m.PurgeExpired(ctx); err != nil || n != 1 {
			t.Fatalf("%d %v", n, err)
		}
		f.noItem(item.ID)
		if pathExists(filepath.Join(f.m.lostGitDir(), a.ID)) {
			t.Fatal("what was set aside for a purged space is left")
		}
		if !pathExists(aside(b.ID)) {
			t.Fatal("purging a space removed what was set aside for another")
		}
	})
}
