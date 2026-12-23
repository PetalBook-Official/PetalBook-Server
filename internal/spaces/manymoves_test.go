package spaces

// Many moves: one job for each space, made at the pace the platform allows,
// in turn among the persons who asked.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// runOn gives the manager a runner on the fake clock, which only the test moves.
func (e *resumeEnv) runOn() *jobs.Runner {
	r := jobs.New(jobs.Options{Store: e.st, Now: e.clk.Now, After: func(time.Duration) <-chan time.Time { return time.After(5 * time.Millisecond) }})
	e.m.UseJobs(r)
	r.Start()
	return r
}

// spacesOnServer are n spaces of the organisation, the first being e.in.
func (e *resumeEnv) spacesOnServer(n int) []string {
	e.t.Helper()
	ids := []string{e.in.ID}
	for i := 1; i < n; i++ {
		in, err := e.m.Create(ctx, e.user.ID, fmt.Sprintf("Space %02d", i))
		if err != nil {
			e.t.Fatal(err)
		}
		ids = append(ids, in.ID)
	}
	return ids
}

func (e *resumeEnv) queue(space, by string) *store.Job {
	e.t.Helper()
	j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: space, To: ModeTenant, By: by})
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func moveJobs(t *testing.T, st *store.Store, jobs []*store.Job) (done, queued, claimed int) {
	t.Helper()
	for _, j := range jobs {
		got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
		if err != nil {
			t.Fatal(err)
		}
		switch got.State {
		case store.JobDone:
			done++
		case store.JobQueued:
			queued++
			if got.Attempt > 0 {
				claimed++
			}
		case store.JobFailed:
			t.Fatalf("a move failed: %s", got.Error)
		}
	}
	return
}

func eventuallyIn(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMovesBeyondTheBurstWaitForTheirTurn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		ids := e.spacesOnServer(23)
		e.runOn()
		var all []*store.Job
		for _, id := range ids {
			all = append(all, e.queue(id, e.user.ID))
		}
		eventuallyIn(t, 3*time.Minute, "twenty moves did not end", func() bool { done, _, _ := moveJobs(t, st, all); return done >= 20 })
		time.Sleep(300 * time.Millisecond)
		// The rest are not even claimed: nothing is written while they wait.
		if done, queued, claimed := moveJobs(t, st, all); done != 20 || queued != 3 || claimed != 0 {
			t.Fatalf("%d done, %d waiting of which %d were claimed", done, queued, claimed)
		}
		e.clk.Advance(5 * time.Minute) // a hundred an hour: eight more
		eventuallyIn(t, time.Minute, "the rest did not end", func() bool { done, _, _ := moveJobs(t, st, all); return done == 23 })
	})
}

func TestEachInstallationHasItsOwnCap(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		at := func(owner string, installation int64) *atTarget {
			return &atTarget{t: store.StorageTarget{Owner: owner, ProviderID: store.ProviderGitHub, InstallationID: installation},
				plan: &connections.Plan{InstallationID: installation}}
		}
		take := func(tgt *atTarget, tenant string, n int) error {
			_, err := e.m.takeCreates(ctx, tgt, tenant, n, false)
			return err
		}
		if err := take(at("T1", 1), "T1", 20); err != nil {
			t.Fatal(err)
		}
		var rl *RateLimitedError
		if err := take(at("T1", 1), "T1", 1); !errors.As(err, &rl) || rl.RetryAfter <= 0 || rl.RetryAfter > time.Minute {
			t.Fatalf("%v", err)
		}
		if err := take(at("T2", 2), "T2", 20); err != nil {
			t.Fatalf("an organisation with its own installation: %v", err)
		}
		// Those that share the site's installation share one cap.
		if err := take(at(store.SiteOwner, 3), "T1", 15); err != nil {
			t.Fatal(err)
		}
		if err := take(at(store.SiteOwner, 3), "T2", 6); !errors.As(err, &rl) {
			t.Fatalf("on the site's installation: %v", err)
		}
		// What the platform says holds, whatever the bucket has.
		e.m.holdCreates(at("T4", 4), 2*time.Minute)
		if err := take(at("T4", 4), "T4", 1); !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
			t.Fatalf("held: %v", err)
		}
	})
}

func TestAPlatformsWaitHoldsEveryMoveOfTheInstallation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		ids := e.spacesOnServer(2)
		e.runOn()
		e.f.LimitUntil(e.clk.Now().Add(2 * time.Minute))
		a := e.queue(ids[0], e.user.ID)
		waitJob(t, st, a.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
		b := e.queue(ids[1], e.user.ID)
		time.Sleep(300 * time.Millisecond)
		if j, _ := store.GetJob(ctx, st.Q(), store.AllTenants(), b.ID); j.State != store.JobQueued || j.Attempt != 0 {
			t.Fatalf("the second move was tried meanwhile: %s after %d", j.State, j.Attempt)
		}
		e.clk.Advance(3 * time.Minute)
		for _, j := range []*store.Job{a, b} {
			if got := jobEnded(t, st, j.ID); got.State != store.JobDone {
				t.Fatalf("%s %q", got.State, got.Error)
			}
		}
	})
}

func TestOnePersonsMoveIsNotHeldUpByAnothersMany(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mu sync.Mutex
		var order []string
		open := make(chan struct{})
		e := newResumeEnv(t, st, false, func(ctx context.Context, space, step string) error {
			if step != "history" {
				return nil
			}
			mu.Lock()
			order = append(order, space)
			mu.Unlock()
			select {
			case <-open:
			case <-ctx.Done():
			}
			return nil
		})
		ids := e.spacesOnServer(5)
		e.runOn()
		var all []*store.Job
		for _, id := range ids[:4] {
			all = append(all, e.queue(id, e.user.ID))
			e.clk.Advance(time.Millisecond)
		}
		all = append(all, e.queue(ids[4], "UOTHER"))
		close(open)
		for _, j := range all {
			jobEnded(t, st, j.ID)
		}
		if at := slices.Index(order, ids[4]); at != 1 {
			t.Fatalf("the other person's move was number %d: %v of %v", at+1, order, ids)
		}
	})
}

func TestAPersonalSpaceMoves(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		// The site's own installation, which the default organisation holds.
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
		stg, err := e.m.Stage("My notes", IdentityOf(e.user))
		if err != nil {
			t.Fatal(err)
		}
		id := stg.ID()
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, id, stg.Name(), e.user.ID, "", e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, st.Q(), id, e.user.ID, "owner", e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		stg.Commit(e.user.ID)
		h, err := e.m.Open(ctx, e.user, id)
		if err != nil {
			t.Fatal(err)
		}
		addTitled(t, h.Space, "Mine")
		h.Release()
		for personal, want := range map[bool]bool{false: false, true: true} {
			rows, _, err := store.ListStorageMoves(ctx, st.Q(), store.StorageMoveFilter{Tenant: store.DefaultTenantID, Mode: ModeSite, Target: "TGSITE", Personal: personal, Limit: 100})
			if err != nil || slices.ContainsFunc(rows, func(r store.StorageMove) bool { return r.SpaceID == id }) != want {
				t.Fatalf("listed with personal %v: %v %+v", personal, err, rows)
			}
		}
		e.runOn()
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: id, To: ModeSite, By: e.user.ID, ByName: e.user.Username})
		if err != nil {
			t.Fatal(err)
		}
		if got := jobEnded(t, st, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if row := mustRemote(t, st, id); row.TargetID != "TGSITE" {
			t.Fatalf("%+v", row)
		}
	})
}

func TestDeletingOrDisablingASpaceCancelsItsWaitingMove(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"delete", "disable"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newResumeEnv(t, st, false, nil)
				e.runOn()
				e.f.LimitUntil(e.clk.Now().Add(time.Hour))
				j := e.queue(e.in.ID, e.user.ID)
				waitJob(t, st, j.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
				var err error
				if how == "delete" {
					_, err = e.m.RecycleSpace(ctx, store.AllTenants(), e.in.ID, RecycleOptions{By: e.user.ID})
				} else {
					err = e.m.SetDisabled(ctx, store.AllTenants(), e.in.ID, true, store.ReportToSite)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := jobEnded(t, st, j.ID); got.State != store.JobCancelled {
					t.Fatalf("%s %q", got.State, got.Error)
				}
			})
		})
	}
}

func TestAMoveThatGetsNowhereFails(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		var mu sync.Mutex
		tries := 0
		e.f.FailCreate = func(string, string) int {
			mu.Lock()
			defer mu.Unlock()
			tries++
			return 503
		}
		e.runOn()
		j := e.queue(e.in.ID, e.user.ID)
		eventuallyIn(t, time.Minute, "the move did not end", func() bool {
			got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
			if err == nil && got.State == store.JobQueued {
				e.clk.Advance(3 * time.Minute) // not during a try: its App token would run out on the way
			}
			return err == nil && store.JobEnded(got.State)
		})
		got := jobEnded(t, st, j.ID)
		if got.State != store.JobFailed || !strings.Contains(got.Error, "several tries") || got.Attempt != maxFruitless {
			t.Fatalf("%s after %d tries: %q", got.State, got.Attempt, got.Error)
		}
	})
}

// A part of the history that cannot go in the time an upload has is said so.
func TestAnUploadThatTakesTooLongIsNamed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		e.run.stall(func(c gitstore.Cmd) bool { return slices.Contains(c.Args, "push") })
		e.m.pushTimeout = time.Second
		e.runOn()
		j := e.queue(e.in.ID, e.user.ID)
		eventuallyIn(t, time.Minute, "the move did not end", func() bool {
			got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
			if err == nil && got.State == store.JobQueued {
				e.clk.Advance(3 * time.Minute) // not during a try: its App token would run out on the way
			}
			return err == nil && store.JobEnded(got.State)
		})
		got := jobEnded(t, st, j.ID)
		if got.State != store.JobFailed || !strings.Contains(got.Error, "could not be uploaded within") {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		if mode, _, _ := store.GetSpaceMode(ctx, st.Q(), e.in.ID); mode != ModeServer {
			t.Fatalf("the mode is %s", mode)
		}
	})
}

// While one space is switched to its new remote, another's can be changed.
func TestASwitchDoesNotHoldUpOtherSpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := &stopAt{step: "switched", hit: make(chan struct{})}
		e := newResumeEnv(t, st, false, s.hook)
		other, err := e.create("Other", "kazuhahub", "other", true)
		if err != nil {
			t.Fatal(err)
		}
		e.runOn()
		j := e.queue(e.in.ID, e.user.ID)
		reach(t, st, j.ID, s)
		h, err := e.m.Open(ctx, e.user, other.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		done := make(chan error, 1)
		go func() { done <- e.m.Disconnect(ctx, h) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			e.m.Close()
		case <-time.After(10 * time.Second):
			t.Error("another space could not be disconnected while one was switched")
			e.m.Close()
			<-done
		}
	})
}

// A request that waits for a repository to be opened can give up.
func TestAWaitForAnAttachmentRepositoryEndsWithItsRequest(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, true, nil)
		e.m.as.mu.Lock()
		r := e.m.as.repos[e.in.ID]
		delete(e.m.as.repos, e.in.ID)
		e.m.as.mu.Unlock()
		if r != nil {
			defer r.Close()
		}
		l := e.m.assetOpenLock(e.in.ID)
		l.Lock()
		defer l.Unlock()
		gone, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { _, _, err := e.m.assetRepo(gone, e.in.ID); done <- err }()
		time.Sleep(500 * time.Millisecond) // long enough to be waiting for the lock
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("it went on waiting")
		}
	})
}

// An address is one space's from the moment it sends there, and saying so does
// not wait for the switch of another.
func TestAnAddressBeingSwitchedToIsTaken(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		_, a := f.space("First")
		_, b := f.space("Second")
		mustWrite(t, a.Space, "Mine")
		mustWrite(t, b.Space, "Theirs")
		hit, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		at = func(c context.Context, step string) {
			if step != "connect:switched" {
				return
			}
			once.Do(func() {
				close(hit)
				select {
				case <-release:
				case <-c.Done():
				}
			})
		}
		req := fileTokenReq(filterBare(t))
		req.UserID = f.user.ID
		_, first, err := f.m.StartConnect(ctx, a, req)
		if err != nil {
			t.Fatal(err)
		}
		<-hit
		second := make(chan error, 1)
		go func() {
			_, err := f.m.Connect(ctx, b, req)
			second <- err
		}()
		select {
		case err := <-second:
			var used *RepoInUseError
			if !errors.As(err, &used) {
				t.Errorf("the second connection: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("the second connection waited for the first one's switch")
		}
		close(release)
		if res := <-first; res.Err != nil {
			t.Fatal(res.Err)
		}
	})
}
