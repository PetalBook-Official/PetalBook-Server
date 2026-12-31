package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Usage (milestone 3.3, docs/api.md "Quotas"): what each person and each tenant
// use, kept as one row of the usage table apiece so that reading anyone's usage
// is a primary-key lookup, never a walk.
//
// How the rows stay right, and what each costs:
//
//   - A space counts for its tenant from the moment it is made, and for its
//     first owner (the earliest owner membership) from the moment it has one.
//     The statements that change a space, a member or a measurement adjust the
//     rows by the difference, in the transaction that changes the thing, so a
//     crash cannot leave a half: two upserts, no scan.
//   - spaces.usage_user remembers whom a space is counted for, so that a change
//     of the first owner moves exactly what was added, whatever happened to the
//     measurements in between (settleOwner).
//   - Bytes and pages are what the background measurement last found
//     (RecordMeasurement): the difference to the space's previous values is
//     added to its owner's row and its tenant's.
//   - Whatever drifts anyway (a crash between two transactions, a hand-edited
//     database) is put right once a day by RecountUsage: one grouped query per
//     table, and an update of the rows that differ.
//
// Row locks are taken in a fixed order (the rows sorted by kind and id, after
// the space's own row), so two transactions on PostgreSQL cannot wait for each
// other's rows.

// The kinds of usage rows.
const (
	UsageUser   = "user"
	UsageTenant = "tenant"
)

// Usage is one row of the usage table.
type Usage struct {
	Kind, ID, TenantID string
	Spaces, Bytes      int64
	// Assets is the attachments' part of Bytes.
	Assets        int64
	Pages, People int64
	// Over lists the quotas the row was last found to be over, Near those it is
	// at 80 % of or more and not over.
	Over, Near []string
	// Measured is when a measurement last changed the row (zero: never).
	Measured time.Time
}

type usageDelta struct {
	kind, id, tenant             string
	spaces, bytes, pages, people int64
	assets                       int64
	// orgPeople and orgDormant are the default tenant's row's count of the
	// accounts in an organisation (see the schema).
	orgPeople, orgDormant int64
	measured              int64 // Unix milliseconds, 0: not a measurement

	// What 3.5 part 4 adds (docs/api.md, "Measurements this adds").
	held, remote, partial, evicted, archived, pinned int64
	connected, dormant                               int64
	// created is the person's creation time, written when their row is made.
	created int64
	// refresh asks for the person's dormant flag to be worked out again once the
	// deltas are in (it is also done for any delta that moves remote or connected).
	refresh bool
	// exact says the delta is the difference to what the rows should hold (the
	// recount's), dormancy included: it asks for no flag to be worked out again.
	exact bool
}

// key is the row: a tenant's is its id; a person's is under the tenant the
// spaces it counts are in.
func (d usageDelta) key() string {
	if d.kind == UsageUser {
		return d.kind + "\x00" + d.id + "\x00" + d.tenant
	}
	return d.kind + "\x00" + d.id
}

// lessRow orders the rows of a transaction: the default tenant's first (the
// personal home's count is what an organisation's membership moves with its
// own, always in that order), then by key.
func lessRow(a, b usageDelta) bool {
	ah, bh := a.kind == UsageTenant && a.id == DefaultTenantID, b.kind == UsageTenant && b.id == DefaultTenantID
	if ah != bh {
		return ah
	}
	return a.key() < b.key()
}

// merge adds the counters of o to d (the same row).
func (d *usageDelta) merge(o usageDelta) {
	d.spaces, d.bytes, d.pages, d.people = d.spaces+o.spaces, d.bytes+o.bytes, d.pages+o.pages, d.people+o.people
	d.assets += o.assets
	d.orgPeople, d.orgDormant, d.created = d.orgPeople+o.orgPeople, d.orgDormant+o.orgDormant, max(d.created, o.created)
	d.held, d.remote, d.partial, d.evicted = d.held+o.held, d.remote+o.remote, d.partial+o.partial, d.evicted+o.evicted
	d.archived, d.pinned, d.connected = d.archived+o.archived, d.pinned+o.pinned, d.connected+o.connected
	d.dormant += o.dormant
	if o.measured > 0 {
		d.measured = o.measured
	}
	d.refresh = d.refresh || o.refresh
	d.exact = d.exact || o.exact
}

// addUsage applies deltas, the rows in a fixed order (lessRow). A row that does
// not exist yet is made. A person's row is the one of the tenant the spaces it
// counts are in; what is the person's own (connected, dormant) is moved on every
// row of theirs. A person whose remote spaces or connection changed has their
// dormant flag worked out again afterwards, and the count of every tenant they
// are counted in with it (those tenants' rows are taken with the others, so the
// order of locks stays one).
//
// The order of the usage rows a transaction takes, everywhere, is: the personal
// home's row, then an organisation's, then a person's (lessRow orders what one
// call writes). A transaction that may take the home's row after another usage
// row therefore takes it first (lockHomeFor): a change of memberships, of who is
// counted (countPerson), of a connection, and a new space; and this call does
// before it reads where a person is counted, when it will.
func addUsage(ctx context.Context, q Q, ds ...usageDelta) error {
	for _, d := range ds {
		if d.kind == UsageUser && !d.exact && (d.remote != 0 || d.connected != 0 || d.refresh) {
			if err := lockHomeFor(ctx, q, d.id); err != nil {
				return err
			}
			break
		}
	}
	byKey := map[string]*usageDelta{}
	var list []usageDelta
	for _, d := range ds {
		if p := byKey[d.key()]; p != nil {
			p.merge(d)
			continue
		}
		d := d
		byKey[d.key()] = &d
	}
	for _, p := range byKey {
		list = append(list, *p)
	}
	for _, d := range list {
		if d.kind == UsageUser && !d.exact && (d.remote != 0 || d.connected != 0 || d.refresh) {
			c, err := countedIn(ctx, q, d.id)
			if err != nil {
				return err
			}
			for _, t := range c.deltas(0, 0, 0) {
				if byKey[t.key()] == nil {
					t := t
					byKey[t.key()] = &t
					list = append(list, t)
				}
			}
		}
	}
	sort.Slice(list, func(i, j int) bool { return lessRow(list[i], list[j]) })
	for _, d := range list {
		connected, dormant := d.connected, d.dormant
		if d.kind == UsageUser {
			connected, dormant = 0, 0 // the person's own: on all their rows, below
			if d.tenant != DefaultTenantID {
				// A row made now takes what is theirs from the home's.
				if err := ensureUserRow(ctx, q, d.tenant, d.id); err != nil {
					return err
				}
			}
		}
		args := []any{d.kind, d.id, d.tenant, d.spaces, d.bytes, d.assets, d.pages, d.people, d.orgPeople, d.orgDormant, d.measured, d.held, d.remote, d.partial, d.evicted, d.archived, d.pinned, connected, dormant, d.created}
		if _, err := q.Exec(ctx, `INSERT INTO usage(kind, id, tenant_id, spaces, bytes, assets, pages, people, org_people, org_dormant, measured, held_bytes, remote_spaces, partial_spaces, evicted_spaces, archived_spaces, pinned_spaces, connected, dormant, created)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (kind, id, tenant_id) DO UPDATE SET spaces = usage.spaces + excluded.spaces, bytes = usage.bytes + excluded.bytes, assets = usage.assets + excluded.assets,
				pages = usage.pages + excluded.pages, people = usage.people + excluded.people,
				org_people = usage.org_people + excluded.org_people, org_dormant = usage.org_dormant + excluded.org_dormant,
				held_bytes = usage.held_bytes + excluded.held_bytes, remote_spaces = usage.remote_spaces + excluded.remote_spaces,
				partial_spaces = usage.partial_spaces + excluded.partial_spaces, evicted_spaces = usage.evicted_spaces + excluded.evicted_spaces,
				archived_spaces = usage.archived_spaces + excluded.archived_spaces, pinned_spaces = usage.pinned_spaces + excluded.pinned_spaces,
				connected = usage.connected + excluded.connected, dormant = usage.dormant + excluded.dormant,
				measured = CASE WHEN excluded.measured > 0 THEN excluded.measured ELSE usage.measured END`,
			args...); err != nil {
			return err
		}
	}
	for _, d := range list {
		if d.kind == UsageUser && !d.exact && (d.connected != 0 || d.dormant != 0) {
			if _, err := q.Exec(ctx, `UPDATE usage SET connected = connected + ?, dormant = dormant + ? WHERE kind = 'user' AND id = ?`, d.connected, d.dormant, d.id); err != nil {
				return err
			}
		}
	}
	for _, d := range list {
		if d.kind == UsageUser && !d.exact && (d.remote != 0 || d.connected != 0 || d.refresh) {
			if err := refreshDormant(ctx, q, d.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// dormantNow is the SQL of whether the person whose home row of usage is u is
// dormant: registered, never changed anything, follows no remote (in any
// tenant), has no connection.
const dormantNow = `(CASE WHEN (SELECT COALESCE(SUM(r.remote_spaces), 0) FROM usage r WHERE r.kind = 'user' AND r.id = u.id) = 0 AND u.connected = 0
	AND NOT EXISTS (SELECT 1 FROM users p WHERE p.id = u.id AND p.first_write IS NOT NULL) THEN 1 ELSE 0 END)`

// refreshDormant works out a person's dormant flag again (the home row says
// what it was), puts it on every row of theirs, and moves the count of every
// place they are counted in by the difference. Those rows are already locked by
// the caller (addUsage).
func refreshDormant(ctx context.Context, q Q, userID string) error {
	var old, now int64
	err := q.QueryRow(ctx, `SELECT u.dormant, `+dormantNow+` FROM usage u WHERE u.kind = 'user' AND u.id = ? AND u.tenant_id = ?`, userID, DefaultTenantID).Scan(&old, &now)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && old == now) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE usage SET dormant = ? WHERE kind = 'user' AND id = ?`, now, userID); err != nil {
		return err
	}
	c, err := countedIn(ctx, q, userID)
	if err != nil {
		return err
	}
	return addUsage(ctx, q, c.deltas(0, 0, now-old)...)
}

// usageOfNewUser is what InsertUser adds: the person's own row (dormant until
// they do something), and one more person in the personal home (an account an
// organisation makes leaves the home's people when its membership is added).
func usageOfNewUser(ctx context.Context, q Q, id, tenant string, created time.Time) error {
	return addUsage(ctx, q,
		usageDelta{kind: UsageUser, id: id, tenant: tenant, created: ms(created), refresh: true},
		usageDelta{kind: UsageTenant, id: tenant, tenant: tenant, people: 1})
}

// counted is where a person is counted: the personal home when they have no
// active membership of an organisation (home), and each organisation they have
// one in. A suspended membership does not count a person in its organisation,
// and does not take them out of the home.
type counted struct {
	home bool
	orgs []string
}

// countedIn reads where a live person is counted.
func countedIn(ctx context.Context, q Q, id string) (counted, error) {
	orgs, err := strCol(ctx, q, `SELECT tenant_id FROM tenant_members WHERE user_id = ? AND tenant_id <> ? AND state = 'active' ORDER BY tenant_id`, id, DefaultTenantID)
	return counted{home: len(orgs) == 0, orgs: orgs}, err
}

// deltas moves the people, connected and dormant counts of the places a person
// is counted in. The default tenant's row always takes it: as the home's own
// counts when the person is in the home, and as org_people and org_dormant when
// they are in an organisation (the site's whole is the two). The people and
// dormant of an organisation are its active memberships'.
func (c counted) deltas(people, connected, dormant int64) []usageDelta {
	d := usageDelta{kind: UsageTenant, id: DefaultTenantID, tenant: DefaultTenantID}
	if c.home {
		d.people, d.connected, d.dormant = people, connected, dormant
	} else {
		d.orgPeople, d.orgDormant = people, dormant
	}
	ds := []usageDelta{d}
	for _, t := range c.orgs {
		ds = append(ds, usageDelta{kind: UsageTenant, id: t, tenant: t, people: people, connected: connected, dormant: dormant})
	}
	return ds
}

// countPerson moves the people, connected and dormant counts of every place a
// person is counted in (a deleted person leaves them, a restored one comes
// back).
func countPerson(ctx context.Context, q Q, id string, people, connected, dormant int64) error {
	if err := lockHomeFor(ctx, q, id); err != nil {
		return err
	}
	c, err := countedIn(ctx, q, id)
	if err != nil {
		return err
	}
	return addUsage(ctx, q, c.deltas(people, connected, dormant)...)
}

// usageOfNewSpace is what InsertSpace adds: one more space of the tenant. The
// person it is counted for comes with its first owner (settleOwner).
func usageOfNewSpace(ctx context.Context, q Q, tenant string) error {
	if err := lockHomeFor(ctx, q, ""); err != nil { // before the tenant's row, see addUsage
		return err
	}
	return addUsage(ctx, q, usageDelta{kind: UsageTenant, id: tenant, tenant: tenant, spaces: 1})
}

// spaceUsageRow is what a space contributes to the usage rows it is counted in:
// a tenant, and the person it is counted for. Every field but the two names is
// a number a row adds up.
type spaceUsageRow struct {
	tenant, user  string
	bytes, pages  int64
	assets        int64 // the attachments' part of bytes
	assetSize     int64 // the attachments' part of what the last measurement found
	held          int64
	remote        int64 // 1: it follows a remote
	partial       int64 // 1: a remote space whose clone is partial
	evicted       int64
	archived      int64
	pinned        int64
	location      string
	firstOwner    string
	hasFirstOwner bool
}

// heldSQL is the SQL of what the server holds for a space (3.1): the clone
// (nothing once it is evicted or archived), the attachments on the disk (which
// stay), and the index (nothing once it is
// archived), from the stored measurements. col adds a table alias to the
// columns.
func heldSQL(alias string) string {
	cs, sz, ix := alias+"cache_state", alias+"size_bytes", alias+"index_bytes"
	disk := alias + "disk_bytes"
	return `(CASE WHEN ` + cs + ` IN ('evicted', 'archived') THEN ` + disk + ` ELSE COALESCE(` + sz + `, ` + disk + `) END + CASE WHEN ` + cs + ` = 'archived' THEN 0 ELSE ` + ix + ` END)`
}

// flagSQL is the SQL of a 0/1 number a usage row counts, for a space.
func flagSQL(alias, what string) string {
	switch what {
	case "remote":
		return `(CASE WHEN ` + alias + `remote_via <> '' THEN 1 ELSE 0 END)`
	case "partial", "evicted", "archived":
		return `(CASE WHEN ` + alias + `remote_via <> '' AND ` + alias + `cache_state = '` + what + `' THEN 1 ELSE 0 END)`
	case "pinned":
		return `(CASE WHEN ` + alias + `pinned <> 0 THEN 1 ELSE 0 END)`
	}
	panic("flagSQL: " + what)
}

func readSpaceUsage(ctx context.Context, q Q, id string) (spaceUsageRow, error) {
	var r spaceUsageRow
	err := q.QueryRow(ctx, `SELECT tenant_id, usage_user, usage_bytes, usage_assets, asset_size, page_count, `+heldSQL("")+`, `+flagSQL("", "remote")+`, `+flagSQL("", "partial")+`,
		`+flagSQL("", "evicted")+`, `+flagSQL("", "archived")+`, `+flagSQL("", "pinned")+`, location FROM spaces WHERE id = ?`, id).
		Scan(&r.tenant, &r.user, &r.bytes, &r.assets, &r.assetSize, &r.pages, &r.held, &r.remote, &r.partial, &r.evicted, &r.archived, &r.pinned, &r.location)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// delta is the space's contribution to the row of kind and id, times sign (1
// adds the space, -1 takes it out).
func (r spaceUsageRow) delta(kind, id string, sign int64) usageDelta {
	return usageDelta{kind: kind, id: id, tenant: r.tenant, spaces: sign, bytes: sign * r.bytes, assets: sign * r.assets, pages: sign * r.pages,
		held: sign * r.held, remote: sign * r.remote, partial: sign * r.partial, evicted: sign * r.evicted, archived: sign * r.archived, pinned: sign * r.pinned}
}

// deltas are the contribution to the tenant and to the person the space is
// counted for.
func (r spaceUsageRow) deltas(sign int64) []usageDelta {
	ds := []usageDelta{r.delta(UsageTenant, r.tenant, sign)}
	if r.user != "" {
		ds = append(ds, r.delta(UsageUser, r.user, sign))
	}
	return ds
}

// changed is the difference from before to r, for the rows the space is counted
// in (the number of spaces does not change).
func (r spaceUsageRow) changed(before spaceUsageRow) []usageDelta {
	var ds []usageDelta
	for _, d := range r.deltas(1) {
		o := before.delta(d.kind, d.id, 1)
		d.spaces = 0
		d.bytes, d.assets, d.pages, d.held, d.remote = d.bytes-o.bytes, d.assets-o.assets, d.pages-o.pages, d.held-o.held, d.remote-o.remote
		d.partial, d.evicted, d.archived, d.pinned = d.partial-o.partial, d.evicted-o.evicted, d.archived-o.archived, d.pinned-o.pinned
		if d.bytes|d.assets|d.pages|d.held|d.remote|d.partial|d.evicted|d.archived|d.pinned != 0 {
			ds = append(ds, d)
		}
	}
	return ds
}

// withSpace runs a change of a space in one transaction, takes the space's lock
// first, and puts the rows the space is counted in right by the difference it
// made: its bytes, what the server holds for it, whether it follows a remote,
// is partial, evicted, archived or pinned. The derived columns that follow the
// remote (where it lives, whether it counts) are settled after the change.
func withSpace(ctx context.Context, q Q, spaceID string, change func(Q) error) error {
	return atomically(ctx, q, func(q Q) error {
		if err := LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		before, err := readSpaceUsage(ctx, q, spaceID)
		if err != nil {
			return err
		}
		if err := change(q); err != nil {
			return err
		}
		if err := settleDerived(ctx, q, spaceID); err != nil {
			return err
		}
		after, err := readSpaceUsage(ctx, q, spaceID)
		if err != nil {
			return err
		}
		return addUsage(ctx, q, after.changed(before)...)
	})
}

// firstOwnerOf is the person a space is counted for: the earliest owner, the
// one whose name is the default Git author of the space (see SpaceOwner), or ""
// when nobody owns it.
func firstOwnerOf(ctx context.Context, q Q, spaceID string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT user_id FROM space_members WHERE space_id = ? AND role = 'owner' ORDER BY created, user_id LIMIT 1`, spaceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// settleOwner makes the usage rows say that the space is counted for its first
// owner: when that is not who it was counted for, what the space holds moves
// from one row to the other. It is called after every change of who owns a
// space, in the same transaction, and may be called any number of times. It
// takes the space's lock first (as every change of members does), so two
// changes of one space are one after the other. The invitations of who owns the
// space no longer go with it (DropLapsedInvites).
func settleOwner(ctx context.Context, q Q, spaceID string) error {
	if err := LockSpace(ctx, q, spaceID); err != nil {
		return err
	}
	if err := DropLapsedInvites(ctx, q, spaceID); err != nil {
		return err
	}
	r, err := readSpaceUsage(ctx, q, spaceID)
	if err != nil {
		return err
	}
	first, err := firstOwnerOf(ctx, q, spaceID)
	if err != nil {
		return err
	}
	if first == r.user {
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE spaces SET usage_user = ? WHERE id = ?`, first, spaceID); err != nil {
		return err
	}
	var ds []usageDelta
	if r.user != "" {
		ds = append(ds, r.delta(UsageUser, r.user, -1))
	}
	if first != "" {
		ds = append(ds, r.delta(UsageUser, first, 1))
	}
	return addUsage(ctx, q, ds...)
}

// SpaceCountedFor is whom a space's usage is counted for: its first owner (""
// when none) and its tenant. Code that changes who owns a space reads it before
// and after, to tell the quotas whose rows the change reached.
func SpaceCountedFor(ctx context.Context, q Q, spaceID string) (Touched, error) {
	r, err := readSpaceUsage(ctx, q, spaceID)
	return Touched{UserID: r.user, TenantID: r.tenant}, err
}

// forgetSpaceUsage takes a space that is about to be deleted out of the rows it
// is counted in.
func forgetSpaceUsage(ctx context.Context, q Q, spaceID string) error {
	r, err := readSpaceUsage(ctx, q, spaceID)
	if err != nil {
		return err
	}
	return addUsage(ctx, q, r.deltas(-1)...)
}

// Measurement is what the background measurement found in one space.
type Measurement struct {
	// Bytes is the size of what the server keeps for the space: the files of
	// its directory, its attachment repository and its bucket objects.
	Bytes int64
	// AssetBytes is the attachments' part of Bytes.
	AssetBytes int64
	// Repository is the attachment repository's part of AssetBytes. No quota
	// counts it for a space whose text is on the server.
	Repository int64
	// Pages is the number of pages in its index; HavePages is false when the
	// index could not be read (a space never opened), and then the space keeps
	// the page count it had.
	Pages     int64
	HavePages bool
	At        time.Time
}

// Touched is who a change of usage reached, for the caller to look at their
// quotas.
type Touched struct {
	UserID, TenantID string
}

// RecordMeasurement stores a measurement of a space: when it was made (the
// space's row of the queue, space_measure), its listing size (size_bytes), and
// the bytes and pages the quotas count. The difference to what the space had is
// added to the rows of its first owner and its tenant in the same transaction.
// It returns ErrNotFound for a space that is gone.
//
// Most measurements find what the one before found: then only the queue's
// narrow row is written. The space's row and the usage rows are written when the
// bytes or the pages changed (and the person's row once, the first time a space
// of theirs is measured, so that it says when). The tenant's row is never
// stamped: when it was measured is read from the queue (measuredSQL), so the
// measurements of a tenant's spaces do not all write one row.
//
// The bytes the quotas count are the measurement only where the space lives on
// the server (LocationServer): a space whose remote belongs to the person or the
// tenant is measured and shown, and counts nothing, and what the server holds of
// it (the clone, the index) is the pressure controller's business. A space in the
// site's organisation counts what the provider reports for its repositories
// (SetSiteSpaceSize); the measurement of its clone leaves that alone.
func (s *Store) RecordMeasurement(ctx context.Context, spaceID string, m Measurement) (t Touched, err error) {
	err = s.Tx(ctx, func(q Q) error {
		if err := LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		before, err := readSpaceUsage(ctx, q, spaceID)
		if err != nil {
			return err
		}
		if err := stampMeasured(ctx, q, spaceID, m.At); err != nil {
			return err
		}
		// The files on the disk are counted from their rows, and wherever the text is.
		disk, err := AttachmentDiskBytes(ctx, q, spaceID)
		if err != nil {
			return err
		}
		var was int64
		if err := q.QueryRow(ctx, `SELECT disk_bytes FROM spaces WHERE id = ?`, spaceID).Scan(&was); err != nil {
			return err
		}
		size, assetSize := m.Bytes+disk, m.AssetBytes+disk
		pages := before.pages
		if m.HavePages {
			pages = m.Pages
		}
		counted, countedAssets := disk, disk
		switch before.location {
		case LocationServer:
			counted, countedAssets = size-m.Repository, assetSize-m.Repository
		case LocationSite:
			// What the provider reports for the repositories (SetSiteSpaceSize), not
			// what the server's clone weighs; it does not say which part is attachments.
			counted, countedAssets = before.bytes+disk-was, before.assets+disk-was
		}
		res, err := q.Exec(ctx, `UPDATE spaces SET disk_bytes = ?, size_bytes = ?, asset_size = ?, usage_bytes = ?, usage_assets = ?, page_count = ?
			WHERE id = ? AND (size_bytes IS NULL OR disk_bytes <> ? OR size_bytes <> ? OR asset_size <> ? OR usage_bytes <> ? OR usage_assets <> ? OR page_count <> ?)`,
			disk, size, assetSize, counted, countedAssets, pages, spaceID, disk, size, assetSize, counted, countedAssets, pages)
		if err != nil {
			return err
		}
		t = Touched{UserID: before.user, TenantID: before.tenant}
		var ds []usageDelta
		if n, _ := res.RowsAffected(); n > 0 {
			after, err := readSpaceUsage(ctx, q, spaceID)
			if err != nil {
				return err
			}
			ds = after.changed(before)
		}
		stamped := false
		for i := range ds {
			if ds[i].kind == UsageUser {
				ds[i].measured, stamped = ms(m.At), true
			}
		}
		if !stamped && before.user != "" {
			// The first measurement of a space of this person says when, even
			// if it found nothing.
			var measured int64
			err := q.QueryRow(ctx, `SELECT measured FROM usage WHERE kind = 'user' AND id = ? AND tenant_id = ?`, before.user, before.tenant).Scan(&measured)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if measured == 0 {
				ds = append(ds, usageDelta{kind: UsageUser, id: before.user, tenant: before.tenant, measured: ms(m.At)})
			}
		}
		return addUsage(ctx, q, ds...)
	})
	return t, err
}

// measuredSQL is when a usage row was last measured: a person's row is stamped
// by a measurement that changes it (RecordMeasurement); a tenant's is not
// written by the measurement at all, so it is when a space of the tenant was
// last measured, the newest of its rows of the queue (one index lookup).
const measuredSQL = `CASE WHEN usage.kind = 'tenant' THEN COALESCE((SELECT MAX(sm.measured_at) FROM space_measure sm WHERE sm.tenant_id = usage.id), 0) ELSE usage.measured END`

// GetUsage returns the row of a tenant; a row that does not exist yet is all
// zeros. A person's usage is one row for each tenant (GetUserUsage): asked of
// a person, this is the row of their personal home.
func GetUsage(ctx context.Context, q Q, kind, id string) (Usage, error) {
	if kind == UsageUser {
		return GetUserUsage(ctx, q, DefaultTenantID, id)
	}
	return getUsage(ctx, q, kind, id, id)
}

// GetUserUsage returns what a person's spaces in a tenant use; a row that does
// not exist yet is all zeros.
func GetUserUsage(ctx context.Context, q Q, tenant, id string) (Usage, error) {
	return getUsage(ctx, q, UsageUser, id, tenant)
}

func getUsage(ctx context.Context, q Q, kind, id, tenant string) (Usage, error) {
	u := Usage{Kind: kind, ID: id, TenantID: tenant}
	var over, near string
	var measured int64
	err := q.QueryRow(ctx, `SELECT spaces, bytes, assets, pages, people, over, near, `+measuredSQL+` FROM usage WHERE kind = ? AND id = ? AND tenant_id = ?`, kind, id, tenant).
		Scan(&u.Spaces, &u.Bytes, &u.Assets, &u.Pages, &u.People, &over, &near, &measured)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return u, err
	}
	u.Over, u.Near = splitOver(over), splitOver(near)
	if measured > 0 {
		u.Measured = fromMS(measured)
	}
	return u, nil
}

// UsageOfTenants returns the rows of the given tenants, by id: one query for
// the page of a list.
func UsageOfTenants(ctx context.Context, q Q, ids []string) (map[string]Usage, error) {
	out := map[string]Usage{}
	if len(ids) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.Query(ctx, `SELECT id, tenant_id, spaces, bytes, assets, pages, people, over, near, `+measuredSQL+` FROM usage WHERE kind = 'tenant' AND id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		u := Usage{Kind: UsageTenant}
		var over, near string
		var measured int64
		if err := rows.Scan(&u.ID, &u.TenantID, &u.Spaces, &u.Bytes, &u.Assets, &u.Pages, &u.People, &over, &near, &measured); err != nil {
			return nil, err
		}
		u.Over, u.Near = splitOver(over), splitOver(near)
		if measured > 0 {
			u.Measured = fromMS(measured)
		}
		out[u.ID] = u
	}
	return out, rows.Err()
}

func splitOver(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// SetUsageMarks records which quotas a row is over and which it is near (at 80 %
// of the limit or more, and not over), and reports whether either changed (so a
// crossing is noticed once). It writes only a row that differs.
func SetUsageMarks(ctx context.Context, q Q, kind, id, tenant string, over, near []string) (changed bool, err error) {
	o, n := strings.Join(over, ","), strings.Join(near, ",")
	res, err := q.Exec(ctx, `UPDATE usage SET over = ?, near = ? WHERE kind = ? AND id = ? AND tenant_id = ? AND (over <> ? OR near <> ?)`, o, n, kind, id, tenant, o, n)
	if err != nil {
		return false, err
	}
	rows, _ := res.RowsAffected()
	return rows > 0, nil
}

// MarkedUsageRows lists the rows that are over a limit: every person's row that
// holds a mark (the partial index usage_marks_all holds exactly those, near
// ones with them) and every tenant's. A starting server reads them once, to
// know which spaces are read only before the first request.
func MarkedUsageRows(ctx context.Context, q Q) ([]Usage, error) {
	rows, err := q.Query(ctx, `SELECT kind, id, tenant_id, spaces, bytes, assets, pages, people, over, near FROM usage
		WHERE kind = 'user' AND (over <> '' OR near <> '')
		UNION ALL
		SELECT kind, id, tenant_id, spaces, bytes, assets, pages, people, over, near FROM usage WHERE kind = 'tenant' AND over <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		var u Usage
		var over, near string
		if err := rows.Scan(&u.Kind, &u.ID, &u.TenantID, &u.Spaces, &u.Bytes, &u.Assets, &u.Pages, &u.People, &over, &near); err != nil {
			return nil, err
		}
		u.Over, u.Near = splitOver(over), splitOver(near)
		out = append(out, u)
	}
	return out, rows.Err()
}

// SpaceIDsCountedFor lists the spaces a person's row of a tenant counts: the
// ones whose first owner they are (the index spaces_owner).
func SpaceIDsCountedFor(ctx context.Context, q Q, tenant, userID string) ([]string, error) {
	return strCol(ctx, q, `SELECT id FROM spaces WHERE usage_user = ? AND tenant_id = ?`, userID, tenant)
}

// SpaceUse is what one space adds to the usage row of the person it is counted
// for.
type SpaceUse struct {
	ID, Name string
	// Bytes and Assets are the counted ones (see RecordMeasurement): 0 for a
	// space whose Location does not count.
	Bytes, Assets, Pages int64
	Location             string
	// Measured is false until the space has been measured once.
	Measured bool
}

// SpacesCountedFor lists the spaces of the scope that are counted for a person, with
// what each adds to their row of its tenant, the most bytes first (then by id), at most limit of them;
// more says that there are others. One query: the person's range of the index
// spaces_owner, put in order.
func SpacesCountedFor(ctx context.Context, q Q, sc Scope, userID string, limit int) (out []SpaceUse, more bool, err error) {
	if userID == "" { // a space nobody owns is counted for ""
		return nil, false, nil
	}
	in, args := sc.cond("tenant_id")
	args = append(append([]any{userID}, args...), limit+1)
	rows, err := q.Query(ctx, `SELECT id, name, usage_bytes, usage_assets, page_count, location, CASE WHEN size_bytes IS NULL THEN 0 ELSE 1 END
		FROM spaces WHERE usage_user = ? AND `+in+` ORDER BY usage_bytes DESC, id LIMIT ?`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var u SpaceUse
		var measured int
		if err := rows.Scan(&u.ID, &u.Name, &u.Bytes, &u.Assets, &u.Pages, &u.Location, &measured); err != nil {
			return nil, false, err
		}
		u.Measured = measured != 0
		out = append(out, u)
	}
	if len(out) > limit {
		out, more = out[:limit], true
	}
	return out, more, rows.Err()
}

// UsageEntry is one person in the administrators' list.
type UsageEntry struct {
	Usage
	Username, Name string
	Quota          string // the person's own limits, JSON
}

// UsageFilter picks a page of the list of people by usage.
type UsageFilter struct {
	OverOnly bool
	// NearOnly lists the rows that are over a limit or near one (the partial
	// index usage_marks holds exactly those).
	NearOnly bool
	After    string // the cursor of the page before ("" for the first)
	Limit    int
}

// ListUserUsage returns one page of people in the scope, the most bytes first
// (then by id): one query over the usage table's index, cut before the people's
// names are looked up. next is the cursor of the following page.
//
// A tenant's scope lists the person's row of that tenant. Across the site a
// person is listed with their row of the personal home and with each other row
// that holds something or is over a limit, so that someone over a limit in any
// organisation is found (over=1 lists exactly the rows that are over); each entry
// is one row, its tenant is the row's and its bytes are the row's.
func ListUserUsage(ctx context.Context, q Q, sc Scope, f UsageFilter) (out []UsageEntry, next string, err error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	rows, args := sc.usageRows()
	where := []string{"kind = 'user'", rows}
	if f.OverOnly {
		where = append(where, "over <> ''")
	}
	if f.NearOnly {
		where = append(where, "(over <> '' OR near <> '')")
	}
	var cursor string
	var cargs []any
	if f.After != "" {
		bytes, rest, ok := strings.Cut(f.After, ":")
		id, tenant, hasTenant := strings.Cut(rest, ":")
		n, perr := strconv.ParseInt(bytes, 10, 64)
		if !ok || perr != nil || id == "" || hasTenant != sc.all || sc.all && tenant == "" {
			return nil, "", ErrBadCursor
		}
		if sc.all {
			cursor, cargs = "(bytes < ? OR (bytes = ? AND (id > ? OR (id = ? AND tenant_id > ?))))", []any{n, n, id, id, tenant}
		} else {
			cursor, cargs = "(bytes < ? OR (bytes = ? AND id > ?))", []any{n, n, id}
		}
	}
	const cols = `id, tenant_id, spaces, bytes, pages, over, near, measured`
	var prefix, src string
	if f.NearOnly {
		// The people over a limit or near one are few, and the planner given the
		// whole list would walk the index of bytes for them: the rows of the
		// partial index (with the scope's condition, the same as the plain list's)
		// are read first, apart, and only those are ranked.
		prefix = `WITH m AS MATERIALIZED (SELECT ` + cols + ` FROM usage WHERE ` + strings.Join(where, " AND ") + `)
			`
		w := ""
		if cursor != "" {
			w = "WHERE " + cursor
		}
		src = `(SELECT * FROM m ` + w + ` ORDER BY bytes DESC, id, tenant_id LIMIT ?)`
	} else {
		if cursor != "" {
			where = append(where, cursor)
		}
		src = `(SELECT ` + cols + ` FROM usage WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY bytes DESC, id, tenant_id LIMIT ?)`
	}
	args = append(append(args, cargs...), f.Limit+1)
	res, err := q.Query(ctx, prefix+`SELECT p.id, p.tenant_id, p.spaces, p.bytes, p.pages, p.over, p.near, p.measured, u.username, u.name, u.quota
		FROM `+src+` p
		JOIN users u ON u.id = p.id AND u.deleted_at IS NULL
		ORDER BY p.bytes DESC, p.id, p.tenant_id`, args...)
	if err != nil {
		return nil, "", err
	}
	defer res.Close()
	for res.Next() {
		e := UsageEntry{}
		e.Kind = UsageUser
		var over, near string
		var measured int64
		if err := res.Scan(&e.ID, &e.TenantID, &e.Spaces, &e.Bytes, &e.Pages, &over, &near, &measured, &e.Username, &e.Name, &e.Quota); err != nil {
			return nil, "", err
		}
		e.Over, e.Near = splitOver(over), splitOver(near)
		if measured > 0 {
			e.Measured = fromMS(measured)
		}
		out = append(out, e)
	}
	if err := res.Err(); err != nil {
		return nil, "", err
	}
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = strconv.FormatInt(last.Bytes, 10) + ":" + last.ID
		if sc.all {
			next += ":" + last.TenantID
		}
	}
	return out, next, nil
}

// usageRows is the condition on the usage rows of people (kind 'user', columns
// id and tenant_id) that a scope lists: in a tenant's scope the rows of that
// tenant whose person the scope sees (person: a former member who still owns
// spaces there, or an organisation's member's row of the personal home, is not
// one); across the site a person's row of the personal home, and each other row
// that holds something or carries a mark. It is the one definition the list of
// people by usage, its over and near filters, and the people the
// administration's home names (MarkedUsers) all read, so that no list of
// marked people can name someone the plain list does not.
func (sc Scope) usageRows() (string, []any) {
	if sc.all {
		return "(tenant_id = ? OR bytes > 0 OR over <> '' OR near <> '')", []any{DefaultTenantID}
	}
	tcond, args := sc.cond("tenant_id")
	cond, pargs := sc.person("id")
	return tcond + " AND " + cond, append(args, pargs...)
}

// ErrBadCursor is a cursor that is not one a list gave (or was made for another
// sort), and ErrBadFilter a sort, order or filter value the list does not know.
var (
	ErrBadCursor = errors.New("bad cursor")
	ErrBadFilter = errors.New("bad filter")
)

// UserQuota returns a person's own limits (JSON, "" for none) and tenant.
func UserQuota(ctx context.Context, q Q, sc Scope, id string) (quota string, err error) {
	cond, args := sc.person("id")
	err = q.QueryRow(ctx, `SELECT quota FROM users WHERE id = ? AND `+cond, append([]any{id}, args...)...).Scan(&quota)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return
}

// SetUserQuota stores a person's own limits.
func SetUserQuota(ctx context.Context, q Q, sc Scope, id, quota string) error {
	cond, args := sc.person("id")
	res, err := q.Exec(ctx, `UPDATE users SET quota = ? WHERE id = ? AND `+cond, append([]any{quota, id}, args...)...)
	return oneRow(res, err)
}

// UsersWithQuota lists the ids and own limits of the people in a tenant who
// have limits of their own (a person's limit applies over the tenant's); a
// deleted person counts for nobody's quota. It reads the index users_live.
func UsersWithQuota(ctx context.Context, q Q, sc Scope) (map[string]string, error) {
	cond, args := sc.person("id")
	rows, err := q.Query(ctx, `SELECT id, quota FROM users WHERE quota <> '' AND deleted_at IS NULL AND `+cond, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, quota string
		if err := rows.Scan(&id, &quota); err != nil {
			return nil, err
		}
		out[id] = quota
	}
	return out, rows.Err()
}

// UsageRowKey is the place in the list of a person's rows: by person, then tenant.
type UsageRowKey struct{ ID, Tenant string }

// UserUsageTenants lists the tenants a person has a row of usage in.
func UserUsageTenants(ctx context.Context, q Q, id string) ([]string, error) {
	return strCol(ctx, q, `SELECT tenant_id FROM usage WHERE kind = 'user' AND id = ? ORDER BY tenant_id`, id)
}

// UserUsageRows pages through the person rows of a scope in order of person and
// tenant, for the code that looks at everyone's limits (after a limit changed, or
// the daily recount). It returns the rows after the key given. A tenant's scope
// reads the rows of that tenant; the scope of every tenant reads all of them.
func UserUsageRows(ctx context.Context, q Q, sc Scope, after UsageRowKey, limit int) ([]Usage, error) {
	cond, args := sc.person("id")
	tcond, targs := sc.cond("tenant_id")
	rows, err := q.Query(ctx, `SELECT id, tenant_id, spaces, bytes, pages, over, near FROM usage WHERE kind = 'user' AND (id > ? OR (id = ? AND tenant_id > ?)) AND `+cond+` AND `+tcond+` ORDER BY id, tenant_id LIMIT ?`,
		append(append(append([]any{after.ID, after.ID, after.Tenant}, args...), targs...), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		u := Usage{Kind: UsageUser}
		var over, near string
		if err := rows.Scan(&u.ID, &u.TenantID, &u.Spaces, &u.Bytes, &u.Pages, &over, &near); err != nil {
			return nil, err
		}
		u.Over, u.Near = splitOver(over), splitOver(near)
		out = append(out, u)
	}
	return out, rows.Err()
}

// RecountUsage puts the usage table right from the rows it summarises: the
// first owner of every space, the spaces, bytes and pages of every person and
// every tenant, and the people of every tenant. It is the daily pass. Each
// table is read once, grouped, and only the rows that differ are written. It reports how many rows it had to correct.
//
// The reads must see one state of the tables, the one the usage rows describe.
// On SQLite the transaction holds the only write connection, so they do. On
// PostgreSQL each statement has its own snapshot, so a write committed between
// two reads would be undone (or a new row deleted as stale); the recount
// therefore takes the usage table in SHARE ROW EXCLUSIVE mode before it reads.
// Every change of what is counted writes its usage rows in its own transaction,
// so once the lock is held no such change is half done, and none can commit
// until the recount does: they wait, as they wait for the write connection on
// SQLite. The lock is the only one the recount takes before its own writes to
// usage, so it cannot be part of a cycle with the writers' order (space, tenant,
// people, then usage): the first step (whom each space is counted for), which
// locks space rows, is its own transaction before it.
func (s *Store) RecountUsage(ctx context.Context) (corrected int, err error) {
	var moved int
	err = s.Tx(ctx, func(q Q) error {
		if moved, err = settleSpaceFacts(ctx, q); err != nil {
			return err
		}
		queued, err := queueMissingSpaces(ctx, q)
		moved += queued
		if err != nil {
			return err
		}
		m, err := settleUsageUsers(ctx, q)
		moved += m
		return err
	})
	if err != nil {
		return 0, err
	}
	err = s.Tx(ctx, func(q Q) error {
		if s.dialect == Postgres {
			if _, err := q.Exec(ctx, `LOCK TABLE usage IN SHARE ROW EXCLUSIVE MODE`); err != nil {
				return err
			}
		}
		corrected, err = recountUsage(ctx, q)
		return err
	})
	return moved + corrected, err
}

// settleUsageUsers sets whom each space is counted for to its first owner, where
// it says someone else. The usage rows are put right by recountUsage after it.
func settleUsageUsers(ctx context.Context, q Q) (int, error) {
	res, err := q.Exec(ctx, `UPDATE spaces SET usage_user = COALESCE((SELECT m.user_id FROM space_members m WHERE m.space_id = spaces.id AND m.role = 'owner'
			ORDER BY m.created, m.user_id LIMIT 1), '')
		WHERE usage_user <> COALESCE((SELECT m.user_id FROM space_members m WHERE m.space_id = spaces.id AND m.role = 'owner'
			ORDER BY m.created, m.user_id LIMIT 1), '')`)
	if err != nil {
		return 0, err
	}
	c, err := res.RowsAffected()
	return int(c), err
}

// sums is what one usage row adds up: the columns the recount compares.
type sums struct {
	spaces, bytes, pages, people                     int64
	assets                                           int64
	orgPeople, orgDormant                            int64
	held, remote, partial, evicted, archived, pinned int64
	connected, dormant                               int64
	created, lastActive                              int64 // a person's own, not summed
}

func (a sums) delta(kind, id, tenant string, from sums) usageDelta {
	return usageDelta{kind: kind, id: id, tenant: tenant, spaces: a.spaces - from.spaces, bytes: a.bytes - from.bytes, assets: a.assets - from.assets, pages: a.pages - from.pages,
		people: a.people - from.people, orgPeople: a.orgPeople - from.orgPeople, orgDormant: a.orgDormant - from.orgDormant,
		held: a.held - from.held, remote: a.remote - from.remote, partial: a.partial - from.partial,
		evicted: a.evicted - from.evicted, archived: a.archived - from.archived, pinned: a.pinned - from.pinned,
		connected: a.connected - from.connected, dormant: a.dormant - from.dormant, created: a.created}
}

// spaceSums is the SQL that adds up what spaces contribute to a usage row, in
// the order scanSpaceSums reads it.
const spaceSums = `COUNT(*), COALESCE(SUM(usage_bytes), 0), COALESCE(SUM(page_count), 0), COALESCE(SUM(usage_assets), 0), COALESCE(SUM(` + "%HELD%" + `), 0),
	COALESCE(SUM(%remote%), 0), COALESCE(SUM(%partial%), 0), COALESCE(SUM(%evicted%), 0), COALESCE(SUM(%archived%), 0), COALESCE(SUM(%pinned%), 0)`

func spaceSumsSQL() string {
	r := strings.NewReplacer("%HELD%", heldSQL(""), "%remote%", flagSQL("", "remote"), "%partial%", flagSQL("", "partial"),
		"%evicted%", flagSQL("", "evicted"), "%archived%", flagSQL("", "archived"), "%pinned%", flagSQL("", "pinned"))
	return r.Replace(spaceSums)
}

// userKey is the key of a person's row of a tenant in the recount's maps (a
// tenant's is UsageTenant, \x00, its id; see usageDelta.key).
func userKey(id, tenant string) string { return UsageUser + "\x00" + id + "\x00" + tenant }

// recountUsage corrects every row of usage from what it summarises. The people
// of the personal home are the live accounts with no active membership of an
// organisation, the people of an organisation its active memberships (of live
// accounts), and org_people on the home's row the live accounts with one: the
// counters the sign-up cap and the overviews read.
func recountUsage(ctx context.Context, q Q) (int, error) {
	n := 0
	want := map[string]*sums{} // by key
	get := func(key string) *sums {
		if want[key] == nil {
			want[key] = &sums{}
		}
		return want[key]
	}
	tenantKey := func(id string) string { return UsageTenant + "\x00" + id }
	scan := func(rows *sql.Rows, s *sums, extra ...any) error {
		return rows.Scan(append(extra, &s.spaces, &s.bytes, &s.pages, &s.assets, &s.held, &s.remote, &s.partial, &s.evicted, &s.archived, &s.pinned)...)
	}
	// What each person's spaces hold in each tenant.
	rows, err := q.Query(ctx, `SELECT usage_user, tenant_id, `+spaceSumsSQL()+` FROM spaces WHERE usage_user <> '' GROUP BY usage_user, tenant_id`)
	if err != nil {
		return 0, err
	}
	remote := map[string]int64{} // a person's remote spaces, in every tenant
	for rows.Next() {
		var id, tenant string
		var s sums
		if err := scan(rows, &s, &id, &tenant); err != nil {
			rows.Close()
			return 0, err
		}
		*get(userKey(id, tenant)) = s
		remote[id] += s.remote
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows, err = q.Query(ctx, `SELECT tenant_id, `+spaceSumsSQL()+` FROM spaces GROUP BY tenant_id`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		var s sums
		if err := scan(rows, &s, &id); err != nil {
			rows.Close()
			return 0, err
		}
		*get(tenantKey(id)) = s
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// Every person has a row in the personal home, with what they are
	// (connected, dormant) worked out again: the person's own, which is on each
	// row of theirs.
	type person struct {
		live                                 bool
		created, lastActive, connected, dorm int64
	}
	persons := map[string]*person{}
	rows, err = q.Query(ctx, `SELECT id, CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END, created, COALESCE(last_active, 0),
		CASE WHEN first_write IS NULL THEN 0 ELSE 1 END, CASE WHEN `+hasConnectionSQL("users.id")+` THEN 1 ELSE 0 END FROM users`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		var live, written, connected int64
		var p person
		if err := rows.Scan(&id, &live, &p.created, &p.lastActive, &written, &connected); err != nil {
			rows.Close()
			return 0, err
		}
		p.live, p.connected = live != 0, connected
		if written == 0 && remote[id] == 0 && connected == 0 {
			p.dorm = 1
		}
		persons[id] = &p
		get(userKey(id, DefaultTenantID))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// The memberships: a row for each person and organisation they are in (of
	// any state, a suspended one too), and the people an organisation counts are
	// its active ones.
	inOrg := map[string]bool{}
	rows, err = q.Query(ctx, `SELECT tenant_id, user_id, state FROM tenant_members WHERE tenant_id <> ?`, DefaultTenantID)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var tenant, id, state string
		if err := rows.Scan(&tenant, &id, &state); err != nil {
			rows.Close()
			return 0, err
		}
		p := persons[id]
		if p == nil {
			continue
		}
		get(userKey(id, tenant))
		if p.live && state == MemberActive {
			inOrg[id] = true
			t := get(tenantKey(tenant))
			t.people++
			t.connected += p.connected
			t.dormant += p.dorm
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	home := get(tenantKey(DefaultTenantID))
	for id, p := range persons {
		if !p.live {
			continue
		}
		if inOrg[id] {
			home.orgPeople++
			home.orgDormant += p.dorm
		} else {
			home.people++
			home.connected += p.connected
			home.dormant += p.dorm
		}
	}
	for key, w := range want {
		if kind, rest, _ := strings.Cut(key, "\x00"); kind == UsageUser {
			id, _, _ := strings.Cut(rest, "\x00")
			if p := persons[id]; p != nil {
				w.created, w.lastActive, w.connected, w.dormant = p.created, p.lastActive, p.connected, p.dorm
			}
		}
	}
	rows, err = q.Query(ctx, `SELECT id FROM tenants`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		get(tenantKey(id))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// What the table says.
	have := map[string]*sums{}
	rows, err = q.Query(ctx, `SELECT kind, id, tenant_id, spaces, bytes, assets, pages, people, org_people, org_dormant, held_bytes, remote_spaces, partial_spaces, evicted_spaces, archived_spaces, pinned_spaces, connected, dormant, created, last_active FROM usage`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var kind, id, tenant string
		var s sums
		if err := rows.Scan(&kind, &id, &tenant, &s.spaces, &s.bytes, &s.assets, &s.pages, &s.people, &s.orgPeople, &s.orgDormant, &s.held, &s.remote, &s.partial, &s.evicted, &s.archived, &s.pinned, &s.connected, &s.dormant, &s.created, &s.lastActive); err != nil {
			rows.Close()
			return 0, err
		}
		if kind == UsageUser {
			have[userKey(id, tenant)] = &s
		} else {
			have[tenantKey(id)] = &s
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	type own struct {
		id, tenant       string
		created, last_ac int64
	}
	var ds []usageDelta
	var owns []own
	for k, w := range want {
		h := have[k]
		if h == nil {
			h = &sums{}
		}
		if *h == *w {
			continue
		}
		kind, rest, _ := strings.Cut(k, "\x00")
		id, tenant, _ := strings.Cut(rest, "\x00")
		if kind == UsageTenant {
			tenant = id
		}
		// The person's own (connected, dormant) is set on a row by the same
		// delta as its counters: addUsage moves it on every row of the person,
		// so it goes with one row only, the home's, and the others take it from
		// the rows' own difference below.
		d := w.delta(kind, id, tenant, *h)
		ds = append(ds, d)
		if kind == UsageUser && (h.created != w.created || h.lastActive != w.lastActive) {
			owns = append(owns, own{id, tenant, w.created, w.lastActive})
		}
	}
	// A row of a person or tenant that is gone.
	var stale []string
	for k := range have {
		if want[k] == nil {
			stale = append(stale, k)
		}
	}
	if err := recountApply(ctx, q, ds); err != nil {
		return 0, err
	}
	for _, o := range owns {
		if _, err := q.Exec(ctx, `UPDATE usage SET created = ?, last_active = ? WHERE kind = 'user' AND id = ? AND tenant_id = ?`, o.created, o.last_ac, o.id, o.tenant); err != nil {
			return 0, err
		}
	}
	for _, k := range stale {
		kind, rest, _ := strings.Cut(k, "\x00")
		id, tenant, _ := strings.Cut(rest, "\x00")
		if kind == UsageTenant {
			tenant = id
		}
		if _, err := q.Exec(ctx, `DELETE FROM usage WHERE kind = ? AND id = ? AND tenant_id = ?`, kind, id, tenant); err != nil {
			return 0, err
		}
	}
	return n + len(ds) + len(stale), nil
}

// recountApply writes the recount's differences. A person's own counts
// (connected, dormant) are on each row of theirs, so for a person's row they are
// set to what the recount found on that row only, not moved on every row as
// addUsage does for a change.
func recountApply(ctx context.Context, q Q, ds []usageDelta) error {
	own := make([]usageDelta, 0, len(ds))
	type fix struct {
		id, tenant         string
		connected, dormant int64
	}
	var fixes []fix
	for _, d := range ds {
		if d.kind == UsageUser {
			d.exact = true
			if d.connected != 0 || d.dormant != 0 {
				fixes = append(fixes, fix{d.id, d.tenant, d.connected, d.dormant})
				d.connected, d.dormant = 0, 0
			}
		}
		own = append(own, d)
	}
	if err := addUsage(ctx, q, own...); err != nil {
		return err
	}
	for _, f := range fixes {
		if _, err := q.Exec(ctx, `UPDATE usage SET connected = connected + ?, dormant = dormant + ? WHERE kind = 'user' AND id = ? AND tenant_id = ?`, f.connected, f.dormant, f.id, f.tenant); err != nil {
			return err
		}
	}
	return nil
}
