package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// noTotal is a tenant with no limit to its spaces.
const noTotal = -1

func limitsOf(person, tenant int64) func(ctxT, store.User, string) (SpaceLimits, error) {
	l := SpaceLimits{Person: person}
	if tenant != noTotal {
		l.Tenant = &tenant
	}
	return func(ctxT, store.User, string) (SpaceLimits, error) { return l, nil }
}

// A tenant whose total is 0 may have no space: 0 is a limit like any other
// number, and only no value is no limit.
func TestATotalOfZeroAllowsNoSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u := addUser(t, st, "U1", "one")
		m.SetQuota(limitsOf(0, 0), nil)
		_, err := m.Create(ctx, u.ID, "A")
		var qe *QuotaError
		if !errors.As(err, &qe) || qe.Quota != "spaces" || qe.Limit != 0 || qe.Used != 0 || !qe.Tenant {
			t.Fatalf("%v", err)
		}
		m.SetQuota(limitsOf(0, noTotal), nil)
		if _, err := m.Create(ctx, u.ID, "A"); err != nil {
			t.Fatal(err)
		}
	})
}

// What a move would add is refused by a total of 0, whichever of the three it is.
func TestATotalOfZeroHasNoRoom(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		set := settings.Of(st)
		for key, name := range map[string]string{settings.QuotaSpaces: "spaces", settings.QuotaBytes: "bytes", settings.QuotaPages: "pages"} {
			if q := m.TenantRoom(ctx, store.DefaultTenantID, 1, 1, 1); q != nil {
				t.Fatalf("with no limit: %v", q)
			}
			if _, err := set.SetSite(ctx, key, settings.Change{HasValue: true, Value: int64(0)}); err != nil {
				t.Fatal(err)
			}
			if q := m.TenantRoom(ctx, store.DefaultTenantID, 1, 1, 1); q == nil || q.Quota != name || q.Limit != 0 {
				t.Fatalf("%s: %v", name, q)
			}
			if _, err := set.SetSite(ctx, key, settings.Change{HasValue: true, Value: nil}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// The number of spaces is the one quota that is refused: a person's, then a
// tenant's, with what ran out; a deleted space gives the room back.
func TestTheNumberOfSpacesIsRefusedAtThePersonsAndTheTenantsLimit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		m.SetQuota(limitsOf(2, 3), nil)
		one := addUser(t, st, "U1", "one")
		two := addUser(t, st, "U2", "two")
		a, err := m.Create(ctx, one.ID, "A")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Create(ctx, one.ID, "B"); err != nil {
			t.Fatal(err)
		}
		_, err = m.Create(ctx, one.ID, "C")
		var qe *QuotaError
		if !errors.Is(err, ErrLimit) || !errors.As(err, &qe) || qe.Quota != "spaces" || qe.Limit != 2 || qe.Used != 2 || qe.Tenant {
			t.Fatalf("%v", err)
		}
		// The tenant's total: one made it three, so the next of anyone is refused.
		if _, err := m.Create(ctx, two.ID, "D"); err != nil {
			t.Fatal(err)
		}
		_, err = m.Create(ctx, two.ID, "E")
		if !errors.As(err, &qe) || qe.Limit != 3 || qe.Used != 3 || !qe.Tenant {
			t.Fatalf("%v", err)
		}
		// A refused creation left nothing behind.
		if rows, _, _ := store.ListAllSpaces(ctx, st.Q(), store.AllTenants(), store.SpaceFilter{}); len(rows) != 3 {
			t.Fatalf("%d spaces", len(rows))
		}
		if _, err := m.RecycleSpace(ctx, store.AllTenants(), a.ID, RecycleOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Create(ctx, one.ID, "F"); err != nil {
			t.Fatalf("the room was not given back: %v", err)
		}
		// No limit: 0 for a person, no value for the tenant.
		m.SetQuota(limitsOf(0, noTotal), nil)
		for i := 0; i < 4; i++ {
			if _, err := m.Create(ctx, one.ID, "G"+strconv.Itoa(i)); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Racing creations cannot pass the limit between them.
func TestRacingCreationsCannotPassTheLimit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		m.SetQuota(limitsOf(3, noTotal), nil)
		u := addUser(t, st, "U1", "one")
		var wg sync.WaitGroup
		var mu sync.Mutex
		made, refused := 0, 0
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := m.Create(ctx, u.ID, "S"+strconv.Itoa(i))
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					made++
				} else if errors.Is(err, ErrLimit) {
					refused++
				} else {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if made != 3 || refused != 5 {
			t.Fatalf("made %d, refused %d", made, refused)
		}
		if n, err := st.RecountUsage(ctx); err != nil || n != 0 {
			t.Fatalf("recount corrected %d rows: %v", n, err)
		}
	})
}

func makePages(t *testing.T, m *Manager, owner store.User, id string, n int) {
	t.Helper()
	h, err := m.Open(ctx, owner, id)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	for i := 0; i < n; i++ {
		if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Page " + strconv.Itoa(i)}}, Body: "text of the page\n"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Space.Flush(); err != nil {
		t.Fatal(err)
	}
}

// A measurement stores the bytes and the page count and adds them to the owner
// and the tenant; the hook is told whom it reached. The pages come from the open
// space, or from the index file when the space is closed, and a space whose
// index is gone keeps the count it had.
func TestAMeasurementCountsBytesAndPagesAndTellsTheHook(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		var mu sync.Mutex
		var events []UsageEvent
		m.SetQuota(nil, func(_ ctxT, ev UsageEvent) { mu.Lock(); events = append(events, ev); mu.Unlock() })
		owner := addUser(t, st, "U1", "owner")
		info, err := m.Create(ctx, owner.ID, "Team")
		if err != nil {
			t.Fatal(err)
		}
		makePages(t, m, owner, info.ID, 3)
		n, _, err := m.Resize(ctx, store.AllTenants(), info.ID)
		if err != nil || n == 0 {
			t.Fatalf("%d %v", n, err)
		}
		u, _ := store.GetUsage(ctx, st.Q(), store.UsageUser, owner.ID)
		tn, _ := store.GetUsage(ctx, st.Q(), store.UsageTenant, store.DefaultTenantID)
		if u.Spaces < 1 || u.Bytes != n || u.Pages != 3 || tn.Bytes != n || tn.Pages != 3 {
			t.Fatalf("%+v %+v (%d bytes)", u, tn, n)
		}
		mu.Lock()
		// One event for the new space (its owner and tenant), one for the measurement.
		if len(events) != 2 || events[0].Everyone || len(events[0].Touched) != 1 || events[0].Touched[0] != (store.Touched{UserID: owner.ID, TenantID: store.DefaultTenantID}) ||
			events[1].Everyone || len(events[1].Touched) != 1 || events[1].Touched[0].UserID != owner.ID {
			t.Fatalf("%+v", events)
		}
		mu.Unlock()

		// The space is closed and the pages are counted from its index file.
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		m2, err := NewAccounts(Options{Store: st, DataDir: m.opt.DataDir, Committer: "Svc <svc@example.test>", CloseWait: 200 * time.Millisecond, CommitIdle: time.Hour, CommitMax: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer m2.Close()
		if _, ok := m2.open[info.ID]; ok {
			t.Fatal("the space is open")
		}
		if c, ok := m2.pageCount(ctx, info.ID); !ok || c != 3 {
			t.Fatalf("closed space: %d %v", c, ok)
		}
		if _, _, err := m2.Resize(ctx, store.AllTenants(), info.ID); err != nil {
			t.Fatal(err)
		}
		if _, ok := m2.open[info.ID]; ok {
			t.Fatal("measuring opened the space")
		}
		usageHas(t, st, owner.ID, -1, 3)
		// No index (a cache that was cleared): the bytes are measured, the pages stay.
		_, state := m2.paths(info.ID)
		if err := os.RemoveAll(filepath.Join(state, "index.db")); err != nil {
			t.Fatal(err)
		}
		if _, ok := m2.pageCount(ctx, info.ID); ok {
			t.Fatal("a space without an index has a page count")
		}
		if _, _, err := m2.Resize(ctx, store.AllTenants(), info.ID); err != nil {
			t.Fatal(err)
		}
		usageHas(t, st, owner.ID, -1, 3)
	})
}

func usageHas(t *testing.T, st *store.Store, user string, bytes, pages int64) {
	t.Helper()
	u, err := store.GetUsage(ctx, st.Q(), store.UsageUser, user)
	if err != nil {
		t.Fatal(err)
	}
	if bytes >= 0 && u.Bytes != bytes || u.Pages != pages {
		t.Fatalf("%+v, want bytes %d pages %d", u, bytes, pages)
	}
}

// The background pass puts a drifted row right by itself: once when it starts (a
// crash may have left a difference) and then every RecountEvery, and tells the
// hook that everyone's usage was looked at. A re-measure corrects a space's own
// numbers the same way.
func TestTheBackgroundRecountCorrectsDriftAndTellsTheHook(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		needGit(t)
		dir, err := os.MkdirTemp("", "petalbook-spaces-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		m, err := NewAccounts(Options{Store: st, DataDir: filepath.Join(dir, "data"), Committer: "Svc <svc@example.test>", CloseWait: 200 * time.Millisecond,
			CommitIdle: time.Hour, CommitMax: time.Hour, SizeEvery: time.Hour, RecountEvery: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		owner := addUser(t, st, "U1", "owner")
		if _, err := m.Create(ctx, owner.ID, "Team"); err != nil {
			t.Fatal(err)
		}
		// A crash left the person's row wrong.
		if _, err := st.Q().Exec(ctx, `UPDATE usage SET spaces = 9, bytes = 12345 WHERE kind = 'user' AND id = 'U1'`); err != nil {
			t.Fatal(err)
		}
		everyone := make(chan struct{}, 100)
		m.SetQuota(nil, func(_ ctxT, ev UsageEvent) {
			if ev.Everyone {
				select {
				case everyone <- struct{}{}:
				default:
				}
			}
		})
		bg, stop := ctxWithCancel()
		done := make(chan struct{})
		go func() { defer close(done); m.Run(bg) }()
		deadline := time.After(10 * time.Second)
		for {
			u, _ := store.GetUsage(ctx, st.Q(), store.UsageUser, "U1")
			if u.Spaces == 1 && u.Bytes == 0 {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("the recount did not correct %+v", u)
			case <-time.After(10 * time.Millisecond):
			}
		}
		select {
		case <-everyone:
		case <-time.After(10 * time.Second):
			t.Fatal("the hook was not told that everyone's usage was recounted")
		}
		stop()
		<-done
	})
}

type ctxT = context.Context

func ctxWithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// What one measuring turn costs for a space of 20,000 pages: the walk of its
// files, the page count from the open space and from the index file of a closed
// one. It prints the timings (the design notes quote them): set PETALBOOK_PERF=1.
func TestMeasuringCostsOfALargeSpace(t *testing.T) {
	if os.Getenv("PETALBOOK_PERF") == "" {
		t.Skip("set PETALBOOK_PERF=1 to measure")
	}
	const pages = 20000
	st := storetest.Open(t, "sqlite")
	m := testManager(t, st)
	owner := addUser(t, st, "U1", "owner")
	info, err := m.Create(ctx, owner.ID, "Big")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := m.paths(info.ID)
	for i := 0; i < pages; i++ {
		dir := filepath.Join(root, "notes", strconv.Itoa(i/200))
		if i%200 == 0 {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		body := "---\nid: " + page.NewID(time.Now().Add(time.Duration(i)*time.Millisecond)) + "\ntitle: Page " + strconv.Itoa(i) + "\ncreated: 2026-11-23\n---\ntext of the page " + strconv.Itoa(i) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "p"+strconv.Itoa(i)+".md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Close it and open it again so that the index reads the files.
	if err := m.evict(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	h, err := m.Open(ctx, owner, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	t.Logf("PERF indexing %d pages when the space is opened%s%v", pages, "                    ", time.Since(start).Round(time.Millisecond))
	if err := m.evict(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	c, ok := m.pageCount(ctx, info.ID)
	t.Logf("PERF page count of a closed space, from its index file (%d, %v)%s%v", c, ok, "          ", time.Since(start).Round(time.Microsecond))
	start = time.Now()
	n, _, err := m.Resize(ctx, store.AllTenants(), info.ID)
	t.Logf("PERF a whole measuring turn of the closed space (%d bytes)%s%v", n, "                ", time.Since(start).Round(time.Millisecond))
	if err != nil || c < pages-100 { // a few generated ids collide
		t.Fatal(err, c)
	}
	h, err = m.Open(ctx, owner, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	start = time.Now()
	c, ok = m.pageCount(ctx, info.ID)
	t.Logf("PERF page count of an open space (%d, %v)%s%v", c, ok, "                              ", time.Since(start).Round(time.Microsecond))
}

// The bytes of a space are what the server keeps for it: its directory, its
// attachment repository and its bucket objects, and the attachments' part (the
// space's attachment folder, the repository and the objects) is stored apart,
// in the space and in the rows it counts in.
func TestAMeasurementKeepsTheAttachmentsPartApart(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		owner := addUser(t, st, "U1", "owner")
		info, err := m.Create(ctx, owner.ID, "Team")
		if err != nil {
			t.Fatal(err)
		}
		root, _ := m.paths(info.ID)
		write := func(path string, n int) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		_, _, err = m.Resize(ctx, store.AllTenants(), info.ID)
		if err != nil {
			t.Fatal(err)
		}
		base, _ := store.GetUserUsage(ctx, st.Q(), store.DefaultTenantID, owner.ID)
		if base.Assets != 0 {
			t.Fatalf("a space with no attachments has %d bytes of them", base.Assets)
		}
		write(filepath.Join(root, "assets", "ab", "pic.png"), 1000)
		write(filepath.Join(m.assetsDir(info.ID), "meta.json"), 300)
		write(filepath.Join(root, "notes.txt"), 50)
		n, _, err := m.Resize(ctx, store.AllTenants(), info.ID)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := store.GetUserUsage(ctx, st.Q(), store.DefaultTenantID, owner.ID)
		if u.Assets != 1300 || u.Bytes != n || u.Bytes < base.Bytes+1350 {
			t.Fatalf("assets %d, bytes %d (measured %d, before %d)", u.Assets, u.Bytes, n, base.Bytes)
		}
		tn, _ := store.GetUsage(ctx, st.Q(), store.UsageTenant, store.DefaultTenantID)
		if tn.Assets != 1300 {
			t.Fatalf("tenant assets %d", tn.Assets)
		}
	})
}

// A draft is committed by the sweeper only where its person may write: not into
// a space that is read only over a quota. The draft is kept, and goes in once the
// space is not read only.
func TestTheSweeperMayNotWriteIntoAReadOnlySpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		owner := addUser(t, st, "U1", "owner")
		info, err := m.Create(ctx, owner.ID, "Team")
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := m.MayWrite(ctx, owner.ID, info.ID, ""); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		var over *ReadOnly
		m.SetReadOnly(ReadOnlyHooks{OfSpace: func(id, tenant string) *ReadOnly {
			if id == info.ID && tenant == store.DefaultTenantID {
				return over
			}
			return nil
		}})
		over = &ReadOnly{Quota: "bytes", Scope: "person", Limit: 1, Used: 2}
		if ok, err := m.MayWrite(ctx, owner.ID, info.ID, ""); err != nil || ok {
			t.Fatalf("a read only space is written into by the sweeper: %v %v", ok, err)
		}
		over = nil
		if ok, err := m.MayWrite(ctx, owner.ID, info.ID, ""); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
	})
}
