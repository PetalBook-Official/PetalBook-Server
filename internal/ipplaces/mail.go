package ipplaces

import "petalbook.app/server/internal/mail"

// ForMail is the place of an address as a message says it, from the database alone: nobody outside is asked. The message
// does not name the source of the database.
func (s *Service) ForMail(ip, lang string) mail.Place {
	p := s.Places(lang).Of(ip)
	if s == nil || p == nil || p.Private {
		return mail.Place{}
	}
	return mail.Place{Country: p.Country, Region: p.Region, City: p.City}
}
