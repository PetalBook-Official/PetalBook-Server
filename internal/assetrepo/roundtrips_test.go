package assetrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetcache"
)

// netRunner counts the commands that go to the remote, by subcommand.
type netRunner struct {
	mu    sync.Mutex
	calls map[string]int
}

func (n *netRunner) Run(ctx context.Context, cmd gitstore.Cmd) (string, string, error) {
	switch sub, _ := gitstore.Subcommand(cmd.Args); sub {
	case "fetch", "ls-remote", "push", "clone":
		n.mu.Lock()
		if n.calls == nil {
			n.calls = map[string]int{}
		}
		n.calls[sub]++
		n.mu.Unlock()
	}
	return gitstore.RunReal(ctx, cmd)
}

func (n *netRunner) reset() {
	n.mu.Lock()
	n.calls = map[string]int{}
	n.mu.Unlock()
}

// total is every command that went to the remote; what is how they split.
func (n *netRunner) total() (int, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := 0
	for _, c := range n.calls {
		t += c
	}
	return t, fmt.Sprint(n.calls)
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// A refresh (the fetch of a pull) is one request to the remote, not an
// ls-remote and then a fetch.
func TestRefreshIsOneRequest(t *testing.T) {
	run := &netRunner{}
	remote := remoteWith(t, 3)
	r := openRepo(t, "rt", remote, newCache(t), run)
	const n = 10
	run.reset()
	for i := 0; i < n; i++ {
		if _, _, err := r.Refresh(context.Background(), true); err != nil {
			t.Fatal(err)
		}
	}
	got, what := run.total()
	t.Logf("%d refreshes: %d requests to the remote %s", n, got, what)
	if got > n {
		t.Fatalf("%d refreshes made %d requests to the remote %s; want at most %d", n, got, what, n)
	}
}

// A branch the remote does not have (an empty repository, or its branch
// deleted) still reads as no files, without an ls-remote first.
func TestRefreshOfABranchThatIsGone(t *testing.T) {
	run := &netRunner{}
	remote := remoteWith(t, 3)
	r := openRepo(t, "gone", remote, newCache(t), run)
	if r.Count() != 3 {
		t.Fatalf("%d files", r.Count())
	}
	gitIn(t, remote, "update-ref", "-d", "refs/heads/main")
	run.reset()
	_, removed, err := r.Refresh(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 3 || r.Count() != 0 || r.Tip() != "" {
		t.Fatalf("removed %v; %d files left, tip %q", removed, r.Count(), r.Tip())
	}
	if st := r.Status(); st.State != space.RemoteOK {
		t.Fatalf("state %+v", st)
	}
	if got, what := run.total(); got > 2 {
		t.Fatalf("%d requests %s", got, what)
	}
	// An empty repository from the start.
	empty := remoteWith(t, 0)
	gitIn(t, empty, "update-ref", "-d", "refs/heads/main")
	e := openRepo(t, "empty", empty, newCache(t), run)
	if e.Count() != 0 || e.Status().State != space.RemoteOK {
		t.Fatalf("%d files, state %+v", e.Count(), e.Status())
	}
}

// openAll opens every rel at once, as the images of a page are asked for, and
// returns each one's error.
func openAll(r *Repo, rels []string) []error {
	errs := make([]error, len(rels))
	var wg sync.WaitGroup
	for i, rel := range rels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, _, err := r.Open(context.Background(), rel)
			if err == nil {
				f.Close()
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	return errs
}

func relsOf(r *Repo) []string {
	var rels []string
	for rel := range r.Files() {
		rels = append(rels, rel)
	}
	return rels
}

// The attachments of a page asked for at once, none of them cached, are
// fetched in a request or two, not one each.
func TestReadsAtOnceShareAFetch(t *testing.T) {
	run := &netRunner{}
	const n = 30
	r := openRepo(t, "page", remoteWith(t, n), newCache(t), run)
	run.reset()
	for i, err := range openAll(r, relsOf(r)) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	got, what := run.total()
	t.Logf("%d reads at once: %d requests to the remote %s", n, got, what)
	if got > 2 {
		t.Fatalf("%d reads at once made %d requests to the remote %s", n, got, what)
	}
}

// Many reads of the same file at once share one fetch.
func TestReadsOfOneFileShareAFetch(t *testing.T) {
	run := &netRunner{}
	r := openRepo(t, "same", remoteWith(t, 3), newCache(t), run)
	rel := relsOf(r)[0]
	rels := make([]string, 40)
	for i := range rels {
		rels[i] = rel
	}
	run.reset()
	for i, err := range openAll(r, rels) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if got, what := run.total(); got != 1 {
		t.Fatalf("40 reads of one file made %d requests %s", got, what)
	}
}

// A file whose contents are no longer on the remote (collected as garbage)
// answers not cached; the files read with it are served all the same, and the
// repository is not said to be unreachable.
func TestAMissingFileDoesNotFailTheOthers(t *testing.T) {
	run := &netRunner{}
	r := openRepo(t, "mixed", remoteWith(t, 12), newCache(t), run)
	rels := relsOf(r)
	gone := []string{"p/gone-1.bin", "p/gone-2.bin"}
	r.mu.Lock()
	r.table[gone[0]] = entry{"1111111111111111111111111111111111111111", -1}
	r.table[gone[1]] = entry{"2222222222222222222222222222222222222222", -1}
	r.mu.Unlock()
	// One of them cached already: it is not asked for.
	f, _, err := r.Open(context.Background(), rels[0])
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	run.reset()
	errs := openAll(r, append(rels, gone...))
	for i, err := range errs {
		if i < len(rels) {
			if err != nil {
				t.Fatalf("%s: %v", rels[i], err)
			}
			continue
		}
		var nc *space.NotCachedError
		if !errors.As(err, &nc) || nc.Fetching || nc.Err == nil {
			t.Fatalf("%s: %v (%#v)", gone[i-len(rels)], err, err)
		}
	}
	if st := r.Status(); st.State != space.RemoteOK {
		t.Fatalf("state %+v", st)
	}
	// Split in halves until the two are alone: about 2·2·log2(13) requests;
	// none of this when nothing is missing.
	got, what := run.total()
	t.Logf("12 files, 1 cached, 2 missing: %d requests %s", got, what)
	if got > 16 {
		t.Fatalf("%d requests %s", got, what)
	}
	// A pinned space's fetch of everything keeps what it can have too.
	r2 := openRepo(t, "mixed-all", remoteWith(t, 5), newCache(t), run)
	r2.mu.Lock()
	r2.table[gone[0]] = entry{"1111111111111111111111111111111111111111", -1}
	r2.mu.Unlock()
	if err := r2.FetchAll(context.Background()); err == nil {
		t.Fatal("a missing file was not reported")
	}
	for rel, id := range r2.Files() {
		if rel != gone[0] && !r2.Cached(rel) {
			t.Fatalf("%s (%s) was not fetched", rel, id)
		}
	}
}

// When the remote cannot be reached, the reads answer not cached, the state
// says so, and the request is not split up and tried again file by file.
func TestReadsWhenTheRemoteIsAway(t *testing.T) {
	run := &netRunner{}
	remote := remoteWith(t, 20)
	r := openRepo(t, "away", remote, newCache(t), run)
	if err := os.RemoveAll(remote); err != nil {
		t.Fatal(err)
	}
	run.reset()
	for i, err := range openAll(r, relsOf(r)) {
		var nc *space.NotCachedError
		if !errors.As(err, &nc) || nc.Fetching {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if got, what := run.total(); got > 2 {
		t.Fatalf("20 reads with the remote away made %d requests %s", got, what)
	}
	if st := r.Status(); st.State == space.RemoteOK {
		t.Fatalf("state %+v", st)
	}
}

// A cache smaller than the files read together (here it holds two of six):
// each is still served, the ones pushed out by the others fetched once more on
// their own.
func TestReadsTogetherInASmallCache(t *testing.T) {
	cache, err := assetcache.Open(assetcache.Options{Dir: t.TempDir(), Budget: func() int64 { return 350 }})
	if err != nil {
		t.Fatal(err)
	}
	remote := remoteWith(t, 0)
	var in bytes.Buffer
	in.WriteString("commit refs/heads/main\ncommitter T <t@x> 0 +0000\ndata 1\nx\nfrom refs/heads/main^0\n")
	for i := 0; i < 6; i++ {
		body := fmt.Sprintf("%0150d", i)
		fmt.Fprintf(&in, "M 100644 inline p/f%d.bin\ndata %d\n%s\n", i, len(body), body)
	}
	c := exec.Command("git", "-C", remote, "fast-import", "--quiet")
	c.Stdin = &in
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	run := &netRunner{}
	r := openRepo(t, "small", remote, cache, run)
	run.reset()
	for i, err := range openAll(r, relsOf(r)) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	got, what := run.total()
	t.Logf("6 reads at once into a cache of two files: %d requests %s", got, what)
	if n := cache.SpaceBytes("small"); n > 350 {
		t.Fatalf("the cache holds %d bytes, over its budget", n)
	}
}

// An upload asks the remote for the tip, pushes, and fetches what it pushed:
// three requests, not five.
func TestUploadRequests(t *testing.T) {
	run := &netRunner{}
	r := openRepo(t, "up", remoteWith(t, 2), newCache(t), run)
	id := gitstore.Identity{Name: "T", Email: "t@example.test"}
	run.reset()
	if err := r.Put(context.Background(), []File{{Rel: "p/new.bin", Data: []byte("new")}}, id, id, "add"); err != nil {
		t.Fatal(err)
	}
	got, what := run.total()
	t.Logf("one upload: %d requests %s", got, what)
	if got > 3 {
		t.Fatalf("one upload made %d requests %s", got, what)
	}
}

// slowRunner makes a fetch by id take per for each id asked for, as a slow
// remote sending large files does. With stallBatches, a fetch of more than one
// id never ends before its deadline and a fetch of one is not slowed at all:
// the outcome then does not depend on how fast the machine runs git.
type slowRunner struct {
	netRunner
	per          time.Duration
	stallBatches bool
}

func (s *slowRunner) Run(ctx context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "fetch" && len(cmd.Stdin) > 0 {
		n := bytes.Count(cmd.Stdin, []byte("\n"))
		wait := time.Duration(n) * s.per
		if s.stallBatches {
			if n <= 1 {
				return s.netRunner.Run(ctx, cmd)
			}
			wait = time.Hour
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			s.netRunner.Run(ctx, gitstore.Cmd{Args: []string{"fetch"}}) // counted
			return "", "fatal: stopped", ctx.Err()
		}
	}
	return s.netRunner.Run(ctx, cmd)
}

// A request for many files that runs out of the time one request is allowed
// is not the remote being away: the files are fetched in smaller requests,
// each read is served, and the state stays ok.
func TestASlowBatchIsSplitNotFailed(t *testing.T) {
	// A batch never ends before its deadline and a single file is not slowed,
	// so a loaded machine cannot make a single fetch miss its time (it did, on CI).
	run := &slowRunner{stallBatches: true}
	remote := remoteWith(t, 30)
	r, err := Open(context.Background(), Options{Space: "slow", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	run.reset()
	for i, err := range openAll(r, relsOf(r)) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if st := r.Status(); st.State != space.RemoteOK {
		t.Fatalf("state %+v", st)
	}
	got, what := run.total()
	t.Logf("30 reads at once, batches stalled, 2 s a request: %d requests %s", got, what)
}

// A single file that runs out of time is the remote being slow or away: its
// read fails and the state says so.
func TestASlowSingleFileFails(t *testing.T) {
	run := &slowRunner{per: 600 * time.Millisecond}
	remote := remoteWith(t, 1)
	r, err := Open(context.Background(), Options{Space: "slow1", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	var nc *space.NotCachedError
	if errs := openAll(r, relsOf(r)); !errors.As(errs[0], &nc) {
		t.Fatalf("%v", errs[0])
	}
	if st := r.Status(); st.State != space.RemoteOffline {
		t.Fatalf("state %+v", st)
	}
}

// Files whose size the table knows go in batches of at most readBatchBytes.
func TestBatchesAreBoundedBySize(t *testing.T) {
	run := &netRunner{}
	r := openRepo(t, "sized", remoteWith(t, 30), newCache(t), run)
	r.mu.Lock()
	for p, e := range r.table {
		e.size = 12 << 20 // two to a batch
		r.table[p] = e
	}
	r.mu.Unlock()
	run.reset()
	for i, err := range openAll(r, relsOf(r)) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if got, what := run.total(); got < 15 {
		t.Fatalf("30 files of a known 12 MiB made %d requests %s; want at least 15", got, what)
	}
}

// Files fetched one at a time after a batch ran out of time are cached as
// each arrives: when the batch's own limit is hit part way, what was fetched
// stays.
func TestFallbackCachesEachFileAsFetched(t *testing.T) {
	old := batchLimit
	// 40 files at 100 ms each take 4 s one by one, so a 3 s limit is hit part
	// way; the margin left after the batch's own timeout keeps a slow runner
	// (process start-up under load) from fetching none.
	batchLimit = 3 * time.Second
	t.Cleanup(func() { batchLimit = old })
	run := &slowRunner{per: 100 * time.Millisecond}
	remote := remoteWith(t, 40)
	r, err := Open(context.Background(), Options{Space: "fb", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 350 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	rels := relsOf(r)
	openAll(r, rels)
	r.fmu.Lock()
	for len(r.flights) > 0 {
		r.fmu.Unlock()
		time.Sleep(10 * time.Millisecond)
		r.fmu.Lock()
	}
	r.fmu.Unlock()
	n := 0
	for _, rel := range rels {
		if r.Cached(rel) {
			n++
		}
	}
	if n == 0 || n == len(rels) {
		t.Fatalf("%d of %d files cached; want some, not all", n, len(rels))
	}
}

// Against a remote that does not answer, every file of the batch still waits
// out its own timeout in the one-by-one fetch (one slow file says nothing of
// the others); the cost is bounded by the batch limit. Each read fails with
// not_cached and the state says offline.
func TestDeadRemoteFailsEveryFile(t *testing.T) {
	run := &slowRunner{per: time.Hour}
	remote := remoteWith(t, 4)
	r, err := Open(context.Background(), Options{Space: "dead", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	run.reset()
	for i, err := range openAll(r, relsOf(r)) {
		var nc *space.NotCachedError
		if !errors.As(err, &nc) {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if got, what := run.total(); got != 5 {
		t.Fatalf("%d fetches %s; want the batch and one per file", got, what)
	}
	if st := r.Status(); st.State != space.RemoteOffline {
		t.Fatalf("state %+v", st)
	}
}

// One file too large for the time a request has (it shares its batch with
// small ones) does not fail the small ones or mark the remote away. (The big
// one never answers, so any request time shows it; 2 s leaves a loaded runner
// room to fetch the small ones for real.)
type oneSlowRunner struct {
	netRunner
	bigs []string
}

func (s *oneSlowRunner) stalls(stdin []byte) bool {
	for _, b := range s.bigs {
		if bytes.Contains(stdin, []byte(b)) {
			return true
		}
	}
	return false
}

func (s *oneSlowRunner) Run(ctx context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "fetch" && len(cmd.Stdin) > 0 && s.stalls(cmd.Stdin) {
		select {
		case <-time.After(time.Hour):
		case <-ctx.Done():
			return "", "fatal: stopped", ctx.Err()
		}
	}
	return s.netRunner.Run(ctx, cmd)
}

func TestOneSlowFileDoesNotFailTheOthers(t *testing.T) {
	old := batchWindow
	batchWindow = 300 * time.Millisecond
	t.Cleanup(func() { batchWindow = old })
	run := &oneSlowRunner{}
	remote := remoteWith(t, 10)
	r, err := Open(context.Background(), Options{Space: "oneslow", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	rels := relsOf(r)
	e, _ := r.lookup(rels[0])
	run.bigs = []string{e.id}
	done := make(chan error, 1)
	go func() { _, _, err := r.Open(context.Background(), rels[0]); done <- err }()
	time.Sleep(50 * time.Millisecond)
	errs := openAll(r, rels[1:])
	<-done
	var failed []string
	for i, err := range errs {
		if err != nil {
			failed = append(failed, rels[i+1]+": "+err.Error())
		}
	}
	if st := r.Status(); st.State != space.RemoteOK {
		t.Fatalf("state %+v", st)
	}
	if len(failed) > 0 {
		t.Fatalf("%d of %d small files failed because the big one timed out first:\n%s", len(failed), len(rels)-1, strings.Join(failed, "\n"))
	}
}

// Two files too large for the time one request has, read first, do not fail
// the small files after them in the same batch, and the state stays ok. (The
// big ones never answer, so any request time shows it; 2 s leaves a loaded
// runner room to fetch the small ones for real.)
func TestTwoSlowFilesDoNotFailTheOthers(t *testing.T) {
	old := batchWindow
	batchWindow = 300 * time.Millisecond
	t.Cleanup(func() { batchWindow = old })
	run := &oneSlowRunner{}
	remote := remoteWith(t, 10)
	r, err := Open(context.Background(), Options{Space: "twoslow", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remote, Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond, NetTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	rels := relsOf(r)
	for _, rel := range rels[:2] {
		e, _ := r.lookup(rel)
		run.bigs = append(run.bigs, e.id)
	}
	done := make(chan struct{}, 2)
	for _, rel := range rels[:2] {
		go func() { r.Open(context.Background(), rel); done <- struct{}{} }()
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	for i, err := range openAll(r, rels[2:]) {
		if err != nil {
			t.Fatalf("%s: %v", rels[i+2], err)
		}
	}
	<-done
	<-done
	if st := r.Status(); st.State != space.RemoteOK {
		t.Fatalf("state %+v", st)
	}
}
