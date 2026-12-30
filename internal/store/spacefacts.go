package store

// What a space is and where it lives, kept with the space (milestone 3.5, part 4;
// docs/api.md, "Storage management"), and what a person is, kept with their usage
// row. Every list and the summary of the storage administration read these
// columns; nothing on a request walks a disk, a repository or a table.

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// Where a space's bytes live (spaces.location). The quotas count what is stored
// with us and nothing else (docs/design/milestones/phase-3-storage.md, "One item 3.1 left open, to be settled here"):
//
//   - LocationServer: only on this server (a space without a remote). Counted
//     in full.
//   - LocationOwn: the remote belongs to the person (a repository of their own,
//     reached with their token, key or connection). Shown, never counted; the
//     clone and index the server keeps for it are the pressure controller's.
//   - LocationTenant: the remote is the tenant's own storage target (3.6).
//     Shown, never counted.
//   - LocationSite: the repository is in the site's storage organisation (3.6).
//     Counted, from the size the provider's API reports (never by downloading).
//
// 3.6 adds the last two by changing locationOf and sizing the "site" spaces from
// the provider (SetSiteSize); nothing else here needs to learn about them.
const (
	LocationServer = "server"
	LocationOwn    = "own"
	LocationTenant = "tenant"
	LocationSite   = "site"
)

// LocationCounts reports whether a space at this location counts toward quotas.
func LocationCounts(location string) bool {
	return location == LocationServer || location == LocationSite
}

// locationOf is where a space lives, given where its remote goes through ("" for
// no remote; see remoteViaSQL). This is the seam of 3.6: the storage mode of
// the space or its tenant, and the site's storage organisation, decide here.
func locationOf(remoteVia string, site bool) string {
	switch {
	case remoteVia == "":
		return LocationServer
	case site:
		return LocationSite
	}
	return LocationOwn
}

// The storage modes of a space (spaces.storage_mode): where the space's content
// is kept, as 3.6's moves speak of it.
const (
	ModeServer = "server"
	ModeOwn    = "own"
	ModeTenant = "tenant"
	ModeSite   = "site"
)

// modeOf is the storage mode of a space, given where its remote goes through,
// the storage target the remote was made at ("" for none) and whether that
// target is the site's: no remote is the server, a remote made at a target is
// the tenant's (the site's when the target is), any other is the person's own.
func modeOf(remoteVia, target string, site bool) string {
	switch {
	case remoteVia == "":
		return ModeServer
	case target != "" && site:
		return ModeSite
	case target != "":
		return ModeTenant
	}
	return ModeOwn
}

// storageModeSQL is modeOf for SQL, given the SQL of remote_via, of the content
// remote's target and of whether it is the site's. Keep the two in step.
func storageModeSQL(via, target, site string) string {
	return `(CASE WHEN ` + via + ` = '' THEN '` + ModeServer + `' WHEN ` + target + ` <> '' AND ` + site + ` <> 0 THEN '` + ModeSite + `' WHEN ` + target + ` <> '' THEN '` + ModeTenant + `' ELSE '` + ModeOwn + `' END)`
}

// remoteSiteSQL is 1 when the space's content remote was made at a target of the
// site (0 otherwise), with the space's id column at id.
func remoteSiteSQL(id string) string {
	return `COALESCE((SELECT 1 FROM remotes r JOIN storage_targets t ON t.id = r.target_id WHERE r.space_id = ` + id + ` AND r.role = 'content' AND r.url <> '' AND t.owner = 'site'), 0)`
}

// remoteTargetSQL is the storage target the space's content remote was made at
// (” for none), with the space's id column at id.
func remoteTargetSQL(id string) string {
	return `COALESCE((SELECT r.target_id FROM remotes r WHERE r.space_id = ` + id + ` AND r.role = 'content' AND r.url <> ''), '')`
}

// remoteViaSQL is how a space follows its remote: "" when it follows none, the
// provider of a connection, or "git" for a plain address. It is the SQL of
// spaces.remote_via, with the space's id column at id.
func remoteViaSQL(id string) string {
	return `COALESCE((SELECT CASE WHEN r.cred_type = 'connection' THEN r.provider ELSE 'git' END FROM remotes r WHERE r.space_id = ` + id + ` AND r.role = 'content' AND r.url <> ''), '')`
}

func remoteStateSQL(id string) string {
	return `COALESCE((SELECT r.state FROM remotes r WHERE r.space_id = ` + id + ` AND r.role = 'content' AND r.url <> ''), '')`
}

// settleDerived sets the columns of a space that follow its remote (remote_via,
// remote_state, location) from the remotes table, and, when the space started or
// stopped counting, its counted bytes: what the last measurement found for a
// space that counts, nothing for one that does not. It writes only what changed.
func settleDerived(ctx context.Context, q Q, id string) error {
	var oldLoc, oldVia, oldState, via, state, oldMode, oldTarget, target string
	var oldBytes, oldAssets, assetSize, disk int64
	var site int
	var size sql.NullInt64
	err := q.QueryRow(ctx, `SELECT location, remote_via, remote_state, usage_bytes, usage_assets, asset_size, disk_bytes, size_bytes, storage_mode, storage_target, `+remoteViaSQL("spaces.id")+`, `+remoteStateSQL("spaces.id")+`, `+remoteTargetSQL("spaces.id")+`, `+remoteSiteSQL("spaces.id")+` FROM spaces WHERE id = ?`, id).
		Scan(&oldLoc, &oldVia, &oldState, &oldBytes, &oldAssets, &assetSize, &disk, &size, &oldMode, &oldTarget, &via, &state, &target, &site)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	loc, bytes, assets := locationOf(via, site != 0), oldBytes, oldAssets
	if LocationCounts(loc) != LocationCounts(oldLoc) {
		// Attachments on the disk count wherever the text is.
		bytes, assets = disk, disk
		if LocationCounts(loc) {
			bytes = max(size.Int64, disk)
			if loc == LocationServer {
				assets = assetSize
			}
		}
	}
	mode := modeOf(via, target, site != 0)
	if loc == oldLoc && via == oldVia && state == oldState && bytes == oldBytes && assets == oldAssets && mode == oldMode && target == oldTarget {
		return nil
	}
	if _, err = q.Exec(ctx, `UPDATE spaces SET location = ?, remote_via = ?, remote_state = ?, usage_bytes = ?, usage_assets = ?, storage_mode = ?, storage_target = ? WHERE id = ?`, loc, via, state, bytes, assets, mode, target, id); err != nil {
		return err
	}
	if bytes != oldBytes {
		// The space started or stopped counting: the quotas look at its owner and tenant again once this commits.
		return noteTouched(ctx, q, id)
	}
	return nil
}

// --- what a person is -----------------------------------------------------------

// activeEvery is the least time between two writes of a person's last_active.
const activeEvery = time.Hour

// maxNoted bounds the memory of who was written recently.
const maxNoted = 200_000

type noted struct {
	mu     sync.Mutex
	active map[string]int64 // person -> the last_active written (ms)
	// prior is what last_active was before the person's latest write of it (ms,
	// 0: never): "when they were here before this visit", which the write itself
	// has overwritten by the time a request asks (see PriorActive).
	prior map[string]int64
	// counted holds, for a person and a tenant (id, NUL, tenant), the start of
	// the UTC day they were last counted active in it (ms).
	counted map[string]int64
	wrote   map[string]bool // people whose first_write is known to be set
	busy    map[string]bool // people whose first_write is being written
}

// NoteActive records that a session or a token of the person was used, acting
// in tenant ("" for none, such as a sign-in): at most one write an hour for
// each person (the time of the last write is held in memory, and a write is
// skipped while it is recent and on the same UTC day). The usage rows carry a
// copy, so the list of people is one index. The first note of a UTC day counts
// the person as active that day for the server (activeAccounts).
//
// The first note of a day in a tenant counts the person as active in that tenant
// (activePeople) when it is one of the tenant's people: an active member of an
// organisation, or, in the personal home, someone of no organisation. Each
// person and tenant is remembered in memory for the day, and the row of usage
// of the person in the tenant holds the day it was last counted (active_day),
// so that a restart, or a second process, counts no one twice. That is at most
// one more statement per person per tenant per day (and the add to the day's
// row when it counted), in the transaction of the hourly note when that one is
// due, else in one of its own; a note within the hour in a tenant already
// counted that day is a lookup in memory.
func (s *Store) NoteActive(ctx context.Context, userID, tenant string, at time.Time) error {
	dayStart := at.UTC().Truncate(24 * time.Hour).UnixMilli()
	key := userID + "\x00" + tenant
	s.people.mu.Lock()
	last, ok := s.people.active[userID]
	touch := !ok || at.UnixMilli()-last >= activeEvery.Milliseconds() || last < dayStart
	count := tenant != "" && s.people.counted[key] < dayStart
	if !touch && !count {
		s.people.mu.Unlock()
		return nil
	}
	if touch {
		if s.people.active == nil || len(s.people.active) >= maxNoted {
			s.people.active = map[string]int64{}
		}
		s.people.active[userID] = at.UnixMilli()
	}
	if count {
		if s.people.counted == nil {
			s.people.counted = map[string]int64{}
		}
		if len(s.people.counted) >= maxNoted {
			// Earlier days go first: they decide nothing any more. Only a day with more pairs than the map
			// holds starts it again (each then costs one update that changes nothing).
			for k, d := range s.people.counted {
				if d < dayStart {
					delete(s.people.counted, k)
				}
			}
			if len(s.people.counted) >= maxNoted {
				s.people.counted = map[string]int64{}
			}
		}
		s.people.counted[key] = dayStart
	}
	s.people.mu.Unlock()
	day := UsageDay(at)
	prev, err := s.noteActiveTx(ctx, userID, tenant, at, dayStart, day, touch, count)
	if err == nil && prev != nil {
		s.people.mu.Lock()
		if s.people.prior == nil || len(s.people.prior) >= maxNoted {
			s.people.prior = map[string]int64{}
		}
		s.people.prior[userID] = *prev
		s.people.mu.Unlock()
	}
	if err != nil && count {
		// Not counted after all: the next request tries again.
		s.people.mu.Lock()
		if s.people.counted[key] == dayStart {
			delete(s.people.counted, key)
		}
		s.people.mu.Unlock()
	}
	return err
}

// ForgetNotedActive drops what NoteActive remembers in memory, as a restart does; for tests.
func (s *Store) ForgetNotedActive() {
	s.people.mu.Lock()
	s.people.active, s.people.counted, s.people.prior = nil, nil, nil
	s.people.mu.Unlock()
}

// PriorActive is when the person was last active before their latest visit: the
// value last_active held when NoteActive last wrote it (zero for a person never
// seen before). ok is false when this process has not written it, as after a
// restart before the person's first request.
func (s *Store) PriorActive(userID string) (at time.Time, ok bool) {
	s.people.mu.Lock()
	defer s.people.mu.Unlock()
	v, ok := s.people.prior[userID]
	if !ok {
		return time.Time{}, false
	}
	if v <= 0 {
		return time.Time{}, true
	}
	return fromMS(v), true
}

// noteActiveTx returns what last_active was before the write, when it wrote it.
func (s *Store) noteActiveTx(ctx context.Context, userID, tenant string, at time.Time, dayStart int64, day string, touch, count bool) (prior *int64, err error) {
	err = s.Tx(ctx, func(q Q) error {
		prior = nil
		if touch {
			gone, prev, err := touchActive(ctx, q, userID, at, dayStart, day)
			if err != nil || gone {
				return err
			}
			prior = prev
		}
		if !count {
			return nil
		}
		// The update repeats the test of the day, so two notes that both found it
		// not counted (two processes) cannot both count it.
		cond, args := InTenant(tenant).activePerson("id")
		res, err := q.Exec(ctx, `UPDATE usage SET active_day = ? WHERE kind = 'user' AND id = ? AND tenant_id = ? AND active_day < ? AND `+cond,
			append([]any{dayStart, userID, tenant, dayStart}, args...)...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return AddUsageDaily(ctx, q, tenant, day, UsageKeyActivePeople, 1)
	})
	if err != nil {
		prior = nil
	}
	return prior, err
}

// touchActive is the hourly part of NoteActive: the person's last use, its copy
// on their usage rows, and on the first note of the day the server's count.
// gone is a person who is not there (deleted, or no such account); wrote is what
// last_active was (0: never) when this call changed it, nil when it did not.
func touchActive(ctx context.Context, q Q, userID string, at time.Time, dayStart int64, day string) (gone bool, wrote *int64, err error) {
	var prev sql.NullInt64
	if err := q.QueryRow(ctx, `SELECT last_active FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&prev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil, nil
		}
		return false, nil, err
	}
	// The update repeats the test, so two notes of one person that both read
	// the old time cannot both win: only the one that changed the row counts.
	res, err := q.Exec(ctx, `UPDATE users SET last_active = ? WHERE id = ? AND deleted_at IS NULL AND (last_active IS NULL OR last_active < ? OR last_active < ?)`,
		ms(at), userID, ms(at)-activeEvery.Milliseconds(), dayStart)
	if err != nil {
		return false, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil, nil
	}
	before := prev.Int64 // 0 when it was NULL
	wrote = &before
	if _, err := q.Exec(ctx, `UPDATE usage SET last_active = ? WHERE kind = 'user' AND id = ?`, ms(at), userID); err != nil {
		return false, nil, err
	}
	if prev.Valid && prev.Int64 >= dayStart {
		return false, wrote, nil // already counted today
	}
	return false, wrote, AddSiteUsageDaily(ctx, q, day, SiteKeyActiveAccounts, 1)
}

// NoteWrite records that the person changed something in a space. The first time
// sets users.first_write and works out whether they are still dormant; after
// that it is a lookup in memory.
func (s *Store) NoteWrite(ctx context.Context, userID string, at time.Time) error {
	s.people.mu.Lock()
	if s.people.wrote[userID] || s.people.busy[userID] {
		s.people.mu.Unlock()
		return nil
	}
	if s.people.busy == nil {
		s.people.busy = map[string]bool{}
	}
	s.people.busy[userID] = true
	s.people.mu.Unlock()
	err := s.Tx(ctx, func(q Q) error {
		res, err := q.Exec(ctx, `UPDATE users SET first_write = ? WHERE id = ? AND first_write IS NULL AND deleted_at IS NULL`, ms(at), userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return addUsage(ctx, q, usageDelta{kind: UsageUser, id: userID, tenant: DefaultTenantID, refresh: true})
	})
	s.people.mu.Lock()
	delete(s.people.busy, userID)
	s.people.mu.Unlock()
	if err != nil {
		return err
	}
	s.people.mu.Lock()
	if s.people.wrote == nil || len(s.people.wrote) >= maxNoted {
		s.people.wrote = map[string]bool{}
	}
	s.people.wrote[userID] = true
	s.people.mu.Unlock()
	return nil
}

// hasConnectionSQL is the condition that a person has a connection: a repository
// link (a row of linked_accounts that holds tokens or lost them: not a sign-in
// only). id is the SQL of their id.
func hasConnectionSQL(id string) string {
	return `EXISTS (SELECT 1 FROM linked_accounts la WHERE la.user_id = ` + id + ` AND (la.access_enc <> '' OR la.state <> 'ok'))`
}

// settleConnected makes the person's usage row say whether they have a
// connection (a GitHub authorization, any provider of 2.7b), and the tenant's
// count with it. Call it in the transaction that adds or removes a connection.
//
// Two such transactions for one person (a GitHub disconnect beside another
// provider's connect) must not each decide from a view without the other's
// change. On PostgreSQL the usage row is locked first, in a statement of its own,
// so the look at the connections below takes its snapshot only once any other
// transaction that held the row has committed. SQLite has one writer at a time.
func settleConnected(ctx context.Context, q Q, userID string) error {
	read := func() (have, want int64, found bool, err error) {
		err = q.QueryRow(ctx, `SELECT u.connected, CASE WHEN `+hasConnectionSQL("u.id")+` THEN 1 ELSE 0 END
			FROM usage u WHERE u.kind = 'user' AND u.id = ? AND u.tenant_id = ?`, userID, DefaultTenantID).Scan(&have, &want)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, nil
		}
		return have, want, err == nil, err
	}
	// The locks are taken before the first look, even when nothing will be
	// written: a connection change that finds the row right still has to hold
	// the person's row, or a disconnect beside it decides from a view without
	// it (TestConnectedHoldsWhenADisconnectRacesAConnect fails when it does not).
	// The home's row first (see addUsage), then the person's.
	if err := lockHomeFor(ctx, q, userID); err != nil {
		return err
	}
	if isPostgres(q) {
		var one int
		err := q.QueryRow(ctx, `SELECT 1 FROM usage WHERE kind = 'user' AND id = ? AND tenant_id = ? FOR UPDATE`, userID, DefaultTenantID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	have, want, found, err := read()
	if err != nil || !found || have == want {
		return err
	}
	c, err := countedIn(ctx, q, userID)
	if err != nil {
		return err
	}
	return addUsage(ctx, q, append(c.deltas(0, want-have, 0), usageDelta{kind: UsageUser, id: userID, tenant: DefaultTenantID, connected: want - have})...)
}

// personFlags are what a person's usage row says of them that a tenant's row
// sums: whether they are connected and whether they are dormant. A person who
// leaves the tenant's people (a deletion) takes them out of the tenant's row;
// one who comes back puts them in.
func personFlags(ctx context.Context, q Q, userID string) (connected, dormant int64, err error) {
	err = q.QueryRow(ctx, `SELECT connected, dormant FROM usage WHERE kind = 'user' AND id = ? AND tenant_id = ?`, userID, DefaultTenantID).Scan(&connected, &dormant)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return
}

// settleRestored is settleDerived for a space just put back, whose row came from
// the recycle bin's copy: the tenant's row already holds what the copy said, and
// takes the difference if the remote row did not come back as it was.
func settleRestored(ctx context.Context, q Q, id string) error {
	before, err := readSpaceUsage(ctx, q, id)
	if err != nil {
		return err
	}
	if err := settleDerived(ctx, q, id); err != nil {
		return err
	}
	after, err := readSpaceUsage(ctx, q, id)
	if err != nil {
		return err
	}
	return addUsage(ctx, q, after.changed(before)...)
}

// locationSQL is locationOf for the SQL of the daily recount: where a space
// lives, given the SQL of its remote_via. Keep the two in step.
func locationSQL(via, site string) string {
	return `(CASE WHEN ` + via + ` = '' THEN '` + LocationServer + `' WHEN ` + site + ` <> 0 THEN '` + LocationSite + `' ELSE '` + LocationOwn + `' END)`
}

// settleSpaceFacts puts the columns that follow the remote right for every
// space that has them wrong (each is one statement over the spaces that differ),
// and the counted bytes of the spaces that do not count to nothing. It reports
// how many spaces it changed. It is the first step of the daily recount.
func settleSpaceFacts(ctx context.Context, q Q) (int, error) {
	via, state, target, site := remoteViaSQL("spaces.id"), remoteStateSQL("spaces.id"), remoteTargetSQL("spaces.id"), remoteSiteSQL("spaces.id")
	mode := storageModeSQL(via, target, site)
	loc := locationSQL(via, site)
	// A space that goes back to where its bytes count (server) counts what it was
	// last measured at, as the change of its remote does; the SET list reads the
	// columns as they were.
	res, err := q.Exec(ctx, `UPDATE spaces SET remote_via = `+via+`, remote_state = `+state+`, location = `+loc+`,
		storage_mode = `+mode+`, storage_target = `+target+`,
		usage_bytes = CASE WHEN `+loc+` IN ('`+LocationServer+`', '`+LocationSite+`') AND location NOT IN ('`+LocationServer+`', '`+LocationSite+`') THEN COALESCE(size_bytes, disk_bytes) ELSE usage_bytes END,
		usage_assets = CASE WHEN `+loc+` = '`+LocationServer+`' AND location NOT IN ('`+LocationServer+`', '`+LocationSite+`') THEN asset_size ELSE usage_assets END
		WHERE remote_via <> `+via+` OR remote_state <> `+state+` OR location <> `+loc+` OR storage_mode <> `+mode+` OR storage_target <> `+target)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	res, err = q.Exec(ctx, `UPDATE spaces SET usage_bytes = disk_bytes, usage_assets = disk_bytes WHERE (usage_bytes <> disk_bytes OR usage_assets <> disk_bytes) AND location NOT IN ('`+LocationServer+`', '`+LocationSite+`')`)
	if err != nil {
		return 0, err
	}
	m, _ := res.RowsAffected()
	return int(n + m), nil
}

// SpaceStoresBytes says whether what is put into a space counts toward the quotas
// (docs/api.md, "Quotas"): its content lives where bytes are counted and, for an
// attachment, so do the attachments (an attachment repository of the person's own or
// the tenant's is not counted). One row of the space and its two remotes.
func SpaceStoresBytes(ctx context.Context, q Q, spaceID string, attachment bool) (bool, error) {
	var loc string
	var assets, site, disk int
	err := q.QueryRow(ctx, `SELECT s.location, CASE WHEN s.attachments = 'disk' THEN 1 ELSE 0 END,
		COALESCE((SELECT 1 FROM remotes r WHERE r.space_id = s.id AND r.role = 'assets' AND r.url <> ''), 0),
		COALESCE((SELECT 1 FROM remotes r JOIN storage_targets t ON t.id = r.target_id WHERE r.space_id = s.id AND r.role = 'assets' AND r.url <> '' AND t.owner = 'site'), 0)
		FROM spaces s WHERE s.id = ?`, spaceID).Scan(&loc, &disk, &assets, &site)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if disk != 0 && attachment {
		return true, nil
	}
	return LocationCounts(loc) && (!attachment || assets == 0 || site != 0), nil
}
