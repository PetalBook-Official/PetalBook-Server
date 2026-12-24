package spaces

// A storage move goes on after a restart, from the repositories it made and the
// commits the new one has accepted.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// stopAt is a move hook that holds the move at a step until the server stops.
type stopAt struct {
	step string
	hit  chan struct{}
	once sync.Once
}

func (s *stopAt) hook(ctx context.Context, _, step string) error {
	if step != s.step {
		return nil
	}
	s.once.Do(func() { close(s.hit) })
	<-ctx.Done()
	return ErrMoveCrash
}

type resumeEnv struct {
	*ghEnv
	opt   *Options
	in    Info
	pages int
	asset string
}

// newResumeEnv is an organisation with a storage target and a space with a page
// and an attachment: on the server, or (own) on a remote of its own with an
// attachment repository.
func newResumeEnv(t *testing.T, st *store.Store, own bool, hook func(context.Context, string, string) error) *resumeEnv {
	t.Helper()
	var opt *Options
	e := &resumeEnv{ghEnv: newGHEnv(t, st, func(o *Options) { o.MoveHook = hook; opt = o })}
	e.opt = opt
	e.org()
	now := e.clk.Now()
	if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TG1", Owner: orgTenant, ProviderID: store.ProviderGitHub, InstallationID: e.kazuhub,
		Namespace: "kazuhahub", App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	var err error
	if own {
		e.in, err = e.m.CreateWithSync(ctx, e.user.ID, "Notes", "", SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "own", Private: true, Create: true, Assets: &SyncAssets{Default: true}})
		if err == nil {
			abare := e.f.BareDir("kazuhahub/own-assets")
			gitCmd(t, abare, "config", "uploadpack.allowFilter", "true")
			gitCmd(t, abare, "config", "uploadpack.allowAnySHA1InWant", "true")
		}
	} else {
		e.in, err = e.m.Create(ctx, e.user.ID, "Notes")
	}
	if err != nil {
		t.Fatal(err)
	}
	h, err := e.m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Before"}}})
	if err != nil {
		t.Fatal(err)
	}
	as, err := h.Space.PutAsset(space.Author{}, p.ID, "a.png", []byte("PNG"))
	if err != nil {
		t.Fatal(err)
	}
	e.asset = as.Rel
	e.pages = len(titles(t, h.Space))
	return e
}

// again starts the server again, with a runner as the API gives it.
func (e *resumeEnv) again(opts ...func(*jobs.Options)) *Manager {
	e.t.Helper()
	if err := e.m.Close(); err != nil {
		e.t.Fatal(err)
	}
	o := *e.opt
	o.MoveHook = nil
	m, err := NewAccounts(o)
	if err != nil {
		e.t.Fatal(err)
	}
	jo := jobs.Options{Store: e.st}
	for _, f := range opts {
		f(&jo)
	}
	r := jobs.New(jo)
	m.UseJobs(r)
	r.Start()
	e.t.Cleanup(func() { m.Close() })
	return m
}

func (e *resumeEnv) start(to string) *store.Job {
	e.t.Helper()
	j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: to, By: e.user.ID})
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func reach(t *testing.T, st *store.Store, job string, s *stopAt) {
	t.Helper()
	select {
	case <-s.hit:
	case <-time.After(30 * time.Second):
		j, _ := store.GetJob(ctx, st.Q(), store.AllTenants(), job)
		t.Fatalf("the move did not reach %s: %+v", s.step, j)
	}
}

// moved checks that the space follows one repository of each role at the target,
// that no other was made, and that nothing is lost.
func (e *resumeEnv) moved(m *Manager, made int) {
	t := e.t
	t.Helper()
	var rows, used, other int
	for q, p := range map[string]*int{
		`SELECT COUNT(*) FROM remotes WHERE target_id = 'TG1'`:                      &rows,
		`SELECT COUNT(*) FROM storage_target_repos WHERE state = 'used'`:            &used,
		`SELECT COUNT(*) FROM storage_target_repos WHERE state IN ('made', 'left')`: &other,
	} {
		if err := e.st.Q().QueryRow(ctx, q).Scan(p); err != nil {
			t.Fatal(err)
		}
	}
	if rows != made || used != made || other != 0 {
		t.Fatalf("%d rows at the target, %d repositories used, %d more; want %d", rows, used, other, made)
	}
	e.whole(m)
}

func (e *resumeEnv) whole(m *Manager) {
	t := e.t
	t.Helper()
	h, err := m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	got := titles(t, h.Space)
	if len(got) != e.pages {
		t.Fatalf("%d pages, want %d", len(got), e.pages)
	}
	if body, _, err := readAsset(t, h.Space, e.asset); err != nil || body != "PNG" {
		t.Fatalf("the attachment: %q %v", body, err)
	}
}

func TestAMoveToTheTargetGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"history", "created", "assets-copied", "pushed", "before-switch", "switched", "verified"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := &stopAt{step: step, hit: make(chan struct{})}
				e := newResumeEnv(t, st, true, s.hook)
				j := e.start(ModeTenant)
				reach(t, st, j.ID, s)
				m := e.again()
				if got := jobEnded(t, st, j.ID); got.State != store.JobDone {
					t.Fatalf("%s %q", got.State, got.Error)
				}
				e.moved(m, 2)
				for _, name := range []string{"kazuhahub/own", "kazuhahub/own-assets"} {
					if !e.f.Exists(name) {
						t.Fatalf("%s is gone", name)
					}
				}
				if n := e.f.Count("POST", "/orgs/kazuhahub/repos"); n != 4 {
					t.Fatalf("%d repositories were made", n-2)
				}
			})
		})
	}
}

func TestAMoveToTheServerGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"history", "switching", "attachments-back"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := &stopAt{step: step, hit: make(chan struct{})}
				e := newResumeEnv(t, st, true, s.hook)
				j := e.start(ModeServer)
				reach(t, st, j.ID, s)
				m := e.again()
				if got := jobEnded(t, st, j.ID); got.State != store.JobDone {
					t.Fatalf("%s %q", got.State, got.Error)
				}
				var rows int
				if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM remotes`).Scan(&rows); err != nil || rows != 0 {
					t.Fatalf("%d rows %v", rows, err)
				}
				if mode, _, err := store.GetSpaceMode(ctx, st.Q(), e.in.ID); err != nil || mode != ModeServer {
					t.Fatalf("%q %v", mode, err)
				}
				e.whole(m)
			})
		})
	}
}

// madeRepo is the repository the move made for the space's content.
func (e *resumeEnv) madeRepo() string {
	e.t.Helper()
	var name string
	if err := e.st.Q().QueryRow(ctx, `SELECT full_name FROM storage_target_repos WHERE role = 'content'`).Scan(&name); err != nil {
		e.t.Fatal(err)
	}
	return name
}

func TestAForeignCommitStopsAMoveTakenUp(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"created", "pushed"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				s := &stopAt{step: step, hit: make(chan struct{})}
				e := newResumeEnv(t, st, false, s.hook)
				j := e.start(ModeTenant)
				reach(t, st, j.ID, s)
				name := e.madeRepo()
				bare := e.f.BareDir(name)
				if step == "pushed" {
					gitCmd(t, bare, "update-ref", "-d", "refs/heads/main")
				}
				push(t, bare, "Theirs.md", pageFile("THRS000001", "Theirs", "theirs\n"))
				theirs := gitCmd(t, bare, "rev-parse", "main")
				m := e.again()
				got := jobEnded(t, st, j.ID)
				if got.State != store.JobFailed || !strings.Contains(got.Error, "somebody else wrote") {
					t.Fatalf("%s %q", got.State, got.Error)
				}
				if now := gitCmd(t, bare, "rev-parse", "main"); now != theirs {
					t.Fatalf("their commit %s is now %s", theirs, now)
				}
				if mode, _, _ := store.GetSpaceMode(ctx, st.Q(), e.in.ID); mode != ModeServer {
					t.Fatalf("the mode is %s", mode)
				}
				e.whole(m)
			})
		})
	}
}

func TestARepositoryMadeAnewStopsAMoveTakenUp(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := &stopAt{step: "created", hit: make(chan struct{})}
		e := newResumeEnv(t, st, false, s.hook)
		j := e.start(ModeTenant)
		reach(t, st, j.ID, s)
		name := e.madeRepo()
		e.f.RepoByName(name).ID += 1000 // another repository under the name
		m := e.again()
		if got := jobEnded(t, st, j.ID); got.State != store.JobFailed {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if !e.f.Exists(name) {
			t.Fatal("somebody else's repository was deleted")
		}
		if out := gitCmd(t, e.f.BareDir(name), "for-each-ref"); out != "" {
			t.Fatalf("somebody else's repository was written to: %s", out)
		}
		e.whole(m)
	})
}

// A limit is waited out, however often it comes; meanwhile the move keeps what
// it made and the space's remotes are left alone.
func TestARateLimitDuringAMoveIsWaitedOut(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var n atomic.Int64
		e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "created" && n.Add(1) <= 5 {
				return &connections.Error{Code: connections.CodeRateLimited, RetryAfter: 40 * time.Minute}
			}
			return nil
		})
		clock := &jobsClock{}
		release := make(chan struct{})
		r := jobs.New(func() jobs.Options {
			o := jobs.Options{Store: st}
			clock.options(&o)
			after := o.After
			o.After = func(d time.Duration) <-chan time.Time { <-release; return after(d) }
			return o
		}())
		e.m.UseJobs(r)
		r.Start()
		j := e.start(ModeTenant)
		waitJob(t, st, j.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.m.Disconnect(ctx, h); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("disconnecting while the move waits: %v", err)
		}
		h.Release()
		if err := e.m.RunMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeTenant, By: e.user.ID}, "bulk", nil); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("a second move: %v", err)
		}
		// The repository of a move that waits is not one left by a failure.
		e.clk.Advance(time.Hour)
		if n, err := e.m.SweepTargetRepos(ctx); err != nil || n != 0 {
			t.Fatalf("%d swept %v", n, err)
		}
		if last, err := e.m.LastStorageMove(ctx, e.in.ID); err != nil || last == nil || last.ID != j.ID {
			t.Fatalf("%+v %v", last, err)
		}
		close(release)
		if got := jobEnded(t, st, j.ID); got.State != store.JobDone || time.Duration(clock.ahead.Load()) < 5*39*time.Minute {
			t.Fatalf("%s %q after %v", got.State, got.Error, time.Duration(clock.ahead.Load()))
		}
		e.moved(e.m, 1)
	})
}

func TestTheLastMoveIsReadFromTheJobs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		j := e.start(ModeTenant)
		jobEnded(t, st, j.ID)
		m := e.again()
		if last, err := m.LastStorageMove(ctx, e.in.ID); err != nil || last == nil || last.ID != j.ID {
			t.Fatalf("%+v %v", last, err)
		}
	})
}

func waitJob(t *testing.T, st *store.Store, id string, want func(*store.Job) bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		j, err := store.GetJob(ctx, st.Q(), store.AllTenants(), id)
		if err == nil && want(j) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(fmt.Sprintf("the job: %+v %v", j, err))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
