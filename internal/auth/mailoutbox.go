package auth

import (
	"context"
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
// it was delivered, given up or dropped (mail.Service.SetEnded). At a start the
// rows less than mailKeep old are queued again; older ones are deleted.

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
	if !mailKinds[kind].durable {
		return s.mail.EnqueueVia(route, sender, securityMail(kind), msg)
	}
	msg.ID = s.newID()
	row := store.MailOutboxRow{ID: msg.ID, Kind: kind, Route: route, Owner: sender, Security: securityMail(kind),
		To: msg.To, Subject: msg.Subject, Text: msg.Text, HTML: msg.HTML, FromName: msg.FromName, Queued: s.now()}
	return s.mail.EnqueueDurable(route, sender, row.Security, msg, func() error {
		return store.InsertMailOutbox(context.Background(), s.st.Q(), row)
	})
}

// mailEnded removes the row of a notice the queue is finished with.
func (s *Service) mailEnded(id string) {
	if err := store.DeleteMailOutbox(context.Background(), s.st.Q(), id); err != nil {
		// It would be sent again at the next start, if that is within a day.
		s.log.Warn("could not delete a delivered notice from the mail outbox", "error", err)
	}
}

// restoreMail queues again, at a start and after the mail settings and the
// tenants' senders are in force, the notices that were not delivered when the
// server stopped. They are not charged to the tenant's day again (the charge was
// made when they were first queued), their attempts start over, and they go by
// the route they had. A notice whose sender is gone or whose mail is switched
// off is dropped as the live queue drops it, its row with it.
func (s *Service) restoreMail(ctx context.Context) error {
	q := s.st.Q()
	old, err := store.DeleteMailOutboxBefore(ctx, q, s.now().Add(-mailKeep))
	if err != nil {
		return err
	}
	rows, err := store.ListMailOutbox(ctx, q)
	if err != nil {
		return err
	}
	restored, dropped := 0, 0
	for _, r := range rows {
		m := mail.Message{ID: r.ID, To: r.To, Subject: r.Subject, Text: r.Text, HTML: r.HTML, FromName: r.FromName}
		// A kind that is not durable has no business in the table.
		if !mailKinds[r.Kind].durable || s.mail.EnqueueVia(r.Route, r.Owner, r.Security, m) != nil {
			if err := store.DeleteMailOutbox(ctx, q, r.ID); err != nil {
				return err
			}
			dropped++
			continue
		}
		restored++
	}
	if old > 0 {
		s.log.Warn("did not send notices that were queued more than a day before the restart", "count", old)
	}
	if dropped > 0 {
		s.log.Warn("dropped notices that could not be queued again after the restart (no sender, or mail is off)", "count", dropped)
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
