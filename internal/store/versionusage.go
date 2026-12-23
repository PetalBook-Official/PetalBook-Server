package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/clientinfo"
)

// Who is at which version of the apps, a row per UTC day, client and version (schema.sql: site_version_daily).
// Counts only. The state of a day is every person who used an app within the versionDays ending that day, once per
// client, at the version of the session of it they used last; and every such session, at its own version.

const versionDays = 30

// VersionCount is the people and devices of one client's version on a day. The row of the key {} is all people of
// the apps, each once, and all devices; it is there for every day counted.
type VersionCount struct {
	Day string
	ClientKey
	ClientCount
}

type versionSession struct {
	id, version string
	used        int64
}

// newer says whether s is where a person is rather than o: used later, or at the same moment on a higher version.
func (s versionSession) newer(o versionSession) bool {
	return cmp.Or(cmp.Compare(s.used, o.used), clientinfo.CompareVersions(s.version, o.version), strings.Compare(o.id, s.id)) > 0
}

// VersionState works out the state of the day of at from the sessions as they are: those made after the day ended
// and restricted ones are left out. The first row is that of the key {}.
func VersionState(ctx context.Context, q Q, at time.Time) ([]VersionCount, error) {
	day := UsageDay(at)
	end := at.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	rows, err := q.Query(ctx, `SELECT id, user_id, platform, os, app_version, method, last_used FROM sessions
		WHERE platform IN ('desktop', 'ios', 'android') AND last_used >= ? AND created < ?`, ms(end.AddDate(0, 0, -versionDays)), ms(end))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type person struct{ client, user string }
	last := map[person]versionSession{}
	everybody := map[string]bool{}
	counts := map[ClientKey]ClientCount{}
	var devices int64
	for rows.Next() {
		var s versionSession
		var user, method string
		var c clientinfo.Client
		if err := rows.Scan(&s.id, &user, &c.Platform, &c.OS, &s.version, &method, &s.used); err != nil {
			return nil, err
		}
		if strings.HasPrefix(method, "restricted:") {
			continue
		}
		s.version = cmp.Or(s.version, clientVersionUnknown)
		k := ClientKey{c.ID(), s.version}
		n := counts[k]
		n.Devices++
		counts[k] = n
		devices++
		everybody[user] = true
		who := person{k.Client, user}
		if o, ok := last[who]; !ok || s.newer(o) {
			last[who] = s
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for who, s := range last {
		k := ClientKey{who.client, s.version}
		n := counts[k]
		n.People++
		counts[k] = n
	}

	// At most MaxClientVersions are kept apart, those with the most people, then the newer ones.
	var named []ClientKey
	for k := range counts {
		if namedVersion(k.Version) {
			named = append(named, k)
		}
	}
	slices.SortFunc(named, func(a, b ClientKey) int {
		return cmp.Or(cmp.Compare(counts[b].People, counts[a].People), clientinfo.CompareVersions(b.Version, a.Version),
			strings.Compare(a.Client, b.Client), strings.Compare(a.Version, b.Version))
	})
	for _, k := range named[min(len(named), MaxClientVersions):] {
		other := ClientKey{k.Client, clientVersionOther}
		n, past := counts[other], counts[k]
		counts[other] = ClientCount{n.People + past.People, n.Devices + past.Devices}
		delete(counts, k)
	}

	out := []VersionCount{{Day: day, ClientCount: ClientCount{int64(len(everybody)), devices}}}
	for k, n := range counts {
		out = append(out, VersionCount{day, k, n})
	}
	return out, nil
}

// WriteVersionDay writes the state of the day of ended, once: a day that is written stays as it is. While no day
// is kept, one with nobody on any app is not written: it may be a day before the server.
func (s *Store) WriteVersionDay(ctx context.Context, ended time.Time) error {
	day := UsageDay(ended)
	return s.Tx(ctx, func(q Q) error {
		var written int64
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM site_version_daily WHERE day = ? AND client = ''`, day).Scan(&written); err != nil || written > 0 {
			return err
		}
		state, err := VersionState(ctx, q, ended)
		if err != nil {
			return err
		}
		if state[0].Devices == 0 {
			var kept int64
			if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM site_version_daily WHERE client = ''`).Scan(&kept); err != nil || kept == 0 {
				return err
			}
		}
		for i, c := range state {
			res, err := q.Exec(ctx, `INSERT INTO site_version_daily(day, client, version, people, devices) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (day, client, version) DO NOTHING`, day, c.Client, c.Version, c.People, c.Devices)
			if err != nil {
				return err
			}
			// The first row is the day's mark: another server that wrote it has written the day.
			if i == 0 {
				if n, err := res.RowsAffected(); err != nil || n == 0 {
					return err
				}
			}
		}
		return nil
	})
}

// VersionDays reads every day that is kept.
func VersionDays(ctx context.Context, q Q) ([]VersionCount, error) {
	rows, err := q.Query(ctx, `SELECT day, client, version, people, devices FROM site_version_daily`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VersionCount
	for rows.Next() {
		var c VersionCount
		if err := rows.Scan(&c.Day, &c.Client, &c.Version, &c.People, &c.Devices); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
