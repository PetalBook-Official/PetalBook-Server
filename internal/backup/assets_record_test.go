package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A restored site has no clone of an attachment repository: what the repository was
// known to hold comes back with the database, and a repository emptied since is seen
// by it.
func TestARestoredSiteSeesWhatAnAttachmentRepositoryLost(t *testing.T) {
	t.Parallel()
	needGit(t)
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			git := func(dir string, args ...string) {
				cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			bare := func() string {
				remote := filepath.Join(t.TempDir(), "files.git")
				if err := os.Mkdir(remote, 0o755); err != nil {
					t.Fatal(err)
				}
				git(remote, "init", "-q", "--bare", "-b", "main")
				git(remote, "config", "uploadpack.allowFilter", "true")
				git(remote, "config", "uploadpack.allowAnySHA1InWant", "true")
				return remote
			}
			remote, other := bare(), bare()
			open := func(st *store.Store, data string) *spaces.Manager {
				m, err := spaces.NewAccounts(spaces.Options{Store: st, DataDir: data, Committer: "Svc <svc@example.test>", CommitIdle: time.Hour, CommitMax: time.Hour,
					FetchFresh: time.Nanosecond, RemotePolicy: gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { m.Close() })
				return m
			}
			dir := filepath.Join(t.TempDir(), "data")
			target := storetest.Target(t, backend, true)
			st, err := store.Open(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			if _, err := settings.Of(st).SetSite(ctx, settings.StoragePartialUnsupported, settings.Change{HasValue: true, Value: "allow"}); err != nil {
				t.Fatal(err)
			}
			user := store.User{ID: "U1", Username: "ada", Name: "Ada", Role: "member", Created: time.Now()}
			if err := store.InsertUser(ctx, st.Q(), user); err != nil {
				t.Fatal(err)
			}
			m := open(st, dir)
			in, err := m.Create(ctx, user.ID, "Notes")
			if err != nil {
				t.Fatal(err)
			}
			h, err := m.Open(ctx, user, in.ID)
			if err != nil {
				t.Fatal(err)
			}
			req := spaces.ConnectRequest{URL: "file://" + remote, Branch: "main", CredType: spaces.CredToken, Token: "not-a-real-token"}
			if _, err := m.ConnectAssets(ctx, h, req); err != nil {
				t.Fatal(err)
			}
			if err := h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: "p/a.txt", Data: []byte("A")}, {Rel: "p/b.txt", Data: []byte("B")}}); err != nil {
				t.Fatal(err)
			}
			h.Release()
			m.Close()

			out := filepath.Join(t.TempDir(), "site.zip")
			if _, err := Create(ctx, CreateOptions{Data: dir, Database: target, Out: out, Fast: true}); err != nil {
				t.Fatal(err)
			}
			restored, to := filepath.Join(t.TempDir(), "restored"), storetest.Target(t, backend, false)
			if backend == "sqlite" {
				to = ""
			}
			if _, err := Restore(ctx, out, RestoreOptions{Data: restored, Database: to, Progress: io.Discard}); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(restored, "assetrepos")); err != nil {
				t.Fatal(err)
			}
			git(remote, "update-ref", "-d", "refs/heads/main")

			if to == "" {
				to = filepath.Join(restored, "petalbook.db")
			}
			after, err := store.Open(ctx, to)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { after.Close() })
			m = open(after, restored)
			h, err = m.Open(ctx, user, in.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Release()
			req.URL = "file://" + other
			_, err = m.ConnectAssets(ctx, h, req)
			var gone *spaces.AssetsUnreachableError
			if !errors.As(err, &gone) {
				t.Fatalf("want attachments_unreachable, got %v", err)
			}
			items, _, err := m.MissingAssets(ctx, h, "", 10)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range items {
				got = append(got, f.Path)
			}
			if !slices.Equal(got, []string{"p/a.txt", "p/b.txt"}) {
				t.Fatalf("missing %v", got)
			}
		})
	}
}
