package store_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The drop area's rows (Core's docs/api.md, "Drop area" and its "As built"): a person's own items, their total
// under the person's lock, the expiry the sweep reads, and the files a purge or the cleanup finds.

var dropBase = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

func dropRow(user, kind string, bytes int64, at time.Time) store.DropItem {
	it := store.DropItem{ID: store.NewDropID(at), UserID: user, Kind: kind, Bytes: bytes, Created: at}
	switch kind {
	case "text":
		it.Text = strings.Repeat("x", int(bytes))
	case "link":
		it.URL = "https://example.org/"
	default:
		it.Name, it.Type = "a.bin", "application/octet-stream"
	}
	return it
}

func TestDropListIsPinnedFirstThenNewestFirstAndPagesByCursor(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		var ids []string
		for i := 0; i < 7; i++ {
			it := dropRow("U1", "text", 5, dropBase.Add(time.Duration(i)*time.Minute))
			it.Pinned = i == 1 || i == 3
			if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, it.ID)
		}
		if err := store.AddDropItem(ctx, st.Q(), dropRow("U2", "text", 5, dropBase), 1<<20); err != nil {
			t.Fatal(err)
		}
		want := []string{ids[3], ids[1], ids[6], ids[5], ids[4], ids[2], ids[0]}
		var got []string
		cursor := ""
		for {
			page, err := store.ListDropItems(ctx, st.Q(), "U1", cursor, 3, dropBase.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range page {
				got = append(got, it.ID)
			}
			if len(page) < 3 {
				break
			}
			cursor = store.DropCursor(page[len(page)-1])
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v want %v", got, want)
		}
		if _, err := store.ListDropItems(ctx, st.Q(), "U1", "garbage", 3, dropBase); !errors.Is(err, store.ErrInvalidCursor) {
			t.Fatalf("%v", err)
		}
	})
}

func TestDropItemsAreTheirPersonsAlone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		it := dropRow("U1", "text", 5, dropBase)
		if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
			t.Fatal(err)
		}
		now := dropBase.Add(time.Minute)
		if _, err := store.GetDropItem(ctx, st.Q(), "U2", it.ID, now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("get: %v", err)
		}
		if _, err := store.SetDropPinned(ctx, st.Q(), "U2", it.ID, true, dropBase, time.Time{}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("pin: %v", err)
		}
		if _, err := store.DeleteDropItem(ctx, st.Q(), "U2", it.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("delete: %v", err)
		}
		if l, _ := store.ListDropItems(ctx, st.Q(), "U2", "", 10, now); len(l) != 0 {
			t.Fatalf("%d", len(l))
		}
		if _, err := store.GetDropItem(ctx, st.Q(), "U1", it.ID, now); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDropRefusesPastTheTotalAndPastTheItemCountAndLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		if err := store.AddDropItem(ctx, st.Q(), dropRow("U1", "file", 600, dropBase), 1000); err != nil {
			t.Fatal(err)
		}
		err := store.AddDropItem(ctx, st.Q(), dropRow("U1", "file", 401, dropBase.Add(time.Second)), 1000)
		var qe *store.DropQuotaError
		if !errors.As(err, &qe) || qe.Limit != 1000 || qe.Used != 600 {
			t.Fatalf("%v", err)
		}
		// Exactly the room left is taken.
		if err := store.AddDropItem(ctx, st.Q(), dropRow("U1", "file", 400, dropBase.Add(2*time.Second)), 1000); err != nil {
			t.Fatal(err)
		}
		b, n, err := store.DropUsage(ctx, st.Q(), "U1")
		if err != nil || b != 1000 || n != 2 {
			t.Fatalf("%d %d %v", b, n, err)
		}
		// Another person's room is their own.
		mkUser(t, st, "U2", "u2", "member")
		if err := store.AddDropItem(ctx, st.Q(), dropRow("U2", "file", 900, dropBase), 1000); err != nil {
			t.Fatal(err)
		}
		// The count: fill to the cap with one-byte items.
		mkUser(t, st, "U3", "u3", "member")
		for i := 0; i < store.DropMaxItems; i++ {
			if err := store.AddDropItem(ctx, st.Q(), dropRow("U3", "text", 1, dropBase.Add(time.Duration(i)*time.Millisecond)), 1<<30); err != nil {
				t.Fatalf("%d: %v", i, err)
			}
		}
		if err := store.AddDropItem(ctx, st.Q(), dropRow("U3", "text", 1, dropBase.Add(time.Hour)), 1<<30); !errors.Is(err, store.ErrDropFull) {
			t.Fatalf("%v", err)
		}
	})
}

func TestDropTotalHoldsUnderParallelAdds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		const n, size, cap = 20, 100, 550
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = store.AddDropItem(ctx, st.Q(), dropRow("U1", "file", size, dropBase.Add(time.Duration(i)*time.Millisecond)), cap)
			}()
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			var qe *store.DropQuotaError
			switch {
			case err == nil:
				ok++
			case !errors.As(err, &qe):
				t.Fatalf("%v", err)
			}
		}
		b, items, _ := store.DropUsage(ctx, st.Q(), "U1")
		if ok != 5 || b != 500 || items != 5 {
			t.Fatalf("%d taken, %d bytes, %d items", ok, b, items)
		}
	})
}

func TestDropExpiryIsPerItemAndChangingItRewritesTheUnpinned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		if d, err := store.DropExpiryDays(ctx, st.Q(), "U1"); err != nil || d != store.DropDefaultExpiryDays {
			t.Fatalf("%d %v", d, err)
		}
		day := 24 * time.Hour
		a, b := dropRow("U1", "text", 3, dropBase), dropRow("U1", "text", 3, dropBase.Add(time.Minute))
		a.Expires = dropBase.Add(7 * day)
		b.Pinned = true // a pinned item never expires
		for _, it := range []store.DropItem{a, b} {
			if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetDropExpiryDays(ctx, st.Q(), "U1", 1); err != nil {
			t.Fatal(err)
		}
		ga, _ := store.GetDropItem(ctx, st.Q(), "U1", a.ID, dropBase)
		gb, _ := store.GetDropItem(ctx, st.Q(), "U1", b.ID, dropBase)
		if !ga.Expires.Equal(dropBase.Add(day)) || !gb.Expires.IsZero() {
			t.Fatalf("%v %v", ga.Expires, gb.Expires)
		}
		if d, _ := store.DropExpiryDays(ctx, st.Q(), "U1"); d != 1 {
			t.Fatalf("%d", d)
		}
		if err := store.SetDropExpiryDays(ctx, st.Q(), "U1", 0); err != nil {
			t.Fatal(err)
		}
		if ga, _ = store.GetDropItem(ctx, st.Q(), "U1", a.ID, dropBase); !ga.Expires.IsZero() {
			t.Fatalf("never: %v", ga.Expires)
		}
		if d, _ := store.DropExpiryDays(ctx, st.Q(), "U1"); d != 0 {
			t.Fatalf("%d", d)
		}
		if err := store.SetDropExpiryDays(ctx, st.Q(), "U1", 3); err == nil {
			t.Fatal("3 days is not a choice")
		}
		// Pinning clears the time; unpinning sets the one the caller computed.
		until := dropBase.Add(2 * day)
		if g, err := store.SetDropPinned(ctx, st.Q(), "U1", a.ID, true, dropBase, time.Time{}); err != nil || !g.Pinned || !g.Expires.IsZero() {
			t.Fatalf("%+v %v", g, err)
		}
		if g, err := store.SetDropPinned(ctx, st.Q(), "U1", a.ID, false, dropBase, until); err != nil || g.Pinned || !g.Expires.Equal(until) {
			t.Fatalf("%+v %v", g, err)
		}
	})
}

func TestDropExpiryCountsFromWhenAnItemWasMadeOrLastUnpinned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		day := 24 * time.Hour
		it := dropRow("U1", "text", 3, dropBase)
		it.Expires = dropBase.Add(7 * day)
		if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
			t.Fatal(err)
		}
		// Pinned, then unpinned three days on: its days begin again there, and one day from then is its expiry.
		later := dropBase.Add(3 * day)
		if _, err := store.SetDropPinned(ctx, st.Q(), "U1", it.ID, true, dropBase.Add(day), time.Time{}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetDropPinned(ctx, st.Q(), "U1", it.ID, false, later, later.Add(7*day)); err != nil {
			t.Fatal(err)
		}
		if err := store.SetDropExpiryDays(ctx, st.Q(), "U1", 1); err != nil {
			t.Fatal(err)
		}
		g, err := store.GetDropItem(ctx, st.Q(), "U1", it.ID, later)
		if err != nil || !g.Expires.Equal(later.Add(day)) {
			t.Fatalf("%v %v: one day from the unpinning is %v", g.Expires, err, later.Add(day))
		}
		// A pin alone leaves the start where it was.
		if _, err := store.SetDropPinned(ctx, st.Q(), "U1", it.ID, true, later.Add(day), time.Time{}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetDropPinned(ctx, st.Q(), "U1", it.ID, false, later.Add(2*day), later.Add(3*day)); err != nil {
			t.Fatal(err)
		}
		if err := store.SetDropExpiryDays(ctx, st.Q(), "U1", 30); err != nil {
			t.Fatal(err)
		}
		if g, _ = store.GetDropItem(ctx, st.Q(), "U1", it.ID, later); !g.Expires.Equal(later.Add(2 * day).Add(30 * day)) {
			t.Fatalf("%v", g.Expires)
		}
	})
}

func TestDropExpiredItemsAreNotFoundAndTheSweepDeletesThemInBatchesKeepingThePinned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		past, future := dropBase.Add(time.Hour), dropBase.Add(48*time.Hour)
		now := dropBase.Add(2 * time.Hour)
		var expired []string
		for i := 0; i < 7; i++ {
			it := dropRow([]string{"U1", "U2"}[i%2], "file", 1, dropBase.Add(time.Duration(i)*time.Second))
			it.Expires = past
			if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
				t.Fatal(err)
			}
			expired = append(expired, it.ID)
		}
		keep := dropRow("U1", "file", 1, dropBase.Add(time.Minute))
		keep.Expires = future
		never := dropRow("U1", "file", 1, dropBase.Add(2*time.Minute))
		pinned := dropRow("U1", "file", 1, dropBase.Add(3*time.Minute))
		pinned.Pinned = true
		// Even a pinned row whose time was left in the past (it must not happen) is not swept.
		pinned.Expires = past
		for _, it := range []store.DropItem{keep, never, pinned} {
			if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.GetDropItem(ctx, st.Q(), "U1", expired[0], now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("an expired item is found: %v", err)
		}
		if l, _ := store.ListDropItems(ctx, st.Q(), "U1", "", 50, now); len(l) != 3 {
			t.Fatalf("%d listed", len(l))
		}
		var swept []string
		for {
			got, err := store.DeleteExpiredDrop(ctx, st.Q(), "", now, 3)
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range got {
				swept = append(swept, it.ID)
				if it.Kind != "file" {
					t.Fatalf("%+v", it)
				}
			}
			if len(got) < 3 {
				break
			}
		}
		if len(swept) != 7 {
			t.Fatalf("swept %d: %v", len(swept), swept)
		}
		for _, id := range []string{keep.ID, never.ID, pinned.ID} {
			if _, err := store.GetDropItem(ctx, st.Q(), "U1", id, dropBase); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
		}
	})
}

func TestDropFilesOfAPersonAndFilesKnown(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		f1, tx, f2 := dropRow("U1", "file", 1, dropBase), dropRow("U1", "text", 1, dropBase.Add(time.Second)), dropRow("U2", "file", 1, dropBase.Add(2*time.Second))
		for _, it := range []store.DropItem{f1, tx, f2} {
			if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
				t.Fatal(err)
			}
		}
		ids, err := store.DropFilesOfUser(ctx, st.Q(), "U1")
		if err != nil || len(ids) != 1 || ids[0] != f1.ID {
			t.Fatalf("%v %v", ids, err)
		}
		known, err := store.DropFilesKnown(ctx, st.Q(), []string{f1.ID, f2.ID, tx.ID, "nope"})
		if err != nil || !known[f1.ID] || !known[f2.ID] || known[tx.ID] || known["nope"] {
			t.Fatalf("%v %v", known, err)
		}
		// A purge of the account takes the rows (the files are the caller's).
		if err := st.Tx(ctx, func(q store.Q) error { return store.DeleteDropOfUser(ctx, q, "U1") }); err != nil {
			t.Fatal(err)
		}
		if b, n, _ := store.DropUsage(ctx, st.Q(), "U1"); b != 0 || n != 0 {
			t.Fatalf("%d %d", b, n)
		}
		if b, n, _ := store.DropUsage(ctx, st.Q(), "U2"); b != 1 || n != 1 {
			t.Fatalf("%d %d", b, n)
		}
	})
}

func TestDropIDsSortByTime(t *testing.T) {
	t.Parallel()
	a, b := store.NewDropID(dropBase), store.NewDropID(dropBase.Add(time.Millisecond))
	c := store.NewDropID(dropBase.Add(time.Millisecond))
	if !(a < b && b < c) || len(a) != len(b) {
		t.Fatal(a, b, c)
	}
	_ = fmt.Sprint(a)
}

// The drop area's statements are served by their indexes: the list (a range of one person's index, in its order, no
// sort), the total (an index alone), and the sweep (the partial index of what can expire).
func TestDropQueriesUseTheirIndexes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for u := 1; u <= 3; u++ {
			id := fmt.Sprintf("U%d", u)
			mkUser(t, st, id, "u"+id, "member")
			for i := 0; i < 300; i++ {
				it := dropRow(id, "text", 3, dropBase.Add(time.Duration(i)*time.Second))
				it.Pinned = i%9 == 0
				if i%2 == 0 {
					it.Expires = dropBase.Add(time.Duration(i) * time.Hour)
				}
				if i%3 == 0 {
					it.Key = fmt.Sprintf("k%d", i)
				}
				if err := store.AddDropItem(ctx, st.Q(), it, 1<<20); err != nil {
					t.Fatal(err)
				}
			}
		}
		now := dropBase.Add(24 * time.Hour).UnixMilli()
		withDearScans(t, st, func(q store.Q) {
			list := explain(t, st, q, `SELECT id FROM drop_items WHERE user_id = ? AND (expires = 0 OR expires > ?) ORDER BY pinned DESC, id DESC LIMIT 51`, "U1", now)
			if !usesIndex(st, list, "drop_items_list") {
				t.Errorf("the list:\n%s", list)
			}
			next := explain(t, st, q, `SELECT id FROM drop_items WHERE user_id = ? AND (expires = 0 OR expires > ?) AND (pinned < ? OR (pinned = ? AND id < ?)) ORDER BY pinned DESC, id DESC LIMIT 51`, "U1", now, 1, 1, "x")
			if !usesIndex(st, next, "drop_items_list") {
				t.Errorf("the next page:\n%s", next)
			}
			sum := explain(t, st, q, `SELECT COALESCE(SUM(bytes), 0), COUNT(*) FROM drop_items WHERE user_id = ?`, "U1")
			if !strings.Contains(sum, "drop_items_bytes") {
				t.Errorf("the total:\n%s", sum)
			}
			sweep := explain(t, st, q, `SELECT id FROM drop_items WHERE expires > 0 AND expires < ? AND pinned = 0 ORDER BY expires LIMIT 500`, now)
			if !usesIndex(st, sweep, "drop_items_expires") {
				t.Errorf("the sweep:\n%s", sweep)
			}
			keys := explain(t, st, q, `SELECT id FROM drop_items WHERE user_id = ? AND client_key IN (?,?) AND client_key <> '' AND (expires = 0 OR expires > ?)`, "U1", "k3", "k6", now)
			if !usesIndex(st, keys, "drop_items_key") {
				t.Errorf("the keys:\n%s", keys)
			}
			free := explain(t, st, q, `DELETE FROM drop_items WHERE user_id = ? AND client_key = ? AND client_key <> '' AND expires > 0 AND expires <= ?`, "U1", "k3", now)
			if !usesIndex(st, free, "drop_items_key") {
				t.Errorf("freeing a key:\n%s", free)
			}
		})
	})
}

// A person has one item with a key at most, the database sees to it; items without one are as many as they like, and
// another person's key is theirs.
func TestDropKeysAreOnePersonsOneEach(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		add := func(user, key string, at, expires time.Time) (store.DropItem, error) {
			it := dropRow(user, "text", 1, at)
			it.Key, it.Expires = key, expires
			return it, store.AddDropItem(ctx, st.Q(), it, 1<<20)
		}
		gone := dropBase.Add(time.Hour)
		for i, c := range []struct{ user, key string }{{"U1", "a"}, {"U1", ""}, {"U1", ""}, {"U2", "a"}} {
			if _, err := add(c.user, c.key, dropBase.Add(time.Duration(i)*time.Second), gone); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := add("U1", "a", dropBase.Add(time.Minute), gone); err == nil {
			t.Fatal("a second item with a key")
		}
		now := dropBase.Add(time.Minute)
		got, err := store.ListDropByKeys(ctx, st.Q(), "U1", []string{"a", "b"}, now)
		if err != nil || len(got) != 1 || got[0].Key != "a" || got[0].UserID != "U1" {
			t.Fatalf("%v %v", got, err)
		}
		if none, err := store.ListDropByKeys(ctx, st.Q(), "U1", []string{""}, now); err != nil || len(none) != 0 {
			t.Fatalf("%v %v", none, err)
		}
		// Only an expired item is freed, and only the person's own.
		if freed, err := store.FreeDropKey(ctx, st.Q(), "U1", "a", now); err != nil || len(freed) != 0 {
			t.Fatalf("%v %v", freed, err)
		}
		if freed, err := store.FreeDropKey(ctx, st.Q(), "U1", "a", gone); err != nil || len(freed) != 1 || freed[0].ID != got[0].ID {
			t.Fatalf("%v %v", freed, err)
		}
		if _, err := add("U1", "a", now, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if other, err := store.ListDropByKeys(ctx, st.Q(), "U2", []string{"a"}, now); err != nil || len(other) != 1 {
			t.Fatalf("%v %v", other, err)
		}
	})
}
