package auth

import (
	"context"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// Notices that survive a restart. The queue of internal/mail is in memory, and
// stays so for every message that carries a link or a token: no token should sit
// readable in the database, and the person can ask again. A notice carries none
// and cannot be asked for again, so the kinds marked durable in mailKinds are
// also kept in the table mail_outbox while they wait. The row is written when
// the queue accepts the message, before it can be delivered, and is deleted when
// it was delivered, given up or dropped (mail.Service.SetEnded). At a start (RestoreMail)
// the rows less than mailKeep old are queued again; older ones are deleted, and so
// are those that were being handed to the mail server when it stopped
// (mailClaimed): they may have been accepted, and a notice is not told twice.

// mailKeep is how long a notice that was not delivered is still sent after a restart.
const mailKeep = store.MailOutboxKeep

// enqueueKept queues a message by route, keeping it in the database too when its
// kind is durable. The order is the one that cannot send twice in normal
// operation: the queue accepts the message first (so the table holds only what
// the queue's bounds let in, and a message refused is never written), but holds
// it back from delivery until its row is written, so the deletion that follows a
// delivery can never come before the insert (an orphan row would be sent again
// at the next start). A crash after the insert and before the hand-over sends it
// at the next start. A failed insert does not stop the send: the
// notice then goes without being kept, and the failure is logged by the queue.
func (s *Service) enqueueKept(route, sender, kind string, msg mail.Message) error {
	return s.enqueueKeptWith(route, sender, kind, msg, nil)
}

// enqueueKeptWith is enqueueKept with also: work that must stand or fall with the
// message's row, run in the same transaction that writes it (the notice of
// changed terms moves its place on there, so a restart never sends one twice
// nor skips one). An error from it refuses the message. A message that is not
// kept in the table runs it on its own, after the queue took the message.
func (s *Service) enqueueKeptWith(route, sender, kind string, msg mail.Message, also func(q store.Q) error) error {
	msg.Urgency = urgencyOf(kind)
	if msg.Unwanted == nil {
		msg.Unwanted = s.unwanted(kind, msg.To)
	}
	plain := func() error {
		if err := s.mail.EnqueueVia(route, sender, securityMail(kind), msg); err != nil {
			return err
		}
		if also != nil {
			return also(s.st.Q())
		}
		return nil
	}
	if !mailKinds[kind].durable {
		return plain()
	}
	if !s.keepable(kind, msg) {
		s.log.Warn("a notice of a durable kind carries a link other than the sign-in page; it is sent from memory only", "kind", kind)
		return plain()
	}
	msg.ID = s.newRowID()
	row := store.MailOutboxRow{ID: msg.ID, Kind: kind, Route: route, Owner: sender, Security: securityMail(kind),
		To: msg.To, Subject: msg.Subject, Text: msg.Text, HTML: msg.HTML, FromName: msg.FromName, Queued: s.now()}
	return s.mail.EnqueueDurable(route, sender, row.Security, msg, func() error {
		if also == nil {
			return store.InsertMailOutbox(context.Background(), s.st.Q(), row)
		}
		return s.st.Tx(context.Background(), func(q store.Q) error {
			if err := store.InsertMailOutbox(context.Background(), q, row); err != nil {
				return err
			}
			return also(q)
		})
	})
}

var urlRE = regexp.MustCompile(`https?://[^\s<>"']+`)

// keepable says whether a message of the kind may be written to the database:
// every address in it is one that keepableLink admits. So a kind
// that is marked durable and later is given a token link by a caller is sent from
// memory only, as the token must never sit in the table.
func (s *Service) keepable(kind string, m mail.Message) bool {
	// What a source of places wants to be named with is the same in every message.
	credit := append(urlRE.FindAllString(m.Credit, -1), urlRE.FindAllString(html.EscapeString(m.Credit), -1)...)
	for _, text := range []string{m.Text, m.HTML} {
		for _, raw := range urlRE.FindAllString(text, -1) {
			if slices.Contains(credit, raw) {
				continue
			}
			// Of the site or of one of its organisations' hosts.
			u, err := url.Parse(strings.TrimRight(raw, ".,;:)"))
			if err != nil || !keepableLink(kind, u) || !s.servesHost(u) {
				return false
			}
		}
	}
	return true
}

// servesHost says whether an address is on the site's own host or an
// organisation's (Config.ServesHost); the scheme must be the site's.
func (s *Service) servesHost(u *url.URL) bool {
	base, err := url.Parse(s.cfg.PublicURL)
	if err != nil || base.Host == "" {
		return false
	}
	if u.Scheme == base.Scheme && strings.EqualFold(u.Host, base.Host) {
		return true
	}
	return u.Scheme == base.Scheme && s.cfg.ServesHost != nil && s.cfg.ServesHost(u.Host)
}

// mailEnded removes the row of a notice the queue is finished with.
func (s *Service) mailEnded(id string) {
	if err := store.DeleteMailOutbox(context.Background(), s.st.Q(), id); err != nil {
		// Sent or handed over, its row says so and the next start does not send it; given
		// up, it is tried again then, if that is within a day.
		s.log.Warn("could not delete a delivered notice from the mail outbox", "error", err)
	}
}

// mailClaimed notes in the row of a notice that it is about to be handed to the
// mail server, or that the server did not take it (mail.Service.SetClaim).
// It waits for the database a moment only: a delivery holds a place of its lane.
func (s *Service) mailClaimed(id string, claimed bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return store.SetMailOutboxHanded(ctx, s.st.Q(), id, claimed)
}

// RestoreMail queues again the notices that were not delivered when the server
// stopped. The serving process calls it once, after the mail settings and the
// tenants' senders are in force and before RunMail; nothing else may (the
// command line makes a service of its own with no public address, so with mail
// off, and must leave the rows of the running server alone). Rows older than
// mailKeep are deleted, with a warning, and so are those that were being handed
// over when it stopped: nobody knows whether they were accepted. The others are queued again by the route
// they had, not charged to the tenant's day a second time, their attempts
// starting over. A row the queue does not take (mail is off, its sender is gone,
// the queue is full) is left as it is: it is queued at a later start if it is
// still less than a day old, and the hourly sweep deletes it when it is not.
//
// On a restored site that is still held (store.Held) only what was queued since the
// restore is taken up; ReleaseMail does the rest once an administrator let it go.
func (s *Service) RestoreMail(ctx context.Context) error {
	if h, held := s.st.Held(); held {
		return s.restoreMail(ctx, func(queued time.Time) bool { return !queued.Before(h.Since) })
	}
	if err := s.restoreMail(ctx, func(time.Time) bool { return true }); err != nil {
		return err
	}
	// The notices of changed terms that were still going out go on from where they were.
	s.ResumeTermsNotices(ctx)
	return nil
}

// ReleaseMail queues what came with a backup restored at since, when the hold has
// ended: what is older than a day is not sent, as at any start.
func (s *Service) ReleaseMail(ctx context.Context, since time.Time) error {
	if err := s.restoreMail(ctx, func(queued time.Time) bool { return queued.Before(since) }); err != nil {
		return err
	}
	s.ResumeTermsNotices(ctx)
	return nil
}

func (s *Service) restoreMail(ctx context.Context, mine func(queued time.Time) bool) error {
	q := s.st.Q()
	old, err := store.DeleteMailOutboxBefore(ctx, q, s.now().Add(-mailKeep))
	if err != nil {
		return err
	}
	if old > 0 {
		s.log.Warn("did not send notices that were queued more than a day before the restart", "count", old)
	}
	rows, err := store.ListMailOutbox(ctx, q)
	if err != nil {
		return err
	}
	restored, left, handed := 0, 0, 0
	for _, r := range rows {
		if !mine(r.Queued) {
			continue
		}
		if r.Handed {
			if err := store.DeleteMailOutbox(ctx, q, r.ID); err != nil {
				return err
			}
			handed++
			continue
		}
		m := mail.Message{ID: r.ID, To: r.To, Subject: r.Subject, Text: r.Text, HTML: r.HTML, FromName: r.FromName, Urgency: urgencyOf(r.Kind), Unwanted: s.unwanted(r.Kind, r.To)}
		// A kind that is not durable has no business in the table.
		if !mailKinds[r.Kind].durable {
			if err := store.DeleteMailOutbox(ctx, q, r.ID); err != nil {
				return err
			}
			continue
		}
		if s.mail.EnqueueVia(r.Route, r.Owner, r.Security, m) != nil {
			left++
			continue
		}
		restored++
	}
	if handed > 0 {
		s.log.Warn("did not send again notices that were being handed to the mail server when it stopped; they may have arrived", "count", handed)
	}
	if left > 0 {
		s.log.Warn("left notices in the mail outbox that could not be queued (mail is off or their sender is gone); they go at a later start or are swept after a day", "count", left)
	}
	if restored > 0 {
		s.log.Info("queued again the notices that were not delivered before the restart", "count", restored)
	}
	return nil
}

// sweepMailOutbox deletes rows that no queue can hold any more: a row is
// deleted when its message ends, so one left over is from a delete that failed.
func (s *Service) sweepMailOutbox(ctx context.Context) {
	if _, err := store.DeleteMailOutboxBefore(ctx, s.st.Q(), s.now().Add(-mailKeep)); err != nil {
		s.log.Warn("could not delete old notices from the mail outbox", "error", err)
	}
}
