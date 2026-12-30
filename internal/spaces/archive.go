package spaces

// Archiving of spaces (milestone 3.5, docs/api.md "Archive"). An archived space
// keeps its row of the state database and the small metadata that is not the
// text (its name, the stored page count and sizes): its clone is gone as for an
// evicted space, and its index is deleted too. Members, permissions, favourites,
// the remote and the drafts are records of the state database and are not
// touched.
//
// An archive is an eviction followed by the removal of the index, so what an
// eviction checks before it removes anything is what an archive checks (the
// remote is ok, nothing is uncommitted, no commit was set aside, a fetch shows
// the remote at the space's HEAD), and the removal of the index has its own
// mark, so a crash in between is finished at the next start:
//
//	evicted -> archiving (the mark) -> the index files removed -> archived
//
// Restoring is the restore of an evicted space (evict.go: fetch the text, put
// the clone in place); the index is built again when the space is opened.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// ByController is who a reclaim or a restore is by when no person asked for it.
const ByController = "controller"

// ErrArchiveNeedsRemote: a space with no remote repository is the only copy of
// its pages and is never archived (409 archive_needs_remote).
var ErrArchiveNeedsRemote = errors.New("the space does not follow a remote repository, so it is the only copy of its pages and cannot be archived")

// StepArchive is the controller's step 5.
const StepArchive = "archive"

const (
	// defaultFetchRate is what a fetch is taken to bring a second until one has
	// been measured: 4 MiB.
	defaultFetchRate = 4 << 20
	// unknownRestoreETA is the estimate for a space whose size is not known.
	unknownRestoreETA = 5
	// rateWeight is the part of a new measurement in the moving average of the
	// fetch rate.
	rateWeight = 0.3
	// roundBatch is how many candidates a round of eviction, and one of
	// archiving, looks at.
	roundBatch = 500
)

// --- the fetch rate and the estimate of a restore ----------------------------------------

// treeBytes adds up the sizes of the files under dir without pausing (a clone
// that was just fetched, which nothing else is using).
func treeBytes(ctx context.Context, dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// noteFetchRate puts what a fetch just brought into the moving average of the
// rate: the bytes in dir over the time since start. A fetch too short to say
// anything is left out.
func (m *Manager) noteFetchRate(ctx context.Context, dir string, start time.Time) {
	elapsed := time.Since(start)
	if elapsed < 20*time.Millisecond {
		return
	}
	n := treeBytes(ctx, dir)
	if n <= 0 {
		return
	}
	rate := float64(n) / elapsed.Seconds()
	for {
		oldBits := m.ev.rate.Load()
		next := rate
		if old := math.Float64frombits(oldBits); old > 0 {
			next = (1-rateWeight)*old + rateWeight*rate
		}
		if m.ev.rate.CompareAndSwap(oldBits, math.Float64bits(next)) {
			return
		}
	}
}

// fetchRate is the moving average of the recent fetches, in bytes a second (the
// default before one has been measured).
func (m *Manager) fetchRate() float64 {
	if r := math.Float64frombits(m.ev.rate.Load()); r > 0 {
		return r
	}
	return defaultFetchRate
}

// restoreETA is how many seconds a restore of the space is estimated to take: the
// bytes it fetches (what its clone held, stored when it left) over the recent
// fetch rate; the indexing that follows is a fifth of that. At least one. It
// reads one row and nothing from a disk.
func (m *Manager) restoreETA(ctx context.Context, id, phase string) int {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	st, err := store.GetSpaceStorage(ctx, m.opt.Store.Q(), id)
	if err != nil || st.RestoreBytes <= 0 {
		return unknownRestoreETA
	}
	secs := float64(st.RestoreBytes) / m.fetchRate()
	switch phase {
	case "checkout", "indexing":
		secs /= 5
	default:
		secs *= 1.2
	}
	return max(1, int(math.Ceil(secs)))
}

// --- the audit rows -----------------------------------------------------------------------

// auditArchive writes the row of a space archived or restored: the tenant of the
// space sees it. by is a person's id or ByController.
func (m *Manager) auditArchive(ctx context.Context, unarchive bool, id string, bytes int64, by string) {
	kind := "space_archived"
	if unarchive {
		kind = "space_unarchived"
	}
	q := m.opt.Store.Q()
	sp, err := store.GetSpace(ctx, q, store.AllTenants(), id)
	if err != nil {
		m.log.Warn("could not find the space of an audit row", "kind", kind, "space", id, "error", err)
		return
	}
	detail, _ := json.Marshal(map[string]any{"space": id, "bytes": bytes, "by": by})
	now := m.opt.Now()
	row := store.AuditRow{ID: store.NewAuditID(now), At: now.UTC(), Kind: kind, Detail: string(detail), TenantID: sp.TenantID}
	if by != ByController {
		row.Actor = by
	}
	if err := store.InsertAudit(ctx, q, []store.AuditRow{row}); err != nil {
		m.log.Warn("could not write an audit row", "kind", kind, "error", err)
	}
}

// --- the index, and the crash --------------------------------------------------------------

// removeIndex deletes the index of a space that is not open (its files in the
// state directory, which the space's other small files stay beside).
func (m *Manager) removeIndex(id string) error {
	_, state := m.paths(id)
	var first error
	for _, name := range []string{"index.db", "index.db-wal", "index.db-shm", "index.db-journal"} {
		if err := os.Remove(filepath.Join(state, name)); err != nil && !errors.Is(err, os.ErrNotExist) && first == nil {
			first = err
		}
	}
	return first
}

// recoverArchives finishes the archive a crash cut short: the space was evicted
// before it was marked, so only its index is left to remove.
func (m *Manager) recoverArchives(ctx context.Context) error {
	pending, err := store.SpacesInCacheState(ctx, m.opt.Store.Q(), store.CacheArchiving)
	if err != nil {
		return err
	}
	for id := range pending {
		root, _ := m.paths(id)
		if _, err := os.Stat(root); err == nil {
			// A clone is in place (a restore finished before the crash): the space is whole.
			if err := store.SetSpaceCache(ctx, m.opt.Store.Q(), id, store.CacheFull); err != nil {
				return err
			}
			m.log.Warn("an archive was cut short and the space has its clone; it is whole again", "space", id)
			continue
		}
		if err := m.removeIndex(id); err != nil {
			return err
		}
		if err := store.SetSpaceArchived(ctx, m.opt.Store.Q(), id, m.opt.Now()); err != nil {
			return err
		}
		m.log.Warn("an archive was cut short; it is finished", "space", id)
	}
	return nil
}

// --- archiving one space --------------------------------------------------------------------

// ArchiveOptions say who archives.
type ArchiveOptions struct {
	// By is a person's id, or ByController.
	By string
}

// Archive archives one space: it is evicted if it is not (with the checks of an
// eviction, which an administrator's request holds to as the controller does,
// minus minIdleHours), and its index is deleted. It returns the bytes it freed
// (the clone and the index). ErrArchiveNeedsRemote for a space with no remote,
// ErrNotEvictable for a pinned, exempt, kept or already archived one, a busy
// error (BusyMessage says why) when a check fails.
func (m *Manager) Archive(ctx context.Context, id string, o ArchiveOptions) (int64, error) {
	if m.single != nil {
		return 0, ErrNotFound
	}
	if err := m.loadEvicted(ctx); err != nil {
		return 0, err
	}
	q := m.opt.Store.Q()
	if _, err := store.GetSpace(ctx, q, store.AllTenants(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	st, err := store.GetSpaceStorage(ctx, q, id)
	if err != nil {
		return 0, err
	}
	rem, err := store.GetRemote(ctx, q, id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !rem.Connected()) {
		return 0, ErrArchiveNeedsRemote
	}
	if err != nil {
		return 0, err
	}
	switch {
	case st.Pinned:
		return 0, fmt.Errorf("%w: it is pinned", ErrNotEvictable)
	case st.Exempt:
		return 0, fmt.Errorf("%w: it is exempt", ErrNotEvictable)
	case st.Kept:
		return 0, fmt.Errorf("%w: an administrator of its organisation keeps it", ErrNotEvictable)
	case m.isArchived(id) || st.Cache == store.CacheArchived || st.Cache == store.CacheArchiving:
		return 0, fmt.Errorf("%w: it is archived already", ErrNotEvictable)
	}
	freed := st.SizeBytes - st.DiskBytes
	if !m.isEvicted(id) {
		if err := m.Evict(ctx, id, EvictOptions{AdminRequest: o.By != ByController}); err != nil {
			return 0, err
		}
	}
	m.ev.roundMu.Lock()
	defer m.ev.roundMu.Unlock()
	// What is left is checked again, now that nothing else is evicting: the space
	// is still without a clone, nobody is restoring it, and nothing is waiting to
	// be committed.
	if !m.isEvicted(id) {
		return 0, busyf("It was opened meanwhile.")
	}
	m.ev.mu.Lock()
	restoring := m.ev.restores[id] != nil
	m.ev.mu.Unlock()
	if restoring {
		return 0, busyf("It is being restored.")
	}
	if rem.State != store.RemoteOK {
		return 0, busyf("Its remote repository is %s, so what the space holds cannot be checked against it.", rem.State)
	}
	if n, err := store.CountDrafts(ctx, q, id); err != nil {
		return 0, err
	} else if n > 0 {
		return 0, busyf("It has %d draft(s) not yet committed.", n)
	}
	_, state := m.paths(id)
	if why := space.StateClean(state); why != "" {
		return 0, busyf("%s.", why)
	}
	cur, err := store.GetSpaceStorage(ctx, q, id)
	if err != nil {
		return 0, err
	}
	freed += cur.IndexBytes
	// The mark first, and the index handle that an evicted space's request holds
	// is closed: from here on a request restores the space instead of reading it.
	m.ev.mu.Lock()
	m.ev.archived[id] = m.opt.Now()
	m.ev.archiving[id] = true
	m.ev.mu.Unlock()
	defer func() {
		m.ev.mu.Lock()
		delete(m.ev.archiving, id)
		m.ev.mu.Unlock()
	}()
	if err := m.setCacheState(ctx, id, store.CacheArchiving); err != nil {
		m.ev.mu.Lock()
		delete(m.ev.archived, id)
		m.ev.mu.Unlock()
		return 0, err
	}
	if err := m.evictHook("archive:marked"); err != nil {
		return 0, err
	}
	m.closeIndexOnly(id)
	if err := m.removeIndex(id); err != nil {
		return 0, err
	}
	if err := m.evictHook("archive:removed"); err != nil {
		return 0, err
	}
	if err := store.SetSpaceArchived(ctx, q, id, m.opt.Now()); err != nil {
		return 0, err
	}
	m.loadCacheStates()
	m.cs.mu.Lock()
	m.cs.m[id] = store.CacheArchived
	m.cs.mu.Unlock()
	m.auditArchive(ctx, false, id, freed, o.By)
	m.log.Info("archived a space", "space", id, "by", o.By)
	return freed, nil
}

// --- restoring on request ---------------------------------------------------------------------

// ErrNotRestorable: the space has its files on the server: there is nothing to restore.
var ErrNotRestorable = fmt.Errorf("%w: it is not evicted or archived", ErrNotEvictable)

// StartRestore starts the restore of an evicted or archived space and returns at
// once (POST …/restore: 202); the space opens when the text is back and the
// index is built. by is a person's id or ByController.
func (m *Manager) StartRestore(ctx context.Context, id, by string) error {
	if m.single != nil {
		return ErrNotFound
	}
	if err := m.loadEvicted(ctx); err != nil {
		return err
	}
	if _, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	if !m.isEvicted(id) {
		return ErrNotRestorable
	}
	if _, err := m.startRestore(ctx, id, by); err != nil {
		var re *RestoringError
		if errors.As(err, &re) {
			return nil // it is on its way
		}
		return err
	}
	return nil
}

// RestoreState is what a space that is being restored says of it: the phase and
// the estimated seconds. ok is false when no restore runs.
func (m *Manager) RestoreState(ctx context.Context, id string) (phase string, eta int, ok bool) {
	m.ev.mu.Lock()
	op := m.ev.restores[id]
	m.ev.mu.Unlock()
	if op == nil {
		return "", 0, false
	}
	return op.getPhase(), m.restoreETA(ctx, id, op.getPhase()), true
}

// archiveNotes is what a list of spaces says of an archived or restoring one:
// since when it was archived (from memory), and where its restore stands.
func (m *Manager) archiveNotes(ctx context.Context, id string) (time.Time, *RestoreNote) {
	if err := m.loadEvicted(ctx); err != nil {
		return time.Time{}, nil
	}
	m.ev.mu.Lock()
	at := m.ev.archived[id]
	m.ev.mu.Unlock()
	var note *RestoreNote
	if phase, eta, ok := m.RestoreState(ctx, id); ok {
		note = &RestoreNote{Phase: phase, ETA: eta}
	}
	return at, note
}

// ArchiveNotes is archiveNotes for the API's lists.
func (m *Manager) ArchiveNotes(ctx context.Context, id string) (time.Time, *RestoreNote) {
	return m.archiveNotes(ctx, id)
}

// SetKept sets whether a tenant keeps the space from being archived: the
// controller never archives a kept space, and its index counts toward the
// tenant's allocation as it does for any space that is not archived.
func (m *Manager) SetKept(ctx context.Context, id string, kept bool) error {
	if err := store.SetSpaceKept(ctx, m.opt.Store.Q(), id, kept); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// --- the controller's step 5 and the ranking -----------------------------------------------------

// reclaimStep says what a step reclaims.
type reclaimStep struct {
	name    string
	archive bool
}

var (
	stepEvict   = reclaimStep{name: StepEvict}
	stepArchive = reclaimStep{name: StepArchive, archive: true}
)

// daysFor is the days a space of the tenant with these rules must have gone
// unopened to be reclaimed from by the step in the band: 0 for never.
func (r reclaimStep) daysFor(d dayRules, b Band) int {
	switch {
	case r.archive && b >= BandHigh:
		return d.ArchiveHigh
	case r.archive:
		return d.Archive
	case b >= BandElevated:
		return d.EvictElevated
	}
	return d.Evict
}

// ranked is a candidate the controller will take, with what its rank came from.
type ranked struct {
	store.Idle
	Bytes int64
	Score float64
	// Over: the space's tenant holds more than its storage allocation.
	Over bool
}

// scoreOf is the score of a space: the bytes the step frees over the restore
// cost times the probability that the space is needed soon. The probability
// comes from the last open (the longer ago, the less likely), the favourites
// and the members' recent sign-ins; the cost from the stored size (a megabyte of
// 64 makes it one more). Everything is a stored column: one query ranks them.
func scoreOf(c store.Idle, freed int64, idle time.Duration) float64 {
	mb := float64(freed) / (1 << 20)
	restoreMB := float64(max(c.CloneBytes, c.RestoreBytes)) / (1 << 20)
	cost := 1 + restoreMB/64
	days := max(idle.Hours()/24, 0)
	likely := (1 + float64(c.Favourites)) / (1 + days)
	if !c.MembersActive.IsZero() {
		// A member who signed in lately may open the space any day.
		likely *= 1 + 1/(1+math.Max(time.Since(c.MembersActive).Hours()/24, 0))
	}
	return mb / (cost * likely)
}

// rank keeps the candidates whose tenant's days they have gone unopened for
// and puts them in the order the step takes them: the tenants over their storage
// allocation first, and within them by score, the highest first. at most max.
// strict false lists the ones that pass the protection only (for `next`).
func (m *Manager) rank(ctx context.Context, step reclaimStep, cands []store.Idle, band Band, adv StorageAdvanced, limit int) []ranked {
	now := m.opt.Now()
	days := map[string]dayRules{}
	var out []ranked
	for _, c := range cands {
		d, ok := days[c.TenantID]
		if !ok {
			d = m.daysOf(ctx, c.TenantID, adv)
			days[c.TenantID] = d
		}
		n := m.slowDays(step, band, step.daysFor(d, band))
		if n <= 0 {
			continue // never by time
		}
		used := m.lastUsed(c.LastUsed, c.ID)
		if now.Sub(used) < time.Duration(n)*24*time.Hour {
			continue
		}
		freed := c.CloneBytes
		if step.archive {
			if c.IndexBytes < adv.MinArchiveBytes {
				continue // a space whose index is small is not worth a restore
			}
			freed = c.CloneBytes + c.IndexBytes
		}
		out = append(out, ranked{Idle: c, Bytes: freed, Score: round3(scoreOf(c, freed, now.Sub(used)))})
	}
	m.markOver(ctx, out)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Over != out[j].Over {
			return out[i].Over
		}
		return out[i].Score > out[j].Score
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// markOver says which candidates' tenants hold more than their storage
// allocation (quota.bytes in effect; none: not over). One query for the tenants
// of the batch.
func (m *Manager) markOver(ctx context.Context, rs []ranked) {
	if len(rs) == 0 || m.st.set == nil {
		return
	}
	seen := map[string]bool{}
	var ids []string
	for _, r := range rs {
		if !seen[r.TenantID] {
			seen[r.TenantID] = true
			ids = append(ids, r.TenantID)
		}
	}
	held, err := store.TenantHeldBytes(ctx, m.opt.Store.Q(), ids)
	if err != nil {
		m.log.Warn("could not read what the tenants hold", "error", err)
		return
	}
	over := map[string]bool{}
	for _, t := range ids {
		if limit, ok := m.st.set.LimitOf(ctx, t, settings.QuotaBytes); ok && held[t] > limit {
			over[t] = true
		}
	}
	for i := range rs {
		rs[i].Over = over[rs[i].TenantID]
	}
}

// tenantCuts are the later cutoffs of the tenants that tightened a day count:
// the first cut of a query, which looks at each space's tenant again.
func (m *Manager) tenantCuts(ctx context.Context, tenant string, step reclaimStep, band Band, adv StorageAdvanced, now time.Time, siteBefore time.Time) map[string]time.Time {
	owners, err := store.LayeredOwners(ctx, m.opt.Store.Q(), settings.StorageEvictDays, settings.StorageEvictDaysElevated, settings.StorageArchiveDays, settings.StorageArchiveDaysHigh)
	if err != nil {
		m.log.Warn("could not list the tenants with days of their own", "error", err)
		return nil
	}
	out := map[string]time.Time{}
	for _, o := range owners {
		if o[0] != store.LayeredTenant && o[0] != store.LayeredSite {
			continue
		}
		if tenant != "" && o[1] != tenant {
			continue
		}
		n := m.slowDays(step, band, step.daysFor(m.daysOf(ctx, o[1], adv), band))
		if n <= 0 {
			continue
		}
		if at := now.Add(-time.Duration(n) * 24 * time.Hour); at.After(siteBefore) {
			out[o[1]] = at
		}
	}
	return out
}

// candidates are the spaces a round looks at: the idle ones, cut by the site's
// days and the tenants' own, at most roundBatch. A round goes on after the last space
// of the round before, and starts again with the coldest once it came to the end,
// so that spaces that cannot be reclaimed do not keep the others from their turn.
// looked is called when the round is through with them; one that was stopped is
// repeated.
func (m *Manager) candidates(ctx context.Context, step reclaimStep, band Band, adv StorageAdvanced) (cands []store.Idle, looked func(), err error) {
	m.ev.mu.Lock()
	limit, after := m.ev.batch, m.ev.after[step.archive]
	m.ev.mu.Unlock()
	if limit <= 0 {
		limit = roundBatch
	}
	cands, err = m.candidatesIn(ctx, "", step, band, adv, after, limit)
	if err == nil && len(cands) == 0 && after != nil {
		cands, err = m.candidatesIn(ctx, "", step, band, adv, nil, limit)
	}
	return cands, func() {
		var last *store.Idle
		if len(cands) == limit {
			last = &cands[limit-1]
		}
		m.ev.mu.Lock()
		defer m.ev.mu.Unlock()
		if m.ev.after == nil {
			m.ev.after = map[bool]*store.Idle{}
		}
		m.ev.after[step.archive] = last
	}, err
}

// candidatesIn are the idle spaces of one tenant ("": every tenant's) that
// follow after (nil: from the coldest).
func (m *Manager) candidatesIn(ctx context.Context, tenant string, step reclaimStep, band Band, adv StorageAdvanced, after *store.Idle, limit int) ([]store.Idle, error) {
	now := m.opt.Now()
	protect := now.Add(-time.Duration(adv.ProtectHours) * time.Hour)
	days := m.slowDays(step, band, step.daysFor(dayRules{adv.EvictDays, adv.EvictDaysElevated, adv.ArchiveDays, adv.ArchiveDaysHigh}, band))
	before := now
	if days > 0 {
		before = now.Add(-time.Duration(days) * 24 * time.Hour)
	} else {
		// No days of the site's own: only a tenant that set some has spaces to look at.
		before = time.Time{}
	}
	return store.IdleSpaces(ctx, m.opt.Store.Q(), store.IdleQuery{
		Archive: step.archive, Before: before, ProtectBefore: protect,
		TenantBefore: m.tenantCuts(ctx, tenant, step, band, adv, now, before), TenantID: tenant, After: after, Limit: limit,
	})
}

// ArchiveRound is one round of archiving at the present band (step 5): the
// coldest spaces not opened for archiveDaysHigh days from the high band up,
// archiveDays below it. A space that is open, used or restored within
// protectHours, pinned, exempt, kept, local or small is never chosen.
func (m *Manager) ArchiveRound(ctx context.Context) error {
	_, _, err := m.archiveRound(ctx)
	return err
}

func (m *Manager) archiveRound(ctx context.Context) (spaces int, bytes int64, err error) {
	if m.single != nil {
		return 0, 0, nil
	}
	adv := m.Storage().Advanced
	band := m.Band()
	cands, looked, err := m.candidates(ctx, stepArchive, band, adv)
	if err != nil {
		return 0, 0, err
	}
	for _, c := range m.rank(ctx, stepArchive, cands, band, adv, 0) {
		if ctx.Err() != nil {
			return spaces, bytes, ctx.Err()
		}
		freed, err := m.Archive(ctx, c.ID, ArchiveOptions{By: ByController})
		switch {
		case err == nil:
			spaces++
			bytes += freed
			m.noteReclaim(Reclaim{At: m.opt.Now(), Step: StepArchive, SpaceID: c.ID, SpaceName: c.Name, Bytes: freed})
		case errors.Is(err, ErrBusy), errors.Is(err, ErrNotEvictable), errors.Is(err, ErrArchiveNeedsRemote):
			m.log.Debug("a space is not archived now", "space", c.ID, "why", err.Error())
		default:
			if ctx.Err() == nil {
				m.log.Warn("could not archive a space", "space", c.ID, "error", err)
			}
		}
	}
	looked()
	return spaces, bytes, nil
}
