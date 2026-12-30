package spaces

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What happens around a change of the place a space keeps its attachments in.

// A file that somebody committed in assets/ of the space's own repository is no attachment
// the server keeps. Its pages show it wherever the attachments are, the public ones too.
func TestAFileOfTheSpacesOwnRepositoryIsPublicWhereverTheAttachmentsAre(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		req := f.request()
		req.Attachments = &ConnectAttachments{Stay: true}
		f.connect(req)
		dir := "assets/" + f.page + "/"
		rel := dir + "own.png"
		c := filepath.Join(t.TempDir(), "c")
		runGit(t, filepath.Dir(c), "clone", "-q", f.remote, "c")
		if err := os.MkdirAll(filepath.Join(c, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c, rel), []byte("OWN"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../.git/config", filepath.Join(c, dir, "link.png")); err != nil {
			t.Fatal(err)
		}
		runGit(t, c, "add", "-f", ".")
		runGit(t, c, "-c", "user.name=B", "-c", "user.email=b@example.test", "commit", "-qm", "own")
		runGit(t, c, "push", "-q", "origin", "HEAD:main")
		if err := f.h.Space.Pull(ctx, true); err != nil {
			t.Fatal(err)
		}
		see := func(when, place string) {
			t.Helper()
			if p := f.place(); p != place {
				t.Fatalf("%s: the place is %s", when, p)
			}
			if b, _, err := readAsset(t, f.h.Space, rel); err != nil || b != "OWN" {
				t.Fatalf("%s: a member reads %q %v", when, b, err)
			}
			fl, size, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel)
			if err != nil {
				t.Fatalf("%s: a reader: %v", when, err)
			}
			b, _ := io.ReadAll(fl)
			fl.Close()
			if string(b) != "OWN" || size != 3 {
				t.Fatalf("%s: a reader reads %q, %d bytes", when, b, size)
			}
			want := strings.TrimSpace(runGit(t, c, "rev-parse", "HEAD:"+rel))
			if id, size, ok := f.m.PublicAssetID(ctx, f.in.ID, rel); !ok || id != want || size != 3 {
				t.Fatalf("%s: its id is %q %d %v, not %q", when, id, size, ok, want)
			}
			// What is not there is not found, and what is no file of the space is not given.
			for _, no := range []string{dir + "missing.png", dir + "link.png", "assets/../.git/config", dir + strings.Repeat("n", 300) + ".png"} {
				if fl, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, no); err == nil {
					fl.Close()
					t.Fatalf("%s: %s was opened", when, no)
				} else if !errors.Is(err, ErrNotFound) {
					t.Fatalf("%s: %s: %v", when, no, err)
				}
				if _, _, ok := f.m.PublicAssetID(ctx, f.in.ID, no); ok {
					t.Fatalf("%s: %s has an id", when, no)
				}
			}
			f.readsAll()
		}
		see("on the disk", store.AttachmentsDisk)
		areq := fileTokenReq(f.aRemote)
		areq.UserID = f.user.ID
		if _, err := f.m.ConnectAssets(ctx, f.h, areq); err != nil {
			t.Fatal(err)
		}
		if j := f.job(ended); j.State != store.JobDone {
			t.Fatalf("%s %q", j.State, j.Error)
		}
		see("in the repository", store.AttachmentsGit)
		f.restart()
		see("after a restart", store.AttachmentsGit)
		if _, _, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); err != nil {
			t.Fatal(err)
		}
		f.job(func(j *store.Job) bool { return ended(j) && directionOf(j) == MoveBack })
		see("back on the disk", store.AttachmentsDisk)

		// The credential of the repository they came back from is renewed: they stay.
		if _, err := f.m.ConnectAssets(ctx, f.h, areq); err != nil {
			t.Fatal(err)
		}
		if j, err := store.LastJobOf(ctx, st.Q(), MoveKind, f.in.ID); err != nil || directionOf(j) != MoveBack {
			t.Fatalf("a move began: %+v %v", j, err)
		}
		if r, err := store.GetRemote(ctx, st.Q(), f.in.ID, store.RoleAssets); err != nil || !r.MovedBack() {
			t.Fatalf("%+v %v", r, err)
		}
		see("with a new credential", store.AttachmentsDisk)
	})
}

// The same for a space that has no attachments any more.
func TestANewCredentialLeavesASpaceWithoutAttachmentsOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		f.connect(f.request())
		f.moved()
		if _, _, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); err != nil {
			t.Fatal(err)
		}
		f.job(func(j *store.Job) bool { return ended(j) && directionOf(j) == MoveBack })
		f.removeAll()
		areq := fileTokenReq(f.aRemote)
		areq.UserID = f.user.ID
		if _, err := f.m.ConnectAssets(ctx, f.h, areq); err != nil {
			t.Fatal(err)
		}
		if p := f.place(); p != store.AttachmentsDisk {
			t.Fatalf("the place is %s", p)
		}
	})
}

// removeAll takes every attachment away.
func (f *diskMoveFixture) removeAll() {
	f.t.Helper()
	for rel := range f.want {
		f.remove(rel)
		delete(f.want, rel)
	}
}

// All of a space in the site's storage counts already, its attachment repository too.
func TestASpaceInTheSitesStorageIsChargedOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		id := f.in.ID
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET location = 'site' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if _, counted, err := st.SetSiteSpaceSize(ctx, id, 1100, time.Now()); err != nil || !counted {
			t.Fatal(counted, err)
		}
		row, err := store.GetAdminSpace(ctx, st.Q(), store.AllTenants(), id)
		if err != nil {
			t.Fatal(err)
		}
		size := int64(100)
		row.SizeBytes = &size
		limit := func(n int64) {
			t.Helper()
			if _, err := settings.Of(st).SetSite(ctx, settings.QuotaBytes, settings.Change{HasValue: true, Value: n}); err != nil {
				t.Fatal(err)
			}
		}
		limit(1500)
		if err := f.m.checkRoomOnServer(ctx, id, row, 1000, 0); err != nil {
			t.Errorf("1100 bytes that count already, of 1500: %v", err)
		}
		// What the space is more than was counted is still charged.
		var over *QuotaError
		if err := f.m.checkRoomOnServer(ctx, id, row, 1600, 0); !errors.As(err, &over) {
			t.Errorf("600 bytes more, of 1500 with 1100 used: %v", err)
		}
	})
}

// An attachment that came just when a space without any was given its repository goes there
// by the ordinary move.
func TestAnAttachmentThatCameMeanwhileMovesAfterAll(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		req := f.request()
		req.Attachments = &ConnectAttachments{Stay: true}
		f.connect(req)
		f.removeAll()
		var once sync.Once
		f.m.testHook = func(point string) {
			if point == "disk-empty" {
				once.Do(func() {
					if _, err := st.Q().Exec(ctx, `UPDATE attachments SET state = 'live', removed_at = 0, removed_by = '', removal = '' WHERE space_id = ? AND path = ?`, f.in.ID, below(f.removed)); err != nil {
						t.Error(err)
					}
				})
			}
		}
		areq := fileTokenReq(f.aRemote)
		areq.UserID = f.user.ID
		if _, err := f.m.ConnectAssets(ctx, f.h, areq); err != nil {
			t.Fatal(err)
		}
		if j := f.job(ended); j.State != store.JobDone {
			t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
		}
		if p := f.place(); p != store.AttachmentsGit {
			t.Fatalf("the place is %s", p)
		}
		if !hasFile(t, f.aRemote, below(f.removed)) {
			t.Fatal("it is not in the repository")
		}
	})
}

// The new repository is looked at over the network after the change: uploads do not wait for
// that, and one that was given the disk before goes to the repository.
func TestUploadsGoOnWhileTheNewRepositoryIsLookedAt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		req := f.request()
		req.Attachments = &ConnectAttachments{Stay: true}
		f.connect(req)
		f.removeAll()
		b, err := f.m.diskBackendOf(ctx, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		var looked, shut atomic.Bool
		f.net.setFetch(func(string, []string) string {
			if p, err := store.SpaceAttachments(ctx, st.Q(), f.in.ID); err != nil || p != store.AttachmentsGit {
				return ""
			}
			if looked.CompareAndSwap(false, true) {
				if b.t.begin() {
					b.t.end()
				} else {
					shut.Store(true)
				}
			}
			return ""
		})
		areq := fileTokenReq(f.aRemote)
		areq.UserID = f.user.ID
		if _, err := f.m.ConnectAssets(ctx, f.h, areq); err != nil {
			t.Fatal(err)
		}
		if p := f.place(); p != store.AttachmentsGit {
			t.Fatalf("the place is %s", p)
		}
		if !looked.Load() || shut.Load() {
			t.Fatalf("looked %v, uploads held %v", looked.Load(), shut.Load())
		}
		who := gitstore.Identity{Name: "Bo"}
		if err := b.Put(ctx, []space.AssetFile{{Rel: f.page + "/late.png", Data: []byte("LATE")}}, who, who); err != nil {
			t.Fatal(err)
		}
		if !hasFile(t, f.aRemote, f.page+"/late.png") {
			t.Fatal("it is not in the repository")
		}
	})
}

// The move of a whole space to the server whose record was made though the answer was an
// error: the space is on the server, and does not follow its old repository again.
func TestAMoveToTheServerWhoseRecordWasMadeAllTheSameEnds(t *testing.T) {
	defer smallBackGroups(1)()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var armed atomic.Bool
		f := newDiskBack(t, st, func(o *Options) {
			o.MoveHook = func(_ context.Context, _, at string) error {
				if at == "recorded" && armed.CompareAndSwap(true, false) {
					return errors.New("the connection to the database was lost")
				}
				return nil
			}
		})
		armed.Store(true)
		j, err := f.m.StartStorageMove(ctx, MoveRequest{SpaceID: f.in.ID, To: ModeServer, By: f.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		if j = waitJob(t, f.m, j.ID, func(j *store.Job) bool { return ended(j) || waitsAgain(j) }); j.State != store.JobDone {
			t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
		}
		if armed.Load() {
			t.Fatal("the record was not reached")
		}
		if _, ok := f.h.Space.Remote(); ok {
			t.Fatal("the space follows its old repository")
		}
		f.onTheDisk()
		f.restart()
		f.onTheDisk()
	})
}

// A repository that looked empty is looked at once more before it is let go with a move to
// another organisation: somebody may have pushed to it, and then the space keeps it.
func TestARepositoryIsLookedAtBeforeItIsLetGo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		pushed, away bool
		want         string
	}{
		"empty":       {want: store.AttachmentsDisk},
		"pushed to":   {pushed: true, want: store.AttachmentsGit},
		"unreachable": {away: true, want: store.AttachmentsGit},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newMoveEnv(t, st, "")
				onDisk(e.opt)
				net := &moveNet{Runner: e.opt.RemoteRunner}
				e.opt.RemoteRunner = net
				e.m = e.restart()
				runJobs(e.m, st)
				noCooldown(t, st)
				in, err := e.m.Create(ctx, e.user.ID, "Bare")
				if err != nil {
					t.Fatal(err)
				}
				j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeTenant, By: e.user.ID})
				if err != nil {
					t.Fatal(err)
				}
				if j = jobEnded(t, e.m, j.ID); j.State != store.JobDone {
					t.Fatalf("%s %q", j.State, j.Error)
				}
				row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.Q().Exec(ctx, `INSERT INTO tenant_members(tenant_id, user_id, role, state, via, joined) VALUES (?, ?, 'member', 'active', 'admin', 1)`, store.DefaultTenantID, e.user.ID); err != nil {
					t.Fatal(err)
				}
				if c.pushed {
					push(t, e.f.BareDir("kazuhahub/"+strings.TrimSuffix(filepath.Base(row.URL), ".git")), "PAGE/theirs.png", "THEIRS")
				}
				if c.away {
					net.setFetch(func(string, []string) string { return netGone })
				}
				if _, err := e.m.MoveToTenant(ctx, TenantMove{SpaceID: in.ID, From: orgTenant, To: store.DefaultTenantID, Owner: e.user.ID}); err != nil {
					t.Fatal(err)
				}
				if p, err := store.SpaceAttachments(ctx, st.Q(), in.ID); err != nil || p != c.want {
					t.Fatalf("the place is %s %v", p, err)
				}
				if _, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleAssets); (err == nil) != (c.want == store.AttachmentsGit) {
					t.Fatalf("its row: %v", err)
				}
			})
		})
	}
}
