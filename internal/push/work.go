package push

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"net/url"
	"slices"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// job is one message on its way to one address.
type job struct {
	to store.PushTarget
	// make decides what the address is told and makes the message; m is what it made, nil
	// before, and made when.
	make maker
	m    *message
	made time.Time
	// flight is the row the message is of; nil for one of no row, which waits in
	// Service.later until at when it has to be tried again.
	flight  *flight
	attempt int
	at      time.Time
}

// maker decides what an address is told now, by what the person may see and has chosen now;
// nil for nothing.
type maker func(ctx context.Context, p *person, t reader) (*message, error)

// flight follows the messages of one row until all of them are answered.
type flight struct {
	row store.PushRow
	// only, when set, are the addresses still to reach.
	only    map[string]bool
	attempt int
	phone   bool
	reached bool

	left   int
	failed map[string]bool
	after  time.Duration
}

// tag is what c and t of a message are: the first 8 bytes of the HMAC of the text with the
// device's secret, so that a service cannot tell that two people were told of one thing.
func tag(secretKey []byte, text string) string {
	h := hmac.New(sha256.New, secretKey)
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// queueOf names the queue of an address: one for each host that is called, so that one that
// hangs holds up no other. The names below Microsoft's are one service.
func queueOf(t store.PushTarget) string {
	if t.Kind != store.PushWeb {
		return t.Kind
	}
	if u, err := url.Parse(t.Address); err == nil && webHosts[u.Host] {
		return u.Host
	}
	return webSuffix
}

func queueNames() []string {
	return append(slices.Collect(maps.Keys(webHosts)), webSuffix, store.PushAPNs, store.PushAPNsSandbox, store.PushFCM)
}

// enqueue hands a message to the workers of its service. A queue that is full is a service
// that is far behind: the message waits with the retries instead, and nobody else waits.
func (s *Service) enqueue(j *job) {
	s.inflight.Add(1)
	select {
	case s.queues[queueOf(j.to)] <- j:
	default:
		s.done(context.Background(), j, result{outcome: later, reason: "queue"})
		s.inflight.Done()
	}
}

// filling says whether a queue is half full: then what goes to many waits, so that the
// notices of single people still find room.
func (s *Service) filling(name string) bool {
	q := s.queues[name]
	return len(q) > cap(q)/2
}

// host is how a service answered lately.
type host struct {
	mu sync.Mutex
	// failing is since when it only fails; zero when it answered.
	failing time.Time
	// one is held by who asks it while it is down.
	one sync.Mutex
}

func (h *host) down(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.failing.IsZero() && now.Sub(h.failing) >= downAfter
}

// turn waits until the caller may ask, and returns what to call after it did.
func (h *host) turn(now func() time.Time) func() {
	if !h.down(now()) {
		return func() {}
	}
	h.one.Lock()
	if !h.down(now()) {
		h.one.Unlock()
		return func() {}
	}
	return h.one.Unlock
}

// answered notes an answer: none and an error of the service itself are failures.
func (h *host) answered(r result, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case r.status != 0 && r.status < 500:
		h.failing = time.Time{}
	case r.outcome == later && r.reason != "database" && h.failing.IsZero():
		h.failing = now
	}
}

func (s *Service) work(ctx context.Context, q chan *job, h *host) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-q:
			over := h.turn(s.clock.Now)
			s.deliver(ctx, j)
			over()
			s.inflight.Done()
		}
	}
}

// deliver sends one message, if its address is still there: a sign-out or a removal stops
// also what waits. One that waited, or whose device gave other keys or saw other to-dos
// meanwhile, is decided and made again.
func (s *Service) deliver(ctx context.Context, j *job) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	q := s.cfg.Store.Q()
	t, err := store.GetPushTarget(ctx, q, j.to.ID)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && (t.UserID != j.to.UserID || t.DeviceID != j.to.DeviceID || t.SessionID != j.to.SessionID):
		s.done(ctx, j, result{outcome: refused, reason: "removed"})
		return
	case err != nil:
		s.done(ctx, j, result{outcome: later, reason: "database"})
		return
	}
	if j.m == nil || t.Keys != j.to.Keys || !t.AsOf.Equal(j.to.AsOf) || !t.Until.Equal(j.to.Until) || s.clock.Now().Sub(j.made) > freshFor {
		if err := s.decide(ctx, j, *t); err != nil {
			s.done(ctx, j, result{outcome: later, reason: "database"})
			return
		}
		if j.m == nil {
			s.done(ctx, j, result{outcome: refused, reason: "nothing"})
			return
		}
	}
	r := s.send(ctx, j.to, *j.m)
	s.hosts[queueOf(j.to)].answered(r, s.clock.Now())
	if r.outcome == gone {
		if err := store.DeletePushTarget(ctx, q, j.to.ID); err != nil {
			s.log.Warn("push: could not forget a dead address", "error", err)
		}
	}
	if r.outcome == refused || r.outcome == later {
		s.log.Warn("push: a message was not taken", "service", j.to.Kind, "status", r.status, "reason", r.reason)
	}
	s.done(ctx, j, r)
}

// decide makes the message of j for its address as it is now; nil when its person is told
// nothing.
func (s *Service) decide(ctx context.Context, j *job, t store.PushTarget) error {
	p, err := s.personOf(ctx, t.UserID, []store.PushTarget{t})
	if err != nil {
		return err
	}
	j.to, j.m, j.made = t, nil, p.read
	if len(p.readers) > 0 {
		j.m, err = j.make(ctx, p, p.readers[0])
	}
	return err
}

// send sends one message with the keys configured now.
func (s *Service) send(ctx context.Context, t store.PushTarget, m message) result {
	c, err := s.config(ctx)
	if err != nil {
		return result{outcome: later, reason: "database"}
	}
	switch {
	case !c.has(t.Kind):
		return result{outcome: refused, reason: "not_configured"}
	case t.Kind == store.PushAPNs:
		return s.sender.sendAPNs(ctx, c.apns, false, t.Address, m, s.log)
	case t.Kind == store.PushAPNsSandbox:
		return s.sender.sendAPNs(ctx, c.sandbox, true, t.Address, m, s.log)
	case t.Kind == store.PushFCM:
		return s.sender.sendFCM(ctx, c.fcm, t.Address, m)
	}
	return s.sender.sendWeb(ctx, c.web, t.Address, m)
}

// done takes the answer to one message; with the last of a row it says what becomes of it.
func (s *Service) done(ctx context.Context, j *job, r result) {
	f := j.flight
	if f == nil {
		if r.outcome == later {
			s.keep(j, r.after)
		}
		return
	}
	s.mu.Lock()
	switch r.outcome {
	case sent:
		f.reached = true
		if j.to.Kind != store.PushWeb {
			f.phone = true
		}
	case later:
		if f.failed == nil {
			f.failed = map[string]bool{}
		}
		f.failed[j.to.ID] = true
		f.after = max(f.after, r.after)
	}
	f.left--
	if f.left > 0 {
		s.mu.Unlock()
		return
	}
	var at time.Time
	if len(f.failed) > 0 {
		wait := waitOf(f.attempt, f.after)
		if t := s.clock.Now().Add(wait); t.Before(f.row.Created.Add(MaxAge)) {
			at = t
		}
	}
	if at.IsZero() {
		delete(s.retries, f.row.ID)
	} else {
		s.retries[f.row.ID] = &retry{at: at, targets: f.failed, attempt: f.attempt + 1, phone: f.phone, reached: f.reached}
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	q := s.cfg.Store.Q()
	var err error
	switch {
	case !at.IsZero() && !f.reached:
		// Nobody has it: the row keeps the time, so that a restart does not lose it.
		_, err = store.MovePush(ctx, q, f.row.ID, 0, at)
	case at.IsZero() && !f.phone:
		_, err = store.MovePush(ctx, q, f.row.ID, 0, time.Time{})
	}
	if err != nil {
		s.log.Warn("push: could not write what became of a notice", "error", err)
	}
	if !at.IsZero() {
		s.Wake(at)
	}
}

func waitOf(attempt int, after time.Duration) time.Duration {
	return max(retryWaits[min(attempt, len(retryWaits)-1)], after)
}

// keep has a message of no row wait in memory for another try. It is made again then, and
// its maker ends it when it is too old.
func (s *Service) keep(j *job, after time.Duration) {
	j.m, j.at = nil, s.clock.Now().Add(waitOf(j.attempt, after))
	j.attempt++
	s.mu.Lock()
	full := len(s.later) >= maxKeys
	if !full {
		s.later = append(s.later, j)
	}
	s.mu.Unlock()
	if full {
		s.log.Error("push: too much waits for another try; a message is given up", "service", j.to.Kind)
		return
	}
	s.Wake(j.at)
}

// tryLater hands on what waited in memory long enough.
func (s *Service) tryLater(now time.Time) {
	var due []*job
	s.mu.Lock()
	s.later = slices.DeleteFunc(s.later, func(j *job) bool {
		if j.at.After(now) {
			return false
		}
		due = append(due, j)
		return true
	})
	s.mu.Unlock()
	for _, j := range due {
		s.enqueue(j)
	}
}

// tellRead tells the phones of those who read notices meanwhile to take them away. Who
// cannot be read is asked again in a while, and holds up nobody else.
func (s *Service) tellRead(ctx context.Context, now time.Time) (failed error) {
	var who []string
	s.mu.Lock()
	for user, at := range s.readBy {
		if !at.After(now) {
			who = append(who, user)
			delete(s.readBy, user)
		}
	}
	s.mu.Unlock()
	for _, user := range who {
		if err := s.tellReadOf(ctx, user, now); err != nil {
			failed = errors.Join(failed, err)
			s.mu.Lock()
			if _, again := s.readBy[user]; !again {
				s.readBy[user] = now.Add(putOffFor)
			}
			s.mu.Unlock()
		}
	}
	return failed
}

func (s *Service) tellReadOf(ctx context.Context, user string, now time.Time) error {
	q := s.cfg.Store.Q()
	rows, err := store.ReadPushed(ctx, q, user, 100)
	if err != nil || len(rows) == 0 {
		return err
	}
	targets, err := store.PushTargetsOf(ctx, q, user)
	if err != nil {
		return err
	}
	p, err := s.personOf(ctx, user, targets)
	if err != nil {
		return err
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	var phones []reader
	limited := false
	for _, t := range p.readers {
		if t.Kind == store.PushWeb {
			continue
		}
		if _, ok, _ := s.reads.Take(t.ID, 1, ReadsPerHour); !ok {
			limited = true
			continue
		}
		phones = append(phones, t)
	}
	for _, t := range phones {
		s.enqueue(&job{to: t.PushTarget, make: s.readUntil(ids, now.Add(MaxAge)), m: &message{read: ids}, made: p.read})
	}
	// Rows stay for a phone that was told too often: the next reading tells it.
	if limited {
		return nil
	}
	// Told, and only then written: to be told twice does nothing.
	return store.Atomically(ctx, q, func(q store.Q) error {
		for _, id := range ids {
			if _, err := store.MovePush(ctx, q, id, 0, time.Time{}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) readUntil(ids []string, until time.Time) maker {
	return func(context.Context, *person, reader) (*message, error) {
		if s.clock.Now().After(until) {
			return nil, nil
		}
		return &message{read: ids}, nil
	}
}

// walk hands a live urgent announcement to the next addresses, at most walkStep a second,
// but for those of a service whose queue fills (catchUp). There is no row for each person:
// who it is for is decided address by address, when the message leaves.
func (s *Service) walk(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	walks, walkAt := s.items != nil, s.walkAt
	s.mu.Unlock()
	if !walks {
		return nil
	}
	id, after, err := store.PushingAnnouncement(ctx, s.cfg.Store.Q())
	if errors.Is(err, store.ErrNotFound) {
		return s.catchUp(ctx, now, "")
	}
	if err != nil {
		return err
	}
	if !now.Before(walkAt) {
		s.mu.Lock()
		s.walkAt = now.Add(time.Second)
		s.mu.Unlock()
		err = s.step(ctx, id, after)
	}
	return errors.Join(err, s.catchUp(ctx, now, id))
}

func (s *Service) step(ctx context.Context, id, after string) error {
	q := s.cfg.Store.Q()
	item, old, err := s.urgent(ctx, id)
	if err != nil {
		return err
	}
	if old {
		// What is left is counted there.
		s.mu.Lock()
		for name := range s.queues {
			if _, ok := s.behind[behind{id, name}]; !ok {
				s.behind[behind{id, name}] = after
			}
		}
		s.mu.Unlock()
	}
	targets, err := store.PushTargetsAfter(ctx, q, after, walkStep)
	if err != nil {
		return err
	}
	if item == nil || len(targets) == 0 {
		_, err := store.AdvanceAnnouncementPush(ctx, q, id, after, "", true)
		return err
	}
	// Claimed before it is sent: rather none than two.
	ok, err := store.AdvanceAnnouncementPush(ctx, q, id, after, targets[len(targets)-1].ID, len(targets) < walkStep)
	if err != nil || !ok {
		return err
	}
	skip := map[string]bool{}
	s.mu.Lock()
	for name := range s.queues {
		b := behind{id, name}
		_, skip[name] = s.behind[b]
		if !skip[name] && s.filling(name) {
			skip[name], s.behind[b] = true, after
			s.log.Warn("push: a service is far behind; it gets an announcement when it has room", "queue", name, "announcement", id)
		}
	}
	s.mu.Unlock()
	for _, t := range targets {
		if !skip[queueOf(t)] {
			s.enqueue(&job{to: t, make: s.announcement(id)})
		}
	}
	return nil
}

// catchUp walks on for the services that are behind and have room again. walking is the
// announcement whose walk is not over: it leaves out who is noted here until its end. What
// is behind when the announcement is too old is counted and given up.
func (s *Service) catchUp(ctx context.Context, now time.Time, walking string) (failed error) {
	s.mu.Lock()
	places := maps.Clone(s.behind)
	if now.Before(s.behindAt) {
		places = nil
	}
	s.mu.Unlock()
	if len(places) == 0 {
		return nil
	}
	wait := behindWait
	for b, after := range places {
		item, old, err := s.urgent(ctx, b.announcement)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if item != nil && s.filling(b.queue) {
			continue
		}
		var targets []store.PushTarget
		if item != nil || old {
			if targets, err = store.PushTargetsAfter(ctx, s.cfg.Store.Q(), after, walkStep); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
		}
		wait = time.Second
		s.mu.Lock()
		if len(targets) > 0 {
			s.behind[b] = targets[len(targets)-1].ID
		}
		if len(targets) < walkStep && b.announcement != walking {
			delete(s.behind, b)
		}
		s.mu.Unlock()
		missed := 0
		for _, t := range targets {
			switch {
			case queueOf(t) != b.queue:
			case old:
				missed++
			default:
				s.enqueue(&job{to: t, make: s.announcement(b.announcement)})
			}
		}
		s.miss(b.announcement, b.queue, missed)
	}
	s.mu.Lock()
	s.behindAt = now.Add(wait)
	s.mu.Unlock()
	return failed
}

// miss counts the addresses that an announcement did not reach before it was too old.
func (s *Service) miss(id, queue string, n int) {
	if n > 0 {
		s.missed.Add(int64(n))
		s.log.Warn("push: an announcement is too old and is given up for some addresses", "queue", queue, "announcement", id, "addresses", n)
	}
}
