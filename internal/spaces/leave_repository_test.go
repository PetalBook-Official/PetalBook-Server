package spaces

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space that goes to another repository takes along everything the one it leaves
// holds, and one of the site's is deleted later only when that is so.

// atSite is a space in the site's organization, with its repository there and the
// installation it is reached through.
func atSite(t *testing.T, st *store.Store) (e *resumeEnv, bare string, install int64) {
	t.Helper()
	e = newResumeEnv(t, st, false, func(context.Context, string, string) error { return nil })
	e.f.AddOrg("site-org", "tang")
	install, now := e.f.Install("site-org", "all"), e.clk.Now()
	if err := store.ClaimGitHubInstallation(ctx, st.Q(), store.GitHubInstallation{Provider: "github", ID: install, Account: "site-org", AccountType: "Organization",
		OwnerTenant: store.DefaultTenantID, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TGSITE", Owner: store.SiteOwner, ProviderID: store.ProviderGitHub,
		InstallationID: install, Namespace: "site-org", App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	e.runOn()
	j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeSite, By: e.user.ID, ByName: e.user.Username, Stay: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
		t.Fatalf("%s %q", got.State, got.Error)
	}
	url := strings.TrimSuffix(mustRemote(t, st, e.in.ID).URL, ".git")
	return e, e.f.BareDir("site-org/" + url[strings.LastIndex(url, "/")+1:]), install
}

// withOldVersions has a space follow bare as a partial clone that lacks an old
// version of a page.
func withOldVersions(t *testing.T, e *ghEnv, id, bare string) *Handle {
	t.Helper()
	partialPolicy(t, e.st, "allow")
	gitCmd(t, bare, "config", "uploadpack.allowFilter", "true")
	gitCmd(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")
	push(t, bare, "V.md", pageFile("THER000009", "V", "one\n"))
	push(t, bare, "V.md", pageFile("THER000009", "V", "two\n"))
	if err := e.m.PullNow(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Evict(ctx, id, EvictOptions{AdminRequest: true}); err != nil {
		t.Fatal(err)
	}
	h, err := e.m.Open(ctx, e.user, id)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Space.Partial() {
		t.Fatal("the clone has everything")
	}
	return h
}

func siteRepoState(t *testing.T, st *store.Store, id string) (state string) {
	t.Helper()
	if err := st.Q().QueryRow(ctx, `SELECT state FROM storage_target_repos WHERE space_id = ? AND role = 'content'`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func to(e *ghEnv, bare string) ConnectRequest {
	req := fileTokenReq(bare)
	req.UserID = e.user.ID
	return req
}

func TestWhatReachedTheOldRepositoryGoesAlong(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, bare, _ := atSite(t, st)
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		push(t, bare, "Direct.md", pageFile("THER000009", "Direct", "written straight in the repository\n"))
		own := filterBare(t)
		if _, err := e.m.Connect(ctx, h, to(e.ghEnv, own)); err != nil {
			t.Fatal(err)
		}
		if l := gitCmd(t, own, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(l, "Direct.md") {
			t.Fatalf("left behind: %s", l)
		}
		if s := siteRepoState(t, st, e.in.ID); s != store.TargetRepoBehind {
			t.Fatal(s)
		}
		// From one of its own to another.
		push(t, own, "Later.md", pageFile("THER000010", "Later", "once more\n"))
		next := filterBare(t)
		if _, err := e.m.Connect(ctx, h, to(e.ghEnv, next)); err != nil {
			t.Fatal(err)
		}
		if l := gitCmd(t, next, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(l, "Later.md") {
			t.Fatalf("left behind: %s", l)
		}
	})
}

// What is pushed there while the space changes over keeps the repository.
func TestARepositoryOfTheSiteWithMoreInItIsKept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, bare, _ := atSite(t, st)
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		e.m.opt.MoveHook = func(_ context.Context, _, step string) error {
			if step == "connect:switched" {
				push(t, bare, "Direct.md", pageFile("THER000009", "Direct", "at the last moment\n"))
			}
			return nil
		}
		if _, err := e.m.Connect(ctx, h, to(e.ghEnv, filterBare(t))); err != nil {
			t.Fatal(err)
		}
		if s := siteRepoState(t, st, e.in.ID); s != store.TargetRepoReleased {
			t.Fatal(s)
		}
		rows := auditRows(t, st, "space_storage_moved")
		if last := rows[len(rows)-1]; last["to"] != ModeOwn || last["repositoryKept"] != true {
			t.Fatalf("%+v", rows)
		}
	})
}

// The same for a move back to the server.
func TestAMoveKeepsARepositoryOfTheSiteWithMoreInIt(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"nothing more": false, "written at the last moment": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e, bare, _ := atSite(t, st)
				e.m.opt.MoveHook = func(_ context.Context, _, step string) error {
					if late && step == "attachments-back" {
						push(t, bare, "Direct.md", pageFile("THER000009", "Direct", "at the last moment\n"))
					}
					return nil
				}
				e.clk.Advance(40 * 24 * time.Hour) // the cooldown is over
				j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeServer, By: e.user.ID, ByName: e.user.Username, Stay: true})
				if err != nil {
					t.Fatal(err)
				}
				if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
					t.Fatalf("%s %q", got.State, got.Error)
				}
				want := store.TargetRepoBehind
				if late {
					want = store.TargetRepoReleased
				}
				if s := siteRepoState(t, st, e.in.ID); s != want {
					t.Fatal(s)
				}
				rows := auditRows(t, st, "space_storage_moved")
				if kept := rows[len(rows)-1]["repositoryKept"] == true; kept != late {
					t.Fatalf("%+v", rows)
				}
			})
		})
	}
}

// A space that begins again leaves the only copy of its earlier versions behind.
func TestBeginningAgainKeepsTheRepositoryOfTheSite(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, bare, install := atSite(t, st)
		h := withOldVersions(t, e.ghEnv, e.in.ID, bare)
		defer h.Release()
		e.f.SetInstall(install, func(i *githubapptest.Install) { i.Suspended = true })
		own := filterBare(t)
		req := to(e.ghEnv, own)
		_, err := e.m.Connect(ctx, h, req)
		incomplete(t, err, true)
		req.StartAgain = true
		if _, err := e.m.Connect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		begunAgain(t, own, map[string]string{"V.md": "two"})
		if s := siteRepoState(t, st, e.in.ID); s != store.TargetRepoReleased {
			t.Fatal(s)
		}
	})
}

// A repository that has another name is not gone: its history goes along, also when
// another one has the old name by now.
func TestARenamedRepositoryIsNotTakenForGone(t *testing.T) {
	t.Parallel()
	for name, taken := range map[string]bool{"renamed": false, "and another one at the old name": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newGHEnv(t, st)
				in, err := e.create("Notes", "kazuhahub", "notes", true)
				if err != nil {
					t.Fatal(err)
				}
				h := withOldVersions(t, e, in.ID, e.f.BareDir("kazuhahub/notes"))
				defer h.Release()
				e.f.RenameRepo("kazuhahub/notes", "kazuhahub/diary")
				if taken {
					e.f.AddRepo("kazuhahub", "notes", true)
				}
				old, next := e.f.BareDir("kazuhahub/diary"), filterBare(t)
				if _, err := e.m.Connect(ctx, h, to(e, next)); err != nil {
					t.Fatalf("%v\n%s", err, e.logs)
				}
				if a, b := gitCmd(t, old, "rev-parse", "main"), gitCmd(t, next, "rev-parse", "main"); a != b {
					t.Fatalf("%s there, %s here", a, b)
				}
				if n := gitCmd(t, next, "rev-list", "--count", "main"); n == "1" {
					t.Fatal("the earlier versions are not there")
				}
				gitCmd(t, next, "fsck", "--full")
			})
		})
	}
}

// While the platform cannot say where the repository is, nothing is given up.
func TestAPlatformThatCannotSayGivesNothingUp(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st)
		in, err := e.create("Notes", "kazuhahub", "notes", true)
		if err != nil {
			t.Fatal(err)
		}
		row := mustRemote(t, st, in.ID)
		if e.m.mayBeElsewhere(ctx, in.ID, row) {
			t.Fatal("it is where it was")
		}
		e.f.RenameRepo("kazuhahub/notes", "kazuhahub/diary")
		if !e.m.mayBeElsewhere(ctx, in.ID, row) {
			t.Fatal("it is at another address")
		}
		e.f.DeleteRepo("kazuhahub/diary")
		if e.m.mayBeElsewhere(ctx, in.ID, row) {
			t.Fatal("it is gone")
		}
		e.f.Server.Close()
		if !e.m.mayBeElsewhere(ctx, in.ID, row) {
			t.Fatal("nobody could say")
		}
	})
}

// With another repository at the old name, a pull finds the space's own too.
func TestAPullFindsTheRepositoryBehindAnotherAtItsOldName(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st)
		in, err := e.create("Notes", "kazuhahub", "notes", true)
		if err != nil {
			t.Fatal(err)
		}
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		addTitled(t, h.Space, "Before")
		e.f.RenameRepo("kazuhahub/notes", "kazuhahub/diary")
		e.f.AddRepo("kazuhahub", "notes", true)
		v, err := e.m.Sync(ctx, h)
		if err != nil || !strings.HasSuffix(v.URL, "/kazuhahub/diary.git") || v.State != store.RemoteOK {
			t.Fatalf("%+v %v\n%s", v, err, e.logs)
		}
	})
}

// The answer to the push of what was written meanwhile is lost: a later run knows
// that commit for the space's own.
func TestBeginningAgainKnowsItsSecondCommit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, _ := f.partialSpace(t)
		defer h.Release()
		r := &connectRun{m: f.m, id: in.ID, params: connectParams{StartAgain: true}, cp: connectCheckpoint{Begun: "a1", BegunNext: "b2"}}
		if got, err := r.begun(ctx, "b2"); err != nil || got != begunThere || r.cp.Begun != "b2" {
			t.Fatalf("%v %v %+v", got, err, r.cp)
		}
		if _, err := r.begun(ctx, "c3"); !errors.Is(err, errWroteMeanwhile) {
			t.Fatalf("%v", err)
		}
	})
}

// The answer to the commit that records the new repository is lost: the space
// follows the one the database names.
func TestASwitchWhoseAnswerWasLostIsNotTakenBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, bare, _ := atSite(t, st)
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		e.m.opt.MoveHook = func(_ context.Context, _, step string) error {
			if step == "connect:recorded" {
				return errors.New("the connection to the database was lost")
			}
			return nil
		}
		own := filterBare(t)
		if _, err := e.m.Connect(ctx, h, to(e.ghEnv, own)); err != nil {
			t.Fatal(err)
		}
		if url, _, _ := h.Space.RemoteInfo(); url != mustRemote(t, st, e.in.ID).URL {
			t.Fatalf("the space follows %s", url)
		}
		addTitled(t, h.Space, "WrittenAfter")
		if l := gitCmd(t, own, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(l, "WrittenAfter") {
			t.Fatalf("not in the new repository: %s", l)
		}
		if l := gitCmd(t, bare, "ls-tree", "-r", "--name-only", "main"); strings.Contains(l, "WrittenAfter") {
			t.Fatal("written to the repository that is deleted later")
		}
	})
}

// A move of the attachments to the site's organization that failed left all of them on
// the server's disk: they stay there, and the space may go.
func TestAttachmentsStillOnTheDiskDoNotHoldASpaceAtTheSite(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, _, _ := atSite(t, st)
		row := *mustRemote(t, st, e.in.ID)
		row.Role, row.URL, row.RepoID = store.RoleAssets, strings.TrimSuffix(row.URL, ".git")+"-assets.git", row.RepoID+1000
		if err := store.PutRemote(ctx, st.Q(), row); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET attachments = 'disk' WHERE id = ?`, e.in.ID); err != nil {
			t.Fatal(err)
		}
		e.m.forgetPlace(e.in.ID)
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if _, err := e.m.PlanMove(ctx, e.in.ID, ModeOwn); err != nil {
			t.Fatal(err)
		}
		req := to(e.ghEnv, filterBare(t))
		req.Attachments = &ConnectAttachments{Stay: true}
		if _, err := e.m.Connect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetRemote(ctx, st.Q(), e.in.ID, store.RoleAssets); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the row at the site is still there: %v", err)
		}
		if on, err := e.m.onDisk(ctx, e.in.ID); err != nil || !on {
			t.Fatal(on, err)
		}
	})
}

// The audit row of a move that a restart cut after its switch says the same.
func TestAMoveTakenUpSaysThatTheRepositoryIsKept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e, bare, _ := atSite(t, st)
		s := &stopAt{step: "recorded", hit: make(chan struct{})}
		e.m.opt.MoveHook = func(ctx context.Context, id, step string) error {
			if step == "attachments-back" {
				push(t, bare, "Direct.md", pageFile("THER000009", "Direct", "at the last moment\n"))
			}
			return s.hook(ctx, id, step)
		}
		e.clk.Advance(40 * 24 * time.Hour) // the cooldown is over
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeServer, By: e.user.ID, ByName: e.user.Username, Stay: true})
		if err != nil {
			t.Fatal(err)
		}
		reach(t, st, j.ID, s)
		if got := jobEnded(t, e.again(), j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if s := siteRepoState(t, st, e.in.ID); s != store.TargetRepoReleased {
			t.Fatal(s)
		}
		if rows := auditRows(t, st, "space_storage_moved"); rows[len(rows)-1]["repositoryKept"] != true {
			t.Fatalf("%+v", rows)
		}
	})
}

// Only a refusal says that a space cannot follow its repository to a new address: an
// error of the database does not.
func TestOnlyARefusalSaysThatARepositoryCannotBeFollowed(t *testing.T) {
	t.Parallel()
	for _, err := range []error{errOtherAccount, ErrTargetBound, &RepoInUseError{}, store.ErrNotFound} {
		if !refusedAddress(err) {
			t.Errorf("%v is a refusal", err)
		}
	}
	for _, err := range []error{errors.New("the database is locked"), context.DeadlineExceeded} {
		if refusedAddress(err) {
			t.Errorf("%v is none", err)
		}
	}
}
