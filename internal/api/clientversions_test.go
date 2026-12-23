package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

// kept is a session as it is kept: what its client said, when it was used last and how it began.
type kept struct {
	user, id     string
	platform, os string
	version      string
	ago          time.Duration // since it was used last
	method       string
}

func keepSessions(t *testing.T, a *acc, sessions ...kept) {
	t.Helper()
	for _, s := range sessions {
		at := a.clock.Now().Add(-s.ago)
		if err := store.InsertSession(context.Background(), a.st.Q(), store.Session{
			ID: s.id, UserID: mustUserID(t, a, s.user), Created: at, LastUsed: at, Method: s.method,
			Info: clientinfo.Client{Platform: s.platform, OS: s.os, Version: s.version},
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func windowsAt(user, id, version string, ago time.Duration) kept {
	return kept{user: user, id: id, platform: "desktop", os: "windows", version: version, ago: ago}
}

func iosAt(user, id, version string, ago time.Duration) kept {
	return kept{user: user, id: id, platform: "ios", os: "ios", version: version, ago: ago}
}

type versionsResp struct {
	Enabled         bool
	Client          string
	Today, From, To string
	Since           *string
	Clients         []struct {
		Client          string
		People, Devices int64
	}
	Versions []struct {
		Version string
		Rank    *int
	}
	Days []struct {
		Day             string
		Counted         bool
		People, Devices []int64
	}
}

func versionsOf(t *testing.T, c *client, query string) versionsResp {
	t.Helper()
	r := c.do("GET", "/api/admin/usage/versions"+query, nil).want(t, 200, "")
	var out versionsResp
	if err := json.Unmarshal([]byte(r.raw), &out); err != nil {
		t.Fatal(err)
	}
	if out.Clients == nil || out.Versions == nil || out.Days == nil {
		t.Fatalf("a list is missing: %s", r.raw)
	}
	for _, d := range out.Days {
		want := len(out.Versions)
		if !d.Counted {
			want = 0
		}
		if d.People == nil || d.Devices == nil || len(d.People) != want || len(d.Devices) != want {
			t.Fatalf("%s is not aligned with the versions: %s", d.Day, r.raw)
		}
	}
	return out
}

// listed is the versions of the answer, "version#rank".
func (v versionsResp) listed() []string {
	out := []string{}
	for _, x := range v.Versions {
		rank := "-"
		if x.Rank != nil {
			rank = fmt.Sprint(*x.Rank)
		}
		out = append(out, x.Version+"#"+rank)
	}
	return out
}

// on is who was where on a day, "version=people/devices" in the order of the versions; "not counted" for a day
// that was not.
func (v versionsResp) on(t *testing.T, day string) []string {
	t.Helper()
	for _, d := range v.Days {
		if d.Day != day {
			continue
		}
		if !d.Counted {
			return []string{"not counted"}
		}
		out := []string{}
		for i, x := range v.Versions {
			if d.Devices[i] > 0 {
				out = append(out, fmt.Sprintf("%s=%d/%d", x.Version, d.People[i], d.Devices[i]))
			}
		}
		return out
	}
	t.Fatalf("no %s in %s..%s", day, v.From, v.To)
	return nil
}

func (v versionsResp) platforms() []string {
	out := []string{}
	for _, c := range v.Clients {
		out = append(out, fmt.Sprintf("%s=%d/%d", c.Client, c.People, c.Devices))
	}
	return out
}

func wantList(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s:\n got %q\nwant %q", what, got, want)
	}
}

// versionRows is what is kept of a day, "client version=people/devices".
func versionRows(t *testing.T, a *acc, day string) []string {
	t.Helper()
	rows, err := a.st.Q().Query(context.Background(), `SELECT client, version, people, devices FROM site_version_daily WHERE day = ?`, day)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var c, v string
		var p, d int64
		if err := rows.Scan(&c, &v, &p, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s=%d/%d", c, v, p, d))
	}
	slices.Sort(out)
	return out
}

// noon moves the clock to the next noon (UTC), so that an hour ago is today.
func noon(a *acc) {
	now := a.clock.Now().UTC()
	a.clock.Advance(now.Truncate(24 * time.Hour).Add(36 * time.Hour).Sub(now))
}

// versionsFx is an administrator, whose own session is no app's, and the people named, at a noon long enough
// after the first of them that sessions of weeks ago can be made.
func versionsFx(t *testing.T, a *acc, people ...string) {
	t.Helper()
	a.setup("root", pw)
	for _, name := range people {
		a.addUser(name, pw, "member")
	}
	a.clock.Advance(40 * 24 * time.Hour)
	noon(a)
}

func admin(t *testing.T, a *acc) *client {
	t.Helper()
	return signInAs(t, a, "root", webHeader, firefoxUA)
}

func sweepVersions(t *testing.T, a *acc) {
	t.Helper()
	if err := a.mgr.SweepClientUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func dayAt(a *acc, ago int) string { return store.UsageDay(a.clock.Now().AddDate(0, 0, -ago)) }

func TestHowAnUpgradeSpreads(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a, "ada", "bo", "cy")
		day := 24 * time.Hour
		keepSessions(t, a,
			windowsAt("ada", "a1", "1.9.0", time.Hour),
			// Bo has two devices on different versions, and another platform.
			windowsAt("bo", "b1", "1.9.0", time.Hour),
			windowsAt("bo", "b2", "1.10.0", 2*day),
			iosAt("bo", "b3", "2.0", 5*day),
			// Cy's app says no version.
			windowsAt("cy", "c1", "", 2*time.Hour),
		)
		first := dayAt(a, 0)
		u := versionsOf(t, admin(t, a), "")
		if !u.Enabled || u.Since != nil || u.Client != "desktop.windows" || u.Today != first || u.To != first || len(u.Days) != 30 || u.From != dayAt(a, 29) {
			t.Fatalf("before anything is kept: %+v", u)
		}
		wantList(t, "versions", u.listed(), "1.10.0#1", "1.9.0#2", "unknown#-")
		wantList(t, "today", u.on(t, first), "1.10.0=0/1", "1.9.0=2/2", "unknown=1/1")
		wantList(t, "yesterday", u.on(t, dayAt(a, 1)), "not counted")
		wantList(t, "platforms", u.platforms(), "desktop.windows=3/4", "ios=1/1")

		a.clock.Advance(day)
		sweepVersions(t, a)
		kept := []string{" =3/5", "desktop.windows 1.10.0=0/1", "desktop.windows 1.9.0=2/2", "desktop.windows unknown=1/1", "ios 2.0=1/1"}
		wantList(t, "kept", versionRows(t, a, first), kept...)
		// Ada upgrades; the day that was written stays, also when the sweep runs again.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE sessions SET app_version = '1.10.0', last_used = ? WHERE id = 'a1'`, a.clock.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		sweepVersions(t, a)
		wantList(t, "kept after the upgrade", versionRows(t, a, first), kept...)
		second := dayAt(a, 0)
		a.clock.Advance(day)
		sweepVersions(t, a)
		// The sweep does not run for the next day.
		a.clock.Advance(2 * day)
		sweepVersions(t, a)
		missed, fourth, today := dayAt(a, 2), dayAt(a, 1), dayAt(a, 0)

		b := admin(t, a)
		u = versionsOf(t, b, "")
		if u.Since == nil || *u.Since != first || u.From != dayAt(a, 29) || u.To != today {
			t.Fatalf("%+v", u)
		}
		wantList(t, "first", u.on(t, first), "1.10.0=0/1", "1.9.0=2/2", "unknown=1/1")
		wantList(t, "second", u.on(t, second), "1.10.0=1/2", "1.9.0=1/1", "unknown=1/1")
		wantList(t, "missed", u.on(t, missed), "not counted")
		wantList(t, "fourth", u.on(t, fourth), "1.10.0=1/2", "1.9.0=1/1", "unknown=1/1")
		wantList(t, "today", u.on(t, today), "1.10.0=1/2", "1.9.0=1/1", "unknown=1/1")
		// The people of a day's versions are the platform's.
		for _, d := range u.Days {
			var people int64
			for _, n := range d.People {
				people += n
			}
			if d.Counted && people != 3 {
				t.Fatal(d.Day, people)
			}
		}
		// A range: from before what is kept is moved up; the versions are all of them whatever the range.
		u = versionsOf(t, b, "?client=desktop.windows&from=2000-01-01&to="+second)
		if u.From != first || u.To != second || len(u.Days) != 2 || u.Days[0].Day != first {
			t.Fatalf("%+v", u)
		}
		wantList(t, "versions", u.listed(), "1.10.0#1", "1.9.0#2", "unknown#-")
		u = versionsOf(t, b, "?client=ios&from="+fourth+"&to="+fourth)
		wantList(t, "ios", u.on(t, fourth), "2.0=1/1")
		if u.Client != "ios" || len(u.Days) != 1 {
			t.Fatalf("%+v", u)
		}
		// A range that ends before anything is kept has nothing counted.
		u = versionsOf(t, b, "?from=2000-01-01&to=2000-01-05")
		if u.From != u.To || len(u.Days) != 1 || u.Days[0].Counted {
			t.Fatalf("%+v", u)
		}
		// A platform nobody uses has nothing, and is no error.
		u = versionsOf(t, b, "?client=android")
		if u.Client != "android" || len(u.Versions) != 0 || len(u.Days) != 30 || !u.Days[29].Counted {
			t.Fatalf("%+v", u)
		}
		// The platforms of kept days stay, with 0, when nobody is on them now.
		if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM sessions WHERE platform = 'ios'`); err != nil {
			t.Fatal(err)
		}
		u = versionsOf(t, b, "?client=ios")
		wantList(t, "platforms", u.platforms(), "desktop.windows=3/4", "ios=0/0")
		wantList(t, "ios", u.listed(), "2.0#1")

		// Thirteen months, then the days go.
		a.clock.Advance(400 * day)
		if _, err := store.PruneClientUsage(context.Background(), a.st.Q(), a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM site_version_daily`).Scan(&n); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	})
}

func TestADayWithNobodyOnAnAppIsCountedOnceADayIsKept(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a, "ada")
		// Nothing is kept yet: a day with nobody on any app may be one before the server.
		sweepVersions(t, a)
		wantList(t, "before the first day", versionRows(t, a, dayAt(a, 1)))
		if u := versionsOf(t, admin(t, a), ""); u.Since != nil || u.Days[28].Counted {
			t.Fatalf("%+v", u)
		}
		keepSessions(t, a, windowsAt("ada", "a1", "1.0", time.Hour))
		a.clock.Advance(24 * time.Hour)
		sweepVersions(t, a)
		wantList(t, "the first day", versionRows(t, a, dayAt(a, 1)), " =1/1", "desktop.windows 1.0=1/1")
		if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM sessions WHERE id = 'a1'`); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(24 * time.Hour)
		sweepVersions(t, a)
		wantList(t, "after it", versionRows(t, a, dayAt(a, 1)), " =0/0")
	})
}

func TestWhoIsNotAmongThoseOnAVersion(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a, "ada", "bo")
		day := 24 * time.Hour
		keepSessions(t, a,
			windowsAt("ada", "a1", "1.0", 29*day), // the first of the 30 days
			windowsAt("ada", "a2", "0.9", 30*day), // before them
			// A restricted session, used later than the other one; a browser has no versions.
			kept{user: "bo", id: "b1", platform: "desktop", os: "windows", version: "3.0", method: "restricted:passkey"},
			kept{user: "bo", id: "b2", platform: "web", os: "windows", version: "b7"},
			kept{user: "bo", id: "b3", platform: "android", os: "android", version: "1.0", ago: time.Hour},
		)
		u := versionsOf(t, admin(t, a), "")
		wantList(t, "platforms", u.platforms(), "android=1/1", "desktop.windows=1/1")
		if u.Client != "android" { // as many people: by the name
			t.Fatal(u.Client)
		}
		u = versionsOf(t, admin(t, a), "?client=desktop.windows")
		wantList(t, "versions", u.listed(), "1.0#1")
		// A session made after a day has ended is not of that day.
		a.clock.Advance(day)
		keepSessions(t, a, iosAt("ada", "a3", "1.0", time.Hour))
		sweepVersions(t, a)
		wantList(t, "kept", versionRows(t, a, dayAt(a, 1)), " =2/2", "android 1.0=1/1", "desktop.windows 1.0=1/1")
	})
}

// Sessions used at the same moment: the higher version is where the person is. Versions that are the same share a
// rank, and what is no version number has none.
func TestVersionsThatTieOrCanNotBeCompared(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a, "ada", "bo", "cy", "di", "ed")
		keepSessions(t, a,
			windowsAt("ada", "a1", "1.0.0-rc.2", time.Hour),
			windowsAt("ada", "a2", "1.0.0-rc.10", time.Hour),
			windowsAt("bo", "b1", "1.2", time.Hour),
			windowsAt("cy", "c1", "1.2.0", time.Hour),
			windowsAt("di", "d1", "nightly", time.Hour),
			windowsAt("ed", "e1", "1.0.0", time.Hour),
		)
		u := versionsOf(t, admin(t, a), "")
		wantList(t, "versions", u.listed(), "1.2#1", "1.2.0#1", "1.0.0#2", "1.0.0-rc.10#3", "1.0.0-rc.2#4", "nightly#-")
		wantList(t, "today", u.on(t, u.Today), "1.2=1/1", "1.2.0=1/1", "1.0.0=1/1", "1.0.0-rc.10=1/1", "1.0.0-rc.2=0/1", "nightly=1/1")
	})
}

func TestAtMostTwoHundredVersionsAreKeptAndTheTotalsHold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a, "ada", "bo")
		var sessions []kept
		// 1.0 to 1.204, one device each; ada's last one is 1.0, so it has a person. Bo has one of iOS.
		for i := range 205 {
			sessions = append(sessions, windowsAt("ada", fmt.Sprintf("a%03d", i), fmt.Sprintf("1.%d", i), time.Duration(i+1)*time.Minute))
		}
		sessions[0].ago = 0
		sessions = append(sessions, iosAt("bo", "b1", "0.1", 0))
		keepSessions(t, a, sessions...)
		// Those with people (1.0 and iOS 0.1), then the newest of the others; 1.1 to 1.6 are summed up.
		check := func(u versionsResp, day string) {
			t.Helper()
			l, on := u.listed(), u.on(t, day)
			if len(l) != 200 || len(on) != 200 {
				t.Fatal(len(l), len(on), l)
			}
			wantList(t, "newest", l[:2], "1.204#1", "1.203#2")
			wantList(t, "oldest", l[197:], "1.7#198", "1.0#199", "other#-")
			wantList(t, "counts", on[197:], "1.7=0/1", "1.0=1/1", "other=0/6")
		}
		b := admin(t, a)
		check(versionsOf(t, b, "?client=desktop.windows"), dayAt(a, 0))
		day := dayAt(a, 0)
		a.clock.Advance(24 * time.Hour)
		sweepVersions(t, a)
		rows := versionRows(t, a, day)
		if len(rows) != 202 || !slices.Contains(rows, "desktop.windows other=0/6") || !slices.Contains(rows, " =2/206") {
			t.Fatal(len(rows), rows)
		}
		check(versionsOf(t, admin(t, a), "?client=desktop.windows"), day)
		// Over many days there can be more than a day holds: the list keeps those that had the most people.
		for i := range 50 {
			if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO site_version_daily(day, client, version, people, devices)
				VALUES ('2026-01-01', 'desktop.windows', ?, 2, 3)`, fmt.Sprintf("0.%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO site_version_daily(day, client, version, people, devices) VALUES ('2026-01-01', '', '', 100, 150)`); err != nil {
			t.Fatal(err)
		}
		u := versionsOf(t, admin(t, a), "?client=desktop.windows&from=2026-01-01&to=2026-01-01")
		var people, devices int64
		for i := range u.Versions {
			people += u.Days[0].People[i]
			devices += u.Days[0].Devices[i]
		}
		if len(u.Versions) != 201 || people != 100 || devices != 150 {
			t.Fatal(len(u.Versions), people, devices)
		}
	})
}

func TestNoVersionsAreKeptWhileTheOverviewIsOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a, "ada")
		keepSessions(t, a, windowsAt("ada", "a1", "1.0", time.Hour))
		admin(t, a).putSetting("usage.overview", false).want(t, 200, "")
		sweepVersions(t, a)
		r := admin(t, a).do("GET", "/api/admin/usage/versions", nil).want(t, 200, "")
		if jsonText(r.body) != `{"enabled":false}` {
			t.Fatal(r.raw)
		}
		off := dayAt(a, 0)
		a.clock.Advance(24 * time.Hour)
		sweepVersions(t, a)
		// Turned on again: the days it was off on are not made up, neither the one that has ended nor today.
		admin(t, a).putSetting("usage.overview", true).want(t, 200, "")
		sweepVersions(t, a)
		wantList(t, "kept", versionRows(t, a, off))
		back := dayAt(a, 0)
		a.clock.Advance(24 * time.Hour)
		sweepVersions(t, a)
		wantList(t, "kept", versionRows(t, a, back))
		on := dayAt(a, 0)
		a.clock.Advance(24 * time.Hour)
		sweepVersions(t, a)
		wantList(t, "kept", versionRows(t, a, on), " =1/1", "desktop.windows 1.0=1/1")
	})
}

func TestWhatTheVersionsRefuse(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		versionsFx(t, a)
		b := admin(t, a)
		today, tomorrow := dayAt(a, 0), dayAt(a, -1)
		for _, q := range []string{
			"client=web.chrome", "client=desktop", "client=app", "client=unknown",
			"from=" + today, "to=" + today,
			"from=yesterday&to=" + today, "from=2026-1-1&to=" + today, "from=" + today + "&to=2026-02-30",
			"from=" + today + "&to=" + dayAt(a, 1),
			"from=" + today + "&to=" + tomorrow,
		} {
			b.do("GET", "/api/admin/usage/versions?"+q, nil).want(t, 400, "invalid")
		}
		versionsOf(t, b, "?client=desktop.other&from="+today+"&to="+today)
	})
}
