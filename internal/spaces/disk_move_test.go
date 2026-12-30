package spaces

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments on the server's disk that move into the space's attachment repository
// (disk_move.go). A process killed at each step is disk_move_kill_test.go.

// moveNet is the network of a move: what a push meets.
type moveNet struct {
	gitstore.Runner
	mu     sync.Mutex
	on     func(dir string, push int) (before, after string) // what Git says instead, before or after the push was made
	pushes int
	fetch  func(dir string, args []string) string // what Git says instead of fetching
}

func (n *moveNet) setFetch(fetch func(dir string, args []string) string) {
	n.mu.Lock()
	n.fetch = fetch
	n.mu.Unlock()
}

func (n *moveNet) set(on func(dir string, push int) (string, string)) {
	n.mu.Lock()
	n.on, n.pushes = on, 0
	n.mu.Unlock()
}

func (n *moveNet) Run(cx context.Context, cmd gitstore.Cmd) (string, string, error) {
	var before, after string
	switch sub, _ := gitstore.Subcommand(cmd.Args); sub {
	case "push":
		n.mu.Lock()
		if n.pushes++; n.on != nil {
			before, after = n.on(cmd.Dir, n.pushes)
		}
		n.mu.Unlock()
	case "fetch":
		n.mu.Lock()
		if n.fetch != nil {
			before = n.fetch(cmd.Dir, cmd.Args)
		}
		n.mu.Unlock()
	}
	if before != "" {
		return "", before, errors.New("exit status 128")
	}
	out, errOut, err := n.Runner.Run(cx, cmd)
	if after != "" && err == nil {
		return "", after, errors.New("exit status 128")
	}
	return out, errOut, err
}

const (
	netGone = "fatal: unable to access 'https://example.test/x.git/': Could not resolve host: example.test"
	netCut  = "fatal: the remote end hung up unexpectedly"
)

// diskMoveFixture is a space with attachments on the disk and the two repositories it is to have.
type diskMoveFixture struct {
	*diskFixture
	remote, aRemote string
	clock           *gateClock
	net             *moveNet
	hook            atomic.Pointer[func(step string) error]
	want            map[string]string
	removed         string
	mods            []func(*Options)
	log             lockedLog
}

func newDiskMove(t *testing.T, st *store.Store, mod ...func(*Options)) *diskMoveFixture {
	t.Helper()
	f := &diskMoveFixture{clock: &gateClock{}, net: &moveNet{}, want: map[string]string{}}
	f.mods = append([]func(*Options){onDisk, serving, func(o *Options) {
		f.net.Runner = o.RemoteRunner
		o.RemoteRunner = f.net
		o.PushRetry = []time.Duration{}
		o.Logger = slog.New(slog.NewTextHandler(&f.log, &slog.HandlerOptions{Level: slog.LevelWarn}))
		o.AssetsHook = func(s string) error {
			if h := f.hook.Load(); h != nil {
				return (*h)(s)
			}
			return nil
		}
	}}, mod...)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(f.log.String())
		}
	})
	f.diskFixture = newDiskFixture(t, st)
	noCooldown(t, st)
	f.restart()
	f.add("a.png", "AAA")
	f.add("b.png", "BBBB")
	f.add("c.png", "CCCCC")
	f.removed = f.put("removed.png", "REMOVED")
	f.remove(f.removed)
	f.remote, f.aRemote = filterBare(t), filterBare(t)
	return f
}

// named is the path of the attachment that was added as name.
func (f *diskMoveFixture) named(name string) string {
	f.t.Helper()
	base, ext, _ := strings.Cut(name, ".")
	for rel := range f.want {
		if b := filepath.Base(rel); strings.HasPrefix(b, base) && strings.HasSuffix(b, "."+ext) {
			return rel
		}
	}
	f.t.Fatalf("no attachment %s", name)
	return ""
}

func (f *diskMoveFixture) add(name, data string) string {
	f.t.Helper()
	rel := f.put(name, data)
	f.want[rel] = data
	return rel
}

func (f *diskMoveFixture) at(hook func(step string) error) {
	if hook == nil {
		f.hook.Store(nil)
		return
	}
	f.hook.Store(&hook)
}

// once runs fn the first time the move reaches step.
func (f *diskMoveFixture) once(step string, fn func() error) {
	var once sync.Once
	f.at(func(s string) (err error) {
		if s == step {
			once.Do(func() { err = fn() })
		}
		return err
	})
}

// restart stops the server and starts it again.
func (f *diskMoveFixture) restart() {
	f.t.Helper()
	f.h.Release()
	f.clock.mu.Lock()
	f.clock.due = nil
	f.clock.mu.Unlock()
	f.rm.reopen(f.clock.options, f.mods...)
	h, err := f.m.Open(ctx, f.user, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.h = h
}

func (f *diskMoveFixture) request() ConnectRequest {
	req := fileTokenReq(f.remote)
	req.UserID = f.user.ID
	req.Attachments = &ConnectAttachments{URL: "file://" + f.aRemote}
	return req
}

// connect connects the text, with the attachments to follow.
func (f *diskMoveFixture) connect(req ConnectRequest) {
	f.t.Helper()
	if _, _, err := f.m.StartConnect(ctx, f.h, req); err != nil {
		f.t.Fatal(err)
	}
	if j := f.connectJob(f.in.ID, ended); j.State != store.JobDone {
		f.t.Fatalf("the connection ended %s: %q %+v", j.State, j.Error, j.Failed)
	}
}

// job is the move, waited for until it is as wanted.
func (f *diskMoveFixture) job(want func(*store.Job) bool) *store.Job {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		if j, err := store.LastJobOf(ctx, f.st.Q(), MoveKind, f.in.ID); err == nil {
			return waitJob(f.t, f.m, j.ID, want)
		} else if time.Now().After(deadline) {
			f.t.Fatalf("no move was started: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *diskMoveFixture) waits(attempt int) *store.Job {
	f.t.Helper()
	j := f.job(func(j *store.Job) bool { return ended(j) || waitsAgain(j) && j.Attempt == attempt })
	if ended(j) {
		f.t.Fatalf("the move ended %s in run %d: %q %+v", j.State, j.Attempt, j.Error, j.Failed)
	}
	return j
}

func (f *diskMoveFixture) failed(code string) *store.Job {
	f.t.Helper()
	j := f.job(ended)
	if j.State != store.JobFailed || failCode(j) != code {
		f.t.Fatalf("the move ended %s %q: %q %+v", j.State, failCode(j), j.Error, j.Failed)
	}
	return j
}

func (f *diskMoveFixture) place() string {
	f.t.Helper()
	p, err := store.SpaceAttachments(ctx, f.st.Q(), f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// readsAll checks that every file reads the same for a member and for a reader of public pages.
func (f *diskMoveFixture) readsAll() {
	f.t.Helper()
	for rel, data := range f.want {
		f.reads(rel, data)
		fl, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel)
		if err != nil {
			f.t.Fatalf("%s for a reader: %v", rel, err)
		}
		b, _ := io.ReadAll(fl)
		fl.Close()
		if string(b) != data {
			f.t.Fatalf("%s reads %q for a reader", rel, b)
		}
	}
}

// stays checks that the space is on the disk as it was.
func (f *diskMoveFixture) stays() {
	f.t.Helper()
	if p := f.place(); p != store.AttachmentsDisk {
		f.t.Fatalf("the attachments are kept in %s", p)
	}
	if live, _ := checkDisk(f.t, f.st, f.dir, false); live != len(f.want) {
		f.t.Fatalf("%d files on the disk, not %d", live, len(f.want))
	}
	f.readsAll()
}

// moved waits for the move and checks that everything went, and that the disk is free of it.
func (f *diskMoveFixture) moved() {
	f.t.Helper()
	if j := f.job(ended); j.State != store.JobDone || len(j.Failed) != 0 || j.Done != j.Total || j.BytesDone != j.BytesTotal {
		f.t.Fatalf("the move ended %s, %d of %d: %q %+v", j.State, j.Done, j.Total, j.Error, j.Failed)
	}
	f.inRepository()
}

func (f *diskMoveFixture) inRepository() {
	f.t.Helper()
	if mode, err := f.m.AssetsMode(ctx, f.in.ID); err != nil || mode != "repository" {
		f.t.Fatal(mode, err)
	}
	f.readsAll()
	// The remote has every file with its contents, and the space's own has none in any commit.
	for rel, data := range f.want {
		if got := runGit(f.t, f.aRemote, "show", "main:"+below(rel)); got != data {
			f.t.Fatalf("%s is %q on the remote", rel, got)
		}
	}
	if err := f.h.Space.Flush(); err != nil {
		f.t.Fatal(err)
	}
	if out := runGit(f.t, f.remote, "log", "--all", "--format=", "--name-only"); strings.Contains(out, "assets/") {
		f.t.Fatalf("attachments in the history of the notes:\n%s", out)
	}
	if got := runGit(f.t, f.remote, "show", "main:.gitignore"); !strings.Contains("\n"+got+"\n", "\n/assets/\n") {
		f.t.Fatalf(".gitignore: %q", got)
	}
	// A minute later the disk has only what is in its 30 days.
	pass(f.t, f.st, f.clk, 2*time.Minute)
	f.m.SweepAttachments(ctx)
	if live, _ := checkDisk(f.t, f.st, f.dir, true); live != 0 {
		f.t.Fatalf("%d files stayed on the disk", live)
	}
	f.readsAll()
}

func TestAttachmentsOnTheDiskFollowTheConnection(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		req := f.request()
		req.Attachments = nil
		var stay *AttachmentsStayError
		if _, _, err := f.m.StartConnect(ctx, f.h, req); !errors.As(err, &stay) || stay.Files != 3 || stay.Bytes != 12 {
			t.Fatalf("%v", err)
		}
		f.nothingMade()
		f.connect(f.request())
		f.moved()
		// The undo of a file removed on the disk before.
		rs, err := f.h.Space.Assets().(backend).Removals(ctx)
		if err != nil || len(rs) != 1 || rs[0].Rel != below(f.removed) {
			t.Fatalf("%+v %v", rs, err)
		}
		if _, err := f.h.Space.Assets().(backend).Restore(ctx, []space.AssetRestore{{Rel: rs[0].Rel, Commit: rs[0].Commit, Removal: rs[0].Removal}}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{Name: "Bo"}); err != nil {
			t.Fatal(err)
		}
		f.want[f.removed] = "REMOVED"
		f.readsAll()
		if !hasFile(t, f.aRemote, below(f.removed)) {
			t.Fatal("a file that was put back is not on the remote")
		}
		if live, removed := checkDisk(t, st, f.dir, false); live+removed != 0 {
			t.Fatalf("%d live and %d removed on the disk", live, removed)
		}
		// And everything after a restart, and an upload.
		f.restart()
		f.add("later.png", "LATER")
		f.readsAll()
	})
}

// nothingMade: a refusal left the space, its rows and its repositories as they were.
func (f *diskMoveFixture) nothingMade() {
	f.t.Helper()
	for _, role := range []string{store.RoleContent, store.RoleAssets} {
		if r, err := store.GetRemote(ctx, f.st.Q(), f.in.ID, role); err == nil && r.URL != "" {
			f.t.Fatalf("%s: %+v", role, r)
		}
	}
	for _, kind := range []string{store.JobRemoteConnect, MoveKind, StorageMoveKind} {
		if j, err := store.LastJobOf(ctx, f.st.Q(), kind, f.in.ID); err == nil {
			f.t.Fatalf("a job was made: %+v", j)
		}
	}
	for _, r := range []string{f.remote, f.aRemote} {
		if got := remoteFiles(f.t, r); len(got) != 0 {
			f.t.Fatal(got)
		}
	}
	if x, _ := filepath.Glob(f.m.assetsDir(f.in.ID) + "*"); len(x) != 0 {
		f.t.Fatal(x)
	}
	f.stays()
}

func TestAttachmentsStayOnTheDiskUntilTheyGetARepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		req := f.request()
		req.Attachments = &ConnectAttachments{Stay: true}
		f.connect(req)
		f.stays()
		f.add("more.png", "MORE")
		if err := f.h.Space.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.aRemote)); err != nil {
			t.Fatal(err)
		}
		f.moved()
	})
}

func TestWhatADiskMoveRefusesLeavesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		same := f.request()
		same.Attachments = &ConnectAttachments{URL: same.URL}
		away := f.request()
		away.Attachments = &ConnectAttachments{URL: "file://" + f.aRemote + "-none"}
		made := f.request()
		made.Attachments = &ConnectAttachments{Name: "x"}
		for name, req := range map[string]ConnectRequest{"the same repository": same, "one that is not there": away, "one to be made with a token": made} {
			if _, _, err := f.m.StartConnect(ctx, f.h, req); err == nil {
				t.Fatalf("%s was taken", name)
			}
			f.nothingMade()
		}
		// Somebody's files.
		other := filterBare(t)
		push(t, other, "holiday.jpg", "HOLIDAY")
		req := f.request()
		req.Attachments.URL = "file://" + other
		if _, _, err := f.m.StartConnect(ctx, f.h, req); !errors.Is(err, ErrAssetsConflict) {
			t.Fatal(err)
		}
		f.nothingMade()
	})
}

// A space without attachments takes over the files of a repository, also those that
// another space moved there before.
func TestASpaceOnTheDiskTakesOverARepositoryOfAnother(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		f.connect(f.request())
		f.moved()
		had := remoteFiles(t, f.aRemote)
		f.h.Release()
		it, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.PurgeItem(ctx, store.AllTenants(), it.ID); err != nil {
			t.Fatal(err)
		}
		f.m.WaitPurges(ctx)
		f.in, f.h = f.space("Again")
		f.connect(f.request())
		if j := f.job(ended); j.State != store.JobDone {
			t.Fatalf("%s %q", j.State, j.Error)
		}
		if got := remoteFiles(t, f.aRemote); len(got) != 3 || strings.Join(got, " ") != strings.Join(had, " ") {
			t.Fatalf("%q, not %q", got, had)
		}
		f.readsAll()
	})
}

func TestTheNetworkFailsAroundAPushOfADiskMove(t *testing.T) {
	defer assetrepoChunk(4)() // a commit for each file
	for _, db := range storetest.Backends() {
		for name, say := range map[string][2]string{"before": {netGone, ""}, "after": {"", netCut}} {
			t.Run(db+"/"+name, func(t *testing.T) {
				f := newDiskMove(t, storetest.Open(t, db))
				f.net.set(func(dir string, n int) (string, string) {
					if strings.HasPrefix(dir, f.m.assetsDir(f.in.ID)) && n >= 3 { // the text, one commit
						return say[0], say[1]
					}
					return "", ""
				})
				f.connect(f.request())
				f.waits(1)
				v, err := f.m.AssetsRemote(ctx, f.h)
				if err != nil || v.Move == nil || v.Move.State != MoveCopying || v.Move.NotBefore.IsZero() {
					t.Fatalf("%+v %v", v, err)
				}
				// It goes on as if nothing were: uploads, a removal, an undo.
				f.add("meanwhile.png", "MEANWHILE")
				gone := f.named("a.png")
				f.remove(gone)
				delete(f.want, "assets/"+below(gone))
				if err := f.restore(f.removed); err != nil {
					t.Fatal(err)
				}
				f.want[f.removed] = "REMOVED"
				f.stays()
				f.restart()
				f.stays()
				f.net.set(nil)
				f.clock.pass()
				f.moved()
				if hasFile(t, f.aRemote, below(gone)) {
					t.Fatal("a removed file is in the repository")
				}
			})
		}
	}
}

func TestAStopAtEachStepOfADiskMoveLosesNothing(t *testing.T) {
	defer assetrepoChunk(4)()
	for _, db := range storetest.Backends() {
		for _, step := range []string{"started", "copied", "copied-all", "switching", "pushed", "checked", "left"} {
			t.Run(db+"/"+step, func(t *testing.T) {
				f := newDiskMove(t, storetest.Open(t, db))
				hit := make(chan struct{})
				f.once(step, func() error { close(hit); return ErrMoveCrash })
				f.connect(f.request())
				<-hit
				f.readsAll()
				f.at(nil)
				f.restart()
				f.readsAll()
				f.moved()
			})
		}
	}
}

func TestChangesDuringTheSwitchOfADiskMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		a, b := f.named("a.png"), f.named("b.png")
		type upload struct {
			as  space.Asset
			err error
		}
		uploaded := make(chan upload, 1)
		f.once("checked", func() error {
			f.remove(a)
			f.remove(b)
			if err := f.restore(b); err != nil {
				return err
			}
			go func() {
				as, err := f.h.Space.PutAsset(space.Author{}, f.page, "during.png", []byte("DURING"))
				uploaded <- upload{as, err}
			}()
			return nil
		})
		f.connect(f.request())
		delete(f.want, a)
		up := <-uploaded
		if up.err != nil {
			t.Fatal(up.err)
		}
		f.want[up.as.Rel] = "DURING"
		f.moved()
		if hasFile(t, f.aRemote, below(a)) {
			t.Fatal("a removed file is in the repository")
		}
	})
}

func TestAFileTheHostRefusesEndsADiskMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		hook := filepath.Join(f.aRemote, "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'error: GH001: Large files detected.' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.connect(f.request())
		f.failed(codeAttachmentTooLarge)
		f.stays()
		f.restart()
		f.stays()
		if err := os.Remove(hook); err != nil {
			t.Fatal(err)
		}
		if _, started, err := f.m.StartMoveTo(ctx, f.h, ToRepository, f.user.ID, ""); err != nil || !started {
			t.Fatal(started, err)
		}
		f.moved()
	})
}

func TestADamagedFileEndsADiskMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		b := f.named("b.png")
		if err := os.WriteFile(f.fileOf(b), []byte("XXXX"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.connect(f.request())
		f.failed(codeAttachmentMissing)
		if p := f.place(); p != store.AttachmentsDisk {
			t.Fatal(p)
		}
		if hasFile(t, f.aRemote, below(b)) {
			t.Fatal("a damaged file was pushed")
		}
		if err := os.WriteFile(f.fileOf(b), []byte("BBBB"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.m.StartMoveTo(ctx, f.h, ToRepository, f.user.ID, ""); err != nil {
			t.Fatal(err)
		}
		f.moved()
	})
}

func TestWhoMayNoLongerEndsADiskMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var no atomic.Bool
		f := newDiskMove(t, st)
		f.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return !no.Load(), nil })
		f.once("copied-all", func() error { no.Store(true); return nil })
		f.connect(f.request())
		if j := f.job(ended); j.State != store.JobFailed {
			t.Fatal(j.State)
		}
		f.stays()
	})
}

func TestTwoDiskMovesAreOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		held, let := make(chan struct{}), make(chan struct{})
		f.once("copied", func() error { close(held); <-let; return nil })
		f.connect(f.request())
		<-held
		if _, started, err := f.m.StartMoveTo(ctx, f.h, ToRepository, f.user.ID, ""); err == nil && started {
			t.Error("a second move was started")
		}
		f.m.startPendingMove(ctx, f.in.ID, "", "")
		if _, err := f.m.StartStorageMove(ctx, MoveRequest{SpaceID: f.in.ID, To: ModeServer, By: f.user.ID}); err == nil {
			t.Error("the space was moved during it")
		}
		close(let)
		f.moved()
	})
}

func TestADeletedSpaceTakesItsMoveUpAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		f.net.set(func(dir string, n int) (string, string) {
			if strings.HasPrefix(dir, f.m.assetsDir(f.in.ID)) {
				return netGone, ""
			}
			return "", ""
		})
		f.connect(f.request())
		f.waits(1)
		f.h.Release()
		it, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if j := f.job(ended); j.State != store.JobCancelled {
			t.Fatal(j.State)
		}
		if live, _ := checkDisk(t, st, f.dir, false); live != 3 {
			t.Fatal(live)
		}
		f.net.set(nil)
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), it.ID, ""); err != nil {
			t.Fatal(err)
		}
		if f.h, err = f.m.Open(ctx, f.user, f.in.ID); err != nil {
			t.Fatal(err)
		}
		f.readsAll()
		f.job(func(j *store.Job) bool { return j.State != store.JobCancelled })
		f.moved()
	})
}

// The failure names the file and its size, whether the host does or only says no.
func TestTheFileTheHostRefusesIsNamed(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"by its path": `git diff-tree -r --name-only --root "$new" | grep -q 'big-' && {
				echo "error: File $(git diff-tree -r --name-only --root "$new" | grep 'big-') is 120.00 MB; this exceeds the file size limit of 100.00 MB" >&2; exit 1; }`,
		"by its contents": `git diff-tree -r --root "$new" | grep -q 'big-' && {
				echo "You are attempting to check in one or more blobs which exceed the 100MiB limit: $(git diff-tree -r --root "$new" | grep 'big-' | cut -d' ' -f4) File size limit" >&2; exit 1; }`,
		"not at all": `git diff-tree -r --name-only --root "$new" | grep -q 'big-' && { echo "file size limit" >&2; exit 1; }`,
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newDiskMove(t, st)
				big := f.add("big.bin", strings.Repeat("B", 1500))
				f.add("longer.bin", strings.Repeat("L", 9000))
				hook := "#!/bin/sh\nwhile read old new ref; do\n" + script + "\ndone\nexit 0\n"
				if err := os.WriteFile(filepath.Join(f.aRemote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
					t.Fatal(err)
				}
				f.connect(f.request())
				j := f.failed(codeAttachmentTooLarge)
				if fl := j.Failed[0]; fl.Path != big || fl.Bytes != 1500 || !strings.Contains(fl.Error, below(big)) || !strings.Contains(fl.Error, "1.5 kB") {
					t.Fatalf("%+v", fl)
				}
				v, err := f.m.AssetsRemote(ctx, f.h)
				if err != nil || v.Move.Path != big || v.Move.PathBytes != 1500 {
					t.Fatalf("%+v %v", v.Move, err)
				}
				f.stays()
				// Without it the rest goes.
				f.remove(big)
				delete(f.want, big)
				if _, started, err := f.m.StartMoveTo(ctx, f.h, ToRepository, f.user.ID, ""); err != nil || !started {
					t.Fatal(started, err)
				}
				f.moved()
			})
		})
	}
}

func TestADisconnectedSpaceKeepsItsAttachmentsOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		if err := os.WriteFile(filepath.Join(f.aRemote, "hooks", "pre-receive"), []byte("#!/bin/sh\necho 'File size limit exceeded' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.connect(f.request())
		f.failed(codeAttachmentTooLarge)
		if err := f.m.Disconnect(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		f.stays()
		if _, err := store.GetRemote(ctx, st.Q(), f.in.ID, store.RoleAssets); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		f.restart()
		f.stays()
	})
}

func TestABackupDuringADiskMoveFindsItsFiles(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		dir, err := f.m.attachStore(ctx)
		if err != nil {
			t.Fatal(err)
		}
		backup, err := dir.ShareDeletes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{} // the rows a backup copied before the move
		for rel, data := range f.want {
			files[f.fileOf(rel)] = data
		}
		f.connect(f.request())
		if j := f.job(ended); j.State != store.JobDone {
			t.Fatalf("%s %q", j.State, j.Error)
		}
		pass(t, st, f.clk, 2*time.Minute)
		time.Sleep(200 * time.Millisecond)
		for file, data := range files {
			if b, err := os.ReadFile(file); err != nil || string(b) != data {
				t.Fatalf("a file of the backup: %q %v", b, err)
			}
		}
		f.readsAll()
		if err := backup.Release(); err != nil {
			t.Fatal(err)
		}
		f.inRepository()
	})
}

func runJobs(m *Manager, st *store.Store) {
	r := jobs.New(jobs.Options{Store: st})
	m.UseJobs(r)
	r.Start()
}

// diskSpace is a space of the environment's person with an attachment on the disk.
func (e *ghEnv) diskSpace(name string) (string, string) {
	e.t.Helper()
	in, err := e.m.Create(ctx, e.user.ID, name)
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := e.m.Open(ctx, e.user, in.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer h.Release()
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A page"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	as, err := h.Space.PutAsset(space.Author{}, p.ID, "a.png", []byte("AAA"))
	if err != nil {
		e.t.Fatal(err)
	}
	return in.ID, as.Rel
}

func (e *ghEnv) readsIn(m *Manager, id, rel, data string) {
	e.t.Helper()
	h, err := m.Open(ctx, e.user, id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer h.Release()
	if body, _, err := readAsset(e.t, h.Space, rel); err != nil || body != data {
		e.t.Fatalf("%s reads %q %v", rel, body, err)
	}
}

// attachmentsMoved waits until the space's attachments are in their repository.
func (e *ghEnv) attachmentsMoved(id string) *store.Remote {
	e.t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if p, err := store.SpaceAttachments(ctx, e.st.Q(), id); err == nil && p == store.AttachmentsGit {
			break
		} else if time.Now().After(end) {
			j, _ := store.LastJobOf(ctx, e.st.Q(), MoveKind, id)
			e.t.Fatalf("the attachments did not move: %q %v %+v", p, err, j)
		}
	}
	row, err := store.GetRemote(ctx, e.st.Q(), id, store.RoleAssets)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

func TestASpaceOnTheDiskMovesToAnOrganizationWithItsAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newMoveEnv(t, st, "")
		onDisk(e.opt)
		e.m = e.restart()
		runJobs(e.m, st)
		id, rel := e.diskSpace("Notes")
		pl, err := e.m.PlanMove(ctx, id, ModeTenant)
		if err != nil || pl.Attachments != AttachmentsMove || pl.Files != 1 || pl.FileBytes != 3 {
			t.Fatalf("%+v %v", pl, err)
		}
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: id, To: ModeTenant, By: e.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		if j = jobEnded(t, e.m, j.ID); j.State != store.JobDone {
			t.Fatalf("%s %q", j.State, j.Error)
		}
		row := e.attachmentsMoved(id)
		if row.TargetID != "TG1" {
			t.Fatalf("%+v", row)
		}
		e.readsIn(e.m, id, rel, "AAA")
		if !hasFile(t, e.f.BareDir("kazuhahub/"+strings.TrimSuffix(filepath.Base(row.URL), ".git")), below(rel)) {
			t.Fatal("the file is not in the repository")
		}
		e.noLeak()
	})
}

func TestASpaceOnTheDiskMovesToAPlaceWithoutRoomForItsAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newMoveEnv(t, st, "")
		onDisk(e.opt)
		e.m = e.restart()
		runJobs(e.m, st)
		noCooldown(t, st)
		e.m.SetAssetsPolicy(func(context.Context, string) (AssetsPolicy, error) {
			return AssetsPolicy{Default: "space", Allowed: []string{"space", "repository"}}, nil
		})
		id, rel := e.diskSpace("Notes")
		req := MoveRequest{SpaceID: id, To: ModeTenant, By: e.user.ID}
		var stay *AttachmentsStayError
		if _, err := e.m.StartStorageMove(ctx, req); !errors.As(err, &stay) || stay.Files != 1 || stay.Bytes != 3 {
			t.Fatal(err)
		}
		if j, err := store.LastJobOf(ctx, st.Q(), StorageMoveKind, id); err == nil {
			t.Fatalf("%+v", j)
		}
		req.Stay = true
		for _, to := range []string{ModeTenant, ModeServer} {
			req.To = to
			j, err := e.m.StartStorageMove(ctx, req)
			if err != nil {
				t.Fatal(to, err)
			}
			if j = jobEnded(t, e.m, j.ID); j.State != store.JobDone {
				t.Fatalf("%s: %s %q", to, j.State, j.Error)
			}
			if p, err := store.SpaceAttachments(ctx, st.Q(), id); err != nil || p != store.AttachmentsDisk {
				t.Fatal(to, p, err)
			}
			if _, err := store.GetRemote(ctx, st.Q(), id, store.RoleAssets); !errors.Is(err, store.ErrNotFound) {
				t.Fatal(to, err)
			}
			e.readsIn(e.m, id, rel, "AAA")
		}
	})
}

// A connection at a provider makes the second repository by itself.
func TestAConnectionMakesTheRepositoryForTheAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st, onDisk)
		runJobs(e.m, st)
		e.claimMine()
		id, rel := e.diskSpace("Notes")
		e.f.AddRepo("tang", "notes", true)
		h, err := e.m.Open(ctx, e.user, id)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if _, _, err := e.m.StartConnect(ctx, h, ConnectRequest{URL: e.f.URL + "/tang/notes.git", CredType: CredConnection, Provider: store.ProviderGitHub, Via: "app", UserID: e.user.ID}); err != nil {
			t.Fatal(err)
		}
		row := e.attachmentsMoved(id)
		if !strings.HasSuffix(strings.TrimSuffix(row.URL, ".git"), "/tang/notes-assets") {
			t.Fatal(row.URL)
		}
		e.readsIn(e.m, id, rel, "AAA")
		if !hasFile(t, e.f.BareDir("tang/notes-assets"), below(rel)) || hasFile(t, e.f.BareDir("tang/notes"), rel) {
			t.Fatal("the file is not where it belongs")
		}
		// No reminder of a repository the space uses.
		if left, err := store.ListRepoLeftovers(ctx, st.Q(), store.ProviderGitHub, e.user.ID); err != nil || len(left) != 0 {
			t.Fatalf("%+v %v", left, err)
		}
		e.noLeak()
	})
}

// A space with no attachments has none to follow it: it is at its new place when the move
// ends, with no job after it, and the next move is not held.
func TestASpaceWithoutAttachmentsLeavesTheDiskWithItsMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newMoveEnv(t, st, "")
		onDisk(e.opt)
		e.m = e.restart()
		runJobs(e.m, st)
		noCooldown(t, st)
		in, err := e.m.Create(ctx, e.user.ID, "Bare")
		if err != nil {
			t.Fatal(err)
		}
		move := func(to string) {
			t.Helper()
			j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: in.ID, To: to, By: e.user.ID})
			if err != nil {
				t.Fatal(err)
			}
			if j = jobEnded(t, e.m, j.ID); j.State != store.JobDone {
				t.Fatalf("%s %q", j.State, j.Error)
			}
		}
		place := func() string {
			t.Helper()
			p, err := store.SpaceAttachments(ctx, st.Q(), in.ID)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		for range 2 {
			move(ModeTenant)
			if p := place(); p != store.AttachmentsGit {
				t.Fatalf("the place is %s", p)
			}
			if r, _, err := e.m.assetRepo(ctx, in.ID); err != nil || r == nil || !r.Known() || r.Count() != 0 {
				t.Fatalf("the repository is not known to be empty: %v", err)
			}
			if j, err := store.LastJobOf(ctx, st.Q(), MoveKind, in.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a move of attachments: %+v %v", j, err)
			}
			move(ModeServer)
			if p := place(); p != store.AttachmentsDisk {
				t.Fatalf("back on the server the place is %s", p)
			}
		}
		// What is added afterwards goes to the repository.
		move(ModeTenant)
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "P"}}})
		if err != nil {
			t.Fatal(err)
		}
		a, err := h.Space.PutAsset(space.Author{}, p.ID, "later.png", []byte("LATER"))
		if err != nil {
			t.Fatal(err)
		}
		row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
		if err != nil {
			t.Fatal(err)
		}
		if !hasFile(t, e.f.BareDir("kazuhahub/"+strings.TrimSuffix(filepath.Base(row.URL), ".git")), below(a.Rel)) {
			t.Fatal("the attachment is not in the repository")
		}
		e.readsIn(e.m, in.ID, a.Rel, "LATER")
	})
}
