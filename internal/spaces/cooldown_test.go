package spaces

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// move starts a move and waits for it to end.
func (e *resumeEnv) move(to string, exempt bool) (*store.Job, error) {
	e.t.Helper()
	j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: to, By: e.user.ID, Exempt: exempt})
	if err != nil {
		return nil, err
	}
	return jobEnded(e.t, e.st, j.ID), nil
}

func (e *resumeEnv) mustMove(to string, exempt bool) {
	e.t.Helper()
	j, err := e.move(to, exempt)
	if err != nil {
		e.t.Fatal(err)
	}
	if j.State != store.JobDone {
		e.t.Fatalf("%s %q", j.State, j.Error)
	}
}

// refused checks that a move to is refused until 24 hours after since.
func (e *resumeEnv) refused(to string, since time.Time) {
	e.t.Helper()
	_, err := e.move(to, false)
	var cd *CooldownError
	if !errors.As(err, &cd) || cd.Until.Sub(since.Add(24*time.Hour)).Abs() > time.Second {
		e.t.Fatalf("%v (%v), want a wait until %v", err, cd, since.Add(24*time.Hour))
	}
}

func TestASpaceIsNotMovedAgainAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		e.runOn()
		moved := e.clk.Now()
		e.mustMove(ModeTenant, false)
		e.clk.Advance(time.Hour)
		e.refused(ModeServer, moved)
		if pl, err := e.m.PlanMove(ctx, e.in.ID, ModeServer); err != nil || pl.RetryAt.Sub(moved.Add(24*time.Hour)).Abs() > time.Second {
			t.Fatalf("the plan: %v %+v", err, pl)
		}
		// Of two asked at the same moment once it may, one is taken.
		e.clk.Advance(23 * time.Hour)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeServer, By: e.user.ID})
			}()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("%v and %v", errs[0], errs[1])
		}
	})
}

func TestMovesThatDoNotCountForTheCooldown(t *testing.T) {
	t.Parallel()
	t.Run("failed", func(t *testing.T) {
		t.Parallel()
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			fail := true
			e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
				if step == "history" && fail {
					fail = false
					return errors.New("no")
				}
				return nil
			})
			e.runOn()
			if j, err := e.move(ModeTenant, false); err != nil || j.State != store.JobFailed {
				t.Fatalf("%v %v", j, err)
			}
			e.mustMove(ModeTenant, false) // the retry
		})
	})
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			limit := true
			e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
				if step == "history" && limit {
					limit = false
					return &connections.Error{Code: connections.CodeRateLimited, RetryAfter: time.Hour}
				}
				return nil
			})
			e.runOn()
			j := e.start(ModeTenant)
			waitJob(t, st, j.ID, func(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() })
			e.m.cancelWaitingMove(ctx, e.in.ID)
			jobEnded(t, st, j.ID)
			e.mustMove(ModeTenant, false)
		})
	})
	t.Run("made for somebody else", func(t *testing.T) {
		t.Parallel()
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			e := newResumeEnv(t, st, false, nil)
			e.runOn()
			e.mustMove(ModeTenant, true)
			e.mustMove(ModeServer, false) // it held nothing back
			e.mustMove(ModeTenant, true)  // and is held back by nothing
		})
	})
	t.Run("turned off", func(t *testing.T) {
		t.Parallel()
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			e := newResumeEnv(t, st, false, nil)
			if _, err := settings.Of(st).SetSite(ctx, settings.StorageMoveCooldownHours, settings.Change{HasValue: true, Value: int64(0)}); err != nil {
				t.Fatal(err)
			}
			e.runOn()
			e.mustMove(ModeTenant, false)
			e.mustMove(ModeServer, false)
		})
	})
}

func TestNotesAndAttachmentsCoolDownApart(t *testing.T) {
	t.Parallel()
	done := func(t *testing.T, e *resumeEnv, kind string) {
		t.Helper()
		now := e.clk.Now()
		j := store.Job{ID: "EARLIER" + kind, TenantID: orgTenant, Kind: kind, Subject: e.in.ID, State: store.JobQueued, Created: now}
		if err := store.InsertJob(ctx, e.st.Q(), j); err != nil {
			t.Fatal(err)
		}
		j.State = store.JobDone
		if err := store.EndJob(ctx, e.st.Q(), j, store.JobQueued, now); err != nil {
			t.Fatal(err)
		}
	}
	for name, kind := range map[string]string{"attachments moved": MoveKind, "notes moved": StorageMoveKind} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newResumeEnv(t, st, true, nil)
				done(t, e, kind) // before a runner could take it
				e.runOn()
				h, err := e.m.Open(ctx, e.user, e.in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				var cd *CooldownError
				_, _, err = e.m.StartMoveBack(ctx, h, e.user.ID, "")
				if held := kind == MoveKind; errors.As(err, &cd) != held {
					t.Fatalf("the attachments: %v", err)
				}
				if kind == MoveKind {
					// The notes are not held by it.
					e.mustMove(ModeServer, false)
					return
				}
				for _, j := range []string{MoveKind} {
					jobEndedLast(t, st, j, e.in.ID)
				}
				_, err = e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeServer, By: e.user.ID})
				if !errors.As(err, &cd) {
					t.Fatalf("the notes: %v", err)
				}
			})
		})
	}
}

func jobEndedLast(t *testing.T, st *store.Store, kind, space string) {
	t.Helper()
	j, err := store.LastJobOf(ctx, st.Q(), kind, space)
	if err != nil {
		t.Fatal(err)
	}
	jobEnded(t, st, j.ID)
}

// A way back that is shut too leaves the person told where the space stands.
func TestAWayBackThatFailsOnTheWayToTheServerIsSaidPlainly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var e *resumeEnv
		e = newResumeEnv(t, st, true, func(_ context.Context, _, step string) error {
			if step == "attachments-back" {
				e.write(e.m, "During")
				e.theirs()
				return errors.New("no")
			}
			return nil
		})
		e.runOn()
		j := e.start(ModeServer)
		got := jobEnded(t, st, j.ID)
		if got.State != store.JobFailed || !strings.Contains(got.Error, "until the server is started again") {
			t.Fatalf("%s %q", got.State, got.Error)
		}
	})
}

// noCooldown lets a test move a space back and forth.
func noCooldown(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := settings.Of(st).SetSite(context.Background(), settings.StorageMoveCooldownHours, settings.Change{HasValue: true, Value: int64(0)}); err != nil {
		t.Fatal(err)
	}
}
