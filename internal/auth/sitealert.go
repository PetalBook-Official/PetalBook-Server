package auth

import (
	"context"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// AlertSiteAdmins mails the server's administrators that its storage is nearly
// full (the critical band of the storage pressure controller, which asks at
// most once a day for each band): to each enabled site administrator with a
// verified address, by the site's own sender. Nothing is sent when mail is not
// set up; a failure is logged, never returned.
func (s *Service) AlertSiteAdmins(ctx context.Context, percent int) {
	ctx = context.WithoutCancel(ctx)
	if !s.MailEnabled() {
		return
	}
	admins, _, err := store.TenantAdmins(ctx, s.st.Q(), store.InTenant(store.DefaultTenantID), 200)
	if err != nil {
		s.log.Warn("could not list the site's administrators to alert them of the storage", "error", err)
		return
	}
	lang := mail.PickLang("", "")
	for _, a := range admins {
		if a.Disabled {
			continue
		}
		u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), a.ID)
		if err != nil || !u.IsSiteAdmin() || u.Email == "" || !u.EmailVerified || !s.mailable(ctx, u.Email) {
			continue
		}
		if err := s.sendMail("", mail.KindStorageAlert, lang, u.Email, mail.Vars{Percent: percent}); err != nil {
			s.log.Warn("could not queue the alert about the storage", "error", err)
		}
	}
}
