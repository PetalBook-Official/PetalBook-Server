package todos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/todos"
)

var ctx = context.Background()

// t0 is a Monday morning, to the minute.
var t0 = time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)

// fakeClock is a clock that moves when the test says so; its timers fire when it passes their time.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	// longest is the longest timer asked for since the last Reset.
	longest time.Duration
	// step is how far the clock goes on each time it is read.
	step time.Duration
}

type fakeTimer struct {
	clock *fakeClock
	c     chan time.Time
	at    time.Time
	done  bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }
func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := c.now
	c.now = c.now.Add(c.step)
	return at
}

func (c *fakeClock) NewTimer(d time.Duration) todos.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, c: make(chan time.Time, 1), at: c.now.Add(d)}
	c.longest = max(c.longest, d)
	if d <= 0 {
		t.done = true
		t.c <- c.now
		return t
	}
	c.timers = append(c.timers, t)
	return t
}

func (c *fakeClock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
	for _, t := range c.timers {
		if !t.done && !t.at.After(c.now) {
			t.done = true
			t.c <- c.now
		}
	}
}

func (c *fakeClock) Advance(d time.Duration) { c.Set(c.Now().Add(d)) }

// Timers says how many timers are waiting.
func (c *fakeClock) Waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.done {
			n++
		}
	}
	return n
}

// Next is when the earliest waiting timer fires, zero for none.
func (c *fakeClock) Next() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	var at time.Time
	for _, t := range c.timers {
		if !t.done && (at.IsZero() || t.at.Before(at)) {
			at = t.at
		}
	}
	return at
}

type fakeSpaces struct {
	mu       sync.Mutex
	readable map[string]spaces.Info // by user + "/" + space
	titles   map[string]map[string]string
	open     map[string]bool
	asked    []string // "space:ids" of every PageTitles call
}

func newSpaces() *fakeSpaces {
	return &fakeSpaces{readable: map[string]spaces.Info{}, titles: map[string]map[string]string{}, open: map[string]bool{}}
}

func (f *fakeSpaces) ReadableSpace(_ context.Context, user, space string) (spaces.Info, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.readable[user+"/"+space]
	return in, ok, nil
}

func (f *fakeSpaces) PageTitles(space string, ids []string) (map[string]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, space+":"+strings.Join(ids, ","))
	if !f.open[space] {
		return nil, false, nil
	}
	out := map[string]string{}
	for _, id := range ids {
		if t, ok := f.titles[space][id]; ok {
			out[id] = t
		}
	}
	return out, true, nil
}

type sentMail struct {
	to, tenant, lang, subject, text string
	items, more                     int
}

type fakeMail struct {
	mu       sync.Mutex
	busy     map[string]bool
	err      error
	sent     []sentMail
	prepared int
	rows     int
	// failSend makes the queue refuse what is sent; onPrepare runs while an email is being made ready.
	failSend  bool
	onPrepare func()
}

func (f *fakeMail) Busy(_ context.Context, tenant string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	return f.busy[tenant]
}
func (f *fakeMail) Base(string) string                      { return "https://pb.test" }
func (f *fakeMail) Language(context.Context, string) string { return "en-US" }

func (f *fakeMail) Prepare(_ context.Context, tenant, lang, to string, v mail.Vars) (todos.Prepared, error) {
	f.mu.Lock()
	hook := f.onPrepare
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.prepared++
	m := mail.Render(mail.KindTodoReminder, lang, v)
	return &fakePrepared{f: f, sent: sentMail{to: to, tenant: tenant, lang: lang, subject: m.Subject, text: m.Text, items: len(v.Todo.Items), more: v.Todo.More},
		row: &store.MailOutboxRow{ID: fmt.Sprintf("mail-%d", f.prepared), Kind: mail.KindTodoReminder, To: to, Subject: m.Subject, Text: m.Text, HTML: m.HTML, Owner: tenant, Queued: t0}}, nil
}

type fakePrepared struct {
	f    *fakeMail
	sent sentMail
	row  *store.MailOutboxRow
}

func (p *fakePrepared) Row() *store.MailOutboxRow { return p.row }
func (p *fakePrepared) Send() error {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	if p.f.failSend {
		return errors.New("the queue is full")
	}
	p.f.sent = append(p.f.sent, p.sent)
	return nil
}
func (p *fakePrepared) Abandon() {}

func (f *fakeMail) Sent() []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMail(nil), f.sent...)
}

type env struct {
	t        *testing.T
	st       *store.Store
	clock    *fakeClock
	spaces   *fakeSpaces
	mail     *fakeMail
	sched    *todos.Scheduler
	critical bool
	set      *settings.Service
	seq      int
	logs     *bytes.Buffer
}

func newEnv(t *testing.T, st *store.Store, mod ...func(*todos.Config)) *env {
	t.Helper()
	e := &env{t: t, st: st, clock: &fakeClock{now: t0}, spaces: newSpaces(), mail: &fakeMail{busy: map[string]bool{}}, set: settings.Of(st), logs: &bytes.Buffer{}}
	cfg := todos.Config{Store: st, Clock: e.clock, Spaces: e.spaces, Mail: e.mail, Settings: e.set, Critical: func() bool { return e.critical },
		Log: slog.New(slog.NewTextHandler(e.logs, nil))}
	for _, m := range mod {
		m(&cfg)
	}
	e.sched = todos.New(cfg)
	return e
}

func (e *env) user(id string, verified bool) {
	e.t.Helper()
	err := store.InsertUser(ctx, e.st.Q(), store.User{ID: id, Username: strings.ToLower(id), Name: id, Email: strings.ToLower(id) + "@example.test", EmailVerified: verified, Role: "member", Created: t0, Lang: "en-US"})
	if err != nil {
		e.t.Fatal(err)
	}
}

// space makes a space of the tenant and lets the person read it.
func (e *env) space(id, tenant string, readers ...string) {
	e.t.Helper()
	if tenant != store.DefaultTenantID {
		if _, err := store.GetTenant(ctx, e.st.Q(), tenant); err != nil {
			if err := store.InsertTenant(ctx, e.st.Q(), store.Tenant{ID: tenant, Slug: strings.ToLower(tenant), Name: tenant, Created: t0, Updated: t0}); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	if err := store.InsertSpace(ctx, e.st.Q(), tenant, id, "Space "+id, "", "", store.AttachmentsGit, t0); err != nil {
		e.t.Fatal(err)
	}
	for _, u := range readers {
		e.spaces.readable[u+"/"+id] = spaces.Info{ID: id, Name: "Space " + id, TenantID: tenant}
	}
}

// todo adds a to-do of the person that fires at the offset from t0 (no page when space is "").
func (e *env) todo(user, space, page string, at time.Duration, email bool) store.Todo {
	e.t.Helper()
	e.seq++
	r := store.Todo{ID: fmt.Sprintf("T%04d", e.seq), UserID: user, SpaceID: space, PageID: page, Channels: store.TodoChannelApp, TZ: "UTC", Rev: 1, Created: t0, Updated: t0,
		RemindAt: t0.Add(at), NextFire: t0.Add(at)}
	if email {
		r.Channels |= store.TodoChannelEmail
	}
	if space == "" {
		r.Title = "Pay the water bill " + r.ID
	}
	if err := store.InsertTodo(ctx, e.st.Q(), r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) get(r store.Todo) store.Todo {
	e.t.Helper()
	got, err := store.GetTodo(ctx, e.st.Q(), r.UserID, r.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

type notice struct {
	id, user, tenant, ref string
	payload               map[string]any
}

func (e *env) notices() []notice {
	e.t.Helper()
	rows, err := e.st.Q().Query(ctx, `SELECT id, user_id, tenant_id, ref, payload FROM notifications WHERE kind = 'todo' ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []notice
	for rows.Next() {
		var n notice
		var raw string
		if err := rows.Scan(&n.id, &n.user, &n.tenant, &n.ref, &raw); err != nil {
			e.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), &n.payload); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func (e *env) outbox() int {
	e.t.Helper()
	l, err := store.ListMailOutbox(ctx, e.st.Q())
	if err != nil {
		e.t.Fatal(err)
	}
	return len(l)
}

func (e *env) pass() bool {
	e.t.Helper()
	waiting, err := e.sched.Pass(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return waiting
}

// run starts the scheduler's loop; the test ends it.
func (e *env) run() {
	e.t.Helper()
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.sched.Run(c); close(done) }()
	e.t.Cleanup(func() { cancel(); <-done })
	// It is asleep when it has a timer (something to wait for) or has nothing to do: let it get there.
	time.Sleep(20 * time.Millisecond)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

func titles(ns []notice) []string {
	var out []string
	for _, n := range ns {
		out = append(out, fmt.Sprint(n.payload["title"]))
	}
	return out
}

func TestFiresAtTheMinuteAndNotBefore(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		r := e.todo("U1", "", "", 5*time.Minute, false)
		e.run()
		eventually(t, "a timer is set", func() bool { return e.clock.Waiting() == 1 })
		e.clock.Advance(5*time.Minute - time.Second)
		time.Sleep(50 * time.Millisecond)
		if n := len(e.notices()); n != 0 {
			t.Fatalf("%d notices before the minute", n)
		}
		e.clock.Advance(time.Second)
		eventually(t, "the notice", func() bool { return len(e.notices()) == 1 })
		n := e.notices()[0]
		if n.user != "U1" || n.ref != "" || n.tenant != store.DefaultTenantID || n.payload["todo"] != r.ID || n.payload["space"] != "" || n.payload["page"] != "" ||
			n.payload["at"] != "2026-12-21T01:05:00Z" || n.payload["late"] != nil || n.payload["pageGone"] != nil || n.payload["title"] != r.Title {
			t.Fatalf("%+v", n)
		}
		got := e.get(r)
		if !got.NextFire.IsZero() || !got.FiredAt.Equal(t0.Add(5*time.Minute)) || got.Late || got.Rev != 2 {
			t.Fatalf("%+v", got)
		}
		// Nothing fires twice: it is asleep again, with nothing to wait for.
		eventually(t, "it sleeps with no timer", func() bool { return e.clock.Waiting() == 0 })
		e.clock.Advance(time.Hour)
		time.Sleep(30 * time.Millisecond)
		if n := len(e.notices()); n != 1 {
			t.Fatalf("%d notices", n)
		}
	})
}

func TestAnEarlierWriteWakesTheScheduler(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.run() // nothing to wait for: no timer at all
		if e.clock.Waiting() != 0 {
			t.Fatal("a timer with nothing due")
		}
		late := e.todo("U1", "", "", 60*time.Minute, false)
		e.sched.Wake(late.NextFire)
		eventually(t, "a timer for the hour", func() bool { return e.clock.Waiting() == 1 })
		early := e.todo("U1", "", "", 2*time.Minute, false)
		e.sched.Wake(early.NextFire)
		eventually(t, "a timer for the earlier one", func() bool { return e.clock.Next().Equal(early.NextFire) })
		e.clock.Advance(2 * time.Minute)
		eventually(t, "the earlier one fires", func() bool { return len(e.notices()) == 1 })
		if got := e.notices()[0].payload["todo"]; got != early.ID {
			t.Fatalf("%v", got)
		}
		if !e.get(late).NextFire.Equal(late.NextFire) {
			t.Fatal("the later one was fired too")
		}
		// A write that is later than what it waits for does not wake it (but is picked up when it does wake).
		eventually(t, "it sleeps again", func() bool { return e.clock.Waiting() == 1 })
		e.clock.Advance(time.Hour)
		eventually(t, "the later one fires", func() bool { return len(e.notices()) == 2 })
	})
}

// A pass takes time. What comes due while it runs was not left over by it, and does not wait for the retry.
func TestWhatComesDueDuringAPassIsNotAMinuteLate(t *testing.T) {
	t.Parallel()
	for due := time.Second; due <= 6*time.Second; due += time.Second {
		t.Run(due.String(), func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newEnv(t, st)
				e.user("U1", true)
				todo := e.todo("U1", "", "", due, false)
				e.clock.mu.Lock()
				e.clock.step = time.Second
				e.clock.mu.Unlock()
				e.run()
				eventually(t, "it fires, or sleeps until it is due", func() bool {
					return len(e.notices()) == 1 || e.clock.Waiting() == 1
				})
				if len(e.notices()) == 1 {
					return
				}
				at := e.clock.Next()
				if at.After(todo.NextFire.Add(3 * time.Second)) {
					t.Fatalf("due at %v, but it sleeps until %v", todo.NextFire, at)
				}
				e.clock.mu.Lock()
				e.clock.step = 0
				e.clock.mu.Unlock()
				e.clock.Set(at)
				eventually(t, "it fires", func() bool { return len(e.notices()) == 1 })
			})
		})
	}
}

// An email that waits for a busy queue is tried again in a minute; the reminders due before that are on time.
func TestAWaitingEmailDoesNotHoldUpTheNextReminder(t *testing.T) {
	t.Parallel()
	for _, step := range []time.Duration{0, time.Second} {
		for due := time.Second; due <= 10*time.Second; due += 3 * time.Second {
			t.Run(fmt.Sprintf("step %v, due %v", step, due), func(t *testing.T) {
				t.Parallel()
				storetest.Each(t, func(t *testing.T, st *store.Store) {
					e := newEnv(t, st)
					e.user("U1", true)
					e.mail.busy[""] = true
					e.todo("U1", "", "", 0, true)
					next := e.todo("U1", "", "", due, false)
					e.clock.mu.Lock()
					e.clock.step = step
					e.clock.mu.Unlock()
					e.run()
					eventually(t, "both fire, or it sleeps", func() bool { return len(e.notices()) == 2 || e.clock.Waiting() == 1 })
					if at := e.clock.Next(); len(e.notices()) == 1 && at.After(next.NextFire.Add(3*step)) {
						t.Fatalf("due at %v, but it sleeps until %v", next.NextFire, at)
					}
					e.clock.mu.Lock()
					e.clock.step = 0
					e.clock.mu.Unlock()
					e.clock.Set(e.clock.Next())
					eventually(t, "both fire", func() bool { return len(e.notices()) == 2 })
				})
			})
		}
	}
}

func TestRestartCatchesUpOldestFirstAndTheLateOnesAreInAppOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.clock.Set(t0.Add(5 * time.Hour))
		// Added in no order; the server "was down" since before them all.
		c := e.todo("U1", "", "", 4*time.Hour+30*time.Minute, true) // 30 minutes late
		a := e.todo("U1", "", "", 1*time.Hour, true)                // 4 hours late
		b := e.todo("U1", "", "", 2*time.Hour, true)                // 3 hours late
		d := e.todo("U1", "", "", 4*time.Hour, true)                // exactly 1 hour late: not more than
		f := e.todo("U1", "", "", 4*time.Hour-time.Minute, true)    // 1 hour 1 minute late
		e.pass()
		ns := e.notices()
		want := []string{a.Title, b.Title, f.Title, d.Title, c.Title}
		if got := titles(ns); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("got %v\nwant %v", got, want)
		}
		for i, n := range ns {
			late := i < 3
			if (n.payload["late"] == true) != late {
				t.Errorf("%s: late %v", n.payload["title"], n.payload["late"])
			}
			if got := e.get([]store.Todo{a, b, f, d, c}[i]); got.Late != late {
				t.Errorf("%s: row late %v", got.Title, got.Late)
			}
		}
		// A late firing sends no email; the two on time are one email.
		sent := e.mail.Sent()
		if len(sent) != 1 || sent[0].items != 2 || strings.Contains(sent[0].text, a.Title) || strings.Contains(sent[0].text, b.Title) || strings.Contains(sent[0].text, f.Title) {
			t.Fatalf("%+v", sent)
		}
	})
}

func TestAFullMailQueueWritesTheNoticeAtOnceAndOnlyTheEmailWaits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.mail.busy[""] = true
		withMail := e.todo("U1", "", "", 0, true)
		appOnly := e.todo("U1", "", "", 0, false)
		if !e.pass() {
			t.Fatal("it did not say that an email waits")
		}
		// Both notices are written and claimed; the row with email has only its email pending, from when it was due.
		if n := len(e.notices()); n != 2 {
			t.Fatalf("%d notices", n)
		}
		got := e.get(withMail)
		if !got.NextFire.IsZero() || got.FiredAt.IsZero() || !got.MailAt.Equal(withMail.NextFire) || got.Late {
			t.Fatalf("%+v", got)
		}
		if got := e.get(appOnly); !got.NextFire.IsZero() || !got.MailAt.IsZero() {
			t.Fatalf("%+v", got)
		}
		// The loop comes back in a minute for the email, and the queue has room by then: no second notice.
		e.run()
		eventually(t, "a timer", func() bool { return e.clock.Waiting() == 1 })
		e.mail.mu.Lock()
		e.mail.busy[""] = false
		e.mail.mu.Unlock()
		e.clock.Advance(todos.RetryEvery)
		eventually(t, "its email", func() bool { return len(e.mail.Sent()) == 1 })
		if n := len(e.notices()); n != 2 {
			t.Fatalf("%d notices: the notice was written again", n)
		}
		eventually(t, "the pending mark is cleared", func() bool { return e.get(withMail).MailAt.IsZero() })
		if got := e.get(withMail); got.Late || got.FiredAt.IsZero() {
			t.Fatalf("%+v", got)
		}
	})
}

func TestAnEmailThatWaitedAnHourIsDroppedAndTheNoticeIsNotLate(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.mail.busy[""] = true
		r := e.todo("U1", "", "", 0, true)
		e.pass()
		e.clock.Advance(time.Hour + time.Minute)
		e.mail.mu.Lock()
		e.mail.busy[""] = false
		e.mail.mu.Unlock()
		if e.pass() {
			t.Fatal("it still waits")
		}
		got := e.get(r)
		if got.Late || !got.MailAt.IsZero() || got.FiredAt.IsZero() {
			t.Fatalf("the notice was on time and only the email is late: %+v", got)
		}
		if ns := e.notices(); len(ns) != 1 || ns[0].payload["late"] != nil || len(e.mail.Sent()) != 0 {
			t.Fatalf("%+v %+v", ns, e.mail.Sent())
		}
	})
}

func TestTheSchedulerNeverSleepsLongerThanFiveMinutes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		r := e.todo("U1", "", "", 3*time.Hour, false)
		e.run()
		eventually(t, "a timer", func() bool { return e.clock.Waiting() == 1 })
		if e.clock.longest > todos.MaxSleep {
			t.Fatalf("a timer of %v", e.clock.longest)
		}
		// The wall clock jumps (a machine that slept, a correction): the next look finds the row due.
		e.clock.Set(t0.Add(3 * time.Hour))
		eventually(t, "the notice", func() bool { return len(e.notices()) == 1 })
		_ = r
	})
}

func TestAnEmailWaitingToBeSentIsFoundAfterARestoreWake(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.todo("U1", "", "", 3*time.Hour, false)
		e.run()
		eventually(t, "a timer", func() bool { return e.clock.Waiting() == 1 })
		// Rows that arrive while it sleeps (a restored space brings them back) are found when it is woken.
		due := e.todo("U1", "", "", 0, false)
		time.Sleep(30 * time.Millisecond)
		if len(e.notices()) != 0 {
			t.Fatal("fired before the wake")
		}
		e.sched.Wake(time.Time{})
		eventually(t, "the row that arrived", func() bool { return len(e.notices()) == 1 })
		_ = due
	})
}

func TestAPersonsRemindersOfOneMinuteAreOneEmailWhateverTheBatchSize(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st, func(c *todos.Config) { c.BatchRead, c.BatchTx = 4, 2 })
		users := []string{"UA", "UB", "UC"}
		for _, u := range users {
			e.user(u, true)
		}
		// Added in turns, so that the rows of one person are not together in the table.
		for i := 0; i < 5; i++ {
			for _, u := range users {
				e.todo(u, "", "", 0, true)
			}
		}
		e.pass()
		sent := e.mail.Sent()
		if len(sent) != 3 || len(e.notices()) != 15 {
			t.Fatalf("%d emails and %d notices: %+v", len(sent), len(e.notices()), sent)
		}
		for _, m := range sent {
			if m.items != 5 {
				t.Errorf("%s: %d reminders in the email", m.to, m.items)
			}
		}
	})
}

func TestTheEmailListsOnlyTheRowsTheClaimWon(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		a := e.todo("U1", "", "", 0, true)
		b := e.todo("U1", "", "", 0, true)
		c := e.todo("U1", "", "", 0, true)
		// While the email is made ready the person moves one of the rows to later: its claim is lost.
		var once sync.Once
		e.mail.onPrepare = func() {
			once.Do(func() {
				cur := e.get(b)
				next := cur
				next.RemindAt, next.NextFire = t0.Add(2*time.Hour), t0.Add(2*time.Hour)
				if _, err := store.SaveTodo(ctx, st.Q(), cur, next); err != nil {
					t.Error(err)
				}
			})
		}
		e.pass()
		sent := e.mail.Sent()
		if len(sent) != 1 || sent[0].items != 2 || len(e.notices()) != 2 {
			t.Fatalf("%d emails, %d notices: %+v", len(sent), len(e.notices()), sent)
		}
		if strings.Contains(sent[0].text, b.Title) || !strings.Contains(sent[0].text, a.Title) || !strings.Contains(sent[0].text, c.Title) {
			t.Fatalf("%s", sent[0].text)
		}
		if e.outbox() != 1 {
			t.Fatalf("%d rows in the outbox", e.outbox())
		}
	})
}

func TestAClaimThatIsLostSpendsNoneOfTheHoursEmails(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		contested := e.todo("U1", "", "", 0, true)
		var once sync.Once
		e.mail.onPrepare = func() {
			once.Do(func() {
				cur := e.get(contested)
				next := cur
				next.RemindAt, next.NextFire = t0.Add(5*time.Hour), t0.Add(5*time.Hour)
				if _, err := store.SaveTodo(ctx, st.Q(), cur, next); err != nil {
					t.Error(err)
				}
			})
		}
		e.pass()
		if len(e.mail.Sent()) != 0 {
			t.Fatalf("%+v", e.mail.Sent())
		}
		// The person can still have all of their emails of the hour.
		for i := 1; i <= todos.MailPerHour; i++ {
			e.todo("U1", "", "", time.Duration(i)*time.Minute, true)
		}
		for i := 1; i <= todos.MailPerHour; i++ {
			e.clock.Set(t0.Add(time.Duration(i) * time.Minute))
			e.pass()
		}
		if n := len(e.mail.Sent()); n != todos.MailPerHour {
			t.Fatalf("%d emails: the lost claim spent some", n)
		}
	})
}

func TestACountOfPeopleThatIsFullStillSendsTheEmailAndSaysSoOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st, func(c *todos.Config) { c.MailKeys = 1 })
		for i, u := range []string{"UA", "UB", "UC"} {
			e.user(u, true)
			e.todo(u, "", "", time.Duration(i)*time.Minute, true)
		}
		for i := 0; i < 3; i++ {
			e.clock.Set(t0.Add(time.Duration(i) * time.Minute))
			e.pass()
		}
		if n := len(e.mail.Sent()); n != 3 {
			t.Fatalf("%d emails", n)
		}
		if n := strings.Count(e.logs.String(), "full of people"); n != 1 {
			t.Fatalf("said %d times:\n%s", n, e.logs.String())
		}
	})
}

func TestAnEmailTheQueueRefusesAfterTheClaimIsTriedAgainAndSentOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		r := e.todo("U1", "", "", 0, true)
		e.mail.failSend = true
		if !e.pass() {
			t.Fatal("it did not say that an email waits")
		}
		got := e.get(r)
		if got.MailAt.IsZero() || got.FiredAt.IsZero() || !got.NextFire.IsZero() {
			t.Fatalf("the email is not pending: %+v", got)
		}
		// Nothing stays in the outbox for a restart to send as well.
		if e.outbox() != 0 || len(e.mail.Sent()) != 0 || len(e.notices()) != 1 {
			t.Fatalf("%d in the outbox, %d sent, %d notices", e.outbox(), len(e.mail.Sent()), len(e.notices()))
		}
		e.mail.mu.Lock()
		e.mail.failSend = false
		e.mail.mu.Unlock()
		e.clock.Advance(todos.RetryEvery)
		if e.pass() {
			t.Fatal("it still waits")
		}
		if len(e.mail.Sent()) != 1 || e.outbox() != 1 || len(e.notices()) != 1 || !e.get(r).MailAt.IsZero() {
			t.Fatalf("%d sent, %d in the outbox, %d notices", len(e.mail.Sent()), e.outbox(), len(e.notices()))
		}
	})
}

func TestOnePersonsRemindersOfOneBatchAreOneEmail(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.user("U2", true)
		for i := 0; i < 13; i++ {
			e.todo("U1", "", "", 0, true)
		}
		e.todo("U1", "", "", 0, false) // no email choice: a notice only
		e.todo("U2", "", "", 0, true)
		e.pass()
		sent := e.mail.Sent()
		if len(sent) != 2 || len(e.notices()) != 15 {
			t.Fatalf("%d emails, %d notices", len(sent), len(e.notices()))
		}
		byTo := map[string]sentMail{}
		for _, m := range sent {
			byTo[m.to] = m
		}
		m := byTo["u1@example.test"]
		if m.items != todos.MaxListed || m.more != 3 || m.subject != "13 reminders" || !strings.Contains(m.text, "and 3 more.") {
			t.Fatalf("%+v", m)
		}
		if m := byTo["u2@example.test"]; m.items != 1 || !strings.HasPrefix(m.subject, "Reminder: ") {
			t.Fatalf("%+v", m)
		}
		// The email is kept in the outbox, in the transaction of the firing.
		if n := e.outbox(); n != 2 {
			t.Fatalf("%d rows in the outbox", n)
		}
	})
}

func TestAtMostTwentyReminderEmailsAnHourToAPerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		for i := 0; i < 22; i++ {
			e.todo("U1", "", "", time.Duration(i)*time.Minute, true)
		}
		for i := 0; i < 22; i++ {
			e.clock.Set(t0.Add(time.Duration(i) * time.Minute))
			e.pass()
		}
		if n := len(e.mail.Sent()); n != todos.MailPerHour {
			t.Fatalf("%d emails in an hour", n)
		}
		if n := len(e.notices()); n != 22 {
			t.Fatalf("%d notices: the rest are in-app", n)
		}
		// An hour after the first, there is room again.
		e.clock.Set(t0.Add(70 * time.Minute))
		e.todo("U1", "", "", 70*time.Minute, true)
		e.pass()
		if n := len(e.mail.Sent()); n != todos.MailPerHour+1 {
			t.Fatalf("%d emails after the hour", n)
		}
	})
}

func TestTwoSchedulersAndASecondPassFireOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		for i := 0; i < 30; i++ {
			e.todo("U1", "", "", 0, i%2 == 0)
		}
		other := todos.New(todos.Config{Store: st, Clock: e.clock, Spaces: e.spaces, Mail: e.mail, Settings: e.set})
		var wg sync.WaitGroup
		for _, s := range []*todos.Scheduler{e.sched, other, e.sched} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.Pass(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		e.pass()
		if n := len(e.notices()); n != 30 {
			t.Fatalf("%d notices for 30 to-dos", n)
		}
		seen := map[string]bool{}
		for _, n := range e.notices() {
			id := fmt.Sprint(n.payload["todo"])
			if seen[id] {
				t.Fatalf("%s fired twice", id)
			}
			seen[id] = true
		}
	})
}

func TestADisabledOrDeletedAccountGetsNothingAndKeepsItsRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.user("U2", true)
		a := e.todo("U1", "", "", 0, true)
		b := e.todo("U2", "", "", 0, true)
		if err := store.SetDisabled(ctx, st.Q(), "U1", true); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE users SET deleted_at = 1 WHERE id = 'U2'`); err != nil {
			t.Fatal(err)
		}
		e.pass()
		if len(e.notices()) != 0 || len(e.mail.Sent()) != 0 || e.outbox() != 0 {
			t.Fatalf("%+v %+v", e.notices(), e.mail.Sent())
		}
		for _, r := range []store.Todo{a, b} {
			if got := e.get(r); !got.NextFire.IsZero() || !got.FiredAt.IsZero() {
				t.Fatalf("%+v", got)
			}
		}
	})
}

// A person who asked for their account to be deleted gets no reminder by email while the deletion waits: the email's
// link leads to a sign-in, and signing in cancels the deletion. The notice is written, for the person who comes back.
func TestAPersonWhoseDeletionWaitsGetsNoReminderEmail(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.user("U2", true)
		if err := store.ScheduleAccountDeletion(ctx, st.Q(), "U1", t0, t0.Add(7*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		r := e.todo("U1", "", "", 0, true)
		e.todo("U2", "", "", 0, true) // another person's email still goes
		if e.pass() {
			t.Fatal("an email was left waiting")
		}
		if sent := e.mail.Sent(); len(sent) != 1 || sent[0].to != "u2@example.test" || e.outbox() != 1 {
			t.Fatalf("%+v, %d in the outbox", sent, e.outbox())
		}
		if n := len(e.notices()); n != 2 {
			t.Fatalf("%d notices", n)
		}
		if got := e.get(r); !got.NextFire.IsZero() || got.FiredAt.IsZero() || !got.MailAt.IsZero() || !got.Email() {
			t.Fatalf("%+v", got)
		}
		// Signing in cancels the deletion: the next reminder is emailed again.
		if _, ok, err := store.CancelAccountDeletion(ctx, st.Q(), "U1"); !ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		e.todo("U1", "", "", time.Minute, true)
		e.clock.Advance(time.Minute)
		e.pass()
		if sent := e.mail.Sent(); len(sent) != 2 || sent[1].to != "u1@example.test" || sent[1].items != 1 {
			t.Fatalf("%+v", sent)
		}
	})
}

// An email that was waiting for the mail queue when the person asked for the deletion is dropped.
func TestAnEmailThatWaitsIsDroppedOnceADeletionIsAskedFor(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.mail.busy[""] = true
		r := e.todo("U1", "", "", 0, true)
		if !e.pass() || e.get(r).MailAt.IsZero() {
			t.Fatal("the email does not wait")
		}
		if err := store.ScheduleAccountDeletion(ctx, st.Q(), "U1", t0, t0.Add(7*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		// The queue is still busy: the email is dropped all the same, not kept waiting.
		if e.pass() {
			t.Fatal("it still waits")
		}
		e.mail.mu.Lock()
		e.mail.busy[""] = false
		e.mail.mu.Unlock()
		e.pass()
		if got := e.get(r); !got.MailAt.IsZero() || len(e.mail.Sent()) != 0 || e.outbox() != 0 || len(e.notices()) != 1 {
			t.Fatalf("%+v %+v", got, e.mail.Sent())
		}
	})
}

func TestAPersonWhoCannotReadTheSpaceGetsNothingAndNoTitleIsKept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.space("S1", store.DefaultTenantID) // nobody reads it
		r := e.todo("U1", "S1", "P1", 0, true)
		e.spaces.open["S1"] = true
		e.spaces.titles["S1"] = map[string]string{"P1": "Secret plan"}
		e.pass()
		if len(e.notices()) != 0 || len(e.mail.Sent()) != 0 || e.outbox() != 0 {
			t.Fatalf("%+v %+v", e.notices(), e.mail.Sent())
		}
		got := e.get(r)
		if got.LostAt.IsZero() || !got.NextFire.IsZero() || !got.FiredAt.IsZero() || got.PageTitle != "" {
			t.Fatalf("%+v", got)
		}
		if len(e.spaces.asked) != 0 {
			t.Fatalf("the titles of the space were read: %v", e.spaces.asked)
		}
		// Reading it again later: the mark stays at the first time.
		e.clock.Advance(time.Hour)
		if got2 := e.get(r); !got2.LostAt.Equal(got.LostAt) {
			t.Fatal("moved")
		}
	})
}

func TestAPageThatIsGoneIsReportedAndNotLinked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.space("S1", store.DefaultTenantID, "U1")
		r := e.todo("U1", "S1", "P1", 0, true)
		e.spaces.open["S1"] = true
		e.spaces.titles["S1"] = map[string]string{} // the open index has no such page
		e.pass()
		ns := e.notices()
		if len(ns) != 1 || ns[0].payload["pageGone"] != true || ns[0].payload["page"] != "P1" || ns[0].ref != "S1" || ns[0].payload["space"] != "Space S1" {
			t.Fatalf("%+v", ns)
		}
		sent := e.mail.Sent()
		if len(sent) != 1 || strings.Contains(sent[0].text, "/s/S1/p/P1") || !strings.Contains(sent[0].text, "This page was deleted.") || !strings.Contains(sent[0].text, "https://pb.test/todos") {
			t.Fatalf("%+v", sent)
		}
		_ = r
	})
}

func TestPageTitlesAreReadFromAnOpenSpaceAndStoredOnesUsedForAClosedOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.space("S1", store.DefaultTenantID, "U1")
		e.space("S2", store.DefaultTenantID, "U1")
		open := e.todo("U1", "S1", "P1", 0, false)
		closed := e.todo("U1", "S2", "P2", 0, false)
		for _, r := range []store.Todo{open, closed} {
			if err := store.SetTodoPageTitle(ctx, st.Q(), r.ID, "Old title"); err != nil {
				t.Fatal(err)
			}
		}
		e.spaces.open["S1"] = true
		e.spaces.titles["S1"] = map[string]string{"P1": "New title"}
		e.pass()
		titlesOf := map[string]string{}
		for _, n := range e.notices() {
			titlesOf[n.ref] = fmt.Sprint(n.payload["title"])
		}
		if titlesOf["S1"] != "New title" || titlesOf["S2"] != "Old title" {
			t.Fatalf("%v", titlesOf)
		}
		if got := e.get(open); got.PageTitle != "New title" || got.Rev != 2 {
			t.Fatalf("%+v", got)
		}
		if got := e.get(closed); got.PageTitle != "Old title" {
			t.Fatalf("%+v", got)
		}
		// One query for each open space, for the ids that fire; the closed space is only asked whether it is open.
		if len(e.spaces.asked) != 2 {
			t.Fatalf("%v", e.spaces.asked)
		}
	})
}

func TestTodosEmailDecidesWhetherAReminderLeavesByEmail(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.space("S1", store.DefaultTenantID, "U1")
		e.space("S9", "T9", "U1")
		e.space("S8", "T8", "U1")
		off := settings.Change{HasValue: true, Value: false}
		cases := []struct {
			name  string
			setup func()
			// the email goes out for: a to-do with no page, one of the default tenant's space, T9's, T8's
			want [4]bool
		}{
			{"on by default", func() {}, [4]bool{true, true, true, true}},
			{"off at the site", func() {
				if _, err := e.set.SetSite(ctx, settings.TodosEmail, off); err != nil {
					t.Fatal(err)
				}
			}, [4]bool{false, false, false, false}},
			{"on again, off for one organisation", func() {
				if _, err := e.set.SetSite(ctx, settings.TodosEmail, settings.Change{HasValue: true, Value: true}); err != nil {
					t.Fatal(err)
				}
				if err := e.set.SetTenant(ctx, "T9", settings.TodosEmail, off); err != nil {
					t.Fatal(err)
				}
			}, [4]bool{true, true, false, true}},
			{"locked off by the site over a tenant that wants it on", func() {
				if err := e.set.SetTenant(ctx, "T8", settings.TodosEmail, settings.Change{HasValue: true, Value: true}); err != nil {
					t.Fatal(err)
				}
				lock := settings.Change{HasValue: true, Value: false, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}
				if _, err := e.set.SetSite(ctx, settings.TodosEmail, lock); err != nil {
					t.Fatal(err)
				}
			}, [4]bool{false, false, false, false}},
		}
		for _, c := range cases {
			c.setup()
			before := len(e.mail.Sent())
			rows := []store.Todo{e.todo("U1", "", "", 0, true), e.todo("U1", "S1", "P"+fmt.Sprint(e.seq), 0, true), e.todo("U1", "S9", "P"+fmt.Sprint(e.seq), 0, true), e.todo("U1", "S8", "P"+fmt.Sprint(e.seq), 0, true)}
			e.pass()
			got := e.mail.Sent()[before:]
			// The reminders of one person and organisation share an email: one for each organisation that allows it.
			tenants := map[string]bool{}
			for _, m := range got {
				tenants[m.tenant] = true
			}
			wantTenants := map[string]bool{}
			for i, tenant := range []string{store.DefaultTenantID, store.DefaultTenantID, "T9", "T8"} {
				if c.want[i] {
					wantTenants[tenant] = true
				}
			}
			if fmt.Sprint(tenants) != fmt.Sprint(wantTenants) {
				t.Errorf("%s: emails to %v, want %v", c.name, tenants, wantTenants)
			}
			for _, r := range rows {
				if got := e.get(r); got.FiredAt.IsZero() || !got.Email() {
					t.Errorf("%s: the notice was not made or the email choice was lost: %+v", c.name, got)
				}
			}
		}
	})
}

func TestAnUnverifiedAddressOrNoMailSendsNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", false)
		e.user("U2", true)
		e.todo("U1", "", "", 0, true)
		e.mail.err = mail.ErrNotEnabled
		e.todo("U2", "", "", 0, true)
		e.pass()
		if len(e.mail.Sent()) != 0 || e.mail.prepared != 0 || len(e.notices()) != 2 {
			t.Fatalf("%+v %d", e.mail.Sent(), len(e.notices()))
		}
	})
}

func TestTheStorageCriticalBandWritesNoticesOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.critical = true
		e.todo("U1", "", "", 0, true)
		e.pass()
		if len(e.mail.Sent()) != 0 || e.outbox() != 0 || len(e.notices()) != 1 {
			t.Fatalf("%+v", e.mail.Sent())
		}
	})
}

func TestTheEmailHasTheTimeInTheZoneAndTheLinkOfThePage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		if _, err := st.Q().Exec(ctx, `UPDATE users SET lang = 'zh-CN' WHERE id = 'U1'`); err != nil {
			t.Fatal(err)
		}
		e.space("S1", store.DefaultTenantID, "U1")
		r := e.todo("U1", "S1", "P1", 0, true)
		cur := e.get(r)
		next := cur
		next.TZ = "Asia/Shanghai"
		if _, err := store.SaveTodo(ctx, st.Q(), cur, next); err != nil {
			t.Fatal(err)
		}
		e.spaces.open["S1"] = true
		e.spaces.titles["S1"] = map[string]string{"P1": "交水电费"}
		e.pass()
		sent := e.mail.Sent()
		if len(sent) != 1 {
			t.Fatalf("%+v", sent)
		}
		m := sent[0]
		for _, want := range []string{"2026年12月21日 周一 09:00（Asia/Shanghai）", "Space S1", "https://pb.test/s/S1/p/P1", "交水电费"} {
			if !strings.Contains(m.text, want) {
				t.Errorf("no %q in %q", want, m.text)
			}
		}
		if m.subject != "提醒：交水电费" || strings.Contains(m.text, "#") {
			t.Errorf("%q", m.subject)
		}
		// A zone that is no zone is read as UTC rather than losing the reminder.
		bad := e.todo("U1", "", "", 0, true)
		cur = e.get(bad)
		next = cur
		next.TZ = "Mars/Olympus"
		if _, err := store.SaveTodo(ctx, st.Q(), cur, next); err != nil {
			t.Fatal(err)
		}
		e.pass()
		if sent = e.mail.Sent(); len(sent) != 2 || !strings.Contains(sent[1].text, "UTC）") {
			t.Fatalf("%+v", sent)
		}
	})
}

func TestAToDoWithNoPageLinksTheList(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.todo("U1", "", "", 0, true)
		e.pass()
		sent := e.mail.Sent()
		if len(sent) != 1 || !strings.Contains(sent[0].text, "Open your to-dos: https://pb.test/todos") || strings.Contains(sent[0].text, "/s/") {
			t.Fatalf("%+v", sent)
		}
	})
}

func TestAccessThatReturnsClearsTheMark(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		e.space("S1", store.DefaultTenantID, "U1")
		r := e.todo("U1", "S1", "P1", 0, false)
		if err := store.SetTodoLost(ctx, st.Q(), "U1", []string{r.ID}, t0.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		e.pass()
		if got := e.get(r); !got.LostAt.IsZero() || got.FiredAt.IsZero() {
			t.Fatalf("%+v", got)
		}
	})
}

// One that repeats reminds at every time of its rule, finished or not; the to-do stays at the time that is overdue, and
// what passed while nobody looked is one reminder.
func TestATodoThatRepeatsRemindsAtEachTime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		r := e.todo("U1", "", "", 0, true)
		next := r
		next.RRule = "DTSTART=2026-12-21T01:00;FREQ=DAILY;INTERVAL=1;UNTIL=2026-12-26"
		r, err := store.SaveTodo(ctx, st.Q(), r, next)
		if err != nil || r.RRule != next.RRule {
			t.Fatalf("%+v %v", r, err)
		}
		at := func(days int, want ...string) {
			t.Helper()
			e.clock.Set(t0.AddDate(0, 0, days))
			e.pass()
			var got []string
			for _, n := range e.notices() {
				got = append(got, fmt.Sprint(n.payload["at"]))
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("day %d: %v, not %v", days, got, want)
			}
		}
		at(0, "2026-12-21T01:00:00Z")
		if got := e.get(r); !got.NextFire.Equal(t0.AddDate(0, 0, 1)) || !got.RemindAt.Equal(t0) || !got.Updated.Equal(t0) {
			t.Fatalf("%+v", got)
		}
		at(1, "2026-12-21T01:00:00Z", "2026-12-22T01:00:00Z")
		at(4, "2026-12-21T01:00:00Z", "2026-12-22T01:00:00Z", "2026-12-23T01:00:00Z") // two days are one, late
		at(5, "2026-12-21T01:00:00Z", "2026-12-22T01:00:00Z", "2026-12-23T01:00:00Z", "2026-12-26T01:00:00Z")
		if got := e.get(r); !got.NextFire.IsZero() {
			t.Fatalf("past the last day: %+v", got)
		}
		sent := e.mail.Sent()
		if last := sent[len(sent)-1]; !strings.Contains(last.text, "26") || strings.Contains(last.text, "21") {
			t.Fatalf("the mail says %s", last.text)
		}
	})
}

// One moved to an earlier time does not remind at the time it was moved from as well.
func TestATimeThatWasMovedRemindsOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		r := e.todo("U1", "", "", 0, false)
		next := r
		next.RRule = "DTSTART=2026-12-20T01:00;FREQ=DAILY;INTERVAL=3;MOVED=2026-12-23T01:00"
		r, err := store.SaveTodo(ctx, st.Q(), r, next)
		if err != nil {
			t.Fatal(err)
		}
		e.pass()
		if got := e.get(r); !got.NextFire.Equal(t0.AddDate(0, 0, 5)) {
			t.Fatalf("fires again at %v", got.NextFire)
		}
	})
}

// A backup is released without mail: a reminder that came due then says the time of its rule, not when it was put back to.
func TestAReminderHeldByARestoreSaysItsOwnTime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1", true)
		r := e.todo("U1", "", "", 0, true)
		next := r
		next.RRule = "DTSTART=2026-12-21T01:00;FREQ=DAILY;INTERVAL=1"
		if _, err := store.SaveTodo(ctx, st.Q(), r, next); err != nil {
			t.Fatal(err)
		}
		e.pass()
		// The next day's is due, half an hour ago.
		now := t0.AddDate(0, 0, 1).Add(30 * time.Minute)
		if err := st.StartHold(ctx, store.Hold{Since: now, Backup: now}); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.ReleaseHold(ctx, false, now); err != nil || !ok {
			t.Fatal(ok, err)
		}
		e.clock.Set(now)
		e.pass()
		ns := e.notices()
		if len(ns) != 2 || ns[1].payload["at"] != "2026-12-22T01:00:00Z" || ns[1].payload["late"] != true {
			t.Fatalf("%+v", ns)
		}
	})
}
