package spaces

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// stale points the space's remote at a repository that is gone from the
// platform, as one deleted there leaves the row.
func stale(t *testing.T, st *store.Store, space, url string) {
	t.Helper()
	if _, err := st.Q().Exec(ctx, `UPDATE remotes SET url = ?, repo_id = 0 WHERE space_id = ? AND role = ?`, url, space, store.RoleContent); err != nil {
		t.Fatal(err)
	}
}

func TestARepositoryRefusedAfterItWasMadeIsNotForgotten(t *testing.T) {
	t.Parallel()
	for _, atTarget := range []bool{false, true} {
		name := "own"
		if atTarget {
			name = "target"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newResumeEnv(t, st, false, nil)
				holder, err := e.m.CreateWithSync(ctx, e.user.ID, "Holder", "", SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "holder", Private: true, Create: true})
				if err != nil {
					t.Fatal(err)
				}
				stale(t, st, holder.ID, e.svc.RepoURL("kazuhahub", "fresh"))
				var refused error
				if atTarget {
					_, refused = e.m.CreateAtTarget(ctx, e.user.ID, "fresh", "")
				} else {
					_, refused = e.m.CreateWithSync(ctx, e.user.ID, "Fresh", "", SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "fresh", Private: true, Create: true})
				}
				var made int
				if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM storage_target_repos WHERE state = ?`, store.TargetRepoMade).Scan(&made); err != nil {
					t.Fatal(err)
				}
				left, err := store.ListRepoLeftovers(ctx, st.Q(), store.ProviderGitHub, e.user.ID)
				if err != nil {
					t.Fatal(err)
				}
				if made != 0 || !atTarget && len(left) != 1 {
					t.Fatalf("%d records still say made; %d reminders", made, len(left))
				}
				var riu *RepoInUseError
				var ce *connections.Error
				if !errors.As(refused, &riu) || !errors.As(refused, &ce) || ce.Code != "repo_in_use" {
					t.Fatalf("%T %v", refused, refused)
				}
			})
		})
	}
}

// A switch that has landed is finished, whoever asked may do by now.
func TestAMoveOfAttachmentsPastItsSwitchEndsDone(t *testing.T) {
	for _, bucket := range []bool{false, true} {
		for _, step := range []string{"switch-committed", "switch-pushed"} {
			name := "repository " + step
			if bucket {
				name = "bucket " + step
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				storetest.Each(t, func(t *testing.T, st *store.Store) {
					var crash atomic.Pointer[string]
					crash.Store(new(string))
					crashed := make(chan struct{}, 1)
					hook := func(o *Options) {
						o.AssetsHook = func(s string) error {
							if s == *crash.Load() {
								select {
								case crashed <- struct{}{}:
								default:
								}
								return errors.New("crash at " + s)
							}
							return nil
						}
					}
					var a *assetFixture
					var b *bucketFixture
					if bucket {
						b = newBucketFixture(t, st, hook)
						a = b.assetFixture
						a.uploadBeforeMove()
					} else {
						a = newAssetFixture(t, st, hook)
						a.uploadBeforeMove()
						a.connectAssets()
					}
					crash.Store(&step)
					var err error
					if bucket {
						_, _, err = a.m.StartMoveTo(ctx, a.h, ToBucket, a.user.ID, "")
					} else {
						_, _, err = a.m.StartMove(ctx, a.h, a.user.ID, "")
					}
					if err != nil {
						t.Fatal(err)
					}
					select {
					case <-crashed:
					case <-time.After(20 * time.Second):
						t.Fatalf("the move never reached %s", step)
					}
					a.h.Release()
					a.m.Close()
					crash.Store(new(string))
					mods := []func(*Options){serving}
					if bucket {
						mods = append(mods, bucketOptions)
					}
					m2 := a.openBare(mods...)
					m2.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return false, nil })
					r := jobs.New(jobs.Options{Store: st})
					m2.UseJobs(r)
					r.Start()
					t.Cleanup(func() { m2.Close() })
					// Nothing opens the space before the job runs.
					eventuallyIn(t, 20*time.Second, "the move did not end", func() bool {
						j, err := store.LastJobOf(ctx, st.Q(), MoveKind, a.in.ID)
						return err == nil && store.JobEnded(j.State)
					})
					if j, err := store.LastJobOf(ctx, st.Q(), MoveKind, a.in.ID); err != nil || j.State != store.JobDone {
						t.Fatalf("%+v %v", j, err)
					}
				})
			})
		}
	}
}

func TestAMoveInsideAnotherJobTakesWhatItNeedsAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, true, nil)
		run := func() *RateLimitedError {
			err := e.m.RunMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeTenant, By: e.user.ID}, "INSIDE", nil)
			var limit *RateLimitedError
			if !errors.As(err, &limit) {
				t.Fatalf("%v", err)
			}
			if e.f.RepoByName("kazuhahub/notes") != nil {
				t.Fatal("a repository was made")
			}
			var n int
			if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM storage_target_repos`).Scan(&n); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			return limit
		}
		capCreates(t, st, 1)
		if limit := run(); !limit.Never {
			t.Fatalf("%+v", limit)
		}
		// One above what is kept for people: not enough for two.
		capCreates(t, st, 100)
		key := createKey(&store.StorageTarget{ProviderID: store.ProviderGitHub, InstallationID: e.kazuhub})
		if _, ok := e.m.tgate.creates.take(key, 100, burstOfCreates-reserveOf(100)-1, 0, e.m.opt.Now()); !ok {
			t.Fatal("could not spend")
		}
		if limit := run(); limit.Never {
			t.Fatalf("%+v", limit)
		}
		if _, ok := e.m.tgate.creates.take(key, 100, reserveOf(100)+1, 0, e.m.opt.Now()); !ok {
			t.Fatal("something was spent")
		}
	})
}

// A move that had made its repositories and then ends for good leaves none of
// them behind while they are empty.
func TestAWaitingMoveThatEndsDropsWhatItMade(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var gone atomic.Bool
		var waited atomic.Bool
		e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "created" && waited.CompareAndSwap(false, true) {
				return &connections.Error{Provider: store.ProviderGitHub, Code: connections.CodeRateLimited, RetryAfter: time.Hour, Msg: "later"}
			}
			return nil
		})
		e.runOn()
		e.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return !gone.Load(), nil })
		j := e.start(ModeTenant)
		eventuallyIn(t, 20*time.Second, "the move did not wait", func() bool {
			got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
			return err == nil && got.State == store.JobQueued && waited.Load()
		})
		gone.Store(true)
		e.clk.Advance(2 * time.Hour)
		e.m.runner().Wake()
		if got := jobEnded(t, st, j.ID); got.State != store.JobFailed {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		var made int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM storage_target_repos WHERE state = ?`, store.TargetRepoMade).Scan(&made); err != nil || made != 0 {
			t.Fatal(made, err)
		}
	})
}

func TestAMoveSaysWhichRuleStoppedIt(t *testing.T) {
	t.Parallel()
	for code, err := range map[string]error{
		"no_storage_target":      ErrNoStorageTarget,
		"no_site_storage":        ErrNoSiteStorage,
		"setting_restricted":     &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow it."},
		"connection_not_allowed": &TargetError{Reason: "unsupported_provider", Err: errors.New("this server cannot make repositories at a gitea target")},
	} {
		got := MoveFailure(err)
		if got.Code != code || got.Message == "" || got.Message == "The server could not move the space." {
			t.Errorf("%v: %s %q", err, got.Code, got.Message)
		}
	}
}

// A role that cannot be read is not a lost right.
func TestARoleThatCannotBeReadIsAnError(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newResumeEnv(t, st, false, nil)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		e.m.MembershipChanged(e.user.ID)
		if _, _, err := e.m.RoleIn(cancelled, e.user.ID, e.in.ID); err == nil {
			t.Fatal("no error")
		}
	})
}

// A claim that could not be looked up is no refusal, and says nothing of the
// database.
func TestAClaimThatCouldNotBeLookedUpIsNotARefusal(t *testing.T) {
	t.Parallel()
	if code, status, err := claimFailure(fmt.Errorf("claim: %w", &RepoInUseError{Repo: "github.com/a/b"})); code != "repo_in_use" || status != 409 || !strings.Contains(err.Error(), "a/b") {
		t.Fatal(code, status, err)
	}
	if code, status, err := claimFailure(errors.New("sql: connection refused")); code != connections.CodeInternal || status != 500 || strings.Contains(err.Error(), "sql") {
		t.Fatal(code, status, err)
	}
}
