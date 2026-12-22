package auth

import (
	"context"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// ReportNotice mails the people a notification about a report was stored for (kind is mail.KindReportReceived or
// mail.KindModerationNotice): each who has a verified address, in their language, else the tenant's default. A
// disabled account gets one too (the notice that it was disabled), a deleted one does not. path is where the
// reports are read, "" for none.
func (s *Service) ReportNotice(ctx context.Context, tenant, kind string, to []string, path string, v mail.ReportMail) {
	if !s.MailEnabled() {
		return
	}
	if path != "" {
		v.Link = s.BaseFor(tenant) + path
	}
	for _, id := range to {
		u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), id)
		if err != nil || u == nil || u.Email == "" || !u.EmailVerified || !s.mailable(ctx, u.Email) {
			continue
		}
		rm := v
		vars := mail.Vars{Name: u.Name, Username: u.Username, Report: &rm}
		if err := s.sendMail(tenant, kind, s.mailLang(ctx, tenant, u, ""), u.Email, vars); err != nil {
			s.log.Warn("could not queue a mail about a report", "tenant", tenant, "kind", kind, "error", err)
		}
	}
}
