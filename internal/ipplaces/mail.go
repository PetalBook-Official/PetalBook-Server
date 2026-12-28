package ipplaces

import (
	"context"

	"petalbook.app/server/internal/mail"
)

// ForMail is the place of an address as a message says it, from the database alone: nobody outside is asked. The message
// does not name the source of the database. The site can switch it off (settings.Places.Mail).
func (s *Service) ForMail(ctx context.Context, ip, lang string) mail.Place {
	p := s.Places(lang).Of(ip)
	if s == nil || p == nil || p.Private {
		return mail.Place{}
	}
	if set, _, err := s.opt.Settings.PlacesOf(ctx); err != nil || !set.Mail {
		return mail.Place{}
	}
	return mail.Place{Country: p.Country, Region: p.Region, City: p.City}
}
