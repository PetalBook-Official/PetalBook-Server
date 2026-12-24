package spaces

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

var gib = int64(1 << 30)

// disk is a disk the tests can fill and empty: the Options.DiskUsage of a manager.
type disk struct {
	mu          sync.Mutex
	total, free uint64
	unknown     bool
}

func (d *disk) usage(string) (uint64, uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.total, d.free, !d.unknown
}

func (d *disk) set(total, free int64) {
	d.mu.Lock()
	d.total, d.free = uint64(total), uint64(free)
	d.mu.Unlock()
}

// pressured is a manager whose disk is the test's, with a budget of one GiB
// unless the test says otherwise (budget 0: none set).
func pressured(t *testing.T, st *store.Store, budget int64, mod ...func(*Options)) (*rm, *disk) {
	t.Helper()
	d := &disk{total: uint64(100 * gib), free: uint64(100 * gib)}
	f := remoteManager(t, st, append([]func(*Options){func(o *Options) { o.DiskUsage = d.usage }}, mod...)...)
	if budget > 0 {
		if err := putSetting(f.m, settings.StorageSiteBudget, budget); err != nil {
			t.Fatal(err)
		}
	}
	return f, d
}

// holding makes the server's clones weigh n bytes in all, as the stored sizes
// of the spaces say (the controller reads stored sizes, never a disk).
func holding(t *testing.T, f *rm, id string, clones, indexes int64) {
	t.Helper()
	if _, err := f.st.Q().Exec(ctx, `UPDATE spaces SET size_bytes = ?, index_bytes = ? WHERE id = ?`, clones, indexes, id); err != nil {
		t.Fatal(err)
	}
}

func auditRows(t *testing.T, st *store.Store, kind string) []map[string]any {
	t.Helper()
	rows, err := st.Q().Query(ctx, `SELECT detail FROM audit_log WHERE kind = ? ORDER BY id`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// --- the math -------------------------------------------------------------------------

func TestBandsStartAtTheirEdgeAndEndHysteresisPointsBelowIt(t *testing.T) {
	t.Parallel()
	a, _ := resolveAdvanced(nil) // balanced: 70 / 85 / 95, 10 points
	// Going up: a band starts when the pressure reaches its edge, not before.
	for _, c := range []struct {
		p    float64
		want Band
	}{{0, BandNormal}, {0.699, BandNormal}, {0.70, BandElevated}, {0.849, BandElevated}, {0.85, BandHigh}, {0.949, BandHigh}, {0.95, BandCritical}, {1.3, BandCritical}} {
		if got := nextBand(BandNormal, c.p, a); got != c.want {
			t.Errorf("up: %.3f gave %s, want %s", c.p, got, c.want)
		}
	}
	// Going down: a band ends ten points below its edge. From critical (95): at 0.85 it ends.
	for _, c := range []struct {
		from Band
		p    float64
		want Band
	}{
		{BandCritical, 0.94, BandCritical}, {BandCritical, 0.85, BandCritical}, {BandCritical, 0.849, BandHigh},
		{BandHigh, 0.75, BandHigh}, {BandHigh, 0.749, BandElevated},
		{BandElevated, 0.60, BandElevated}, {BandElevated, 0.599, BandNormal},
		// A fall through several at once ends each of them.
		{BandCritical, 0.2, BandNormal}, {BandCritical, 0.70, BandElevated},
		// And a rise skips none it passes.
		{BandElevated, 0.96, BandCritical},
	} {
		if got := nextBand(c.from, c.p, a); got != c.want {
			t.Errorf("from %s at %.3f gave %s, want %s", c.from, c.p, got, c.want)
		}
	}
	// A band that is not left does not come back at its edge being touched again from below its hysteresis.
	if got := nextBand(BandHigh, 0.84, a); got != BandHigh {
		t.Errorf("high at 0.84 (between 0.75 and 0.85) must hold: %s", got)
	}
}

func TestPressureIsUsedOverTheSmallerOfTheBudgetAndTheDiskAndItsRoom(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	for _, c := range []struct {
		name               string
		budget, used, free int64
		haveFree           bool
		want               float64
	}{
		{"the budget is the smaller", 100 * g, 50 * g, 500 * g, true, 0.5},
		{"the disk is the smaller: used + free is less than the budget", 100 * g, 50 * g, 10 * g, true, 50.0 / 60},
		{"no disk reading: the budget", 100 * g, 25 * g, 0, false, 0.25},
		{"no budget: the disk", 0, 30 * g, 70 * g, true, 0.3},
		{"neither", 0, 30 * g, 0, false, 0},
		{"a full disk", 100 * g, 30 * g, 0, true, 1},
		{"over the budget", 100 * g, 130 * g, 500 * g, true, 1.3},
		{"nothing used", 100 * g, 0, 0, true, 0},
	} {
		got := pressureOf(c.budget, c.used, c.free, c.haveFree)
		if d := got - c.want; d > 1e-9 || d < -1e-9 {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// --- the settings ---------------------------------------------------------------------

func TestThePresetsSetTheBandsAndTheDaysAndWhatIsSetByHandOverridesThem(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, 0)
		adv := func() StorageAdvanced { return f.m.Storage().Advanced }
		if a := adv(); a.Preset != "balanced" || a.Bands.Elevated != 70 || a.Bands.High != 85 || a.Bands.Critical != 95 || a.EvictDays != 30 || a.EvictDaysElevated != 14 ||
			a.ArchiveDays != 180 || a.ArchiveDaysHigh != 90 || a.Hysteresis != 10 || a.ProtectHours != 24 || a.MinArchiveBytes != 1<<20 || a.Mode != "auto" ||
			!a.Prefetch.Enabled || a.Prefetch.Concurrency != 2 || a.Prefetch.ActiveDays != nil || a.ReserveBytes != nil || a.AttachmentCacheBytes != nil ||
			a.AttachmentCacheMode != "small" || a.AttachmentCacheMaxFileBytes != 5<<20 || a.AttachmentCacheDays != 7 {
			t.Fatalf("balanced defaults: %+v", a)
		}
		must := func(key string, v any) {
			t.Helper()
			if err := putSetting(f.m, key, v); err != nil {
				t.Fatalf("%s=%v: %v", key, v, err)
			}
		}
		must(settings.StorageAdvPreset, "conservative")
		if a := adv(); a.Bands.Elevated != 75 || a.Bands.High != 90 || a.Bands.Critical != 97 || a.EvictDays != 60 || a.EvictDaysElevated != 30 || a.ArchiveDays != 365 || a.ArchiveDaysHigh != 180 {
			t.Fatalf("conservative: %+v", a)
		}
		must(settings.StorageAdvPreset, "aggressive")
		if a := adv(); a.Bands.Elevated != 60 || a.Bands.High != 80 || a.Bands.Critical != 92 || a.EvictDays != 14 || a.EvictDaysElevated != 7 || a.ArchiveDays != 90 || a.ArchiveDaysHigh != 45 {
			t.Fatalf("aggressive: %+v", a)
		}
		// By hand over the preset: one band and one number, the rest the preset's.
		must(settings.StorageAdvBandElevated, int64(65))
		must(settings.StorageAdvEvictDays, int64(20))
		if a := adv(); a.Bands.Elevated != 65 || a.Bands.High != 80 || a.EvictDays != 20 || a.EvictDaysElevated != 7 || a.Preset != "aggressive" {
			t.Fatalf("by hand: %+v", a)
		}
		// A change of preset leaves what was set by hand.
		must(settings.StorageAdvPreset, "balanced")
		if a := adv(); a.Bands.Elevated != 65 || a.Bands.High != 85 || a.EvictDays != 20 || a.EvictDaysElevated != 14 {
			t.Fatalf("preset changed under hand-set fields: %+v", a)
		}
		// null restores each field's default (the preset's).
		must(settings.StorageAdvBandElevated, nil)
		must(settings.StorageAdvEvictDays, nil)
		if a := adv(); a.Bands.Elevated != 70 || a.EvictDays != 30 {
			t.Fatalf("after null: %+v", a)
		}
		// null on a choice and on a boolean restores their defaults too.
		must(settings.StorageAdvMode, "manual")
		must(settings.StorageAdvPrefetchEnabled, false)
		if a := adv(); a.Mode != "manual" || a.Prefetch.Enabled {
			t.Fatalf("%+v", a)
		}
		must(settings.StorageAdvMode, nil)
		must(settings.StorageAdvPrefetchEnabled, nil)
		must(settings.StorageAdvPreset, nil)
		if a := adv(); a.Mode != "auto" || !a.Prefetch.Enabled || a.Preset != "balanced" {
			t.Fatalf("%+v", a)
		}
		// Every other field takes null too and keeps working.
		for k, v := range map[string]any{settings.StorageAdvReserveBytes: int64(3 << 30), settings.StorageAdvAttachmentCacheBytes: int64(1 << 30),
			settings.StorageAdvPrefetchActiveDays: int64(9), settings.StorageAdvPrefetchConcurrency: int64(5), settings.StorageAdvMinArchiveBytes: int64(7),
			settings.StorageAdvArchiveDays: int64(0), settings.StorageAdvArchiveDaysHigh: int64(12), settings.StorageAdvHysteresis: int64(20),
			settings.StorageAdvProtectHours: int64(5), settings.StorageAdvEvictDaysElevated: int64(3), settings.StorageSiteBudget: 5 * gib} {
			must(k, v)
		}
		a := adv()
		if *a.ReserveBytes != 3<<30 || *a.AttachmentCacheBytes != 1<<30 || *a.Prefetch.ActiveDays != 9 || a.Prefetch.Concurrency != 5 || a.MinArchiveBytes != 7 ||
			a.ArchiveDays != 0 || a.ArchiveDaysHigh != 12 || a.Hysteresis != 20 || a.ProtectHours != 5 || a.EvictDaysElevated != 3 || *f.m.Storage().Budget != 5*gib {
			t.Fatalf("%+v", a)
		}
		for _, k := range []string{settings.StorageAdvReserveBytes, settings.StorageAdvAttachmentCacheBytes, settings.StorageAdvPrefetchActiveDays, settings.StorageAdvPrefetchConcurrency,
			settings.StorageAdvMinArchiveBytes, settings.StorageAdvArchiveDays, settings.StorageAdvArchiveDaysHigh, settings.StorageAdvHysteresis, settings.StorageAdvProtectHours,
			settings.StorageAdvEvictDaysElevated, settings.StorageSiteBudget} {
			must(k, nil)
		}
		if a := adv(); a.ReserveBytes != nil || a.AttachmentCacheBytes != nil || a.Prefetch.ActiveDays != nil || a.Prefetch.Concurrency != 2 || a.MinArchiveBytes != 1<<20 ||
			a.ArchiveDays != 180 || a.ArchiveDaysHigh != 90 || a.Hysteresis != 10 || a.ProtectHours != 24 || a.EvictDaysElevated != 14 || f.m.Storage().Budget != nil {
			t.Fatalf("after null everywhere: %+v", a)
		}
	})
}

func TestTheSettingsOfThePressureAreCheckedAgainstTheirRanges(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, 0)
		bad := func(key string, v any) {
			t.Helper()
			if err := putSetting(f.m, key, v); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s=%v was accepted or failed otherwise: %v", key, v, err)
			}
		}
		good := func(key string, v any) {
			t.Helper()
			if err := putSetting(f.m, key, v); err != nil {
				t.Errorf("%s=%v: %v", key, v, err)
			}
		}
		bad(settings.StorageSiteBudget, gib-1)
		bad(settings.StorageSiteBudget, "big")
		good(settings.StorageSiteBudget, gib)
		bad(settings.StorageAdvPreset, "reckless")
		bad(settings.StorageAdvMode, "sometimes")
		bad(settings.StorageAdvBandElevated, int64(49))
		bad(settings.StorageAdvBandCritical, int64(100))
		bad(settings.StorageAdvHysteresis, int64(0))
		bad(settings.StorageAdvHysteresis, int64(31))
		good(settings.StorageAdvHysteresis, int64(30))
		bad(settings.StorageAdvReserveBytes, int64(-1))
		good(settings.StorageAdvReserveBytes, int64(0))
		bad(settings.StorageAdvAttachmentCacheBytes, int64(16<<20-1))
		good(settings.StorageAdvAttachmentCacheBytes, int64(16<<20))
		for _, v := range []any{"small", "all", "none"} {
			good(settings.StorageAdvAttachmentCacheMode, v)
		}
		bad(settings.StorageAdvAttachmentCacheMode, "some")
		good(settings.StorageAdvAttachmentCacheMax, int64(0))
		bad(settings.StorageAdvAttachmentCacheMax, int64(-1))
		good(settings.StorageAdvAttachmentCacheDays, int64(365))
		bad(settings.StorageAdvAttachmentCacheDays, int64(0))
		bad(settings.StorageAdvAttachmentCacheDays, int64(366))
		bad(settings.StorageAdvEvictDays, int64(0))
		bad(settings.StorageAdvEvictDays, int64(366))
		bad(settings.StorageAdvEvictDaysElevated, int64(0))
		good(settings.StorageAdvArchiveDays, int64(0)) // never by time
		bad(settings.StorageAdvArchiveDays, int64(3651))
		bad(settings.StorageAdvArchiveDaysHigh, int64(-1))
		bad(settings.StorageAdvProtectHours, int64(0))
		bad(settings.StorageAdvProtectHours, int64(721))
		bad(settings.StorageAdvMinArchiveBytes, int64(-1))
		bad(settings.StorageAdvPrefetchActiveDays, int64(0))
		bad(settings.StorageAdvPrefetchActiveDays, int64(366))
		bad(settings.StorageAdvPrefetchConcurrency, int64(17))
		good(settings.StorageAdvPrefetchConcurrency, int64(0))
		bad(settings.StorageAdvPrefetchEnabled, "yes")
		// The bands must increase, whichever is written and whatever the preset.
		bad(settings.StorageAdvBandHigh, int64(70))     // = elevated (70)
		bad(settings.StorageAdvBandHigh, int64(60))     // below elevated
		bad(settings.StorageAdvBandElevated, int64(90)) // above high (85)
		bad(settings.StorageAdvBandCritical, int64(85)) // = high
		good(settings.StorageAdvBandHigh, int64(72))    // between 70 and 95
		bad(settings.StorageAdvPreset, "conservative")  // elevated 75 would pass the hand-set high 72
		good(settings.StorageAdvPreset, "aggressive")   // 60 / 72 / 92
		bad(settings.StorageAdvBandElevated, int64(72)) // = high
		if a := f.m.Storage().Advanced; a.Preset != "aggressive" || a.Bands.Elevated != 60 || a.Bands.High != 72 || a.Bands.Critical != 92 {
			t.Fatalf("%+v", a)
		}
		// The keys the controller replaced are not settings any more.
		for _, k := range []string{"cache.evictAfterDays", "cache.minIdleHours", "cache.clonesBytes", "cache.minFreeBytes", "cache.assetsBytes"} {
			if _, ok := settings.RemovedKey(k); !ok {
				t.Errorf("%s is not named as removed", k)
			}
			_, err := settings.Of(f.st).SetSite(ctx, k, settings.Change{HasValue: true, Value: int64(1 << 30)})
			var se *settings.Error
			if !errors.As(err, &se) || se.Code != settings.CodeInvalid {
				t.Errorf("%s: %v", k, err)
			}
		}
	})
}

// --- the rounds: used, the band, the audit rows ---------------------------------------

func TestARoundAddsUpWhatTheServerHoldsFromStoredMeasurements(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, d := pressured(t, st, 10*gib)
		in, h := f.space("A")
		h.Release()
		holding(t, f, in.ID, 2*gib, gib/2)
		// The attachment cache, from its own total in memory.
		c := f.m.AssetCache()
		sum := sha1.Sum([]byte("x"))
		if _, err := c.Put(in.ID, hex.EncodeToString(sum[:]), strings.NewReader(strings.Repeat("a", 4096))); err != nil {
			t.Fatal(err)
		}
		// Temporary files: a staged tree and a clone set aside.
		for _, dir := range []string{f.m.stagingDir(), f.m.evictDir()} {
			if err := os.MkdirAll(filepath.Join(dir, "x"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(f.m.stagingDir(), "x", "f"), make([]byte, 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.m.evictDir(), "x", "f"), make([]byte, 500), 0o644); err != nil {
			t.Fatal(err)
		}
		// Manual mode: the round only measures.
		if err := putSetting(f.m, settings.StorageAdvMode, "manual"); err != nil {
			t.Fatal(err)
		}
		d.set(100*gib, 60*gib)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		p := f.m.Pressure()
		if p == nil {
			t.Fatal("no measurement")
		}
		// The personal space of nobody exists here, so the sums are of this space alone.
		if p.Used.Clones != 2*gib || p.Used.Indexes != gib/2 || p.Used.AttachmentCache != 4096 || p.Used.Temp != 1500 || p.Used.Recycle != 0 || p.Used.Exports != 0 {
			t.Fatalf("used %+v", p.Used)
		}
		if p.Budget != 10*gib || p.BudgetFromDisk || p.DiskFree != 60*gib || !p.DiskKnown || p.Reserve != 2*gib || p.Mode != "manual" {
			t.Fatalf("%+v", p)
		}
		want := float64(p.Used.Total()) / float64(10*gib)
		if d := p.Pressure - want; d > 1e-9 || d < -1e-9 || p.Band != BandNormal {
			t.Fatalf("pressure %v (want %v) band %s", p.Pressure, want, p.Band)
		}
		// The disk is smaller than what is left of the budget: the disk wins.
		d.set(100*gib, gib)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		p = f.m.Pressure()
		if want := float64(p.Used.Total()) / float64(gib+p.Used.Total()); p.Pressure < want-1e-9 || p.Pressure > want+1e-9 {
			t.Fatalf("pressure %v, want %v", p.Pressure, want)
		}
		if p.Band != BandElevated && p.Band != BandHigh && p.Band != BandCritical {
			t.Fatalf("a nearly full disk is in band %s", p.Band)
		}
	})
}

func TestWithoutABudgetItIsEightyPercentOfTheDisk(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, d := pressured(t, st, 0)
		d.set(50*gib, 50*gib)
		if err := f.m.MeasurePressure(ctx); err != nil {
			t.Fatal(err)
		}
		p := f.m.Pressure()
		if p.Budget != int64(float64(50*gib)*0.8) || !p.BudgetFromDisk {
			t.Fatalf("%+v", p)
		}
		// A budget in the settings is the budget, from disk or not.
		if err := putSetting(f.m, settings.StorageSiteBudget, 7*gib); err != nil {
			t.Fatal(err)
		}
		if err := f.m.MeasurePressure(ctx); err != nil {
			t.Fatal(err)
		}
		if p = f.m.Pressure(); p.Budget != 7*gib || p.BudgetFromDisk {
			t.Fatalf("%+v", p)
		}
		// A disk the platform cannot read: the budget alone counts, and none at all is no pressure.
		d.mu.Lock()
		d.unknown = true
		d.mu.Unlock()
		if err := putSetting(f.m, settings.StorageSiteBudget, nil); err != nil {
			t.Fatal(err)
		}
		f.m.pr.diskTotal.Store(0)
		if err := f.m.MeasurePressure(ctx); err != nil {
			t.Fatal(err)
		}
		if p = f.m.Pressure(); p.Budget != 0 || p.Pressure != 0 || p.DiskKnown || p.Band != BandNormal {
			t.Fatalf("%+v", p)
		}
	})
}

func TestTheBandMovesWithHysteresisIsAuditedAndSurvivesARestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		in, h := f.space("A")
		h.Release()
		step := func(frac float64, want Band) {
			t.Helper()
			f.clk.Advance(time.Minute)
			holding(t, f, in.ID, int64(frac*float64(gib)), 0)
			if err := f.m.PressureRound(ctx); err != nil {
				t.Fatal(err)
			}
			if got := f.m.Pressure().Band; got != want || f.m.Band() != want {
				t.Fatalf("at %.2f: band %s (manager %s), want %s", frac, got, f.m.Band(), want)
			}
			if f.m.Critical() != (want == BandCritical) {
				t.Fatalf("at %.2f: Critical() %v", frac, f.m.Critical())
			}
		}
		step(0.50, BandNormal)
		step(0.71, BandElevated)
		since1 := f.m.Pressure().Since
		step(0.80, BandElevated)
		if !f.m.Pressure().Since.Equal(since1) {
			t.Fatal("since moved with no change of band")
		}
		step(0.86, BandHigh)
		step(0.96, BandCritical)
		since := f.m.Pressure().Since
		step(0.90, BandCritical) // between 0.85 and 0.95: stays
		step(0.84, BandHigh)     // below 85: critical ends
		step(0.76, BandHigh)     // above 75: high stays
		step(0.96, BandCritical)
		// A restart in the critical band goes on refusing, with the same since.
		f.m.Close()
		m2 := f.open(serving, func(o *Options) { o.DiskUsage = (&disk{total: uint64(100 * gib), free: uint64(100 * gib)}).usage })
		if !m2.Critical() || m2.Band() != BandCritical {
			t.Fatalf("after a restart: critical %v band %s", m2.Critical(), m2.Band())
		}
		if err := m2.MeasurePressure(ctx); err != nil {
			t.Fatal(err)
		}
		if p := m2.Pressure(); p.Band != BandCritical || p.Since.Before(since) {
			t.Fatalf("%+v (since %v)", p, since)
		}
		// Down it comes: critical ends at 0.85, high at 0.75, elevated at 0.60.
		holding(t, f, in.ID, int64(0.5*float64(gib)), 0)
		for _, w := range []Band{BandNormal} {
			if err := m2.PressureRound(ctx); err != nil {
				t.Fatal(err)
			}
			if m2.Band() != w || m2.Critical() {
				t.Fatalf("band %s", m2.Band())
			}
		}
		// Every change is an audit row with from, to and the pressure; nothing else wrote one.
		rows := auditRows(t, st, "storage_band_changed")
		var seq []string
		for _, r := range rows {
			seq = append(seq, fmt.Sprintf("%v>%v", r["from"], r["to"]))
			if _, ok := r["pressure"].(float64); !ok {
				t.Errorf("no pressure in %v", r)
			}
		}
		want := "normal>elevated elevated>high high>critical critical>high high>critical critical>normal"
		if strings.Join(seq, " ") != want {
			t.Fatalf("audit rows: %s\nwant: %s", strings.Join(seq, " "), want)
		}
		m2.Close()
	})
}

func TestTheSiteIsAlertedOfTheCriticalBandAtMostOnceADay(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mu sync.Mutex
		var alerts []StorageAlert
		f, _ := pressured(t, st, gib, func(o *Options) {
			o.SiteAlert = func(_ context.Context, a StorageAlert) { mu.Lock(); alerts = append(alerts, a); mu.Unlock() }
		})
		in, h := f.space("A")
		h.Release()
		round := func() {
			t.Helper()
			f.clk.Advance(time.Minute)
			if err := f.m.PressureRound(ctx); err != nil {
				t.Fatal(err)
			}
		}
		n := func() int { mu.Lock(); defer mu.Unlock(); return len(alerts) }
		holding(t, f, in.ID, int64(0.9*float64(gib)), 0)
		round()
		if n() != 0 {
			t.Fatal("alerted below the critical band")
		}
		holding(t, f, in.ID, int64(0.97*float64(gib)), 0)
		round()
		round()
		round()
		if n() != 1 || alerts[0].Band != BandCritical || alerts[0].Pressure < 0.96 {
			t.Fatalf("%d alerts: %+v", n(), alerts)
		}
		f.clk.Advance(23 * time.Hour)
		round()
		if n() != 1 {
			t.Fatalf("a second alert inside the day: %d", n())
		}
		f.clk.Advance(2 * time.Hour)
		round()
		if n() != 2 {
			t.Fatalf("no alert after the day: %d", n())
		}
	})
}

// --- the controller reclaims by band and mode ---------------------------------------------

func TestInManualModeTheControllerListsWhatItWouldEvictAndDoesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		old, h := f.connected("Old notes", remote)
		h.Release()
		time.Sleep(100 * time.Millisecond)
		f.idle(60 * 24 * time.Hour)
		if err := putSetting(f.m, settings.StorageAdvMode, "manual"); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if !exists(f.root(old.ID)) || len(f.m.Reclaims()) != 0 {
			t.Fatal("manual mode evicted")
		}
		p := f.m.Pressure()
		if len(p.Next) != 1 || p.Next[0].SpaceID != old.ID || p.Next[0].SpaceName != "Old notes" || p.Next[0].Step != StepEvict {
			t.Fatalf("next: %+v", p.Next)
		}
		// Auto: the same round evicts it, notes it, and writes one row.
		if err := putSetting(f.m, settings.StorageAdvMode, "auto"); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if exists(f.root(old.ID)) {
			t.Fatal("auto mode did not evict a space idle for 60 days")
		}
		rc := f.m.Reclaims()
		if len(rc) != 1 || rc[0].Step != StepEvict || rc[0].SpaceID != old.ID || rc[0].SpaceName != "Old notes" {
			t.Fatalf("recent: %+v", rc)
		}
		rows := auditRows(t, st, "storage_reclaimed")
		if len(rows) != 1 || rows[0]["step"] != "evict" || rows[0]["spaces"] != float64(1) {
			t.Fatalf("audit rows: %v", rows)
		}
		if p = f.m.Pressure(); len(p.Next) != 0 {
			t.Fatalf("next after it went: %+v", p.Next)
		}
	})
}

func TestReclaimsAreAuditedAtMostOnceAMinuteAndRememberedFifty(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		now := f.clk.Now()
		f.m.pendReclaim(StepExports, 0, 100)
		f.m.flushReclaimAudit(ctx)
		f.m.pendReclaim(StepAttachments, 0, 50)
		f.m.pendReclaim(StepEvict, 2, 25)
		f.clk.Advance(30 * time.Second)
		f.m.flushReclaimAudit(ctx)
		if rows := auditRows(t, st, "storage_reclaimed"); len(rows) != 1 || rows[0]["step"] != "exports" || rows[0]["bytes"] != float64(100) {
			t.Fatalf("%v", rows)
		}
		f.clk.Advance(31 * time.Second)
		f.m.flushReclaimAudit(ctx)
		rows := auditRows(t, st, "storage_reclaimed")
		if len(rows) != 2 || rows[1]["step"] != "cache,evict" || rows[1]["bytes"] != float64(75) || rows[1]["spaces"] != float64(2) {
			t.Fatalf("what waited is written with the next: %v", rows)
		}
		f.clk.Advance(time.Hour)
		f.m.flushReclaimAudit(ctx)
		if len(auditRows(t, st, "storage_reclaimed")) != 2 {
			t.Fatal("a row with nothing in it")
		}
		for i := 0; i < 70; i++ {
			f.m.noteReclaim(Reclaim{At: now.Add(time.Duration(i) * time.Second), Step: StepEvict, SpaceID: fmt.Sprint(i), Bytes: int64(i)})
		}
		rc := f.m.Reclaims()
		if len(rc) != 50 || rc[0].SpaceID != "69" || rc[49].SpaceID != "20" {
			t.Fatalf("%d reclaims, newest %s oldest %s", len(rc), rc[0].SpaceID, rc[len(rc)-1].SpaceID)
		}
	})
}

func TestTheAttachmentCacheCapFollowsTheBudgetAndHalvesFromElevated(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, d := pressured(t, st, 0)
		d.set(10*gib, 10*gib)
		if err := f.m.MeasurePressure(ctx); err != nil {
			t.Fatal(err)
		}
		// 10% of the budget, which is 80% of the disk.
		wantCap := int64(float64(10*gib) * 0.8 * 0.1)
		if got := f.m.attachmentCap(); got != wantCap {
			t.Fatalf("cap %d, want %d", got, wantCap)
		}
		if tot, bud := f.m.AssetTotals(); bud != wantCap || tot != 0 {
			t.Fatalf("%d %d", tot, bud)
		}
		f.m.pr.band.Store(int32(BandElevated))
		if got := f.m.attachmentCap(); got != wantCap/2 {
			t.Fatalf("cap at elevated %d, want %d", got, wantCap/2)
		}
		f.m.pr.band.Store(int32(BandCritical))
		if got := f.m.attachmentCap(); got != wantCap/2 {
			t.Fatalf("cap at critical %d", got)
		}
		// A budget in the settings moves it; so does the cap's own setting, which wins.
		f.m.pr.band.Store(int32(BandNormal))
		if err := putSetting(f.m, settings.StorageSiteBudget, 40*gib); err != nil {
			t.Fatal(err)
		}
		if got := f.m.attachmentCap(); got != 4*gib {
			t.Fatalf("cap %d", got)
		}
		if err := putSetting(f.m, settings.StorageAdvAttachmentCacheBytes, int64(200<<20)); err != nil {
			t.Fatal(err)
		}
		if got := f.m.attachmentCap(); got != 200<<20 {
			t.Fatalf("cap %d", got)
		}
		f.m.pr.band.Store(int32(BandHigh))
		if got := f.m.attachmentCap(); got != 100<<20 {
			t.Fatalf("cap at high %d", got)
		}
	})
}

func TestARoundShrinksTheAttachmentCacheToItsCapAndHalfOfItWhenElevated(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		// A disk of 1 MiB: a budget of 800 KiB-ish and a cache cap of about 80 KB.
		f, d := pressured(t, st, 0)
		d.set(1<<20, 1<<20)
		if err := putSetting(f.m, settings.StorageAdvAttachmentCacheMode, "all"); err != nil {
			t.Fatal(err)
		}
		in, h := f.space("A")
		h.Release()
		c := f.m.AssetCache()
		put := func(name string, n int) {
			t.Helper()
			sum := sha1.Sum([]byte(name))
			if _, err := c.Put(in.ID, hex.EncodeToString(sum[:]), strings.NewReader(strings.Repeat("a", n))); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond) // the files are trimmed by the time they were last read
		}
		put("a", 30000)
		put("b", 30000)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if got := c.Total(); got != 60000 {
			t.Fatalf("the cache was trimmed inside its cap: %d", got)
		}
		// From the elevated band the cap is half: the round trims what is over it.
		f.m.pr.band.Store(int32(BandElevated))
		c.Trim()
		if got := c.Total(); got >= 60000 || got > f.m.attachmentCap() {
			t.Fatalf("the cache holds %d with a cap of %d", got, f.m.attachmentCap())
		}
	})
}

func TestBackgroundWorkMayNotUseTheEmergencyReserve(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, d := pressured(t, st, 10*gib)
		if !f.m.BackgroundMayAdd(1 << 60) {
			t.Fatal("nothing is known before the first measurement: allowed")
		}
		in, h := f.space("A")
		h.Release()
		holding(t, f, in.ID, 5*gib, 0)
		d.set(100*gib, 100*gib)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		// Budget 10 GiB, reserve max(5%, 2 GiB) = 2 GiB, used 5: 3 GiB may still be added.
		if !f.m.BackgroundMayAdd(3 * gib) {
			t.Error("3 GiB fits under the reserve")
		}
		if f.m.BackgroundMayAdd(3*gib + 1) {
			t.Error("a byte into the reserve was allowed")
		}
		// The disk is the limit when it is the smaller.
		d.set(100*gib, 4*gib)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if !f.m.BackgroundMayAdd(2*gib) || f.m.BackgroundMayAdd(2*gib+1) {
			t.Error("with 4 GiB free and 5 used the limit is 9 GiB less the 2 GiB reserve")
		}
		// A reserve of its own.
		if err := putSetting(f.m, settings.StorageAdvReserveBytes, int64(4*gib)); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if f.m.BackgroundMayAdd(gib) {
			t.Error("1 GiB over a 4 GiB reserve was allowed")
		}
	})
}
