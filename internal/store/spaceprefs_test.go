package store_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func prefsCount(t *testing.T, st *store.Store, where string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM space_prefs WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func pin(t *testing.T, st *store.Store, user, space string, reach map[string]bool, max int, now time.Time) (bool, error) {
	t.Helper()
	var ok bool
	err := st.Tx(ctx, func(q store.Q) error {
		var err error
		ok, err = store.PinSpace(ctx, q, user, space, reach, max, now)
		return err
	})
	return ok, err
}

func visit(t *testing.T, st *store.Store, v ...store.Visit) {
	t.Helper()
	if err := st.Tx(ctx, func(q store.Q) error { return store.RecordVisits(ctx, q, v) }); err != nil {
		t.Fatal(err)
	}
}

// A row exists only once a person pins or visits; pins and visits are independent, a visit only moves forward, a
// pin is idempotent and stops at the limit among the spaces reached, and a row goes when it holds neither.
func TestSpacePrefs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "A", "a", "member")
		mkUser(t, st, "B", "b", "member")
		for _, id := range []string{"S1", "S2", "S3"} {
			mkSpace(t, st, id, id)
		}
		t0 := time.UnixMilli(1_700_000_000_000)
		if p, err := store.SpacePrefs(ctx, st.Q(), "A"); err != nil || len(p) != 0 {
			t.Fatalf("a person with no prefs: %v %v", p, err)
		}
		all := map[string]bool{"S1": true, "S2": true, "S3": true}

		if ok, err := pin(t, st, "A", "S1", all, 2, t0); err != nil || !ok {
			t.Fatal(ok, err)
		}
		// Pinning a pinned space changes nothing, not even its place.
		if ok, err := pin(t, st, "A", "S1", all, 2, t0.Add(time.Hour)); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if ok, err := pin(t, st, "A", "S2", all, 2, t0.Add(time.Minute)); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if ok, err := pin(t, st, "A", "S3", all, 2, t0.Add(2*time.Minute)); err != nil || ok {
			t.Fatalf("the third pin of two: %v %v", ok, err)
		}
		// A pin of a space the person no longer reaches counts toward nothing.
		if ok, err := pin(t, st, "A", "S3", map[string]bool{"S2": true, "S3": true}, 2, t0.Add(2*time.Minute)); err != nil || !ok {
			t.Fatalf("S1 is out of reach, so one is pinned: %v %v", ok, err)
		}
		p, err := store.SpacePrefs(ctx, st.Q(), "A")
		if err != nil {
			t.Fatal(err)
		}
		if !p["S1"].PinnedAt.Equal(t0) || !p["S2"].PinnedAt.Equal(t0.Add(time.Minute)) || !p["S3"].PinnedAt.Equal(t0.Add(2*time.Minute)) {
			t.Fatalf("pins in the order they were made: %v", p)
		}
		if _, err := pin(t, st, "A", "NOSUCH", all, 20, t0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a space that is not there: %v", err)
		}
		if _, err := pin(t, st, "NOBODY", "S1", all, 20, t0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a person who is not there: %v", err)
		}
		// Another person's prefs are their own.
		if p, _ := store.SpacePrefs(ctx, st.Q(), "B"); len(p) != 0 {
			t.Fatalf("B has A's: %v", p)
		}

		// Visits: the first makes the row, a later one moves it forward, an older one does not move it back; a
		// visit keeps the pin, a pin keeps the visit; a person or space gone since does not fail the others.
		visit(t, st, store.Visit{UserID: "A", SpaceID: "S1", At: t0.Add(time.Hour)}, store.Visit{UserID: "B", SpaceID: "S2", At: t0},
			store.Visit{UserID: "A", SpaceID: "GONE", At: t0}, store.Visit{UserID: "GONE", SpaceID: "S1", At: t0})
		visit(t, st, store.Visit{UserID: "A", SpaceID: "S1", At: t0.Add(30 * time.Minute)})
		p, _ = store.SpacePrefs(ctx, st.Q(), "A")
		if !p["S1"].VisitedAt.Equal(t0.Add(time.Hour)) || !p["S1"].PinnedAt.Equal(t0) {
			t.Fatalf("a visit moved forward, the pin kept: %v", p["S1"])
		}
		if n := prefsCount(t, st, `space_id = 'GONE' OR user_id = 'GONE'`); n != 0 {
			t.Fatalf("%d rows of what is not there", n)
		}
		if _, ok := p["S2"]; !ok {
			t.Fatal("A's S2 pin is gone")
		}
		if n := prefsCount(t, st, `user_id = 'B'`); n != 1 {
			t.Fatalf("B's visit: %d rows", n)
		}

		// Unpinning keeps the visit; a row with neither goes; unpinning what is not pinned is nothing.
		unpin := func(user, space string) {
			t.Helper()
			if err := st.Tx(ctx, func(q store.Q) error { return store.UnpinSpace(ctx, q, user, space) }); err != nil {
				t.Fatal(err)
			}
		}
		unpin("A", "S1")
		unpin("A", "S2")
		unpin("A", "S2")
		unpin("A", "NOSUCH")
		p, _ = store.SpacePrefs(ctx, st.Q(), "A")
		if !p["S1"].PinnedAt.IsZero() || p["S1"].VisitedAt.IsZero() {
			t.Fatalf("unpinned, visited: %v", p["S1"])
		}
		if _, ok := p["S2"]; ok {
			t.Fatal("a row of neither a pin nor a visit stays")
		}
	})
}

// The rows go with the space (the foreign key, and the explicit delete of a recycled or purged one) and with the
// account's purge.
func TestSpacePrefsGoWithTheSpaceAndThePerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "A", "a", "member")
		mkSpace(t, st, "S1", "one")
		mkSpace(t, st, "S2", "two")
		all := map[string]bool{"S1": true, "S2": true}
		now := time.Now()
		for _, s := range []string{"S1", "S2"} {
			if _, err := pin(t, st, "A", s, all, 20, now); err != nil {
				t.Fatal(err)
			}
		}
		err := st.Tx(ctx, func(q store.Q) error {
			_, err := store.DeleteSpace(ctx, q, store.AllTenants(), "S1")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := prefsCount(t, st, `space_id = 'S1'`); n != 0 {
			t.Fatalf("%d rows of a deleted space", n)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE users SET deleted_at = ?, recycle_item = 'I1' WHERE id = 'A'`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "A", "I1", now) }); err != nil {
			t.Fatal(err)
		}
		if n := prefsCount(t, st, `user_id = 'A'`); n != 0 {
			t.Fatalf("%d rows of a purged person", n)
		}
	})
}

// Reading a person's prefs is one query, whatever the number of spaces, and on SQLite it searches the primary key.
func TestSpacePrefsAreOneQuery(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "A", "a", "member")
		const n = 300
		for i := range n {
			mkSpace(t, st, fmt.Sprintf("S%04d", i), "s")
		}
		now := time.Now()
		bulk(t, st, "space_prefs", "user_id, space_id, pinned_at, visited_at", n, 100, func(i int) []any {
			return []any{"A", fmt.Sprintf("S%04d", i), nil, now.UnixMilli()}
		})
		pq := &planQ{Q: st.Q(), d: st.Dialect()}
		p, err := store.SpacePrefs(ctx, pq, "A")
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != n || len(pq.plans) != 1 {
			t.Fatalf("%d spaces read with %d queries", len(p), len(pq.plans))
		}
		if st.Dialect() == store.SQLite && !strings.Contains(pq.plans[0], "SEARCH") {
			t.Fatalf("the plan scans: %s", pq.plans[0])
		}
	})
}

// The measured sizes of many spaces come in chunks of one query each; a space never measured has none.
func TestSpaceSizes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "A", "a", "member")
		const n = 1100
		ids := make([]string, n)
		for i := range n {
			ids[i] = fmt.Sprintf("S%04d", i)
			mkSpace(t, st, ids[i], "s")
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET size_bytes = 7 WHERE id = ?`, ids[n-1]); err != nil {
			t.Fatal(err)
		}
		got, err := store.SpaceSizes(ctx, st.Q(), ids)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[ids[n-1]] != 7 {
			t.Fatalf("got %v", got)
		}
		if got, err := store.SpaceSizes(ctx, st.Q(), nil); err != nil || len(got) != 0 {
			t.Fatalf("no ids: %v %v", got, err)
		}
	})
}
