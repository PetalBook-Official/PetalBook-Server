// Package push sends notices to closed apps and browsers (Core's docs/api.md, "Push"):
// directly to Apple, Google and the browsers' push services. One goroutine sleeps until a
// row of the notification centre is due, decides for each of the person's addresses what
// it may be told, and hands the message to the workers of its service, so that a slow
// service holds up neither a request nor another service. A message that waited there is
// decided and made again when it leaves (job): what a person may be told is what holds then.
package push

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/todos"
)

// The numbers of the sender.
const (
	// PerHour is how many notices one person gets in an hour, reminders and those of the
	// account aside; after them one that says there is more, and nothing until the hour is over.
	PerHour = 20
	// remindersAtOnce is how many reminders of one person leave in one pass; the rest wait
	// for restWait, and then as many leave again.
	remindersAtOnce = 20
	restWait        = time.Minute
	// MaxAge is how old a notice may be and still be sent; LateReminder how late a
	// reminder.
	MaxAge       = 24 * time.Hour
	LateReminder = time.Hour
	// ReadsPerHour is how often a phone is told in an hour what was read elsewhere.
	ReadsPerHour = 2
	// batchRows is how many due rows are read at once, walkStep how many addresses an
	// urgent announcement reaches in a second.
	batchRows = 200
	walkStep  = 200
	// maxSleep is the longest the sender sleeps: then it looks once.
	maxSleep = 5 * time.Minute
	// errorWait is how long the sender waits after an error, putOffFor how long what could
	// not be read does.
	errorWait = 10 * time.Second
	putOffFor = time.Minute
	// queueLen is how many messages wait for one service; workers how many are on their
	// way to it at once.
	queueLen    = 10000
	workers     = 8
	sendTimeout = 20 * time.Second
	// freshFor is how long what was decided about a message holds: one that waited longer is
	// decided again.
	freshFor = 2 * time.Second
	maxKeys  = 100000
	// downAfter is how long a service fails in a row before only one asks it, until it answers.
	downAfter = 3 * time.Minute
	// behindWait is how often the room for those behind is looked at while there is none.
	behindWait = 5 * time.Second
)

// retryAfter are the waits after the first tries; then every hour.
var retryWaits = []time.Duration{time.Minute, 5 * time.Minute, 25 * time.Minute, time.Hour}

// People is what the sender asks of the accounts (auth.Service).
type People interface {
	Unattended(ctx context.Context, userID, deviceID, sessionID string) (*auth.Principal, clientinfo.Client, error)
	GateOf(ctx context.Context, p *auth.Principal, tenant string) auth.Gate
	TermsDue(ctx context.Context, userID, tenant string) (*auth.TermsLayer, error)
	DefaultLanguage(ctx context.Context, tenant string) string
}

// Spaces is what the sender asks of the spaces (spaces.Manager).
type Spaces interface {
	ReadableSpace(ctx context.Context, userID, spaceID string) (spaces.Info, bool, error)
	PageReadableBy(ctx context.Context, userID, spaceID, pageID string) (bool, error)
}

// Config is what a Service needs.
type Config struct {
	Store  *store.Store
	Box    *secret.Box
	People People
	Spaces Spaces
	// Clock is the wall clock when nil.
	Clock todos.Clock
	// Subject says who sends, to the browsers' push services: an https: or mailto: URL.
	Subject string
	// Transport carries every message in place of the real ones: for tests.
	Transport http.RoundTripper
	Log       *slog.Logger
}

// Service sends.
type Service struct {
	cfg     Config
	clock   todos.Clock
	log     *slog.Logger
	secrets *secrets.Service

	wake   chan struct{}
	target atomic.Int64 // when Run wakes next, in Unix milliseconds: 0 for never, -1 while it works
	// hint is the earliest time told to Wake that has not come: a row is told of before its
	// transaction commits, so the database may not show it yet.
	hint atomic.Int64

	sender sender
	queues map[string]chan *job
	hosts  map[string]*host
	// inflight counts the messages queued or on their way, for tests (Wait).
	inflight sync.WaitGroup

	perHour *ratelimit.Window
	reads   *ratelimit.Window

	mu      sync.Mutex
	retries map[string]*retry
	// later are messages of no row that wait for another try.
	later []*job
	// readBy are the people whose phones are to be told what was read, and when.
	readBy map[string]time.Time
	items  func(context.Context) ([]*announce.Item, error)
	walkAt time.Time
	// behind are the services an announcement has not reached all of: the walk goes on
	// without them, and they have their own once there is room (catchUp), at behindAt.
	behind   map[behind]string
	behindAt time.Time
	conf     *conf

	// missed counts the addresses given up as an announcement became too old, since the start.
	missed atomic.Int64
}

// behind is an announcement and the queue of a service; what is kept for it is the last
// address that was seen, "" for the beginning.
type behind struct{ announcement, queue string }

// Missed is how many addresses urgent announcements did not reach in time since the start.
func (s *Service) Missed() int64 { return s.missed.Load() }

// New makes a Service; Run starts it.
func New(cfg Config) *Service {
	s := &Service{cfg: cfg, clock: cfg.Clock, log: cfg.Log, wake: make(chan struct{}, 1), queues: map[string]chan *job{},
		retries: map[string]*retry{}, readBy: map[string]time.Time{}, behind: map[behind]string{}, hosts: map[string]*host{}}
	if s.clock == nil {
		s.clock = todos.RealClock{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.secrets = secrets.Of(cfg.Store, cfg.Box)
	s.sender.init(cfg.Transport, s.clock.Now, cfg.Subject)
	s.perHour = ratelimit.NewWindow(maxKeys, time.Hour, ratelimit.KeepLive, ratelimit.Clock(s.clock.Now))
	s.reads = ratelimit.NewWindow(maxKeys, time.Hour, ratelimit.KeepLive, ratelimit.Clock(s.clock.Now))
	for _, name := range queueNames() {
		s.queues[name], s.hosts[name] = make(chan *job, queueLen), &host{}
	}
	cfg.Store.OnPushDue(s.Wake)
	return s
}

// SetAnnouncements gives the live announcements (announce.Live.Items).
func (s *Service) SetAnnouncements(items func(context.Context) ([]*announce.Item, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.items = items
	s.mu.Unlock()
}

// Wake tells the sender that something is due at the time. Safe on a nil Service.
func (s *Service) Wake(at time.Time) {
	if s == nil {
		return
	}
	for ms := at.UnixMilli(); ; {
		h := s.hint.Load()
		if h != 0 && h <= ms || s.hint.CompareAndSwap(h, ms) {
			break
		}
	}
	if t := s.target.Load(); t > 0 && at.UnixMilli() >= t {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Read says that the person read notices, which their phones may then take away.
func (s *Service) Read(userID string) {
	if s == nil {
		return
	}
	now := s.clock.Now()
	s.mu.Lock()
	s.readBy[userID] = now
	s.mu.Unlock()
	s.Wake(now)
}

// Announce has a live urgent announcement pushed.
func (s *Service) Announce(ctx context.Context, id string) error {
	if s == nil {
		return nil
	}
	if err := store.StartAnnouncementPush(ctx, s.cfg.Store.Q(), id); err != nil {
		return err
	}
	s.Wake(s.clock.Now())
	return nil
}

// Start starts the workers that send; they end with ctx.
func (s *Service) Start(ctx context.Context) {
	for name, q := range s.queues {
		for range workers {
			go s.work(ctx, q, s.hosts[name])
		}
	}
}

// Wait returns once nothing is queued or on its way.
func (s *Service) Wait() { s.inflight.Wait() }

// Run sends until ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.Start(ctx)
	for ctx.Err() == nil {
		s.target.Store(-1)
		err := s.Pass(ctx)
		if ctx.Err() != nil {
			return
		}
		now := s.clock.Now().Round(0)
		// What failed was put off, so the next time is that of all the others too.
		at, nextErr := s.next(ctx, now)
		if err = errors.Join(err, nextErr); err != nil {
			s.log.Warn("push: could not read or write some of its work; it tries again", "error", err)
			if soonest := now.Add(errorWait); at.Before(soonest) {
				at = soonest
			}
		}
		if at.IsZero() || at.Sub(now) > maxSleep {
			at = now.Add(maxSleep)
		}
		s.target.Store(max(at.UnixMilli(), 1))
		timer := s.clock.NewTimer(max(at.Sub(now), 0))
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-timer.C():
		}
		timer.Stop()
	}
}

// next is when there is something to do again; zero when nothing is known.
func (s *Service) next(ctx context.Context, now time.Time) (time.Time, error) {
	at, err := store.NextPush(ctx, s.cfg.Store.Q())
	if err != nil {
		return time.Time{}, err
	}
	sooner := func(t time.Time) {
		if at.IsZero() || t.Before(at) {
			at = t
		}
	}
	if h := s.hint.Load(); h > now.UnixMilli() {
		sooner(time.UnixMilli(h))
	} else {
		s.hint.CompareAndSwap(h, 0)
	}
	s.mu.Lock()
	for _, r := range s.retries {
		if !r.at.IsZero() {
			sooner(r.at)
		}
	}
	for _, j := range s.later {
		sooner(j.at)
	}
	for _, t := range s.readBy {
		sooner(t)
	}
	if len(s.behind) > 0 {
		sooner(s.behindAt)
	}
	walk, walks := s.walkAt, s.items != nil
	s.mu.Unlock()
	if !walks {
		return at, nil
	}
	if _, _, err := store.PushingAnnouncement(ctx, s.cfg.Store.Q()); err == nil {
		if walk.Before(now) {
			walk = now
		}
		sooner(walk)
	}
	return at, nil
}
