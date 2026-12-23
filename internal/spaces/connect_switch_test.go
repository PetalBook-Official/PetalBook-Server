package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What happens around the switch of a connection (remote.go, Connect).

// saveGate holds the next push of the clone at dir.
type saveGate struct {
	gitstore.Runner
	dir     string
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *saveGate) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" && cmd.Dir == g.dir && g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
	return g.Runner.Run(c, cmd)
}

// stepped is a manager that calls *at with every step of a connection.
func stepped(t *testing.T, st *store.Store, at *func(context.Context, string), mod ...func(*Options)) *rm {
	t.Helper()
	return remoteManager(t, st, append(mod, func(o *Options) {
		o.MoveHook = func(c context.Context, _, step string) error {
			if *at != nil {
				(*at)(c, step)
			}
			return nil
		}
	})...)
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	return strings.Fields(runGit(t, dir, "ls-tree", "-r", "--name-only", "main"))
}

func TestASaveInFlightWhenTheSpaceIsConnected(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"the old remote moved", "the old remote refuses", "the old remote goes away"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var at func(context.Context, string)
				g := &saveGate{entered: make(chan struct{}), release: make(chan struct{})}
				f := stepped(t, st, &at, func(o *Options) { g.Runner = o.RemoteRunner; o.RemoteRunner = g })
				in, h, old := f.partialSpace(t)
				g.dir = f.root(in.ID)
				next := filterBare(t)
				saved := make(chan error, 1)
				var saveErr error
				var once sync.Once
				open := func() { once.Do(func() { close(g.release) }) }
				t.Cleanup(open)
				at = func(_ context.Context, step string) {
					switch step {
					case "connect:completed":
						g.armed.Store(true)
						go func() {
							_, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Mine"}}})
							saved <- err
						}()
						<-g.entered
						switch name {
						case "the old remote moved":
							push(t, old, "Theirs.md", pageFile("THER000001", "Theirs", "theirs\n"))
						case "the old remote refuses":
							if err := os.WriteFile(filepath.Join(old, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
								t.Error(err)
							}
						}
					case "connect:pushed":
						if name == "the old remote goes away" {
							if err := os.Rename(old, old+".gone"); err != nil {
								t.Error(err)
							}
						}
						open()
						saveErr = <-saved
						at = nil
					}
				}
				if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err != nil {
					t.Fatalf("connecting: %v (the save: %v)", err, saveErr)
				}
				followsURL(t, f, in.ID, next)
				wholeRepo(t, next)
				inRepo := files(t, next)
				_, got := os.Stat(filepath.Join(f.root(in.ID), "Mine.md"))
				if name == "the old remote moved" {
					if saveErr != nil || got != nil || !slices.Contains(inRepo, "Mine.md") || !slices.Contains(inRepo, "Theirs.md") {
						t.Fatalf("save %v, in the space %v, in the repository %v", saveErr, got, inRepo)
					}
				} else if saveErr == nil || !errors.Is(got, os.ErrNotExist) || slices.Contains(inRepo, "Mine.md") {
					t.Fatalf("a refused save came back: save %v, in the space %v, in the repository %v", saveErr, got, inRepo)
				}
				mustWrite(t, h.Space, "After")
			})
		})
	}
}

func TestARowThatCannotBeStoredLeavesTheSpaceAsItWas(t *testing.T) {
	t.Parallel()
	for _, followed := range []bool{true, false} {
		t.Run(map[bool]string{true: "following", false: "local"}[followed], func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var at func(context.Context, string)
				f := stepped(t, st, &at)
				var h *Handle
				var old string
				if followed {
					_, h, old = f.partialSpace(t)
				} else {
					_, h = f.space("Notes")
				}
				rename := func(from, to string) {
					if _, err := st.Q().Exec(ctx, "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
						t.Error(err)
					}
				}
				at = func(_ context.Context, step string) {
					if step == "connect:switched" {
						rename("remotes", "remotes_away")
					}
				}
				_, err := f.m.Connect(ctx, h, fileTokenReq(filterBare(t)))
				at = nil
				rename("remotes_away", "remotes")
				if err == nil {
					t.Fatal("connected")
				}
				url, _, ok := h.Space.RemoteInfo()
				if !followed {
					if ok {
						t.Fatalf("a local space follows %s", url)
					}
					mustWrite(t, h.Space, "After")
					return
				}
				if url != "file://"+old {
					t.Fatalf("the space follows %q, want %s", url, old)
				}
				mustWrite(t, h.Space, "After")
				if got := files(t, old); !slices.Contains(got, "After.md") {
					t.Fatalf("not pushed to the old remote: %v", got)
				}
			})
		})
	}
}

func TestRightsLostBeforeTheUploadPushNothing(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"", "connect:completed"} {
		t.Run("at "+step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var at func(context.Context, string)
				f := stepped(t, st, &at)
				in, h, old := f.partialSpace(t)
				other := addUser(t, st, "U2", "danika")
				transfer := func() {
					if _, err := f.m.Transfer(ctx, store.AllTenants(), in.ID, other.ID); err != nil {
						t.Error(err)
					}
				}
				if step == "" {
					transfer()
				} else {
					at = func(_ context.Context, s string) {
						if s == step {
							transfer()
						}
					}
				}
				next := filterBare(t)
				req := fileTokenReq(next)
				req.UserID = f.user.ID
				if _, err := f.m.Connect(ctx, h, req); !errors.Is(err, ErrForbidden) {
					t.Fatalf("%v", err)
				}
				emptyRepo(t, next)
				followsURL(t, f, in.ID, old)
			})
		})
	}
}

func TestALeavingClientDoesNotEndTheUpload(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		in, h, _ := f.partialSpace(t)
		c, cancel := context.WithCancel(ctx)
		defer cancel()
		at = func(_ context.Context, step string) {
			if step == "connect:completed" {
				cancel()
			}
		}
		next := filterBare(t)
		if _, err := f.m.Connect(c, h, fileTokenReq(next)); err != nil {
			t.Fatal(err)
		}
		wholeRepo(t, next)
		followsURL(t, f, in.ID, next)
	})
}

func TestShutdownEndsAnUpload(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		_, h, _ := f.partialSpace(t)
		closed := make(chan struct{})
		at = func(c context.Context, step string) {
			if step != "connect:completed" {
				return
			}
			go func() { defer close(closed); h.Release(); f.m.Close() }()
			select {
			case <-c.Done():
			case <-time.After(20 * time.Second):
				t.Error("the upload was not ended")
			}
		}
		next := filterBare(t)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err == nil {
			t.Fatal("connected")
		}
		<-closed
		emptyRepo(t, next)
	})
}

// A mirror between the commit stored for the old remote and the one the space
// has from it needs the whole history too.
func TestAMirrorBehindThePulledRemoteGetsTheHistory(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		push(t, old, "Tang/Snow.md", pageFile("SNAP000001", "Snow", "version 4\n"))
		mirror := filterBare(t)
		runGit(t, old, "push", "-q", mirror, "main")
		push(t, old, "Tang/Snow.md", pageFile("SNAP000001", "Snow", "version 5\n"))
		if err := f.m.PullNow(ctx, in.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Connect(ctx, h, fileTokenReq(mirror)); err != nil {
			t.Fatal(err)
		}
		runGit(t, mirror, "fsck", "--full")
		if got := runGit(t, mirror, "show", "main:Tang/Snow.md"); !strings.Contains(got, "version 5") {
			t.Fatalf("%q", got)
		}
		followsURL(t, f, in.ID, mirror)
	})
}

// The address is taken only for the push.
func TestAnAddressIsNotHeldWhileTheHistoryIsCompleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		_, h, old := f.partialSpace(t)
		other, oh := f.space("Other")
		next := filterBare(t)
		at = func(_ context.Context, step string) {
			if step != "connect:completed" {
				return
			}
			at = nil
			if _, err := f.m.Connect(ctx, oh, fileTokenReq(next)); err != nil {
				t.Error(err)
			}
		}
		var riu *RepoInUseError
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); !errors.As(err, &riu) {
			t.Fatal(err)
		}
		followsURL(t, f, other.ID, next)
		if url, _, _ := h.Space.RemoteInfo(); url != "file://"+old {
			t.Fatalf("the space follows %q", url)
		}
	})
}

// What was uploaded has to be a part of what the space has.
func TestAHistoryThatChangedDuringTheUploadRefusesTheConnection(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		f := stepped(t, st, &at)
		in, h, old := f.partialSpace(t)
		at = func(_ context.Context, step string) {
			if step == "connect:pushed" {
				runGit(t, f.root(in.ID), "commit", "-q", "--amend", "-m", "other")
			}
		}
		if _, err := f.m.Connect(ctx, h, fileTokenReq(filterBare(t))); !errors.Is(err, ErrConnectConflict) {
			t.Fatal(err)
		}
		followsURL(t, f, in.ID, old)
	})
}

// afterAsk runs then once, after the next question what a repository holds.
type afterAsk struct {
	gitstore.Runner
	then func()
}

func (a *afterAsk) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	out, errOut, err := a.Runner.Run(c, cmd)
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "ls-remote" && a.then != nil {
		then := a.then
		a.then = nil
		then()
	}
	return out, errOut, err
}

// Nothing to upload ahead: what was true when the connection was asked for is
// asked again all the same.
func TestRightsLostWithNothingToUploadRefuseTheConnection(t *testing.T) {
	t.Parallel()
	for _, want := range []error{ErrForbidden, ErrDisabled} {
		t.Run(want.Error(), func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a := &afterAsk{}
				f := remoteManager(t, st, func(o *Options) { a.Runner = o.RemoteRunner; o.RemoteRunner = a })
				in, h, old := f.partialSpace(t)
				mirror := filterBare(t)
				runGit(t, old, "push", "-q", mirror, "main")
				other := addUser(t, st, "U2", "danika")
				a.then = func() {
					var err error
					if want == ErrForbidden {
						_, err = f.m.Transfer(ctx, store.AllTenants(), in.ID, other.ID)
					} else {
						err = f.m.SetDisabled(ctx, store.AllTenants(), in.ID, true, store.ReportToSite)
					}
					if err != nil {
						t.Error(err)
					}
				}
				req := fileTokenReq(mirror)
				req.UserID = f.user.ID
				if _, err := f.m.Connect(ctx, h, req); !errors.Is(err, want) {
					t.Fatalf("%v, want %v", err, want)
				}
				followsURL(t, f, in.ID, old)
				if url, _, _ := h.Space.RemoteInfo(); url != "" && url != "file://"+old {
					t.Fatalf("the space follows %q", url)
				}
			})
		})
	}
}

// Neither the new row stored nor the old remote reached: the next start with
// the old remote back must not take it for rewritten.
func TestAnOldRemoteThatCouldNotBeReturnedToIsNotTakenForRewritten(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var at func(context.Context, string)
		noRetry := func(o *Options) { o.PushRetry = []time.Duration{} }
		f := stepped(t, st, &at, noRetry)
		in, h, old := f.partialSpace(t)
		next := filterBare(t)
		at = func(_ context.Context, step string) {
			if step != "connect:switched" {
				return
			}
			if err := os.Rename(old, old+".gone"); err != nil {
				t.Error(err)
			}
			away := "ALTER TABLE remotes RENAME TO remotes_away"
			if _, err := st.Q().Exec(ctx, away); err != nil {
				t.Error(err)
			}
		}
		_, err := f.m.Connect(ctx, h, fileTokenReq(next))
		at = nil
		if _, e := st.Q().Exec(ctx, "ALTER TABLE remotes_away RENAME TO remotes"); e != nil {
			t.Fatal(e)
		}
		if err == nil {
			t.Fatal("connected")
		}
		if msg := err.Error(); strings.Contains(msg, "fatal") || strings.Contains(msg, "does not appear") {
			t.Fatalf("the message holds what Git said: %q", msg)
		}
		before, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, h.Space, "After") // to the new remote, which the engine still follows
		if err := os.Rename(next, next+".gone"); err != nil {
			t.Fatal(err)
		}
		_ = h.Space.Pull(ctx, true) // a change of state, which is what is stored
		after, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent)
		if err != nil || after.LastGood != before.LastGood || after.State != before.State {
			t.Fatalf("the old remote's row was given the state of the new one: %+v, %v", after, err)
		}
		if err := os.Rename(old+".gone", old); err != nil {
			t.Fatal(err)
		}
		h.Release()
		if err := f.m.Close(); err != nil {
			t.Fatal(err)
		}
		f.m = f.open(noRetry)
		h2, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Release()
		if err := f.m.PullNow(ctx, in.ID); err != nil {
			t.Fatal(err)
		}
		if s, ok := h2.Space.Remote(); !ok || s.State != space.RemoteOK {
			t.Fatalf("%v %+v", ok, s)
		}
		mustWrite(t, h2.Space, "Later")
		if got := files(t, old); !slices.Contains(got, "Later.md") || !slices.Contains(got, "After.md") {
			t.Fatalf("the old remote holds %v", got)
		}
	})
}
