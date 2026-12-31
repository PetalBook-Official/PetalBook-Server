package spaces

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A storage move whose record may or may not have been made: the database is asked, and until
// it has answered nothing goes back and nothing is deleted.

var errConnLost = errors.New("the connection to the database was lost")

// unsure is a move hook that loses the answer to the move's record, or the record itself, and
// then answers so many of the questions with an error (-1: all).
type unsure struct {
	lose  string // recorded: it was made; recording: it was not; writing: the commit was not asked for
	away  atomic.Int64
	asked chan struct{} // gets one for each question
}

func newUnsure(lose string, away int64) *unsure {
	u := &unsure{lose: lose, asked: make(chan struct{}, 1000)}
	u.away.Store(away)
	return u
}

func (u *unsure) hook(_ context.Context, _, step string) error {
	switch step {
	case u.lose:
		return errConnLost
	case "asking":
		u.asked <- struct{}{}
		if n := u.away.Load(); n != 0 {
			if n > 0 {
				u.away.Add(-1)
			}
			return errConnLost
		}
	}
	return nil
}

// follows checks that the open space and its record name the same repository, "" for none.
func (e *resumeEnv) follows(m *Manager) string {
	t := e.t
	t.Helper()
	h, err := m.Open(ctx, e.user, e.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	url, _, ok := h.Space.RemoteInfo()
	if !ok {
		url = ""
	}
	row, err := store.GetRemote(ctx, e.st.Q(), e.in.ID, store.RoleContent)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	said := ""
	if err == nil {
		said = row.URL
	}
	if url != said {
		t.Fatalf("the space follows %q and its record says %q", url, said)
	}
	return said
}

// readable waits until the attachment can be read: the clone of the attachment repository may
// be made again after a restart.
func (e *resumeEnv) readable(m *Manager) {
	e.t.Helper()
	eventuallyIn(e.t, 30*time.Second, "the attachment cannot be read", func() bool {
		h, err := m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			e.t.Fatal(err)
		}
		defer h.Release()
		body, _, err := readAsset(e.t, h.Space, e.asset)
		return err == nil && body == "PNG"
	})
}

func TestAMoveWhoseRecordIsUnsureAsksTheDatabase(t *testing.T) {
	t.Parallel()
	for _, to := range []string{ModeTenant, ModeServer} {
		for _, lose := range []string{"recorded", "recording", "writing"} {
			for name, away := range map[string]int64{"answers": 0, "away for a while": 3} {
				t.Run(to+"/"+lose+"/"+name, func(t *testing.T) {
					t.Parallel()
					storetest.Each(t, func(t *testing.T, st *store.Store) {
						u := newUnsure(lose, away)
						e := newResumeEnv(t, st, true, u.hook)
						runJobs(e.m, st)
						was := e.follows(e.m)
						deletes := e.f.Count("DELETE", "/repos/")
						j := e.start(to)
						for range away {
							select {
							case <-u.asked:
							case <-time.After(30 * time.Second):
								t.Fatal("the database is not asked")
							}
							// Nothing is deleted while nobody knows.
							if n := e.f.Count("DELETE", "/repos/"); n != deletes {
								t.Fatalf("%d repositories were deleted", n-deletes)
							}
						}
						got := jobEnded(t, e.m, j.ID)
						now := e.follows(e.m)
						if lose != "recorded" {
							if got.State != store.JobFailed || now != was {
								t.Fatalf("%s %q, at %s", got.State, got.Error, now)
							}
							if mode, _, err := store.GetSpaceMode(ctx, st.Q(), e.in.ID); err != nil || mode != ModeOwn {
								t.Fatal(mode, err)
							}
							e.whole(e.m)
							return
						}
						if got.State != store.JobDone {
							t.Fatalf("%s %q", got.State, got.Error)
						}
						if to == ModeTenant {
							if !strings.Contains(now, "kazuhahub/") || now == was {
								t.Fatalf("it follows %q", now)
							}
							e.moved(e.m, 2)
						} else {
							if now != "" {
								t.Fatalf("it follows %q", now)
							}
							e.whole(e.m)
						}
						for _, name := range []string{"kazuhahub/own", "kazuhahub/own-assets"} {
							if !e.f.Exists(name) {
								t.Fatalf("%s is gone", name)
							}
						}
					})
				})
			}
		}
	}
}

// The server stops while the database has not answered: the next one asks it, and either finds
// the move made or goes on with it.
func TestAMoveWhoseRecordIsUnsureGoesOnAfterARestart(t *testing.T) {
	t.Parallel()
	for _, to := range []string{ModeTenant, ModeServer} {
		for _, lose := range []string{"recorded", "recording", "writing"} {
			t.Run(to+"/"+lose, func(t *testing.T) {
				t.Parallel()
				storetest.Each(t, func(t *testing.T, st *store.Store) {
					u := newUnsure(lose, -1)
					e := newResumeEnv(t, st, true, u.hook)
					runJobs(e.m, st)
					deletes := e.f.Count("DELETE", "/repos/")
					j := e.start(to)
					for range 2 {
						select {
						case <-u.asked:
						case <-time.After(30 * time.Second):
							t.Fatal("the database is not asked")
						}
					}
					at := time.Now()
					m := e.again()
					if d := time.Since(at); d > 20*time.Second {
						t.Errorf("the server took %s to stop", d)
					}
					if n := e.f.Count("DELETE", "/repos/"); n != deletes {
						t.Fatalf("%d repositories were deleted", n-deletes)
					}
					if got := jobEnded(t, m, j.ID); got.State != store.JobDone {
						t.Fatalf("%s %q", got.State, got.Error)
					}
					now := e.follows(m)
					e.readable(m)
					if to == ModeTenant {
						e.moved(m, 2)
						if n := e.f.Count("POST", "/orgs/kazuhahub/repos"); n != 4 {
							t.Fatalf("%d repositories were made", n-2)
						}
					} else {
						if now != "" {
							t.Fatalf("it follows %q", now)
						}
						e.whole(m)
					}
					for _, name := range []string{"kazuhahub/own", "kazuhahub/own-assets"} {
						if !e.f.Exists(name) {
							t.Fatalf("%s is gone", name)
						}
					}
				})
			})
		}
	}
}

// A space of the server, with its attachments on the disk.
func TestAMoveFromTheServerWhoseRecordIsUnsureAsksTheDatabase(t *testing.T) {
	t.Parallel()
	for _, lose := range []string{"recorded", "recording", "writing"} {
		t.Run(lose, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				u := newUnsure(lose, 2)
				e := newResumeEnv(t, st, false, u.hook)
				runJobs(e.m, st)
				j := e.start(ModeTenant)
				got := jobEnded(t, e.m, j.ID)
				if now := e.follows(e.m); (now != "") != (lose == "recorded") || (got.State == store.JobDone) != (lose == "recorded") {
					t.Fatalf("%s %q, at %q", got.State, got.Error, now)
				}
				e.readable(e.m)
				e.whole(e.m)
			})
		})
	}
}

// Somebody cancels the job while nobody knows: the space still ends where its record says.
func TestACancelledMoveWhoseRecordIsUnsureAsksTheDatabase(t *testing.T) {
	t.Parallel()
	for _, to := range []string{ModeTenant, ModeServer} {
		for _, lose := range []string{"recorded", "recording", "writing"} {
			t.Run(to+"/"+lose, func(t *testing.T) {
				t.Parallel()
				storetest.Each(t, func(t *testing.T, st *store.Store) {
					u := newUnsure(lose, -1)
					e := newResumeEnv(t, st, true, u.hook)
					runJobs(e.m, st)
					was := e.follows(e.m)
					j := e.start(to)
					select {
					case <-u.asked:
					case <-time.After(30 * time.Second):
						t.Fatal("the database is not asked")
					}
					if err := e.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
						t.Fatal(err)
					}
					select {
					case <-u.asked:
					case <-time.After(30 * time.Second):
						t.Fatal("the database is not asked any more")
					}
					u.away.Store(0)
					got := jobEnded(t, e.m, j.ID)
					if now := e.follows(e.m); (now == was) != (lose != "recorded") {
						t.Fatalf("%s %q, at %q", got.State, got.Error, now)
					}
					e.readable(e.m)
					e.whole(e.m)
				})
			})
		}
	}
}
