package spaces

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments no page refers to, in a space with an attachment repository
// (Core's docs/api.md, "Attachments no page refers to"): the repository takes
// part in the listing, the removal and the undoing. Remotes are local bare
// repositories.

func noDrafts(context.Context, string) ([]string, error) { return nil, nil }

// pushAt puts files on the remote as somebody else, in one commit dated age ago.
func pushAt(t *testing.T, remote string, age time.Duration, files map[string]string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "other")
	runGit(t, t.TempDir(), "clone", "-q", remote, dir)
	runGit(t, dir, "checkout", "-q", "-B", "main")
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := time.Now().Add(-age).UTC().Format(time.RFC3339)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "seed"}, {"push", "-q", "origin", "main"}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Other", "-c", "user.email=o@example.test"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func plusOne(n string) string {
	v, _ := strconv.Atoi(n)
	return strconv.Itoa(v + 1)
}

const month = 30 * 24 * time.Hour

// cleanupFixture is a space with an attachment repository that holds four
// files: one a page refers to, two old ones nothing refers to, and a young one.
type cleanupFixture struct {
	*assetFixture
	kept, one, two, young string // paths from the root of the space
}

func newCleanupFixture(t *testing.T, st *store.Store) *cleanupFixture {
	t.Helper()
	a := newAssetFixture(t, st)
	a.m.SetDraftRefs(noDrafts)
	c := &cleanupFixture{assetFixture: a,
		kept: "assets/" + pageA + "/kept.png", one: "assets/" + pageA + "/one.png", two: "assets/" + pageB + "/two.pdf", young: "assets/" + pageB + "/young.txt"}
	pushAt(t, a.aRemote, month, map[string]string{
		pageA + "/kept.png": "KEPT", pageA + "/one.png": "ONE-ONE", pageB + "/two.pdf": "TWO",
	})
	pushAt(t, a.aRemote, time.Hour, map[string]string{pageB + "/young.txt": "YOUNG"})
	a.connectAssets()
	if _, err := a.h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Uses"}}, Body: "![k](" + c.kept + ")\n"}); err != nil {
		t.Fatal(err)
	}
	// The table is what the last refresh left: bring it up to date.
	r, _, err := a.m.assetRepo(ctx, a.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	return c
}

func listed(t *testing.T, sp *space.Space) []string {
	t.Helper()
	items, _, err := sp.UnreferencedAttachments(ctx, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		out = append(out, it.Path)
	}
	return out
}

func TestTheAttachmentRepositoryListsAndRemovesWhatNoPageRefersToInOneCommit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := newCleanupFixture(t, st)
		defer c.h.Release()
		if got := strings.Join(listed(t, c.h.Space), ","); got != c.two+","+c.one {
			t.Fatalf("listed %q, want the two old files nothing refers to", got)
		}
		before := runGit(t, c.aRemote, "rev-list", "--count", "main")
		res, err := c.h.Space.RemoveUnreferencedAttachments(ctx, space.Author{Name: "Bo", Email: "bo@example.test"}, space.CleanupInput{All: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Removed) != 2 || res.Commit == "" || len(res.Kept) != 0 {
			t.Fatalf("%+v", res)
		}
		if runGit(t, c.aRemote, "rev-parse", "main") != res.Commit {
			t.Fatal("the commit is not what the attachment repository is at")
		}
		if n := runGit(t, c.aRemote, "rev-list", "--count", "main"); n != plusOne(before) {
			t.Fatalf("%s commits, were %s: the removal is not one commit", n, before)
		}
		if got := strings.Join(remoteFiles(t, c.aRemote), ","); got != pageB+"/young.txt,"+pageA+"/kept.png" {
			t.Fatalf("the attachment repository has %q", got)
		}
		msg := runGit(t, c.aRemote, "log", "-1", "--format=%B", "main")
		if !strings.Contains(msg, space.RemovedMarker+": 2") {
			t.Fatalf("message %q", msg)
		}
		if by := runGit(t, c.aRemote, "log", "-1", "--format=%an", "main"); by != "Bo" {
			t.Fatalf("author %q", by)
		}
		// The table and the cache follow: the files are gone for readers too.
		if _, _, err := readAsset(t, c.h.Space, c.one); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("a removed attachment is still read: %v", err)
		}
		if body, _, err := readAsset(t, c.h.Space, c.kept); err != nil || body != "KEPT" {
			t.Fatalf("%q %v", body, err)
		}
		// The space's own repository was not touched.
		if exists(filepath.Join(c.root(c.in.ID), "assets")) {
			t.Fatal("a cleanup made an assets/ folder in the space")
		}
	})
}

func TestARemovedAttachmentIsListedAndRestoredFromTheAttachmentRepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := newCleanupFixture(t, st)
		defer c.h.Release()
		by := space.Author{Name: "Bo", Email: "bo@example.test"}
		res, err := c.h.Space.RemoveUnreferencedAttachments(ctx, by, space.CleanupInput{All: true})
		if err != nil || len(res.Removed) != 2 {
			t.Fatalf("%+v %v", res, err)
		}
		removed, err := c.h.Space.RemovedAttachments(ctx)
		if err != nil || len(removed) != 2 {
			t.Fatalf("%+v %v", removed, err)
		}
		for _, r := range removed {
			if r.Commit != res.Commit || r.RemovedBy != "Bo" || time.Since(r.RemovedAt) > time.Minute {
				t.Fatalf("%+v", r)
			}
		}
		before := runGit(t, c.aRemote, "rev-list", "--count", "main")
		got, err := c.h.Space.RestoreAttachments(ctx, by, []string{c.one})
		if err != nil || len(got) != 1 || got[0].Path != c.one {
			t.Fatalf("%+v %v", got, err)
		}
		if n := runGit(t, c.aRemote, "rev-list", "--count", "main"); n != plusOne(before) {
			t.Fatalf("%s commits, were %s", n, before)
		}
		if id := runGit(t, c.aRemote, "rev-parse", "main:"+pageA+"/one.png"); id != gitstore.BlobID([]byte("ONE-ONE")) {
			t.Fatalf("the restored file has other contents: %s", id)
		}
		if msg := runGit(t, c.aRemote, "log", "-1", "--format=%B", "main"); !strings.Contains(msg, space.RestoredMarker+": 1") {
			t.Fatalf("message %q", msg)
		}
		if body, _, err := readAsset(t, c.h.Space, c.one); err != nil || body != "ONE-ONE" {
			t.Fatalf("%q %v", body, err)
		}
		// A file that is there again is not offered, and cannot be restored twice.
		if _, err := c.h.Space.RestoreAttachments(ctx, by, []string{c.one}); !errors.Is(err, space.ErrExists) {
			t.Fatalf("%v", err)
		}
		if _, err := c.h.Space.RestoreAttachments(ctx, by, []string{"assets/" + pageA + "/never.png"}); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("a file no cleanup removed was restored: %v", err)
		}
		removed, _ = c.h.Space.RemovedAttachments(ctx)
		if len(removed) != 1 || removed[0].Path != c.two {
			t.Fatalf("%+v", removed)
		}
	})
}

func TestNothingIsListedOrRemovedWhileTheAttachmentsAreBeingCopied(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := newCleanupFixture(t, st)
		defer c.h.Release()
		// While the move runs, the attachments are in both places: the space
		// and the repository do not agree on what exists.
		c.m.as.mu.Lock()
		c.m.as.moving = map[string]bool{c.in.ID: true}
		c.m.as.mu.Unlock()
		if got := listed(t, c.h.Space); len(got) != 0 {
			t.Fatalf("listed %v during a move", got)
		}
		if res, err := c.h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{Paths: []string{c.one}}); err == nil && len(res.Removed) != 0 {
			t.Fatalf("removed %+v during a move", res)
		}
		if !hasFile(t, c.aRemote, pageA+"/one.png") {
			t.Fatal("a file went during a move")
		}
	})
}

func TestACleanupWithTheAttachmentRepositoryUnreachableRemovesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := newCleanupFixture(t, st)
		defer c.h.Release()
		c.r.setDown(true)
		_, err := c.h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{All: true})
		var ue *space.UnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("want unavailable, got %v", err)
		}
		c.r.setDown(false)
		if !hasFile(t, c.aRemote, pageA+"/one.png") || !hasFile(t, c.aRemote, pageB+"/two.pdf") {
			t.Fatal("a failed cleanup removed files")
		}
		if got := listed(t, c.h.Space); len(got) != 2 {
			t.Fatalf("after the failure the files are still offered: %v", got)
		}
	})
}
