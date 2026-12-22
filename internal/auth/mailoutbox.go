package auth

import (
	"context"
	"net/url"
	"regexp"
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
// the rows less than mailKeep old are queued again; older ones are deleted.

// mailKeep is how long a notice that was not delivered is still sent after a restart.
const mailKeep = 24 * time.Hour

// enqueueKept queues a message by route, keeping it in the database too when its
// kind is durable. The order is the one that cannot send twice in normal
// operation: the queue accepts the message first (so the table holds only what
// the queue's bounds let in, and a message refused is never written), but holds
// it back from delivery until its row is written, so the deletion that follows a
// delivery can never come before the insert (an orphan row would be sent again
// at the next start). A crash after the insert resends it once, at the next
// start, since it was not delivered. A failed insert does not stop the send: the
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
	if !s.keepable(msg) {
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

// keepable says whether a message may be written to the database: every address
// in it is the site's sign-in page, plain (no query, no fragment). So a kind
// that is marked durable and later is given a token link by a caller is sent from
// memory only, as the token must never sit in the table.
func (s *Service) keepable(m mail.Message) bool {
	for _, text := range []string{m.Text, m.HTML} {
		for _, raw := range urlRE.FindAllString(text, -1) {
			// A sign-in page of the site or of one of its organisations' hosts.
			u, err := url.Parse(strings.TrimRight(raw, ".,;:)"))
			if err != nil || !keepableLink(u) || u.RawQuery != "" || u.Fragment != "" || !s.servesHost(u) {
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
		// It would be sent again at the next start, if that is within a day.
		s.log.Warn("could not delete a delivered notice from the mail outbox", "error", err)
	}
}

// RestoreMail queues again the notices that were not delivered when the server
// stopped. The serving process calls it once, after the mail settings and the
// tenants' senders are in force and before RunMail; nothing else may (the
// command line makes a service of its own with no public address, so with mail
// off, and must leave the rows of the running server alone). Rows older than
// mailKeep are deleted, with a warning. The others are queued again by the route
// they had, not charged to the tenant's day a second time, their attempts
// starting over. A row the queue does not take (mail is off, its sender is gone,
// the queue is full) is left as it is: it is queued at a later start if it is
// still less than a day old, and the hourly sweep deletes it when it is not.
func (s *Service) RestoreMail(ctx context.Context) error {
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
	restored, left := 0, 0
	for _, r := range rows {
		m := mail.Message{ID: r.ID, To: r.To, Subject: r.Subject, Text: r.Text, HTML: r.HTML, FromName: r.FromName, Unwanted: s.unwanted(r.Kind, r.To)}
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
	if left > 0 {
		s.log.Warn("left notices in the mail outbox that could not be queued (mail is off or their sender is gone); they go at a later start or are swept after a day", "count", left)
	}
	if restored > 0 {
		s.log.Info("queued again the notices that were not delivered before the restart", "count", restored)
	}
	// The notices of changed terms that were still going out go on from where they were.
	s.ResumeTermsNotices(ctx)
	return nil
}

// sweepMailOutbox deletes rows that no queue can hold any more: a row is
// deleted when its message ends, so one left over is from a delete that failed.
func (s *Service) sweepMailOutbox(ctx context.Context) {
	if _, err := store.DeleteMailOutboxBefore(ctx, s.st.Q(), s.now().Add(-mailKeep)); err != nil {
		s.log.Warn("could not delete old notices from the mail outbox", "error", err)
	}
}
