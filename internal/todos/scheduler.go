// Package todos is the to-do reminders' scheduler and delivery (docs/design/milestones/todo-reminders.md, sections 3
// and 4): one goroutine that sleeps until the earliest time anything is due, claims what is due in small transactions
// with a compare-and-set, and writes the notice (and the outbox row of the email) in the transaction that claims it.
package todos

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync/atomic"
	"time"

	_ "time/tzdata" // the zones of the people's browsers, on a machine that has none (the alpine image)

	"petalbook.app/server/internal/periodic"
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
	// MaxSleep is the longest the scheduler sleeps in one go: a timer does not count the time a machine sleeps and does
	// not follow a correction of the wall clock, so it looks again at the earliest due time after at most this long.
	MaxSleep = 5 * time.Minute
	// maxMailKeys is how many people's emails of the last hour are counted.
	maxMailKeys = 100000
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
	// BatchRead and BatchTx are how many due rows are read at once and claimed in one transaction (BatchRead and
	// BatchTx when 0); MailKeys is how many people's emails the hourly limit keeps count of (100000 when 0). Tests make
	// them small.
	BatchRead, BatchTx, MailKeys int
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
	// readN and txN are the batch sizes; fullLogged is set once the table of the hourly limit has been found full.
	readN, txN int
	fullLogged atomic.Bool
}

// New makes a Scheduler; Run starts it.
func New(cfg Config) *Scheduler {
	s := &Scheduler{cfg: cfg, clock: cfg.Clock, log: cfg.Log, set: cfg.Settings, wake: make(chan struct{}, 1), readN: cfg.BatchRead, txN: cfg.BatchTx}
	if s.readN <= 0 {
		s.readN = BatchRead
	}
	if s.txN <= 0 {
		s.txN = BatchTx
	}
	keys := cfg.MailKeys
	if keys <= 0 {
		keys = maxMailKeys
	}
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
	s.mails = ratelimit.NewWindow(keys, time.Hour, ratelimit.KeepLive, ratelimit.Clock(s.clock.Now))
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
	work := periodic.Of(s.cfg.Store)
	work.Add(periodic.Reminders, 0, 0)
	for ctx.Err() == nil {
		s.target.Store(-1)
		began := s.clock.Now().Round(0)
		var waiting bool
		err := work.Run(ctx, periodic.Reminders, func() (err error) { waiting, err = s.Pass(ctx); return err })
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.log.Warn("the to-do scheduler could not read or write its work; it tries again", "error", err)
		}
		now := s.clock.Now().Round(0)
		next, ok, nerr := store.NextTodoFire(ctx, s.cfg.Store.Q())
		if nerr != nil && err == nil {
			s.log.Warn("the to-do scheduler could not find the next firing; it tries again", "error", nerr)
		}
		if err != nil || nerr != nil || waiting || (ok && !next.After(began)) {
			// Something could not be done, or is still due after the pass (an email waits, or one could not be queued): again
			// in a minute, not at once, or when the next row is due if that is sooner. What came due while the pass ran
			// was not left over by it.
			next, ok, nerr = store.NextTodoFireAfter(ctx, s.cfg.Store.Q(), began)
			if nerr != nil {
				s.log.Warn("the to-do scheduler could not find the next firing; it tries again", "error", nerr)
			}
			if retry := now.Add(RetryEvery); nerr != nil || !ok || next.After(retry) {
				next, ok = retry, true
			}
		}
		at := time.Time{}
		if ok {
			at = next
		}
		if !at.IsZero() && at.Sub(now) > MaxSleep {
			at = now.Add(MaxSleep)
		}
		work.Next(periodic.Reminders, at)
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

// errPartial is a claim that lost some rows of an email's group to another writer: nothing was written, and the rows are
// read again (so that the email lists the rows the claim won).
var errPartial = errors.New("a to-do changed while its reminder was claimed")

// Pass fires everything that is due now, oldest first and a person's together, in batches of BatchRead rows claimed
// BatchTx at a time; then sends the emails that had to wait. It says whether emails are left waiting (a busy mail queue,
// see deliver.go). It returns at the first error, with what was done kept.
func (s *Scheduler) Pass(ctx context.Context) (waiting bool, err error) {
	if _, err := s.drain(ctx, false); err != nil {
		return false, err
	}
	return s.drain(ctx, true)
}

// drain reads and delivers the rows due for their firing (mail false) or for their pending email (mail true) until none
// is left that can be done now; waiting is whether some had to be left.
func (s *Scheduler) drain(ctx context.Context, mail bool) (waiting bool, err error) {
	left := map[string]bool{}
	partial := 0
	for ctx.Err() == nil {
		now := s.clock.Now().Round(0) // the wall clock: a monotonic reading does not follow a change of it
		fresh, err := s.read(ctx, mail, now, left)
		if err != nil {
			return len(left) > 0, err
		}
		if len(fresh) == 0 {
			break
		}
		for len(fresh) > 0 {
			n := s.chunk(fresh, mail)
			wait, err := s.deliver(ctx, fresh[:n], now, mail)
			for _, id := range wait {
				left[id] = true
			}
			if errors.Is(err, errPartial) {
				if partial++; partial > 5 {
					return len(left) > 0, err
				}
				break // read again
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

// dueOf is the time a row is due for: its firing, or its pending email.
func dueOf(r store.Todo, mail bool) time.Time {
	if mail {
		return r.MailAt
	}
	return r.NextFire
}

func sameKey(a, b store.Todo, mail bool) bool {
	return a.UserID == b.UserID && dueOf(a, mail).Equal(dueOf(b, mail))
}

// read reads up to BatchRead rows due now that are not left waiting. A full read is cut on a person's boundary, so that
// the reminders one person has due in the same minute are in one batch (and one email).
func (s *Scheduler) read(ctx context.Context, mail bool, now time.Time, left map[string]bool) ([]store.Todo, error) {
	limit := s.readN + len(left)
	for {
		var raw []store.Todo
		var err error
		if mail {
			raw, err = store.DueTodoMails(ctx, s.cfg.Store.Q(), now, limit)
		} else {
			raw, err = store.DueTodos(ctx, s.cfg.Store.Q(), now, limit)
		}
		if err != nil {
			return nil, err
		}
		fresh := make([]store.Todo, 0, len(raw))
		for _, r := range raw {
			if !left[r.ID] {
				fresh = append(fresh, r)
			}
		}
		if len(raw) < limit {
			return fresh, nil
		}
		// A full read may end inside a person's minute: drop the last one, and read wider when nothing else is left.
		for len(fresh) > 0 && sameKey(fresh[len(fresh)-1], raw[len(raw)-1], mail) {
			fresh = fresh[:len(fresh)-1]
		}
		if len(fresh) > 0 || limit >= 8*(s.readN+len(left)) {
			return fresh, nil
		}
		limit *= 2
	}
}

// chunk is how many of the rows go in one transaction: BatchTx, extended to the end of a person's minute.
func (s *Scheduler) chunk(rows []store.Todo, mail bool) int {
	n := min(len(rows), s.txN)
	for n < len(rows) && sameKey(rows[n-1], rows[n], mail) {
		n++
	}
	return n
}
