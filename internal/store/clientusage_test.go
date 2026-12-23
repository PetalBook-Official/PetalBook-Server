package store_test

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func desktopOf(version string) clientinfo.Client {
	return clientinfo.Client{Platform: "desktop", OS: "windows", Version: version}
}

func mkSession(t *testing.T, st *store.Store, id, user string, at time.Time) {
	t.Helper()
	if err := store.InsertSession(ctx, st.Q(), store.Session{ID: id, UserID: user, Created: at, LastUsed: at, Info: desktopOf("1.2.0")}); err != nil {
		t.Fatal(err)
	}
}

// dayCounts is the counts of the apps' versions on a day, "version=people/devices".
func dayCounts(t *testing.T, st *store.Store, day string) []string {
	t.Helper()
	rows, err := store.ClientDays(ctx, st.Q(), day)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.Day == day && r.Version != "" {
			out = append(out, fmt.Sprintf("%s=%d/%d", r.Version, r.People, r.Devices))
		}
	}
	slices.Sort(out)
	return out
}

// A device that goes back to a version it used earlier in the day is not counted under it again.
func TestAVersionUsedAgainOnTheSameDayCountsItsDeviceOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		mkUser(t, st, "u1", "ada", "member")
		mkSession(t, st, "s1", "u1", at)
		say := func(version string, at time.Time) {
			t.Helper()
			if err := st.NoteClientUse(ctx, store.ClientUse{SessionID: "s1", UserID: "u1", Client: desktopOf(version), Write: true, Count: true, At: at}); err != nil {
				t.Fatal(err)
			}
		}
		for i, v := range []string{"1.2.0", "1.3.0", "1.2.0", "1.3.0"} {
			say(v, at.Add(time.Duration(i)*time.Hour))
		}
		if got := dayCounts(t, st, "2026-12-01"); !slices.Equal(got, []string{"1.2.0=1/1", "1.3.0=1/1"}) {
			t.Fatal(got)
		}
		// The next day it is counted anew.
		say("1.2.0", at.AddDate(0, 0, 1))
		if got := dayCounts(t, st, "2026-12-02"); !slices.Equal(got, []string{"1.2.0=1/1"}) {
			t.Fatal(got)
		}
		// Past the cap of versions, two of them are the one "other".
		for i := range store.MaxClientVersions {
			if _, err := st.Q().Exec(ctx, `INSERT INTO site_client_daily(day, client, version, people, devices) VALUES ('2026-12-03', 'ios', ?, 0, 0)`, fmt.Sprint(i)); err != nil {
				t.Fatal(err)
			}
		}
		for i, v := range []string{"2.0", "3.0", "2.0"} {
			say(v, at.AddDate(0, 0, 2).Add(time.Duration(i)*time.Hour))
		}
		if got := dayCounts(t, st, "2026-12-03"); !slices.Contains(got, "other=1/1") {
			t.Fatal(got)
		}
	})
}

// Ending a person's sessions while one of them is counted: neither waits for the other in a circle.
func TestCountingAndEndingAPersonsSessionsDoNotDeadlock(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if st.Dialect() != store.Postgres {
			t.Skip("SQLite has one writer")
		}
		now := time.Now()
		mkUser(t, st, "u1", "ada", "member")
		// Written in this order, so a delete of both reaches b first.
		mkSession(t, st, "b", "u1", now)
		mkSession(t, st, "a", "u1", now)
		waiting := func(want int) {
			t.Helper()
			for range 500 {
				var n int
				if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n == want {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("not %d waiting", want)
		}
		held, release := make(chan struct{}), make(chan struct{})
		holder, counting, ending := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() {
			holder <- st.Tx(ctx, func(q store.Q) error {
				_, err := q.Exec(ctx, `SELECT 1 FROM sessions WHERE id = 'a' FOR UPDATE`)
				close(held)
				<-release
				return err
			})
		}()
		<-held
		go func() {
			counting <- st.NoteClientUse(ctx, store.ClientUse{SessionID: "a", UserID: "u1", Client: desktopOf("1.3.0"), Write: true, Count: true, At: now})
		}()
		waiting(1)
		go func() {
			ending <- st.Tx(ctx, func(q store.Q) error {
				return store.DeleteUserSessions(ctx, q, "u1", "", store.EndPassword, now)
			})
		}()
		waiting(2)
		close(release)
		for what, c := range map[string]chan error{"holding": holder, "counting": counting, "ending": ending} {
			if err := <-c; err != nil {
				t.Errorf("%s: %v", what, err)
			}
		}
	})
}

// Two servers on one database share no memory: a person whose sessions they count at once is one person.
func TestTwoServersCountAPersonOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if st.Dialect() != store.Postgres {
			t.Skip("one server has a SQLite database to itself")
		}
		var name string
		if err := st.Q().QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(os.Getenv(storetest.EnvPostgres))
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		other, err := store.Open(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		now := time.Now()
		const people = 20
		for i := range people {
			user := fmt.Sprintf("u%d", i)
			mkUser(t, st, user, user, "member")
			mkSession(t, st, user+"a", user, now)
			mkSession(t, st, user+"b", user, now)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for session, on := range map[string]*store.Store{user + "a": st, user + "b": other} {
				wg.Go(func() {
					<-start
					if err := on.NoteClientUse(ctx, store.ClientUse{SessionID: session, UserID: user, Count: true, At: now}); err != nil {
						t.Error(err)
					}
				})
			}
			close(start)
			wg.Wait()
		}
		if got := dayCounts(t, st, store.UsageDay(now)); !slices.Equal(got, []string{fmt.Sprintf("1.2.0=%d/%d", people, 2*people)}) {
			t.Fatal(got)
		}
	})
}
