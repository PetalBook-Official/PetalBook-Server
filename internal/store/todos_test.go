package store_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The to-dos' rows (docs/design/milestones/todo-reminders.md): a person's own list, the same order and cursors on both
// databases, the limits kept in the writing transaction, the scheduler's compare-and-set claim, and the indexes each
// read uses.

var todoBase = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)

func todoRow(user, space, page string, remind time.Time) store.Todo {
	t := store.Todo{ID: store.NewTodoID(time.Now()), UserID: user, SpaceID: space, PageID: page, Channels: store.TodoChannelApp,
		RemindAt: remind, NextFire: remind, TZ: "UTC", Rev: 1, Created: todoBase, Updated: todoBase}
	if space == "" {
		t.Title = "do it " + t.ID
	}
	return t
}

func addTodo(t *testing.T, st *store.Store, row store.Todo) store.Todo {
	t.Helper()
	if err := store.InsertTodo(ctx, st.Q(), row); err != nil {
		t.Fatal(err)
	}
	return row
}

func todoIDs(l []store.Todo) string {
	ids := make([]string, len(l))
	for i, t := range l {
		ids[i] = t.ID
	}
	return strings.Join(ids, ",")
}

func TestTodoCreateChangeDoneAndReopen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		row := addTodo(t, st, todoRow("U1", "", "", todoBase.Add(time.Hour)))
		got, err := store.GetTodo(ctx, st.Q(), "U1", row.ID)
		if err != nil || got.Title != row.Title || !got.RemindAt.Equal(row.RemindAt) || got.Rev != 1 || got.HasPage() || got.Email() {
			t.Fatalf("%+v %v", got, err)
		}
		// A change moves rev on and keeps the sort key in step with the time.
		next := got
		next.Title, next.Channels, next.RemindAt, next.NextFire = "renamed", store.TodoChannelApp|store.TodoChannelEmail, todoBase.Add(2*time.Hour), todoBase.Add(2*time.Hour)
		next.RRule = "DTSTART=2026-12-21T01:00;FREQ=DAILY;INTERVAL=1"
		saved, err := store.SaveTodo(ctx, st.Q(), got, next)
		if err != nil || saved.Rev != 2 || saved.Title != "renamed" || !saved.Email() || !saved.NextFire.Equal(next.NextFire) || saved.RRule != next.RRule {
			t.Fatalf("%+v %v", saved, err)
		}
		// A change made from a revision that is gone is refused.
		if _, err := store.SaveTodo(ctx, st.Q(), got, next); !errors.Is(err, store.ErrTodoChanged) {
			t.Fatalf("%v", err)
		}
		// Done: out of the open list and the scheduler's index; reopened with a new time: back in both.
		done := saved
		done.DoneAt, done.NextFire = todoBase.Add(time.Minute), time.Time{}
		d, err := store.SaveTodo(ctx, st.Q(), saved, done)
		if err != nil || d.DoneAt.IsZero() || !d.NextFire.IsZero() {
			t.Fatalf("%+v %v", d, err)
		}
		if open, _ := store.ListTodos(ctx, st.Q(), "U1", false, "", 10, ""); len(open) != 0 {
			t.Fatalf("%d open", len(open))
		}
		if dl, _ := store.ListTodos(ctx, st.Q(), "U1", true, "", 10, ""); len(dl) != 1 {
			t.Fatalf("%d done", len(dl))
		}
		if _, ok, _ := store.NextTodoFire(ctx, st.Q()); ok {
			t.Fatal("a done to-do is due")
		}
		re := d
		re.DoneAt, re.RemindAt, re.NextFire = time.Time{}, todoBase.Add(3*time.Hour), todoBase.Add(3*time.Hour)
		r, err := store.SaveTodo(ctx, st.Q(), d, re)
		if err != nil || !r.DoneAt.IsZero() || r.Rev != 4 {
			t.Fatalf("%+v %v", r, err)
		}
		if at, ok, _ := store.NextTodoFire(ctx, st.Q()); !ok || !at.Equal(re.NextFire) {
			t.Fatalf("%v %v", at, ok)
		}
		if err := store.DeleteTodo(ctx, st.Q(), "U1", row.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetTodo(ctx, st.Q(), "U1", row.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

func TestTodosAreTheirPersonsAlone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		row := addTodo(t, st, todoRow("U1", "", "", todoBase))
		if _, err := store.GetTodo(ctx, st.Q(), "U2", row.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("get: %v", err)
		}
		if err := store.DeleteTodo(ctx, st.Q(), "U2", row.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("delete: %v", err)
		}
		if l, _ := store.ListTodos(ctx, st.Q(), "U2", false, "", 10, ""); len(l) != 0 {
			t.Fatalf("%d", len(l))
		}
		other := row
		other.UserID = "U2"
		if _, err := store.SaveTodo(ctx, st.Q(), other, other); !errors.Is(err, store.ErrTodoChanged) {
			t.Fatalf("save: %v", err)
		}
	})
}

func TestTodoIsAddedOnceForItsID(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		row := todoRow("U1", "", "", todoBase)
		row.ID = "0199aabbccdd000001"
		// Sent several times at once, one is made.
		var wg sync.WaitGroup
		var count atomic.Int32
		for range 8 {
			wg.Go(func() {
				got, made, err := store.AddTodo(ctx, st.Q(), row)
				if err != nil || got.ID != row.ID {
					t.Errorf("%v %v", got, err)
				}
				if made {
					count.Add(1)
				}
			})
		}
		wg.Wait()
		if count.Load() != 1 {
			t.Fatalf("made %d times", count.Load())
		}
		// Changed since, it is answered as it is and stays so, also by a person who has no room.
		cur, err := store.GetTodo(ctx, st.Q(), "U1", row.ID)
		if err != nil {
			t.Fatal(err)
		}
		next := cur
		next.Title = "Changed"
		if cur, err = store.SaveTodo(ctx, st.Q(), cur, next); err != nil {
			t.Fatal(err)
		}
		for i := 1; i < store.TodoMaxOpen; i++ {
			r := todoRow("U1", "", "", time.Time{})
			r.ID = fmt.Sprintf("O%04d", i)
			addTodo(t, st, r)
		}
		got, made, err := store.AddTodo(ctx, st.Q(), row)
		if err != nil || made || got.Title != "Changed" || got.Rev != cur.Rev {
			t.Fatalf("%+v %v %v", got, made, err)
		}
		if _, _, err := store.AddTodo(ctx, st.Q(), todoRow("U1", "", "", time.Time{})); !errors.Is(err, store.ErrTodosFull) {
			t.Fatalf("%v", err)
		}
		// Another person's id is refused, and their to-do stays as it was.
		theirs := row
		theirs.UserID = "U2"
		if _, made, err := store.AddTodo(ctx, st.Q(), theirs); made || !errors.Is(err, store.ErrTodoID) {
			t.Fatalf("%v %v", made, err)
		}
		if l, _ := store.ListTodos(ctx, st.Q(), "U2", false, "", 10, ""); len(l) != 0 {
			t.Fatalf("%d", len(l))
		}
		// Two people at once with one id: one of them has it.
		var errs [2]error
		mkUser(t, st, "U3", "u3", "member")
		for i, u := range []string{"U2", "U3"} {
			wg.Go(func() {
				r := todoRow(u, "", "", time.Time{})
				r.ID = "0199aabbccdd000002"
				_, _, errs[i] = store.AddTodo(ctx, st.Q(), r)
			})
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs[:]...), store.ErrTodoID) {
			t.Fatalf("%v", errs)
		}
	})
}

func TestTodoIDForm(t *testing.T) {
	t.Parallel()
	if !store.ValidTodoID(store.NewTodoID(todoBase)) {
		t.Fatal("the server's own is not of the form")
	}
	for _, id := range []string{"", "0199aabbccdd00000", "0199aabbccdd0000011", "0199AABBCCDD000001", "0199aabbccdd00000g", "0199aabbccdd 00001"} {
		if store.ValidTodoID(id) {
			t.Errorf("%q", id)
		}
	}
}

func TestTodoIsOnePerPersonAndPage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		mkSpace(t, st, "S1", "Home")
		addTodo(t, st, todoRow("U1", "S1", "P1", todoBase))
		if err := store.InsertTodo(ctx, st.Q(), todoRow("U1", "S1", "P1", todoBase)); !errors.Is(err, store.ErrTodoExists) {
			t.Fatalf("%v", err)
		}
		// Another page, another person, and any number with no page are fine.
		addTodo(t, st, todoRow("U1", "S1", "P2", todoBase))
		addTodo(t, st, todoRow("U2", "S1", "P1", todoBase))
		addTodo(t, st, todoRow("U1", "", "", todoBase))
		addTodo(t, st, todoRow("U1", "", "", todoBase))
		got, err := store.GetPageTodo(ctx, st.Q(), "U1", "S1", "P1")
		if err != nil || got.UserID != "U1" || got.PageID != "P1" {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := store.GetPageTodo(ctx, st.Q(), "U2", "S1", "P2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if err := store.DeletePageTodo(ctx, st.Q(), "U1", "S1", "P1"); err != nil {
			t.Fatal(err)
		}
		if err := store.DeletePageTodo(ctx, st.Q(), "U1", "S1", "P1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		// A row with a page and no page id, or the reverse, is not a row.
		bad := todoRow("U1", "S1", "", todoBase)
		if err := store.InsertTodo(ctx, st.Q(), bad); err == nil {
			t.Fatal("a page to-do with no page id was accepted")
		}
	})
}

// The open list is by time then id, those with no time last, and a cursor goes on exactly after the row it names: the
// same on both databases (SQLite sorts NULL first, PostgreSQL last, so the key is never NULL).
func TestTodoOpenListOrderAndCursorWithAndWithoutATime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		times := []time.Time{todoBase.Add(3 * time.Hour), {}, todoBase.Add(time.Hour), todoBase.Add(time.Hour), {}, todoBase.Add(-time.Hour), todoBase.Add(2 * time.Hour)}
		for i, at := range times {
			r := todoRow("U1", "", "", at)
			r.ID = fmt.Sprintf("T%02d", i) // ids of rows with the same time order by id
			addTodo(t, st, r)
		}
		want := "T05,T02,T03,T06,T00,T01,T04"
		for _, size := range []int{1, 2, 3, 7, 50} {
			var got []string
			cursor := ""
			for {
				page, err := store.ListTodos(ctx, st.Q(), "U1", false, cursor, size, "")
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range page {
					got = append(got, r.ID)
				}
				if len(page) < size {
					break
				}
				cursor = store.TodoCursor(page[len(page)-1], false)
			}
			if strings.Join(got, ",") != want {
				t.Fatalf("size %d: got %v want %s", size, got, want)
			}
		}
		for _, bad := range []string{"x", "1:", ":a", "a:b", "-1:a"} {
			if _, err := store.ListTodos(ctx, st.Q(), "U1", false, bad, 5, ""); !errors.Is(err, store.ErrInvalidCursor) {
				t.Fatalf("%q: %v", bad, err)
			}
		}
	})
}

func TestTodoDoneListIsNewestFirstAndPagesByCursor(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		for i := 0; i < 5; i++ {
			r := todoRow("U1", "", "", time.Time{})
			r.ID = fmt.Sprintf("D%d", i)
			r.NextFire = time.Time{}
			r.DoneAt = todoBase.Add(time.Duration(i/2) * time.Minute) // D0 and D1 are done at the same time
			addTodo(t, st, r)
		}
		var got []string
		cursor := ""
		for {
			page, err := store.ListTodos(ctx, st.Q(), "U1", true, cursor, 2, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range page {
				got = append(got, r.ID)
			}
			if len(page) < 2 {
				break
			}
			cursor = store.TodoCursor(page[len(page)-1], true)
		}
		if strings.Join(got, ",") != "D4,D2,D3,D0,D1" {
			t.Fatalf("%v", got)
		}
	})
}

func TestTodoLimitsOpenAndDone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		for i := 0; i < store.TodoMaxOpen; i++ {
			r := todoRow("U1", "", "", time.Time{})
			r.ID = fmt.Sprintf("O%04d", i)
			r.NextFire = time.Time{}
			addTodo(t, st, r)
		}
		if err := store.InsertTodo(ctx, st.Q(), todoRow("U1", "", "", time.Time{})); !errors.Is(err, store.ErrTodosFull) {
			t.Fatalf("%v", err)
		}
		// Another person's list is their own.
		addTodo(t, st, todoRow("U2", "", "", time.Time{}))
		// Done ones are kept to the newest TodoMaxDone, whether they are added done or marked done; marking one done
		// frees a place for an open one.
		first, _ := store.GetTodo(ctx, st.Q(), "U1", "O0000")
		next := first
		next.DoneAt = todoBase
		if _, err := store.SaveTodo(ctx, st.Q(), first, next); err != nil {
			t.Fatal(err)
		}
		addTodo(t, st, todoRow("U1", "", "", time.Time{}))
		if err := store.InsertTodo(ctx, st.Q(), todoRow("U1", "", "", time.Time{})); !errors.Is(err, store.ErrTodosFull) {
			t.Fatalf("%v", err)
		}
		// Reopening one when the person is full is refused too.
		done, _ := store.GetTodo(ctx, st.Q(), "U1", "O0000")
		re := done
		re.DoneAt = time.Time{}
		if _, err := store.SaveTodo(ctx, st.Q(), done, re); !errors.Is(err, store.ErrTodosFull) {
			t.Fatalf("%v", err)
		}
		for i := 1; i <= store.TodoMaxDone+10; i++ {
			cur, err := store.GetTodo(ctx, st.Q(), "U1", fmt.Sprintf("O%04d", i))
			if err != nil {
				t.Fatal(err)
			}
			n := cur
			n.DoneAt = todoBase.Add(time.Duration(i) * time.Second)
			if _, err := store.SaveTodo(ctx, st.Q(), cur, n); err != nil {
				t.Fatal(err)
			}
		}
		l, err := store.ListTodos(ctx, st.Q(), "U1", true, "", store.TodoPage, "")
		if err != nil || len(l) != store.TodoPage {
			t.Fatalf("%d %v", len(l), err)
		}
		if l[0].ID != fmt.Sprintf("O%04d", store.TodoMaxDone+10) {
			t.Fatalf("newest done is %s", l[0].ID)
		}
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM todos WHERE user_id = 'U1' AND done_at IS NOT NULL`).Scan(&n); err != nil || n != store.TodoMaxDone {
			t.Fatalf("%d done kept, %v", n, err)
		}
		// The oldest done ones went: O0000 was done first.
		if _, err := store.GetTodo(ctx, st.Q(), "U1", "O0000"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		// An open one added again after the trim: the 1000 limit counts open rows only.
		var open int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM todos WHERE user_id = 'U1' AND done_at IS NULL`).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if open != store.TodoMaxOpen-(store.TodoMaxDone+10) {
			t.Fatalf("%d open", open)
		}
	})
}

func TestTodoCascadeOnUserAndSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		mkSpace(t, st, "S1", "Home")
		mkSpace(t, st, "S2", "Work")
		addTodo(t, st, todoRow("U1", "S1", "P1", todoBase))
		addTodo(t, st, todoRow("U2", "S1", "P1", todoBase))
		addTodo(t, st, todoRow("U1", "S2", "P1", todoBase))
		addTodo(t, st, todoRow("U1", "", "", todoBase))
		count := func(where string) int {
			var n int
			if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM todos WHERE `+where).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if _, err := st.Q().Exec(ctx, `DELETE FROM spaces WHERE id = 'S1'`); err != nil {
			t.Fatal(err)
		}
		if n := count(`space_id = 'S1'`); n != 0 {
			t.Fatalf("%d rows of the deleted space", n)
		}
		if n := count(`1 = 1`); n != 2 {
			t.Fatalf("%d", n)
		}
		if _, err := st.Q().Exec(ctx, `DELETE FROM users WHERE id = 'U1'`); err != nil {
			t.Fatal(err)
		}
		if n := count(`user_id = 'U1'`); n != 0 {
			t.Fatalf("%d rows of the deleted person", n)
		}
		// The purge of a person whose row stays as a tombstone deletes them by name.
		mkUser(t, st, "U3", "u3", "member")
		addTodo(t, st, todoRow("U3", "", "", todoBase))
		if err := store.DeleteTodosOfUser(ctx, st.Q(), "U3"); err != nil {
			t.Fatal(err)
		}
		if n := count(`user_id = 'U3'`); n != 0 {
			t.Fatalf("%d", n)
		}
	})
}

// Of two claimers of one firing, one wins: the other finds next_fire changed and does nothing.
func TestTodoClaimIsACompareAndSet(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		row := addTodo(t, st, todoRow("U1", "", "", todoBase))
		now := todoBase.Add(time.Minute)
		const claimers = 8
		var wins int
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := 0; i < claimers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := st.Tx(ctx, func(q store.Q) error {
					ok, err := store.ClaimTodo(ctx, q, row.ID, row.NextFire, now, store.TodoClaim{Fired: true})
					if ok {
						mu.Lock()
						wins++
						mu.Unlock()
					}
					return err
				})
				if err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("%d claimers won", wins)
		}
		got, _ := store.GetTodo(ctx, st.Q(), "U1", row.ID)
		if !got.NextFire.IsZero() || !got.FiredAt.Equal(now) || got.Rev != 2 || got.Late || !got.LostAt.IsZero() {
			t.Fatalf("%+v", got)
		}
		// An edit that moved the time first beats the claimer that read the old one.
		row2 := addTodo(t, st, todoRow("U1", "", "", todoBase))
		cur, _ := store.GetTodo(ctx, st.Q(), "U1", row2.ID)
		moved := cur
		moved.RemindAt, moved.NextFire = todoBase.Add(time.Hour), todoBase.Add(time.Hour)
		if _, err := store.SaveTodo(ctx, st.Q(), cur, moved); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.ClaimTodo(ctx, st.Q(), row2.ID, row2.NextFire, now, store.TodoClaim{Fired: true}); ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		// Late and lost are written by the claim.
		row3 := addTodo(t, st, todoRow("U1", "", "", todoBase))
		if ok, err := store.ClaimTodo(ctx, st.Q(), row3.ID, row3.NextFire, now, store.TodoClaim{Fired: true, Late: true}); !ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		got, _ = store.GetTodo(ctx, st.Q(), "U1", row3.ID)
		if !got.Late || !got.LostAt.IsZero() || !got.FiredAt.Equal(now) {
			t.Fatalf("%+v", got)
		}
		// A dropped firing (the person cannot read the space) marks the row lost and fires nothing.
		row4 := addTodo(t, st, todoRow("U1", "", "", todoBase))
		if ok, err := store.ClaimTodo(ctx, st.Q(), row4.ID, row4.NextFire, now, store.TodoClaim{Lost: true}); !ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		got, _ = store.GetTodo(ctx, st.Q(), "U1", row4.ID)
		if got.Late || !got.LostAt.Equal(now) || !got.FiredAt.IsZero() || !got.NextFire.IsZero() {
			t.Fatalf("%+v", got)
		}
	})
}

func TestTodoDueScanIsOldestFirstAndSkipsWhatIsNotDue(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		if _, ok, err := store.NextTodoFire(ctx, st.Q()); ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		a := todoRow("U1", "", "", todoBase.Add(3*time.Minute))
		a.ID = "A"
		b := todoRow("U2", "", "", todoBase.Add(time.Minute))
		b.ID = "B"
		c := todoRow("U1", "", "", todoBase.Add(2*time.Minute))
		c.ID = "C"
		n := todoRow("U1", "", "", time.Time{})
		n.ID = "N"
		f := todoRow("U1", "", "", todoBase.Add(time.Hour))
		f.ID = "F"
		for _, r := range []store.Todo{a, b, c, n, f} {
			addTodo(t, st, r)
		}
		at, ok, err := store.NextTodoFire(ctx, st.Q())
		if err != nil || !ok || !at.Equal(todoBase.Add(time.Minute)) {
			t.Fatalf("%v %v %v", at, ok, err)
		}
		due, err := store.DueTodos(ctx, st.Q(), todoBase.Add(3*time.Minute), 10)
		if err != nil || todoIDs(due) != "B,C,A" {
			t.Fatalf("%s %v", todoIDs(due), err)
		}
		if due, _ = store.DueTodos(ctx, st.Q(), todoBase.Add(3*time.Minute), 2); todoIDs(due) != "B,C" {
			t.Fatalf("%s", todoIDs(due))
		}
		if due, _ = store.DueTodos(ctx, st.Q(), todoBase, 10); len(due) != 0 {
			t.Fatalf("%s", todoIDs(due))
		}
	})
}

func countDue(t *testing.T, st *store.Store, before time.Time, tenant string) int {
	t.Helper()
	l, err := store.DueTodosOf(ctx, st.Q(), "U1", before, tenant, store.TodoDueMax)
	if err != nil {
		t.Fatal(err)
	}
	return len(l)
}

func TestTodoDueCountStopsAtTheCap(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkSpace(t, st, "S1", "Home")
		for i := 0; i < store.TodoDueMax+20; i++ {
			r := todoRow("U1", "", "", todoBase.Add(time.Duration(i)*time.Minute))
			r.NextFire = time.Time{}
			addTodo(t, st, r)
		}
		addTodo(t, st, todoRow("U1", "", "", time.Time{})) // no time: never counted
		l, err := store.DueTodosOf(ctx, st.Q(), "U1", todoBase.Add(5*time.Minute), "", store.TodoDueMax)
		n := len(l)
		if err != nil || n != 5 {
			t.Fatalf("%d %v", n, err)
		}
		if n = countDue(t, st, todoBase.Add(24*time.Hour), ""); n != store.TodoDueMax {
			t.Fatalf("%d", n)
		}
		// With an organisation: only the to-dos of its spaces.
		addTodo(t, st, todoRow("U1", "S1", "P1", todoBase))
		if n = countDue(t, st, todoBase.Add(24*time.Hour), store.DefaultTenantID); n != 1 {
			t.Fatalf("%d", n)
		}
		if n = countDue(t, st, todoBase.Add(24*time.Hour), "nope"); n != 0 {
			t.Fatalf("%d", n)
		}
	})
}

func TestTodoTenantFilterKeepsOnlyThatOrganisationsSpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S1", "Home", "", "", store.AttachmentsGit, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertTenant(ctx, st.Q(), store.Tenant{ID: "T9", Slug: "nine", Name: "Nine", Created: todoBase, Updated: todoBase}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, st.Q(), "T9", "S9", "Nine", "", "", store.AttachmentsGit, time.Now()); err != nil {
			t.Fatal(err)
		}
		a := addTodo(t, st, todoRow("U1", "S1", "P1", todoBase))
		b := addTodo(t, st, todoRow("U1", "S9", "P1", todoBase.Add(time.Minute)))
		c := addTodo(t, st, todoRow("U1", "", "", todoBase.Add(2*time.Minute)))
		all, _ := store.ListTodos(ctx, st.Q(), "U1", false, "", 10, "")
		if todoIDs(all) != a.ID+","+b.ID+","+c.ID {
			t.Fatalf("%s", todoIDs(all))
		}
		one, _ := store.ListTodos(ctx, st.Q(), "U1", false, "", 10, "T9")
		if todoIDs(one) != b.ID {
			t.Fatalf("%s", todoIDs(one))
		}
	})
}

func TestTodoLostMarksPageTitleEmailAndPurge(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkSpace(t, st, "S1", "Home")
		a := addTodo(t, st, todoRow("U1", "S1", "P1", todoBase))
		b := addTodo(t, st, todoRow("U1", "S1", "P2", todoBase))
		c := addTodo(t, st, todoRow("U1", "", "", todoBase))
		// Marked once: a second mark does not move the time.
		if err := store.SetTodoLost(ctx, st.Q(), "U1", []string{a.ID, b.ID}, todoBase); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTodoLost(ctx, st.Q(), "U1", []string{a.ID}, todoBase.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		got, _ := store.GetTodo(ctx, st.Q(), "U1", a.ID)
		if !got.LostAt.Equal(todoBase) || got.Rev != 1 {
			t.Fatalf("%+v", got)
		}
		// Another person's marks are not set by naming their ids.
		mkUser(t, st, "U2", "u2", "member")
		if err := store.SetTodoLost(ctx, st.Q(), "U2", []string{c.ID}, todoBase); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", c.ID); !got.LostAt.IsZero() {
			t.Fatal("marked by another person")
		}
		if err := store.ClearTodoLost(ctx, st.Q(), "U1", []string{b.ID}); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", b.ID); !got.LostAt.IsZero() {
			t.Fatal("not cleared")
		}
		// The daily pass deletes what was lost for longer than the keep.
		if n, err := store.PurgeLostTodos(ctx, st.Q(), todoBase.Add(-time.Second)); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		if n, err := store.PurgeLostTodos(ctx, st.Q(), todoBase.Add(time.Second)); err != nil || n != 1 {
			t.Fatalf("%d %v", n, err)
		}
		if _, err := store.GetTodo(ctx, st.Q(), "U1", a.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		// The page title is rewritten only when it differs.
		if err := store.SetTodoPageTitle(ctx, st.Q(), b.ID, "Plan"); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", b.ID); got.PageTitle != "Plan" || got.Rev != 1 {
			t.Fatalf("%+v", got)
		}
		// The email choice of all open ones at once, and how many changed.
		d := b
		d.ID = "done-one"
		d.PageID = "P9"
		d.NextFire, d.DoneAt, d.Channels = time.Time{}, todoBase, store.TodoChannelApp|store.TodoChannelEmail
		addTodo(t, st, d)
		if n, err := store.SetTodosEmail(ctx, st.Q(), "U1", true, todoBase); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if n, _ := store.SetTodosEmail(ctx, st.Q(), "U1", true, todoBase); n != 0 {
			t.Fatalf("%d", n)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", b.ID); !got.Email() || got.Rev != 2 {
			t.Fatalf("%+v", got)
		}
		if n, err := store.SetTodosEmail(ctx, st.Q(), "U1", false, todoBase); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", b.ID); got.Email() || got.Channels != store.TodoChannelApp {
			t.Fatalf("%+v", got)
		}
		// The done one was left alone.
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", "done-one"); !got.Email() {
			t.Fatalf("%+v", got)
		}
	})
}

// The reads of the to-dos are served by their indexes, on SQLite and PostgreSQL (as db_explain_test.go).
func TestTodoQueriesUseTheirIndexes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkSpace(t, st, "S1", "Home")
		for i := 0; i < 60; i++ {
			r := todoRow("U1", "", "", todoBase.Add(time.Duration(i)*time.Minute))
			if i%3 == 0 {
				r.NextFire, r.DoneAt = time.Time{}, todoBase.Add(time.Duration(i)*time.Second)
			}
			if i%7 == 0 {
				r = todoRow("U1", "S1", fmt.Sprintf("P%d", i), r.RemindAt)
			}
			addTodo(t, st, r)
		}
		withDearScans(t, st, func(q store.Q) {
			cases := []struct{ name, stmt, index string }{
				{"the open list", `SELECT id FROM todos t WHERE t.user_id = 'U1' AND t.done_at IS NULL AND (t.sort_key > 5 OR (t.sort_key = 5 AND t.id > 'a')) ORDER BY t.sort_key, t.id LIMIT 51`, "todos_open"},
				{"the open count", `SELECT COUNT(*) FROM (SELECT 1 FROM todos t WHERE t.user_id = 'U1' AND t.done_at IS NULL AND t.sort_key < 9 AND t.lost_at IS NULL LIMIT 100) AS due`, "todos_open"},
				{"the open limit's count", `SELECT COUNT(*) FROM todos WHERE user_id = 'U1' AND done_at IS NULL`, "todos_open"},
				{"the done list", `SELECT id FROM todos t WHERE t.user_id = 'U1' AND t.done_at IS NOT NULL AND (t.done_at < 5 OR (t.done_at = 5 AND t.id > 'a')) ORDER BY t.done_at DESC, t.id LIMIT 51`, "todos_done"},
				{"the done trim", `SELECT done_at, id FROM todos WHERE user_id = 'U1' AND done_at IS NOT NULL ORDER BY done_at DESC, id LIMIT 1 OFFSET 199`, "todos_done"},
				{"the due scan", `SELECT id FROM todos t WHERE t.next_fire IS NOT NULL AND t.next_fire <= 9 ORDER BY t.next_fire, t.user_id LIMIT 200`, "todos_due"},
				{"the due emails", `SELECT id FROM todos t WHERE t.mail_at IS NOT NULL AND t.mail_at <= 9 ORDER BY t.mail_at, t.user_id LIMIT 200`, "todos_mail"},
				{"the next email", `SELECT mail_at FROM todos WHERE mail_at IS NOT NULL ORDER BY mail_at LIMIT 1`, "todos_mail"},
				{"the space pairs", `SELECT DISTINCT t.user_id, t.space_id FROM todos t WHERE t.space_id IS NOT NULL AND t.lost_at IS NULL AND (t.user_id > 'U0' OR (t.user_id = 'U0' AND t.space_id > 'S0')) ORDER BY t.user_id, t.space_id LIMIT 500`, "todos_pairs"},
				{"the next firing", `SELECT next_fire FROM todos WHERE next_fire IS NOT NULL ORDER BY next_fire LIMIT 1`, "todos_due"},
				{"the next firing after a time", `SELECT next_fire FROM todos WHERE next_fire IS NOT NULL AND next_fire > 5 ORDER BY next_fire LIMIT 1`, "todos_due"},
				{"the next email after a time", `SELECT mail_at FROM todos WHERE mail_at IS NOT NULL AND mail_at > 5 ORDER BY mail_at LIMIT 1`, "todos_mail"},
				{"the page's to-do", `SELECT id FROM todos t WHERE t.space_id = 'S1' AND t.page_id = 'P7' AND t.user_id = 'U1'`, "todos_page"},
				{"the lost purge", `SELECT id FROM todos WHERE lost_at IS NOT NULL AND lost_at < 5`, "todos_lost"},
			}
			for _, c := range cases {
				plan := explain(t, st, q, c.stmt)
				if !usesIndex(st, plan, c.index) {
					t.Errorf("%s does not use %s:\n%s", c.name, c.index, plan)
				}
			}
		})
	})
}
