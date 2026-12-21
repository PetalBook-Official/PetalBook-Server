package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// memSink holds entries in memory.
type memSink struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemSink() *memSink { return &memSink{data: map[string][]byte{}} }

func (m *memSink) put(name string, _ uint16, _ fs.FileMode, fn func(w io.Writer) error) error {
	var b bytes.Buffer
	if err := fn(&b); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[name] = b.Bytes()
	return nil
}

func (m *memSink) source(prefix string) repoSource {
	var names []string
	for n := range m.data {
		if strings.HasPrefix(n, prefix+"/") {
			names = append(names, strings.TrimPrefix(n, prefix+"/"))
		}
	}
	sort.Strings(names)
	return repoSource{names: names, open: func(rel string) (io.ReadCloser, error) {
		b, ok := m.data[prefix+"/"+rel]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	}}
}

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// g runs git in dir for a test, with a fixed identity and nothing from the user's configuration.
// Automatic maintenance is off: newer Git repacks geometrically after a commit
// (often in the background), which merges the packs a test built one by one.
func g(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0",
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func commitFile(t testing.TB, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	g(t, dir, "add", name)
	g(t, dir, "commit", "-q", "-m", "change "+name)
}

func newRepo(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "space")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	g(t, dir, "init", "-q", "-b", "main", ".")
	return dir
}

func testCopier() *copier { return newCopier(context.Background(), nil) }

// needPacks fails the test unless the repository has exactly n packs and, when
// loose is set, at least one loose object: the hooks of a test count on them.
func needPacks(t *testing.T, work string, n int, loose bool) {
	t.Helper()
	objects := filepath.Join(work, ".git", "objects")
	idx, err := filepath.Glob(filepath.Join(objects, "pack", "pack-*.idx"))
	if err != nil {
		t.Fatal(err)
	}
	if len(idx) != n {
		t.Fatalf("the test repository has %d packs, want %d (git %s)", len(idx), n, g(t, work, "version"))
	}
	if !loose {
		return
	}
	dirs, err := filepath.Glob(filepath.Join(objects, "[0-9a-f][0-9a-f]", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		t.Fatalf("the test repository has no loose objects (git %s)", g(t, work, "version"))
	}
}

// restoredMatches copies dir's repository, restores it elsewhere and checks it
// holds info's HEAD, passes fsck, and has the work tree at HEAD.
func restoreAndCheck(t *testing.T, sink *memSink, info *RepoInfo) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "restored")
	if err := restoreRepo(context.Background(), out, info, sink.source(info.Prefix), false); err != nil {
		t.Fatal(err)
	}
	if info.HeadOID != "" {
		if got := g(t, out, "rev-parse", "HEAD"); got != info.HeadOID {
			t.Fatalf("restored HEAD %s, want %s", got, info.HeadOID)
		}
		if st := g(t, out, "status", "--porcelain"); st != "" {
			t.Errorf("restored work tree is not clean: %s", st)
		}
	}
	g(t, out, "fsck", "--connectivity-only", "--no-dangling")
	return out
}

func TestCopyRepoLooseAndPacked(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	for i := 0; i < 5; i++ {
		commitFile(t, src, fmt.Sprintf("a%d.md", i), strings.Repeat("x", i*100)+fmt.Sprint(i))
	}
	g(t, src, "repack", "-d", "-q") // one pack, with loose objects after it
	for i := 5; i < 8; i++ {
		commitFile(t, src, fmt.Sprintf("a%d.md", i), fmt.Sprint(i))
	}
	g(t, src, "tag", "v1")
	g(t, src, "branch", "other")

	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/S1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.HeadRef != "refs/heads/main" || info.HeadOID != g(t, src, "rev-parse", "HEAD") || len(info.Refs) != 3 {
		t.Fatalf("info: %+v", info)
	}
	if len(sink.data["spaces/S1/loose"]) == 0 {
		t.Error("no loose objects copied")
	}
	var packs int
	for n := range sink.data {
		if strings.HasSuffix(n, ".idx") {
			packs++
		}
	}
	if packs != 1 {
		t.Errorf("%d packs copied, want 1", packs)
	}
	restoreAndCheck(t, sink, info)
}

func TestCopyRepoDetachedAndEmpty(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	// An unborn branch: nothing but a HEAD.
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/E", nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.HeadRef != "refs/heads/main" || info.HeadOID != "" {
		t.Fatalf("empty repo: %+v", info)
	}
	out := restoreAndCheck(t, sink, info)
	if got := g(t, out, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD %s", got)
	}
	// A detached HEAD.
	commitFile(t, src, "a.md", "a")
	commitFile(t, src, "b.md", "b")
	g(t, src, "checkout", "-q", "--detach", "HEAD~1")
	sink = newMemSink()
	info, err = copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/D", nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.HeadRef != "" || info.HeadOID == "" {
		t.Fatalf("detached: %+v", info)
	}
	out = restoreAndCheck(t, sink, info)
	if _, err := os.Stat(filepath.Join(out, "b.md")); err == nil {
		t.Error("the detached HEAD was restored at the branch tip")
	}
}

func TestCopyRepoRefusesAlternates(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	commitFile(t, src, "a.md", "a")
	os.WriteFile(filepath.Join(src, ".git", "objects", "info", "alternates"), []byte("/elsewhere/objects\n"), 0o644)
	if _, err := copyRepo(context.Background(), newMemSink(), testCopier(), filepath.Join(src, ".git"), "spaces/A", nil); err == nil {
		t.Fatal("a repository with alternates was copied")
	}
}

// A pack that a repack removes between the listing and the opening is replaced
// by the pack that holds its objects: the copy lists again.
func TestCopyRepoPackVanishes(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	for i := 0; i < 3; i++ {
		commitFile(t, src, fmt.Sprintf("f%d.md", i), fmt.Sprint(i))
		g(t, src, "repack", "-d", "-q")
	}
	var fired int
	hooks := &repoHooks{beforePack: func(string) {
		if fired == 0 {
			g(t, src, "repack", "-a", "-d", "-q") // every pack into a new one; the old ones go
		}
		fired++
	}}
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/P", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if fired < 2 {
		t.Fatalf("the hook ran %d times: the vanished-pack path was not taken", fired)
	}
	restoreAndCheck(t, sink, info)
}

// Copies taken while another goroutine commits and repacks all restore whole.
func TestCopyRepoWhileCommittingAndRepacking(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	commitFile(t, src, "seed.md", "seed")
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			commitFile(t, src, fmt.Sprintf("w%d.md", i%7), fmt.Sprint(i))
			switch i % 4 {
			case 1:
				g(t, src, "repack", "-d", "-q", "--geometric=2")
			case 3:
				g(t, src, "prune-packed", "-q")
			}
		}
	}()
	defer func() { close(stop); <-done }()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for n := 0; n < 6 || time.Now().Before(deadline) && n < 12; n++ {
		sink := newMemSink()
		info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/L", nil)
		if err != nil {
			t.Fatalf("copy %d: %v", n, err)
		}
		restoreAndCheck(t, sink, info)
	}
}

// A blobless partial clone, with a local commit that is not pushed.
func TestCopyRepoPartialClone(t *testing.T) {
	needGit(t)
	t.Parallel()
	origin := newRepo(t)
	g(t, origin, "config", "uploadpack.allowFilter", "true")
	g(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	for i := 0; i < 3; i++ {
		commitFile(t, origin, fmt.Sprintf("p%d.md", i), strings.Repeat(fmt.Sprint(i), 50))
	}
	clone := filepath.Join(t.TempDir(), "clone")
	cmd := exec.Command("git", "clone", "-q", "--filter=blob:none", "file://"+origin, clone)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("no partial clone here: %v\n%s", err, out)
	}
	commitFile(t, clone, "local.md", "not pushed")
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(clone, ".git"), "spaces/C", nil)
	if err != nil {
		t.Fatal(err)
	}
	var promisor bool
	for n := range sink.data {
		promisor = promisor || strings.HasSuffix(n, ".promisor")
	}
	if !promisor {
		t.Error("the promisor marker of the pack was not copied")
	}
	out := restoreAndCheck(t, sink, info)
	if got := g(t, out, "log", "--format=%s", "-1"); got != "change local.md" {
		t.Errorf("the unpushed commit is %q", got)
	}
	if got := g(t, out, "config", "remote.origin.promisor"); got != "true" {
		t.Errorf("promisor config: %q", got)
	}
}

// A copied config that names a program is not run by the restore.
func TestRestoreRepoRunsNothingFromConfig(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	commitFile(t, src, "a.md", "a")
	mark := filepath.Join(t.TempDir(), "ran")
	g(t, src, "config", "core.fsmonitor", "touch "+mark+"; echo")
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/X", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreRepo(context.Background(), filepath.Join(t.TempDir(), "restored"), info, sink.source(info.Prefix), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the restore ran a program named by the copied config")
	}
}

// A damaged name in the entries is refused, not written.
func TestRestoreRepoRefusesBadNames(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	name := "../../escape"
	b.WriteByte(byte(len(name)))
	b.WriteString(name)
	b.WriteByte(1)
	b.WriteByte('x')
	if err := unpackLoose(&b, t.TempDir()); err == nil {
		t.Error("a loose name outside objects/ was accepted")
	}
}

func testNow() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) }

// moveAway renames a repository's Git directory, as an eviction or a move to the bin does.
func moveAway(t *testing.T, work string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "moved")
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(work, ".git"), filepath.Join(to, ".git")); err != nil {
		t.Fatal(err)
	}
	return to
}

// A repository that is renamed away while it is copied is gone, never empty: the
// copy fails instead of succeeding without its objects.
func TestCopyRepoThatMovesAwayIsReportedGone(t *testing.T) {
	needGit(t)
	t.Parallel()
	for _, when := range []string{"after the refs", "after listing the loose objects", "before the first pack", "before the second pack"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			src := newRepo(t)
			for i := 0; i < 2; i++ {
				commitFile(t, src, fmt.Sprintf("p%d.md", i), fmt.Sprint(i))
				g(t, src, "repack", "-d", "-q") // each into a pack of its own
			}
			commitFile(t, src, "loose.md", "loose")
			needPacks(t, src, 2, true)
			var once sync.Once
			var packs int
			move := func() { once.Do(func() { moveAway(t, src) }) }
			hooks := &repoHooks{}
			switch when {
			case "after the refs":
				hooks.afterRefs = move
			case "after listing the loose objects":
				hooks.afterLooseList = move
			case "before the first pack":
				hooks.beforePack = func(string) { move() }
			case "before the second pack":
				hooks.beforePack = func(string) {
					if packs++; packs == 2 {
						move()
					}
				}
			}
			_, err := copyRepo(context.Background(), newMemSink(), testCopier(), filepath.Join(src, ".git"), "spaces/G", hooks)
			if !errors.Is(err, errRepoGone) {
				t.Fatalf("a repository that moved away: %v", err)
			}
		})
	}
}

// Between the listing of a loose directory and the opening of its objects, a
// repack packs them and prune-packed removes the loose copies. The copy still has
// every object because the packs are listed after the loose objects: swapping
// the two steps loses them.
func TestCopyRepoPacksListedAfterLooseObjects(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	for i := 0; i < 4; i++ {
		commitFile(t, src, fmt.Sprintf("l%d.md", i), fmt.Sprint(i))
	}
	var once sync.Once
	hooks := &repoHooks{afterLooseList: func() {
		once.Do(func() {
			g(t, src, "repack", "-a", "-d", "-q")
			g(t, src, "prune-packed", "-q")
		})
	}}
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/O", hooks)
	if err != nil {
		t.Fatal(err)
	}
	restoreAndCheck(t, sink, info)
}

// What a restore writes into .git/config is a short list of keys. Nothing else a
// copied config says takes effect or runs.
func TestRestoreRepoWritesOnlyWhitelistedConfig(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	mark := filepath.Join(t.TempDir(), "ran")
	os.WriteFile(filepath.Join(src, ".gitattributes"), []byte("*.md filter=evil\n"), 0o644)
	g(t, src, "add", ".gitattributes")
	commitFile(t, src, "a.md", "a")
	extra := filepath.Join(t.TempDir(), "extra.cfg")
	os.WriteFile(extra, []byte("[core]\n\tpager = touch "+mark+"\n"), 0o644)
	other := t.TempDir()
	for _, kv := range [][2]string{
		{"filter.evil.smudge", "touch " + mark + "; cat"},
		{"filter.evil.clean", "cat"},
		{"core.worktree", other},
		{"include.path", extra},
		{"core.hooksPath", other},
		{"core.sshCommand", "touch " + mark},
		{"alias.st", "!touch " + mark},
		{"user.name", "Someone"},
		{"remote.origin.url", "https://example.test/x.git"},
		{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"remote.origin.pushurl", "https://push.example.test/x.git"},
		{"remote.origin.promisor", "true"},
		{"remote.origin.partialclonefilter", "blob:none"},
		{"remote.evil.url", "ext::touch " + mark},
		{"branch.main.remote", "origin"},
		{"branch.main.merge", "refs/heads/main"},
	} {
		g(t, src, "config", kv[0], kv[1])
	}
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/W", nil)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "restored")
	if err := restoreRepo(context.Background(), out, info, sink.source(info.Prefix), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("something named by the copied config ran")
	}
	cfg, _ := os.ReadFile(filepath.Join(out, ".git", "config"))
	for _, bad := range []string{"[filter", "worktree", "include", "hooksPath", "sshCommand", "alias", "user", "ext::", "evil", "pager", "pushurl", "push.example"} {
		if strings.Contains(string(cfg), bad) {
			t.Errorf("the restored config keeps %q:\n%s", bad, cfg)
		}
	}
	for _, want := range []string{"https://example.test/x.git", "promisor = true", "partialclonefilter = blob:none", "merge = refs/heads/main"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("the restored config lost %q:\n%s", want, cfg)
		}
	}
	// The files the filter would have rewritten are as committed.
	if b, _ := os.ReadFile(filepath.Join(out, "a.md")); string(b) != "a" {
		t.Errorf("a.md: %q", b)
	}
}

// A repository replaced under the same path (a new directory with the same
// content) is not the one whose refs were read: the copy is gone.
func TestCopyRepoSwappedInPlaceIsGone(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	for i := 0; i < 2; i++ {
		commitFile(t, src, fmt.Sprintf("p%d.md", i), fmt.Sprint(i))
		g(t, src, "repack", "-d", "-q")
	}
	needPacks(t, src, 2, false)
	var packs int
	hooks := &repoHooks{beforePack: func(string) {
		if packs++; packs != 2 {
			return
		}
		gitDir := filepath.Join(src, ".git")
		cp := filepath.Join(src, ".git-copy")
		if out, err := exec.Command("cp", "-a", gitDir, cp).CombinedOutput(); err != nil {
			t.Errorf("%v %s", err, out)
		}
		if err := os.RemoveAll(gitDir); err != nil {
			t.Error(err)
		}
		if err := os.Rename(cp, gitDir); err != nil {
			t.Error(err)
		}
	}}
	if _, err := copyRepo(context.Background(), newMemSink(), testCopier(), filepath.Join(src, ".git"), "spaces/I", hooks); !errors.Is(err, errRepoGone) {
		t.Fatalf("a repository swapped in place: %v", err)
	}
}

// A directory that vanishes before the refs are read is gone, not a failure of the backup.
func TestCopyRepoVanishingBeforeTheRefsIsGone(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	commitFile(t, src, "a.md", "a")
	hooks := &repoHooks{beforeRefs: func() { os.RemoveAll(filepath.Join(src, ".git")) }}
	if _, err := copyRepo(context.Background(), newMemSink(), testCopier(), filepath.Join(src, ".git"), "spaces/V", hooks); !errors.Is(err, errRepoGone) {
		t.Fatalf("%v", err)
	}
}

// An archive whose HEAD commit is not the value of the branch HEAD names (a
// damaged or edited one) is refused: the reset to HEAD would otherwise move the
// branch the restore has just made.
func TestRestoreRepoRefusesHeadThatDisagreesWithItsBranch(t *testing.T) {
	needGit(t)
	t.Parallel()
	src := newRepo(t)
	commitFile(t, src, "a.md", "one")
	first := g(t, src, "rev-parse", "HEAD")
	commitFile(t, src, "a.md", "two")
	sink := newMemSink()
	info, err := copyRepo(context.Background(), sink, testCopier(), filepath.Join(src, ".git"), "spaces/S1", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*RepoInfo){
		"older commit":   func(i *RepoInfo) { i.HeadOID = first },
		"missing branch": func(i *RepoInfo) { i.HeadRef = "refs/heads/gone" },
	} {
		bad := *info
		bad.Refs = append([][2]string(nil), info.Refs...)
		edit(&bad)
		out := filepath.Join(t.TempDir(), "restored")
		err := restoreRepo(context.Background(), out, &bad, sink.source(info.Prefix), false)
		if err == nil || !strings.Contains(err.Error(), "HEAD") {
			msg := ""
			if _, statErr := os.Stat(filepath.Join(out, ".git")); statErr == nil {
				msg = " (main is at " + g(t, out, "rev-parse", "refs/heads/main") + ")"
			}
			t.Errorf("%s: restored with %v%s", name, err, msg)
		}
	}
}
