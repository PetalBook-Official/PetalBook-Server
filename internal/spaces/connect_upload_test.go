package spaces

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space is connected to a repository without its history while it works as
// usual (remote.go, Connect).

// connectGate holds the first push of the repository it is armed with.
type connectGate struct {
	gitstore.Runner
	mu      sync.Mutex
	armed   bool
	pushes  int
	entered chan struct{}
	release chan struct{}
}

func (g *connectGate) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" {
		g.mu.Lock()
		hold := g.armed
		g.armed = false
		g.pushes++
		g.mu.Unlock()
		if hold {
			close(g.entered)
			<-g.release
		}
	}
	return g.Runner.Run(c, cmd)
}

// gated is a manager whose next push waits until open is called.
func gated(t *testing.T, st *store.Store) (*rm, *connectGate, func()) {
	g := &connectGate{entered: make(chan struct{}), release: make(chan struct{})}
	f := remoteManager(t, st, func(o *Options) { g.Runner = o.RemoteRunner; o.RemoteRunner = g })
	var once sync.Once
	open := func() { once.Do(func() { close(g.release) }) }
	t.Cleanup(open)
	return f, g, open
}

// held connects in the background and waits until its push is held.
func (f *rm) held(g *connectGate, h *Handle, remote string) <-chan error {
	f.t.Helper()
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := f.m.Connect(ctx, h, fileTokenReq(remote))
		done <- err
	}()
	select {
	case <-g.entered:
	case err := <-done:
		f.t.Fatalf("connecting ended before its push: %v", err)
	}
	return done
}

// notHeld fails the test when f does not end: it waits for what must not be held up.
func notHeld(t *testing.T, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("%s waits for the upload", what)
		return nil
	}
}

func TestASpaceIsWrittenWhileItsHistoryIsUploaded(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, g, open := gated(t, st)
		_, h := f.space("Notes")
		next := bare(t)
		done := f.held(g, h, next)
		if err := notHeld(t, "writing", func() error {
			_, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Meanwhile"}}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		open()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if out := runGit(t, next, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(out, "Meanwhile.md") {
			t.Fatalf("what was written during the upload is not in the repository: %s", out)
		}
	})
}

func TestAnUploadHoldsUpNoOtherConnection(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, g, open := gated(t, st)
		_, h := f.space("First")
		_, other := f.space("Second")
		next, elsewhere := bare(t), bare(t)
		done := f.held(g, h, next)
		if err := notHeld(t, "another connection", func() error {
			_, err := f.m.Connect(ctx, other, fileTokenReq(elsewhere))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// The same space again, and another space to the same repository.
		g.mu.Lock()
		before := g.pushes
		g.mu.Unlock()
		if err := notHeld(t, "a second connection", func() error {
			_, err := f.m.Connect(ctx, h, fileTokenReq(bare(t)))
			return err
		}); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("the same space twice: %v", err)
		}
		if _, err := f.m.Accept(ctx, h, "0000000000000000000000000000000000000000"); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("accepting: %v", err)
		}
		if err := f.m.Disconnect(ctx, h); !errors.Is(err, ErrMoveBusy) {
			t.Fatalf("disconnecting: %v", err)
		}
		_, third := f.space("Third")
		var riu *RepoInUseError
		if err := notHeld(t, "a second space", func() error {
			_, err := f.m.Connect(ctx, third, fileTokenReq(next+"/"))
			return err
		}); !errors.As(err, &riu) {
			t.Fatalf("two spaces to one repository: %v", err)
		}
		g.mu.Lock()
		pushed := g.pushes - before
		g.mu.Unlock()
		if pushed != 0 {
			t.Fatalf("the refused connections pushed %d times", pushed)
		}
		open()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// While its connection runs, the job holds the space: what would close it is
// refused as busy, deleting or disabling it cancels the connection first, and
// whatever else changes refuses the switch.
func TestWhatChangesDuringAnUpload(t *testing.T) {
	t.Parallel()
	type env struct {
		f    *rm
		in   Info
		next string
	}
	admin := store.AllTenants()
	theirs := func(t *testing.T, e env) error {
		push(t, e.next, "Theirs.md", pageFile("THER000001", "Theirs", "theirs\n"))
		return nil
	}
	cases := []struct {
		name, at string
		// cancels: the change ends the job, which it does from outside it.
		cancels bool
		change  func(t *testing.T, e env) error
		// refused is what the change is told, want how the connection ends.
		refused, want error
	}{
		{"deleted", "connect:pushed", true, func(t *testing.T, e env) error {
			_, err := e.f.m.RecycleSpace(ctx, admin, e.in.ID, RecycleOptions{By: e.f.user.ID})
			return err
		}, nil, ErrNotFound},
		{"disabled", "connect:pushed", true, func(t *testing.T, e env) error {
			return e.f.m.SetDisabled(ctx, admin, e.in.ID, true, store.ReportToSite)
		}, nil, ErrDisabled},
		{"archived", "connect:pushed", false, func(t *testing.T, e env) error {
			_, err := e.f.m.Archive(ctx, e.in.ID, ArchiveOptions{By: e.f.user.ID})
			return err
		}, ErrBusy, nil},
		{"moved to another organization", "connect:pushed", false, func(t *testing.T, e env) error {
			to := addTenant(t, e.f.st, e.f.user.ID)
			_, err := e.f.m.MoveToTenant(ctx, TenantMove{SpaceID: e.in.ID, From: store.DefaultTenantID, To: to, Owner: e.f.user.ID})
			return err
		}, ErrBusy, nil},
		{"given to somebody else", "connect:pushed", false, func(t *testing.T, e env) error {
			other := addUser(t, e.f.st, "U2", "danika")
			_, err := e.f.m.Transfer(ctx, admin, e.in.ID, other.ID)
			return err
		}, nil, ErrForbidden},
		{"written by another before the push", "connect:completed", false, theirs, nil, ErrConnectConflict},
		{"written by another after the push", "connect:pushed", false, theirs, nil, ErrConnectConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var change func(context.Context, string)
				f := remoteManager(t, st, func(o *Options) {
					o.MoveHook = func(c context.Context, _, step string) error {
						if change != nil {
							change(c, step)
						}
						return nil
					}
				})
				in, h, old := f.partialSpace(t)
				e := env{f: f, in: in, next: filterBare(t)}
				reached := make(chan struct{})
				var once sync.Once
				change = func(job context.Context, step string) {
					if step != c.at {
						return
					}
					once.Do(func() {
						close(reached)
						if c.cancels {
							<-job.Done()
						} else if err := c.change(t, e); !errors.Is(err, c.refused) {
							t.Errorf("the change: %v, want %v", err, c.refused)
						}
					})
				}
				req := fileTokenReq(e.next)
				req.UserID = f.user.ID
				_, done, err := f.m.StartConnect(ctx, h, req)
				if err != nil {
					t.Fatal(err)
				}
				<-reached
				if c.cancels {
					h.Release()
					if err := c.change(t, e); err != nil {
						t.Fatal(err)
					}
				}
				_, err = f.m.ConnectOutcome(ctx, <-done)
				// A deleted space is off before its row goes.
				if !errors.Is(err, c.want) && !(c.name == "deleted" && errors.Is(err, ErrDisabled)) {
					t.Fatalf("%v, want %v", err, c.want)
				}
				if c.want == nil {
					followsURL(t, f, in.ID, e.next)
					return
				}
				r, rerr := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent)
				if rerr == nil && r.URL != "file://"+old {
					t.Fatalf("a row was written: %+v", r)
				}
				if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
					t.Fatal(rerr)
				}
				if strings.HasPrefix(c.name, "written by another") {
					if got := runGit(t, e.next, "show", "main:Theirs.md"); !strings.Contains(got, "theirs") {
						t.Fatalf("their commit is gone: %q", got)
					}
					if names := strings.Fields(runGit(t, e.next, "ls-tree", "-r", "--name-only", "main")); c.at == "connect:completed" && slices.Contains(names, "Other.md") {
						t.Fatalf("the space was pushed over them: %v", names)
					}
					mustWrite(t, h.Space, "Still")
				}
			})
		})
	}
}

// An upload that was cut off, or refused after it, is taken up again.
func TestAConnectionRefusedAfterItsUploadCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		fail := true
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(_ context.Context, _, step string) error {
				if step == "connect:pushed" && fail {
					return errors.New("cut off")
				}
				return nil
			}
		})
		in, h, old := f.partialSpace(t)
		next := filterBare(t)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err == nil {
			t.Fatal("connected")
		}
		followsURL(t, f, in.ID, old)
		mustWrite(t, h.Space, "Between")
		fail = false
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err != nil {
			t.Fatal(err)
		}
		wholeRepo(t, next)
		followsURL(t, f, in.ID, next)
	})
}

// addTenant makes another organization the user belongs to.
func addTenant(t *testing.T, st *store.Store, userID string) string {
	t.Helper()
	const id = "T000000002"
	now := time.Now()
	if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: "acme", Name: "Acme", Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: id, User: userID, Role: "member", Via: store.ViaAdmin, Now: now}); err != nil {
		t.Fatal(err)
	}
	return id
}
