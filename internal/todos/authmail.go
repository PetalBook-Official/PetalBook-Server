package todos

import (
	"context"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// Mailer is what the scheduler asks of the server's mail: whether ordinary mail of an organisation should wait, the
// address its links are on, the language it writes in by default, and a message prepared for the outbox (see
// auth.Service.PrepareMail). The default tenant is the site's own.
type Mailer interface {
	Busy(ctx context.Context, tenant string) bool
	Base(tenant string) string
	Language(ctx context.Context, tenant string) string
	Prepare(ctx context.Context, tenant, lang, to string, v mail.Vars) (Prepared, error)
}

// Prepared is a message that waits for the transaction that writes its row.
type Prepared interface {
	// Row is the row to write to the outbox with the firing (nil: the message is not kept there).
	Row() *store.MailOutboxRow
	// Send queues it, once the row is committed.
	Send() error
	// Abandon gives back what it took, when it is not sent.
	Abandon()
}

// FromAuth is the Mailer of the accounts service.
func FromAuth(s *auth.Service) Mailer { return authMailer{s} }

type authMailer struct{ s *auth.Service }

func (a authMailer) Busy(ctx context.Context, tenant string) bool { return a.s.MailBusy(ctx, tenant) }
func (a authMailer) Base(tenant string) string                    { return a.s.BaseFor(tenant) }
func (a authMailer) Language(ctx context.Context, tenant string) string {
	return a.s.DefaultLanguage(ctx, tenant)
}
func (a authMailer) Prepare(ctx context.Context, tenant, lang, to string, v mail.Vars) (Prepared, error) {
	n, err := a.s.PrepareMail(ctx, tenant, mail.KindTodoReminder, lang, to, v)
	if err != nil {
		return nil, err
	}
	return n, nil
}
