package auth

import (
	"net/url"
	"testing"
)

// Only the documented authorization addresses are trusted to ask the person.
func TestAskingGoesByTheDocumentedAddress(t *testing.T) {
	for _, u := range []string{
		"https://accounts.google.com/o/oauth2/v2/auth?client_id=c&login_hint=a", "https://login.microsoftonline.com/common/oauth2/v2.0/authorize?client_id=c&login_hint=a",
		"https://login.microsoftonline.com/0f1e2d3c-0000-4000-8000-000000000000/oauth2/v2.0/authorize?client_id=c", "https://login.microsoftonline.com/acme.onmicrosoft.com/oauth2/v2.0/authorize?client_id=c&prompt=none",
		"https://github.com/login/oauth/authorize?client_id=c",
	} {
		to, ok := asking(u)
		p, err := url.Parse(to)
		if err != nil || !ok || p.Query().Get("prompt") != "select_account" || p.Query().Has("login_hint") || p.Query().Get("client_id") != "c" {
			t.Errorf("%s: %v %s", u, ok, to)
		}
	}
	for _, u := range []string{
		// Azure AD B2C, whose policies are an administrator's own; the first version, and what looks like the second.
		"https://login.microsoftonline.com/tfp/acme.onmicrosoft.com/B2C_1_in/oauth2/v2.0/authorize?x=1", "https://login.microsoftonline.com/te/acme.onmicrosoft.com/B2C_1_in/oauth2/v2.0/authorize",
		"https://login.microsoftonline.com/acme.onmicrosoft.com/B2C_1_in/oauth2/v2.0/authorize", "https://login.microsoftonline.com/common/oauth2/authorize",
		"https://login.microsoftonline.com//oauth2/v2.0/authorize", "https://login.microsoftonline.com/oauth2/v2.0/authorize", "https://login.microsoftonline.com/tfp%2Facme%2FB2C_1_in/oauth2/v2.0/authorize",
		"https://login.microsoftonline.com/common/oauth2/v2.0/authorize/", "https://login.microsoftonline.us/common/oauth2/v2.0/authorize", "https://acme.b2clogin.com/common/oauth2/v2.0/authorize",
		"https://accounts.google.com:443/o/oauth2/v2/auth", "https://x@accounts.google.com/o/oauth2/v2/auth", "http://github.com/login/oauth/authorize",
		"https://github.com.evil.example/login/oauth/authorize", "https://evil.example/https://accounts.google.com/o/oauth2/v2/auth", "://",
	} {
		if to, ok := asking(u); ok || to != u {
			t.Errorf("%s is trusted to ask: %s", u, to)
		}
	}
}
