package spaces

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Milestone 3.5, the archive: an archived space keeps its row and its small
// metadata, its clone and its index are gone, and anything that opens it
// restores it. Every test runs on SQLite and, when PETALBOOK_TEST_POSTGRES is
// set, on PostgreSQL.

// indexOf is where the index of a space is.
func (f *rm) indexOf(id string) string {
	_, state := f.m.paths(id)
	return filepath.Join(state, "index.db")
}

// archivable is an evicted space (an administrator evicted it) with a stored
// size, ready to be archived. minArchiveBytes is 0 so that a small test space counts.
func (f *rm) archivable(remote string) Info {
	f.t.Helper()
	if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
		f.t.Fatal(err)
	}
	in, root := f.evictable(remote)
	_ = root
	if _, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID); err != nil {
		f.t.Fatal(err)
	}
	return in
}

func TestAnArchiveAndItsRestoreKeepTheRecordsAndTheText(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 3)
		in := f.archivable(remote)
		// A favourite, and the member the space has.
		if _, err := st.Q().Exec(ctx, `INSERT INTO favorites(user_id, space_id, kind, target, position, created) VALUES (?, ?, 'page', 'ETHR000001', 1, 1)`, f.user.ID, in.ID); err != nil {
			t.Fatal(err)
		}
		freed, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		if freed <= 0 {
			t.Fatalf("an archive of a space with a clone freed %d bytes", freed)
		}
		if exists(f.root(in.ID)) || exists(f.indexOf(in.ID)) {
			t.Fatal("the clone or the index is still there")
		}
		sp, err := store.GetSpaceStorage(ctx, st.Q(), in.ID)
		if err != nil || sp.Cache != store.CacheArchived || sp.ArchivedAt.IsZero() || sp.IndexBytes != 0 || sp.RestoreBytes <= 0 {
			t.Fatalf("the row of an archived space: %+v %v", sp, err)
		}
		// What is not the text stays: the row, its name, its member, the favourite.
		list, err := f.m.List(ctx, f.user.ID)
		if err != nil || len(list) != 1 || list[0].Name != "Notes" || list[0].Cache != "archived" || list[0].ArchivedAt.IsZero() {
			t.Fatalf("the list of an archived space: %+v %v", list, err)
		}
		var favs int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM favorites WHERE space_id = ?`, in.ID).Scan(&favs); err != nil || favs != 1 {
			t.Fatalf("favourites: %d %v", favs, err)
		}
		// The archive is audited, for the space's tenant, by the person.
		rows := auditRows(t, st, "space_archived")
		if len(rows) != 1 || rows[0]["space"] != in.ID || rows[0]["by"] != f.user.ID || rows[0]["bytes"] != float64(freed) {
			t.Fatalf("audit rows: %v", rows)
		}
		// Opening it restores it: the pages read again, the index is built again.
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if got, err := h.Space.Get("SNAP000001"); err != nil || got.Body != "version 3\n" {
			t.Fatalf("%v %v", got, err)
		}
		if res, err := h.Space.List(index.Query{Text: "version"}); err != nil || len(res.Items) != 1 {
			t.Fatalf("the index was not built again: %v %v", res, err)
		}
		if c := cacheOf(t, st, in.ID); c != store.CachePartial && c != store.CacheFull {
			t.Fatalf("cache %q after the restore", c)
		}
		sp, _ = store.GetSpaceStorage(ctx, st.Q(), in.ID)
		if !sp.ArchivedAt.IsZero() || sp.RestoredAt.IsZero() {
			t.Fatalf("archived at %v, restored at %v", sp.ArchivedAt, sp.RestoredAt)
		}
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM favorites WHERE space_id = ?`, in.ID).Scan(&favs); err != nil || favs != 1 {
			t.Fatalf("favourites after the restore: %d %v", favs, err)
		}
		// The restore is audited as the person who opened the space.
		un := auditRows(t, st, "space_unarchived")
		if len(un) != 1 || un[0]["space"] != in.ID || un[0]["by"] != f.user.ID {
			t.Fatalf("audit rows of the restore: %v", un)
		}
	})
}

func TestALocalSpaceIsNeverArchived(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Mine")
		h.Release()
		f.idle(400 * 24 * time.Hour)
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); !errors.Is(err, ErrArchiveNeedsRemote) {
			t.Fatalf("a local space: %v", err)
		}
		if _, err := f.m.Archive(ctx, "NOSUCHSPACE", ArchiveOptions{By: f.user.ID}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a space that is not there: %v", err)
		}
	})
}

func TestNothingIsArchivedThatTheEvictionChecksRefuse(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		prepare func(t *testing.T, st *store.Store, f *rm, in Info, root string)
		why     string
	}{
		{"a commit that is not on the remote", func(t *testing.T, st *store.Store, f *rm, in Info, root string) {
			os.WriteFile(filepath.Join(root, "Mine.md"), []byte(pageFile("MYNE000001", "Mine", "m\n")), 0o644)
			runGit(t, root, "add", "-A")
			runGit(t, root, "commit", "-qm", "only here")
		}, "not on the remote"},
		{"a change not committed", func(t *testing.T, st *store.Store, f *rm, in Info, root string) {
			os.WriteFile(filepath.Join(root, "Other.md"), []byte(pageFile("ETHR000001", "Other", "changed\n")), 0o644)
		}, "not committed"},
		{"a commit set aside", func(t *testing.T, st *store.Store, f *rm, in Info, root string) {
			runGit(t, root, "update-ref", "refs/petalbook/unpushed/20260101-000000", runGit(t, root, "rev-parse", "HEAD"))
		}, "set aside"},
		{"a remote that is not ok", func(t *testing.T, st *store.Store, f *rm, in Info, root string) {
			if err := store.UpdateRemoteStatus(ctx, st.Q(), in.ID, store.RoleContent, store.RemoteStatus{State: store.RemoteError, ErrorKind: "auth", LastError: "refused"}, f.clk.Now()); err != nil {
				t.Fatal(err)
			}
		}, "remote repository is error"},
		{"a draft", func(t *testing.T, st *store.Store, f *rm, in Info, root string) {
			if _, err := st.Q().Exec(ctx, `INSERT INTO drafts(space_id, page_id, user_id, base_rev, meta, body, created, updated, held, due) VALUES (?, 'ETHR000001', ?, 'x', '{}', 'typing', 1, 1, 0, 1)`, in.ID, f.user.ID); err != nil {
				t.Fatal(err)
			}
		}, "draft"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := remoteManager(t, st)
				remote := filterBare(t)
				seedRemote(t, remote, 2)
				in, root := f.evictable(remote)
				c.prepare(t, st, f, in, root)
				_, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID})
				mustBusy(t, err, root, c.why)
				if cs := cacheOf(t, st, in.ID); cs == store.CacheArchived || cs == store.CacheArchiving {
					t.Fatalf("marked %q", cs)
				}
				if !exists(f.indexOf(in.ID)) {
					t.Fatal("the index of a space that was refused is gone")
				}
			})
		})
	}
}

func TestAnArchivedSpaceIsBusyForNothingAndAPinnedOrKeptOneIsRefused(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		in := f.archivable(remote)
		if err := f.m.SetKept(ctx, in.ID, true); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: ByController}); !errors.Is(err, ErrNotEvictable) || !exists(f.root(in.ID)) {
			t.Fatalf("a kept space: %v", err)
		}
		if err := f.m.SetKept(ctx, in.ID, false); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); !errors.Is(err, ErrNotEvictable) {
			t.Fatalf("a space that is archived already: %v", err)
		}
		if err := f.m.SetKept(ctx, "NOSUCHSPACE", true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

// stalled makes a restore wait at a step until the test lets it go.
type stalled struct {
	mu    sync.Mutex
	step  string
	reach chan struct{}
	go_   chan struct{}
}

func newStalled() *stalled { return &stalled{reach: make(chan struct{}, 1), go_: make(chan struct{})} }

func (s *stalled) hook(step string) error {
	s.mu.Lock()
	at := s.step
	s.mu.Unlock()
	if at != "" && step == at {
		select {
		case s.reach <- struct{}{}:
		default:
		}
		<-s.go_
	}
	return nil
}

func (s *stalled) at(step string) {
	s.mu.Lock()
	s.step = step
	s.mu.Unlock()
}

func TestAnArchivedSpaceAnswersRestoringWithItsPhaseAndAnEstimate(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := newStalled()
		f := remoteManager(t, st, func(o *Options) {
			o.EvictHook = s.hook
			o.RestoreWait = 50 * time.Millisecond
		})
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in := f.archivable(remote)
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); err != nil {
			t.Fatal(err)
		}
		s.at("restore:fetched")
		// Opening it, and a request that only needs the index, both start the restore.
		_, err := f.m.Open(ctx, f.user, in.ID)
		var re *RestoringError
		if !errors.As(err, &re) || re.Rebuild || re.ETA < 1 {
			t.Fatalf("a request that opens an archived space: %v", err)
		}
		<-s.reach
		_, err = f.m.OpenIndex(ctx, f.user, in.ID)
		if !errors.As(err, &re) || re.Phase != "fetching" || re.ETA < 1 {
			t.Fatalf("a request that needs the index: %#v %v", re, err)
		}
		// The list says restoring, with the phase and the estimate.
		list, err := f.m.List(ctx, f.user.ID)
		if err != nil || list[0].Cache != "restoring" || list[0].Restore == nil || list[0].Restore.Phase != "fetching" || list[0].Restore.ETA < 1 || list[0].ArchivedAt.IsZero() {
			t.Fatalf("%+v %v", list, err)
		}
		// Let it go: the space comes back.
		s.at("")
		close(s.go_)
		var h *Handle
		for i := 0; i < 200; i++ {
			if h, err = f.m.Open(ctx, f.user, in.ID); err == nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("the restore did not end: %v", err)
		}
		defer h.Release()
		if _, err := h.Space.Get("SNAP000001"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTheRestoreEstimateComesFromTheStoredSizeAndTheFetchRate(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		in, h := f.connected("Notes", remote)
		h.Release()
		const mb = 1 << 20
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET restore_bytes = ? WHERE id = ?`, 40*mb, in.ID); err != nil {
			t.Fatal(err)
		}
		// Before any fetch was measured the rate is the default (4 MiB a second).
		if got := f.m.restoreETA(ctx, in.ID, "fetching"); got != 12 { // 40 / 4 * 1.2
			t.Fatalf("eta with the default rate: %d", got)
		}
		// A fetch of 8 MiB that took two seconds brings the average to its own rate, 4 MiB; a faster one moves it.
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pack"), make([]byte, 8*mb), 0o644); err != nil {
			t.Fatal(err)
		}
		f.m.noteFetchRate(ctx, dir, time.Now().Add(-time.Second)) // 8 MiB a second
		if r := f.m.fetchRate() / mb; r < 7 || r > 9 {
			t.Fatalf("the first measurement is the average: %.1f MiB/s", r)
		}
		f.m.noteFetchRate(ctx, dir, time.Now().Add(-4*time.Second)) // 2 MiB a second
		if r := f.m.fetchRate() / mb; r < 5 || r > 6.5 {
			t.Fatalf("a moving average of 8 and 2 MiB/s: %.1f", r)
		}
		if got := f.m.restoreETA(ctx, in.ID, "fetching"); got < 7 || got > 10 {
			t.Fatalf("eta at about 5.8 MiB/s: %d", got)
		}
		if got := f.m.restoreETA(ctx, in.ID, "indexing"); got >= 3 {
			t.Fatalf("a fifth of it once the text is there: %d", got)
		}
		// A space whose size was never stored gets a small default, never 0.
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET restore_bytes = 0 WHERE id = ?`, in.ID); err != nil {
			t.Fatal(err)
		}
		if got := f.m.restoreETA(ctx, in.ID, "fetching"); got < 1 {
			t.Fatalf("%d", got)
		}
	})
}

func TestACrashWhileArchivingIsFinishedAtTheNextStart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"archive:marked", "archive:removed"} {
		t.Run(step, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				crash := ""
				f := remoteManager(t, st, func(o *Options) {
					o.EvictHook = func(s string) error {
						if s == crash {
							return errors.New("crash at " + s)
						}
						return nil
					}
				})
				remote := filterBare(t)
				seedRemote(t, remote, 2)
				in := f.archivable(remote)
				crash = step
				if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); err == nil {
					t.Fatal("the archive did not stop")
				}
				f.m.Close()
				crash = ""
				m2 := f.open(serving)
				if c := cacheOf(t, st, in.ID); c != store.CacheArchived {
					t.Fatalf("cache %q after the start", c)
				}
				if exists(f.indexOf(in.ID)) || exists(f.root(in.ID)) {
					t.Fatal("what an archive removes is still there")
				}
				// And it still restores.
				h, err := m2.Open(ctx, f.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				if p, err := h.Space.Get("SNAP000001"); err != nil || p.Body != "version 2\n" {
					t.Fatalf("%v %v", p, err)
				}
			})
		})
	}
}

// --- the controller ------------------------------------------------------------------------

// evictedFor makes a space that is evicted and idle for the days (an
// administrator evicted it; the clock then moved on).
func (f *rm) evictedFor(name string, days int, remote string) Info {
	f.t.Helper()
	in, h := f.connected(name, remote)
	h.Release()
	time.Sleep(50 * time.Millisecond)
	f.idle(time.Hour)
	if err := f.m.Evict(ctx, in.ID, EvictOptions{AdminRequest: true}); err != nil {
		f.t.Fatal(err)
	}
	f.idle(time.Duration(days) * 24 * time.Hour)
	return in
}

func seededRemote(t *testing.T) string {
	t.Helper()
	r := filterBare(t)
	seedRemote(t, r, 1)
	return r
}

func TestTheArchiveDaysOfTheBandAreTheHighBandsOnlyFromHigh(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
			t.Fatal(err)
		}
		in := f.evictedFor("Cold", 100, seededRemote(t)) // 100 days: past 90, short of 180
		for _, b := range []Band{BandNormal, BandElevated} {
			f.m.pr.band.Store(int32(b))
			if err := f.m.ArchiveRound(ctx); err != nil {
				t.Fatal(err)
			}
			if c := cacheOf(t, st, in.ID); c == store.CacheArchived {
				t.Fatalf("archived at 100 days in the %s band (180 days)", b)
			}
		}
		f.m.pr.band.Store(int32(BandHigh))
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if c := cacheOf(t, st, in.ID); c != store.CacheArchived {
			t.Fatalf("not archived at 100 days in the high band (90 days): %q", c)
		}
		rc := f.m.Reclaims()
		if len(rc) != 1 || rc[0].Step != StepArchive || rc[0].SpaceID != in.ID {
			t.Fatalf("recent: %+v", rc)
		}
		// By the controller.
		rows := auditRows(t, st, "space_archived")
		if len(rows) != 1 || rows[0]["by"] != ByController {
			t.Fatalf("audit rows: %v", rows)
		}
	})
}

func TestArchiveDaysOfZeroMeanNeverByTime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		for _, k := range []string{settings.StorageAdvMinArchiveBytes, settings.StorageAdvArchiveDays, settings.StorageAdvArchiveDaysHigh} {
			if err := putSetting(f.m, k, int64(0)); err != nil {
				t.Fatal(err)
			}
		}
		in := f.evictedFor("Cold", 5000, seededRemote(t))
		f.m.pr.band.Store(int32(BandCritical))
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if c := cacheOf(t, st, in.ID); c == store.CacheArchived {
			t.Fatal("archived with archiveDays 0")
		}
	})
}

func TestTheControllerNeverArchivesWhatItMustNot(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
			t.Fatal(err)
		}
		named := map[string]Info{}
		for _, n := range []string{"Plain", "Pinned", "Exempt", "Kept", "Protected", "Small", "Down"} {
			named[n] = f.evictedFor(n, 0, seededRemote(t))
		}
		local, lh := f.space("Local")
		lh.Release()
		f.idle(400 * 24 * time.Hour)
		set := func(col string, id string, v any) {
			if _, err := st.Q().Exec(ctx, `UPDATE spaces SET `+col+` = ? WHERE id = ?`, v, id); err != nil {
				t.Fatal(err)
			}
		}
		set("pinned", named["Pinned"].ID, 1)
		set("exempt", named["Exempt"].ID, 1)
		set("kept", named["Kept"].ID, 1)
		// Restored a moment ago, whatever its last use says.
		set("restored_at", named["Protected"].ID, f.clk.Now().Add(-2*time.Hour).UnixMilli())
		// An index under minArchiveBytes is not worth a restore.
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(1<<20)); err != nil {
			t.Fatal(err)
		}
		for n, in := range named {
			set("index_bytes", in.ID, int64(5<<20))
			if n == "Small" {
				set("index_bytes", in.ID, int64(100))
			}
		}
		// A remote that is not ok is not looked at either.
		if err := store.UpdateRemoteStatus(ctx, st.Q(), named["Down"].ID, store.RoleContent, store.RemoteStatus{State: store.RemoteOffline}, f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		f.m.pr.band.Store(int32(BandCritical))
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if c := cacheOf(t, st, named["Plain"].ID); c != store.CacheArchived {
			t.Fatalf("the plain space: %q", c)
		}
		for _, n := range []string{"Pinned", "Exempt", "Kept", "Protected", "Small", "Down"} {
			if c := cacheOf(t, st, named[n].ID); c == store.CacheArchived || c == store.CacheArchiving {
				t.Errorf("%s was archived", n)
			}
		}
		if c := cacheOf(t, st, local.ID); c == store.CacheArchived || c == store.CacheEvicted {
			t.Errorf("a local space was %s", c)
		}
	})
}

func TestTheControllerTakesTheTenantsOverTheirAllocationFirstThenTheHighestScore(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		now := f.clk.Now()
		for _, id := range []string{"TENOVER001", "TENFAIR001"} {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: strings.ToLower(id), Name: id, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		// OVER holds 50 bytes against an allocation of 10; FAIR holds 5 against 100.
		for id, held := range map[string]int64{"TENOVER001": 50, "TENFAIR001": 5} {
			if _, err := st.Q().Exec(ctx, `INSERT INTO usage(kind, id, tenant_id, held_bytes) VALUES ('tenant', ?, ?, ?)`, id, id, held); err != nil {
				t.Fatal(err)
			}
		}
		set := settings.Of(st)
		for id, quota := range map[string]int64{"TENOVER001": 10, "TENFAIR001": 100} {
			if err := set.SetTenant(ctx, id, settings.QuotaBytes, settings.Change{Site: true, HasValue: true, Value: quota}); err != nil {
				t.Fatal(err)
			}
		}
		f.m.Storage() // binds the settings
		long := f.clk.Now().Add(-400 * 24 * time.Hour)
		cands := []store.Idle{
			{ID: "A", Name: "Fair, big", TenantID: "TENFAIR001", LastUsed: long, CloneBytes: 900 << 20, IndexBytes: 9 << 20},
			{ID: "B", Name: "Over, small", TenantID: "TENOVER001", LastUsed: long, CloneBytes: 10 << 20, IndexBytes: 2 << 20},
			{ID: "C", Name: "Over, bigger", TenantID: "TENOVER001", LastUsed: long, CloneBytes: 80 << 20, IndexBytes: 5 << 20},
			{ID: "D", Name: "Fair, favourite", TenantID: "TENFAIR001", LastUsed: long, CloneBytes: 900 << 20, IndexBytes: 9 << 20, Favourites: 40},
		}
		got := f.m.rank(ctx, stepArchive, cands, BandHigh, f.m.Storage().Advanced, 0)
		var order []string
		for _, r := range got {
			order = append(order, r.ID)
		}
		// The tenant over its allocation first (bigger score first within it), then the other (a favourite makes a
		// space less likely to be taken, so it is last).
		if strings.Join(order, "") != "CBAD" {
			t.Fatalf("order %v: %+v", order, got)
		}
		if !got[0].Over || !got[1].Over || got[2].Over || got[3].Over {
			t.Fatalf("over: %+v", got)
		}
	})
}

// A tenant may only tighten the days, and the controller uses the tenant's.
func TestATenantTightensTheDaysAndTheControllerUsesThem(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
			t.Fatal(err)
		}
		now := f.clk.Now()
		const ten = "TENTIGHT01"
		if err := st.CreateTenant(ctx, store.Tenant{ID: ten, Slug: "tight", Name: "Tight", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		f.m.Storage()
		set := settings.Of(st)
		put := func(key string, v any) error {
			return set.SetTenant(ctx, ten, key, settings.Change{HasValue: true, Value: v})
		}
		// Looser than the site's 180 days: refused. Fewer: kept.
		var se *settings.Error
		if err := put(settings.StorageArchiveDays, int64(365)); !errors.As(err, &se) || se.Code != settings.CodeRestricted {
			t.Fatalf("a looser value: %v", err)
		}
		if err := put(settings.StorageEvictDays, int64(40)); !errors.As(err, &se) {
			t.Fatalf("40 days is looser than 30: %v", err)
		}
		if err := put(settings.StorageArchiveDays, int64(60)); err != nil {
			t.Fatal(err)
		}
		if err := put(settings.StorageArchiveDaysHigh, int64(30)); err != nil {
			t.Fatal(err)
		}
		if err := put(settings.StoragePrefetchEnabled, false); err != nil {
			t.Fatal(err)
		}
		if err := put(settings.StoragePrefetchActiveDays, int64(30)); err != nil {
			t.Fatal(err)
		}
		d := f.m.daysOf(ctx, ten, f.m.Storage().Advanced)
		if d.Archive != 60 || d.ArchiveHigh != 30 || d.Evict != 30 {
			t.Fatalf("days of the tenant: %+v", d)
		}
		if d := f.m.daysOf(ctx, store.DefaultTenantID, f.m.Storage().Advanced); d.Archive != 180 || d.ArchiveHigh != 90 {
			t.Fatalf("days of a tenant that did not tighten: %+v", d)
		}
		// The site's own change moves the value a tenant is held to, and the one its field of the section shows.
		if err := putSetting(f.m, settings.StorageAdvArchiveDays, int64(120)); err != nil {
			t.Fatal(err)
		}
		if eff, err := set.Get(ctx, "", settings.StorageArchiveDays); err != nil || eff.Value != int64(120) {
			t.Fatalf("the site's value of the key is the section's field: %v %v", eff, err)
		}
		// And the key writes the field of the section: one value at the site.
		if _, err := set.SetSite(ctx, settings.StorageArchiveDaysHigh, settings.Change{HasValue: true, Value: int64(80)}); err != nil {
			t.Fatal(err)
		}
		if a := f.m.Storage().Advanced; a.ArchiveDaysHigh != 80 || a.ArchiveDays != 120 {
			t.Fatalf("the section after a write of its key: %+v", a)
		}

		// A space of that tenant, idle for 70 days, is archived at the normal band; a space of the default tenant is not.
		mine := f.evictedFor("Mine", 0, seededRemote(t))
		theirs := f.evictedFor("Theirs", 0, seededRemote(t))
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET tenant_id = ? WHERE id = ?`, ten, mine.ID); err != nil {
			t.Fatal(err)
		}
		f.idle(70 * 24 * time.Hour)
		f.m.pr.band.Store(int32(BandNormal))
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if c := cacheOf(t, st, mine.ID); c != store.CacheArchived {
			t.Fatalf("the tenant's space at 70 days with 60: %q", c)
		}
		if c := cacheOf(t, st, theirs.ID); c == store.CacheArchived {
			t.Fatal("a space of a tenant that did not tighten was archived at 70 days")
		}
		// The audit row is the tenant's.
		var tenant string
		if err := st.Q().QueryRow(ctx, `SELECT tenant_id FROM audit_log WHERE kind = 'space_archived'`).Scan(&tenant); err != nil || tenant != ten {
			t.Fatalf("the row's tenant: %q %v", tenant, err)
		}
	})
}

func TestTheControllerListsArchiveCandidatesAndDoesNothingInManualMode(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
			t.Fatal(err)
		}
		in := f.evictedFor("Cold notes", 200, seededRemote(t))
		if err := putSetting(f.m, settings.StorageAdvMode, "manual"); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if c := cacheOf(t, st, in.ID); c == store.CacheArchived {
			t.Fatal("manual mode archived")
		}
		var next *NextCandidate
		for i, n := range f.m.Pressure().Next {
			if n.Step == StepArchive {
				next = &f.m.Pressure().Next[i]
			}
		}
		if next == nil || next.SpaceID != in.ID || next.SpaceName != "Cold notes" {
			t.Fatalf("next: %+v", f.m.Pressure().Next)
		}
		// In auto mode the round archives it and notes it.
		if err := putSetting(f.m, settings.StorageAdvMode, "auto"); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if c := cacheOf(t, st, in.ID); c != store.CacheArchived {
			t.Fatalf("auto mode: %q", c)
		}
		rows := auditRows(t, st, "storage_reclaimed")
		if len(rows) != 1 || !strings.Contains(rows[0]["step"].(string), "archive") {
			t.Fatalf("audit rows: %v", rows)
		}
		for _, n := range f.m.Pressure().Next {
			if n.SpaceID == in.ID {
				t.Fatalf("an archived space is a candidate again: %+v", f.m.Pressure().Next)
			}
		}
	})
}

func TestAnArchivedSpaceWeighsNothingAndIsCountedAsArchived(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		in := f.archivable(seededRemote(t))
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); err != nil {
			t.Fatal(err)
		}
		sums, err := store.SumStorage(ctx, st.Q())
		if err != nil || sums.Archived != 1 || sums.CloneBytes != 0 || sums.IndexBytes != 0 || sums.Full != 0 || sums.Evicted != 0 {
			t.Fatalf("%+v %v", sums, err)
		}
		// Measuring it is not an error and not a clone.
		if n, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID); err != nil || n != 0 {
			t.Fatalf("measuring an archived space: %d %v", n, err)
		}
		// The count of its pages needs no index.
		if _, ok := f.m.pageCount(ctx, in.ID); ok {
			t.Fatal("the pages of an archived space were counted from an index that is gone")
		}
		// Restoring it by request starts the restore and answers at once; a space that has its files is refused.
		if err := f.m.StartRestore(ctx, in.ID, f.user.ID); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 200 && cacheOf(t, st, in.ID) == store.CacheArchived; i++ {
			time.Sleep(25 * time.Millisecond)
		}
		if c := cacheOf(t, st, in.ID); c == store.CacheArchived {
			t.Fatal("the restore did not end")
		}
		if err := f.m.StartRestore(ctx, in.ID, f.user.ID); !errors.Is(err, ErrNotRestorable) {
			t.Fatalf("a space that has its files: %v", err)
		}
	})
}
