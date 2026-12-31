package tokens

import (
	"context"
	"net/http"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
)

// Judge is what the settings leave of a credential as it is presented: an API
// token, or an authorization of a third-party app (docs/api.md, "Third-party apps and tokens: who
// limits them, who disconnects them"). The answer is the grant, or one that only
// reads, or a refusal (*Error); any other error is a setting that could not be
// read, which refuses too. mcp says the request is one of /mcp. It is read from
// the settings' cache, with no query, and changes nothing that is stored. The
// spaces' own values are asked besides, on /mcp (settings.SpaceAccess).
//
// An authorization of an app is for /mcp alone and is always judged as one.
func (s *Service) Judge(ctx context.Context, g *auth.Grant, mcp bool) (*auth.Grant, error) {
	if s.set == nil || g == nil {
		return g, nil
	}
	app := g.Kind != "token"
	days := settings.TokensMaxDays
	if app {
		days = settings.ThirdPartyMaxDays
	}
	n, err := s.set.MaxDays(ctx, g.Tenant, days)
	if err != nil {
		return nil, err
	}
	if Outlived(g.Made, n, s.now()) {
		msg := "This token is older than tokens may be here."
		if app {
			msg = "This authorization is older than authorizations may be here. Connect the app again."
		}
		return nil, refuse(http.StatusUnauthorized, "token_expired", msg)
	}
	keys := make([]string, 0, 2)
	if !app {
		keys = append(keys, settings.TokensAccess)
	}
	if app || mcp {
		keys = append(keys, settings.ThirdPartyAccess)
	}
	access := settings.MachineWrite
	for _, key := range keys {
		v, err := s.set.Access(ctx, g.Tenant, key)
		if err != nil {
			return nil, err
		}
		if v == settings.MachineOff {
			return nil, Off(key)
		}
		access = settings.StricterAccess(access, v)
	}
	if app || mcp {
		rules, err := s.set.Apps(ctx, g.Tenant)
		if err != nil {
			return nil, err
		}
		// An API token names no app: while only listed apps are allowed, none is one of them.
		allowed := !rules.Listed()
		if app {
			allowed, _ = rules.Allows(g.App)
		}
		if !allowed {
			return nil, NotAllowed(g.App)
		}
	}
	if access != settings.MachineWrite {
		g = g.ReadOnly()
	}
	return g, nil
}

// Off is the refusal of a credential where thirdParty.access or tokens.access is off.
func Off(key string) *Error {
	msg := "Third-party apps are turned off for this organization."
	if key == settings.TokensAccess {
		msg = "API tokens are turned off for this organization."
	}
	e := refuse(http.StatusForbidden, "feature_off", msg)
	e.Feature = key
	return e
}

// NotAllowed is the refusal of an app that may not be connected.
func NotAllowed(app string) *Error {
	e := refuse(http.StatusForbidden, "app_not_allowed", "This app is not allowed here.")
	e.App = &app
	return e
}

// Outlived says whether what was made at made is past its most days (0: no
// limit).
func Outlived(made time.Time, days int64, now time.Time) bool {
	return days > 0 && !made.IsZero() && !now.Before(made.AddDate(0, 0, int(days)))
}

// GrantOutlived says whether an authorization of an app approved at made is past
// thirdParty.maxDays of its tenant.
func (s *Service) GrantOutlived(ctx context.Context, tenant string, made time.Time) (bool, error) {
	if s.set == nil {
		return false, nil
	}
	n, err := s.set.MaxDays(ctx, tenant, settings.ThirdPartyMaxDays)
	if err != nil {
		return true, err
	}
	return Outlived(made, n, s.now()), nil
}
