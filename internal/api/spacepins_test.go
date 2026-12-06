package api_test

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// spaceOfList is the Space object of the list that is the caller's, with the keys the contract says are always there.
func spaceOfList(t *testing.T, c *client, sid string) map[string]any {
	t.Helper()
	for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
		if m := s.(map[string]any); m["id"] == sid {
			for _, k := range []string{"pinned", "visitedAt"} {
				if _, ok := m[k]; !ok {
					t.Fatalf("the space has no %s: %v", k, m)
				}
			}
			return m
		}
	}
	return nil
}

func spaceListIDs(t *testing.T, c *client) []string {
	t.Helper()
	var out []string
	for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
		out = append(out, s.(map[string]any)["id"].(string))
	}
	return out
}

func prefRows(t *testing.T, a *acc, where string, args ...any) int {
	t.Helper()
	var n int
	if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM space_prefs WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A person pins and unpins a space for themselves: 204 each time, also when nothing changes; the Space of the list and
// of /api/meta says so for them and for nobody else; the pinned come first, in the order they were pinned; a person
// who cannot read the space is told there is none, and nothing is audited.
func TestPinAndUnpinASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		second := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Zed"}).want(t, 201, "").body["id"].(string)
		third := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Aaa"}).want(t, 201, "").body["id"].(string)

		if m := spaceOfList(t, tm.owner, tm.sid); m["pinned"] != false || m["visitedAt"] != nil {
			t.Fatalf("a space never pinned or opened: %v", m)
		}
		tm.owner.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "")
		a.clock.Advance(time.Minute)
		tm.owner.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "") // again: nothing changes
		tm.owner.do("PUT", spacePath(third)+"/pin", nil).want(t, 204, "")
		a.clock.Advance(time.Minute)
		tm.owner.do("PUT", spacePath(second)+"/pin", nil).want(t, 204, "")
		// Pins are ordered by pinnedAt; the list keeps its own order (the personal space, then by name).
		if got := spaceListIDs(t, tm.owner); len(got) != 4 || got[1] != third || got[2] != tm.sid || got[3] != second {
			t.Fatalf("the list is not reordered by pins: %v", got)
		}
		at := func(id string) string { return spaceOfList(t, tm.owner, id)["pinnedAt"].(string) }
		if !(at(tm.sid) < at(third) && at(third) < at(second)) {
			t.Fatalf("pinnedAt orders the pins: %s %s %s", at(tm.sid), at(third), at(second))
		}
		if m := spaceOfList(t, tm.owner, tm.sid); m["pinnedAt"] != "2026-11-21T08:00:03.000Z" && !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`).MatchString(fmt.Sprint(m["pinnedAt"])) {
			t.Fatalf("pinnedAt with milliseconds: %v", m["pinnedAt"])
		}
		if m := spaceOfList(t, tm.editor, tm.sid); m["pinnedAt"] != nil {
			t.Fatalf("pinnedAt of someone who did not pin: %v", m["pinnedAt"])
		}
		for _, id := range []string{tm.sid, third, second} {
			if m := spaceOfList(t, tm.owner, id); m["pinned"] != true {
				t.Fatalf("%s: %v", id, m)
			}
		}
		// The same Space in /api/meta, and the answer of a rename.
		found := false
		for _, s := range tm.owner.do("GET", "/api/meta", nil).want(t, 200, "").body["spaces"].([]any) {
			if m := s.(map[string]any); m["id"] == tm.sid {
				found = m["pinned"] == true
			}
		}
		if !found {
			t.Fatal("the pin is not in /api/meta")
		}
		if r := tm.owner.do("PATCH", spacePath(tm.sid), map[string]any{"name": "Team 2"}).want(t, 200, ""); r.body["pinned"] != true {
			t.Fatalf("a rename answers with the caller's pin: %v", r.body)
		}

		// Someone else's pins are not shown, and they cannot pin what they cannot read.
		if m := spaceOfList(t, tm.editor, tm.sid); m["pinned"] != false {
			t.Fatalf("the editor sees the owner's pin: %v", m)
		}
		tm.outsider.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 404, "not_found")
		tm.outsider.do("DELETE", spacePath(tm.sid)+"/pin", nil).want(t, 404, "not_found")
		tm.owner.do("PUT", spacePath("NOSUCHSPAC")+"/pin", nil).want(t, 404, "not_found")
		tm.viewer.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "") // read is enough

		tm.owner.do("DELETE", spacePath(second)+"/pin", nil).want(t, 204, "")
		tm.owner.do("DELETE", spacePath(second)+"/pin", nil).want(t, 204, "") // not pinned: still 204
		if m := spaceOfList(t, tm.owner, second); m["pinned"] != false {
			t.Fatalf("unpinned: %v", m)
		}
		if n := prefRows(t, a, `user_id = ? AND space_id = ?`, tm.ownerID, second); n != 0 {
			t.Fatalf("a row that holds neither stays: %d", n)
		}
		var rows int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM audit_log WHERE kind LIKE '%pin%'`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("audit rows about pins: %d %v", rows, err)
		}
	})
}

// A person has at most 20 spaces pinned among those they reach: the 21st is 409 pin_limit with the maximum, pinning a
// pinned one still works at the limit, and a pin of a space they lost does not count, nor is it shown.
func TestPinLimitAndLostAccess(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		owner := a.addUser("olive", pw, "member")
		other := a.addUser("olga", pw, "member")
		mei := a.addUser("mei", pw, "member")
		var ids []string
		for i := range 21 {
			who := owner
			if i >= 15 {
				who = other
			}
			id := who.do("POST", "/api/spaces", map[string]any{"name": fmt.Sprintf("S%02d", i)}).want(t, 201, "").body["id"].(string)
			who.do("POST", spacePath(id)+"/members", map[string]any{"username": "mei", "role": "viewer"}).want(t, 201, "")
			ids = append(ids, id)
		}
		for _, id := range ids[:20] {
			mei.do("PUT", spacePath(id)+"/pin", nil).want(t, 204, "")
		}
		r := mei.do("PUT", spacePath(ids[20])+"/pin", nil).want(t, 409, "pin_limit")
		if cur, _ := r.body["current"].(map[string]any); cur["max"] != float64(20) {
			t.Fatalf("%v", r.body)
		}
		mei.do("PUT", spacePath(ids[0])+"/pin", nil).want(t, 204, "") // pinned already: no new pin

		meiID := mustUserID(t, a, "mei")
		owner.do("DELETE", spacePath(ids[0])+"/members/"+meiID, nil).want(t, 204, "")
		if m := spaceOfList(t, mei, ids[0]); m != nil {
			t.Fatalf("a lost space is listed: %v", m)
		}
		mei.do("PUT", spacePath(ids[0])+"/pin", nil).want(t, 404, "not_found")
		mei.do("PUT", spacePath(ids[20])+"/pin", nil).want(t, 204, "") // 19 are reachable
		mei.do("PUT", spacePath(ids[0])+"/pin", nil).want(t, 404, "not_found")
		// The lost pin is a row still, and comes back with the membership.
		if n := prefRows(t, a, `user_id = ? AND space_id = ?`, meiID, ids[0]); n != 1 {
			t.Fatalf("the pin of a lost space is kept until the space or the account goes: %d", n)
		}
		owner.do("POST", spacePath(ids[0])+"/members", map[string]any{"username": "mei", "role": "viewer"}).want(t, 201, "")
		if m := spaceOfList(t, mei, ids[0]); m == nil || m["pinned"] != true {
			t.Fatalf("%v", m)
		}
	})
}

// A space switched off can be pinned and unpinned by its members; the pins go with a deleted space.
func TestPinOfADisabledAndOfADeletedSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		admin.do("POST", "/api/admin/spaces/"+tm.sid+"/disable", "{}").want(t, 204, "")
		tm.owner.do("GET", spacePath(tm.sid)+"/tree", nil).want(t, 403, "space_disabled")
		tm.owner.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "")
		if m := spaceOfList(t, tm.owner, tm.sid); m["pinned"] != true || m["disabled"] != true {
			t.Fatalf("%v", m)
		}
		tm.owner.do("DELETE", spacePath(tm.sid)+"/pin", nil).want(t, 204, "")
		tm.owner.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "")
		tm.editor.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "")
		if n := prefRows(t, a, `space_id = ?`, tm.sid); n != 2 {
			t.Fatalf("%d", n)
		}
		admin.do("DELETE", "/api/admin/spaces/"+tm.sid, map[string]any{}).want(t, 200, "")
		if n := prefRows(t, a, `space_id = ?`, tm.sid); n != 0 {
			t.Fatalf("%d rows of a deleted space", n)
		}
		if m := spaceOfList(t, tm.owner, tm.sid); m != nil {
			t.Fatalf("%v", m)
		}
	})
}

// A request that opens a space is a visit, noted in memory and written by the batch: nothing is written while the
// requests come, a space opened again within ten minutes is not noted again, a person's visits are their own, and
// the list says visitedAt.
func TestVisitsAreThrottledAndBatched(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		ctx := context.Background()
		a.mgr.FlushVisits(ctx) // what making the team did (the owner opened the space to add members)
		sid := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Fresh"}).want(t, 201, "").body["id"].(string)
		t0 := a.clock.Now()
		visitedAt := func(c *client) any { return spaceOfList(t, c, sid)["visitedAt"] }
		stored := func() (n int, at time.Time) {
			t.Helper()
			p, err := store.SpacePrefs(ctx, a.st.Q(), tm.ownerID)
			if err != nil {
				t.Fatal(err)
			}
			return len(p), p[sid].VisitedAt
		}

		// The list is not a visit; opening a space is, in memory first.
		tm.owner.do("GET", "/api/spaces", nil).want(t, 200, "")
		a.mgr.FlushVisits(ctx)
		if visitedAt(tm.owner) != nil {
			t.Fatal("the list is a visit")
		}
		tm.owner.do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		tm.owner.do("GET", spacePath(sid)+"/pages", nil).want(t, 200, "")
		if _, at := stored(); !at.IsZero() || visitedAt(tm.owner) != nil {
			t.Fatal("a request wrote the visit")
		}
		a.mgr.FlushVisits(ctx)
		if _, at := stored(); !at.Equal(t0.Truncate(time.Millisecond)) {
			t.Fatalf("the visit is %v, want %v", at, t0)
		}
		if got := visitedAt(tm.owner); got != t0.UTC().Format(time.RFC3339) {
			t.Fatalf("visitedAt %v", got)
		}
		if spaceOfList(t, tm.editor, tm.sid)["visitedAt"] != nil {
			t.Fatal("the editor has the owner's visit")
		}

		// Within ten minutes: not noted again, so nothing to write; after, noted and moved forward.
		a.clock.Advance(9 * time.Minute)
		tm.owner.do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		a.mgr.FlushVisits(ctx)
		if _, at := stored(); !at.Equal(t0.Truncate(time.Millisecond)) {
			t.Fatalf("a visit within ten minutes was written: %v", at)
		}
		a.clock.Advance(2 * time.Minute)
		tm.owner.do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		tm.owner.do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		a.mgr.FlushVisits(ctx)
		if _, at := stored(); !at.Equal(t0.Add(11 * time.Minute).Truncate(time.Millisecond)) {
			t.Fatalf("the later visit: %v", at)
		}
		// A visit does not pin, and a pin does not visit.
		if m := spaceOfList(t, tm.owner, sid); m["pinned"] != false {
			t.Fatalf("%v", m)
		}
		tm.editor.do("PUT", spacePath(tm.sid)+"/pin", nil).want(t, 204, "")
		if spaceOfList(t, tm.editor, tm.sid)["visitedAt"] != nil {
			t.Fatal("pinning is a visit")
		}
		// Refused requests and leaving are no visits.
		tm.outsider.do("GET", spacePath(tm.sid)+"/tree", nil).want(t, 404, "not_found")
		a.mgr.FlushVisits(ctx)
		if n := prefRows(t, a, `user_id <> ? AND space_id = ? AND visited_at IS NOT NULL`, tm.ownerID, tm.sid); n != 0 {
			t.Fatalf("%d visits of people who did not open it", n)
		}
	})
}

// Many visits are written in batches by the loop and when the manager closes: they are not lost on shutdown.
func TestVisitsAreWrittenOnClose(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		tm.owner.do("GET", spacePath(tm.sid)+"/tree", nil).want(t, 200, "")
		tm.editor.do("GET", spacePath(tm.sid)+"/tree", nil).want(t, 200, "")
		if n := prefRows(t, a, `visited_at IS NOT NULL`); n != 0 {
			t.Fatalf("%d written before the loop or the close", n)
		}
		if err := a.mgr.Close(); err != nil {
			t.Fatal(err)
		}
		if n := prefRows(t, a, `visited_at IS NOT NULL`); n != 2 {
			t.Fatalf("%d written on close", n)
		}
	})
}

// Single-user mode has the same routes and the same mechanism for its one user and space.
func TestPinsInSingleUserMode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, body, _ := f.do("GET", "/api/spaces", nil)
	m := body["spaces"].([]any)[0].(map[string]any)
	id := m["id"].(string)
	if m["pinned"] != false || m["visitedAt"] != nil {
		t.Fatalf("%v", m)
	}
	if code, _, raw := f.do("GET", "/api/spaces/"+id+"/tree", nil); code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	f.opts.Spaces.FlushVisits(context.Background())
	if code, _, raw := f.do("PUT", "/api/spaces/"+id+"/pin", nil); code != 204 {
		t.Fatalf("%d %s", code, raw)
	}
	_, body, _ = f.do("GET", "/api/spaces", nil)
	m = body["spaces"].([]any)[0].(map[string]any)
	if m["pinned"] != true || m["visitedAt"] == nil {
		t.Fatalf("%v", m)
	}
	if code, _, raw := f.do("DELETE", "/api/spaces/"+id+"/pin", nil); code != 204 {
		t.Fatalf("%d %s", code, raw)
	}
	if code, _, _ := f.do("PUT", "/api/spaces/NOSUCHSPAC/pin", nil); code != 404 {
		t.Fatalf("%d", code)
	}
}
