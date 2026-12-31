package auth

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// A new sign-in is asked for with OpenID Connect's own parameters, which Google and Apple do not have.
func TestWhichProvidersAreAskedToSignInAnew(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind, template, issuer string
		want                   bool
	}{
		{KindOIDC, "", "https://login.example.test", true},
		{KindOIDC, TemplateMicrosoft, "https://login.microsoftonline.com/{tenantid}/v2.0", true},
		{KindOIDC, TemplateGitLabCom, "https://gitlab.com", true},
		{KindOIDC, TemplateGoogle, "https://accounts.google.com", false},
		{KindOIDC, TemplateApple, "https://appleid.apple.com", false},
		// Set up by hand, without the template.
		{KindOIDC, "", "https://accounts.google.com", false},
		{KindOIDC, "", "https://appleid.apple.com", false},
		{KindGitHub, "", "https://github.com", false},
		{KindSAML, "", "", false},
	} {
		rt := &providerRT{row: store.ProviderRow{Kind: c.kind, Template: c.template}}
		rt.cfg.Issuer = c.issuer
		if got := askAgain(rt); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestSignedInBefore(t *testing.T) {
	t.Parallel()
	begun := time.Unix(1_800_000_000, 0)
	at := func(v string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"auth_time": json.RawMessage(v)}
	}
	for _, c := range []struct {
		claims map[string]json.RawMessage
		want   bool
	}{
		{nil, false},
		{at(`"soon"`), false},
		{at(`0`), false},
		{at(fmt.Sprint(begun.Unix())), false},
		{at(fmt.Sprint(begun.Add(-time.Minute).Unix())), false}, // a clock that is behind
		{at(fmt.Sprint(begun.Add(-time.Hour).Unix())), true},
	} {
		if got := signedInBefore(c.claims, begun); got != c.want {
			t.Errorf("%s: %v", c.claims["auth_time"], got)
		}
	}
}
