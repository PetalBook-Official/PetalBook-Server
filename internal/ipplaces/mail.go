package ipplaces

import (
	"context"

	"petalbook.app/server/internal/mail"
)

// credits are the lines the sources of a database ask whoever shows its places to show (docs/api.md, "Attribution").
var credits = map[string]string{
	DBIPCity:    "IP Geolocation by DB-IP: https://db-ip.com",
	DBIPCountry: "IP Geolocation by DB-IP: https://db-ip.com",
	MaxMindCity: "This product includes GeoLite Data created by MaxMind, available from https://www.maxmind.com",
	IPInfoLite:  "IP address data powered by IPinfo: https://ipinfo.io",
}

// ForMail is the place of an address as a message says it, from the database alone: nobody outside is asked.
func (s *Service) ForMail(ctx context.Context, ip, lang string) mail.Place {
	p := s.Places(lang).Of(ip)
	if s == nil || p == nil || p.Private {
		return mail.Place{}
	}
	source, own, _, err := s.About(ctx)
	if err != nil {
		return mail.Place{} // not without the line it needs
	}
	out := mail.Place{Country: p.Country, Region: p.Region, City: p.City, Credit: credits[source]}
	if source == Own || source == URL {
		out.Credit = own
	}
	return out
}
