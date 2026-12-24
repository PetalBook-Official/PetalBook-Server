package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// cutRunner counts the pushes and fails the one numbered cut, once.
type cutRunner struct {
	gitstore.Runner
	mu          sync.Mutex
	pushes, cut int
}

func (r *cutRunner) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" {
		r.mu.Lock()
		r.pushes++
		fail := r.pushes == r.cut
		r.mu.Unlock()
		if fail {
			return "", "fatal: the remote end hung up unexpectedly", errors.New("exit status 128")
		}
	}
	return r.Runner.Run(c, cmd)
}

// told records what a push in pieces told: the commits about to go, and the
// repository's tip each time a piece had gone.
type told struct {
	t              *testing.T
	remote         string
	pushing, tips  []string
	advanced       int
	done, total    int64
	bytes, bytesOf int64
}

func (s *told) Advanced() { s.advanced++ }

func (s *told) At(step string, done, total, bytesDone, bytesTotal int64) {
	if step != "upload" {
		s.t.Errorf("step %q", step)
	}
	s.tips = append(s.tips, runGit(s.t, s.remote, "rev-parse", "main"))
	s.done, s.total, s.bytes, s.bytesOf = done, total, bytesDone, bytesTotal
}

func (s *told) report() *pushReport {
	return &pushReport{Progress: s, Pushing: func(commit string, _, _ int64) error {
		s.pushing = append(s.pushing, commit)
		return nil
	}}
}

type piecesFix struct {
	*rm
	cut    *cutRunner
	h      *Handle
	id     string
	remote string
	row    store.Remote
	base   string // what the repository has before the three pages
}

// newPiecesFix is a space whose first history is in the repository, and three
// commits that are not.
func newPiecesFix(t *testing.T, st *store.Store) *piecesFix {
	cut := &cutRunner{}
	f := &piecesFix{rm: remoteManager(t, st, func(o *Options) { cut.Runner = o.RemoteRunner; o.RemoteRunner = cut }), cut: cut, remote: bare(t)}
	in, h := f.space("Notes")
	f.h, f.id = h, in.ID
	f.row = store.Remote{SpaceID: in.ID, URL: "file://" + f.remote, Branch: "main"}
	if _, err := f.push(nil); err != nil {
		t.Fatal(err)
	}
	f.base = runGit(t, f.remote, "rev-parse", "main")
	for _, title := range []string{"One", "Two", "Three"} {
		mustWrite(t, h.Space, title)
		if err := h.Space.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	f.cut.pushes = 0
	f.m.pieceBytes = 1
	return f
}

func (f *piecesFix) push(report *pushReport) (string, error) {
	return f.m.pushPieces(ctx, f.id, f.h.Space, &f.row, nil, report)
}

func (f *piecesFix) commits() []string {
	return strings.Fields(runGit(f.t, f.root(f.id), "rev-list", "--reverse", f.base+"..HEAD"))
}

func TestThreePiecesGiveThreeTips(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newPiecesFix(t, st)
		s := &told{t: t, remote: f.remote}
		head, err := f.push(s.report())
		if err != nil {
			t.Fatal(err)
		}
		want := f.commits()
		if len(want) != 3 || head != want[2] || !slices.Equal(s.pushing, want) || !slices.Equal(s.tips, want) {
			t.Fatalf("head %s\nwant  %v\nasked %v\ntips  %v", head, want, s.pushing, s.tips)
		}
		if s.advanced != 3 || s.done != 3 || s.total != 3 || s.bytes != s.bytesOf || s.bytes == 0 {
			t.Fatalf("%+v", s)
		}
		// Nothing is left to send.
		f.cut.pushes = 0
		if again, err := f.push(s.report()); err != nil || again != head || f.cut.pushes != 0 {
			t.Fatalf("%s %v, %d pushes", again, err, f.cut.pushes)
		}
	})
}

func TestACutUploadGoesOnFromTheLastPiece(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newPiecesFix(t, st)
		s := &told{t: t, remote: f.remote}
		f.cut.cut = 2
		if _, err := f.push(s.report()); err == nil {
			t.Fatal("the cut push succeeded")
		}
		want := f.commits()
		if tip := runGit(t, f.remote, "rev-parse", "main"); tip != want[0] || f.cut.pushes != 2 || !slices.Equal(s.pushing, want[:2]) {
			t.Fatalf("tip %s, %d pushes, asked %v; want %v", tip, f.cut.pushes, s.pushing, want)
		}
		f.cut.pushes, f.cut.cut = 0, 0
		next := &told{t: t, remote: f.remote}
		if _, err := f.push(next.report()); err != nil {
			t.Fatal(err)
		}
		if f.cut.pushes != 2 || !slices.Equal(next.tips, want[1:]) {
			t.Fatalf("%d pushes, tips %v; want %v", f.cut.pushes, next.tips, want[1:])
		}
	})
}

func TestACommitOfSomebodyElseStopsTheUpload(t *testing.T) {
	t.Parallel()
	for _, at := range []int{1, 2} {
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			f := newPiecesFix(t, st)
			s := &told{t: t, remote: f.remote}
			r, theirs, asked := s.report(), "", 0
			r.Still = func(context.Context) error {
				if asked++; asked == at {
					push(t, f.remote, "Theirs.md", pageFile("THER000001", "Theirs", "theirs\n"))
					theirs = runGit(t, f.remote, "rev-parse", "main")
				}
				return nil
			}
			if _, err := f.push(r); !errors.Is(err, ErrConnectConflict) {
				t.Fatalf("before piece %d: %v", at, err)
			}
			if tip := runGit(t, f.remote, "rev-parse", "main"); tip != theirs || f.cut.pushes != at-1 {
				t.Fatalf("tip %s, want theirs %s; %d pushes", tip, theirs, f.cut.pushes)
			}
		})
	}
}

// A tip of the space's own history is taken up, wherever the last run left off;
// a commit of somebody else's never is.
func TestOnlyTheSpacesOwnHistoryIsBuiltOn(t *testing.T) {
	t.Parallel()
	f := newPiecesFix(t, storetest.Open(t, "sqlite"))
	if _, err := f.push(nil); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, f.h.Space, "Four")
	s := &told{t: t, remote: f.remote}
	if _, err := f.push(s.report()); err != nil {
		t.Fatal(err)
	}
	push(t, f.remote, "Theirs.md", pageFile("THRS000001", "Theirs", "theirs\n"))
	mustWrite(t, f.h.Space, "Five")
	f.cut.pushes = 0
	if _, err := f.push(s.report()); !errors.Is(err, ErrConnectConflict) || f.cut.pushes != 0 {
		t.Fatalf("%v, %d pushes", err, f.cut.pushes)
	}
}

func TestTheRefusalOfAskingAgainEndsTheUpload(t *testing.T) {
	t.Parallel()
	f := newPiecesFix(t, storetest.Open(t, "sqlite"))
	s := &told{t: t, remote: f.remote}
	r := s.report()
	r.Still = func(context.Context) error { return ErrForbidden }
	if _, err := f.push(r); !errors.Is(err, ErrForbidden) || f.cut.pushes != 0 || len(s.pushing) != 0 {
		t.Fatalf("%v, %d pushes, %v", err, f.cut.pushes, s.pushing)
	}
}

// Merges go with the piece of the first-parent chain that reaches them, and
// each piece can be pushed after the one before.
func TestPiecesOfAHistoryWithMerges(t *testing.T) {
	t.Parallel()
	f := remoteManager(t, storetest.Open(t, "sqlite"))
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	size := int64(0)
	commit := func(name string, n int) string {
		// Distinct content: a blob is counted once.
		body := name + strings.Repeat("x", n-len(name))
		if err := os.WriteFile(filepath.Join(dir, name+" é"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		size += int64(n)
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-qm", name)
		return runGit(t, dir, "rev-parse", "HEAD")
	}
	a := commit("a", 100)
	runGit(t, dir, "checkout", "-q", "-b", "side")
	s1 := commit("s1", 1000)
	commit("s2", 1000)
	runGit(t, dir, "checkout", "-q", "main")
	b := commit("b", 10)
	runGit(t, dir, "merge", "-q", "--no-ff", "-m", "merge", "side")
	merged := runGit(t, dir, "rev-parse", "HEAD")
	runGit(t, dir, "commit", "-q", "--allow-empty", "-m", "nothing new")
	d := commit("d", 10)
	src := gitstore.New(gitstore.Options{Dir: dir})
	of := func(from string, limit int64) (commits []string, total int64) {
		t.Helper()
		f.m.pieceBytes = limit
		ps, err := f.m.pieces(ctx, src, from, d)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			commits, total = append(commits, p.Commit), total+p.Bytes
		}
		return commits, total
	}
	got, total := of("", 1)
	if !slices.Equal(got, []string{a, b, merged, d}) || total != size {
		t.Fatalf("%v, %d bytes of %d; want %v", got, total, size, []string{a, b, merged, d})
	}
	if got, _ := of("", 120); !slices.Equal(got, []string{b, merged, d}) {
		t.Fatalf("two small commits in one piece: %v", got)
	}
	// A repository that has a commit of the side branch: the first-parent
	// commits before the merge do not contain it, and pushing one would not be
	// a fast-forward.
	got, total = of(s1, 1)
	if !slices.Equal(got, []string{merged, d}) || total != size-100-1000 {
		t.Fatalf("from the side: %v, %d bytes", got, total)
	}
	next := bare(t)
	runGit(t, dir, "push", "-q", next, s1+":refs/heads/main")
	for i, c := range got {
		runGit(t, dir, "push", "-q", next, c+":refs/heads/main")
		if n, err := strconv.Atoi(runGit(t, next, "rev-list", "--count", "main")); err != nil || n == 0 {
			t.Fatal(i, n, err)
		}
	}
	if tip := runGit(t, next, "rev-parse", "main"); tip != d {
		t.Fatalf("%s", tip)
	}
}
