package spaces

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"errors"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space without a remote, its notes on the server, keeps its attachments in an
// attachment repository of its own as a space that follows one does.
func TestASpaceOnTheServerWithAnAttachmentRepository(t *testing.T) {
	t.Parallel()
	for name, own := range map[string]bool{"files": true, "disk": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := remoteManager(t, st, func(o *Options) { o.ownFiles = own })
				f.m.SetDraftRefs(noDrafts)
				in, h := f.space("Notes")
				p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
				if err != nil {
					t.Fatal(err)
				}
				bare := filterBare(t)
				pushAt(t, bare, month, map[string]string{pageA + "/old.txt": "OLD"})
				if _, err := f.m.ConnectAssets(ctx, h, fileTokenReq(bare)); err != nil {
					t.Fatal(err)
				}
				if !own {
					waitForDisk(t, f.m, h) // the move that takes it off the disk
				}
				as, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A"))
				if err != nil {
					t.Fatal(err)
				}
				rel := strings.TrimPrefix(as.Rel, "assets/")
				if !hasFile(t, bare, rel) {
					t.Fatalf("%s is not in the attachment repository", rel)
				}
				h.Release()
				// Opened again, by a server that was started again.
				f.m.Close()
				f.m = f.open(func(o *Options) { o.ownFiles = own })
				f.m.SetDraftRefs(noDrafts)
				h, err = f.m.Open(ctx, f.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				if body, _, err := readAsset(t, h.Space, as.Rel); err != nil || body != "A" {
					t.Fatalf("read: %q %v", body, err)
				}
				// The look that follows opening has brought the list up to date.
				if _, _, err := assetRepoOf(t, f.m, in.ID).Refresh(ctx, true); err != nil {
					t.Fatal(err)
				}
				// An attachment repository of a space on the server is no quota's.
				if _, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID); err != nil {
					t.Fatal(err)
				}
				var size, assets, counted, countedAssets int64
				if err := st.Q().QueryRow(ctx, `SELECT size_bytes, asset_size, usage_bytes, usage_assets FROM spaces WHERE id = ?`, in.ID).Scan(&size, &assets, &counted, &countedAssets); err != nil {
					t.Fatal(err)
				}
				if assets == 0 || countedAssets != 0 || counted != size-assets {
					t.Fatalf("size %d, attachments %d; counted %d, attachments %d", size, assets, counted, countedAssets)
				}
				res, err := h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{All: true})
				if err != nil || len(res.Removed) != 1 || hasFile(t, bare, pageA+"/old.txt") {
					t.Fatalf("cleanup: %+v %v", res, err)
				}
			})
		})
	}
}

func assetRepoOf(t *testing.T, m *Manager, id string) *assetrepo.Repo {
	t.Helper()
	r, _, err := m.assetRepo(ctx, id)
	if err != nil || r == nil {
		t.Fatalf("the attachment repository: %v", err)
	}
	return r
}

// waitForDisk waits for the attachments of a space to have left the disk.
func waitForDisk(t *testing.T, m *Manager, h *Handle) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		on, err := m.onDisk(ctx, h.Info.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !on {
			return
		}
		if time.Now().After(end) {
			v, _ := m.AssetsRemote(ctx, h)
			t.Fatalf("the attachments are still on the disk: %+v", v.Move)
		}
	}
}

// Moving only the notes to the server, or removing their remote, leaves the
// attachments in their repository.
func TestTheNotesLeaveAndTheAttachmentRepositoryStays(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"remove", "move"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a := newAssetFixture(t, st)
				defer func() { a.h.Release() }()
				a.connectAssets()
				as, err := a.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("A"))
				if err != nil {
					t.Fatal(err)
				}
				if how == "remove" {
					if err := a.m.Disconnect(ctx, a.h); err != nil {
						t.Fatal(err)
					}
				} else {
					j, err := a.m.StartStorageMove(ctx, MoveRequest{SpaceID: a.in.ID, To: ModeServer, By: a.user.ID, Stay: true})
					if err != nil {
						t.Fatal(err)
					}
					waitJob(t, a.m, j.ID, func(j *store.Job) bool { return j.State == store.JobDone })
				}
				if on, err := a.m.onDisk(ctx, a.in.ID); err != nil || on {
					t.Fatalf("on the disk: %v %v", on, err)
				}
				if row, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets); err != nil || row.URL == "" {
					t.Fatalf("the attachment repository: %+v %v", row, err)
				}
				if _, follows := a.h.Space.Remote(); follows {
					t.Fatal("the notes follow a remote still")
				}
				if body, _, err := readAsset(t, a.h.Space, as.Rel); err != nil || body != "A" {
					t.Fatalf("read: %q %v", body, err)
				}
				if _, err := a.h.Space.PutAsset(space.Author{}, pageA, "b.txt", []byte("B")); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// Under a level that asks for one, attachments in a repository of their own do
// not go back to the server.
func TestAttachmentsDoNotLeaveTheirRepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		if _, err := a.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		attachmentsAt(t, a.m, true, LevelAll)
		refused := func(what string, err error) {
			t.Helper()
			var re *RequiredError
			if !errors.As(err, &re) || re.Reason != ReasonOneWay || re.About != AboutAssets {
				t.Fatalf("%s: %v", what, err)
			}
		}
		_, _, err := a.m.StartMoveBack(ctx, a.h, a.user.ID, "")
		refused("move back", err)
		refused("disconnect", a.m.DisconnectAssets(ctx, a.h))
		// The notes leave; the attachments stay, asked for or not.
		j, err := a.m.StartStorageMove(ctx, MoveRequest{SpaceID: a.in.ID, To: ModeServer, By: a.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, a.m, j.ID, func(j *store.Job) bool { return j.State == store.JobDone })
		if on, err := a.m.onDisk(ctx, a.in.ID); err != nil || on {
			t.Fatalf("on the disk: %v %v", on, err)
		}
		attachmentsAt(t, a.m, true, LevelOff)
		if _, _, err := a.m.StartMoveBack(ctx, a.h, a.user.ID, ""); err != nil {
			t.Fatalf("move back with nothing asked: %v", err)
		}
	})
}

// Overdue for its attachments alone, a space on the server still connects a
// repository for them, and takes attachments again once they are there. They do
// not come back.
func TestConnectingAnAttachmentRepositoryEndsTheOverdue(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.ownFiles = false })
		f.m.SetDraftRefs(noDrafts)
		in, h := f.space("Notes")
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID); err != nil {
			t.Fatal(err)
		}
		attachmentsAt(t, f.m, true, LevelAll)
		f.clk.Advance(31 * 24 * time.Hour)
		var re *RequiredError
		if err := f.m.CheckAttachmentsWritable(ctx, in.ID); !errors.As(err, &re) || re.Reason != ReasonOverdue {
			t.Fatalf("not overdue: %v", err)
		}
		bare := filterBare(t)
		if _, err := f.m.ConnectAssets(ctx, h, fileTokenReq(bare)); err != nil {
			t.Fatalf("connecting while overdue: %v", err)
		}
		waitForDisk(t, f.m, h)
		if err := f.m.CheckAttachmentsWritable(ctx, in.ID); err != nil {
			t.Fatalf("with its repository: %v", err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "b.txt", []byte("B")); err != nil {
			t.Fatal(err)
		}
		_, _, err = f.m.StartMoveBack(ctx, h, f.user.ID, "")
		if !errors.As(err, &re) || re.Reason != ReasonOneWay || re.About != AboutAssets {
			t.Fatalf("moving back: %v", err)
		}
	})
}

// A space without a remote whose attachments are still files of its own connects
// an attachment repository and moves them there, though it follows no remote.
func TestAnOlderSpaceWithoutARemoteMovesItsAttachmentsIntoARepository(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"", "copied-all", "switch-verified", "switch-committed", "switch-reset"} {
		t.Run("stopped at "+stop, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				noCooldown(t, st)
				var stopped atomic.Bool
				f := remoteManager(t, st, func(o *Options) {
					o.AssetsHook = func(step string) error {
						if step == stop && stopped.CompareAndSwap(false, true) {
							return errors.New("stopped")
						}
						return nil
					}
				})
				f.m.SetDraftRefs(noDrafts)
				in, h := f.space("Notes")
				p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
				if err != nil {
					t.Fatal(err)
				}
				// Not committed yet: the move takes what a quiet period would still have held.
				as, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A"))
				if err != nil {
					t.Fatal(err)
				}
				rel := strings.TrimPrefix(as.Rel, "assets/")
				bare := filterBare(t)
				if _, err := f.m.ConnectAssets(ctx, h, fileTokenReq(bare)); err != nil {
					t.Fatal(err)
				}
				if _, started, err := f.m.StartMove(ctx, h, f.user.ID, ""); err != nil || !started {
					t.Fatalf("starting the move: %v %v", started, err)
				}
				if stop != "" {
					waitFor(t, stopped.Load)
					h.Release()
					f.m.Close()
					f.m = f.open()
					f.m.SetDraftRefs(noDrafts)
					if h, err = f.m.Open(ctx, f.user, in.ID); err != nil {
						t.Fatal(err)
					}
				}
				defer h.Release()
				waitFor(t, func() bool {
					v, err := f.m.AssetsRemote(ctx, h)
					return err == nil && v.Move != nil && v.Move.State == MoveDone
				})
				if !hasFile(t, bare, rel) {
					t.Fatalf("%s is not in the attachment repository", rel)
				}
				if n := h.Space.LocalAssets(10); n != 0 {
					t.Fatalf("%d files are still in assets/", n)
				}
				if body, _, err := readAsset(t, h.Space, as.Rel); err != nil || body != "A" {
					t.Fatalf("read: %q %v", body, err)
				}
				if _, err := h.Space.PutAsset(space.Author{}, p.ID, "b.txt", []byte("B")); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
