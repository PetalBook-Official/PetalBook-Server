package auth

import (
	"context"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// A person's deletion of their own account (docs/api.md, "Deleting your own account"). The API schedules it and
// carries it out; what belongs to signing in is here: a sign-in cancels a deletion that is scheduled, and the
// messages about it go out by the site's sender.

func init() {
	// The person's own notices, with no link: security mail, by the site's sender and never held to an allowance
	// (the last one goes to an address that no account holds any more), kept across a restart.
	for _, k := range []string{mail.KindAccountDeletionScheduled, mail.KindAccountDeletionCancelled, mail.KindAccountDeletionBlocked, mail.KindAccountDeleted} {
		mailKinds[k] = mailClass{security: true, unheld: true, durable: true}
	}
}

// DeletionMail is a message about a person's deletion of their account.
type DeletionMail struct {
	Kind string
	// To, Name, Username and Lang are the person's (a deletion that is done no longer has them in the account).
	To, Name, Username, Lang string
	// At is when the account is (or was to be) deleted; Days the days of the wait; What the blocker.
	At   time.Time
	Days int
	What string
}

// DeletionMailOf is what a message to u about their deletion needs, or ok false when the account has no address
// that may be told (none, not verified by the person, or one the site cannot send to).
func (s *Service) DeletionMailOf(ctx context.Context, u store.User) (DeletionMail, bool) {
	if !s.MailEnabled() || u.Email == "" || !u.EmailVerified || !s.mailable(ctx, u.Email) {
		return DeletionMail{}, false
	}
	return DeletionMail{To: u.Email, Name: u.Name, Username: u.Username, Lang: s.mailLang(ctx, store.DefaultTenantID, &u, "")}, true
}

// MailDeletion queues a message about a deletion, by the site's sender; also runs in the transaction that keeps
// the message (see enqueueKeptWith), or on its own when the message cannot be queued (mail is off): what must
// stand with the message never waits for mail. A message that cannot be queued is logged, never an error of the
// deletion.
func (s *Service) MailDeletion(ctx context.Context, m DeletionMail, also func(q store.Q) error) error {
	if m.To != "" && s.MailEnabled() {
		err := s.sendMailWith(store.DefaultTenantID, m.Kind, m.Lang, m.To, mail.Vars{Name: m.Name, Username: m.Username, At: m.At, Days: m.Days, What: m.What}, also)
		if err == nil {
			return nil
		}
		s.log.Warn("could not queue a message about the deletion of an account", "kind", m.Kind, "reason", err.Error())
	}
	if also == nil {
		return nil
	}
	return also(s.st.Q())
}

// cancelDeletionAtSignIn cancels the person's scheduled deletion of their account, if they have one and it is not
// being carried out: signing in is how a deletion is cancelled. The person is told by mail. One write by the
// primary key at each sign-in; a failure is logged and never refuses the sign-in.
func (s *Service) cancelDeletionAtSignIn(ctx context.Context, userID string) {
	cancelled, err := store.CancelAccountDeletion(ctx, s.st.Q(), userID)
	if err != nil {
		s.log.Warn("could not cancel the deletion of an account at its sign-in", "user", userID, "error", err)
		return
	}
	if !cancelled {
		return
	}
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), userID)
	if err != nil {
		return
	}
	s.AuditIn(ctx, AuditEvent{Kind: "account_deletion_cancelled", Actor: userID, User: userID, Username: u.Username, Tenant: store.DefaultTenantID,
		Detail: map[string]any{"by": "signin"}})
	if m, ok := s.DeletionMailOf(ctx, *u); ok {
		m.Kind = mail.KindAccountDeletionCancelled
		_ = s.MailDeletion(ctx, m, nil)
	}
}
