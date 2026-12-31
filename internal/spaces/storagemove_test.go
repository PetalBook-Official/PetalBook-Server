package spaces

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Cut short at the switch (the engine already follows the new remote, the state
// database does not name it yet), the space is still on its old remote when the
// server starts again, and nothing it held is lost. The move then goes on, with
// what was written in between.

type moveStep struct {
	mu   sync.Mutex
	at   string
	hit  chan struct{}
	once sync.Once
}

func (s *moveStep) hook(ctx context.Context, id, step string) error {
	s.mu.Lock()
	at := s.at
	s.mu.Unlock()
	if step != at {
		return nil
	}
	s.once.Do(func() { close(s.hit) })
	return ErrMoveCrash
}

// moveEnv is a ghEnv whose organisation has a target on
// kazuhahub (the tenant org makes), and the way to start the server again over the same data.
type moveEnv struct {
	*ghEnv
	step *moveStep
	opt  *Options
}

func newMoveEnv(t *testing.T, st *store.Store, at string) *moveEnv {
	t.Helper()
	s := &moveStep{at: at, hit: make(chan struct{})}
	var opt *Options
	e := newGHEnv(t, st, func(o *Options) { o.MoveHook = s.hook; opt = o })
	e.org() // the organisation connects the installation, and makes the spaces from here on
	now := e.clk.Now()
	if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TG1", Owner: orgTenant, ProviderID: store.ProviderGitHub, InstallationID: e.kazuhub,
		Namespace: "kazuhahub", App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	return &moveEnv{ghEnv: e, step: s, opt: opt}
}

// restart stops the server (the job that was running ends) and starts another
// on the same data and database.
func (e *moveEnv) restart() *Manager {
	e.t.Helper()
	if err := e.m.Close(); err != nil {
		e.t.Fatal(err)
	}
	o := *e.opt
	o.MoveHook = nil
	m2, err := NewAccounts(o)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { m2.Close() })
	return m2
}

func addTitled(t *testing.T, sp *space.Space, title string) {
	t.Helper()
	if _, err := sp.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: title}}}); err != nil {
		t.Fatal(err)
	}
}

// waitJob waits until the job is as wanted, and returns it. It asks the runner,
// not the row: the row says that a job ended, or waits to be tried again, a
// moment before the runner has let go of it.
func waitJob(t *testing.T, m *Manager, id string, want func(*store.Job) bool) *store.Job {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		j, err := m.runner().Get(ctx, store.AllTenants(), id)
		if err == nil && want(j) {
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job: %+v %v", j, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func ended(j *store.Job) bool { return store.JobEnded(j.State) }

// waitsAgain: it ran, and is to be tried again later.
func waitsAgain(j *store.Job) bool { return j.State == store.JobQueued && !j.NotBefore.IsZero() }

func jobEnded(t *testing.T, m *Manager, id string) *store.Job {
	t.Helper()
	return waitJob(t, m, id, ended)
}

func TestAMoveCutShortAtTheSwitchLeavesAServerSpaceWhereItWas(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newMoveEnv(t, st, "switched")
		in, err := e.m.Create(ctx, e.user.ID, "Crash")
		if err != nil {
			t.Fatal(err)
		}
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		addTitled(t, h.Space, "Before")
		h.Release()
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeTenant, By: e.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-e.step.hit:
		case <-time.After(5 * time.Second):
			jj, _ := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
			t.Fatalf("the move did not reach the switch: %+v", jj)
		}
		// The new repository holds the history, and the engine follows it; the database does not.
		if r, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent); err == nil && r.Connected() {
			t.Fatalf("the space was recorded as following %s before the move ended", r.URL)
		}
		m2 := e.restart()
		if mode, target, err := store.GetSpaceMode(ctx, st.Q(), in.ID); err != nil || mode != ModeServer || target != "" {
			t.Fatalf("%q %q %v", mode, target, err)
		}
		h2, err := m2.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Release()
		if h2.Info.Sync != "local" {
			t.Fatalf("the space is %q after the restart", h2.Info.Sync)
		}
		// Nothing it held is lost, and it goes on being written, on the server.
		if got := len(titles(t, h2.Space)); got != 1 {
			t.Fatalf("%d pages after the restart", got)
		}
		addTitled(t, h2.Space, "After")
		if got := len(titles(t, h2.Space)); got != 2 {
			t.Fatalf("%d pages", got)
		}
		h2.Release()
		goOn(t, m2, e.ghEnv, in.ID, j.ID)
		e.noLeak()
	})
}

// goOn starts the jobs of a restarted server and waits for the move to end.
func goOn(t *testing.T, m *Manager, e *ghEnv, space, job string) {
	t.Helper()
	r := jobs.New(jobs.Options{Store: e.st})
	m.UseJobs(r)
	r.Start()
	if got := jobEnded(t, m, job); got.State != store.JobDone {
		t.Fatalf("%s %q", got.State, got.Error)
	}
	if row := mustRemote(t, e.st, space); row.TargetID != "TG1" {
		t.Fatalf("%+v", row)
	}
	h, err := m.Open(ctx, e.user, space)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if got := len(titles(t, h.Space)); got != 2 {
		t.Fatalf("%d pages after the move", got)
	}
}

func TestAMoveCutShortAtTheSwitchLeavesASpaceOfItsOwnOnItsOldRemote(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newMoveEnv(t, st, "switched")
		in, err := e.create("Own", "kazuhahub", "own-repo", true)
		if err != nil {
			t.Fatal(err)
		}
		oldBare := e.f.BareDir("kazuhahub/own-repo")
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		addTitled(t, h.Space, "Before")
		h.Release()
		oldURL := mustRemote(t, st, in.ID).URL
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeTenant, By: e.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-e.step.hit:
		case <-time.After(20 * time.Second):
			t.Fatal("the move did not reach the switch")
		}
		m2 := e.restart()
		if r := mustRemote(t, st, in.ID); r.URL != oldURL || r.TargetID != "" {
			t.Fatalf("the space was switched: %+v", r)
		}
		if mode, _, _ := store.GetSpaceMode(ctx, st.Q(), in.ID); mode != ModeOwn {
			t.Fatalf("the mode is %s", mode)
		}
		h2, err := m2.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Release()
		// A change after the restart goes to the old remote, which holds everything the space has.
		addTitled(t, h2.Space, "After")
		if got, want := gitCmd(t, oldBare, "rev-parse", "main"), gitCmd(t, m2.paths2(in.ID), "rev-parse", "HEAD"); got != want {
			t.Fatalf("the old remote is at %s, the space at %s", got, want)
		}
		if got := len(titles(t, h2.Space)); got != 2 {
			t.Fatalf("%d pages", got)
		}
		h2.Release()
		goOn(t, m2, e.ghEnv, in.ID, j.ID)
		e.noLeak()
	})
}

func mustRemote(t *testing.T, st *store.Store, id string) *store.Remote {
	t.Helper()
	r, err := store.GetRemote(ctx, st.Q(), id, store.RoleContent)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func titles(t *testing.T, sp *space.Space) []string {
	t.Helper()
	l, err := sp.List(index.Query{Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range l.Items {
		out = append(out, strings.TrimSpace(p.Title))
	}
	return out
}

func (m *Manager) paths2(id string) string { r, _ := m.paths(id); return r }

var _ = errors.New
