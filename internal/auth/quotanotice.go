package auth

import (
	"context"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// QuotaNotice mails the people a crossing of a limit was told to (kind is
// mail.KindQuotaNear or mail.KindQuotaOver): each who has a verified address,
// by the tenant's sender when it has one. The notification of the crossing is
// stored already, so a message that cannot be queued (mail is off, an address
// is missing or not verified) is skipped. The message has no link, so it is
// kept across a restart (mailKinds). The language is the person's own, else the default language in effect for
// the tenant: there is no request behind a notice.
func (s *Service) QuotaNotice(ctx context.Context, tenant, kind string, to []string, v mail.Vars) {
	for _, id := range to {
		u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), id)
		if err != nil || u == nil || u.Email == "" || !u.EmailVerified || !s.mailable(ctx, u.Email) {
			continue
		}
		v := v
		v.Name, v.Username = u.Name, u.Username
		if err := s.sendMail(tenant, kind, s.mailLang(ctx, tenant, u, ""), u.Email, v); err != nil {
			s.log.Warn("could not queue a notice of a quota", "tenant", tenant, "kind", kind, "error", err)
		}
	}
}
