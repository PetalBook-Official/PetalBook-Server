package spaces

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Connecting a space is a job (connectjob.go).

const testToken = "ghp_S3cretToken1234567890"

// jobsClock makes the waits of a runner pass at once: asked to wait, it moves
// its time on.
type jobsClock struct{ ahead atomic.Int64 }

func (c *jobsClock) options(o *jobs.Options) {
	o.Now = func() time.Time { return time.Now().Add(time.Duration(c.ahead.Load())) }
	o.After = func(d time.Duration) <-chan time.Time {
		c.ahead.Add(int64(d))
		return time.After(time.Millisecond)
	}
}

// reopen closes the manager and opens another on the same directories, with a
// runner of its own, as a restart of the server does.
func (f *rm) reopen(opts func(*jobs.Options), mod ...func(*Options)) *jobs.Runner {
	f.t.Helper()
	f.m.Close()
	f.m = f.openBare(mod...) // one runner: a second one's start would queue the first's jobs again
	o := jobs.Options{Store: f.st}
	if opts != nil {
		opts(&o)
	}
	r := jobs.New(o)
	f.m.UseJobs(r)
	r.Start()
	f.t.Cleanup(func() { f.m.Close() })
	return r
}

// connectJob is the space's latest connection, waited for until it is as wanted.
func (f *rm) connectJob(id string, want func(*store.Job) bool) *store.Job {
	f.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		j, err := f.m.ConnectJob(ctx, id)
		if err != nil {
			f.t.Fatal(err)
		}
		if want(j) {
			return j
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("the connection stays %s at %q: %q %+v", j.State, j.Step, j.Error, j.Failed)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func ended(j *store.Job) bool { return store.JobEnded(j.State) }

func failCode(j *store.Job) string {
	if len(j.Failed) == 0 {
		return ""
	}
	return j.Failed[len(j.Failed)-1].Code
}

// noToken fails when the token is in any column of the jobs table.
func noToken(t *testing.T, st *store.Store) {
	t.Helper()
	rows, err := st.Q().Query(ctx, `SELECT id, tenant_id, kind, subject, lock_key, made_by, made_by_name, params, state, failed, error, result, step FROM jobs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		v := make([]string, 13)
		p := make([]any, len(v))
		for i := range v {
			p[i] = &v[i]
		}
		if err := rows.Scan(p...); err != nil {
			t.Fatal(err)
		}
		n++
		if all := strings.Join(v, "|"); strings.Contains(all, testToken) {
			t.Fatalf("the token is in a job: %s", all)
		}
	}
	if n == 0 {
		t.Fatal("no job")
	}
}

func TestAConnectionIsAJob(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		in, h, _ := f.partialSpace(t)
		var mu sync.Mutex
		var steps []string
		at = func(_ context.Context, step string) {
			j, err := f.m.ConnectJob(ctx, in.ID)
			if err != nil {
				t.Error(err)
				return
			}
			noToken(t, st)
			mu.Lock()
			steps = append(steps, step+"="+j.Step)
			mu.Unlock()
		}
		next := filterBare(t)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		job, done, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		if job.Kind != store.JobRemoteConnect || job.Subject != in.ID || job.MadeBy != f.user.ID || job.MadeByName == "" {
			t.Fatalf("%+v", job)
		}
		res := <-done
		if res.Err != nil || res.Job.State != store.JobDone {
			t.Fatalf("%v %+v", res.Err, res.Job)
		}
		if _, ok := res.Value.(*RemoteView); !ok {
			t.Fatalf("value %T", res.Value)
		}
		want := []string{"connect:check=check", "connect:completed=history", "connect:pushed=upload", "connect:confirm=confirm", "connect:switched=switch", "connect:stored=switch"}
		if got := strings.Join(steps, " "); got != strings.Join(want, " ") {
			t.Fatalf("steps %s", got)
		}
		noToken(t, st)
		if _, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the token is still kept: %v", err)
		}
		wholeRepo(t, next)
		followsURL(t, f, in.ID, next)
	})
}

func TestTwoPeopleConnectAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		other := addUser(t, st, "U2", "danika")
		theirs, err := f.m.Create(ctx, other.ID, "Theirs")
		if err != nil {
			t.Fatal(err)
		}
		th, err := f.m.Open(ctx, other, theirs.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(th.Release)
		mine, h := f.space("Mine")
		a, b := bare(t), bare(t)
		var wg sync.WaitGroup
		for _, c := range []struct {
			h    *Handle
			user string
			to   string
		}{{h, f.user.ID, a}, {th, other.ID, b}} {
			wg.Go(func() {
				req := fileTokenReq(c.to)
				req.UserID = c.user
				if _, err := f.m.Connect(ctx, c.h, req); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		followsURL(t, f, mine.ID, a)
		followsURL(t, f, theirs.ID, b)
	})
}

// cut makes every push but the first ones fail as an unreachable remote does.
type cutPushes struct {
	gitstore.Runner
	allow atomic.Int64
	off   atomic.Bool
	then  atomic.Pointer[func()] // run once, after the next push
	log   lockedLog
}

type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (c *cutPushes) Run(cx context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" && c.off.Load() && c.allow.Add(-1) < 0 {
		return "", "fatal: unable to access 'https://example.test/x.git/': Could not resolve host: example.test", errors.New("exit status 128")
	}
	out, errOut, err := c.Runner.Run(cx, cmd)
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" {
		if then := c.then.Swap(nil); then != nil {
			(*then)()
		}
	}
	return out, errOut, err
}

// cutSetup is a manager that uploads a commit at a time, whose pushes can be cut.
func cutSetup(t *testing.T, st *store.Store) (*rm, *cutPushes, func(*Options)) {
	c := &cutPushes{}
	mod := func(o *Options) {
		o.Logger = slog.New(slog.NewTextHandler(&c.log, nil))
		c.Runner = o.RemoteRunner
		o.RemoteRunner = c
		o.PushRetry = []time.Duration{}
	}
	f := remoteManager(t, st, mod)
	f.m.pieceBytes = 1
	return f, c, mod
}

func TestAConnectionThatGetsNowhereStallsAndCanBeRetried(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, c, mod := cutSetup(t, st)
		clock := &jobsClock{}
		f.reopen(clock.options, mod)
		f.m.pieceBytes = 1
		in, h, old := f.partialSpace(t)
		next := filterBare(t)
		c.off.Store(true)
		c.allow.Store(1)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		job, _, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		j := f.connectJob(in.ID, ended)
		if j.State != store.JobFailed || failCode(j) != "stalled" || j.Attempt != 4 {
			t.Fatalf("%s %q attempt %d", j.State, failCode(j), j.Attempt)
		}
		if j.BytesDone == 0 || j.BytesDone >= j.BytesTotal {
			t.Fatalf("bytes %d of %d", j.BytesDone, j.BytesTotal)
		}
		noToken(t, st)
		if said := c.log.String(); !strings.Contains(said, "connecting a space failed") || strings.Contains(said, testToken) {
			t.Fatalf("the log: %s", said)
		}
		followsURL(t, f, in.ID, old)
		if a, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); err != nil || a.JobID != job.ID || a.TokenEnc == "" || strings.Contains(a.TokenEnc, testToken) {
			t.Fatalf("%+v %v", a, err)
		}
		h2, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Release()
		c.off.Store(false)
		again, done, err := f.m.RetryConnect(ctx, h2, f.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if again.ID == job.ID {
			t.Fatal("the same job")
		}
		if res := <-done; res.Err != nil {
			t.Fatal(res.Err)
		}
		wholeRepo(t, next)
		followsURL(t, f, in.ID, next)
	})
}

func TestAFailedConnectionWhoseTokenIsGoneAsksForIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(_ context.Context, _, step string) error {
				if step == "connect:pushed" {
					return errors.New("cut off")
				}
				return nil
			}
		})
		_, plain := f.space("Plain")
		if _, _, err := f.m.RetryConnect(ctx, plain, f.user.ID); !errors.Is(err, ErrNoConnect) {
			t.Fatalf("%v", err)
		}
		in, h, _ := f.partialSpace(t)
		req := fileTokenReq(filterBare(t))
		req.UserID = f.user.ID
		if _, err := f.m.Connect(ctx, h, req); err == nil {
			t.Fatal("connected")
		}
		if j := f.connectJob(in.ID, ended); failCode(j) != "internal" || strings.Contains(j.Error, "cut off") {
			t.Fatalf("%q %q", failCode(j), j.Error)
		}
		// Kept for a week, and no longer.
		if n, err := store.PruneRemoteAttempts(ctx, st.Q(), f.clk.Now().Add(-time.Hour)); err != nil || n != 0 {
			t.Fatal(n, err)
		}
		if n, err := store.PruneRemoteAttempts(ctx, st.Q(), f.clk.Now().Add(100*365*24*time.Hour)); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if _, _, err := f.m.RetryConnect(ctx, h, f.user.ID); !errors.Is(err, ErrCredentialNeeded) {
			t.Fatalf("%v", err)
		}
	})
}

func TestAConnectionTakenUpAfterARestart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"connect:check", "connect:completed", "connect:pushed", "connect:confirm", "connect:switched", "connect:stored"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				reached := make(chan struct{})
				var once sync.Once
				var armed atomic.Bool
				f := remoteManager(t, st, func(o *Options) {
					o.MoveHook = func(c context.Context, _, s string) error {
						if s != step || !armed.Load() {
							return nil
						}
						once.Do(func() { close(reached) })
						<-c.Done()
						return ErrMoveCrash
					}
				})
				in, h, _ := f.partialSpace(t)
				next := filterBare(t)
				req := fileTokenReq(next)
				req.UserID = f.user.ID
				armed.Store(true)
				job, _, err := f.m.StartConnect(ctx, h, req)
				if err != nil {
					t.Fatal(err)
				}
				h.Release()
				<-reached
				f.reopen(nil)
				j := f.connectJob(in.ID, ended)
				if j.ID != job.ID || j.State != store.JobDone {
					t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
				}
				wholeRepo(t, next)
				followsURL(t, f, in.ID, next)
				noToken(t, st)
			})
		})
	}
}

// waiting leaves a connection waiting for its next try, its pushes cut after
// the first piece.
func waiting(t *testing.T, st *store.Store) (*rm, Info, string, string, *cutPushes) {
	f, c, _ := cutSetup(t, st)
	in, h, old := f.partialSpace(t)
	next := filterBare(t)
	c.off.Store(true)
	c.allow.Store(1)
	req := fileTokenReq(next)
	req.UserID = f.user.ID
	if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
		t.Fatal(err)
	}
	h.Release()
	f.connectJob(in.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
	return f, in, old, next, c
}

func TestAWaitingConnectionKeepsTheSpacesRemote(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, in, _, _, _ := waiting(t, st)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if err := f.m.Disconnect(ctx, h); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("disconnecting: %v", err)
		}
		if _, _, err := f.m.StartConnect(ctx, h, fileTokenReq(bare(t))); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("connecting again: %v", err)
		}
	})
}

func TestDeletingOrDisablingASpaceCancelsItsWaitingConnection(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"delete", "disable"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f, in, _, _, _ := waiting(t, st)
				job, err := f.m.ConnectJob(ctx, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				if what == "delete" {
					_, err = f.m.RecycleSpace(ctx, store.AllTenants(), in.ID, RecycleOptions{By: f.user.ID})
				} else {
					err = f.m.SetDisabled(ctx, store.AllTenants(), in.ID, true, store.ReportToSite)
				}
				if err != nil {
					t.Fatal(err)
				}
				j, err := f.m.runner().Get(ctx, store.AllTenants(), job.ID)
				if err != nil || j.State != store.JobCancelled {
					t.Fatalf("%+v %v", j, err)
				}
				if _, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("the token is kept: %v", err)
				}
			})
		})
	}
}

func TestASpaceArchivedBetweenTriesIsNotConnected(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, c, mod := cutSetup(t, st)
		clock := &jobsClock{}
		release := make(chan struct{})
		f.reopen(func(o *jobs.Options) {
			clock.options(o)
			after := o.After
			o.After = func(d time.Duration) <-chan time.Time {
				<-release
				return after(d)
			}
		}, mod)
		f.m.pieceBytes = 1
		in, h, old := f.partialSpace(t)
		c.off.Store(true)
		c.allow.Store(1)
		req := fileTokenReq(filterBare(t))
		req.UserID = f.user.ID
		_, done, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		f.connectJob(in.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); err != nil {
			close(release)
			t.Fatal(err)
		}
		close(release)
		res := <-done
		if !errors.Is(res.Err, ErrConnectConflict) || failCode(res.Job) != "space_changed" {
			t.Fatalf("%v %q", res.Err, failCode(res.Job))
		}
		followsURL(t, f, in.ID, old)
	})
}

func TestARightLostBetweenPiecesEndsTheUpload(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, c, _ := cutSetup(t, st)
		in, h, _ := f.partialSpace(t)
		other := addUser(t, st, "U2", "danika")
		then := func() {
			if _, err := f.m.Transfer(ctx, store.AllTenants(), in.ID, other.ID); err != nil {
				t.Error(err)
			}
			c.off.Store(true) // and no further push would work
		}
		c.then.Store(&then)
		next := filterBare(t)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		if _, err := f.m.Connect(ctx, h, req); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		if j := f.connectJob(in.ID, ended); failCode(j) != "forbidden" || c.allow.Load() != 0 {
			t.Fatalf("%q, %d pushes after", failCode(j), -c.allow.Load())
		}
	})
}

func TestTheProgressOfAnUploadTakenUpDoesNotStartAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, c, mod := cutSetup(t, st)
		clock := &jobsClock{}
		release := make(chan struct{})
		f.reopen(func(o *jobs.Options) {
			clock.options(o)
			after := o.After
			o.After = func(d time.Duration) <-chan time.Time {
				<-release
				return after(d)
			}
		}, mod)
		f.m.pieceBytes = 1
		in, h, _ := f.partialSpace(t)
		c.off.Store(true)
		c.allow.Store(1)
		req := fileTokenReq(filterBare(t))
		req.UserID = f.user.ID
		_, done, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		first := f.connectJob(in.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
		c.off.Store(false)
		close(release)
		res := <-done
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		end := res.Job
		if first.BytesDone <= 0 || end.BytesTotal != first.BytesTotal || end.BytesDone != end.BytesTotal || end.Done != end.Total || end.Total <= first.Done {
			t.Fatalf("after one piece %d/%d bytes, %d/%d; at the end %d/%d, %d/%d", first.BytesDone, first.BytesTotal, first.Done, first.Total,
				end.BytesDone, end.BytesTotal, end.Done, end.Total)
		}
	})
}

// Somebody who connects many spaces to a host that does not answer does not
// keep the others waiting.
func TestOnePersonsManyConnectionsLeaveRoomForOthers(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var stuck sync.Map
		hold := make(chan struct{})
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(c context.Context, id, step string) error {
				if _, ok := stuck.Load(id); !ok || step != "connect:check" {
					return nil
				}
				select {
				case <-hold:
				case <-c.Done():
				}
				return errors.New("no")
			}
		})
		t.Cleanup(func() { close(hold) })
		for i := range 10 {
			in, h := f.space(fmt.Sprintf("Many %d", i))
			stuck.Store(in.ID, true)
			req := fileTokenReq(bare(t))
			req.UserID = f.user.ID
			if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
				t.Fatal(err)
			}
		}
		other := addUser(t, st, "U2", "other")
		in, err := f.m.Create(ctx, other.ID, "One")
		if err != nil {
			t.Fatal(err)
		}
		h, err := f.m.Open(ctx, other, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		req := fileTokenReq(bare(t))
		req.UserID = other.ID
		_, done, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case res := <-done:
			if res.Err != nil {
				t.Fatal(res.Err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the other person's connection waits")
		}
	})
}
