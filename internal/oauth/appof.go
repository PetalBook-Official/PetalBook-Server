package oauth

import (
	"net/url"

	"petalbook.app/server/internal/settings"
)

// AppOf is which app an authorization is of, as thirdParty.apps names it (docs/api.md,
// "Which app"): "@local" when its answer goes to the person's own device (a
// loopback address, or a native app's own scheme), whatever else the client
// says; else the host of a client id that is an https URL; else the host of the
// redirect used. "" when that host is not one an entry can name.
func AppOf(clientID, redirectURI string) string {
	redirect, err := url.Parse(redirectURI)
	if err != nil {
		return ""
	}
	if redirect.Scheme != "https" && redirect.Scheme != "http" && redirect.Scheme != "" || settings.LocalHost(redirect.Hostname()) {
		return settings.AppLocal
	}
	host := redirect.Host
	if isCIMDClientID(clientID) {
		u, err := url.Parse(clientID)
		if err != nil {
			return ""
		}
		host = u.Host
	}
	app, err := settings.NormalizeApp(host)
	if err != nil {
		return ""
	}
	return app
}
