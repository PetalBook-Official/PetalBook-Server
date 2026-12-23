package spaces

// What a connection keeps and refuses across its waits, its retries and a
// restart of the server.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestASwitchCutByAStopGoesOnWithWhatWasWrittenMeanwhile(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		reached := make(chan struct{})
		var once sync.Once
		var armed atomic.Bool
		var h *Handle
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(c context.Context, _, step string) error {
				switch {
				case !armed.Load():
				case step == "connect:pushed":
					mustWrite(t, h.Space, "Meanwhile")
				case step == "connect:switched":
					once.Do(func() { close(reached) })
					<-c.Done()
					return ErrMoveCrash
				}
				return nil
			}
		})
		var in Info
		in, h = f.space("Notes")
		next := bare(t)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		armed.Store(true)
		if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		<-reached
		armed.Store(false)
		h.Release()
		f.reopen(nil)
		if j := f.connectJob(in.ID, ended); j.State != store.JobDone {
			t.Fatalf("%s %q %q", j.State, failCode(j), j.Error)
		}
		followsURL(t, f, in.ID, next)
	})
}

// cutAnswer lets a push land and reports a lost connection.
type cutAnswer struct {
	gitstore.Runner
	on     atomic.Bool
	nth, n atomic.Int64 // with nth, the nth push from now
}

func (c *cutAnswer) Run(cx context.Context, cmd gitstore.Cmd) (string, string, error) {
	out, stderr, err := c.Runner.Run(cx, cmd)
	if sub, _ := gitstore.Subcommand(cmd.Args); sub != "push" || err != nil {
		return out, stderr, err
	}
	if c.on.CompareAndSwap(true, false) || c.n.Add(1) == c.nth.Load() {
		return "", "fatal: the remote end hung up unexpectedly", errors.New("exit status 128")
	}
	return out, stderr, err
}

func TestASwitchPushThatLandsUnansweredIsTaken(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var h *Handle
		c := &cutAnswer{}
		var once sync.Once
		clock := &jobsClock{}
		mod := func(o *Options) {
			c.Runner = o.RemoteRunner
			o.RemoteRunner = c
			o.MoveHook = func(_ context.Context, _, step string) error {
				if step == "connect:confirm" {
					once.Do(func() { mustWrite(t, h.Space, "Meanwhile"); c.on.Store(true) })
				}
				return nil
			}
		}
		f := remoteManager(t, st, mod)
		f.reopen(clock.options, mod)
		var in Info
		in, h = f.space("Notes")
		next := bare(t)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		_, done, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		<-done
		if j := f.connectJob(in.ID, ended); j.State != store.JobDone {
			t.Fatalf("%s %q %q", j.State, failCode(j), j.Error)
		}
	})
}

func TestAWaitingConnectionKeepsItsRepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _, _, next, c := waiting(t, st)
		c.off.Store(false)
		refused := func(name string) {
			t.Helper()
			_, h := f.space(name)
			defer h.Release()
			var used *RepoInUseError
			if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); !errors.As(err, &used) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		refused("Empty")
		f.reopen(nil)
		refused("After a restart")
	})
}

func TestNoMoveStartsWhileAConnectionWaits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, in, _, _, _ := waiting(t, st)
		if err := f.m.RunMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeServer, By: f.user.ID}, "bulk", nil); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("a move to another storage place: %v", err)
		}
		other := addTenant(t, st, f.user.ID)
		if _, err := f.m.MoveToTenant(ctx, TenantMove{SpaceID: in.ID, From: store.DefaultTenantID, To: other, Owner: f.user.ID, Job: "merge"}); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("a move to another organisation: %v", err)
		}
	})
}

func TestARefusedDeleteLeavesAWaitingConnection(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, in, _, _, _ := waiting(t, st)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.RecycleSpace(ctx, store.AllTenants(), in.ID, RecycleOptions{By: f.user.ID}); !errors.Is(err, ErrBusy) {
			t.Fatalf("delete: %v", err)
		}
		j := f.connectJob(in.ID, func(*store.Job) bool { return true })
		if j.State != store.JobQueued {
			t.Fatalf("the connection is %s", j.State)
		}
		if _, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); err != nil {
			t.Fatalf("the token: %v", err)
		}
		h.Release()
		if _, err := f.m.RecycleSpace(ctx, store.AllTenants(), in.ID, RecycleOptions{By: f.user.ID}); err != nil {
			t.Fatal(err)
		}
	})
}

// switching holds the connection of a space inside its switch.
func switching(t *testing.T, st *store.Store) (f *rm, at *func(context.Context, string), let func()) {
	at = new(func(context.Context, string))
	f = stepped(t, st, at)
	_, h := f.space("A")
	hold, reached := make(chan struct{}), make(chan struct{})
	var once sync.Once
	*at = func(_ context.Context, step string) {
		if step == "connect:switched" {
			once.Do(func() { close(reached); <-hold })
		}
	}
	req := fileTokenReq(bare(t))
	req.UserID = f.user.ID
	_, done, err := f.m.StartConnect(ctx, h, req)
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	return f, at, sync.OnceFunc(func() { close(hold); <-done })
}

func TestAnotherSpacesSwitchDoesNotHoldUpStartingAConnection(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _, let := switching(t, st)
		defer let()
		_, h := f.space("B")
		req := fileTokenReq(bare(t))
		req.UserID = f.user.ID
		started := make(chan error, 1)
		go func() {
			_, _, err := f.m.StartConnect(ctx, h, req)
			started <- err
		}()
		select {
		case err := <-started:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			let()
			<-started
			t.Fatal("StartConnect waits for the switch of another space")
		}
	})
}

func TestDeletingASpaceThatWaitsForAnothersSwitch(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		_, ha := f.space("A")
		b, hb := f.space("B")
		ra, rb := fileTokenReq(bare(t)), fileTokenReq(bare(t))
		ra.UserID, rb.UserID = f.user.ID, f.user.ID
		bAt, bGo, aAt, aGo := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		var first, second sync.Once
		var bSeen atomic.Bool
		at = func(_ context.Context, step string) {
			if step == "connect:confirm" && !bSeen.Load() {
				first.Do(func() { bSeen.Store(true); close(bAt); <-bGo })
			} else if step == "connect:switched" {
				second.Do(func() { close(aAt); <-aGo })
			}
		}
		if _, _, err := f.m.StartConnect(ctx, hb, rb); err != nil {
			t.Fatal(err)
		}
		hb.Release()
		<-bAt
		_, done, err := f.m.StartConnect(ctx, ha, ra)
		if err != nil {
			t.Fatal(err)
		}
		<-aAt // A is in its switch
		defer func() { close(aGo); <-done }()
		close(bGo)
		time.Sleep(300 * time.Millisecond) // B waits for A's switch to end
		if _, err := f.m.RecycleSpace(ctx, store.AllTenants(), b.ID, RecycleOptions{By: f.user.ID}); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if j := f.connectJob(b.ID, ended); j.State != store.JobCancelled {
			t.Fatalf("the connection is %s", j.State)
		}
	})
}

func TestARefusalOfTheServerIsNotTriedAgain(t *testing.T) {
	for _, err := range []error{&gitstore.HostError{Host: "x"}, &gitstore.URLError{Msg: "u"}, &RequiredError{Msg: "r"}, &PartialUnsupportedError{Host: "h"}, space.ErrDiverged} {
		if got := connectFailure(err); got.Code != codeRemoteRefused || ConnectRetryable(got.Code) {
			t.Errorf("%T %v: %s %q", err, err, got.Code, got.Message)
		}
	}
	if got := connectFailure(space.ErrDiverged).Message; got != "The space and the repository both have content of their own." {
		t.Errorf("diverged: %q", got)
	}
}

// cutSSH cuts the second push in the middle, as a lost SSH connection does.
type cutSSH struct {
	gitstore.Runner
	n atomic.Int64
}

func (c *cutSSH) Run(cx context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" && c.n.Add(1) == 2 {
		return "", "client_loop: send disconnect: Broken pipe\nsend-pack: unexpected disconnect while reading sideband packet\nfatal: the remote end hung up unexpectedly\nerror: failed to push some refs to 'git@example.test:x.git'", errors.New("exit status 1")
	}
	return c.Runner.Run(cx, cmd)
}

func TestAPushCutByALostConnectionIsTriedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := &cutSSH{}
		clock := &jobsClock{}
		mod := func(o *Options) { c.Runner = o.RemoteRunner; o.RemoteRunner = c; o.PushRetry = []time.Duration{} }
		f := remoteManager(t, st, mod)
		f.reopen(clock.options, mod)
		f.m.pieceBytes = 1
		in, h, _ := f.partialSpace(t)
		req := fileTokenReq(filterBare(t))
		req.UserID = f.user.ID
		c.n.Store(0)
		if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		if j := f.connectJob(in.ID, ended); j.State != store.JobDone {
			t.Fatalf("%s %q %q", j.State, failCode(j), j.Error)
		}
	})
}

func TestTheTrustedHostKeyOutlivesARunThatDoesNotSwitch(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("S")
		kh := f.m.knownHosts(in.ID)
		if err := os.MkdirAll(filepath.Dir(kh), 0o755); err != nil {
			t.Fatal(err)
		}
		write := func(path, s string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		is := func(path, want string) {
			t.Helper()
			if b, _ := os.ReadFile(path); string(b) != want {
				t.Fatalf("%s holds %q, not %q", filepath.Base(path)[len(in.ID):], b, want)
			}
		}
		a := &connectAttempt{row: store.Remote{SpaceID: in.ID, URL: "git@127.0.0.1:nope/x.git", Branch: "main", CredType: CredSSH},
			old: &store.Remote{SpaceID: in.ID, URL: "git@old.test:a/b.git", CredType: CredSSH}}
		write(kh, "OLD")
		write(kh+".new", "NEW")
		if _, err := f.m.finishConnect(ctx, h, a, kh+".new"); err == nil {
			t.Fatal("switched")
		}
		is(kh, "OLD")
		is(kh+".new", "NEW")
		// A stop in the switch left the new key in place and the old one aside.
		write(kh, "NEW")
		write(kh+".old", "OLD")
		if _, err := f.m.finishConnect(ctx, h, a, kh+".new"); err == nil {
			t.Fatal("switched")
		}
		is(kh, "OLD")
		write(kh, "NEW")
		write(kh+".old", "OLD")
		connectKind{f.m}.over(ctx, &store.Job{ID: "j", Subject: in.ID, State: store.JobFailed, Params: []byte(`{}`)})
		is(kh, "OLD")
		is(kh+".new", "")
		is(kh+".old", "")
	})
}

// failing makes a space's connection fail at a step with the error.
func failing(t *testing.T, st *store.Store, step string, fail error) (*rm, Info, *Handle) {
	var armed atomic.Bool
	f := remoteManager(t, st, func(o *Options) {
		o.MoveHook = func(_ context.Context, _, s string) error {
			if s == step && armed.Load() {
				return fail
			}
			return nil
		}
	})
	in, h, _ := f.partialSpace(t)
	req := fileTokenReq(filterBare(t))
	req.UserID = f.user.ID
	armed.Store(true)
	if _, err := f.m.Connect(ctx, h, req); err == nil {
		t.Fatal("connected")
	}
	f.connectJob(in.ID, ended)
	armed.Store(false)
	return f, in, h
}

func TestARetryGoesOnlyToTheSameRepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, in, h := failing(t, st, "connect:check", errors.New("no"))
		// As for a repository with an id of its own, made anew under its name.
		j := f.connectJob(in.ID, ended)
		var p connectParams
		if err := json.Unmarshal(j.Params, &p); err != nil {
			t.Fatal(err)
		}
		p.RepoID = 7
		b, _ := json.Marshal(p)
		if _, err := st.Q().Exec(ctx, `UPDATE jobs SET params = ? WHERE id = ?`, string(b), j.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.m.RetryConnect(ctx, h, f.user.ID); !errors.Is(err, ErrConnectConflict) {
			t.Fatalf("retry: %v", err)
		}
	})
}

func TestTheTokenIsKeptOnlyWhileARetryCanUseIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		_, in, _ := failing(t, st, "connect:pushed", ErrForbidden)
		if _, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("after a refusal the token is still kept: %v", err)
		}
	})
}

func TestDisconnectingForgetsTheTokenOfAFailedConnection(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, in, h := failing(t, st, "connect:check", errors.New("no"))
		if _, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); err != nil {
			t.Fatalf("for a retry: %v", err)
		}
		if err := f.m.Disconnect(ctx, h); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetRemoteAttempt(ctx, st.Q(), in.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the token is still kept: %v", err)
		}
	})
}

func TestARateLimitIsWaitedOut(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var n atomic.Int64
		clock := &jobsClock{}
		mod := func(o *Options) {
			o.MoveHook = func(_ context.Context, _, s string) error {
				if s == "connect:confirm" && n.Add(1) <= 5 {
					return &connections.Error{Code: connections.CodeRateLimited, RetryAfter: 40 * time.Minute}
				}
				return nil
			}
		}
		f := remoteManager(t, st, mod)
		f.reopen(clock.options, mod)
		in, h := f.space("S")
		mustWrite(t, h.Space, "A")
		req := fileTokenReq(bare(t))
		req.UserID = f.user.ID
		if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		j := f.connectJob(in.ID, ended)
		if waited := time.Duration(clock.ahead.Load()); j.State != store.JobDone || waited < 5*39*time.Minute {
			t.Fatalf("%s %q after %d attempts and %v", j.State, failCode(j), j.Attempt, waited)
		}
	})
}

func TestTotalsDoNotFallWhenAPushLandsUnanswered(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := &cutAnswer{}
		mod := func(o *Options) { c.Runner = o.RemoteRunner; o.RemoteRunner = c; o.PushRetry = []time.Duration{} }
		f := remoteManager(t, st, mod)
		clock := &jobsClock{}
		release := make(chan struct{})
		f.reopen(func(o *jobs.Options) {
			clock.options(o)
			after := o.After
			o.After = func(d time.Duration) <-chan time.Time { <-release; return after(d) }
		}, mod)
		f.m.pieceBytes = 1
		in, h, _ := f.partialSpace(t)
		req := fileTokenReq(filterBare(t))
		req.UserID = f.user.ID
		c.n.Store(0)
		c.nth.Store(2)
		if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		before := f.connectJob(in.ID, func(j *store.Job) bool { return ended(j) || !j.NotBefore.IsZero() })
		close(release)
		j := f.connectJob(in.ID, ended)
		if j.State != store.JobDone || j.Total < before.Total || j.Done != j.Total || j.BytesTotal < before.BytesTotal || j.BytesDone != j.BytesTotal {
			t.Fatalf("%s: %d/%d pieces, %d/%d bytes; while waiting %d/%d, %d/%d", j.State, j.Done, j.Total, j.BytesDone, j.BytesTotal,
				before.Done, before.Total, before.BytesDone, before.BytesTotal)
		}
	})
}

func TestTwoContentsOfTheirOwnAreSaidAndNotTriedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		mustWrite(t, h.Space, "Mine")
		r := filterBare(t)
		seedRemote(t, r, 2)
		req := fileTokenReq(r)
		req.UserID = f.user.ID
		if _, err := f.m.Connect(ctx, h, req); !errors.Is(err, space.ErrDiverged) {
			t.Fatal(err)
		}
		if j := f.connectJob(in.ID, ended); failCode(j) != codeRemoteRefused || j.Failed[0].Error != "The space and the repository both have content of their own." {
			t.Fatalf("%s %q", failCode(j), j.Error)
		}
	})
}
