package push

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	corepush "petalbook.app/core/client/push"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

// retry is a row whose message did not reach every address.
type retry struct {
	// at is when to try again; zero while the tries are on their way.
	at      time.Time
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

// person is what a pass holds of one.
type person struct {
	id, lang string
	choice   store.PushChoice
	readers  []reader
}

// personOf reads what sending to a person needs: their choice and, of the addresses whose
// service is configured, those whose sign-in still holds.
func (s *Service) personOf(ctx context.Context, userID string, targets []store.PushTarget) (*person, error) {
	out := &person{id: userID}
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

// Pass does everything that is due now.
func (s *Service) Pass(ctx context.Context) error {
	now := s.clock.Now().Round(0)
	q := s.cfg.Store.Q()
	rows, err := store.DuePushes(ctx, q, now, batchRows)
	if err != nil {
		return err
	}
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
		if errors.Is(err, store.ErrNotFound) {
			s.forget(id)
			continue
		}
		if err != nil {
			return err
		}
		// A row with a time of its own is picked up by it.
		if r.At == 0 {
			rows = append(rows, *r)
		}
	}
	// One that cannot be done does not keep the others waiting.
	var failed error
	people := map[string]*person{}
	for _, r := range rows {
		p := people[r.UserID]
		if p == nil {
			targets, err := store.PushTargetsOf(ctx, q, r.UserID)
			if err == nil {
				p, err = s.personOf(ctx, r.UserID, targets)
			}
			if err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			people[r.UserID] = p
		}
		if err := s.row(ctx, p, r, now); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	if failed != nil {
		return failed
	}
	if err := s.tellRead(ctx); err != nil {
		return err
	}
	return s.walk(ctx, now)
}

func (s *Service) forget(id string) {
	s.mu.Lock()
	delete(s.retries, id)
	s.mu.Unlock()
}

// row claims one due row and hands its messages to the workers. A stop between the claim
// and the sending loses the push: rather none than two.
func (s *Service) row(ctx context.Context, p *person, r store.PushRow, now time.Time) error {
	q := s.cfg.Store.Q()
	if r.At != 0 {
		ok, err := store.ClaimPush(ctx, q, r.ID, r.At)
		if err != nil || !ok {
			return err
		}
		r.At = 0
	}
	s.mu.Lock()
	held := s.retries[r.ID]
	if held != nil {
		held.at = time.Time{}
	}
	s.mu.Unlock()
	f := &flight{row: r}
	if held != nil {
		f.only, f.attempt, f.phone, f.reached = held.targets, held.attempt, held.phone, held.reached
	}
	drop := func() error {
		s.forget(r.ID)
		if f.phone {
			return nil
		}
		return store.SetPushAt(ctx, q, r.ID, time.Time{})
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(r.Payload), &payload)
	group, ok := corepush.GroupOf(r.Kind)
	if !ok || r.Read || now.Sub(r.Created) > MaxAge || len(p.readers) == 0 || !p.choice.On(group) {
		return drop()
	}
	firing := payloadTime(payload, "at")
	if group == corepush.Reminders && !firing.IsZero() && now.Sub(firing) > LateReminder {
		return drop()
	}
	var jobs []*job
	for _, t := range p.readers {
		if f.only != nil && !f.only[t.ID] {
			continue
		}
		j, err := s.message(ctx, p, t, r, group, payload)
		if err != nil {
			return err
		}
		if j != nil {
			j.again = s.rowAgain(t, r)
			jobs = append(jobs, j)
		}
	}
	if len(jobs) == 0 {
		return drop()
	}
	// The limit of an hour is the person's; a reminder they set is neither counted nor held back.
	if group != corepush.Reminders && held == nil {
		if _, ok, first := s.perHour.Take(p.id, 1, PerHour); !ok {
			if first {
				for _, j := range jobs {
					more, err := s.more(ctx, p, j.to, now)
					if err != nil {
						return err
					}
					if more != nil {
						s.enqueue(more)
					}
				}
			}
			return drop()
		}
	}
	f.left = len(jobs)
	for _, j := range jobs {
		j.flight = f
		s.enqueue(j)
	}
	return nil
}

func scopedTo(t reader) string { return auth.ScopedTo(t.p) }

func payloadTime(payload map[string]any, key string) time.Time {
	v, _ := payload[key].(string)
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

// message is what one address is told of a row, or nil for nothing.
func (s *Service) message(ctx context.Context, p *person, t reader, r store.PushRow, group corepush.Group, payload map[string]any) (*job, error) {
	said, err := s.may(ctx, t.p, r.Notification, payload)
	if err != nil || said == sayNothing {
		return nil, err
	}
	// A phone that reminds by itself of a to-do it has seen is not told of it too.
	if group == corepush.Reminders && t.Kind != store.PushWeb && !t.AsOf.IsZero() {
		seen, err := s.phoneReminds(ctx, t.PushTarget, r, payload)
		if err != nil || seen {
			return nil, err
		}
	}
	c := corepush.Content{N: r.ID, Group: group, Sentence: corepush.Sentence(p.lang, group)}
	// details off names nothing, but for a to-do: it is the person's own words to themselves.
	if said == sayAll && (p.choice.Details() || group == corepush.Reminders) {
		if title, body, ok := corepush.Details(p.lang, r.Kind, payload); ok {
			c.Title, c.Body = title, body
		}
	}
	expires := r.Created.Add(MaxAge)
	if at := payloadTime(payload, "at"); group == corepush.Reminders && !at.IsZero() {
		expires = at.Add(LateReminder)
	}
	thread := "group:" + string(group)
	if space := spaceOf(r.Notification, payload); space != "" {
		thread = "space:" + space
	}
	collapse := r.ID
	switch r.Kind {
	case store.NotifyTodo:
		if id, _ := payload["todo"].(string); id != "" {
			collapse = "todo:" + id
		}
	case store.NotifySync, store.NotifyQuotaNear, store.NotifyQuotaOver, store.NotifyLinkReauth, store.NotifyPublishingFailed:
		collapse = r.Kind + ":" + r.Ref
	}
	return s.seal(ctx, t, c, collapse, thread, expires)
}

// more says that there is more than the hour's limit let through.
func (s *Service) more(ctx context.Context, p *person, t reader, now time.Time) (*job, error) {
	c := corepush.Content{Group: corepush.Results, Sentence: corepush.Sentence(p.lang, corepush.Results)}
	return s.seal(ctx, t, c, "more", "group:"+string(corepush.Results), now.Add(MaxAge))
}

// seal makes the message of one address: the content sealed for the device's key, and
// what its service needs beside it. An address whose keys cannot be opened (the server's
// key changed) is forgotten, and nil is returned: its device registers again.
func (s *Service) seal(ctx context.Context, t reader, c corepush.Content, collapse, thread string, expires time.Time) (*job, error) {
	pub, secretKey, err := s.openKeys(t.PushTarget)
	if err != nil {
		s.log.Warn("push: an address is forgotten, as its keys cannot be opened", "service", t.Kind)
		return nil, store.DeletePushTarget(ctx, s.cfg.Store.Q(), t.ID)
	}
	m := message{id: c.N, group: string(c.Group), sentence: c.Sentence, expires: expires,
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
	return &job{to: t, m: m, queued: s.clock.Now()}, nil
}
