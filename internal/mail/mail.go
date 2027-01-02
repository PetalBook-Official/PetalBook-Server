// Package mail is outgoing mail for verification, password reset and
// registration (docs/api.md, "Mail"). It speaks SMTP with the standard library
// only, always verifies the server's certificate, and keeps what waits to be
// sent in a bounded queue in memory (a message with an ID is also kept by its
// owner until the queue is finished with it, see Message.ID). It sends nothing until Configure has been
// given settings that are enabled.
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Security modes.
const (
	StartTLS = "starttls"
	TLS      = "tls"
	None     = "none"
)

// Limits of the queue and of one delivery.
const (
	MaxQueue    = 1000
	MaxAttempts = 3
	MaxAge      = 10 * time.Minute
	// MaxPerSender is how many messages one tenant's sender, or one tenant's
	// use of the site's, may have waiting at once.
	MaxPerSender = 200
	// SecurityReserve is what of the site's queue only security mail may use:
	// the messages that prove an address or reset access always have room.
	SecurityReserve = 200
	// MaxTenantQueued bounds what all the tenants' own senders have waiting.
	MaxTenantQueued = 2000
	// MaxTenantDeliveries is how many deliveries of tenants' own senders run at
	// once in each of their two lanes, each tenant at most one in a lane: a server
	// that stalls holds one of them and never the site's, whose deliveries run on
	// their own.
	MaxTenantDeliveries = 8
	// MaxNowDeliveries is how many messages of UrgencyNow the site delivers at once.
	MaxNowDeliveries = 3
	// quitTimeout is how long the server's goodbye is waited for once it has
	// accepted the message, and stopGrace how long its answer is when the service
	// is stopping (less than the caller of Run waits for it).
	quitTimeout = 2 * time.Second
	stopGrace   = 3 * time.Second
)

// Urgency says which lane of the queue a message is in. Each lane is delivered
// on its own connections, first in, first out, so what waits or hangs in one
// never holds another.
type Urgency int

const (
	// Ordinary: a notice nobody waits for. One at a time.
	Ordinary Urgency = iota
	// UrgencySoon: somebody was just told that it is on its way (an invitation),
	// perhaps many at once. One at a time.
	UrgencySoon
	// UrgencyNow: a person sits in front of the screen and waits for it (a code, a
	// link they asked for), or it tells them that their account was changed.
	// MaxNowDeliveries at once.
	UrgencyNow
)

// Errors a caller maps to API codes.
var (
	ErrNotEnabled = errors.New("mail is not enabled")
	ErrQueueFull  = errors.New("the mail queue is full")
	// ErrSenderFull is a tenant that already has MaxPerSender messages waiting.
	ErrSenderFull = errors.New("the tenant has too many messages waiting")
	ErrInsecure   = errors.New("security none is only allowed for a loopback host")
	// ErrNotPublic is a connection to an address that is not public, refused;
	// the address is not told.
	ErrNotPublic = errors.New("not a public address")
)

// Settings are the sender's configuration. Password is plain text, in memory only.
type Settings struct {
	Enabled  bool
	Host     string
	Port     int
	Security string
	Username string
	Password string
	From     string
	FromName string
	ReplyTo  string
	// Control, when set, is called on every connection before it is made, with
	// the address about to be dialled: a tenant's sender uses it to refuse
	// addresses that are not public. Not shown to any API.
	Control func(network, address string, c syscall.RawConn) error
}

// Message is one mail: plain text and an HTML part (layout.go). FromName, when set,
// replaces the sender's display name for this message (a tenant's name on the
// site's mailer).
type Message struct {
	To, Subject, Text, HTML string
	FromName                string
	// Urgency is the lane it is delivered in.
	Urgency Urgency
	// ListUnsubscribe, when set, is the https address that switches this kind of
	// mail off with one press in a mail program (RFC 8058).
	ListUnsubscribe string
	// ID, when set, says the message is kept elsewhere (a row in the database)
	// until the queue is finished with it: the function given to SetEnded is
	// called with it once, when the message has been delivered, given up or
	// dropped. It is never part of what is sent. Empty: nothing is kept.
	ID string
	// Unwanted, when set, is asked before each attempt, outside the queue's
	// lock: true drops the message, which was right to send when it was queued
	// and no longer is.
	Unwanted func(ctx context.Context) bool
}

// Status is the result of the last delivery or test.
type Status struct {
	OK      bool
	Checked time.Time // zero: never
	Message string
}

// Stats are the queue's numbers.
type Stats struct {
	Waiting        int
	SentLastHour   int
	FailedLastHour int
	// Of the site's own sender alone: Running are the deliveries under way,
	// SiteWaiting what waits, Later those of them that rest before their next
	// try. Ready is since when the one that has been due for longest is due
	// (zero: none is).
	Running, SiteWaiting, Later int
	Ready                       time.Time
}

// Options are for tests: nothing here reaches the settings people can make.
type Options struct {
	Now func() time.Time
	// Backoff is the wait after the first and the second failure.
	Backoff [2]time.Duration
	// RootCAs replaces the system roots (a test server's certificate). The
	// certificate is verified against them all the same.
	RootCAs *x509.CertPool
	// Hello is the name given in EHLO ("localhost" when empty).
	Hello  string
	Logger *slog.Logger
}

type queued struct {
	// route is whose settings send it: "" for the site's, else a tenant's id;
	// it is kept with the message so that a retry goes the way the first
	// attempt did. owner is the tenant whose allowance it is ("" for none).
	route, owner string
	msg          Message
	attempts     int
	first        time.Time
	next         time.Time
	// held: the caller is still keeping the message elsewhere (EnqueueDurable);
	// it counts against the bounds but is not picked. gone: it was dropped in
	// that time, and the caller reports it when it is done.
	held, gone bool
}

// lane is a part of the queue that is delivered on its own: the site's of one
// urgency, or the tenants' own senders' of one urgency.
type lane struct {
	site    bool
	urgency Urgency
	// slots holds as many tokens as deliveries of the lane may run at once.
	slots chan struct{}
	wake  chan struct{}
}

type busyKey struct {
	lane  *lane
	route string
}

func newLanes() []*lane {
	l := func(site bool, u Urgency, n int) *lane {
		return &lane{site: site, urgency: u, slots: make(chan struct{}, n), wake: make(chan struct{}, 1)}
	}
	return []*lane{
		l(true, UrgencyNow, MaxNowDeliveries), l(true, UrgencySoon, 1), l(true, Ordinary, 1),
		l(false, UrgencySoon, MaxTenantDeliveries), l(false, Ordinary, MaxTenantDeliveries),
	}
}

// laneOf is the lane of a message. The tenants have none for UrgencyNow: that mail
// goes by the site's sender, and what a caller sends another way goes soon.
func (s *Service) laneOf(q *queued) *lane {
	site, u := q.route == "", q.msg.Urgency
	if !site && u == UrgencyNow {
		u = UrgencySoon
	}
	for _, l := range s.lanes {
		if l.site == site && l.urgency == u {
			return l
		}
	}
	return s.lanes[len(s.lanes)-1] // not reached: every urgency has a lane
}

// Service is safe for concurrent use.
type Service struct {
	opt   Options
	log   *slog.Logger
	cfg   atomic.Pointer[Settings]
	lanes []*lane
	// allowed says whether a tenant's own sender may still be used (the site
	// may take the feature away): asked at each delivery.
	allowed atomic.Pointer[func(tenant string) bool]
	// ended is told the id of each message with one that has left the queue for good.
	ended atomic.Pointer[func(id string)]
	// claim is asked before a message with an id is handed over (SetClaim).
	claim atomic.Pointer[func(id string, claimed bool) error]
	// roots, when set, replaces Options.RootCAs (tests that start their server later).
	roots atomic.Pointer[x509.CertPool]

	tmu     sync.RWMutex
	tenants map[string]*Settings // each tenant's own sender

	mu      sync.Mutex
	queue   []*queued
	held    map[string]int   // waiting messages by "site", "r:"+route and "o:"+owner
	busy    map[busyKey]bool // tenant routes with a delivery under way in a lane
	tstatus map[string]Status
	status  Status
	// delivering counts the deliveries under way by the site's sender.
	delivering int
	sent       []time.Time // times of the last hour's deliveries, oldest first
	failed     []time.Time
}

// New makes a service with mail off.
func New(opt Options) *Service {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Backoff == ([2]time.Duration{}) {
		opt.Backoff = [2]time.Duration{time.Minute, 5 * time.Minute}
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{opt: opt, log: opt.Logger, lanes: newLanes(), tenants: map[string]*Settings{}, held: map[string]int{}, busy: map[busyKey]bool{}, tstatus: map[string]Status{}}
}

// TrustRoots replaces the certificate roots (tests).
func (s *Service) TrustRoots(p *x509.CertPool) { s.roots.Store(p) }

func (s *Service) rootCAs() *x509.CertPool {
	if p := s.roots.Load(); p != nil {
		return p
	}
	return s.opt.RootCAs
}

// SetRouteAllowed sets the check made before each delivery by a tenant's own
// sender: a message whose tenant may no longer use it is dropped.
func (s *Service) SetRouteAllowed(f func(tenant string) bool) { s.allowed.Store(&f) }

// SetEnded sets what is told, with its id, that a message that has one is
// finished with: delivered, given up after the last attempt or the longest wait,
// or dropped (its sender is gone, mail was switched off). It is called once for
// each such message, outside the queue's lock. A message that is lost because the
// server stops is not finished with: it stays kept, to be queued again at the
// next start.
func (s *Service) SetEnded(f func(id string)) { s.ended.Store(&f) }

// SetClaim sets what is told, with its id, that a message that has one is about
// to be handed to the mail server (claimed true) and, when the server certainly
// did not take it, that it was not (false). The owner writes it down, so that
// after a crash in between it does not queue the message again: it may have gone.
// An error of the first keeps the message back for a later attempt. Called outside
// the queue's lock.
func (s *Service) SetClaim(f func(id string, claimed bool) error) { s.claim.Store(&f) }

func (s *Service) setClaim(id string, claimed bool) error {
	f := s.claim.Load()
	if f == nil || id == "" {
		return nil
	}
	return (*f)(id, claimed)
}

// report tells the owner that the messages with these ids are finished with.
func (s *Service) report(ids ...string) {
	f := s.ended.Load()
	if f == nil {
		return
	}
	for _, id := range ids {
		if id != "" {
			(*f)(id)
		}
	}
}

// leaving says what to report of a message that leaves the queue for good (s.mu
// held): its id, or "" when there is none or the one who keeps it is still at it
// (it reports when it is done).
func leaving(q *queued) string {
	if q.held {
		q.gone = true
		return ""
	}
	return q.msg.ID
}

// SetTenant sets the sender of a tenant in force; nil, or settings that are
// not enabled, remove it and drop what waits for it. Safe to call at any time.
func (s *Service) SetTenant(id string, c *Settings) {
	s.tmu.Lock()
	if c == nil || !c.Enabled {
		delete(s.tenants, id)
	} else {
		cc := *c
		s.tenants[id] = &cc
	}
	s.tmu.Unlock()
	if c == nil || !c.Enabled {
		if n := s.drop(func(q *queued) bool { return q.route == id }); n > 0 {
			s.log.Warn("dropped the messages waiting for a tenant's sender that is gone", "tenant", id, "dropped", n)
		}
		s.mu.Lock()
		delete(s.tstatus, id)
		s.mu.Unlock()
	}
}

// TenantEnabled says whether the tenant has a sender of its own in force.
func (s *Service) TenantEnabled(id string) bool {
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	_, ok := s.tenants[id]
	return ok
}

// TenantStatus is the result of the tenant's last delivery or test.
func (s *Service) TenantStatus(id string) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tstatus[id]
}

// cfgOf is the settings of a route: nil when there are none in force.
func (s *Service) cfgOf(route string) *Settings {
	if route == "" {
		if c := s.cfg.Load(); c != nil && c.Enabled {
			return c
		}
		return nil
	}
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	return s.tenants[route]
}

// drop removes what waits and matches, and counts again; it says how many went.
func (s *Service) drop(match func(*queued) bool) int {
	s.mu.Lock()
	n, ids := s.dropLocked(match)
	s.mu.Unlock()
	s.report(ids...)
	return n
}

func (s *Service) dropLocked(match func(*queued) bool) (int, []string) {
	dropped := 0
	var ids []string
	kept := s.queue[:0]
	for _, q := range s.queue {
		if !match(q) {
			kept = append(kept, q)
		} else {
			dropped++
			if id := leaving(q); id != "" {
				ids = append(ids, id)
			}
		}
	}
	for i := len(kept); i < len(s.queue); i++ {
		s.queue[i] = nil
	}
	s.queue = kept
	s.held = map[string]int{}
	for _, q := range s.queue {
		s.count(q, 1)
	}
	return dropped, ids
}

// count adds d to the counts of the message's route and owner (s.mu held).
func (s *Service) count(q *queued, d int) {
	if q.route != "" {
		s.held["r:"+q.route] += d
		s.held["tenants"] += d
	} else {
		s.held["site"] += d
		// A tenant's use of the site's mailer is counted apart from what waits for
		// its own sender: a stalled server of its own never takes room from it.
		if q.owner != "" {
			s.held["o:"+q.owner] += d
		}
	}
}

// Configure sets the settings in force. Switching mail off drops what waits.
func (s *Service) Configure(c Settings) {
	s.cfg.Store(&c)
	if !c.Enabled {
		if n := s.drop(func(q *queued) bool { return q.route == "" }); n > 0 {
			s.log.Warn("dropped the messages waiting when mail was switched off", "dropped", n)
		}
	}
}

// SiteFromName is the display name of the site's sender.
func (s *Service) SiteFromName() string {
	if c := s.cfg.Load(); c != nil {
		return c.FromName
	}
	return ""
}

// Enabled says whether mail can be sent now.
func (s *Service) Enabled() bool {
	c := s.cfg.Load()
	return c != nil && c.Enabled
}

// Enqueue adds a mail to the queue, to go by the site's settings.
func (s *Service) Enqueue(m Message) error { return s.EnqueueVia("", "", true, m) }

// EnqueueVia adds a mail that goes by the settings of route ("" for the
// site's, else a tenant's id) and counts against owner's share of the queue
// ("" for none). The queue remembers the route, so a retry uses the same one.
// The site's queue and the tenants' are counted apart, so a tenant's senders
// never take room from the site's; security mail (security true) may use the
// last SecurityReserve places of the site's, the rest may not.
func (s *Service) EnqueueVia(route, owner string, security bool, m Message) error {
	return s.EnqueueDurable(route, owner, security, m, nil)
}

// EnqueueDurable is EnqueueVia for a message with an ID (see Message.ID) that
// is kept elsewhere: keep is called once the queue has accepted the message
// (so the place that keeps messages is bounded as the queue is) and before it
// can be delivered, so that the call that removes it later never comes first.
// The queue's lock is not held while it runs. If keep fails, the message is
// sent all the same and is not kept: its ID is forgotten, and nothing is
// reported for it. A nil keep means the message is kept already (queued again
// after a restart).
func (s *Service) EnqueueDurable(route, owner string, security bool, m Message, keep func() error) error {
	if s.cfgOf(route) == nil {
		return ErrNotEnabled
	}
	s.mu.Lock()
	switch {
	case route == "" && s.held["site"] >= MaxQueue,
		route == "" && !security && s.held["site"] >= MaxQueue-SecurityReserve,
		route != "" && s.held["tenants"] >= MaxTenantQueued:
		s.mu.Unlock()
		return ErrQueueFull
	}
	q := &queued{route: route, owner: owner, msg: m}
	// Each route has its own budget; security mail through the site's is held only
	// by the site's reserve, so a tenant's ordinary mail cannot crowd it out.
	if route != "" && s.held["r:"+route] >= MaxPerSender || route == "" && !security && owner != "" && s.held["o:"+owner] >= MaxPerSender {
		s.mu.Unlock()
		return ErrSenderFull
	}
	now := s.opt.Now()
	q.first, q.next = now, now
	q.held = keep != nil && m.ID != ""
	s.queue = append(s.queue, q)
	s.count(q, 1)
	s.mu.Unlock()
	if q.held {
		err := keep()
		s.mu.Lock()
		q.held = false
		gone := q.gone
		if err != nil {
			q.msg.ID = ""
			s.log.Warn("a notice could not be kept in the database; it is sent, and lost if the server stops first", "error", err)
		}
		s.mu.Unlock()
		if gone {
			// Dropped while it was being kept: what was kept goes too.
			if err == nil {
				s.report(m.ID)
			}
			return nil
		}
	}
	s.laneOf(q).poke()
	return nil
}

// poke wakes the deliveries of the lane.
func (l *lane) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Waiting is how many mails are queued.
func (s *Service) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

// Stats returns the queue's numbers.
func (s *Service) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opt.Now()
	cut := now.Add(-time.Hour)
	s.sent, s.failed = trim(s.sent, cut), trim(s.failed, cut)
	out := Stats{Waiting: len(s.queue), SentLastHour: len(s.sent), FailedLastHour: len(s.failed), Running: s.delivering}
	for _, q := range s.queue {
		if q.route != "" {
			continue // an organisation's own server may be slow without the site's being so
		}
		out.SiteWaiting++
		switch {
		case q.next.After(now):
			out.Later++
		case out.Ready.IsZero() || q.next.Before(out.Ready):
			out.Ready = q.next
		}
	}
	return out
}

// LastStatus is the result of the last delivery or test.
func (s *Service) LastStatus() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func trim(ts []time.Time, cut time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(cut) {
		i++
	}
	return ts[i:]
}

func (s *Service) note(route string, ok bool, err error, c *Settings) {
	now := s.opt.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{OK: ok, Checked: now}
	if !ok {
		st.Message = Describe(err, c)
	}
	if route != "" {
		s.tstatus[route] = st // a tenant's own sender: the site's numbers are not its
		return
	}
	s.status = st
	if ok {
		s.sent = append(trim(s.sent, now.Add(-time.Hour)), now)
		return
	}
	s.failed = append(trim(s.failed, now.Add(-time.Hour)), now)
}

// Run delivers the queue until ctx ends, each lane on its own. The site's have
// MaxNowDeliveries places for what a person waits for and one each for the rest;
// the tenants' own senders' two have MaxTenantDeliveries each, a tenant at most
// one at a time in a lane. A sender that stalls holds one place: other tenants'
// own-sender mail waits only when every place of its lane is held by a stalled
// one. The site's mail never waits for them.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, l := range s.lanes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.loop(ctx, l)
		}()
	}
	wg.Wait()
}

func (s *Service) loop(ctx context.Context, l *lane) {
	var inflight sync.WaitGroup
	defer inflight.Wait()
	for {
		select {
		case l.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			<-l.slots
			return
		}
		q, wait := s.pick(l)
		if q != nil {
			inflight.Add(1)
			go func() {
				defer inflight.Done()
				s.deliver(ctx, q)
				s.mu.Lock()
				delete(s.busy, busyKey{l, q.route})
				if l.site {
					s.delivering--
				}
				s.mu.Unlock()
				<-l.slots
				l.poke() // it may be waiting for its next attempt now
			}()
			continue
		}
		<-l.slots
		var timer <-chan time.Time
		var t *time.Timer
		if wait > 0 {
			t = time.NewTimer(wait)
			timer = t.C
		}
		select {
		case <-ctx.Done():
		case <-l.wake:
		case <-timer:
		}
		if t != nil {
			t.Stop()
		}
	}
}

// pick takes the next mail of the lane that is due (of a tenant that has no
// delivery under way in it), dropping those too old; wait is how long until the
// next one is due (0: nothing queued).
func (s *Service) pick(l *lane) (*queued, time.Duration) {
	s.mu.Lock()
	q, wait, ids := s.pickLocked(l)
	s.mu.Unlock()
	s.report(ids...)
	return q, wait
}

func (s *Service) pickLocked(l *lane) (*queued, time.Duration, []string) {
	var ids []string
	now := s.opt.Now()
	var wait time.Duration
	for i := 0; i < len(s.queue); {
		q := s.queue[i]
		if s.laneOf(q) != l || (!l.site && s.busy[busyKey{l, q.route}]) || q.held {
			i++
			continue
		}
		if now.Sub(q.first) > MaxAge {
			s.log.Warn("dropped a mail that could not be sent in time", "attempts", q.attempts)
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			s.count(q, -1)
			ids = append(ids, q.msg.ID)
			continue
		}
		if !q.next.After(now) {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			s.count(q, -1)
			if !l.site {
				s.busy[busyKey{l, q.route}] = true
			} else {
				s.delivering++
			}
			return q, 0, ids
		}
		if d := q.next.Sub(now); wait == 0 || d < wait {
			wait = d
		}
		i++
	}
	return nil, wait, ids
}

func (s *Service) deliver(ctx context.Context, q *queued) {
	// The route the first attempt took: the site's, or the tenant's own. A
	// sender that is gone since drops the message.
	c := s.cfgOf(q.route)
	if c == nil {
		s.report(q.msg.ID)
		return
	}
	// The site may have taken the tenant's own sender away since the message was
	// queued: it is dropped, not sent another way (its mail.useSite is not asked).
	if q.route != "" {
		if f := s.allowed.Load(); f != nil && !(*f)(q.route) {
			s.log.Warn("dropped a mail of a tenant whose own sender is no longer allowed", "tenant", q.route)
			s.report(q.msg.ID)
			return
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if q.msg.Unwanted != nil && q.msg.Unwanted(dctx) {
		cancel()
		s.report(q.msg.ID)
		return
	}
	claimed := false
	err := s.send(dctx, *c, q.msg, func() error {
		claimed = true // also when it fails: it may have been written all the same
		if err := s.setClaim(q.msg.ID, true); err != nil {
			return errClaim{err}
		}
		return nil
	})
	cancel()
	if err == nil {
		s.note(q.route, true, nil, c)
		s.report(q.msg.ID)
		return
	}
	if errors.As(err, new(errUnheard)) {
		// It may have been accepted, so it never goes again: a person who waits for a
		// code asks for another, and a notice is not told twice.
		s.note(q.route, false, err, c)
		s.log.Warn("a mail was handed over and the server's answer was not heard; it is not sent again", "reason", Describe(err, c))
		s.report(q.msg.ID)
		return
	}
	// The server certainly does not have it.
	if claimed {
		if cerr := s.setClaim(q.msg.ID, false); cerr != nil {
			s.log.Warn("could not note that a notice was not accepted; it is lost if the server stops before the next attempt", "error", cerr)
		}
	}
	if ctx.Err() != nil {
		// The server is stopping: the attempt was cut short, not failed. A kept
		// message stays kept and is queued again at the next start.
		return
	}
	if errors.As(err, new(errClaim)) {
		// Ours, not the mail server's: its status does not change, and it is none of the
		// attempts (MaxAge bounds it).
		s.log.Warn("a notice was kept back: the database could not note that it is being sent", "error", err)
		s.requeue(q, s.opt.Backoff[0])
		return
	}
	s.note(q.route, false, err, c)
	q.attempts++
	if q.attempts >= MaxAttempts {
		// The address and the text are not logged: they hold a link.
		s.log.Warn("dropped a mail after the last attempt", "reason", Describe(err, c))
		s.report(q.msg.ID)
		return
	}
	s.requeue(q, s.opt.Backoff[q.attempts-1])
}

// requeue puts a message back for another attempt after wait, unless its sender is
// gone meanwhile.
func (s *Service) requeue(q *queued, wait time.Duration) {
	q.next = s.opt.Now().Add(wait)
	s.mu.Lock()
	requeued := s.cfgOf(q.route) != nil
	if requeued {
		s.queue = append(s.queue, q)
		s.count(q, 1)
	}
	s.mu.Unlock()
	if !requeued {
		s.report(q.msg.ID)
	}
}

// Test sends one message now with the given settings (enabled or not),
// recording the result as the status.
func (s *Service) Test(ctx context.Context, c Settings, m Message) error {
	return s.TestFor(ctx, "", c, m)
}

// TestFor is Test for the sender of a tenant ("" for the site's): the result
// is that sender's status.
func (s *Service) TestFor(ctx context.Context, route string, c Settings, m Message) error {
	err := s.send(ctx, c, m, nil)
	s.note(route, err == nil, err, &c)
	return err
}

// IsLoopback says whether a host is a loopback address or "localhost".
func IsLoopback(host string) bool {
	h := strings.Trim(strings.ToLower(host), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Describe is an error as a person may read it: the server's answer or the
// reason, with control characters gone, shortened, and the password never in it.
func Describe(err error, c *Settings) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrNotPublic) {
		return ErrNotPublic.Error() // the address it resolved to is not told
	}
	msg := err.Error()
	if c != nil && c.Password != "" {
		msg = strings.ReplaceAll(msg, c.Password, "***")
	}
	msg = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, msg)
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// errUnheard is the end of a delivery whose message was handed over in full and
// whose answer was not heard: nobody can say whether it was accepted.
type errUnheard struct{ err error }

func (e errUnheard) Error() string {
	return "the server did not say whether it accepted the message: " + e.err.Error()
}
func (e errUnheard) Unwrap() error { return e.err }

// errClaim is a message kept back because its owner could not claim it (SetClaim).
type errClaim struct{ err error }

func (e errClaim) Error() string { return e.err.Error() }
func (e errClaim) Unwrap() error { return e.err }

// accepted reads the end of a message handed over in full: nil when the server
// took it, its refusal when it answered with one, else errUnheard.
func accepted(err error) error {
	var answer *textproto.Error
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &answer):
		return errUnheard{err}
	case answer.Code/100 == 2: // success by another number than 250
		return nil
	}
	return err
}

// send makes one delivery over a connection of its own. claim, when set, is
// called once the server is ready for the message and before any of it is sent; an
// error of it ends the delivery. nil means the server accepted the message, and
// errUnheard that it may have; after any other error it certainly did not. When
// ctx ends the conversation is broken off, but once the message is being handed
// over its answer is waited for stopGrace longer.
func (s *Service) send(ctx context.Context, c Settings, m Message, claim func() error) error {
	if c.Host == "" || c.From == "" {
		return errors.New("mail is not configured")
	}
	if c.Security == None && !IsLoopback(c.Host) {
		return ErrInsecure
	}
	to, err := address(m.To)
	if err != nil {
		return errMessage{&textproto.Error{Code: 501, Msg: "bad recipient"}}
	}
	from, err := address(c.From)
	if err != nil {
		return fmt.Errorf("bad sender: %w", err)
	}
	body, err := s.build(c, to, m)
	if err != nil {
		return err
	}
	port := c.Port
	if port == 0 {
		port = map[string]int{StartTLS: 587, TLS: 465, None: 25}[c.Security]
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(port))
	var d net.Dialer
	d.Timeout = 10 * time.Second
	d.Control = c.Control
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	raw := conn // deadlines are the connection's own, whatever TLS is put over it
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(30 * time.Second)
	}
	raw.SetDeadline(deadline)
	var hmu sync.Mutex
	handing := false
	stop := context.AfterFunc(ctx, func() {
		hmu.Lock()
		defer hmu.Unlock()
		until := time.Now()
		if handing {
			if until = until.Add(stopGrace); until.After(deadline) {
				return
			}
		}
		raw.SetDeadline(until)
	})
	defer stop()
	if c.Security == None {
		// The name may resolve elsewhere than loopback: the peer decides.
		if ta, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || !ta.IP.IsLoopback() {
			return ErrInsecure
		}
	}
	tlsCfg := &tls.Config{ServerName: strings.Trim(c.Host, "[]"), MinVersion: tls.VersionTLS12, RootCAs: s.rootCAs()}
	secure := false
	if c.Security == TLS {
		tc := tls.Client(conn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return err
		}
		conn, secure = tc, true
	}
	cl, err := smtp.NewClient(conn, tlsCfg.ServerName)
	if err != nil {
		return err
	}
	defer cl.Close()
	hello := s.opt.Hello
	if hello == "" {
		hello = "localhost"
	}
	if err := cl.Hello(hello); err != nil {
		return err
	}
	if c.Security == StartTLS {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return errors.New("the server does not offer STARTTLS")
		}
		if err := cl.StartTLS(tlsCfg); err != nil {
			return err
		}
		secure = true
	}
	if c.Username != "" {
		if err := cl.Auth(plainAuth{c.Username, c.Password, secure || c.Security == None}); err != nil {
			return err
		}
	}
	if err := cl.Mail(from); err != nil {
		return err
	}
	if err := cl.Rcpt(to); err != nil {
		return errMessage{err}
	}
	w, err := cl.Data()
	if err != nil {
		return errMessage{err}
	}
	if claim != nil {
		if err := claim(); err != nil {
			return err
		}
	}
	hmu.Lock()
	err = ctx.Err()
	handing = err == nil
	hmu.Unlock()
	if err != nil {
		return err
	}
	if _, err := w.Write(body); err != nil {
		return err // without its end the server cannot have taken it
	}
	if err := accepted(w.Close()); err != nil {
		if errors.As(err, new(errUnheard)) {
			return err
		}
		return errMessage{err}
	}
	// It is accepted: how the goodbye goes changes nothing, and is not waited for long.
	stop()
	raw.SetDeadline(time.Now().Add(quitTimeout))
	_ = cl.Quit()
	return nil
}

// plainAuth is PLAIN, sent only inside TLS or to a loopback relay.
type plainAuth struct {
	user, pass string
	ok         bool
}

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	if !a.ok {
		return "", nil, errors.New("refusing to send the password without TLS")
	}
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
}

func (plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

// address checks a plain local@domain address (no name, no header injection).
func address(a string) (string, error) {
	if len(a) > 254 || strings.ContainsAny(a, "\r\n") {
		return "", errors.New("not an address")
	}
	p, err := netmail.ParseAddress(a)
	if err != nil || p.Address != a {
		return "", errors.New("not an address")
	}
	return a, nil
}

func header(v string) string {
	v = strings.NewReplacer("\r", " ", "\n", " ").Replace(v)
	return mime.QEncoding.Encode("utf-8", v)
}

func (s *Service) build(c Settings, to string, m Message) ([]byte, error) {
	var id [12]byte
	rand.Read(id[:])
	domain := "localhost"
	if i := strings.LastIndex(c.From, "@"); i >= 0 {
		domain = c.From[i+1:]
	}
	var b strings.Builder
	from := c.From
	name := c.FromName
	if m.FromName != "" {
		name = m.FromName
	}
	if name != "" {
		from = (&netmail.Address{Name: name, Address: c.From}).String()
	}
	hdr := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	hdr("From", from)
	hdr("To", to)
	if c.ReplyTo != "" {
		if r, err := address(c.ReplyTo); err == nil {
			hdr("Reply-To", r)
		}
	}
	hdr("Subject", header(m.Subject))
	hdr("Date", s.opt.Now().UTC().Format(time.RFC1123Z))
	hdr("Message-ID", "<"+hex.EncodeToString(id[:])+"@"+domain+">")
	hdr("MIME-Version", "1.0")
	hdr("Auto-Submitted", "auto-generated")
	if strings.HasPrefix(m.ListUnsubscribe, "https://") && !strings.ContainsAny(m.ListUnsubscribe, "<> \r\n") {
		hdr("List-Unsubscribe", "<"+m.ListUnsubscribe+">")
		hdr("List-Unsubscribe-Post", "List-Unsubscribe=One-Click")
	}
	boundary := "pb" + hex.EncodeToString(id[:])
	hdr("Content-Type", "multipart/alternative; boundary="+boundary)
	b.WriteString("\r\n")
	part := func(ctype, body string) {
		b.WriteString("--" + boundary + "\r\nContent-Type: " + ctype + "; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		w := quotedprintable.NewWriter(&b)
		w.Write([]byte(strings.ReplaceAll(body, "\r\n", "\n")))
		w.Close()
		b.WriteString("\r\n")
	}
	part("text/plain", m.Text)
	// A message that names the logo carries it beside its HTML (multipart/related); one that does not, such as a
	// notice kept in the outbox from before, has the two parts alone.
	if strings.Contains(m.HTML, logoRef) {
		// It must not begin with the outer boundary (RFC 2046 5.1.1).
		related := "rel" + boundary
		b.WriteString("--" + boundary + "\r\nContent-Type: multipart/related; type=\"text/html\"; boundary=" + related + "\r\n\r\n")
		outer := boundary
		boundary = related
		part("text/html", m.HTML)
		b.WriteString("--" + related + "\r\nContent-Type: image/png\r\nContent-Transfer-Encoding: base64\r\nContent-ID: <" + logoID + ">\r\nContent-Disposition: inline; filename=\"petalbook.png\"\r\n\r\n")
		for enc := base64.StdEncoding.EncodeToString(logoPNG); enc != ""; {
			n := min(len(enc), 76)
			b.WriteString(enc[:n] + "\r\n")
			enc = enc[n:]
		}
		b.WriteString("--" + related + "--\r\n")
		boundary = outer
	} else {
		part("text/html", m.HTML)
	}
	b.WriteString("--" + boundary + "--\r\n")
	return []byte(b.String()), nil
}
