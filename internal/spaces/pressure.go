package spaces

// The storage pressure controller (milestone 3.5; docs/api.md, "Storage
// pressure"): one number, pressure, says how full the server's storage is, and
// the band it falls in decides what is reclaimed and what is refused.
//
//	pressure = used / min(budget, free disk + used)
//
// Used is the server's copies of spaces (the stored size of each clone and of
// each index), the attachment cache (its total, kept in memory), the recycle
// bin, the exports and the temporary directories. Every term is a stored sum
// or an incremental total, and the free disk is one statfs: the controller
// runs once a minute (RunPressure) and a request reads its answer from memory.
// A request never walks a disk.
//
// This file is the measuring and the bands; the reclaiming a round does is in
// PressureRound (the exports, the temporary files, the attachment cache) and
// evict.go (the idle spaces).

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/store"
)

// Band is how full the storage is, from normal to critical.
type Band int

// The bands.
const (
	BandNormal Band = iota
	BandElevated
	BandHigh
	BandCritical
)

func (b Band) String() string {
	switch b {
	case BandElevated:
		return "elevated"
	case BandHigh:
		return "high"
	case BandCritical:
		return "critical"
	}
	return "normal"
}

func parseBand(s string) Band {
	for b := BandNormal; b <= BandCritical; b++ {
		if b.String() == s {
			return b
		}
	}
	return BandNormal
}

// The steps a reclaim is made by ("What is reclaimed first").
const (
	StepExports     = "exports"
	StepTemp        = "temp"
	StepAttachments = "cache"
	StepEvict       = "evict"
)

// recentReclaims is how many reclaims the controller remembers for the
// administrator's page; reclaimAuditEvery is the most often a round is written
// to the audit log; siteAlertEvery the most often the site's administrators
// are alerted of the same band.
const (
	recentReclaims    = 50
	reclaimAuditEvery = time.Minute
	siteAlertEvery    = 24 * time.Hour
	nextCandidates    = 10
	topN              = 5
	maxTempEntries    = 20000
	// pressureRecord is the site record that keeps the band and since when it
	// began, so that a restart goes on from the band the server was in (the
	// hysteresis and the refusals of the critical band do not start over).
	pressureRecord = "storage.pressure"
)

// Reclaim is one thing the controller reclaimed: for the administrator's
// "recent" list.
type Reclaim struct {
	At        time.Time
	Step      string
	SpaceID   string // "" for a step that is not about one space
	SpaceName string
	Bytes     int64
}

// PressureUsed is what the used bytes are made of.
type PressureUsed struct {
	Clones, Indexes, AttachmentCache, Recycle, Exports, Temp int64
	// Attachments are the files kept on the server's disk: the spaces' own, and the removed
	// ones in their days. Nothing reclaims them, but the disk is as full with them.
	Attachments int64
}

// Total is the sum.
func (u PressureUsed) Total() int64 {
	return u.Clones + u.Indexes + u.Attachments + u.AttachmentCache + u.Recycle + u.Exports + u.Temp
}

// NextCandidate is a space the controller will probably evict next.
type NextCandidate struct {
	Step      string
	SpaceID   string
	SpaceName string
	Bytes     int64
	Score     float64
}

// Pressure is what the last round measured. Fields are in bytes.
type Pressure struct {
	Band     Band
	Pressure float64
	Since    time.Time
	At       time.Time // when it was measured
	// Budget is the budget in force; BudgetFromDisk says it is 80% of the disk
	// because storage.siteBudget is not set. Zero when neither is known.
	Budget         int64
	BudgetFromDisk bool
	Used           PressureUsed
	// DiskFree is the room left on the disk; DiskKnown false where the platform
	// cannot say.
	DiskFree  int64
	DiskKnown bool
	Reserve   int64
	// AttachmentCap is the cap of the attachment cache in force (already halved
	// from the elevated band up).
	AttachmentCap int64
	Mode          string
	Slowed        bool
	Next          []NextCandidate
	// TopTenants and TopSpaces are the five of each that hold the most bytes
	// (clone and index), for the notice of the high and critical bands: measured
	// in those bands only, one query each; empty below.
	TopTenants, TopSpaces []store.TopBytes
}

// StorageAlert is what the site's administrators are told: the server's
// storage is in a band that stops new attachments and spaces.
type StorageAlert struct {
	Band     Band
	Pressure float64
	At       time.Time
	// Waits: the alert is that restore waits rose above their target and
	// reclamation slowed (RestoreShare of the opens needed a restore, P95 seconds
	// is the wait of the slowest 5%), not that a band was reached.
	Waits        bool
	RestoreShare float64
	P95          float64
}

type pressureState struct {
	roundMu sync.Mutex // one round at a time

	// crit is the band as the requests read it (the refusals of the critical
	// band): one atomic load.
	crit atomic.Bool
	// snap is the last measurement; nil until the first.
	snap atomic.Pointer[Pressure]
	// diskTotal is the size of the disk, read by the last statfs (0: unknown).
	diskTotal atomic.Int64
	// band is the band in force, for the rounds and EvictRound.
	band atomic.Int32

	// alert is told when the site's administrators are to be alerted (SetSiteAlert).
	alert func(ctx context.Context, a StorageAlert)

	// slowed: restore waits are above their target and reclamation is slowed
	// (waits.go); waitsHigh is since when they have been, waitsAlerted when the
	// site's administrators were last told (under mu).
	slowed       atomic.Bool
	waitsHigh    time.Time
	waitsAlerted time.Time

	mu       sync.Mutex
	loaded   bool
	since    time.Time
	recent   []Reclaim // oldest first, at most recentReclaims
	alerted  map[Band]time.Time
	lastRow  time.Time // when storage_reclaimed was last written
	pendStep map[string]bool
	pendN    int
	pendB    int64
}

// Band is the band the server is in now (normal until the first measurement).
func (m *Manager) Band() Band { return Band(m.pr.band.Load()) }

// Critical says that the server's storage is in the critical band: a request
// that would add an attachment or a space is refused (a text save never is).
// One atomic load.
func (m *Manager) Critical() bool { return m.single == nil && m.pr.crit.Load() }

// Pressure is the last measurement, nil before the first.
func (m *Manager) Pressure() *Pressure { return m.pr.snap.Load() }

// Reclaims are the last reclaims, the newest first.
func (m *Manager) Reclaims() []Reclaim {
	m.pr.mu.Lock()
	defer m.pr.mu.Unlock()
	out := make([]Reclaim, len(m.pr.recent))
	for i, r := range m.pr.recent {
		out[len(out)-1-i] = r
	}
	return out
}

func (m *Manager) noteReclaim(r Reclaim) {
	m.pr.mu.Lock()
	m.pr.recent = append(m.pr.recent, r)
	if n := len(m.pr.recent); n > recentReclaims {
		m.pr.recent = append(m.pr.recent[:0], m.pr.recent[n-recentReclaims:]...)
	}
	m.pr.mu.Unlock()
}

func (m *Manager) diskUsage() (total, free uint64, ok bool) {
	if m.opt.DiskUsage != nil {
		return m.opt.DiskUsage(m.opt.DataDir)
	}
	return diskUsage(m.opt.DataDir)
}

// budgetBytes is the budget in force: storage.siteBudget, else 80% of the
// disk (from the last statfs, one at the first call). 0 when neither is known.
func (m *Manager) budgetBytes() (bytes int64, fromDisk bool) {
	if b := m.Storage().Budget; b != nil {
		return *b, false
	}
	total := m.pr.diskTotal.Load()
	if total == 0 {
		if t, _, ok := m.diskUsage(); ok {
			total = int64(t)
			m.pr.diskTotal.Store(total)
		}
	}
	return int64(float64(total) * DefaultBudgetShare), true
}

// attachmentCap is the cap of the attachment cache: advanced.attachmentCacheBytes
// or 10% of the budget, half of it from the elevated band up. Memory only: the
// cache reads it at every write.
func (m *Manager) attachmentCap() int64 {
	if m.single != nil {
		return 0
	}
	adv := m.Storage().Advanced
	var c int64
	if adv.AttachmentCacheBytes != nil {
		c = *adv.AttachmentCacheBytes
	} else {
		b, _ := m.budgetBytes()
		c = int64(float64(b) * DefaultAttachmentShare)
	}
	if m.Band() >= BandElevated {
		c /= 2
	}
	return max(c, 1)
}

// attachmentRule is what the attachment cache keeps, by the settings.
func (m *Manager) attachmentRule() assetcache.Rule {
	a := m.Storage().Advanced
	return assetcache.Rule{Mode: a.AttachmentCacheMode, MaxFile: a.AttachmentCacheMaxFileBytes, Days: a.AttachmentCacheDays}
}

// smallHold is a file so small that room for it is not asked: the pictures of a
// page are shown also when the disk is down to its reserve.
const smallHold = 8 << 20

// attachmentRoom says whether the disk has room for a temporary file of an
// attachment that will have file bytes, more being what all of them still need:
// the emergency reserve is left alone.
func (m *Manager) attachmentRoom(file, more int64) bool {
	if file <= smallHold {
		return true
	}
	_, free, ok := m.diskUsage()
	return !ok || int64(free)-more >= m.ReserveBytes()
}

// ReserveBytes is the emergency reserve: advanced.reserveBytes, or the larger
// of 5% of the budget and 2 GiB. Only text saves and restores someone asked
// for may use it.
func (m *Manager) ReserveBytes() int64 {
	if r := m.Storage().Advanced.ReserveBytes; r != nil {
		return *r
	}
	b, _ := m.budgetBytes()
	return max(int64(float64(b)*DefaultReserveShare), DefaultReserveFloor)
}

// BackgroundMayAdd says whether a background job (a prefetch, a fetch nobody
// is waiting for) may add extra bytes: it may not when they would go into the
// emergency reserve, that is, when what is used with them would pass what the
// budget and the disk allow less the reserve. It reads the last measurement
// (memory only); before the first one nothing is known and it says yes.
func (m *Manager) BackgroundMayAdd(extra int64) bool {
	p := m.Pressure()
	if p == nil {
		return true
	}
	limit := limitOf(p.Budget, p.Used.Total(), p.DiskFree, p.DiskKnown)
	if limit <= 0 {
		return true
	}
	return p.Used.Total()+extra <= limit-p.Reserve
}

// limitOf is the denominator of the pressure: min(budget, free + used); 0 when
// neither is known.
func limitOf(budget, used, free int64, haveFree bool) int64 {
	limit := budget
	if haveFree {
		if d := free + used; limit <= 0 || d < limit {
			limit = d
		}
	}
	return limit
}

// pressureOf is used / min(budget, free + used). A disk with no room at all
// has pressure 1; an unknown disk and budget, 0.
func pressureOf(budget, used, free int64, haveFree bool) float64 {
	limit := limitOf(budget, used, free, haveFree)
	switch {
	case limit <= 0 && used > 0 && (budget > 0 || haveFree):
		return 1
	case limit <= 0:
		return 0
	}
	return float64(used) / float64(limit)
}

// nextBand is the band after a measurement. A band starts when the pressure
// reaches its threshold and ends when it falls hysteresis points below it: so
// first the bands the pressure has left are dropped (from the top), then the
// bands it has reached are entered (from the bottom).
func nextBand(cur Band, p float64, a StorageAdvanced) Band {
	edge := func(b Band) float64 {
		switch b {
		case BandElevated:
			return float64(a.Bands.Elevated) / 100
		case BandHigh:
			return float64(a.Bands.High) / 100
		case BandCritical:
			return float64(a.Bands.Critical) / 100
		}
		return 0
	}
	h := float64(a.Hysteresis) / 100
	for cur > BandNormal && p < edge(cur)-h {
		cur--
	}
	for cur < BandCritical && p >= edge(cur+1) {
		cur++
	}
	return cur
}

// RunPressure runs the controller every EvictEvery (a minute) until ctx ends.
// It first stamps the spaces that were never used and reads the band the last
// run ended in, and measures once without reclaiming anything.
func (m *Manager) RunPressure(ctx context.Context) {
	if m.single != nil {
		return
	}
	every := m.opt.EvictEvery
	if every == 0 {
		every = pressureEvery
	}
	if every < 0 {
		return
	}
	work := periodic.Of(m.opt.Store)
	work.Add(periodic.Pressure, every, every)
	m.StampUnused(ctx)
	if err := m.pressureRound(ctx, false); err != nil && ctx.Err() == nil {
		m.log.Warn("could not measure the storage pressure", "error", err)
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := work.Run(ctx, periodic.Pressure, func() error { return m.PressureRound(ctx) }); err != nil && ctx.Err() == nil {
				m.log.Warn("a round of the storage pressure controller failed", "error", err)
			}
		}
	}
}

// PressureRound is one round of the controller: it measures, moves the band
// (with its audit row and, in the critical band, the alert to the site's
// administrators) and, in auto mode, reclaims in the order of "What is
// reclaimed first": the expired exports and the temporary files, the
// attachment cache down to its cap, the idle spaces. In manual mode it only
// measures and lists what it would evict. Tests call it directly, with
// Options.Now and Options.DiskUsage in their hands.
func (m *Manager) PressureRound(ctx context.Context) error { return m.pressureRound(ctx, true) }

// MeasurePressure is a round that only measures, for the first answer of a
// server that has not run one yet.
func (m *Manager) MeasurePressure(ctx context.Context) error { return m.pressureRound(ctx, false) }

func (m *Manager) pressureRound(ctx context.Context, reclaim bool) error {
	if m.single != nil {
		return nil
	}
	m.pr.roundMu.Lock()
	defer m.pr.roundMu.Unlock()
	m.loadBand(ctx)
	m.loadWaits(ctx)
	p, err := m.measure(ctx)
	if err != nil {
		return err
	}
	if c := m.AssetCache(); reclaim && c != nil {
		// Its days and what it keeps are settings of their own, in either mode.
		c.Sweep()
	}
	if reclaim && p.Mode == ModeAuto {
		m.reclaim(ctx)
	}
	p.AttachmentCap = m.attachmentCap()
	if p.Band >= BandHigh {
		q := m.opt.Store.Q()
		var terr error
		if p.TopTenants, terr = store.TopTenantsByBytes(ctx, q, topN); terr == nil {
			p.TopSpaces, terr = store.TopSpacesByBytes(ctx, q, topN)
		}
		if terr != nil {
			m.log.Warn("could not list what holds the most storage", "error", terr)
		}
	}
	if p.Next, err = m.nextToEvict(ctx); err != nil {
		m.log.Warn("could not list the spaces the controller would evict next", "error", err)
	}
	m.pr.snap.Store(p)
	m.flushReclaimAudit(ctx)
	m.flushWaits(ctx, waitsFlushBatch)
	m.pumpPrefetch()
	return nil
}

// measure reads every term of used, works out the pressure, and moves the band.
func (m *Manager) measure(ctx context.Context) (*Pressure, error) {
	q := m.opt.Store.Q()
	s := m.Storage()
	now := m.opt.Now()
	sums, err := store.SumStorage(ctx, q)
	if err != nil {
		return nil, err
	}
	recycle, err := store.RecycleBytes(ctx, q)
	if err != nil {
		return nil, err
	}
	exports, err := store.ExportBytes(ctx, q)
	if err != nil {
		return nil, err
	}
	attachments, err := store.DiskAttachmentBytes(ctx, q)
	if err != nil {
		return nil, err
	}
	p := &Pressure{At: now, Mode: s.Advanced.Mode}
	p.Used = PressureUsed{Clones: sums.CloneBytes, Indexes: sums.IndexBytes, Attachments: attachments, Recycle: recycle, Exports: exports, Temp: m.tempBytes()}
	if c := m.AssetCache(); c != nil {
		p.Used.AttachmentCache = c.Total()
		p.Used.Temp += c.HeldBytes()
	}
	total, free, ok := m.diskUsage()
	if ok {
		m.pr.diskTotal.Store(int64(total))
		p.DiskFree, p.DiskKnown = int64(free), true
	}
	p.Budget, p.BudgetFromDisk = m.budgetBytes()
	used := p.Used.Total()
	p.Pressure = pressureOf(p.Budget, used, p.DiskFree, p.DiskKnown)
	p.Reserve = m.ReserveBytes()
	p.AttachmentCap = m.attachmentCap()

	m.pr.mu.Lock()
	old := Band(m.pr.band.Load())
	band := nextBand(old, p.Pressure, s.Advanced)
	if band != old || m.pr.since.IsZero() {
		m.pr.since = now
	}
	p.Since = m.pr.since
	m.pr.mu.Unlock()
	p.Band = band
	if band != old {
		m.setBand(ctx, old, band, p.Pressure, now)
	}
	m.alertSite(ctx, band, p.Pressure, now)
	p.Slowed = m.updateSlowed(ctx, now)
	return p, nil
}

// setBand makes the band in force: what the requests and the rounds read, the
// record that survives a restart, and the audit row.
func (m *Manager) setBand(ctx context.Context, from, to Band, pressure float64, now time.Time) {
	m.pr.band.Store(int32(to))
	m.pr.crit.Store(to == BandCritical)
	rec, _ := json.Marshal(pressureRec{Band: to.String(), Since: now})
	if _, err := store.PutRecord(ctx, m.opt.Store.Q(), pressureRecord, string(rec), now); err != nil {
		m.log.Warn("could not keep the storage band", "error", err)
	}
	m.auditRow(ctx, "storage_band_changed", map[string]any{"from": from.String(), "to": to.String(), "pressure": round3(pressure)}, now)
	m.log.Info("the storage pressure band changed", "from", from.String(), "to", to.String(), "pressure", round3(pressure))
}

func round3(f float64) float64 { return float64(int64(f*1000+0.5)) / 1000 }

type pressureRec struct {
	Band  string    `json:"band"`
	Since time.Time `json:"since"`
}

// loadBand reads the band the last run ended in, once. A server that was in
// the critical band when it stopped goes on refusing at its start, until its
// first measurement says otherwise.
func (m *Manager) loadBand(ctx context.Context) {
	m.pr.mu.Lock()
	if m.pr.loaded {
		m.pr.mu.Unlock()
		return
	}
	m.pr.loaded = true
	m.pr.mu.Unlock()
	raw, _, err := store.GetRecord(ctx, m.opt.Store.Q(), pressureRecord)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	var rec pressureRec
	if err != nil || json.Unmarshal([]byte(raw), &rec) != nil {
		if err != nil {
			m.log.Warn("could not read the storage band the server was in", "error", err)
		}
		return
	}
	b := parseBand(rec.Band)
	m.pr.mu.Lock()
	m.pr.since = rec.Since
	m.pr.mu.Unlock()
	m.pr.band.Store(int32(b))
	m.pr.crit.Store(b == BandCritical)
}

// LoadBand makes the controller read the band it ended in (RunPressure and the
// first round do this; the server calls it before it serves, so a restart in
// the critical band refuses at once).
func (m *Manager) LoadBand(ctx context.Context) {
	if m.single == nil {
		m.loadBand(ctx)
	}
}

// auditSite writes a row of the audit log that is the server's own, not any
// tenant's.
func (m *Manager) auditRow(ctx context.Context, kind string, detail map[string]any, now time.Time) {
	b, _ := json.Marshal(detail)
	err := store.InsertAudit(ctx, m.opt.Store.Q(), []store.AuditRow{{ID: store.NewAuditID(now), At: now.UTC(), Kind: kind, Detail: string(b), TenantID: "-"}})
	if err != nil {
		m.log.Warn("could not write an audit row", "kind", kind, "error", err)
	}
}

// alertSite tells the site's administrators of the critical band, at most
// once in 24 hours for the band (while it lasts, again after the day).
func (m *Manager) alertSite(ctx context.Context, band Band, pressure float64, now time.Time) {
	if band != BandCritical {
		return
	}
	m.pr.mu.Lock()
	alert := m.pr.alert
	if alert == nil {
		alert = m.opt.SiteAlert
	}
	if alert == nil {
		m.pr.mu.Unlock()
		return
	}
	if m.pr.alerted == nil {
		m.pr.alerted = map[Band]time.Time{}
	}
	last, told := m.pr.alerted[band]
	if told && now.Sub(last) < siteAlertEvery {
		m.pr.mu.Unlock()
		return
	}
	m.pr.alerted[band] = now
	m.pr.mu.Unlock()
	alert(ctx, StorageAlert{Band: band, Pressure: pressure, At: now})
}

// SetSiteAlert gives the manager the function that tells the site's
// administrators (the server mails them); Options.SiteAlert is the same for a
// manager made with it.
func (m *Manager) SetSiteAlert(f func(ctx context.Context, a StorageAlert)) {
	m.pr.mu.Lock()
	m.pr.alert = f
	m.pr.mu.Unlock()
}

// tempBytes is what the temporary directories hold (staged spaces, clones being
// restored, clones set aside while they are evicted). They are empty but for a
// moment, so a look at them is a few directory reads; a walk stops at a bound.
func (m *Manager) tempBytes() int64 {
	var n int64
	seen := 0
	for _, d := range []string{m.stagingDir(), m.restoringDir(), m.evictDir()} {
		_ = filepath.WalkDir(d, func(_ string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if seen++; seen > maxTempEntries {
				return filepath.SkipAll
			}
			if e.Type().IsRegular() {
				if fi, err := e.Info(); err == nil {
					n += fi.Size()
				}
			}
			return nil
		})
	}
	return n
}

// reclaim is the auto mode's steps 1, 2, 4 and 5 (the old versions of step 3
// come with their own feature). Each one that reclaims
// something is noted for the list of recent reclaims and for the audit row.
func (m *Manager) reclaim(ctx context.Context) {
	if n, bytes, err := m.expireExports(ctx); err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not delete the exports that are past their days", "error", err)
		}
	} else if n > 0 {
		m.noteReclaim(Reclaim{At: m.opt.Now(), Step: StepExports, Bytes: bytes})
		m.pendReclaim(StepExports, 0, bytes)
	}
	if n, err := m.sweepStagedMarks(ctx); err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not remove the spaces a crash left half made", "error", err)
		}
	} else if n > 0 {
		m.noteReclaim(Reclaim{At: m.opt.Now(), Step: StepTemp})
		m.pendReclaim(StepTemp, 0, 0)
	}
	if c := m.AssetCache(); c != nil {
		before := c.Total()
		c.Trim()
		if freed := before - c.Total(); freed > 0 {
			m.noteReclaim(Reclaim{At: m.opt.Now(), Step: StepAttachments, Bytes: freed})
			m.pendReclaim(StepAttachments, 0, freed)
		}
	}
	if n, bytes, err := m.evictRound(ctx); err != nil && ctx.Err() == nil {
		m.log.Warn("a round of eviction failed", "error", err)
	} else if n > 0 {
		m.pendReclaim(StepEvict, n, bytes)
	}
	if n, bytes, err := m.archiveRound(ctx); err != nil && ctx.Err() == nil {
		m.log.Warn("a round of archiving failed", "error", err)
	} else if n > 0 {
		m.pendReclaim(StepArchive, n, bytes)
	}
}

func (m *Manager) pendReclaim(step string, spaces int, bytes int64) {
	m.pr.mu.Lock()
	if m.pr.pendStep == nil {
		m.pr.pendStep = map[string]bool{}
	}
	m.pr.pendStep[step] = true
	m.pr.pendN += spaces
	m.pr.pendB += bytes
	m.pr.mu.Unlock()
}

// flushReclaimAudit writes what the rounds reclaimed since the last row as one
// row of storage_reclaimed, at most one a minute. What is not written yet
// waits for the next round.
func (m *Manager) flushReclaimAudit(ctx context.Context) {
	now := m.opt.Now()
	m.pr.mu.Lock()
	if len(m.pr.pendStep) == 0 || (!m.pr.lastRow.IsZero() && now.Sub(m.pr.lastRow) < reclaimAuditEvery) {
		m.pr.mu.Unlock()
		return
	}
	step := ""
	for _, s := range []string{StepExports, StepTemp, StepAttachments, StepEvict, StepArchive} {
		if m.pr.pendStep[s] {
			if step != "" {
				step += ","
			}
			step += s
		}
	}
	detail := map[string]any{"step": step, "spaces": m.pr.pendN, "bytes": m.pr.pendB}
	m.pr.pendStep, m.pr.pendN, m.pr.pendB = nil, 0, 0
	m.pr.lastRow = now
	m.pr.mu.Unlock()
	m.auditRow(ctx, "storage_reclaimed", detail, now)
}

// nextToEvict is the ten spaces the controller will probably take next. The
// evictions come first: the spaces not used for longest (the order a round takes
// them in, which with more than roundBatch of them takes several rounds) that
// are not protected, in one query. Archive candidates are the
// evicted spaces that have gone unopened for the present band's archive days
// (what a round would archive now), at most five of the ten. Score is bytes
// freed over the cost of fetching the space again and how likely it is to be
// needed soon (scoreOf).
func (m *Manager) nextToEvict(ctx context.Context) ([]NextCandidate, error) {
	return m.nextFor(ctx, "")
}

// NextOfTenant is the ten spaces of one tenant that the controller will probably
// take next: the ranking of nextToEvict, over that tenant's spaces only (what a
// tenant's administrator may see of it). Two queries, cut by spaces_idle_t.
func (m *Manager) NextOfTenant(ctx context.Context, tenant string) ([]NextCandidate, error) {
	return m.nextFor(ctx, tenant)
}

func (m *Manager) nextFor(ctx context.Context, tenant string) ([]NextCandidate, error) {
	now := m.opt.Now()
	adv := m.Storage().Advanced
	protect := now.Add(-time.Duration(adv.ProtectHours) * time.Hour)
	cands, err := store.IdleSpaces(ctx, m.opt.Store.Q(), store.IdleQuery{Before: protect, ProtectBefore: protect, TenantID: tenant, Limit: nextCandidates})
	if err != nil {
		return nil, err
	}
	out := make([]NextCandidate, 0, nextCandidates)
	for _, c := range cands {
		out = append(out, NextCandidate{Step: StepEvict, SpaceID: c.ID, SpaceName: c.Name, Bytes: c.CloneBytes,
			Score: round3(scoreOf(c, c.CloneBytes, now.Sub(m.lastUsed(c.LastUsed, c.ID))))})
	}
	band := m.Band()
	acands, err := m.candidatesIn(ctx, tenant, stepArchive, band, adv, nil, nextCandidates)
	if err != nil {
		return out, err
	}
	archives := m.rank(ctx, stepArchive, acands, band, adv, nextCandidates/2)
	if room := nextCandidates - len(archives); len(out) > room {
		out = out[:room]
	}
	for _, c := range archives {
		out = append(out, NextCandidate{Step: StepArchive, SpaceID: c.ID, SpaceName: c.Name, Bytes: c.Bytes, Score: c.Score})
	}
	return out, nil
}
