package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/todos"
)

// repeating is a person with a browser and the scheduler that writes the notices of their to-dos.
type repeating struct {
	*pushWorld
	c     *client
	keys  receiver
	sched *todos.Scheduler
	// first is the whole hour that is one to two hours ahead.
	first time.Time
}

func newRepeating(t *testing.T, w *pushWorld) *repeating {
	t.Helper()
	w.setup("root", pw)
	c := w.addUser("edith", pw, "member")
	return &repeating{w, c, subscribe(t, c, "edith"), todos.New(todos.Config{Store: w.st, Clock: pushClock{w.clock.Now}, Spaces: w.mgr}), w.clock.Now().UTC().Truncate(time.Hour).Add(2 * time.Hour)}
}

func (r *repeating) daily(t *testing.T) string {
	t.Helper()
	return r.c.do("POST", "/api/todos", obj{"title": "Water", "remindAt": r.first.Format(time.RFC3339), "tz": "UTC", "repeat": obj{"unit": "day", "every": 1}}).want(t, 201, "").body["id"].(string)
}

// fires has the scheduler do what is due at the time.
func (r *repeating) fires(t *testing.T, at time.Time) {
	t.Helper()
	r.clock.Advance(at.Sub(r.clock.Now()))
	if _, err := r.sched.Pass(ctxBG); err != nil {
		t.Fatal(err)
	}
}

// said is how many reminders are pushed for the time.
func (r *repeating) said(t *testing.T, at time.Time) int {
	t.Helper()
	r.fires(t, at)
	got := r.later(t)
	for _, m := range got {
		if d := r.keys.open(t, m.body); d["title"] != "Water" {
			t.Errorf("at %s: %v", at, d)
		}
	}
	return len(got)
}

func TestATodoThatWasMovedIsPushedAtItsNewTimeOnly(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		r := newRepeating(t, w)
		id := r.daily(t)
		if n := r.said(t, r.first); n != 1 {
			t.Fatalf("the first time: %d", n)
		}
		r.c.do("PATCH", "/api/todos/"+id, obj{"done": true}).want(t, 200, "")
		// Tomorrow's is moved three hours earlier.
		tomorrow := r.first.AddDate(0, 0, 1)
		early := tomorrow.Add(-3 * time.Hour)
		got := r.c.do("PATCH", "/api/todos/"+id, obj{"remindAt": early.Format(time.RFC3339), "tz": "UTC"}).want(t, 200, "")
		if got.body["repeat"].(map[string]any)["moved"] != tomorrow.Format("2006-01-02T15:04") {
			t.Fatalf("%s", got.raw)
		}
		for _, c := range []struct {
			name string
			at   time.Time
			want int
		}{{"its new time", early, 1}, {"the time it was moved from", tomorrow, 0}, {"the day after", tomorrow.AddDate(0, 0, 1), 1}} {
			if n := r.said(t, c.at); n != c.want {
				t.Errorf("%s: %d, want %d", c.name, n, c.want)
			}
		}
	})
}

func TestATickOfARepeatingTodoStopsTheReminderThatWaits(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		r := newRepeating(t, w)
		id := r.daily(t)
		patch := func(v obj) { r.c.do("PATCH", "/api/todos/"+id, v).want(t, 200, "") }

		// Finished within the seconds that the notice waits: it goes on to tomorrow and is not done.
		r.fires(t, r.first)
		patch(obj{"done": true})
		if got := r.later(t); len(got) != 0 {
			t.Errorf("finished, and pushed: %d", len(got))
		}
		tomorrow := r.first.AddDate(0, 0, 1)
		if n := r.said(t, tomorrow); n != 1 {
			t.Errorf("tomorrow: %d", n)
		}

		// An app was ticked without a connection. It sends the time the to-do is at now, which has passed: overdue, and
		// nothing is said of it.
		r.fires(t, tomorrow.AddDate(0, 0, 1))
		overdue := tomorrow.AddDate(0, 0, 1).Add(time.Minute)
		r.clock.Advance(5 * time.Minute)
		patch(obj{"remindAt": overdue.Format(time.RFC3339), "tz": "UTC", "passed": true, "done": false,
			"repeat": obj{"unit": "day", "every": 1, "from": r.first.Format("2006-01-02T15:04")}})
		if n := r.said(t, r.clock.Now()); n != 0 {
			t.Errorf("a time that has passed: %d", n)
		}
		if n := r.said(t, tomorrow.AddDate(0, 0, 2)); n != 1 {
			t.Errorf("the next time of the rule: %d", n)
		}
	})
}

func TestAReminderReleasedAfterARestoreIsPushedByItsOwnTime(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		late time.Duration
		want int
	}{{"half an hour late", 30 * time.Minute, 1}, {"two hours late", 2 * time.Hour, 0}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eachPush(t, func(t *testing.T, w *pushWorld) {
				r := newRepeating(t, w)
				r.daily(t)
				if n := r.said(t, r.first); n != 1 {
					t.Fatalf("the first time: %d", n)
				}
				now := r.first.AddDate(0, 0, 1).Add(c.late)
				r.clock.Advance(now.Sub(r.clock.Now()))
				if err := w.st.StartHold(ctxBG, store.Hold{Since: now, Backup: now}); err != nil {
					t.Fatal(err)
				}
				if ok, err := w.st.ReleaseHold(ctxBG, false, now); err != nil || !ok {
					t.Fatal(ok, err)
				}
				if n := r.said(t, now); n != c.want {
					t.Errorf("%d pushed, want %d", n, c.want)
				}
				var notices int
				if err := w.st.Q().QueryRow(ctxBG, `SELECT COUNT(*) FROM notifications WHERE kind = 'todo'`).Scan(&notices); err != nil || notices != 2 {
					t.Errorf("%d in the notification center, want 2: %v", notices, err)
				}
			})
		})
	}
}
