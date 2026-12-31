package spaces

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Milestone 3.5, part 3: the prefetch of what a person comes back to (docs/api.md,
// "Restoring when people come back"). Every test runs on SQLite and, when
// PETALBOOK_TEST_POSTGRES is set, on PostgreSQL.

// fakeEvicted adds a space of the test's user that the server holds as evicted
// (or archived): a row with a remote that is ok and no clone, last used usedAgo
// before now, whose restore fetches bytes. Nothing is on disk: a restore of it
// fails (the runner is down), which is all a test of the queue needs.
func (f *rm) fakeEvicted(id, tenant string, personal bool, usedAgo time.Duration, bytes int64, archived bool) {
	f.t.Helper()
	q := f.st.Q()
	now := f.clk.Now()
	owner := ""
	if personal {
		owner = f.user.ID
	}
	steps := []func() error{
		func() error {
			return store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, owner, "", store.AttachmentsGit, now)
		},
		func() error { return store.AddMember(ctx, q, id, f.user.ID, "owner", now) },
		func() error {
			return store.PutRemote(ctx, q, store.Remote{SpaceID: id, URL: "https://example.test/" + id + ".git", Branch: "main", CredType: "token", State: store.RemoteOK, Updated: now})
		},
		func() error { return store.SetSpaceSize(ctx, q, id, bytes, now) },
		func() error { return store.NoteCloneGone(ctx, q, id, now) },
		func() error { return store.SetSpaceCache(ctx, q, id, store.CacheEvicted) },
		func() error {
			_, err := q.Exec(ctx, `UPDATE spaces SET last_used = ?, tenant_id = ? WHERE id = ?`, now.Add(-usedAgo).UnixMilli(), tenant, id)
			return err
		},
	}
	if archived {
		steps = append(steps, func() error { return store.SetSpaceArchived(ctx, q, id, now) })
	}
	for _, s := range steps {
		if err := s(); err != nil {
			f.t.Fatal(err)
		}
	}
	// The manager read which spaces are evicted when it started: tell it of this one.
	if err := f.m.loadEvicted(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.m.ev.mu.Lock()
	f.m.ev.evicted[id] = true
	if archived {
		f.m.ev.archived[id] = now
	}
	f.m.ev.mu.Unlock()
	f.m.mu.Lock()
	f.m.dropListsLocked(f.user.ID)
	f.m.mu.Unlock()
}

func (f *rm) tenant(id string) {
	f.t.Helper()
	now := f.clk.Now()
	if err := f.st.CreateTenant(ctx, store.Tenant{ID: id, Slug: strings.ToLower(id), Name: id, Created: now, Updated: now}); err != nil {
		f.t.Fatal(err)
	}
	f.m.Storage() // binds the settings
}

// join makes the test's user a member of the tenant (after its spaces are added).
func (f *rm) join(id string) {
	f.t.Helper()
	if _, err := store.AddMembership(ctx, f.st.Q(), store.NewMembership{Tenant: id, User: f.user.ID, Role: "member", Via: store.ViaAdmin, Now: f.clk.Now()}); err != nil {
		f.t.Fatal(err)
	}
	f.m.mu.Lock()
	f.m.dropListsLocked(f.user.ID)
	f.m.mu.Unlock()
}

func (f *rm) setTenant(id, key string, v any) {
	f.t.Helper()
	if err := settings.Of(f.st).SetTenant(ctx, id, key, settings.Change{HasValue: true, Value: v}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *rm) queueIDs() []string {
	f.m.pf.mu.Lock()
	defer f.m.pf.mu.Unlock()
	var out []string
	for _, it := range f.m.pf.queue {
		out = append(out, it.id)
	}
	return out
}

func (f *rm) startedPrefetches() int {
	f.m.pf.mu.Lock()
	defer f.m.pf.mu.Unlock()
	return f.m.pf.started
}

func (f *rm) setBand(b Band) { f.m.pr.band.Store(int32(b)) }

const day = 24 * time.Hour

func TestPrefetchQueuesPersonalFavouritesRecentAndTwentyOfTheRestInThatOrder(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.r.setDown(true)
		f.setBand(BandHigh) // paused: the queue is what is looked at
		f.fakeEvicted("PFREST0000", store.DefaultTenantID, false, 99*day, 1, false)
		f.fakeEvicted("PFRECENT02", store.DefaultTenantID, false, 20*day, 1, false)
		f.fakeEvicted("PFFAV00001", store.DefaultTenantID, false, 300*day, 1, false)
		f.fakeEvicted("PFPERSONAL", store.DefaultTenantID, true, 200*day, 1, false)
		f.fakeEvicted("PFRECENT01", store.DefaultTenantID, false, 5*day, 1, false)
		for i := 1; i < 25; i++ {
			f.fakeEvicted(fmt.Sprintf("PFREST%04d", i), store.DefaultTenantID, false, time.Duration(100+i)*day, 1, i%2 == 0) // some archived
		}
		if _, err := st.Q().Exec(ctx, `INSERT INTO favorites(user_id, space_id, kind, target, position, created) VALUES (?, 'PFFAV00001', 'page', 'P1', 1, 1)`, f.user.ID); err != nil {
			t.Fatal(err)
		}
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		want := []string{"PFPERSONAL", "PFFAV00001", "PFRECENT01", "PFRECENT02", "PFREST0000"}
		for i := 1; i < 20; i++ { // the rest: the 20 most recently used
			want = append(want, fmt.Sprintf("PFREST%04d", i))
		}
		if got := f.queueIDs(); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("queued\n%v\nwant\n%v", got, want)
		}
		// Used in the last 30 days are not the "rest": a second person's cap is the rest only.
		if n := len(f.queueIDs()); n != 4+20 {
			t.Fatalf("%d queued", n)
		}
	})
}

func TestAVisitCountsOncePerSixHoursAndNothingIsQueuedTwice(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.r.setDown(true)
		f.setBand(BandHigh)
		f.fakeEvicted("PFONE00001", store.DefaultTenantID, false, 40*day, 1, false)
		f.fakeEvicted("PFTWO00001", store.DefaultTenantID, false, 41*day, 1, false)
		now := f.clk.Now()
		f.m.PrefetchFor(ctx, f.user.ID, &now)
		waitFor(t, func() bool { return len(f.queueIDs()) == 2 })
		// A visit within six hours is not counted: a space that came later is not queued.
		f.fakeEvicted("PFTHREE001", store.DefaultTenantID, false, 42*day, 1, false)
		f.idle(5*time.Hour + 59*time.Minute)
		f.m.PrefetchFor(ctx, f.user.ID, &now)
		time.Sleep(150 * time.Millisecond)
		if got := f.queueIDs(); len(got) != 2 {
			t.Fatalf("a visit 5h59 after the last was counted: %v", got)
		}
		// Six hours: counted, and what is queued already is not queued again.
		f.idle(2 * time.Minute)
		f.m.PrefetchFor(ctx, f.user.ID, &now)
		waitFor(t, func() bool { return len(f.queueIDs()) == 3 })
		seen := map[string]bool{}
		for _, id := range f.queueIDs() {
			if seen[id] {
				t.Fatalf("%s queued twice: %v", id, f.queueIDs())
			}
			seen[id] = true
		}
		// And when the queue is served, a second visit of another person who reaches the same spaces queues nothing new.
		other := addUser(t, st, "U2", "other")
		if err := store.AddMember(ctx, st.Q(), "PFONE00001", other.ID, "viewer", now); err != nil {
			t.Fatal(err)
		}
		f.m.queuePrefetch(ctx, other.ID, now)
		if got := f.queueIDs(); len(got) != 3 {
			t.Fatalf("a space in the queue was queued by another person: %v", got)
		}
	})
}

// openingBlocked starts Open of the space in the background with every fetch held
// (the fetch is entered once it returns), and returns what releases it and
// reports its end.
func (f *rm) holdFetches() (release func(), entered chan struct{}) {
	f.r.mu.Lock()
	f.r.hold = make(chan struct{})
	f.r.entered = make(chan struct{}, 32)
	hold, ent := f.r.hold, f.r.entered
	f.r.mu.Unlock()
	return func() { close(hold) }, ent
}

func TestARestoreAPersonWaitsForGoesBeforeAPrefetchAndNeverQueuesBehindOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.RestoreWait = 20 * time.Second })
		u := f.evictedFor("User", 40, seededRemote(t))
		p1 := f.evictedFor("P1", 40, seededRemote(t))
		p2 := f.evictedFor("P2", 41, seededRemote(t))
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		// The space the person opens is not one of the queued: take it out.
		f.m.pf.mu.Lock()
		kept := f.m.pf.queue[:0]
		for _, it := range f.m.pf.queue {
			if it.id == u.ID {
				delete(f.m.pf.queued, it.id)
				continue
			}
			kept = append(kept, it)
		}
		f.m.pf.queue = kept
		f.m.pf.mu.Unlock()
		if got := f.queueIDs(); len(got) != 2 {
			t.Fatalf("queue %v", got)
		}
		release, entered := f.holdFetches()
		opened := make(chan error, 1)
		go func() {
			h, err := f.m.Open(ctx, f.user, u.ID)
			if err == nil {
				h.Release()
			}
			opened <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the person's restore did not start")
		}
		// While it runs the prefetch does not start, however often it is asked to.
		f.m.pumpPrefetch()
		f.m.pumpPrefetch()
		time.Sleep(100 * time.Millisecond)
		if q, r := f.m.PrefetchQueued(); q != 2 || r != 0 || f.startedPrefetches() != 0 {
			t.Fatalf("a prefetch started with a person waiting: queued %d running %d started %d", q, r, f.startedPrefetches())
		}
		release()
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
		// The turn is free: the prefetch goes on by itself and restores both.
		waitFor(t, func() bool {
			return cacheOf(t, st, p1.ID) != store.CacheEvicted && cacheOf(t, st, p2.ID) != store.CacheEvicted
		})
		if f.startedPrefetches() != 2 {
			t.Fatalf("started %d", f.startedPrefetches())
		}
	})
}

func TestAPersonsRestoreDoesNotWaitForTurnsThePrefetchHolds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.RestoreWait = 20 * time.Second })
		u := f.evictedFor("User", 40, seededRemote(t))
		f.evictedFor("P1", 40, seededRemote(t))
		f.evictedFor("P2", 41, seededRemote(t))
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		f.m.pf.mu.Lock()
		kept := f.m.pf.queue[:0]
		for _, it := range f.m.pf.queue {
			if it.id == u.ID {
				delete(f.m.pf.queued, it.id)
				continue
			}
			kept = append(kept, it)
		}
		f.m.pf.queue = kept
		f.m.pf.mu.Unlock()
		release, entered := f.holdFetches()
		f.m.pumpPrefetch()
		for i := 0; i < 2; i++ {
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the prefetches did not start")
			}
		}
		// Both prefetches are in their fetch; the person opens a third space.
		go func() {
			if h, err := f.m.Open(ctx, f.user, u.ID); err == nil {
				h.Release()
			}
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the person's restore waited behind the prefetches")
		}
		release()
		waitFor(t, func() bool { q, r := f.m.PrefetchQueued(); return q == 0 && r == 0 })
	})
}

func TestPrefetchRunsAtMostConcurrencyAtOnceServerWide(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		setting any // nil: the default, 2
		max     int
	}{{nil, 2}, {int64(1), 1}} {
		t.Run(fmt.Sprint(c.max), func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := remoteManager(t, st)
				if c.setting != nil {
					if err := putSetting(f.m, settings.StorageAdvPrefetchConcurrency, c.setting); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < 3; i++ {
					f.evictedFor(fmt.Sprintf("S%d", i), 40+i, seededRemote(t))
				}
				f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
				if n := len(f.queueIDs()); n != 3 {
					t.Fatalf("queued %d", n)
				}
				release, entered := f.holdFetches()
				f.m.pumpPrefetch()
				for i := 0; i < c.max; i++ {
					select {
					case <-entered:
					case <-time.After(10 * time.Second):
						t.Fatal("a prefetch did not start")
					}
				}
				time.Sleep(200 * time.Millisecond)
				if q, r := f.m.PrefetchQueued(); r != c.max || q != 3-c.max {
					t.Fatalf("queued %d running %d, want running %d", q, r, c.max)
				}
				release()
				waitFor(t, func() bool { q, r := f.m.PrefetchQueued(); return q == 0 && r == 0 })
				f.r.mu.Lock()
				most := f.r.max
				f.r.mu.Unlock()
				if most > c.max {
					t.Fatalf("%d fetches at once, at most %d", most, c.max)
				}
				if f.startedPrefetches() != 3 {
					t.Fatalf("started %d", f.startedPrefetches())
				}
			})
		})
	}
}

func TestPrefetchPausesFromTheHighBandAndResumesBelow(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.r.setDown(true)
		f.fakeEvicted("PFONE00001", store.DefaultTenantID, false, 40*day, 1, false)
		f.fakeEvicted("PFTWO00001", store.DefaultTenantID, false, 41*day, 1, false)
		f.setBand(BandHigh)
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		for _, b := range []Band{BandHigh, BandCritical} {
			f.setBand(b)
			f.m.pumpPrefetch()
			if f.startedPrefetches() != 0 || len(f.queueIDs()) != 2 {
				t.Fatalf("the %s band started a prefetch or lost the queue", b)
			}
		}
		f.setBand(BandElevated)
		f.m.pumpPrefetch()
		waitFor(t, func() bool { return f.startedPrefetches() == 2 })
		// And a round of the controller is what notices the pause is over.
		f.fakeEvicted("PFTHREE001", store.DefaultTenantID, false, 42*day, 1, false)
		f.setBand(BandHigh)
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		waitFor(t, func() bool { q, r := f.m.PrefetchQueued(); return q == 1 && r == 0 })
		f.setBand(BandNormal)
		f.m.pumpPrefetch()
		waitFor(t, func() bool { return f.startedPrefetches() == 3 })
	})
}

func TestPrefetchLeavesTheEmergencyReserveAlone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		f.r.setDown(true)
		if err := putSetting(f.m, settings.StorageAdvReserveBytes, int64(100<<20)); err != nil {
			t.Fatal(err)
		}
		// The server holds 800 MiB of a 1 GiB budget with a reserve of 100 MiB: 124 MiB are free for a background job.
		in, h := f.space("Holder")
		h.Release()
		holding(t, f, in.ID, 800<<20, 0)
		f.fakeEvicted("PFSMALL001", store.DefaultTenantID, false, 40*day, 10<<20, false)
		f.fakeEvicted("PFBIG000001", store.DefaultTenantID, false, 41*day, 200<<20, false)
		if err := f.m.MeasurePressure(ctx); err != nil {
			t.Fatal(err)
		}
		if !f.m.BackgroundMayAdd(10<<20) || f.m.BackgroundMayAdd(200<<20) {
			t.Fatal("the reserve is not what the test thinks")
		}
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		if n := len(f.queueIDs()); n != 2 {
			t.Fatalf("queued %d", n)
		}
		f.m.pumpPrefetch()
		waitFor(t, func() bool { q, r := f.m.PrefetchQueued(); return q == 0 && r == 0 })
		if got := f.startedPrefetches(); got != 1 {
			t.Fatalf("%d prefetches started: the one that would use the reserve must not", got)
		}
		// The one that did not fit is out of the queue (the next visit queues it again).
		if f.m.pf.queued["PFBIG000001"] {
			t.Fatal("it stayed marked as queued")
		}
	})
}

func TestPrefetchHonoursTheSwitchAndTheActiveDaysOfTheSiteAndOfEachTenant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.r.setDown(true)
		f.setBand(BandHigh)
		for _, id := range []string{"TENOFF0001", "TENFEW0001", "TENALL0001"} {
			f.tenant(id)
		}
		f.fakeEvicted("PFOFF00001", "TENOFF0001", false, 40*day, 1, false)
		f.fakeEvicted("PFFEW00001", "TENFEW0001", false, 40*day, 1, false)
		f.fakeEvicted("PFALL00001", "TENALL0001", false, 40*day, 1, false)
		for _, id := range []string{"TENOFF0001", "TENFEW0001", "TENALL0001"} {
			f.join(id)
		}
		f.setTenant("TENOFF0001", settings.StoragePrefetchEnabled, false)
		f.setTenant("TENFEW0001", settings.StoragePrefetchActiveDays, int64(30))
		now := f.clk.Now()
		queue := func(prior time.Time) string {
			f.m.pf.mu.Lock()
			f.m.pf.queue, f.m.pf.queued = nil, nil
			f.m.pf.mu.Unlock()
			f.m.queuePrefetch(ctx, f.user.ID, prior)
			return strings.Join(f.queueIDs(), " ")
		}
		// A tenant that turned it off: its spaces are not prefetched. One that limited it to people
		// active in 30 days: only for them.
		if got := queue(now.Add(-10 * day)); !strings.Contains(got, "PFFEW00001") || !strings.Contains(got, "PFALL00001") || strings.Contains(got, "PFOFF00001") {
			t.Fatalf("active 10 days ago: %q", got)
		}
		if got := queue(now.Add(-60 * day)); got != "PFALL00001" {
			t.Fatalf("active 60 days ago: %q", got)
		}
		if got := queue(time.Time{}); got != "PFALL00001" {
			t.Fatalf("never active: %q", got)
		}
		// The site's own limit holds for every tenant that has none of its own.
		if err := putSetting(f.m, settings.StorageAdvPrefetchActiveDays, int64(90)); err != nil {
			t.Fatal(err)
		}
		if got := queue(now.Add(-60 * day)); got != "PFALL00001" {
			t.Fatalf("site 90, tenant 30, 60 days: %q", got)
		}
		if got := queue(now.Add(-100 * day)); got != "" {
			t.Fatalf("site 90, 100 days: %q", got)
		}
		// Off at the site: nothing is queued for anyone, and nobody is counted as having visited.
		if err := putSetting(f.m, settings.StorageAdvPrefetchEnabled, false); err != nil {
			t.Fatal(err)
		}
		f.m.PrefetchFor(ctx, f.user.ID, &now)
		time.Sleep(150 * time.Millisecond)
		f.m.pf.mu.Lock()
		seen := len(f.m.pf.seen)
		f.m.pf.mu.Unlock()
		if len(f.queueIDs()) != 0 || seen != 0 {
			t.Fatalf("the switch is off: %v, %d visits", f.queueIDs(), seen)
		}
		if err := putSetting(f.m, settings.StorageAdvPrefetchEnabled, true); err != nil {
			t.Fatal(err)
		}
		f.m.PrefetchFor(ctx, f.user.ID, &now)
		waitFor(t, func() bool { return len(f.queueIDs()) > 0 })
	})
}

func TestAPrefetchedSpaceIsNotUsedForTheEvictionButProtectedForProtectHours(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in := f.evictedFor("Cold", 40, seededRemote(t))
		var before int64
		if err := st.Q().QueryRow(ctx, `SELECT last_used FROM spaces WHERE id = ?`, in.ID).Scan(&before); err != nil {
			t.Fatal(err)
		}
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		f.m.pumpPrefetch()
		waitFor(t, func() bool {
			_, r := f.m.PrefetchQueued()
			return cacheOf(t, st, in.ID) != store.CacheEvicted && r == 0
		})
		var after, restored int64
		if err := st.Q().QueryRow(ctx, `SELECT last_used, restored_at FROM spaces WHERE id = ?`, in.ID).Scan(&after, &restored); err != nil {
			t.Fatal(err)
		}
		if after != before || restored == 0 {
			t.Fatalf("a prefetch is not a use: last_used %d -> %d, restored_at %d", before, after, restored)
		}
		// Protected for protectHours (24) as any restore is, and idle as before after that.
		f.idle(time.Hour)
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, in.ID) == store.CacheEvicted {
			t.Fatal("taken back inside the protection")
		}
		f.idle(25 * time.Hour)
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, in.ID) != store.CacheEvicted {
			t.Fatal("a prefetched space that nobody opened was not taken back after the protection")
		}
	})
}

func TestADisabledOrGoneSpaceIsNotPrefetchedAndAFailedPrefetchLeavesTheQueue(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.r.setDown(true)
		f.fakeEvicted("PFDOWN0001", store.DefaultTenantID, false, 40*day, 1, false)
		f.fakeEvicted("PFOFF00001", store.DefaultTenantID, false, 41*day, 1, false)
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET remote_state = 'offline' WHERE id = 'PFOFF00001'`); err != nil {
			t.Fatal(err)
		}
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		if got := f.queueIDs(); len(got) != 1 || got[0] != "PFDOWN0001" {
			t.Fatalf("a space whose remote is not ok is queued: %v", got)
		}
		f.m.pumpPrefetch()
		waitFor(t, func() bool { q, r := f.m.PrefetchQueued(); return q == 0 && r == 0 })
		if f.m.pf.queued["PFDOWN0001"] {
			t.Fatal("a failed prefetch stays queued")
		}
	})
}
