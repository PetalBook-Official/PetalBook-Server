package spaces

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A repository that was deleted and made again is at the address of the one before. A
// move into it that did not get there is never told as done, and one that did is.
func TestAMoveIntoARepositoryMadeAgainAtTheSameAddress(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"done", "failed", "cancelled", "not put in place"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var e *ghEnv
				var id string
				e = newGHEnv(t, st, func(o *Options) {
					o.ProbeAgain = 10 * time.Millisecond
					o.AssetsHook = func(step string) error {
						switch {
						case how == "cancelled" && step == "started":
							return errors.New("no") // it waits until it is cancelled
						case how == "not put in place" && step == "checked":
							if err := os.RemoveAll(e.m.acrossDir(id)); err != nil {
								t.Error(err)
							}
						}
						return nil
					}
				})
				noCooldown(t, st)
				if how == "failed" {
					e.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return false, nil })
				}
				in, err := e.m.Create(ctx, e.user.ID, "Notes")
				if err != nil {
					t.Fatal(err)
				}
				id = in.ID
				h, err := e.m.Open(ctx, e.user, id)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				files := SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "files", Private: true, Create: true}
				if _, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files); err != nil {
					t.Fatal(err)
				}
				p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page"}}})
				if err != nil {
					t.Fatal(err)
				}
				as, err := h.Space.PutAsset(space.Author{}, p.ID, "one.txt", []byte("ONE"))
				if err != nil {
					t.Fatal(err)
				}
				before, err := store.GetRemote(ctx, st.Q(), id, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				e.f.DeleteRepo("kazuhahub/files")
				files.StartAgain = true
				v, err := e.m.ConnectAssetsSync(ctx, h, e.user.ID, "", files)
				if err != nil || v.Move == nil || v.Move.Direction != MoveAcross {
					t.Fatalf("%+v %v", v, err)
				}
				j, err := store.LastJobOf(ctx, st.Q(), MoveKind, id)
				if err != nil {
					t.Fatal(err)
				}
				if how == "cancelled" {
					if err := e.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
						t.Fatal(err)
					}
				}
				j = jobEnded(t, e.m, j.ID)
				row, err := store.GetRemote(ctx, st.Q(), id, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				if row.URL != before.URL {
					t.Fatalf("another address: %s, %s", before.URL, row.URL)
				}
				if v, err = e.m.AssetsRemote(ctx, h); err != nil || v.Move == nil {
					t.Fatalf("%+v %v", v, err)
				}
				want, arrived := MoveFailed, false
				if how == "done" {
					want, arrived = MoveDone, true
				}
				if (row.RepoID != before.RepoID) != arrived || v.Move.State != want {
					t.Fatalf("repository %d, before %d; the job ended %s (%s); told as %+v", row.RepoID, before.RepoID, j.State, j.Error, v.Move)
				}
				if got, _, err := readAsset(t, h.Space, as.Rel); err != nil || got != "ONE" {
					t.Fatalf("the attachment: %q %v", got, err)
				}
			})
		})
	}
}
