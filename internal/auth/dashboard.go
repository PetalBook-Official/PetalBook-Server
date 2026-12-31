package auth

import (
	"sort"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// ProviderRef names a provider the administration's home points at.
type ProviderRef struct {
	ID, Slug, Name string
	// At is when the certificate ends, or when the provider was last checked.
	At time.Time
	// Message is what the last check said (a repository provider).
	Message string
}

// ExpiringCertificates lists the enabled SAML providers of owner ("site", or a
// tenant's id) whose signing certificate ends before the time given (one that
// ended already is listed too), soonest first. It reads the providers the server
// runs, in memory: O(providers), no query.
func (s *Service) ExpiringCertificates(owner string, before time.Time) []ProviderRef {
	var out []ProviderRef
	for _, rt := range s.provs.all() {
		if rt.row.Owner != owner || rt.row.Kind != KindSAML || !rt.row.Enabled {
			continue
		}
		if at := rt.cfg.CertificateExpires; !at.IsZero() && at.Before(before) {
			out = append(out, ProviderRef{ID: rt.row.ID, Slug: rt.row.Slug, Name: rt.row.Name, At: at})
		}
	}
	sortRefs(out)
	return out
}

// FailingRepoProviders lists the site's enabled providers that hold repositories
// whose last check failed, in memory.
func (s *Service) FailingRepoProviders() []ProviderRef {
	var out []ProviderRef
	for _, rt := range s.provs.all() {
		if rt.row.Owner != store.ProviderSite || !rt.row.Repos || !rt.row.Enabled {
			continue
		}
		if ok, at, msg := rt.status(); !ok && !at.IsZero() {
			out = append(out, ProviderRef{ID: rt.row.ID, Slug: rt.row.Slug, Name: rt.row.Name, At: at, Message: msg})
		}
	}
	sortRefs(out)
	return out
}

func sortRefs(l []ProviderRef) {
	sort.Slice(l, func(i, j int) bool {
		if !l[i].At.Equal(l[j].At) {
			return l[i].At.Before(l[j].At)
		}
		return l[i].ID < l[j].ID
	})
}

// MailHealth is whether a sender's mail is going out, from what the mail
// service holds in memory.
type MailHealth struct {
	// Failing: the last delivery or test failed, or one failed within the hour.
	Failing        bool
	Message        string
	At             time.Time
	FailedLastHour int
}

// SiteMailHealth is the health of the site's sender (not failing when there is
// none): two reads of the mail service's memory.
func (s *Service) SiteMailHealth() MailHealth {
	if !s.mail.Enabled() {
		return MailHealth{}
	}
	st, stats := s.mail.LastStatus(), s.mail.Stats()
	return MailHealth{Failing: !st.Checked.IsZero() && !st.OK || stats.FailedLastHour > 0, Message: st.Message, At: st.Checked, FailedLastHour: stats.FailedLastHour}
}

// MailStats are the numbers of the mail queue: one look at its memory.
func (s *Service) MailStats() mail.Stats { return s.mail.Stats() }

// TenantMailHealth is the health of a tenant's own sender; own is false when
// the tenant has none in force (it then sends by the site's, or not at all).
func (s *Service) TenantMailHealth(tenant string) (h MailHealth, own bool) {
	if !s.mail.TenantEnabled(tenant) {
		return MailHealth{}, false
	}
	st := s.mail.TenantStatus(tenant)
	return MailHealth{Failing: !st.Checked.IsZero() && !st.OK, Message: st.Message, At: st.Checked}, true
}
