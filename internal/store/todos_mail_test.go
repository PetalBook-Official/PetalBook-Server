package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The email of a firing is its own pending step (mail_at), so that the notice is written at once and only the email
// waits; the due scans are ordered by (time, person) so that a person's reminders of one minute are read together.

func TestTodoDueScansAreOrderedByTimeThenPerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, u := range []string{"UB", "UA", "UC"} {
			mkUser(t, st, u, u, "member")
		}
		var want []string
		for _, c := range []struct {
			user string
			at   time.Duration
		}{{"UC", 0}, {"UA", time.Minute}, {"UB", 0}, {"UA", 0}, {"UB", time.Minute}, {"UA", 0}} {
			r := addTodo(t, st, todoRow(c.user, "", "", todoBase.Add(c.at)))
			want = append(want, c.user+"@"+r.NextFire.Format("15:04"))
		}
		got, err := store.DueTodos(ctx, st.Q(), todoBase.Add(time.Hour), 100)
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		for _, r := range got {
			order = append(order, r.UserID+"@"+r.NextFire.Format("15:04"))
		}
		exp := []string{"UA@09:00", "UA@09:00", "UB@09:00", "UC@09:00", "UA@09:01", "UB@09:01"}
		if len(order) != len(exp) {
			t.Fatalf("%v", order)
		}
		for i := range exp {
			if order[i] != exp[i] {
				t.Fatalf("got %v, want %v", order, exp)
			}
		}
		_ = want
	})
}

func TestTodoEmailIsItsOwnPendingStepAfterTheNoticeIsClaimed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		row := addTodo(t, st, todoRow("U1", "", "", todoBase))
		now := todoBase.Add(2 * time.Minute)
		// The notice is claimed and the email is left pending, from the time the reminder was due.
		ok, err := store.ClaimTodo(ctx, st.Q(), row.ID, row.NextFire, now, store.TodoClaim{Fired: true, MailAt: row.NextFire})
		if !ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		got, _ := store.GetTodo(ctx, st.Q(), "U1", row.ID)
		if !got.NextFire.IsZero() || !got.FiredAt.Equal(now) || !got.MailAt.Equal(row.NextFire) {
			t.Fatalf("%+v", got)
		}
		// The next firing the scheduler sleeps for is the pending email's.
		if at, ok, _ := store.NextTodoFire(ctx, st.Q()); !ok || !at.Equal(row.NextFire) {
			t.Fatalf("%v %v", at, ok)
		}
		if l, _ := store.DueTodos(ctx, st.Q(), now, 10); len(l) != 0 {
			t.Fatalf("a claimed notice is due again: %v", todoIDs(l))
		}
		mails, err := store.DueTodoMails(ctx, st.Q(), now, 10)
		if err != nil || len(mails) != 1 || mails[0].ID != row.ID {
			t.Fatalf("%v %v", todoIDs(mails), err)
		}
		if l, _ := store.DueTodoMails(ctx, st.Q(), todoBase.Add(-time.Second), 10); len(l) != 0 {
			t.Fatal("not due yet")
		}
		// Of two claimers of the email only one wins, and a change of the time takes it away.
		won := 0
		for i := 0; i < 3; i++ {
			if ok, err := store.ClaimTodoMail(ctx, st.Q(), row.ID, row.NextFire); err != nil {
				t.Fatal(err)
			} else if ok {
				won++
			}
		}
		if won != 1 {
			t.Fatalf("%d won", won)
		}
		got, _ = store.GetTodo(ctx, st.Q(), "U1", row.ID)
		if !got.MailAt.IsZero() || got.Rev != 2 {
			t.Fatalf("%+v", got)
		}
		// A queue that refused the email puts it back to be tried again, and only when nothing else is pending.
		if err := store.ReopenTodoMail(ctx, st.Q(), []string{row.ID}, now); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", row.ID); !got.MailAt.Equal(now) {
			t.Fatalf("%+v", got)
		}
		if err := store.ReopenTodoMail(ctx, st.Q(), []string{row.ID}, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", row.ID); !got.MailAt.Equal(now) {
			t.Fatalf("a pending email was moved: %+v", got)
		}
		// An edit that sets a new time or marks it done drops the pending email (the caller clears it in the save).
		cur := got
		next := cur
		next.MailAt = time.Time{}
		if _, err := store.SaveTodo(ctx, st.Q(), cur, next); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetTodo(ctx, st.Q(), "U1", row.ID); !got.MailAt.IsZero() {
			t.Fatalf("%+v", got)
		}
	})
}

func TestTodoLostClearsThePageTitleWhereverTheMarkIsSet(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkSpace(t, st, "S1", "Home")
		var ids []string
		for _, p := range []string{"P1", "P2", "P3"} {
			r := todoRow("U1", "S1", p, todoBase)
			r.PageTitle = "Secret " + p
			ids = append(ids, addTodo(t, st, r).ID)
		}
		if err := store.SetTodoLost(ctx, st.Q(), "U1", ids[:1], todoBase); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.ClaimTodo(ctx, st.Q(), ids[1], todoBase, todoBase, store.TodoClaim{Lost: true}); !ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		if err := store.SetTodosLostIn(ctx, st.Q(), "U1", "S1", todoBase); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if got, _ := store.GetTodo(ctx, st.Q(), "U1", id); got.PageTitle != "" || got.LostAt.IsZero() {
				t.Errorf("%+v", got)
			}
		}
	})
}

func TestTodoSpacePairsAreWalkedByKeysetAndMarkedTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		mkSpace(t, st, "S1", "One")
		mkSpace(t, st, "S2", "Two")
		for _, c := range [][3]string{{"U1", "S1", "P1"}, {"U1", "S1", "P2"}, {"U1", "S2", "P1"}, {"U2", "S1", "P1"}} {
			addTodo(t, st, todoRow(c[0], c[1], c[2], todoBase))
		}
		addTodo(t, st, todoRow("U1", "", "", todoBase)) // no page: no pair
		var got []string
		user, space := "", ""
		for {
			l, err := store.TodoSpacePairs(ctx, st.Q(), false, user, space, 2)
			if err != nil {
				t.Fatal(err)
			}
			if len(l) == 0 {
				break
			}
			for _, p := range l {
				got = append(got, p.User+"/"+p.Space)
			}
			user, space = l[len(l)-1].User, l[len(l)-1].Space
		}
		if len(got) != 3 || got[0] != "U1/S1" || got[1] != "U1/S2" || got[2] != "U2/S1" {
			t.Fatalf("%v", got)
		}
		if err := store.SetTodosLostIn(ctx, st.Q(), "U1", "S1", todoBase); err != nil {
			t.Fatal(err)
		}
		lost, _ := store.TodoSpacePairs(ctx, st.Q(), true, "", "", 10)
		if len(lost) != 1 || lost[0].User != "U1" || lost[0].Space != "S1" {
			t.Fatalf("%+v", lost)
		}
		if err := store.ClearTodosLostIn(ctx, st.Q(), "U1", "S1"); err != nil {
			t.Fatal(err)
		}
		if lost, _ = store.TodoSpacePairs(ctx, st.Q(), true, "", "", 10); len(lost) != 0 {
			t.Fatalf("%+v", lost)
		}
	})
}

func TestTodoDueRowsOfAPersonStopAtTheCapAndSkipLostOnes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkSpace(t, st, "S1", "One")
		a := addTodo(t, st, todoRow("U1", "", "", todoBase))
		b := addTodo(t, st, todoRow("U1", "S1", "P1", todoBase.Add(time.Minute)))
		c := addTodo(t, st, todoRow("U1", "S1", "P2", todoBase.Add(2*time.Minute)))
		_ = store.SetTodoLost(ctx, st.Q(), "U1", []string{c.ID}, todoBase)
		l, err := store.DueTodosOf(ctx, st.Q(), "U1", todoBase.Add(time.Hour), "", 100)
		if err != nil || todoIDs(l) != a.ID+","+b.ID {
			t.Fatalf("%v %v", todoIDs(l), err)
		}
		if l, _ = store.DueTodosOf(ctx, st.Q(), "U1", todoBase.Add(time.Hour), store.DefaultTenantID, 100); todoIDs(l) != b.ID {
			t.Fatalf("%v", todoIDs(l))
		}
		if l, _ = store.DueTodosOf(ctx, st.Q(), "U1", todoBase.Add(time.Hour), "", 1); len(l) != 1 {
			t.Fatalf("%d", len(l))
		}
	})
}

func TestTodoPeopleSayWhoseDeletionWaits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		if err := store.ScheduleAccountDeletion(ctx, st.Q(), "U1", todoBase, todoBase.Add(7*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		people, err := store.TodoPeople(ctx, st.Q(), []string{"U1", "U2"})
		if err != nil || !people["U1"].Leaving || people["U2"].Leaving {
			t.Fatalf("%+v %v", people, err)
		}
		if _, _, err := store.CancelAccountDeletion(ctx, st.Q(), "U1"); err != nil {
			t.Fatal(err)
		}
		if people, err = store.TodoPeople(ctx, st.Q(), []string{"U1"}); err != nil || people["U1"].Leaving {
			t.Fatalf("%+v %v", people, err)
		}
	})
}
