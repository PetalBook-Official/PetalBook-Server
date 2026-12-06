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
	s.alertSiteAdmins(ctx, mail.KindStorageAlert, mail.Vars{Percent: percent})
}

// AlertSiteAdminsWaits is AlertSiteAdmins for restore waits that rose above their
// target (the share of opens that needed a restore, in percent, and the p95 of the
// waits in seconds), which the controller asks at most once a day.
func (s *Service) AlertSiteAdminsWaits(ctx context.Context, percent, seconds int) {
	s.alertSiteAdmins(ctx, mail.KindStorageWaitsAlert, mail.Vars{Percent: percent, Seconds: seconds})
}

func (s *Service) alertSiteAdmins(ctx context.Context, kind string, vars mail.Vars) {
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
		if err := s.sendMail("", kind, lang, u.Email, vars); err != nil {
			s.log.Warn("could not queue the alert about the storage", "error", err)
		}
	}
}
