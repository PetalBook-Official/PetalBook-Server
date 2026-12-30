package push

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	corepush "petalbook.app/core/client/push"

	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// job is one message on its way to one address.
type job struct {
	to     reader
	m      message
	queued time.Time
	// flight is the row the message is of; nil for what is not tried again.
	flight *flight
	// again asks once more whether the address may still be told.
	again func(context.Context) (bool, error)
}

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

// enqueue hands a message to the workers of its service. A queue that is full is a service
// that is far behind: the message waits with the retries instead, and nobody else waits.
func (s *Service) enqueue(j *job) {
	s.inflight.Add(1)
	select {
	case s.queues[service(j.to.Kind)] <- j:
	default:
		s.done(context.Background(), j, result{outcome: later, reason: "queue"})
		s.inflight.Done()
	}
}

func (s *Service) work(ctx context.Context, q chan *job) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-q:
			s.deliver(ctx, j)
			s.inflight.Done()
		}
	}
}

// deliver sends one message, if its address is still there: a sign-out or a removal stops
// also what waits.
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
	if j.again != nil && s.clock.Now().Sub(j.queued) > recheckAfter {
		ok, err := j.again(ctx)
		if err != nil {
			s.done(ctx, j, result{outcome: later, reason: "database"})
			return
		}
		if !ok {
			s.done(ctx, j, result{outcome: refused, reason: "removed"})
			return
		}
	}
	r := s.send(ctx, j.to.PushTarget, j.m)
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
		wait := max(retryWaits[min(f.attempt, len(retryWaits)-1)], f.after)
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
		err = store.SetPushAt(ctx, q, f.row.ID, at)
	case at.IsZero() && !f.phone:
		err = store.SetPushAt(ctx, q, f.row.ID, time.Time{})
	}
	if err != nil {
		s.log.Warn("push: could not write what became of a notice", "error", err)
	}
	if !at.IsZero() {
		s.Wake(at)
	}
}

// tellRead tells the phones of those who read notices meanwhile to take them away.
func (s *Service) tellRead(ctx context.Context) error {
	s.mu.Lock()
	who := s.readBy
	s.readBy = map[string]bool{}
	s.mu.Unlock()
	q := s.cfg.Store.Q()
	for user := range who {
		rows, err := store.ReadPushed(ctx, q, user, 100)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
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
		// Rows stay for a phone that was told too often: the next reading tells it.
		if !limited {
			for _, r := range rows {
				if err := store.SetPushAt(ctx, q, r.ID, time.Time{}); err != nil {
					return err
				}
			}
		}
		for _, t := range phones {
			s.enqueue(&job{to: t, m: message{read: ids}, queued: s.clock.Now()})
		}
	}
	return nil
}

// walk sends a live urgent announcement to the next addresses, at most walkStep a second.
// There is no row for each person: who it is for is decided address by address.
func (s *Service) walk(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	items, walkAt := s.items, s.walkAt
	s.mu.Unlock()
	if items == nil || now.Before(walkAt) {
		return nil
	}
	q := s.cfg.Store.Q()
	id, after, err := store.PushingAnnouncement(ctx, q)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	l, err := items(ctx)
	if err != nil {
		return err
	}
	var item *announce.Item
	for _, it := range l {
		if it.ID == id {
			item = it
		}
	}
	targets, err := store.PushTargetsAfter(ctx, q, after, walkStep)
	if err != nil {
		return err
	}
	if item == nil || item.Kind != store.AnnouncementUrgent || now.Sub(item.Published) > MaxAge || len(targets) == 0 {
		_, err := store.AdvanceAnnouncementPush(ctx, q, id, after, "", true)
		return err
	}
	// Claimed before it is sent: rather none than two.
	ok, err := store.AdvanceAnnouncementPush(ctx, q, id, after, targets[len(targets)-1].ID, len(targets) < walkStep)
	if err != nil || !ok {
		return err
	}
	s.mu.Lock()
	s.walkAt = now.Add(time.Second)
	s.mu.Unlock()
	people := map[string]*person{}
	byUser := map[string][]store.PushTarget{}
	for _, t := range targets {
		byUser[t.UserID] = append(byUser[t.UserID], t)
	}
	for user, mine := range byUser {
		p, err := s.personOf(ctx, user, mine)
		if err != nil {
			return err
		}
		people[user] = p
	}
	for _, p := range people {
		for _, t := range p.readers {
			j, err := s.announcement(ctx, p, t, item, now)
			if err != nil {
				return err
			}
			if j != nil {
				s.enqueue(j)
			}
		}
	}
	return nil
}

func (s *Service) announcement(ctx context.Context, p *person, t reader, item *announce.Item, now time.Time) (*job, error) {
	if !p.choice.On(corepush.Announcements) {
		return nil, nil
	}
	who := announce.Person{ID: p.id, Created: t.p.User.Created, Only: scopedTo(t), Members: map[string]announce.Membership{},
		Lang: p.lang, Device: announce.DeviceOf(t.device)}
	for tenant, m := range t.p.Access.Members {
		who.Members[tenant] = announce.Membership{Active: m.State == authz.MemberActive, Admin: m.Administers(), Joined: m.Joined}
	}
	who.OrgAdmin = announce.AdministersOne(who.Members, who.Only)
	if !announce.Applies(item, who, now) || !item.Conditions.Meet(who) {
		return nil, nil
	}
	n := "announcement:" + item.ID
	c := corepush.Content{N: n, Group: corepush.Announcements, Sentence: corepush.Sentence(p.lang, corepush.Announcements)}
	if p.choice.Details() {
		c.Title = item.Titles[announce.Choose(item.Titles, p.lang, item.Lang)]
	}
	j, err := s.seal(ctx, t, c, n, "group:"+string(corepush.Announcements), item.Published.Add(MaxAge))
	if j == nil || err != nil {
		return nil, err
	}
	j.again = func(ctx context.Context) (bool, error) {
		a, err := store.GetAnnouncement(ctx, s.cfg.Store.Q(), item.ID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return a.State == store.AnnouncementLive, nil
	}
	return j, nil
}

// rowAgain asks, for a message that waited, whether its row may still be told.
func (s *Service) rowAgain(t reader, row store.PushRow) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		r, err := store.PushRowByID(ctx, s.cfg.Store.Q(), row.ID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil || r.Read {
			return false, err
		}
		p, _, err := s.cfg.People.Unattended(ctx, t.UserID, t.DeviceID, t.SessionID)
		if err != nil || p == nil {
			return false, err
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(r.Payload), &payload)
		said, err := s.may(ctx, p, r.Notification, payload)
		return said != sayNothing, err
	}
}
