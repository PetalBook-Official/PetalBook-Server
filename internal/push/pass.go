package push

import (
	"context"
	"encoding/base64"
	"errors"
	"time"

	corepush "petalbook.app/core/client/push"

	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

// retry is a row whose message did not reach every address.
type retry struct {
	// at is when to try again; zero while the tries are on their way.
	at time.Time
	// targets are the addresses still to reach; nil for all.
	targets map[string]bool
	attempt int
	// phone says that a phone has the notice already, reached that any address has.
	phone, reached bool
}

// reader is one address of a person and who its sign-in stands for.
type reader struct {
	store.PushTarget
	p      *auth.Principal
	device clientinfo.Client
}

// person is what a pass or a delivery holds of one.
type person struct {
	id, lang string
	choice   store.PushChoice
	readers  []reader
	// read is when this was read.
	read time.Time
}

// personOf reads what sending to a person needs: their choice and, of the addresses whose
// service is configured, those whose sign-in still holds.
func (s *Service) personOf(ctx context.Context, userID string, targets []store.PushTarget) (*person, error) {
	out := &person{id: userID, read: s.clock.Now()}
	c, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		if !c.has(t.Kind) {
			continue
		}
		p, device, err := s.cfg.People.Unattended(ctx, userID, t.DeviceID, t.SessionID)
		if err != nil {
			return nil, err
		}
		if p != nil {
			out.readers = append(out.readers, reader{t, p, device})
		}
	}
	if len(out.readers) == 0 {
		return out, nil
	}
	if out.choice, err = store.GetPushChoice(ctx, s.cfg.Store.Q(), userID); err != nil {
		return nil, err
	}
	out.lang = out.readers[0].p.User.Lang
	if out.lang == "" {
		out.lang = s.cfg.People.DefaultLanguage(ctx, "")
	}
	return out, nil
}

// Pass does everything that is due now. What cannot be done is put off, and keeps nothing
// else waiting; the error says what it was.
func (s *Service) Pass(ctx context.Context) error {
	now := s.clock.Now().Round(0)
	failed := s.rows(ctx, now)
	s.tryLater(now)
	return errors.Join(failed, s.tellRead(ctx, now), s.walk(ctx, now))
}

// turn is what one pass remembers of the people it sends to.
type turn struct {
	now       time.Time
	people    map[string]*person
	failed    map[string]error
	reminders map[string]int
	// rested are those whose other reminders wait for the next turn.
	rested map[string]bool
}

func (s *Service) rows(ctx context.Context, now time.Time) error {
	q := s.cfg.Store.Q()
	rows, failed := store.DuePushes(ctx, q, now, batchRows)
	// Those that wait in memory for another try.
	have := map[string]bool{}
	for _, r := range rows {
		have[r.ID] = true
	}
	var again []string
	s.mu.Lock()
	for id, r := range s.retries {
		if !have[id] && !r.at.IsZero() && !r.at.After(now) {
			again = append(again, id)
		}
	}
	s.mu.Unlock()
	for _, id := range again {
		r, err := store.PushRowByID(ctx, q, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			s.forget(id)
		case err != nil:
			failed = errors.Join(failed, err)
			s.hold(id, now.Add(putOffFor))
		case r.At != 0:
			// A row with a time of its own is picked up by it.
			s.hold(id, time.UnixMilli(r.At))
		default:
			rows = append(rows, *r)
		}
	}
	t := &turn{now: now, people: map[string]*person{}, failed: map[string]error{}, reminders: map[string]int{}, rested: map[string]bool{}}
	for _, r := range rows {
		if err := s.row(ctx, t, r); err != nil {
			failed = errors.Join(failed, err, s.putOff(ctx, r, now.Add(putOffFor)))
		}
	}
	return failed
}

// person is personOf for all addresses of a person, read once in a pass.
func (s *Service) person(ctx context.Context, t *turn, userID string) (*person, error) {
	if p, err := t.people[userID], t.failed[userID]; p != nil || err != nil {
		return p, err
	}
	targets, err := store.PushTargetsOf(ctx, s.cfg.Store.Q(), userID)
	if err == nil {
		t.people[userID], err = s.personOf(ctx, userID, targets)
	}
	t.failed[userID] = err
	return t.people[userID], err
}

func (s *Service) forget(id string) {
	s.mu.Lock()
	delete(s.retries, id)
	s.mu.Unlock()
}

// hold has a row that waits in memory wait until then.
func (s *Service) hold(id string, at time.Time) {
	s.mu.Lock()
	if r := s.retries[id]; r != nil {
		r.at = at
	}
	s.mu.Unlock()
}

// putOff gives a row that was not claimed another time. Where even that cannot be written
// the row keeps its old one, which is due.
func (s *Service) putOff(ctx context.Context, r store.PushRow, at time.Time) error {
	s.hold(r.ID, at)
	if r.At == 0 {
		return nil
	}
	_, err := store.MovePush(ctx, s.cfg.Store.Q(), r.ID, r.At, at)
	return err
}

// row decides for one due row, claims it and hands its messages to the workers. All that is
// read is read before the claim, so an error leaves the row as it was. A stop between the
// claim and the sending loses the push: rather none than two.
func (s *Service) row(ctx context.Context, t *turn, r store.PushRow) error {
	q := s.cfg.Store.Q()
	s.mu.Lock()
	held := s.retries[r.ID]
	f := &flight{row: r}
	if held != nil {
		f.only, f.attempt, f.phone, f.reached = held.targets, held.attempt, held.phone, held.reached
	}
	s.mu.Unlock()
	drop := func() error {
		if !f.phone {
			if _, err := store.MovePush(ctx, q, r.ID, r.At, time.Time{}); err != nil {
				return err
			}
		}
		s.forget(r.ID)
		return nil
	}
	if spent(r, t.now) {
		return drop()
	}
	p, err := s.person(ctx, t, r.UserID)
	if err != nil {
		return err
	}
	group, _ := corepush.GroupOf(r.Kind)
	if len(p.readers) == 0 || !p.choice.On(group) {
		return drop()
	}
	if group == corepush.Reminders && t.reminders[r.UserID] >= remindersAtOnce {
		return s.rest(ctx, t, r)
	}
	a, err := s.about(ctx, r)
	if err != nil {
		return err
	}
	var jobs []*job
	for _, to := range p.readers {
		if f.only != nil && !f.only[to.ID] {
			continue
		}
		m, err := s.tell(ctx, p, to, a)
		if err != nil {
			return err
		}
		if m != nil {
			jobs = append(jobs, &job{to: to.PushTarget, make: s.rowAgain(r.ID), m: m, made: p.read, flight: f})
		}
	}
	if len(jobs) == 0 {
		return drop()
	}
	if r.At != 0 {
		ok, err := store.ClaimPush(ctx, q, r.ID, r.At)
		if err != nil {
			// It may have been claimed all the same: memory has it until the row can be read.
			s.mu.Lock()
			if held == nil {
				s.retries[r.ID] = &retry{}
			}
			s.mu.Unlock()
			return err
		}
		if !ok {
			return nil
		}
		r.At, f.row.At = 0, 0
	}
	// The limit of an hour is the person's. A reminder they set and what happens to their
	// account are neither counted nor held back.
	if group != corepush.Reminders && group != corepush.Account && f.attempt == 0 {
		if _, ok, first := s.perHour.Take(p.id, 1, PerHour); !ok {
			if first {
				for _, j := range jobs {
					s.enqueue(&job{to: j.to, make: s.moreUntil(t.now.Add(MaxAge))})
				}
			}
			if err := drop(); err != nil {
				s.log.Warn("push: could not write what became of a notice", "error", err)
			}
			return nil
		}
	}
	if group == corepush.Reminders {
		t.reminders[r.UserID]++
	}
	s.hold(r.ID, time.Time{})
	f.left = len(jobs)
	for _, j := range jobs {
		s.enqueue(j)
	}
	return nil
}

// rest has the reminders of a person who got enough of them in this pass wait: all that are
// due, with one statement.
func (s *Service) rest(ctx context.Context, t *turn, r store.PushRow) error {
	at := t.now.Add(restWait)
	s.hold(r.ID, at)
	if r.At == 0 || t.rested[r.UserID] {
		return nil
	}
	if err := store.PutOffReminders(ctx, s.cfg.Store.Q(), r.UserID, t.now, at); err != nil {
		return err
	}
	t.rested[r.UserID] = true
	return nil
}

// spent says that nobody is told of the row any more: it is of no kind that is pushed, was
// read, or is too old.
func spent(r store.PushRow, now time.Time) bool {
	group, ok := corepush.GroupOf(r.Kind)
	if !ok || r.Read || now.Sub(r.Created) > MaxAge {
		return true
	}
	firing := payloadTime(payloadOf(r.Notification), "at")
	return group == corepush.Reminders && !firing.IsZero() && now.Sub(firing) > LateReminder
}

func payloadTime(payload map[string]any, key string) time.Time {
	v, _ := payload[key].(string)
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

// rowAgain decides about a row that waited, as it is now.
func (s *Service) rowAgain(id string) maker {
	return func(ctx context.Context, p *person, t reader) (*message, error) {
		r, err := store.PushRowByID(ctx, s.cfg.Store.Q(), id)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		a, err := s.about(ctx, *r)
		if err != nil {
			return nil, err
		}
		return s.tell(ctx, p, t, a)
	}
}

// tell is what one address is told of a row now, or nil for nothing. It is the one place
// that decides it: when the row is due, and again when a message that waited leaves.
func (s *Service) tell(ctx context.Context, p *person, t reader, a *about) (*message, error) {
	r := a.row
	group, _ := corepush.GroupOf(r.Kind)
	if spent(r, s.clock.Now()) || !p.choice.On(group) {
		return nil, nil
	}
	said, err := s.may(ctx, t.p, a)
	if err != nil || said == sayNothing {
		return nil, err
	}
	// A phone that reminds by itself of a to-do it has seen is not told of it too.
	if group == corepush.Reminders && t.Kind != store.PushWeb && phoneReminds(t.PushTarget, a) {
		return nil, nil
	}
	c := corepush.Content{N: r.ID, Group: group, Sentence: corepush.Sentence(p.lang, group)}
	// details off names nothing, but for a to-do: it is the person's own words to themselves.
	if said == sayAll && (p.choice.Details() || group == corepush.Reminders) {
		if title, body, ok := corepush.Details(p.lang, r.Kind, a.payload); ok {
			c.Title, c.Body = title, body
		}
	}
	expires := r.Created.Add(MaxAge)
	if at := payloadTime(a.payload, "at"); group == corepush.Reminders && !at.IsZero() {
		expires = at.Add(LateReminder)
	}
	thread := "group:" + string(group)
	if a.space != "" {
		thread = "space:" + a.space
	}
	collapse := r.ID
	switch r.Kind {
	case store.NotifyTodo:
		if id, _ := a.payload["todo"].(string); id != "" {
			collapse = "todo:" + id
		}
	case store.NotifySync, store.NotifyQuotaNear, store.NotifyQuotaOver, store.NotifyLinkReauth, store.NotifyPublishingFailed:
		collapse = r.Kind + ":" + r.Ref
	}
	return s.seal(ctx, t, c, collapse, thread, expires)
}

// moreUntil says that there is more than the hour's limit let through, to who still wants
// any of what it holds back.
func (s *Service) moreUntil(until time.Time) maker {
	return func(ctx context.Context, p *person, t reader) (*message, error) {
		if s.clock.Now().After(until) || !p.choice.On(corepush.Shares) && !p.choice.On(corepush.Results) {
			return nil, nil
		}
		return s.more(ctx, p, t, until)
	}
}

func (s *Service) more(ctx context.Context, p *person, t reader, until time.Time) (*message, error) {
	c := corepush.Content{Group: corepush.Results, Sentence: corepush.Sentence(p.lang, corepush.Results)}
	return s.seal(ctx, t, c, "more", "group:"+string(corepush.Results), until)
}

// urgent is the live urgent announcement with the id, or nil when it is none any more, or
// (old) was sent too long ago.
func (s *Service) urgent(ctx context.Context, id string) (item *announce.Item, old bool, err error) {
	s.mu.Lock()
	items := s.items
	s.mu.Unlock()
	if items == nil {
		return nil, false, nil
	}
	l, err := items(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, it := range l {
		if it.ID == id && it.Kind == store.AnnouncementUrgent {
			if s.clock.Now().Sub(it.Published) > MaxAge {
				return nil, true, nil
			}
			return it, false, nil
		}
	}
	return nil, false, nil
}

// announcement decides what an address is told of an announcement, as both are now.
func (s *Service) announcement(id string) maker {
	return func(ctx context.Context, p *person, t reader) (*message, error) {
		if !p.choice.On(corepush.Announcements) {
			return nil, nil
		}
		item, old, err := s.urgent(ctx, id)
		if old {
			s.miss(id, queueOf(t.PushTarget), 1)
		}
		if item == nil || err != nil {
			return nil, err
		}
		now := s.clock.Now()
		who := announce.Person{ID: p.id, Created: t.p.User.Created, Only: auth.ScopedTo(t.p), Members: map[string]announce.Membership{},
			Lang: p.lang, Device: announce.DeviceOf(t.device)}
		for tenant, m := range t.p.Access.Members {
			who.Members[tenant] = announce.Membership{Active: m.State == authz.MemberActive && !s.cfg.Store.TenantDisabled(tenant), Admin: m.Administers(), Joined: m.Joined}
		}
		who.OrgAdmin = announce.AdministersOne(who.Members, who.Only)
		if !announce.Applies(item, who, now) || !item.Conditions.Meet(who) {
			return nil, nil
		}
		due, err := s.cfg.People.TermsDue(ctx, p.id, auth.ScopedTo(t.p))
		if err != nil {
			return nil, err
		}
		n := "announcement:" + item.ID
		c := corepush.Content{N: n, Group: corepush.Announcements, Sentence: corepush.Sentence(p.lang, corepush.Announcements)}
		if due == nil && p.choice.Details() {
			c.Title = item.Titles[announce.Choose(item.Titles, p.lang, item.Lang)]
		}
		return s.seal(ctx, t, c, n, "group:"+string(corepush.Announcements), item.Published.Add(MaxAge))
	}
}

// seal makes the message of one address: the content sealed for the device's key, and
// what its service needs beside it. An address whose keys cannot be opened (the server's
// key changed) is forgotten, and nil is returned: its device registers again.
func (s *Service) seal(ctx context.Context, t reader, c corepush.Content, collapse, thread string, expires time.Time) (*message, error) {
	pub, secretKey, err := s.openKeys(t.PushTarget)
	if err != nil {
		s.log.Warn("push: an address is forgotten, as its keys cannot be opened", "service", t.Kind)
		return nil, store.DeletePushTarget(ctx, s.cfg.Store.Q(), t.ID)
	}
	m := &message{id: c.N, group: string(c.Group), sentence: c.Sentence, expires: expires,
		collapse: tag(secretKey, collapse), thread: tag(secretKey, thread)}
	plain := c
	if t.Kind == store.PushWeb {
		plain.Replaces = m.collapse
	} else {
		plain = corepush.Content{N: c.N, Title: c.Title, Body: c.Body}
	}
	// A phone is sent details only when there are some, and never under "more".
	if t.Kind == store.PushWeb || c.N != "" && c.Title != "" {
		b, err := plain.Encode()
		if err != nil {
			return nil, err
		}
		sealed, err := corepush.Seal(pub, secretKey, b)
		if err != nil {
			return nil, err
		}
		if t.Kind == store.PushWeb {
			m.body = sealed
		} else {
			m.details = base64.RawURLEncoding.EncodeToString(sealed)
		}
	}
	return m, nil
}
