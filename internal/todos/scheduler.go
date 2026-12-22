// Package todos is the to-do reminders' scheduler and delivery (docs/design/milestones/todo-reminders.md, sections 3
// and 4): one goroutine that sleeps until the earliest time anything is due, claims what is due in small transactions
// with a compare-and-set, and writes the notice (and the outbox row of the email) in the transaction that claims it.
package todos

import (
	"context"
	"log/slog"
	"runtime"
	"sync/atomic"
	"time"

	_ "time/tzdata" // the zones of the people's browsers, on a machine that has none (the alpine image)

	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The numbers of the scheduler.
const (
	// LateAfter is how late a firing may be and still send email: later than this it is an in-app notice only.
	LateAfter = time.Hour
	// BatchRead is how many due rows are read at once, BatchTx how many are claimed in one transaction.
	BatchRead = 200
	BatchTx   = 50
	// RetryEvery is how long rows that had to wait (a busy mail queue) are left before they are tried again.
	RetryEvery = time.Minute
	// MailPerHour is how many reminder emails one person gets in an hour; MaxListed how many reminders one email lists.
	MailPerHour = 20
	MaxListed   = 10
	// maxWaiting bounds the rows left due in one pass: past it the pass ends and they wait for the next minute.
	maxWaiting = 1000
)

// SpaceReader is what the scheduler asks of the spaces (spaces.Manager).
type SpaceReader interface {
	ReadableSpace(ctx context.Context, userID, spaceID string) (spaces.Info, bool, error)
	PageTitles(spaceID string, ids []string) (map[string]string, bool, error)
}

// Config is what a Scheduler needs.
type Config struct {
	Store *store.Store
	// Clock is RealClock when nil.
	Clock  Clock
	Spaces SpaceReader
	// Mail is nil when the server has no accounts mail: reminders are then in-app only.
	Mail Mailer
	// Settings is the layered settings (settings.Of(Store) when nil).
	Settings *settings.Service
	// Critical says that the storage is in its critical band: nothing but in-app notices is written then.
	Critical func() bool
	Log      *slog.Logger
}

// Scheduler fires the reminders that are due.
type Scheduler struct {
	cfg    Config
	clock  Clock
	log    *slog.Logger
	set    *settings.Service
	wake   chan struct{}
	target atomic.Int64 // when Run wakes next, in Unix milliseconds: 0 for never, -1 while it is working
	mails  *ratelimit.Window
}

// New makes a Scheduler; Run starts it.
func New(cfg Config) *Scheduler {
	s := &Scheduler{cfg: cfg, clock: cfg.Clock, log: cfg.Log, set: cfg.Settings, wake: make(chan struct{}, 1)}
	if s.clock == nil {
		s.clock = RealClock{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.set == nil {
		s.set = settings.Of(cfg.Store)
	}
	// Each person's emails of the last hour, counted from the first of the window. KeepLive: a table that is full refuses
	// newcomers rather than forgetting someone who is at their cap.
	s.mails = ratelimit.NewWindow(100000, time.Hour, ratelimit.KeepLive, ratelimit.Clock(s.clock.Now))
	return s
}

// Wake tells the scheduler that a to-do now fires at the time: a write that set a time earlier than the one it sleeps
// until wakes it, in memory (it never polls). Safe on a nil Scheduler.
func (s *Scheduler) Wake(at time.Time) {
	if s == nil {
		return
	}
	if t := s.target.Load(); t > 0 && at.UnixMilli() >= t {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run fires reminders until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	for ctx.Err() == nil {
		s.target.Store(-1)
		waiting, err := s.Pass(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.log.Warn("the to-do scheduler could not read or write its work; it tries again", "error", err)
		}
		now := s.clock.Now()
		next, ok, nerr := store.NextTodoFire(ctx, s.cfg.Store.Q())
		if nerr != nil && err == nil {
			s.log.Warn("the to-do scheduler could not find the next firing; it tries again", "error", nerr)
		}
		at := time.Time{}
		switch {
		case err != nil || nerr != nil || waiting:
			// Something is left due or could not be done: again in a minute, or when the next row is due if that is sooner.
			at = now.Add(RetryEvery)
			if ok && next.After(now) && next.Before(at) {
				at = next
			}
		case ok:
			at = next
		}
		var timer Timer
		var fire <-chan time.Time
		if !at.IsZero() {
			s.target.Store(max(at.UnixMilli(), 1))
			timer = s.clock.NewTimer(max(at.Sub(now), 0))
			fire = timer.C()
		} else {
			s.target.Store(0)
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// Pass fires everything that is due now, oldest first, in batches of BatchRead rows claimed BatchTx at a time, and
// says whether rows were left due because their email had to wait (see deliver.go). It returns at the first error, with
// what was done kept.
func (s *Scheduler) Pass(ctx context.Context) (waiting bool, err error) {
	left := map[string]bool{}
	for ctx.Err() == nil {
		now := s.clock.Now()
		rows, err := store.DueTodos(ctx, s.cfg.Store.Q(), now, BatchRead+len(left))
		if err != nil {
			return len(left) > 0, err
		}
		fresh := rows[:0]
		for _, r := range rows {
			if !left[r.ID] && len(fresh) < BatchRead {
				fresh = append(fresh, r)
			}
		}
		if len(fresh) == 0 {
			break
		}
		for len(fresh) > 0 {
			n := min(len(fresh), BatchTx)
			wait, err := s.deliver(ctx, fresh[:n], now)
			for _, id := range wait {
				left[id] = true
			}
			if err != nil {
				return len(left) > 0, err
			}
			fresh = fresh[n:]
		}
		if len(left) > maxWaiting {
			break
		}
		runtime.Gosched() // a batch is short; the next waits its turn
	}
	return len(left) > 0, ctx.Err()
}
