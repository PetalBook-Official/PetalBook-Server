package spaces

// What a move does when the world changed while it waited or was stopped.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// runAhead starts a runner whose clock jumps to whatever a job waits for.
func (e *resumeEnv) runAhead() {
	clock := &jobsClock{}
	o := jobs.Options{Store: e.st}
	clock.options(&o)
	r := jobs.New(o)
	e.m.UseJobs(r)
	r.Start()
}

// write adds a page to the space, as a person working during a move does.
func (e *resumeEnv) write(m *Manager, title string) {
	e.t.Helper()
	h, err := m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		e.t.Error(err)
		return
	}
	defer h.Release()
	if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: title}}}); err != nil {
		e.t.Error(err)
	}
}

// has checks the space's pages for a title.
func (e *resumeEnv) has(m *Manager, title string) bool {
	e.t.Helper()
	h, err := m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer h.Release()
	for _, got := range titles(e.t, h.Space) {
		if strings.Contains(got, title) {
			return true
		}
	}
	return false
}

func (e *resumeEnv) theirs() {
	e.t.Helper()
	push(e.t, e.f.BareDir("kazuhahub/own"), "Theirs.md", pageFile("THRS000001", "Theirs", "theirs\n"))
}

var offline = &gitstore.NetError{Kind: gitstore.KindOffline}

// When the old remote cannot be followed again the space stays on the new one,
// and the record says so.
func TestAWayBackThatFailsFinishesTheMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var once sync.Once
		var e *resumeEnv
		e = newResumeEnv(t, st, true, func(_ context.Context, _, step string) (err error) {
			if step == "switched" {
				once.Do(func() {
					e.write(e.m, "During")
					e.theirs()
					err = &connections.Error{Code: connections.CodeRateLimited, RetryAfter: time.Hour}
				})
			}
			return err
		})
		e.runOn()
		j := e.start(ModeTenant)
		waitJob(t, e.m, j.ID, func(j *store.Job) bool {
			return store.JobEnded(j.State) || j.State == store.JobQueued && !j.NotBefore.IsZero()
		})
		got := jobEnded(t, e.m, j.ID)
		if got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		row := mustRemote(t, st, e.in.ID)
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		url, _, _ := h.Space.RemoteInfo()
		h.Release()
		if row.TargetID != "TG1" || row.URL != url {
			t.Fatalf("the record says %s, the space follows %s", row.URL, url)
		}
		if !e.has(e.m, "During") {
			t.Fatal("what was written is gone")
		}
	})
}

func TestWhatReachedTheOldRemoteComesAlong(t *testing.T) {
	t.Parallel()
	for to, step := range map[string]string{ModeTenant: "created", ModeServer: "history"} {
		t.Run(to, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var e *resumeEnv
				e = newResumeEnv(t, st, true, func(_ context.Context, _, at string) error {
					if at == step {
						e.theirs()
					}
					return nil
				})
				e.runOn()
				j := e.start(to)
				if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
					t.Fatalf("%s %q", got.State, got.Error)
				}
				if !e.has(e.m, "Theirs") {
					t.Fatal("a commit on the old remote did not come along")
				}
			})
		})
	}
}

func TestACapThatCanNeverBeMetEndsTheMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		capCreates(t, st, 0)
		e.runAhead()
		j := e.start(ModeTenant)
		got := jobEnded(t, e.m, j.ID)
		if got.State != store.JobFailed || !strings.Contains(got.Error, "too small") {
			t.Fatalf("%s %q", got.State, got.Error)
		}
	})
}

// A cap of one an hour makes a space with attachments in two hours.
func TestACapOfOneMakesTheRepositoriesOneAtATime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, true, nil)
		capCreates(t, st, 1)
		e.runOn()
		j := e.start(ModeTenant)
		eventuallyIn(t, time.Minute, "the move did not end", func() bool {
			got, err := e.m.runner().Get(ctx, store.AllTenants(), j.ID)
			if err == nil && got.State == store.JobQueued {
				e.clk.Advance(3 * time.Minute) // not during a try
			}
			return err == nil && store.JobEnded(got.State)
		})
		if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
	})
}

func capCreates(t *testing.T, st *store.Store, perHour int64) {
	t.Helper()
	if _, err := settings.Of(st).SetSite(ctx, settings.StorageTargetCreatesPerHour, settings.Change{HasValue: true, Value: perHour}); err != nil {
		t.Fatal(err)
	}
}

// A platform that stays away ends a move, with attachments or without: copying
// nothing is no progress.
func TestAMoveGivesUpOnAHostThatStaysAway(t *testing.T) {
	t.Parallel()
	for name, own := range map[string]bool{"without attachments": false, "with attachments": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newResumeEnv(t, st, own, func(_ context.Context, _, step string) error {
					if step == "pushed" {
						return offline
					}
					return nil
				})
				e.runAhead()
				j := e.start(ModeTenant)
				got := jobEnded(t, e.m, j.ID)
				if got.State != store.JobFailed || got.Attempt > maxFruitless+2 || strings.Count(got.Error, "no progress") != 1 {
					t.Fatalf("%s after %d: %q", got.State, got.Attempt, got.Error)
				}
			})
		})
	}
}

func TestAHostThatComesBackLetsTheMoveFinish(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var n atomic.Int64
		e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "pushed" && n.Add(1) <= 2 {
				return offline
			}
			return nil
		})
		e.runAhead()
		j := e.start(ModeTenant)
		if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
	})
}

// A move stopped after the switch and taken up once the space followed its old
// remote again finds its own later pages in the new repository, and says so.
func TestALaterEditInTheNewRepositoryIsNamed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := &stopAt{step: "switched", hit: make(chan struct{})}
		var e *resumeEnv
		e = newResumeEnv(t, st, true, func(c context.Context, space, step string) error {
			if step == "switched" {
				e.write(e.m, "During")
				e.theirs()
			}
			return s.hook(c, space, step)
		})
		j := e.start(ModeTenant)
		reach(t, st, j.ID, s)
		if err := e.m.Close(); err != nil {
			t.Fatal(err)
		}
		o := *e.opt
		o.MoveHook = nil
		m, err := NewAccounts(o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		h, err := m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Space.Pull(ctx, true); err != nil {
			t.Fatal(err)
		}
		h.Release()
		r := jobs.New(jobs.Options{Store: st})
		m.UseJobs(r)
		r.Start()
		got := jobEnded(t, e.m, j.ID)
		if got.State != store.JobFailed || !strings.Contains(got.Error, "kazuhahub/notes") || !strings.Contains(got.Error, "own later edits") {
			t.Fatalf("%s %q", got.State, got.Error)
		}
	})
}

func TestAnAttachmentRemovedDuringAMoveStaysRemoved(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *resumeEnv
		var rel string
		e = newResumeEnv(t, st, true, func(c context.Context, id, step string) error {
			if step != "assets-copied" {
				return nil
			}
			repo, _, err := e.m.assetRepo(c, id)
			if err != nil {
				return err
			}
			svc := e.m.serviceIdentity()
			_, err = repo.RemoveFiles(c, []string{rel}, "remove", svc, svc)
			return err
		})
		rel = strings.TrimPrefix(e.asset, space.AssetsDir+"/")
		e.runOn()
		j := e.start(ModeTenant)
		if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		repo, _, err := e.m.assetRepo(ctx, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := repo.Refresh(ctx, true); err != nil {
			t.Fatal(err)
		}
		if files := repo.Files(); len(files) != 0 {
			t.Fatalf("it came back: %v", files)
		}
	})
}

// A move that wakes while something else holds the space for a moment waits, and
// is not ended.
func TestAMoveThatFindsTheSpaceMarkedWaits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var n atomic.Int64
		e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "created" && n.Add(1) == 1 {
				return &connections.Error{Code: connections.CodeRateLimited, RetryAfter: time.Minute}
			}
			return nil
		})
		clock := &jobsClock{}
		release := make(chan struct{})
		o := jobs.Options{Store: st}
		clock.options(&o)
		after := o.After
		o.After = func(d time.Duration) <-chan time.Time { <-release; return after(d) }
		r := jobs.New(o)
		e.m.UseJobs(r)
		r.Start()
		j := e.start(ModeTenant)
		waitJob(t, e.m, j.ID, waitsAgain)
		if !e.m.beginStorageMove(e.in.ID, "bulk") {
			t.Fatal("not marked")
		}
		close(release)
		waitJob(t, e.m, j.ID, func(j *store.Job) bool { return store.JobEnded(j.State) || j.Attempt >= 3 })
		e.m.endStorageMove(e.in.ID)
		if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
	})
}

func TestAWaitingMoveKeepsItsRepositoriesAndItsSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "created" {
				return &connections.Error{Code: connections.CodeRateLimited, RetryAfter: time.Hour}
			}
			return nil
		})
		e.runOn()
		j := e.start(ModeTenant)
		waitJob(t, e.m, j.ID, waitsAgain)
		name := e.madeRepo()
		repo := e.f.RepoByName(name)
		var used *RepoInUseError
		url := "https://github.com/" + name + ".git"
		if err := e.m.checkRepoFree(ctx, "OTHER", store.RoleContent, store.ProviderGitHub, repo.ID, url); !errors.As(err, &used) {
			t.Fatalf("another space's connection to it: %v", err)
		}
		if _, err := e.m.MoveToTenant(ctx, TenantMove{SpaceID: e.in.ID, From: orgTenant, To: store.DefaultTenantID, Owner: e.user.ID, Job: "merge"}); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("a merge: %v", err)
		}
	})
}

func TestACommitOfSomebodyElseStopsTheSwitch(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"pushed", "before-switch"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var e *resumeEnv
				e = newResumeEnv(t, st, false, func(_ context.Context, _, at string) error {
					if at == step {
						push(t, e.f.BareDir(e.madeRepo()), "Theirs.md", pageFile("THRS000001", "Theirs", "theirs\n"))
					}
					return nil
				})
				e.runOn()
				j := e.start(ModeTenant)
				got := jobEnded(t, e.m, j.ID)
				if got.State != store.JobFailed || !strings.Contains(got.Error, "somebody else wrote") {
					t.Fatalf("%s %q", got.State, got.Error)
				}
			})
		})
	}
}

// What a stopped run left in its job: a piece sent whose answer was lost is
// progress, and runs that end over and over without a word are not.
func TestWhatARestartedMoveCountsAsProgress(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]bool{"a lost answer": true, "nothing": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := &stopAt{step: "pushed", hit: make(chan struct{})}
				e := newResumeEnv(t, st, false, s.hook)
				j := e.start(ModeTenant)
				reach(t, st, j.ID, s)
				if err := e.m.Close(); err != nil {
					t.Fatal(err)
				}
				got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
				if err != nil {
					t.Fatal(err)
				}
				var cp moveCheckpoint
				if err := json.Unmarshal(got.Result, &cp); err != nil || cp.Landed == "" {
					t.Fatalf("%s %v", got.Result, err)
				}
				// Claiming the job counts one more.
				stalled := maxFruitless
				if lost {
					cp.Landed = ""
				} else {
					stalled = maxFruitless + 1
				}
				b, _ := json.Marshal(cp)
				if _, err := st.Q().Exec(ctx, `UPDATE jobs SET result = ?, stalled = ? WHERE id = ?`, string(b), stalled, j.ID); err != nil {
					t.Fatal(err)
				}
				var failed atomic.Bool
				o := *e.opt
				o.MoveHook = func(_ context.Context, _, step string) error {
					if step == "pushed" && lost && failed.CompareAndSwap(false, true) {
						return offline
					}
					return nil
				}
				m, err := NewAccounts(o)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { m.Close() })
				e.m = m
				e.runAhead()
				end := jobEnded(t, e.m, j.ID)
				if lost && end.State != store.JobDone || !lost && (end.State != store.JobFailed || !strings.Contains(end.Error, "no progress")) {
					t.Fatalf("%s %q", end.State, end.Error)
				}
			})
		})
	}
}

// What somebody else put into the new attachment repository while the move
// waited stops the move, and stays.
func TestAForeignAttachmentInTheNewRepositoryStopsTheMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *resumeEnv
		var once sync.Once
		e = newResumeEnv(t, st, true, func(_ context.Context, _, step string) error {
			if step == "assets-copied" {
				once.Do(func() { push(e.t, e.f.BareDir("kazuhahub/notes-assets"), "Theirs.txt", "theirs\n") })
			}
			return nil
		})
		e.runOn()
		j := e.start(ModeTenant)
		got := jobEnded(t, e.m, j.ID)
		if got.State != store.JobFailed || !strings.Contains(got.Error, "somebody else wrote") {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if !hasFile(t, e.f.BareDir("kazuhahub/notes-assets"), "Theirs.txt") {
			t.Fatal("their file is gone")
		}
	})
}

// A move between storage places records the new attachment repository's listing with
// its row.
func TestAStorageMoveRecordsTheNewListing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, true, func(context.Context, string, string) error { return nil })
		e.runOn()
		before, err := store.GetRemote(ctx, st.Q(), e.in.ID, store.RoleAssets)
		if err != nil {
			t.Fatal(err)
		}
		j := e.start(ModeTenant)
		if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		row, err := store.GetRemote(ctx, st.Q(), e.in.ID, store.RoleAssets)
		if err != nil || row.URL == before.URL {
			t.Fatal(row, err)
		}
		head, err := store.AssetsListingHead(ctx, st.Q(), e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(strings.TrimSuffix(row.URL, ".git"), "/")
		u := strings.Join(parts[len(parts)-2:], "/")
		if tip := gitCmd(t, e.f.BareDir(u), "rev-parse", "main"); head != tip {
			t.Fatalf("recorded %q, %s has %q", head, u, tip)
		}
		files, err := store.AssetsListing(ctx, st.Q(), e.in.ID)
		if err != nil || len(files) != 1 {
			t.Fatal(files, err)
		}
	})
}
