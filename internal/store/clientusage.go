package store

import (
	"context"
	"database/sql"
	"errors"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/clientinfo"
)

// How many people and devices used which platform and version, a row per UTC day, client and version (schema.sql:
// site_client_daily). Counts only: the rows hold no person, session or address. A device is a sign-in.

const (
	// ClientUsageMonths is how long the days are kept.
	ClientUsageMonths = 13
	// MaxClientVersions is how many versions of a day are kept apart; the ones past them are counted as "other".
	MaxClientVersions = 200

	clientVersionOther   = "other"
	clientVersionUnknown = "unknown"
)

// ClientKey is what is counted: Client "" is everybody, "app" and "web" all apps and all browsers, else one
// client's id; Version "" is the client as a whole.
type ClientKey struct{ Client, Version string }

// ClientCount is a number of people and of devices.
type ClientCount struct{ People, Devices int64 }

// clientKeys are the keys a session of the client c is counted under. Only apps have versions.
func clientKeys(c clientinfo.Client) []ClientKey {
	id := c.ID()
	keys := []ClientKey{{}, {Client: id}}
	switch {
	case c.App():
		v := c.Version
		if v == "" {
			v = clientVersionUnknown
		}
		keys = append(keys, ClientKey{Client: "app"}, ClientKey{id, v})
	case c.Known():
		keys = append(keys, ClientKey{Client: "web"})
	}
	return keys
}

// countedToday remembers who was counted today under which key, so that signing out and in again does not count a
// person twice: the sessions that are gone say nothing. After a restart only the sessions that are left do.
type countedToday struct {
	mu  sync.Mutex
	day string
	// by is, for a person and a key, the session that alone was counted under it ("" once another was too), and
	// an entry for a session and each key it was counted under and has left (deviceKey).
	by map[string]string
	// locks serialise one person's counting.
	locks [64]sync.Mutex
}

func countedKey(user string, k ClientKey) string {
	return user + "\x00" + k.Client + "\x00" + k.Version
}

// deviceKey is where it is remembered that a session was counted under k and then said it is another client: when it
// goes back the same day it is not counted there again.
func deviceKey(session string, k ClientKey) string {
	return "\x00" + countedKey(session, k)
}

func (c *countedToday) get(day, key string) (session string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.day != day {
		return "", false
	}
	session, ok = c.by[key]
	return session, ok
}

func (c *countedToday) set(day string, add map[string]string, remove []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.day > day {
		return // a request that began before midnight ends after it
	}
	if c.day != day || c.by == nil || len(c.by) >= maxNoted {
		c.day, c.by = day, map[string]string{}
	}
	for k, session := range add {
		if had, ok := c.by[k]; ok && had != session {
			session = ""
		}
		c.by[k] = session
	}
	for _, k := range remove {
		delete(c.by, k)
	}
}

// ForgetCountedClients drops what is remembered of today's counting, as a restart does; for tests.
func (s *Store) ForgetCountedClients() {
	s.clients.mu.Lock()
	s.clients.day, s.clients.by = "", nil
	s.clients.mu.Unlock()
}

// ClientUse is a session's use that changes what is kept of its client, counts it for the day, or both.
type ClientUse struct {
	SessionID, UserID string
	// Client is stored with the session when Write.
	Client clientinfo.Client
	Write  bool
	// Count counts the session under what its client now is, for the UTC day of At.
	Count bool
	At    time.Time
}

type countedSession struct {
	client clientinfo.Client
	day    string
}

// NoteClientUse stores what a session's client says it is and counts it for the day: a device for each key the
// session was not yet counted under today, and a person for each key none of their sessions was. A platform or a
// version that was counted as unknown and is now said is moved, not counted twice. One person's counting takes
// turns (lockCounting), so two of their sessions never both count them.
func (s *Store) NoteClientUse(ctx context.Context, u ClientUse) error {
	h := fnv.New32a()
	h.Write([]byte(u.UserID))
	turn := h.Sum32()
	mu := &s.clients.locks[turn%uint32(len(s.clients.locks))]
	mu.Lock()
	defer mu.Unlock()
	day := UsageDay(u.At)
	var add map[string]string
	var remove []string
	err := s.Tx(ctx, func(q Q) error {
		add, remove = map[string]string{}, nil
		if err := lockCounting(ctx, q, turn); err != nil {
			return err
		}
		var self countedSession
		c := &self.client
		err := q.QueryRow(ctx, `SELECT platform, os, browser, app_version, web_build, client_day FROM sessions WHERE id = ? AND user_id = ?`+forUpdate(q),
			u.SessionID, u.UserID).Scan(&c.Platform, &c.OS, &c.Browser, &c.Version, &c.Build, &self.day)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // a session that has just ended is not counted
		}
		if err != nil {
			return err
		}
		now := self.client
		if u.Write {
			now = u.Client
			if _, err := q.Exec(ctx, `UPDATE sessions SET platform = ?, os = ?, browser = ?, app_version = ?, web_build = ? WHERE id = ?`,
				now.Platform, now.OS, now.Browser, now.Version, now.Build, u.SessionID); err != nil {
				return err
			}
		}
		if !u.Count {
			return nil
		}
		others, err := countedSessions(ctx, q, u.UserID, u.SessionID, day)
		if err != nil {
			return err
		}
		had := map[ClientKey]bool{} // what the session is counted under
		var gone []ClientKey
		if self.day == day {
			for _, k := range clientKeys(self.client) {
				if k.Version, err = cappedVersion(ctx, q, day, k); err != nil {
					return err
				}
				had[k] = true
			}
			switch old := self.client; {
			case !old.Known() && now.Known():
				gone = []ClientKey{{Client: old.ID()}}
			case old.App() && old.Version == "" && now.Version != "" && old.ID() == now.ID():
				gone = []ClientKey{{old.ID(), clientVersionUnknown}}
			}
		}
		// elsewhere says whether another of the person's sessions counted today is under the key.
		elsewhere := func(k ClientKey) bool {
			for _, o := range others {
				for _, ok := range clientKeys(o) {
					if ok == k {
						return true
					}
				}
			}
			return false
		}
		for _, k := range clientKeys(now) {
			version, err := cappedVersion(ctx, q, day, k)
			if err != nil {
				return err
			}
			under := ClientKey{k.Client, version}
			if had[under] {
				delete(had, under)
				continue
			}
			if _, again := s.clients.get(day, deviceKey(u.SessionID, under)); again {
				continue
			}
			// (Who is counted is remembered under the version counted: two versions past the cap are one "other".)
			person := countedKey(u.UserID, under)
			_, counted := s.clients.get(day, person)
			counted = counted || elsewhere(k) || add[person] != ""
			people := int64(1)
			if counted {
				people = 0
			}
			if _, err := q.Exec(ctx, `INSERT INTO site_client_daily(day, client, version, people, devices) VALUES (?, ?, ?, ?, 1)
				ON CONFLICT (day, client, version) DO UPDATE SET people = site_client_daily.people + excluded.people,
				devices = site_client_daily.devices + 1`, day, k.Client, version, people); err != nil {
				return err
			}
			if counted {
				add[person] = "" // another session holds the person there too
			} else {
				add[person] = u.SessionID
			}
		}
		for _, k := range gone {
			delete(had, k)
			version, err := cappedVersion(ctx, q, day, k)
			if err != nil {
				return err
			}
			person := countedKey(u.UserID, ClientKey{k.Client, version})
			by, known := s.clients.get(day, person)
			people := int64(1)
			if elsewhere(k) || known && by != u.SessionID {
				people = 0
			} else {
				remove = append(remove, person)
			}
			if _, err := q.Exec(ctx, `UPDATE site_client_daily SET people = CASE WHEN people >= ? THEN people - ? ELSE 0 END,
				devices = CASE WHEN devices > 0 THEN devices - 1 ELSE 0 END WHERE day = ? AND client = ? AND version = ?`,
				people, people, day, k.Client, version); err != nil {
				return err
			}
		}
		for k := range had { // those it has left
			add[deviceKey(u.SessionID, k)] = u.SessionID
		}
		_, err = q.Exec(ctx, `UPDATE sessions SET client_day = ? WHERE id = ?`, day, u.SessionID)
		return err
	})
	if err == nil && u.Count {
		s.clients.set(day, add, remove)
	}
	return err
}

// countingLock is the first key of the advisory locks of lockCounting.
const countingLock = 727274003

// lockCounting lets the servers of a database count one person at a time (PostgreSQL; SQLite has one writer). It is
// a lock of its own and not one of the person's sessions: what ends several of those takes them in any order.
func lockCounting(ctx context.Context, q Q, person uint32) error {
	if !isPostgres(q) {
		return nil
	}
	_, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(?, ?)`, countingLock, int32(person))
	return err
}

// countedSessions are the clients of the person's sessions counted on the day, but for one session.
func countedSessions(ctx context.Context, q Q, user, but, day string) ([]clientinfo.Client, error) {
	rows, err := q.Query(ctx, `SELECT platform, os, browser, app_version, web_build FROM sessions WHERE user_id = ? AND id <> ? AND client_day = ?`, user, but, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []clientinfo.Client
	for rows.Next() {
		var c clientinfo.Client
		if err := rows.Scan(&c.Platform, &c.OS, &c.Browser, &c.Version, &c.Build); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// namedVersion says whether a version is one of those the cap counts.
func namedVersion(v string) bool {
	return v != "" && v != clientVersionOther && v != clientVersionUnknown
}

// cappedVersion is the version k is counted under on the day: its own while the day has room for it.
func cappedVersion(ctx context.Context, q Q, day string, k ClientKey) (string, error) {
	if !namedVersion(k.Version) {
		return k.Version, nil
	}
	var there, all int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN client = ? AND version = ? THEN 1 ELSE 0 END), 0), COUNT(*)
		FROM site_client_daily WHERE day = ? AND version NOT IN ('', 'other', 'unknown')`, k.Client, k.Version, day).Scan(&there, &all)
	if err != nil || there > 0 || all < MaxClientVersions {
		return k.Version, err
	}
	return clientVersionOther, nil
}

// ClientDaily is a row of a day; the sums of the periods that ended with it are nil until written.
type ClientDaily struct {
	Day string
	ClientKey
	ClientCount
	Week, Month *ClientCount
}

// ClientDays reads the rows from the day from on.
func ClientDays(ctx context.Context, q Q, from string) ([]ClientDaily, error) {
	rows, err := q.Query(ctx, `SELECT day, client, version, people, devices, people7, devices7, people30, devices30 FROM site_client_daily WHERE day >= ?`, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClientDaily
	for rows.Next() {
		var d ClientDaily
		var p7, d7, p30, d30 *int64
		if err := rows.Scan(&d.Day, &d.Client, &d.Version, &d.People, &d.Devices, &p7, &d7, &p30, &d30); err != nil {
			return nil, err
		}
		if p7 != nil && d7 != nil {
			d.Week = &ClientCount{*p7, *d7}
		}
		if p30 != nil && d30 != nil {
			d.Month = &ClientCount{*p30, *d30}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClientFirstSeen is the first day each key was counted; that of the key {} is when the counts begin.
func ClientFirstSeen(ctx context.Context, q Q) (map[ClientKey]string, error) {
	rows, err := q.Query(ctx, `SELECT client, version, MIN(day) FROM site_client_daily WHERE devices > 0 GROUP BY client, version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[ClientKey]string{}
	for rows.Next() {
		var k ClientKey
		var day string
		if err := rows.Scan(&k.Client, &k.Version, &day); err != nil {
			return nil, err
		}
		out[k] = day
	}
	return out, rows.Err()
}

// ClientPeriod counts the days days that end with the day of last: the distinct people with a session of each key
// counted in them, and those sessions, never less than the highest single day. A session used only while nothing was
// counted is left out, and so are restricted ones and those made after the period.
func ClientPeriod(ctx context.Context, q Q, last time.Time, days int) (map[ClientKey]ClientCount, error) {
	end := last.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	begin := end.AddDate(0, 0, -days)
	out := map[ClientKey]ClientCount{}
	versions := map[ClientKey]bool{}
	rows, err := q.Query(ctx, `SELECT client, version, MAX(people), MAX(devices) FROM site_client_daily
		WHERE day >= ? AND day <= ? AND devices > 0 GROUP BY client, version`, UsageDay(begin), UsageDay(last))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	highest := map[ClientKey]ClientCount{}
	for rows.Next() {
		var k ClientKey
		var c ClientCount
		if err := rows.Scan(&k.Client, &k.Version, &c.People, &c.Devices); err != nil {
			return nil, err
		}
		highest[k] = c
		if namedVersion(k.Version) {
			versions[k] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	ss, err := q.Query(ctx, `SELECT user_id, platform, os, browser, app_version, method FROM sessions WHERE client_day >= ? AND created < ?`, UsageDay(begin), ms(end))
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	people := map[ClientKey]map[string]bool{}
	for ss.Next() {
		var user, method string
		var c clientinfo.Client
		if err := ss.Scan(&user, &c.Platform, &c.OS, &c.Browser, &c.Version, &method); err != nil {
			return nil, err
		}
		if strings.HasPrefix(method, "restricted:") {
			continue
		}
		for _, k := range clientKeys(c) {
			if namedVersion(k.Version) && !versions[k] {
				if len(versions) >= MaxClientVersions {
					k.Version = clientVersionOther
				} else {
					versions[k] = true
				}
			}
			if people[k] == nil {
				people[k] = map[string]bool{}
			}
			people[k][user] = true
			n := out[k]
			n.Devices++
			out[k] = n
		}
	}
	if err := ss.Err(); err != nil {
		return nil, err
	}
	for k, who := range people {
		n := out[k]
		n.People = int64(len(who))
		out[k] = n
	}
	for k, h := range highest {
		n := out[k]
		out[k] = ClientCount{max(n.People, h.People), max(n.Devices, h.Devices)}
	}
	return out, nil
}

// WriteClientPeriods writes, once, what the 7 and 30 days that ended with the day of ended came to, on that day's
// rows: what the overview compares with later. A day before the counts begin has none.
func (s *Store) WriteClientPeriods(ctx context.Context, ended time.Time) error {
	day := UsageDay(ended)
	return s.Tx(ctx, func(q Q) error {
		var written, begun int64
		if err := q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM site_client_daily WHERE day = ? AND people7 IS NOT NULL),
			(SELECT COUNT(*) FROM site_client_daily WHERE day <= ? AND devices > 0)`, day, day).Scan(&written, &begun); err != nil {
			return err
		}
		if written > 0 || begun == 0 {
			return nil
		}
		week, err := ClientPeriod(ctx, q, ended, 7)
		if err != nil {
			return err
		}
		month, err := ClientPeriod(ctx, q, ended, 30)
		if err != nil {
			return err
		}
		for k, m := range month {
			w := week[k]
			if _, err := q.Exec(ctx, `INSERT INTO site_client_daily(day, client, version, people7, devices7, people30, devices30) VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (day, client, version) DO UPDATE SET people7 = excluded.people7, devices7 = excluded.devices7,
				people30 = excluded.people30, devices30 = excluded.devices30`,
				day, k.Client, k.Version, w.People, w.Devices, m.People, m.Devices); err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneClientUsage deletes the days, of the counts and of the versions, that are no longer kept at now.
func PruneClientUsage(ctx context.Context, q Q, now time.Time) (int64, error) {
	first := UsageDay(now.UTC().AddDate(0, -ClientUsageMonths, 0))
	var all int64
	for _, stmt := range []string{`DELETE FROM site_client_daily WHERE day < ?`, `DELETE FROM site_version_daily WHERE day < ?`} {
		res, err := q.Exec(ctx, stmt, first)
		if err != nil {
			return all, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return all, err
		}
		all += n
	}
	return all, nil
}
