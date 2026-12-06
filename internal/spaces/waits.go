package spaces

// The waits people see (milestone 3.5, docs/api.md "Storage pressure", "Waits
// people see"): per tenant and for the site, how many opens there were in the
// last 30 days, how many of them needed a restore, and how long the restores
// took.
//
// Nothing grows with time or with the number of opens. Each scope (a tenant, or
// the site) keeps one slot for each of the last 30 UTC days: two counters and a
// fixed histogram of the restore waits (upper bounds in waitBounds, the last
// bucket is everything above them). The share is the restores over the opens of
// the slots in the window, and the p95 is the upper bound of the bucket the 95th
// percentile of the waits falls in, so it is the exact 30 seconds of the target
// when the wait is that. Counting an open is a lock and two increments in
// memory. The slots are kept in a site record for each scope (storage.waits.*),
// written in batches by the controller's rounds and when the manager closes, so
// a restart does not lose the month.
//
// What counts as an open: a person's open of a space that was not used for
// openGap (the first request after a pause, not each request of a visit), or
// the open that found the space evicted or archived and had to wait for it. A
// restore counts once, whoever and however many look at the space while it
// runs; a wait is recorded when the restore ends well, from the first person's
// request, so a restore that failed is an open that needed a restore but has no
// wait.

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

const (
	waitsDays = 30
	// openGap is how long a space must have been unused for a request to count
	// as a new open of it.
	openGap = 30 * time.Minute
	// The targets of "Waits people see", and how long they must be missed.
	waitsShareTarget = 0.05
	waitsP95Target   = 30.0
	waitsHold        = time.Hour
	// Below these many opens (restores) the share (the p95) says nothing: one
	// restore among three opens is not a trend.
	waitsMinOpens = 20
	waitsMinWaits = 20
	// waitsFlushBatch is how many scopes a round writes.
	waitsFlushBatch = 100
	waitsRecord     = "storage.waits."
	waitsSiteKey    = "site"
)

// waitBounds are the upper bounds, in seconds, of the histogram's buckets.
var waitBounds = [...]float64{0.5, 1, 2, 3, 4, 5, 7.5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300}

const waitBuckets = len(waitBounds) + 1

type waitDay struct {
	day      int64 // days since the epoch (UTC); 0: unused
	opens    uint32
	restores uint32
	hist     [waitBuckets]uint32
}

type waitSeries struct {
	slots [waitsDays]waitDay
	dirty bool
}

type waitStats struct {
	mu     sync.Mutex
	series map[string]*waitSeries
	loaded bool
}

// WaitsSummary is what the last 30 days say of a scope.
type WaitsSummary struct {
	Opens    int64
	Restores int64 // opens that needed a restore
	// Share is Restores over Opens (0 with no opens).
	Share float64
	// Waits is how many restore waits the p95 is of; P95 in seconds.
	Waits int64
	P95   float64
}

func waitDayOf(t time.Time) int64 { return t.UTC().Unix() / 86400 }

func bucketOf(seconds float64) int {
	for i, b := range waitBounds {
		if seconds <= b {
			return i
		}
	}
	return len(waitBounds)
}

// slotLocked is the slot of the scope's day, made fresh when it held an older day.
func (w *waitStats) slotLocked(key string, day int64) *waitDay {
	if w.series == nil {
		w.series = map[string]*waitSeries{}
	}
	s := w.series[key]
	if s == nil {
		s = &waitSeries{}
		w.series[key] = s
	}
	s.dirty = true
	d := &s.slots[day%waitsDays]
	if d.day != day {
		*d = waitDay{day: day}
	}
	return d
}

func (w *waitStats) noteOpen(now time.Time, tenant string, restore bool) {
	day := waitDayOf(now)
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.slotLocked(waitsSiteKey, day)
	d.opens++
	if restore {
		d.restores++
	}
	if tenant != "" {
		d = w.slotLocked(tenantKey(tenant), day)
		d.opens++
		if restore {
			d.restores++
		}
	}
}

func (w *waitStats) noteWait(now time.Time, tenant string, wait time.Duration) {
	day := waitDayOf(now)
	b := bucketOf(wait.Seconds())
	w.mu.Lock()
	defer w.mu.Unlock()
	w.slotLocked(waitsSiteKey, day).hist[b]++
	if tenant != "" {
		w.slotLocked(tenantKey(tenant), day).hist[b]++
	}
}

func tenantKey(tenant string) string {
	if tenant == "" {
		return waitsSiteKey
	}
	return "t." + tenant
}

// summary adds up the slots of the last 30 days that end at now.
func (w *waitStats) summary(now time.Time, key string) WaitsSummary {
	today := waitDayOf(now)
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.series[key]
	var out WaitsSummary
	if s == nil {
		return out
	}
	var hist [waitBuckets]int64
	for i := range s.slots {
		d := &s.slots[i]
		if d.day == 0 || d.day > today || d.day <= today-waitsDays {
			continue
		}
		out.Opens += int64(d.opens)
		out.Restores += int64(d.restores)
		for b, n := range d.hist {
			hist[b] += int64(n)
			out.Waits += int64(n)
		}
	}
	if out.Opens > 0 {
		out.Share = math.Min(float64(out.Restores)/float64(out.Opens), 1)
	}
	if out.Waits > 0 {
		need := int64(math.Ceil(0.95 * float64(out.Waits)))
		var cum int64
		for b, n := range hist {
			if cum += n; cum >= need {
				if b < len(waitBounds) {
					out.P95 = waitBounds[b]
				} else {
					out.P95 = 2 * waitBounds[len(waitBounds)-1]
				}
				break
			}
		}
	}
	return out
}

// --- what the manager exposes --------------------------------------------------------------

// SiteWaits is the last 30 days of the whole server.
func (m *Manager) SiteWaits() WaitsSummary {
	return m.wt.summary(m.opt.Now(), waitsSiteKey)
}

// TenantWaits is the last 30 days of one tenant's spaces.
func (m *Manager) TenantWaits(tenant string) WaitsSummary {
	return m.wt.summary(m.opt.Now(), tenantKey(tenant))
}

// noteWaitAt records a restore wait that ended now.
func (m *Manager) noteWaitAt(tenant string, wait time.Duration) {
	m.wt.noteWait(m.opt.Now(), tenant, wait)
}

// tenantOfSpace is the tenant of a space, one primary-key query.
func (m *Manager) tenantOfSpace(ctx context.Context, id string) string {
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return ""
	}
	return sp.TenantID
}

// --- keeping them ------------------------------------------------------------------------------

type waitRecDay struct {
	Day      int64    `json:"day"`
	Opens    uint32   `json:"opens"`
	Restores uint32   `json:"restores"`
	Hist     []uint32 `json:"hist"`
}

// liveLocked is the slots of the series that are within the window ending now.
func (s *waitSeries) liveLocked(today int64) []waitRecDay {
	var out []waitRecDay
	for i := range s.slots {
		d := &s.slots[i]
		if d.day == 0 || d.day > today || d.day <= today-waitsDays {
			continue
		}
		out = append(out, waitRecDay{Day: d.day, Opens: d.opens, Restores: d.restores, Hist: append([]uint32(nil), d.hist[:]...)})
	}
	return out
}

// loadWaits reads the stored series once and adds them to what was counted
// since the server started (a slot that holds the same day is added to, an
// older one is replaced).
func (m *Manager) loadWaits(ctx context.Context) {
	w := &m.wt
	w.mu.Lock()
	if w.loaded {
		w.mu.Unlock()
		return
	}
	w.loaded = true
	w.mu.Unlock()
	recs, err := store.ListRecords(ctx, m.opt.Store.Q(), waitsRecord)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not read the waits people saw", "error", err)
		}
		w.mu.Lock()
		w.loaded = false
		w.mu.Unlock()
		return
	}
	today := waitDayOf(m.opt.Now())
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.series == nil {
		w.series = map[string]*waitSeries{}
	}
	for k, raw := range recs {
		key := k[len(waitsRecord):]
		var days []waitRecDay
		if json.Unmarshal([]byte(raw), &days) != nil {
			continue
		}
		s := w.series[key]
		if s == nil {
			s = &waitSeries{}
			w.series[key] = s
		}
		for _, rd := range days {
			if rd.Day <= today-waitsDays || rd.Day > today {
				continue
			}
			d := &s.slots[rd.Day%waitsDays]
			if d.day > rd.Day {
				continue
			}
			if d.day < rd.Day {
				*d = waitDay{day: rd.Day}
			}
			d.opens += rd.Opens
			d.restores += rd.Restores
			for b := 0; b < len(rd.Hist) && b < waitBuckets; b++ {
				d.hist[b] += rd.Hist[b]
			}
		}
	}
}

// flushWaits writes the series that changed, at most limit of them (0: all),
// and forgets, with its record, a series that has nothing in the window.
func (m *Manager) flushWaits(ctx context.Context, limit int) {
	w := &m.wt
	today := waitDayOf(m.opt.Now())
	type job struct {
		key string
		raw string // "": delete
	}
	var jobs []job
	w.mu.Lock()
	for key, s := range w.series {
		if limit > 0 && len(jobs) >= limit {
			break
		}
		live := s.liveLocked(today)
		if len(live) == 0 {
			delete(w.series, key)
			jobs = append(jobs, job{key: key})
			continue
		}
		if !s.dirty {
			continue
		}
		raw, _ := json.Marshal(live)
		s.dirty = false
		jobs = append(jobs, job{key, string(raw)})
	}
	w.mu.Unlock()
	q := m.opt.Store.Q()
	for _, j := range jobs {
		var err error
		if j.raw == "" {
			err = store.DeleteRecord(ctx, q, waitsRecord+j.key)
		} else {
			_, err = store.PutRecord(ctx, q, waitsRecord+j.key, j.raw, m.opt.Now())
		}
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("could not keep the waits people saw", "scope", j.key, "error", err)
			}
			w.mu.Lock()
			if s := w.series[j.key]; s != nil {
				s.dirty = true
			}
			w.mu.Unlock()
		}
	}
}

// FlushWaits writes every series that changed (the manager's Close does it;
// tests call it).
func (m *Manager) FlushWaits(ctx context.Context) {
	m.loadWaits(ctx)
	m.flushWaits(ctx, 0)
}

// --- slowing the reclaim --------------------------------------------------------------------

// waitsHigh says whether the site's waits are above a target: the share of opens
// that needed a restore over 5%, or the p95 of the waits over 30 seconds (each
// only when there are enough opens or waits to say it).
func waitsHigh(w WaitsSummary) bool {
	return (w.Opens >= waitsMinOpens && w.Share > waitsShareTarget) || (w.Waits >= waitsMinWaits && w.P95 > waitsP95Target)
}

// Slowed says that reclamation is slowed because restore waits are high: the days
// of eviction and archiving are doubled and nothing is archived below the high
// band. One atomic load.
func (m *Manager) Slowed() bool { return m.pr.slowed.Load() }

// slowDays is the days a step takes with the slowing in force: doubled, and 0
// ("never by time") for archiving below the high band. n is the days without it.
func (m *Manager) slowDays(step reclaimStep, band Band, n int) int {
	if !m.pr.slowed.Load() {
		return n
	}
	if step.archive && band < BandHigh {
		return 0
	}
	if n > 0 {
		return n * 2
	}
	return n
}

// updateSlowed moves the slowing with what the site's waits are now. It starts
// when they have been above a target for an hour without a break (a measurement
// below both ends the hour), and ends as soon as both are back at or below
// their targets. Each change is a row of the audit log (storage_waits_high),
// and the start tells the site's administrators, at most once in 24 hours.
func (m *Manager) updateSlowed(ctx context.Context, now time.Time) bool {
	w := m.SiteWaits()
	high := waitsHigh(w)
	m.pr.mu.Lock()
	cur := m.pr.slowed.Load()
	next := cur
	switch {
	case !high:
		m.pr.waitsHigh = time.Time{}
		next = false
	case m.pr.waitsHigh.IsZero():
		m.pr.waitsHigh = now
	}
	if high && !cur && now.Sub(m.pr.waitsHigh) >= waitsHold {
		next = true
	}
	tell := false
	if next && !cur && (m.pr.waitsAlerted.IsZero() || now.Sub(m.pr.waitsAlerted) >= siteAlertEvery) {
		m.pr.waitsAlerted = now
		tell = true
	}
	m.pr.slowed.Store(next)
	m.pr.mu.Unlock()
	if next == cur {
		return next
	}
	m.auditRow(ctx, "storage_waits_high", map[string]any{"restoreShare": round3(w.Share), "p95": w.P95, "slowed": next}, now)
	m.log.Info("the restore waits changed the pace of reclaiming", "slowed", next, "restoreShare", round3(w.Share), "p95", w.P95)
	if tell {
		if alert := m.siteAlertFn(); alert != nil {
			alert(ctx, StorageAlert{Waits: true, RestoreShare: round3(w.Share), P95: w.P95, At: now})
		}
	}
	return next
}

// siteAlertFn is the function that tells the site's administrators, nil when none.
func (m *Manager) siteAlertFn() func(ctx context.Context, a StorageAlert) {
	m.pr.mu.Lock()
	defer m.pr.mu.Unlock()
	if m.pr.alert != nil {
		return m.pr.alert
	}
	return m.opt.SiteAlert
}
