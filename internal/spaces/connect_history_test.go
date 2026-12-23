package spaces

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Connecting a space whose copy on the server is a partial clone to another
// repository: the new one gets the whole history, or the connection is refused.

// partialSpace is a space that follows a remote of three versions of one page,
// with the old versions not on the server.
func (f *rm) partialSpace(t *testing.T) (in Info, h *Handle, old string) {
	t.Helper()
	old = filterBare(t)
	seedRemote(t, old, 3)
	in, h = f.connected("Notes", old)
	if !gitstore.New(gitstore.Options{Dir: f.root(in.ID)}).IsPartial(ctx) {
		t.Skip("this Git makes no partial clones")
	}
	return in, h, old
}

func mustWrite(t *testing.T, sp *space.Space, title string) {
	t.Helper()
	if _, err := sp.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: title}}}); err != nil {
		t.Fatalf("writing %s: %v", title, err)
	}
}

// wholeRepo checks that the repository has every object of its history, with
// the three versions of the page.
func wholeRepo(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "fsck", "--full")
	if out := runGit(t, dir, "rev-list", "--objects", "--missing=print", "--all"); strings.Contains(out, "?") {
		t.Fatalf("objects are missing: %s", out)
	}
	for i, c := range strings.Fields(runGit(t, dir, "log", "--format=%H", "--reverse", "main", "--", "Tang/Snow.md")) {
		if got := runGit(t, dir, "show", c+":Tang/Snow.md"); !strings.Contains(got, fmt.Sprintf("version %d", i+1)) {
			t.Fatalf("version %d: %q", i+1, got)
		}
	}
	if n := len(strings.Fields(runGit(t, dir, "log", "--format=%H", "main", "--", "Tang/Snow.md"))); n != 3 {
		t.Fatalf("%d versions, want 3", n)
	}
}

func emptyRepo(t *testing.T, dir string) {
	t.Helper()
	if out := runGit(t, dir, "for-each-ref"); out != "" {
		t.Fatalf("the repository is not empty: %s", out)
	}
}

func followsURL(t *testing.T, f *rm, id, dir string) {
	t.Helper()
	r, err := store.GetRemote(ctx, f.st.Q(), id, store.RoleContent)
	if err != nil || r.URL != "file://"+dir {
		t.Fatalf("the space follows %+v, %v; want %s", r, err, dir)
	}
}

func TestConnectingAPartialCloneToAnEmptyRepositoryCompletesTheHistory(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, _ := f.partialSpace(t)
		defer h.Release()
		next := filterBare(t)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err != nil {
			t.Fatal(err)
		}
		wholeRepo(t, next)
		followsURL(t, f, in.ID, next)
		mustWrite(t, h.Space, "After")
	})
}

func TestConnectingIsRefusedWhenTheHistoryCannotBeCompleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		defer h.Release()
		next := filterBare(t)
		if err := os.Rename(old, old+".gone"); err != nil {
			t.Fatal(err)
		}
		_, err := f.m.Connect(ctx, h, fileTokenReq(next))
		var he *HistoryIncompleteError
		if !errors.As(err, &he) {
			t.Fatalf("%v", err)
		}
		if he.Missing != 2 || len(he.Pages) != 1 || he.Pages[0] != "Tang/Snow.md" || !strings.Contains(err.Error(), "Tang/Snow.md") {
			t.Fatalf("%+v: %v", he, err)
		}
		for _, raw := range []string{"fatal", "lazy", "promisor", "ghp_", "file://", filepath.Base(old)} {
			if strings.Contains(err.Error(), raw) {
				t.Fatalf("the message holds %q: %v", raw, err)
			}
		}
		emptyRepo(t, next)
		followsURL(t, f, in.ID, old)
		if got, err := h.Space.Get("SNAP000001"); err != nil || got.Body != "version 3\n" {
			t.Fatalf("%v %v", got, err)
		}
		// With the old repository back, the space is writable and trying again works.
		if err := os.Rename(old+".gone", old); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, h.Space, "After")
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err != nil {
			t.Fatal(err)
		}
		wholeRepo(t, next)
	})
}

// What the platform and Git say of a refused connection is not passed on.
func TestConnectErrorsCarryNoOutputOfGit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		_, h := f.space("Notes")
		defer h.Release()
		refusing := bare(t)
		hook := "#!/bin/sh\necho 'platform-detail https://bot:tok@example.test/x' >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(refusing, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := f.m.Connect(ctx, h, fileTokenReq(refusing))
		var ue *space.UnavailableError
		if !errors.As(err, &ue) || gitstore.KindOf(err) != gitstore.KindRejected {
			t.Fatalf("%v", err)
		}
		if msg := err.Error(); !strings.Contains(msg, "did not accept the push") || strings.ContainsAny(msg, "(\n") ||
			strings.Contains(msg, "platform-detail") || strings.Contains(msg, "remote:") || strings.Contains(msg, "example.test") {
			t.Fatalf("the message: %q", msg)
		}
	})
}
