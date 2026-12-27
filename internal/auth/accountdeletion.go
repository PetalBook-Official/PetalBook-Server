package auth

import (
	"context"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// The deletion of an account that waits for its day (docs/api.md, "Deleting your own account"). The API schedules the
// person's own and carries every one out; Apple's notice schedules the other kind (appleevents.go). What belongs to
// signing in is here: a sign-in cancels a deletion that is scheduled, and the messages about it go out by the site's
// sender.

// How long a deletion waits. Fixed by the product, not settings: deleting one's account is a right, not something to
// configure.
const (
	// AccountDeletionDays: one the person asked for (the owner's decision: a week to change one's mind).
	AccountDeletionDays = 7
	// AppleDeletionDays: one that follows when Apple says that the person ended their only way in (the owner's
	// decision: they did not ask it of this server and may not hear of it, so it waits longer).
	AppleDeletionDays = 30
)

func init() {
	// The person's own notices, with no link: security mail, by the site's sender and never held to an allowance
	// (the last one goes to an address that no account holds any more), kept across a restart.
	for _, k := range []string{mail.KindAccountDeletionScheduled, mail.KindAccountDeletionCanceled, mail.KindAccountDeletionBlocked, mail.KindAccountDeleted} {
		mailKinds[k] = mailClass{security: true, unheld: true, durable: true}
	}
}

// DeletionMail is a message about the deletion of a person's account.
type DeletionMail struct {
	Kind string
	// Cause is the deletion's (store.AccountDeletion.Cause): the words differ.
	Cause string
	// To, Name, Username and Lang are the person's (a deletion that is done no longer has them in the account).
	To, Name, Username, Lang string
	// At is when the account is (or was to be) deleted; Days the days of the wait; What the blocker.
	At   time.Time
	Days int
	What string
}

// DeletionMailOf is what a message to u about their deletion needs, or ok false when the account has no address
// that may be told (none, not verified by the person, or one the site cannot send to). When Apple is the cause, a
// hidden address of Apple's is none: Apple no longer forwards to it. Another address they hold is told then.
func (s *Service) DeletionMailOf(ctx context.Context, u store.User, cause string) (DeletionMail, bool) {
	if !s.MailEnabled() {
		return DeletionMail{}, false
	}
	to := ""
	if u.EmailVerified {
		to = u.Email
	}
	if cause == store.DeletionByApple && (to == "" || isAppleRelay(to)) {
		addrs, err := store.UserEmails(ctx, s.st.Q(), u.ID)
		if err != nil {
			return DeletionMail{}, false
		}
		to = ownAddress(addrs)
	}
	if to == "" || !s.mailable(ctx, to) {
		return DeletionMail{}, false
	}
	return DeletionMail{Cause: cause, To: to, Name: u.Name, Username: u.Username, Lang: s.mailLang(ctx, store.DefaultTenantID, &u, "")}, true
}

// MailDeletion queues a message about a deletion, by the site's sender; also runs in the transaction that keeps
// the message (see enqueueKeptWith), or on its own when the message cannot be queued (mail is off): what must
// stand with the message never waits for mail. A message that cannot be queued is logged, never an error of the
// deletion.
func (s *Service) MailDeletion(ctx context.Context, m DeletionMail, also func(q store.Q) error) error {
	if m.To != "" && s.MailEnabled() {
		err := s.sendMailWith(store.DefaultTenantID, m.Kind, m.Lang, m.To, mail.Vars{Name: m.Name, Username: m.Username, Due: m.At, Days: m.Days, What: m.What, Cause: m.Cause}, also)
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
// being carried out: signing in is how a deletion is canceled. The person is told by mail; of one they did not ask for
// also in their notifications, as mail may not have reached them. One write by the primary key at each sign-in; a
// failure is logged and never refuses the sign-in.
func (s *Service) cancelDeletionAtSignIn(ctx context.Context, userID string) {
	cause, canceled, err := store.CancelAccountDeletion(ctx, s.st.Q(), userID)
	if err != nil {
		s.log.Warn("could not cancel the deletion of an account at its sign-in", "user", userID, "error", err)
		return
	}
	if !canceled {
		return
	}
	if cause != "" {
		if err := store.NotifyUser(ctx, s.st.Q(), userID, store.NotifyDeletionCanceled, "", map[string]any{"cause": cause}, s.now()); err != nil {
			s.log.Warn("could not tell a person that the deletion of their account was canceled", "user", userID, "error", err)
		}
	}
	s.deletionCanceled(ctx, userID, userID, "signin", cause)
}

// deletionCanceled notes that the deletion of a person's account was canceled: by the sign-in of the person (actor),
// or by the server.
func (s *Service) deletionCanceled(ctx context.Context, actor, userID, by, cause string) {
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), userID)
	if err != nil {
		return
	}
	detail := map[string]any{"by": by}
	if cause != "" {
		detail["cause"] = cause
	}
	s.AuditIn(ctx, AuditEvent{Kind: "account_deletion_canceled", Actor: actor, User: userID, Username: u.Username, Tenant: store.DefaultTenantID,
		Detail: detail})
	m, ok := s.DeletionMailOf(ctx, *u, cause)
	if !ok && actor != "" {
		// Signed in with Apple again: a hidden address is forwarded again too.
		m, ok = s.DeletionMailOf(ctx, *u, "")
		m.Cause = cause
	}
	if ok {
		m.Kind = mail.KindAccountDeletionCanceled
		_ = s.MailDeletion(ctx, m, nil)
	}
}
